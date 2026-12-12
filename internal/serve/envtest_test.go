// envtest runs in the Linux CI job only (DESIGN §12); controller-runtime's
// envtest process package does not build for Windows.

//go:build !windows

package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/prometheus/client_golang/prometheus"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
	"github.com/actions-fyi/hvmc/internal/agentclient"
	"github.com/actions-fyi/hvmc/internal/ledger"
	"github.com/actions-fyi/hvmc/internal/pki"
)

// k8sClient and restConfig talk to the envtest API server started by
// TestMain; nil when KUBEBUILDER_ASSETS is not set.
var (
	k8sClient  client.Client
	restConfig *rest.Config
)

func TestMain(m *testing.M) {
	os.Exit(runMain(m))
}

func runMain(m *testing.M) int {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		return m.Run() // envtest tests skip or fail in requireEnvtest
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start envtest: %v\n", err)
		return 1
	}
	defer func() {
		if err := env.Stop(); err != nil {
			fmt.Fprintf(os.Stderr, "stop envtest: %v\n", err)
		}
	}()
	scheme, err := Scheme()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintf(os.Stderr, "client: %v\n", err)
		return 1
	}
	restConfig = cfg
	return m.Run()
}

// requireEnvtest skips the test when no envtest binaries are available,
// except in CI (CI=true), where envtest is mandatory; `task test` provides
// the binaries.
func requireEnvtest(t *testing.T) {
	t.Helper()
	if k8sClient != nil {
		return
	}
	if os.Getenv("CI") == "true" {
		t.Fatal("envtest binaries missing (KUBEBUILDER_ASSETS unset) in CI")
	}
	t.Skip("KUBEBUILDER_ASSETS unset; run `task test`")
}

// testHostConfig is the chart-rendered HostConfig of the tests: one host
// agent and one facade-only VM, simulated by the dev fake agents.
const testHostConfig = `apiVersion: hvmc.fax.fyi/v1alpha1
kind: HostConfig
metadata:
  name: default
spec:
  reserve: 4Gi
  agents:
    - name: host
      dnsName: hyperv-01.example.com
  vms:
    - name: docker-host-1
      guestOS: windows
      mode: static
      base: 3Gi
      guestAgent:
        dnsName: docker-host-1.example.com
`

var nsCounter atomic.Int32

// newNamespace creates a release namespace with the chart's HostConfig
// ConfigMap and removes HostConfig `default` (cluster-scoped, shared by
// the tests) when the test ends.
func newNamespace(t *testing.T) string {
	t.Helper()
	ctx := t.Context()
	ns := fmt.Sprintf("hvmc-%d", nsCounter.Add(1))
	must(t, k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	must(t, k8sClient.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hvmc-hostconfig"},
		Data:       map[string]string{HostConfigKey: testHostConfig},
	}))
	// The chart creates the leader election Lease.
	must(t, k8sClient.Create(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: LeaderElectionID}}))
	t.Cleanup(func() { deleteHostConfig(t) })
	return ns
}

func deleteHostConfig(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	hc := &v1alpha1.HostConfig{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.HostConfigName}}
	if err := k8sClient.Delete(ctx, hc); client.IgnoreNotFound(err) != nil {
		t.Errorf("delete HostConfig: %v", err)
	}
	eventually(t, 10*time.Second, "HostConfig deleted", func() (bool, error) {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hc), hc)
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	})
}

func createPod(t *testing.T, ns, name string, labels map[string]string) {
	t.Helper()
	must(t, k8sClient.Create(t.Context(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: labels},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "coordinator", Image: "hvmc.invalid/hvmc"}}},
	}))
}

func podLabel(t *testing.T, ns, name string) string {
	t.Helper()
	var p corev1.Pod
	must(t, k8sClient.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: name}, &p))
	return p.Labels[LeaderLabel]
}

// running is a coordinator started by start.
type running struct {
	t      *testing.T
	pod    string
	c      *Coordinator
	cancel context.CancelFunc
	done   chan error
	// rebuilt is closed once the leader's ledger is rebuilt; labelAtRebuild
	// is the own pod's leader label at that moment.
	rebuilt        chan struct{}
	labelAtRebuild string
	writes         atomic.Int32
}

// start runs a coordinator for pod in ns with fake agents and short leader
// election timings; it is stopped when the test ends.
func start(t *testing.T, ns, pod string) *running {
	t.Helper()
	r := &running{t: t, pod: pod, done: make(chan error, 1), rebuilt: make(chan struct{})}
	var once sync.Once
	o := func(c *runConfig) {
		c.registry = prometheus.NewRegistry()
		c.skipNameValidation = true
		c.leaseDuration, c.renewDeadline, c.retryPeriod = 2*time.Second, 1500*time.Millisecond, 200*time.Millisecond
		c.statusInterval = 200 * time.Millisecond
		c.statusWrites = func() { r.writes.Add(1) }
		c.afterRebuild = func() {
			once.Do(func() {
				var p corev1.Pod
				if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: pod}, &p); err == nil {
					r.labelAtRebuild = p.Labels[LeaderLabel]
				}
				close(r.rebuilt)
			})
		}
	}
	c, err := New(restConfig, Options{
		LeaderElect: true, HTTPAddr: "0", MetricsAddr: "0", HealthAddr: "0",
		HostConfigConfigMap: "hvmc-hostconfig", DevFakeAgents: true,
		PodName: pod, PodNamespace: ns,
	}, testr.NewWithOptions(t, testr.Options{Verbosity: 0}).WithValues("pod", pod), o)
	must(t, err)
	r.c = c
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	go func() { r.done <- c.Start(ctx) }()
	t.Cleanup(r.stop)
	return r
}

func (r *running) stop() {
	r.cancel()
	if err := <-r.done; err != nil {
		r.t.Errorf("coordinator %s: %v", r.pod, err)
	}
	r.done <- nil // stop is idempotent
}

// TestEnvtestCoordinator runs the coordinator end to end with dev fake
// agents: the chart's ConfigMap becomes HostConfig `default`, the leader
// rebuilds, labels its pod only afterwards, publishes the CA, serves
// enrollment, and writes HostConfig status from the agents; a standby
// answers enrollment with 503.
func TestEnvtestCoordinator(t *testing.T) {
	requireEnvtest(t)
	ctx := t.Context()
	ns := newNamespace(t)
	createPod(t, ns, "coord-a", nil)
	createPod(t, ns, "coord-b", nil)

	a := start(t, ns, "coord-a")
	waitClosed(t, a.rebuilt, 30*time.Second, "coord-a rebuilt")
	if a.labelAtRebuild != "" {
		t.Errorf("coord-a labelled %q before its ledger was rebuilt", a.labelAtRebuild)
	}
	eventually(t, 10*time.Second, "coord-a labelled leader", func() (bool, error) {
		return podLabel(t, ns, "coord-a") == LeaderLabelValue, nil
	})

	// The status follows the fake agents.
	checkReadyStatus(t, waitForStatus(t, "HostConfig status Ready with ready agents", readyStatus))
	// The CA bundle and the bootstrap tokens exist.
	must(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: pki.CABundleConfigMapName}, &corev1.ConfigMap{}))
	for _, agent := range []string{"host", "docker-host-1"} {
		must(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: pki.BootstrapSecretName(agent)}, &corev1.Secret{}))
	}

	// The leader serves enrollment (a bad request is refused by the
	// handler, not the gate); the standby answers 503.
	b := start(t, ns, "coord-b")
	checkEnrollment(t, a.c, b.c)

	// Removing a VM from the chart values reaches the tracker and status.
	var cm corev1.ConfigMap
	must(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "hvmc-hostconfig"}, &cm))
	withoutVMs, _, _ := strings.Cut(testHostConfig, "  vms:")
	cm.Data[HostConfigKey] = withoutVMs
	must(t, k8sClient.Update(ctx, &cm))
	waitForStatus(t, "status without the removed VM", func(st *v1alpha1.HostConfigStatus) bool {
		return len(st.VMs) == 0 && len(st.Agents) == 1
	})

	// Failover: coord-b takes over, rebuilds and only then labels its pod;
	// coord-a's label is gone.
	a.stop()
	waitClosed(t, b.rebuilt, 30*time.Second, "coord-b rebuilt")
	if b.labelAtRebuild != "" {
		t.Errorf("coord-b labelled %q before its ledger was rebuilt", b.labelAtRebuild)
	}
	eventually(t, 10*time.Second, "leader label moved to coord-b", func() (bool, error) {
		return podLabel(t, ns, "coord-b") == LeaderLabelValue && podLabel(t, ns, "coord-a") == "", nil
	})
	if code, _ := enroll(t, b.c); code == http.StatusServiceUnavailable {
		t.Error("the new leader answered enrollment with 503")
	}
}

// waitForStatus waits until HostConfig status satisfies ok and returns
// HostConfig.
func waitForStatus(t *testing.T, what string, ok func(*v1alpha1.HostConfigStatus) bool) *v1alpha1.HostConfig {
	t.Helper()
	var hc v1alpha1.HostConfig
	eventually(t, 30*time.Second, what, func() (bool, error) {
		if err := k8sClient.Get(t.Context(), types.NamespacedName{Name: v1alpha1.HostConfigName}, &hc); err != nil {
			return false, err
		}
		return ok(&hc.Status), nil
	})
	return &hc
}

// readyStatus: Ready, both agents Ready, the VM listed, the host observed.
func readyStatus(st *v1alpha1.HostConfigStatus) bool {
	if !meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionReady) || len(st.Agents) != 2 || len(st.VMs) != 1 {
		return false
	}
	for _, ag := range st.Agents {
		if ag.State != v1alpha1.AgentStateReady {
			return false
		}
	}
	return st.ObservedHost != nil && st.ObservedHost.ObservedAt != nil
}

func checkReadyStatus(t *testing.T, hc *v1alpha1.HostConfig) {
	t.Helper()
	if got := hc.Status.VMs[0]; got.Name != "docker-host-1" || got.Leased == nil || !got.Leased.IsZero() || got.Assigned.Value() == 0 {
		t.Errorf("status.vms[0] = %+v", got)
	}
	if meta.IsStatusConditionTrue(hc.Status.Conditions, v1alpha1.ConditionLedgerFrozen) {
		t.Error("LedgerFrozen is True with a ready host agent")
	}
	if hc.Status.ObservedGeneration != hc.Generation {
		t.Errorf("observedGeneration = %d, want %d", hc.Status.ObservedGeneration, hc.Generation)
	}
	host := findAgent(hc.Status.Agents, "host")
	if c := meta.FindStatusCondition(host.Conditions, v1alpha1.ConditionPolicyInSync); c == nil {
		t.Error("host agent has no PolicyInSync condition")
	}
}

// checkEnrollment: the leader's gate passes requests to the handler, the
// standby's answers 503 with an EnrollErrorResponse.
func checkEnrollment(t *testing.T, leader, standby *Coordinator) {
	t.Helper()
	if code, _ := enroll(t, leader); code == http.StatusServiceUnavailable {
		t.Error("the leader answered enrollment with 503")
	}
	code, body := enroll(t, standby)
	if code != http.StatusServiceUnavailable {
		t.Errorf("standby enrollment status = %d, want 503", code)
	}
	var resp pki.EnrollErrorResponse
	if err := json.Unmarshal(body, &resp); err != nil || resp.Error == "" {
		t.Errorf("standby enrollment body %q is not an EnrollErrorResponse (%v)", body, err)
	}
}

// TestEnvtestStaleLeaderLabel: a leader that crashed (its pod keeps the
// label, no process runs) loses the label to the next leader before that
// one rebuilds; a restarted coordinator clears its own pod's label at
// start.
func TestEnvtestStaleLeaderLabel(t *testing.T) {
	requireEnvtest(t)
	ns := newNamespace(t)
	stale := map[string]string{LeaderLabel: LeaderLabelValue}
	createPod(t, ns, "crashed", stale)
	createPod(t, ns, "restarted", stale)
	createPod(t, ns, "coord-a", nil)

	a := start(t, ns, "coord-a")
	waitClosed(t, a.rebuilt, 30*time.Second, "coord-a rebuilt")
	if got := podLabel(t, ns, "crashed"); got != "" {
		t.Errorf("crashed pod still labelled %q when the new leader had rebuilt", got)
	}
	eventually(t, 10*time.Second, "coord-a labelled leader", func() (bool, error) {
		return podLabel(t, ns, "coord-a") == LeaderLabelValue, nil
	})

	// A coordinator restarting in a labelled pod clears its label before
	// it campaigns (it stays a standby while coord-a leads).
	must(t, k8sClient.Patch(t.Context(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "restarted"}}, labelPatch(true)))
	start(t, ns, "restarted")
	eventually(t, 10*time.Second, "restarted pod unlabelled", func() (bool, error) {
		return podLabel(t, ns, "restarted") == "", nil
	})
}

// TestEnvtestStatusRateLimit: under constant churn the status is written
// at most once per interval, and the last change is written.
func TestEnvtestStatusRateLimit(t *testing.T) {
	requireEnvtest(t)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() { deleteHostConfig(t) })
	hc := &v1alpha1.HostConfig{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.HostConfigName}}
	must(t, k8sClient.Create(ctx, hc))

	src := &churn{}
	wake := make(chan struct{}, 1)
	var writes atomic.Int32
	const interval = 300 * time.Millisecond
	w := &statusWriter{client: k8sClient, source: src, wake: wake, interval: interval, writes: func() { writes.Add(1) }}
	done := make(chan struct{})
	go func() { defer close(done); _ = w.Start(ctx) }()

	const churnFor = 3 * time.Second
	deadline := time.Now().Add(churnFor)
	for time.Now().Before(deadline) {
		src.free.Add(1 << 20)
		select {
		case wake <- struct{}{}:
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	final := src.free.Load()
	eventually(t, 5*time.Second, "the last change written", func() (bool, error) {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hc), hc); err != nil {
			return false, err
		}
		return hc.Status.ObservedHost != nil && hc.Status.ObservedHost.Free.Value() == final, nil
	})
	cancel()
	<-done
	n := writes.Load()
	if limit := int32(churnFor/interval) + 3; n > limit {
		t.Errorf("%d status writes in %v at interval %v, want at most %d", n, churnFor, interval, limit)
	}
	if n < 3 {
		t.Errorf("%d status writes in %v, want the churn to be written repeatedly", n, churnFor)
	}
}

// churn is a status source whose host free memory keeps changing.
type churn struct{ free atomic.Int64 }

func (c *churn) snapshot() (ledger.Snapshot, bool) {
	return ledger.Snapshot{Capacity: 64 << 30, HostFree: c.free.Load(), HostAgentState: ledger.AgentReady}, true
}
func (c *churn) agents() []agentclient.AgentStatus { return nil }

func enroll(t *testing.T, c *Coordinator) (int, []byte) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, pki.EnrollPath, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	c.httpHandler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func findAgent(agents []v1alpha1.AgentStatus, name string) v1alpha1.AgentStatus {
	for _, a := range agents {
		if a.Name == name {
			return a
		}
	}
	return v1alpha1.AgentStatus{}
}

func eventually(t *testing.T, timeout time.Duration, what string, cond func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		ok, err := cond()
		if ok {
			return
		}
		lastErr = err
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s (last error: %v)", what, lastErr)
}

func waitClosed(t *testing.T, ch <-chan struct{}, timeout time.Duration, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// TestEnvtestLeaseNotCreated: the coordinator never creates the leader
// election Lease (the chart does), so after an uninstall removed it, no
// replica becomes leader or brings it back.
func TestEnvtestLeaseNotCreated(t *testing.T) {
	requireEnvtest(t)
	ns := newNamespace(t)
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: LeaderElectionID}}
	must(t, k8sClient.Delete(t.Context(), lease))
	createPod(t, ns, "coord-a", nil)

	a := start(t, ns, "coord-a")
	select {
	case <-a.rebuilt:
		t.Fatal("coord-a became leader without the chart's Lease")
	case <-time.After(3 * time.Second):
	}
	if err := k8sClient.Get(t.Context(), client.ObjectKeyFromObject(lease), lease); !apierrors.IsNotFound(err) {
		t.Errorf("Lease after 3 s without it: %v, want NotFound", err)
	}
}
