package agentclient_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
	"github.com/actions-fyi/hvmc/internal/agentclient"
	"github.com/actions-fyi/hvmc/internal/ledger"
)

const entriesNS = "hvmc-system"

// fakeStates is an AgentStates with settable states.
type fakeStates struct {
	mu     sync.Mutex
	states map[string]ledger.AgentState
	ch     chan struct{}
}

func newFakeStates() *fakeStates {
	return &fakeStates{states: map[string]ledger.AgentState{}, ch: make(chan struct{}, 1)}
}

func (f *fakeStates) set(agent string, s ledger.AgentState) {
	f.mu.Lock()
	f.states[agent] = s
	f.mu.Unlock()
	select {
	case f.ch <- struct{}{}:
	default:
	}
}

func (f *fakeStates) Statuses() []agentclient.AgentStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]agentclient.AgentStatus, 0, len(f.states))
	for name, s := range f.states {
		out = append(out, agentclient.AgentStatus{Name: name, State: s})
	}
	return out
}

func (f *fakeStates) Subscribe() (<-chan struct{}, func()) { return f.ch, func() {} }

// fakeDNS is a LookupIPFunc answering from a settable table.
type fakeDNS struct {
	mu    sync.Mutex
	hosts map[string][]string
}

func (d *fakeDNS) set(host string, ips ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.hosts == nil {
		d.hosts = map[string][]string{}
	}
	d.hosts[host] = ips
}

func (d *fakeDNS) lookup(_ context.Context, host string) ([]net.IP, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	ips, ok := d.hosts[host]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	out := make([]net.IP, 0, len(ips))
	for _, ip := range ips {
		out = append(out, net.ParseIP(ip))
	}
	return out, nil
}

// entriesHostConfig declares one agent per address source: the host agent
// by dnsName, vm-a through its node, vm-b by guest dnsName and vm-c by an
// address override.
func entriesHostConfig() *v1alpha1.HostConfig {
	return &v1alpha1.HostConfig{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.HostConfigName, UID: types.UID("hc-uid")},
		Spec: v1alpha1.HostConfigSpec{
			Agents: []v1alpha1.AgentSpec{{Name: "host", DNSName: "hyperv-01.example.com", Port: 9555}},
			VMs: []v1alpha1.VMSpec{
				{Name: "vm-a", Node: "node-1"},
				{Name: "vm-b", GuestAgent: &v1alpha1.GuestAgentSpec{DNSName: "vm-b.example.com"}},
				{Name: "vm-c", GuestAgent: &v1alpha1.GuestAgentSpec{DNSName: "vm-c.example.com", Address: "192.0.2.30"}},
			},
		},
	}
}

func entriesScheme(t *testing.T) *k8sruntime.Scheme {
	t.Helper()
	s := k8sruntime.NewScheme()
	must(t, clientgoscheme.AddToScheme(s))
	must(t, v1alpha1.AddToScheme(s))
	return s
}

func nodeWithIP(name, ip string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}},
	}
}

type entriesEnv struct {
	t       *testing.T
	ctx     context.Context
	c       client.Client
	states  *fakeStates
	dns     *fakeDNS
	entries *agentclient.ServiceEntries
}

func newEntriesEnv(t *testing.T) *entriesEnv {
	t.Helper()
	c := clientfake.NewClientBuilder().WithScheme(entriesScheme(t)).WithObjects(nodeWithIP("node-1", "10.0.0.11")).Build()
	e := &entriesEnv{t: t, ctx: t.Context(), c: c, states: newFakeStates(), dns: &fakeDNS{}}
	e.dns.set("hyperv-01.example.com", "192.0.2.1")
	e.dns.set("vm-b.example.com", "192.0.2.21", "192.0.2.20", "2001:db8::1", "127.0.0.1", "169.254.0.1")
	e.entries = &agentclient.ServiceEntries{Client: c, Namespace: entriesNS, States: e.states, LookupIP: e.dns.lookup}
	return e
}

func (e *entriesEnv) slice(name string) *discoveryv1.EndpointSlice {
	e.t.Helper()
	var s discoveryv1.EndpointSlice
	must(e.t, e.c.Get(e.ctx, types.NamespacedName{Namespace: entriesNS, Name: name}, &s))
	return &s
}

// addrs returns the addresses of a slice's endpoints.
func (e *entriesEnv) addrs(name string) []string {
	e.t.Helper()
	var out []string
	for _, ep := range e.slice(name).Endpoints {
		out = append(out, ep.Addresses...)
	}
	return out
}

// conditions returns the conditions of a slice's first endpoint.
func (e *entriesEnv) conditions(name string) (ready, serving bool) {
	e.t.Helper()
	eps := e.slice(name).Endpoints
	if len(eps) == 0 {
		e.t.Fatalf("EndpointSlice %s has no endpoints", name)
	}
	c := eps[0].Conditions
	if c.Ready == nil || c.Serving == nil || c.Terminating != nil {
		e.t.Fatalf("EndpointSlice %s conditions = %+v", name, c)
	}
	return *c.Ready, *c.Serving
}

func (e *entriesEnv) names() (svcs, slices []string) {
	e.t.Helper()
	var sl corev1.ServiceList
	must(e.t, e.c.List(e.ctx, &sl, client.InNamespace(entriesNS)))
	for _, s := range sl.Items {
		svcs = append(svcs, s.Name)
	}
	var el discoveryv1.EndpointSliceList
	must(e.t, e.c.List(e.ctx, &el, client.InNamespace(entriesNS)))
	for _, s := range el.Items {
		slices = append(slices, s.Name)
	}
	return svcs, slices
}

func TestServiceEntriesPublishesEveryAgent(t *testing.T) {
	e := newEntriesEnv(t)
	hc := entriesHostConfig()
	must(t, e.entries.Reconcile(e.ctx, hc))

	want := []string{"hvmc-guest-vm-a", "hvmc-guest-vm-b", "hvmc-guest-vm-c", "hvmc-host-agent"}
	svcs, slices := e.names()
	if diff := cmp.Diff(want, svcs); diff != "" {
		t.Errorf("Services (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(want, slices); diff != "" {
		t.Errorf("EndpointSlices (-want +got):\n%s", diff)
	}

	var svc corev1.Service
	must(t, e.c.Get(e.ctx, types.NamespacedName{Namespace: entriesNS, Name: "hvmc-host-agent"}, &svc))
	if svc.Spec.Selector != nil || svc.Labels[agentclient.MetricsLabel] != "true" || svc.Labels[agentclient.AgentLabel] != "host" {
		t.Errorf("host Service = %+v", svc.ObjectMeta)
	}
	wantPorts := []corev1.ServicePort{
		{Name: "grpc", Protocol: corev1.ProtocolTCP, Port: 9555, TargetPort: svc.Spec.Ports[0].TargetPort},
		{Name: "metrics", Protocol: corev1.ProtocolTCP, Port: 9090, TargetPort: svc.Spec.Ports[1].TargetPort},
	}
	if diff := cmp.Diff(wantPorts, svc.Spec.Ports); diff != "" || svc.Spec.Ports[0].TargetPort.IntValue() != 9555 {
		t.Errorf("host Service ports (-want +got):\n%s", diff)
	}
	wantOwner := []metav1.OwnerReference{{APIVersion: "hvmc.fax.fyi/v1alpha1", Kind: "HostConfig", Name: "default", UID: "hc-uid"}}
	if diff := cmp.Diff(wantOwner, svc.OwnerReferences); diff != "" {
		t.Errorf("host Service owners (-want +got):\n%s", diff)
	}

	s := e.slice("hvmc-guest-vm-a")
	if s.AddressType != discoveryv1.AddressTypeIPv4 || s.Labels[discoveryv1.LabelManagedBy] != "hvmc.fax.fyi" ||
		s.Labels[discoveryv1.LabelServiceName] != "hvmc-guest-vm-a" || len(s.Ports) != 2 || *s.Ports[0].Port != 9443 || *s.Ports[1].Port != 9090 {
		t.Errorf("vm-a EndpointSlice = %+v", s)
	}
	if diff := cmp.Diff(wantOwner, s.OwnerReferences); diff != "" {
		t.Errorf("vm-a EndpointSlice owners (-want +got):\n%s", diff)
	}

	for name, want := range map[string][]string{
		"hvmc-host-agent": {"192.0.2.1"},                // dnsName
		"hvmc-guest-vm-a": {"10.0.0.11"},                // Node InternalIP
		"hvmc-guest-vm-b": {"192.0.2.20", "192.0.2.21"}, // guest dnsName: IPv4, no loopback or link-local, sorted
		"hvmc-guest-vm-c": {"192.0.2.30"},               // address override
	} {
		if diff := cmp.Diff(want, e.addrs(name)); diff != "" {
			t.Errorf("%s addresses (-want +got):\n%s", name, diff)
		}
	}
}

func TestServiceEntriesCapAddresses(t *testing.T) {
	e := newEntriesEnv(t)
	var many []string
	for i := range agentclient.MaxAgentAddresses + 4 {
		many = append(many, fmt.Sprintf("192.0.2.%d", 100+i))
	}
	e.dns.set("vm-b.example.com", many...)
	must(t, e.entries.Reconcile(e.ctx, entriesHostConfig()))
	if got := e.addrs("hvmc-guest-vm-b"); !cmp.Equal(got, many[:agentclient.MaxAgentAddresses]) {
		t.Errorf("vm-b addresses = %v, want the first %d", got, agentclient.MaxAgentAddresses)
	}
}

func TestServiceEntriesConditionsFollowHealth(t *testing.T) {
	e := newEntriesEnv(t)
	hc := entriesHostConfig()
	for _, tc := range []struct {
		state          ledger.AgentState
		ready, serving bool
	}{
		{ledger.AgentUnknown, false, false},
		{ledger.AgentReady, true, true},
		{ledger.AgentDegraded, false, true},
		{ledger.AgentUnreachable, false, false},
	} {
		e.states.set("vm-a", tc.state)
		must(t, e.entries.Reconcile(e.ctx, hc))
		if ready, serving := e.conditions("hvmc-guest-vm-a"); ready != tc.ready || serving != tc.serving {
			t.Errorf("%s: ready, serving = %v, %v; want %v, %v", tc.state, ready, serving, tc.ready, tc.serving)
		}
	}
}

func TestServiceEntriesAddressesFollowChanges(t *testing.T) {
	e := newEntriesEnv(t)
	hc := entriesHostConfig()
	must(t, e.entries.Reconcile(e.ctx, hc))

	// The Node's InternalIP and a DNS answer change.
	var node corev1.Node
	must(t, e.c.Get(e.ctx, types.NamespacedName{Name: "node-1"}, &node))
	node.Status.Addresses[0].Address = "10.0.0.12"
	must(t, e.c.Status().Update(e.ctx, &node))
	e.dns.set("hyperv-01.example.com", "192.0.2.2")
	must(t, e.entries.Reconcile(e.ctx, hc))
	if got := e.addrs("hvmc-guest-vm-a"); !cmp.Equal(got, []string{"10.0.0.12"}) {
		t.Errorf("vm-a addresses after the Node moved = %v", got)
	}
	if got := e.addrs("hvmc-host-agent"); !cmp.Equal(got, []string{"192.0.2.2"}) {
		t.Errorf("host addresses after DNS changed = %v", got)
	}

	// A failed lookup keeps the last addresses and is reported; the other
	// agents are still written.
	e.dns.set("vm-b.example.com") // no addresses
	e.states.set("vm-c", ledger.AgentReady)
	if err := e.entries.Reconcile(e.ctx, hc); err == nil {
		t.Error("Reconcile() with an unresolvable agent = nil")
	}
	if got := e.addrs("hvmc-guest-vm-b"); !cmp.Equal(got, []string{"192.0.2.20", "192.0.2.21"}) {
		t.Errorf("vm-b addresses after a failed lookup = %v, want the last ones", got)
	}
	if ready, _ := e.conditions("hvmc-guest-vm-c"); !ready {
		t.Error("vm-c not updated while vm-b failed to resolve")
	}
}

func TestServiceEntriesPrunesAndRemoves(t *testing.T) {
	e := newEntriesEnv(t)
	hc := entriesHostConfig()
	must(t, e.entries.Reconcile(e.ctx, hc))
	// An unrelated Service in the namespace is left alone.
	must(t, e.c.Create(e.ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: entriesNS, Name: "hvmc-metrics"}}))

	hc.Spec.VMs = hc.Spec.VMs[:1] // vm-b and vm-c are no longer declared
	must(t, e.entries.Reconcile(e.ctx, hc))
	svcs, slices := e.names()
	if want := []string{"hvmc-guest-vm-a", "hvmc-host-agent", "hvmc-metrics"}; !cmp.Equal(svcs, want) {
		t.Errorf("Services after removing VMs = %v, want %v", svcs, want)
	}
	if want := []string{"hvmc-guest-vm-a", "hvmc-host-agent"}; !cmp.Equal(slices, want) {
		t.Errorf("EndpointSlices after removing VMs = %v, want %v", slices, want)
	}

	must(t, e.entries.Reconcile(e.ctx, nil)) // HostConfig deleted
	svcs, slices = e.names()
	if !cmp.Equal(svcs, []string{"hvmc-metrics"}) || len(slices) != 0 {
		t.Errorf("after HostConfig deletion: Services %v, EndpointSlices %v", svcs, slices)
	}
}

func TestServiceEntriesRefuseDuplicateNames(t *testing.T) {
	e := newEntriesEnv(t)
	hc := entriesHostConfig()
	hc.Spec.VMs = append(hc.Spec.VMs, v1alpha1.VMSpec{Name: "host", GuestAgent: &v1alpha1.GuestAgentSpec{Address: "192.0.2.99"}})
	if err := e.entries.Reconcile(e.ctx, hc); !errors.Is(err, agentclient.ErrDuplicateAgent) {
		t.Fatalf("Reconcile(duplicate names) = %v, want ErrDuplicateAgent", err)
	}
	if svcs, slices := e.names(); len(svcs)+len(slices) != 0 {
		t.Errorf("objects written for a refused HostConfig: %v, %v", svcs, slices)
	}
}

func TestServiceEntriesStartFollowsHealth(t *testing.T) {
	e := newEntriesEnv(t)
	startEntries(t, e.entries)
	e.entries.Configure(entriesHostConfig())
	eventually(t, "vm-a published", func() bool { return len(e.trySlice("hvmc-guest-vm-a")) == 1 })
	e.states.set("vm-a", ledger.AgentReady)
	eventually(t, "vm-a ready", func() bool {
		eps := e.trySlice("hvmc-guest-vm-a")
		return len(eps) == 1 && eps[0].Conditions.Ready != nil && *eps[0].Conditions.Ready
	})
	e.entries.Configure(nil)
	eventually(t, "everything removed", func() bool { svcs, slices := e.names(); return len(svcs)+len(slices) == 0 })
}

// trySlice returns the endpoints of a slice, nil while it does not exist.
func (e *entriesEnv) trySlice(name string) []discoveryv1.Endpoint {
	var s discoveryv1.EndpointSlice
	if err := e.c.Get(e.ctx, types.NamespacedName{Namespace: entriesNS, Name: name}, &s); err != nil {
		return nil
	}
	return s.Endpoints
}

// startEntries runs entries.Start until the test ends and fails the test if
// Start returns an error.
func startEntries(t *testing.T, entries *agentclient.ServiceEntries) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- entries.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("ServiceEntries.Start() = %v", err)
		}
	})
}

func TestServiceEntriesConfigureForgetsRemovedAgents(t *testing.T) {
	e := newEntriesEnv(t)
	hc := entriesHostConfig()
	e.entries.Configure(hc)
	must(t, e.entries.Reconcile(e.ctx, hc))

	// vm-b is removed, its DNS name stops resolving, and it is declared
	// again: it must not come back with the addresses it had before.
	removed := hc.DeepCopy()
	removed.Spec.VMs = nil
	for _, v := range hc.Spec.VMs {
		if v.Name != "vm-b" {
			removed.Spec.VMs = append(removed.Spec.VMs, v)
		}
	}
	e.entries.Configure(removed)
	must(t, e.entries.Reconcile(e.ctx, removed))
	e.dns.set("vm-b.example.com") // no addresses
	e.entries.Configure(hc)
	if err := e.entries.Reconcile(e.ctx, hc); err == nil {
		t.Error("Reconcile() with an unresolvable agent = nil")
	}
	if got := e.addrs("hvmc-guest-vm-b"); len(got) != 0 {
		t.Errorf("vm-b addresses after it was removed and declared again = %v, want none", got)
	}
}
