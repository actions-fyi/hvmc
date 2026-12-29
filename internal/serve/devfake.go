package serve

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
	"github.com/actions-fyi/hvmc/internal/agentclient"
	"github.com/actions-fyi/hvmc/internal/fake"
	"github.com/actions-fyi/hvmc/internal/ledger"
	"github.com/actions-fyi/hvmc/internal/podstats"
)

// DEV/CI ONLY. With --dev-fake-agents the leader runs the simulated agents
// of internal/fake in its own process and dials them in plaintext on
// loopback, so the chart can be installed and exercised on a cluster
// without a Hyper-V host (`ct install` on kind). Never enable it in
// production: no agent is authenticated.

// Dev scenario ConfigMap: when it exists, its scenario replaces the one
// derived from HostConfig; it is only read with --dev-fake-agents.
const (
	DevScenarioConfigMap = "hvmc-dev-scenario"
	DevScenarioKey       = "scenario.yaml"
)

// devHostTotal is the simulated host's memory unless the VMs need more.
const devHostTotal = 64 * fake.GiB

// devDefaultMargin is the CRD default of spec.defaultMargin.
const devDefaultMargin = 2 * fake.GiB

// devAgents runs one fake.Sim and a loopback gRPC server per agent.
type devAgents struct {
	mu      sync.Mutex
	sim     *fake.Sim
	servers map[string]*fake.Server
	// listen opens an agent's listener; net.Listen on loopback, replaced
	// in tests.
	listen func() (net.Listener, error)
	// applied is the scenario last applied, marshaled; applying the same
	// one again is a no-op, so a policy the coordinator proposed (pending)
	// or activated survives reconciles that do not change the scenario.
	applied []byte
}

func newDevAgents() *devAgents {
	return &devAgents{
		servers: map[string]*fake.Server{},
		listen:  func() (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") },
	}
}

// resolver returns the loopback address the named agent is served on.
func (d *devAgents) resolver() agentclient.Resolver {
	return func(_ context.Context, ep agentclient.Endpoint) (string, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		if srv, ok := d.servers[ep.Name]; ok {
			return srv.Addr().String(), nil
		}
		return "", fmt.Errorf("dev fake agents: no agent %q", ep.Name)
	}
}

// apply makes the simulation match sc: it creates or updates the Sim and
// serves every agent sc declares, stopping the others.
func (d *devAgents) apply(sc *fake.Scenario) error {
	data, err := sc.Marshal()
	if err != nil {
		return fmt.Errorf("dev fake agents: %w", err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sim != nil && string(data) == string(d.applied) {
		return nil
	}
	if d.sim == nil {
		sim, err := fake.New(sc)
		if err != nil {
			return fmt.Errorf("dev fake agents: %w", err)
		}
		d.sim = sim
	} else if err := d.sim.Apply(sc); err != nil {
		return fmt.Errorf("dev fake agents: %w", err)
	}
	want := map[string]bool{sc.Host.Name: true}
	for _, g := range sc.Guests {
		want[g.Name] = true
	}
	for name, srv := range d.servers {
		if !want[name] {
			srv.Stop()
			delete(d.servers, name)
		}
	}
	var errs []error
	for name := range want {
		if _, ok := d.servers[name]; !ok {
			errs = append(errs, d.serveLocked(name, name == sc.Host.Name))
		}
	}
	if err := errors.Join(errs...); err != nil {
		// Not recorded as applied, so the controller's retry serves the
		// agents that failed instead of taking it as unchanged.
		d.applied = nil
		return err
	}
	d.applied = data
	return nil
}

// serveLocked serves one agent on a fresh loopback port.
func (d *devAgents) serveLocked(name string, host bool) error {
	lis, err := d.listen()
	if err != nil {
		return err
	}
	var srv *fake.Server
	if host {
		srv = d.sim.ServeHost(lis)
	} else if srv, err = d.sim.ServeGuest(name, lis); err != nil {
		_ = lis.Close()
		return err
	}
	d.servers[name] = srv
	return nil
}

// activatePendingPolicy stands in for the operator running `hvmc agent
// policy sync` on the host: a policy the coordinator proposed becomes
// active, unless the scenario's host holds it pending.
func (d *devAgents) activatePendingPolicy() {
	d.mu.Lock()
	sim := d.sim
	d.mu.Unlock()
	if sim == nil {
		return
	}
	if sc := sim.Scenario(); sc.PendingPolicy != nil && !sc.Host.HoldPendingPolicy {
		_ = sim.ActivatePendingPolicy()
	}
}

// scenario returns the simulation's current state; nil before the first
// apply.
func (d *devAgents) scenario() *fake.Scenario {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sim == nil {
		return nil
	}
	return d.sim.Scenario()
}

// devPods stands in for the pod watch and the kubelets: every node runs the
// pods of the scenario, and its pod data is always fresh.
type devPods struct {
	dev  *devAgents
	sink podstats.Sink

	mu sync.Mutex
	hc *v1alpha1.HostConfig
}

func (p *devPods) Configure(hc *v1alpha1.HostConfig) {
	p.mu.Lock()
	p.hc = hc
	p.mu.Unlock()
	p.observe()
}

func (p *devPods) Poll(context.Context) { p.observe() }

func (p *devPods) observe() {
	p.mu.Lock()
	defer p.mu.Unlock()
	sc := p.dev.scenario()
	if p.hc == nil || sc == nil {
		return
	}
	for i := range p.hc.Spec.VMs {
		if vm := &p.hc.Spec.VMs[i]; vm.Node != "" {
			p.sink.Observe(ScenarioPods(sc, ledger.VMName(vm.Name), time.Now()))
			if vm.Policy != nil {
				p.sink.Observe(ScenarioCapacity(sc, ledger.VMName(vm.Name), vm.Policy.Max.Value(), time.Now()))
			}
		}
	}
}

func (p *devPods) Start(ctx context.Context) error {
	t := time.NewTicker(podstats.DefaultInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			p.observe()
		}
	}
}

// ScenarioPods is the observation of the scenario's pods on vm at the given
// time.
func ScenarioPods(sc *fake.Scenario, vm ledger.VMName, at time.Time) ledger.Observation {
	o := &ledger.PodObservation{VM: vm, ObservedAt: at}
	for _, pod := range sc.Pods {
		if pod.VM == string(vm) {
			o.Pods = append(o.Pods, ledger.PodUsage{Request: int64(pod.Request), WorkingSet: int64(pod.WorkingSet)})
		}
	}
	return ledger.Observation{Pods: o}
}

// ScenarioCapacity is the capacity vm's node reports at the given time: the
// scenario's nodeCapacity, or that of a kubelet that started at policyMax.
func ScenarioCapacity(sc *fake.Scenario, vm ledger.VMName, policyMax int64, at time.Time) ledger.Observation {
	c := &ledger.NodeCapacity{VM: vm, Bytes: policyMax, ReportedAt: at}
	for _, g := range sc.Guests {
		if g.VM != string(vm) {
			continue
		}
		c.Bytes = policyMax - int64(g.Offset)
		if g.NodeCapacity > 0 {
			c.Bytes = int64(g.NodeCapacity)
		}
	}
	return ledger.Observation{NodeCapacity: c}
}

func (d *devAgents) stop() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for name, srv := range d.servers {
		srv.Stop()
		delete(d.servers, name)
	}
}

// devScenario returns the scenario for hc: the dev scenario ConfigMap's if
// it exists, else one derived from hc in which every declared agent is
// healthy.
func devScenario(ctx context.Context, r client.Reader, namespace string, hc *v1alpha1.HostConfig) (*fake.Scenario, error) {
	var cm corev1.ConfigMap
	err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: DevScenarioConfigMap}, &cm)
	switch {
	case err == nil:
		sc, err := fake.ParseScenario([]byte(cm.Data[DevScenarioKey]))
		if err != nil {
			return nil, fmt.Errorf("ConfigMap %s key %s: %w", DevScenarioConfigMap, DevScenarioKey, err)
		}
		return sc, nil
	case client.IgnoreNotFound(err) != nil:
		return nil, fmt.Errorf("read ConfigMap %s: %w", DevScenarioConfigMap, err)
	}
	return derivedScenario(hc), nil
}

// derivedScenario simulates the host and VMs hc declares: every VM running
// at its base plus margin, half of its base in use, Windows guests with a
// page file as large as their memory.
func derivedScenario(hc *v1alpha1.HostConfig) *fake.Scenario {
	host := "host"
	if len(hc.Spec.Agents) > 0 {
		host = hc.Spec.Agents[0].Name
	}
	sc := &fake.Scenario{Host: fake.HostSpec{Name: host, Overhead: 2 * fake.GiB}}
	var sum fake.Bytes
	for i := range hc.Spec.VMs {
		vm := &hc.Spec.VMs[i]
		margin := int64(devDefaultMargin)
		if m := hc.Spec.DefaultMargin; m != nil {
			margin = m.Value()
		}
		if vm.Margin != nil {
			margin = vm.Margin.Value()
		}
		startup := fake.Bytes(vm.Base.Value() + margin)
		sum += startup
		spec := fake.VMSpec{Name: vm.Name, State: "Running", Startup: startup}
		if vm.Mode == v1alpha1.VMModeDynamic {
			spec.DynamicMemory = &fake.DynamicMemorySpec{Minimum: fake.Bytes(vm.Base.Value()), Maximum: startup, Buffer: 20}
		}
		sc.VMs = append(sc.VMs, spec)
		os := fake.OSLinux
		if vm.GuestOS == v1alpha1.GuestOSWindows {
			os = fake.OSWindows
		}
		g := fake.GuestSpec{Name: vm.Name, VM: vm.Name, OS: os, Total: startup, Used: fake.Bytes(vm.Base.Value() / 2)}
		if os == fake.OSWindows {
			g.PageFile = startup
		}
		sc.Guests = append(sc.Guests, g)
	}
	sc.Host.Total = max(devHostTotal, sum+sc.Host.Overhead+8*fake.GiB)
	return sc
}
