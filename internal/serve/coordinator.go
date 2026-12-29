package serve

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
	"github.com/actions-fyi/hvmc/internal/agentclient"
	"github.com/actions-fyi/hvmc/internal/controllers"
	"github.com/actions-fyi/hvmc/internal/grant"
	"github.com/actions-fyi/hvmc/internal/hostconfig"
	"github.com/actions-fyi/hvmc/internal/ledger"
	"github.com/actions-fyi/hvmc/internal/pki"
	"github.com/actions-fyi/hvmc/internal/podstats"
)

// retryInterval paces the leader sequence's waits and retries.
const retryInterval = time.Second

// Coordinator is one `hvmc serve` process.
type Coordinator struct {
	opts Options
	cfg  runConfig
	rc   *rest.Config
	mgr  manager.Manager
	log  logr.Logger

	gate    *enrollGate
	sink    *ledgerSink
	events  *emitter
	metrics *agentclient.PrometheusMetrics
	dev     *devAgents
	leases  LeaseSource
	comps   atomic.Pointer[controllers.Components]
}

// runConfig holds settings tests change; New uses the production values.
type runConfig struct {
	registry           prometheus.Registerer
	statusInterval     time.Duration
	leaseDuration      time.Duration
	renewDeadline      time.Duration
	retryPeriod        time.Duration
	skipNameValidation bool
	statusWrites       func()
	afterRebuild       func()
	kubeletPort        int
}

// Option adjusts how New runs the coordinator. Options exist for tests and
// for embedding the coordinator in another process; `hvmc serve` passes
// none, and without them every production default applies.
type Option func(*runConfig)

// WithStatusInterval replaces the minimum time between two HostConfig
// status writes (default DefaultStatusInterval, 10 s, DESIGN §5). Tests
// shorten it so status follows changes quickly.
func WithStatusInterval(d time.Duration) Option {
	return func(c *runConfig) { c.statusInterval = d }
}

// WithIsolation registers the coordinator's metrics with reg instead of
// controller-runtime's process-wide registry (the one /metrics serves by
// default) and lets its controllers reuse names, so one process can create
// more than one coordinator, as tests and embedders do.
func WithIsolation(reg prometheus.Registerer) Option {
	return func(c *runConfig) { c.registry, c.skipNameValidation = reg, true }
}

// Scheme returns the coordinator's scheme: core, discovery and hvmc types.
func Scheme() (*runtime.Scheme, error) {
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, discoveryv1.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(s); err != nil {
			return nil, fmt.Errorf("build scheme: %w", err)
		}
	}
	return s, nil
}

// New sets up the coordinator against the cluster rc points at.
func New(rc *rest.Config, opts Options, log logr.Logger, o ...Option) (*Coordinator, error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	cfg := runConfig{registry: ctrlmetrics.Registry}
	for _, f := range o {
		f(&cfg)
	}
	scheme, err := Scheme()
	if err != nil {
		return nil, err
	}
	mopts := manager.Options{
		Scheme: scheme,
		Logger: log,
		Cache: cache.Options{
			// Namespaced objects only from the release namespace; HostConfig
			// and Nodes are cluster-scoped.
			DefaultNamespaces: map[string]cache.Config{opts.PodNamespace: {}},
		},
		Metrics:                       metricsserver.Options{BindAddress: opts.MetricsAddr},
		HealthProbeBindAddress:        opts.HealthAddr,
		LeaderElection:                opts.LeaderElect,
		LeaderElectionID:              LeaderElectionID,
		LeaderElectionNamespace:       opts.PodNamespace,
		LeaderElectionReleaseOnCancel: true,
		Controller:                    config.Controller{SkipNameValidation: &cfg.skipNameValidation},
	}
	if cfg.leaseDuration > 0 {
		mopts.LeaseDuration, mopts.RenewDeadline, mopts.RetryPeriod = &cfg.leaseDuration, &cfg.renewDeadline, &cfg.retryPeriod
	}
	if opts.LeaderElect {
		if mopts.LeaderElectionResourceLockInterface, err = newLeaseLock(rc, opts.PodNamespace, opts.PodName); err != nil {
			return nil, err
		}
	}
	mgr, err := ctrl.NewManager(rc, mopts)
	if err != nil {
		return nil, fmt.Errorf("create manager: %w", err)
	}
	metrics, err := agentclient.NewPrometheusMetrics(cfg.registry)
	if err != nil {
		return nil, fmt.Errorf("register agent metrics: %w", err)
	}
	c := &Coordinator{
		opts: opts, cfg: cfg, rc: rc, mgr: mgr, log: log,
		gate: &enrollGate{}, sink: &ledgerSink{}, events: &emitter{}, metrics: metrics,
		leases: NewMemoryLeaseSource(mgr.GetAPIReader()),
	}
	if opts.DevFakeAgents {
		c.dev = newDevAgents()
	}
	if err := c.setup(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Coordinator) setup() error {
	// Probes are pings: they never depend on leadership or agent health
	// (DESIGN §4.8, §6).
	if err := c.mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		return fmt.Errorf("add healthz: %w", err)
	}
	if err := c.mgr.AddReadyzCheck("ping", healthz.Ping); err != nil {
		return fmt.Errorf("add readyz: %w", err)
	}
	recorder := c.mgr.GetEventRecorder("hvmc-coordinator")
	if c.opts.HostConfigConfigMap != "" {
		a := &hostConfigApplier{client: c.mgr.GetClient(), recorder: recorder, namespace: c.opts.PodNamespace, name: c.opts.HostConfigConfigMap}
		if err := a.setup(c.mgr); err != nil {
			return err
		}
	}
	r := &controllers.HostConfigReconciler{
		Client: c.mgr.GetClient(), Recorder: recorder, Leader: c, Namespace: c.opts.PodNamespace,
		Tokens: &pki.BootstrapTokens{Client: c.mgr.GetClient(), Namespace: c.opts.PodNamespace},
	}
	if c.dev != nil {
		r.ConfigMaps = []string{DevScenarioConfigMap}
	}
	if err := r.SetupWithManager(c.mgr); err != nil {
		return err
	}
	if c.opts.HTTPAddr != "" && c.opts.HTTPAddr != "0" {
		if err := c.mgr.Add(&httpServer{addr: c.opts.HTTPAddr, handler: c.httpHandler()}); err != nil {
			return fmt.Errorf("add HTTP listener: %w", err)
		}
	}
	if err := c.mgr.Add(&leader{c: c, recorder: recorder}); err != nil {
		return fmt.Errorf("add leader: %w", err)
	}
	return nil
}

// httpHandler is the :8080 listener's mux.
func (c *Coordinator) httpHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle(pki.EnrollPath, c.gate)
	return mux
}

// Components implements controllers.LeaderState.
func (c *Coordinator) Components() (*controllers.Components, bool) {
	p := c.comps.Load()
	return p, p != nil
}

// Start runs the coordinator until ctx is done or leadership is lost. It
// first removes the leader label from its own pod: a restarted leader must
// not receive leader-only traffic before it has rebuilt (DESIGN §6).
func (c *Coordinator) Start(ctx context.Context) error {
	err := clearOwnLeaderLabel(ctx, c.mgr.GetClient(), c.opts.PodNamespace, c.opts.PodName)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("clear own leader label: %w", err)
	}
	if err := c.mgr.Start(ctx); err != nil {
		return fmt.Errorf("coordinator: %w", err)
	}
	return nil
}

// leader is the leader-only sequence (DESIGN §6): it runs once this
// replica holds the Lease and returns when it is lost (the process then
// exits).
type leader struct {
	c        *Coordinator
	recorder events.EventRecorder
}

func (l *leader) NeedLeaderElection() bool { return true }

func (l *leader) Start(ctx context.Context) error {
	log := l.c.log.WithName("leader")
	log.Info("became leader")
	p, err := l.prepare(ctx, log)
	if err != nil {
		if ctx.Err() != nil {
			return nil // leadership ended
		}
		return err
	}
	defer p.pool.Close()
	defer l.c.gate.set(nil)
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if p.podWatch != nil {
		wg.Go(func() {
			if err := p.podWatch.Start(ctx); err != nil && ctx.Err() == nil {
				log.Error(err, "pod watch stopped")
			}
		})
	}
	led, ok := l.rebuild(ctx, log, p)
	if !ok {
		return nil
	}
	l.run(ctx, log, p, led)
	return nil
}

// prepared is what the leader sets up before the rebuild.
type prepared struct {
	hc         *v1alpha1.HostConfig
	cfg        ledger.Config
	clientCert *pki.Reloader
	pool       *agentclient.Pool
	tracker    *agentclient.Tracker
	podData    podData
	podWatch   *podstats.Watch // nil with dev fake agents
}

// hostAgent returns the client of the host agent HostConfig declares.
func (p *prepared) hostAgent() (agentclient.Host, error) {
	for _, a := range p.tracker.Statuses() {
		if a.Role == agentclient.RoleHost {
			return p.pool.Host(a.Name)
		}
	}
	return nil, errors.New("HostConfig declares no host agent")
}

// podData observes the pods on the nodes: podstats.Collector, or devPods with
// the dev fake agents.
type podData interface {
	manager.Runnable
	Configure(hc *v1alpha1.HostConfig)
	// Poll observes every node once.
	Poll(ctx context.Context)
}

// prepare clears stale leader labels, waits for HostConfig, loads the CA,
// opens enrollment and connects to the agents. Its waits end with ctx's
// error.
func (l *leader) prepare(ctx context.Context, log logr.Logger) (*prepared, error) {
	c := l.c
	k := c.mgr.GetClient()
	ns := c.opts.PodNamespace
	// The previous leader may have crashed with its pod still labelled.
	if err := retry(ctx, log, "clear stale leader labels", func() error {
		return clearOtherLeaderLabels(ctx, k, ns, c.opts.PodName)
	}); err != nil {
		return nil, err
	}
	hc, cfg, err := l.waitForHostConfig(ctx, log)
	if err != nil {
		return nil, err
	}
	var ca *pki.CA
	if err := retry(ctx, log, "load the CA", func() error {
		var err error
		if ca, err = pki.LoadOrCreateCA(ctx, k, pki.StoreConfig{Namespace: ns, ExistingSecret: c.opts.ExistingCASecret}); err != nil {
			return err
		}
		return pki.PublishCABundle(ctx, k, ns, ca.CertPEM())
	}); err != nil {
		return nil, err
	}
	clientCert, err := pki.NewReloader(ca.IssueClient, pki.ReloaderConfig{Name: "coordinator-client"})
	if err != nil {
		return nil, fmt.Errorf("issue the coordinator client certificate: %w", err)
	}
	c.gate.set(&pki.EnrollHandler{Client: k, Namespace: ns, CA: ca, Log: slog.Default()})

	pool, rotator := l.pool(ca, clientCert)
	tracker := agentclient.NewTracker(agentclient.TrackerOptions{
		Pool: pool, Ledger: c.sink, Events: c.events, Metrics: c.metrics, Rotator: rotator,
	})
	c.events.set(agentclient.NewRecorderEmitter(l.recorder, hc))
	if err := l.configureDev(ctx, hc); err != nil {
		log.Error(err, "dev fake agents")
	}
	if err := tracker.Configure(ctx, hc); err != nil {
		log.Error(err, "configure agents")
	}
	p := &prepared{hc: hc, cfg: cfg, clientCert: clientCert, pool: pool, tracker: tracker}
	if err := retry(ctx, log, "set up pod data", func() error { return l.podData(ctx, log, p) }); err != nil {
		pool.Close()
		return nil, err
	}
	p.podData.Configure(hc)
	return p, nil
}

// podData sets up the source of pod data (DESIGN §4.8).
func (l *leader) podData(ctx context.Context, log logr.Logger, p *prepared) error {
	c := l.c
	if c.dev != nil {
		p.podData = &devPods{dev: c.dev, sink: c.sink}
		return nil
	}
	k := c.mgr.GetClient()
	kubelet, err := podstats.NewKubelet(c.rc, c.opts.KubeletCAFile, func(ctx context.Context, node string) (string, error) {
		return agentclient.AgentHost(ctx, k, agentclient.Endpoint{Name: node, Node: node})
	})
	if err != nil {
		return err
	}
	if c.cfg.kubeletPort != 0 {
		kubelet.Port = c.cfg.kubeletPort
	}
	var collector *podstats.Collector
	watch, err := podstats.NewWatch(ctx, c.rc, c.mgr.GetScheme(), func(node string) { collector.PodsChanged(node) })
	if err != nil {
		return err
	}
	collector = podstats.NewCollector(podstats.Options{Pods: watch, Usage: kubelet, Nodes: podstats.Nodes{Client: k}, Sink: c.sink, Log: log.WithName("podstats")})
	p.podData, p.podWatch = collector, watch
	return nil
}

// rebuild polls every agent and every node's pod data once and rebuilds the
// ledger from the persisted leases and those fresh observations (DESIGN
// §3.5). Recovery actions are only logged until the lease store (M3) carries
// them out.
func (l *leader) rebuild(ctx context.Context, log logr.Logger, p *prepared) (*ledger.Ledger, bool) {
	var wg sync.WaitGroup
	wg.Go(func() { p.podData.Poll(ctx) })
	p.tracker.Poll(ctx)
	wg.Wait()
	var records []ledger.LeaseRecord
	if retry(ctx, log, "list MemoryLeases", func() error {
		var err error
		records, err = l.c.leases.List(ctx)
		return err
	}) != nil {
		return nil, false
	}
	led := l.c.sink.rebuild(func(obs []ledger.Observation) *ledger.Ledger {
		led, actions := ledger.Rebuild(p.cfg, records, obs, ledger.SystemClock{})
		for _, a := range actions {
			log.Info("recovery action (not executed before M3)", "kind", a.Kind, "lease", a.ID, "vm", a.VM, "from", a.From, "to", a.To, "reason", a.Reason)
		}
		return led
	})
	log.Info("ledger rebuilt", "leases", len(records))
	return led, true
}

// run starts the leader-only components, hands them to the HostConfig
// controller, labels the pod and blocks until leadership ends.
func (l *leader) run(ctx context.Context, log logr.Logger, p *prepared, led *ledger.Ledger) {
	c := l.c
	k := c.mgr.GetClient()
	ns := c.opts.PodNamespace
	entries := &agentclient.ServiceEntries{Client: k, Namespace: ns, States: p.tracker}
	if c.dev != nil {
		// Fake agents listen on loopback, which EndpointSlices refuse.
		entries.LookupIP = func(context.Context, string) ([]net.IP, error) { return nil, nil }
		// Nodes and names of the HostConfig rarely exist on a dev cluster.
		entries.DebugErrors = true
	}
	entries.Configure(p.hc)

	wake, unsubscribe := p.tracker.Subscribe()
	defer unsubscribe()
	status := &statusWriter{
		client: k, source: leaderStatus{led: led, tracker: p.tracker}, wake: wake,
		interval: c.cfg.statusInterval, writes: c.cfg.statusWrites,
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ceilings := &grant.Ceilings{Ledger: led, Host: p.hostAgent, Log: log.WithName("ceilings")}
	runnables := []manager.Runnable{p.tracker, p.podData, entries, status, p.clientCert, ceilings}
	if c.dev != nil {
		runnables = append(runnables, manager.RunnableFunc(l.devLoop))
	}
	for _, r := range runnables {
		wg.Go(func() {
			if err := r.Start(ctx); err != nil && ctx.Err() == nil {
				log.Error(err, "leader component stopped")
			}
		})
	}
	c.comps.Store(&controllers.Components{
		Ledger: led, Tracker: p.tracker, Entries: entries, PodData: p.podData, SetEvents: c.events.set, BeforeConfigure: l.configureDev,
	})
	defer c.comps.Store(nil)
	if c.cfg.afterRebuild != nil {
		c.cfg.afterRebuild()
	}

	// Only now may leader-only Services route here.
	if retry(ctx, log, "set the leader label", func() error {
		return setLeaderLabel(ctx, k, ns, c.opts.PodName)
	}) != nil {
		return
	}
	log.Info("leader ready")
	<-ctx.Done()
	// Stop leader-only traffic now rather than when the next leader clears
	// the label; a crash leaves that to the next leader (and to this pod's
	// restart).
	unlabel, cancelUnlabel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelUnlabel()
	if err := clearOwnLeaderLabel(unlabel, k, ns, c.opts.PodName); err != nil && !apierrors.IsNotFound(err) {
		log.Error(err, "clear own leader label")
	}
}

// waitForHostConfig waits until HostConfig `default` exists and converts
// to a ledger configuration; the CA and bundle are owned by it.
func (l *leader) waitForHostConfig(ctx context.Context, log logr.Logger) (*v1alpha1.HostConfig, ledger.Config, error) {
	var (
		hc  v1alpha1.HostConfig
		cfg ledger.Config
	)
	err := retry(ctx, log, "wait for HostConfig "+v1alpha1.HostConfigName, func() error {
		if err := l.c.mgr.GetAPIReader().Get(ctx, types.NamespacedName{Name: v1alpha1.HostConfigName}, &hc); err != nil {
			return err
		}
		var err error
		cfg, err = hostconfig.ToLedgerConfig(&hc)
		return err
	})
	return &hc, cfg, err
}

// pool connects to the agents: mTLS with the coordinator's client
// certificate, or plaintext to the in-process fake agents.
func (l *leader) pool(ca *pki.CA, clientCert *pki.Reloader) (*agentclient.Pool, *agentclient.Rotator) {
	if l.c.dev != nil {
		return agentclient.NewPool(agentclient.PoolOptions{Insecure: true, Resolver: l.c.dev.resolver()}), nil
	}
	k := l.c.mgr.GetClient()
	return agentclient.NewPool(agentclient.PoolOptions{
		TLS:      clientCert.ClientTLSConfig(ca.Pool()),
		Resolver: agentclient.DefaultResolver(k),
	}), &agentclient.Rotator{CA: ca, Reader: k, Events: l.c.events}
}

// configureDev makes the fake agents match hc (dev mode only).
func (l *leader) configureDev(ctx context.Context, hc *v1alpha1.HostConfig) error {
	d := l.c.dev
	if d == nil {
		return nil
	}
	if hc == nil {
		d.stop()
		return nil
	}
	sc, err := devScenario(ctx, l.c.mgr.GetAPIReader(), l.c.opts.PodNamespace, hc)
	if err != nil {
		return err
	}
	return d.apply(sc)
}

// devLoop activates every policy the coordinator proposes, as an operator
// would, and stops the fake agents with the leader.
func (l *leader) devLoop(ctx context.Context) error {
	defer l.c.dev.stop()
	t := time.NewTicker(agentclient.DefaultCheckInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			l.c.dev.activatePendingPolicy()
		}
	}
}

// leaderStatus is the status writer's source on the leader.
type leaderStatus struct {
	led     *ledger.Ledger
	tracker *agentclient.Tracker
}

func (s leaderStatus) snapshot() (ledger.Snapshot, bool) { return s.led.Snapshot(), true }
func (s leaderStatus) agents() []agentclient.AgentStatus { return s.tracker.Statuses() }

// retry runs f until it succeeds or ctx is done, logging failures.
func retry(ctx context.Context, log logr.Logger, what string, f func() error) error {
	for {
		err := f()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Info("retrying", "step", what, "error", err.Error())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryInterval):
		}
	}
}

// httpServer serves the :8080 listener on every replica (the enrollment
// gate answers 503 off the leader).
type httpServer struct {
	addr    string
	handler http.Handler
}

func (s *httpServer) NeedLeaderElection() bool { return false }

func (s *httpServer) Start(ctx context.Context) error {
	srv := &http.Server{Addr: s.addr, Handler: s.handler, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case err := <-errc:
		return fmt.Errorf("HTTP listener %s: %w", s.addr, err)
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}
