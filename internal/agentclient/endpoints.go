package agentclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/matfax/hvmc/api/v1alpha1"
	"github.com/matfax/hvmc/internal/ledger"
)

// Names and labels of the agent service entries (DESIGN §4.7).
const (
	// HostServiceName is the Service and EndpointSlice of the host agent.
	HostServiceName = "hvmc-host-agent"
	// GuestServicePrefix precedes the VM name in a guest agent's Service and
	// EndpointSlice name.
	GuestServicePrefix = "hvmc-guest-"
	// ServiceEntriesManager is the value of the EndpointSlice managed-by
	// label (discoveryv1.LabelManagedBy).
	ServiceEntriesManager = "hvmc.fax.fyi"
	// AgentLabel names the agent a Service or EndpointSlice belongs to; it
	// marks the objects ServiceEntries manages.
	AgentLabel = "hvmc.fax.fyi/agent"
	// MetricsLabel on a Service selects it for the ServiceMonitor (§11).
	MetricsLabel = "hvmc.fax.fyi/metrics"
	// PortGRPC and PortMetrics name the agent's mTLS and health ports.
	PortGRPC    = "grpc"
	PortMetrics = "metrics"
	// DefaultMetricsPort is the agents' plain-HTTP health and metrics port.
	DefaultMetricsPort int32 = 9090
	// MaxAgentAddresses caps the addresses of one agent's EndpointSlice:
	// the first ones in sorted order are kept. An agent is one machine; the
	// cap only bounds what a DNS answer can put into the slice.
	MaxAgentAddresses = 16
)

// ServiceName returns the name of an agent's Service and EndpointSlice:
// HostServiceName for the host agent, GuestServicePrefix + the VM name for a
// guest agent.
func ServiceName(ep Endpoint) string {
	if ep.Role == RoleHost {
		return HostServiceName
	}
	return GuestServicePrefix + ep.Name
}

// AgentStates is the health of the agents, as the Tracker reports it.
type AgentStates interface {
	Statuses() []AgentStatus
	Subscribe() (<-chan struct{}, func())
}

// LookupIPFunc resolves a DNS name to its IPv4 addresses.
type LookupIPFunc func(ctx context.Context, host string) ([]net.IP, error)

// ServiceEntries publishes every agent HostConfig declares as a selectorless
// Service plus EndpointSlice in the release namespace (DESIGN §4.7), owned
// by HostConfig. The EndpointSlice holds the agent's IPv4 addresses (the
// address override, the Node's InternalIP of a node-mapped VM, else its
// dnsName resolved) and conditions from the tracker. It is a leader-only
// manager.Runnable: Configure hands it the current HostConfig; Start keeps
// the objects current as health changes and addresses move.
type ServiceEntries struct {
	// Client writes Services and EndpointSlices in Namespace and reads
	// Nodes; its scheme must include corev1 and discoveryv1.
	Client client.Client
	// Namespace is the release namespace.
	Namespace string
	// States supplies the agents' health; nil marks every endpoint not
	// ready and not serving.
	States AgentStates
	// LookupIP resolves dnsNames; nil means the system resolver (IPv4).
	LookupIP LookupIPFunc
	// Interval is how often Start re-applies the objects, so resolved
	// addresses and Node InternalIPs stay current; 0 means
	// DefaultCheckInterval.
	Interval time.Duration
	// DebugErrors logs Start's publishing errors at debug level instead
	// of as errors: with dev fake agents, missing Nodes and unresolvable
	// names are expected.
	DebugErrors bool

	mu         sync.Mutex
	hc         *v1alpha1.HostConfig
	configured bool
	kick       chan struct{}
	lastGood   map[string][]string // per agent: the last resolved addresses
}

// Configure sets the HostConfig to publish; nil removes every object (the
// HostConfig was deleted). Start applies it.
//
// It forgets the last resolved addresses of agents hc no longer declares,
// so an agent declared again later starts without stale addresses.
func (s *ServiceEntries) Configure(hc *v1alpha1.HostConfig) {
	s.mu.Lock()
	s.hc, s.configured = hc.DeepCopy(), true
	declared := map[string]bool{}
	if hc != nil {
		for _, ep := range Endpoints(hc) {
			declared[ep.Name] = true
		}
	}
	for name := range s.lastGood {
		if !declared[name] {
			delete(s.lastGood, name)
		}
	}
	kick := s.kickLocked()
	s.mu.Unlock()
	select {
	case kick <- struct{}{}:
	default:
	}
}

func (s *ServiceEntries) kickLocked() chan struct{} {
	if s.kick == nil {
		s.kick = make(chan struct{}, 1)
	}
	return s.kick
}

// NeedLeaderElection implements manager.LeaderElectionRunnable: only the
// leader writes the objects.
func (s *ServiceEntries) NeedLeaderElection() bool { return true }

// Start applies the configured HostConfig whenever it changes, an agent's
// health changes, and every Interval, until ctx is done. Errors are logged
// and retried on the next pass.
func (s *ServiceEntries) Start(ctx context.Context) error {
	s.mu.Lock()
	kick := s.kickLocked()
	s.mu.Unlock()
	var changed <-chan struct{}
	if s.States != nil {
		ch, cancel := s.States.Subscribe()
		defer cancel()
		changed = ch
	}
	interval := s.Interval
	if interval <= 0 {
		interval = DefaultCheckInterval
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-kick:
		case <-changed:
		case <-tick.C:
		}
		s.mu.Lock()
		hc, configured := s.hc, s.configured
		s.mu.Unlock()
		if !configured {
			continue
		}
		if err := s.Reconcile(ctx, hc); err != nil && ctx.Err() == nil {
			if s.DebugErrors {
				log.FromContext(ctx).V(1).Info("publishing agent service entries failed", "error", err.Error())
			} else {
				log.FromContext(ctx).Error(err, "publishing agent service entries failed")
			}
		}
	}
}

// Reconcile makes the Services and EndpointSlices match hc once: one pair
// per declared agent, owned by hc; objects of agents hc no longer declares
// are deleted, and with a nil hc every object is. A HostConfig whose agents
// share a name is refused with ErrDuplicateAgent and changes nothing. An
// agent whose address cannot be resolved keeps its last addresses (none
// before the first success); the error is returned after every other agent
// has been written.
func (s *ServiceEntries) Reconcile(ctx context.Context, hc *v1alpha1.HostConfig) error {
	if hc == nil {
		return s.prune(ctx, nil)
	}
	eps := Endpoints(hc)
	if err := checkNames(eps); err != nil {
		return err
	}
	states := s.states()
	owner := hostConfigRef(hc)
	keep := make(map[string]bool, len(eps))
	var errs []error
	for _, ep := range eps {
		name := ServiceName(ep)
		keep[name] = true
		addrs, err := s.addresses(ctx, ep)
		if err != nil {
			errs = append(errs, err)
		}
		if err := s.writeService(ctx, owner, ep); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := s.writeSlice(ctx, owner, ep, addrs, states[ep.Name]); err != nil {
			errs = append(errs, err)
		}
	}
	if err := s.prune(ctx, keep); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (s *ServiceEntries) states() map[string]ledger.AgentState {
	out := map[string]ledger.AgentState{}
	if s.States == nil {
		return out
	}
	for _, st := range s.States.Statuses() {
		out[st.Name] = st.State
	}
	return out
}

// endpointConditions maps an agent's state to its endpoint conditions:
// ready only when Ready; serving while the agent answers (Ready or
// Degraded), so its metrics are still scraped.
func endpointConditions(state ledger.AgentState) (ready, serving bool) {
	switch state {
	case ledger.AgentReady:
		return true, true
	case ledger.AgentDegraded:
		return false, true
	default: // Unreachable, Unknown
		return false, false
	}
}

// addresses returns the agent's IPv4 addresses, sorted, without loopback
// and link-local ones (EndpointSlices refuse them), at most
// MaxAgentAddresses. When none can be
// determined, it returns the last addresses it found for the agent with the
// error.
func (s *ServiceEntries) addresses(ctx context.Context, ep Endpoint) ([]string, error) {
	addrs, err := s.resolve(ctx, ep)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastGood == nil {
		s.lastGood = map[string][]string{}
	}
	if err != nil {
		return s.lastGood[ep.Name], fmt.Errorf("agent %s: address: %w", ep.Name, err)
	}
	s.lastGood[ep.Name] = addrs
	return addrs, nil
}

func (s *ServiceEntries) resolve(ctx context.Context, ep Endpoint) ([]string, error) {
	host, err := AgentHost(ctx, s.Client, ep)
	if err != nil {
		return nil, err
	}
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		lookup := s.LookupIP
		if lookup == nil {
			lookup = systemLookupIP
		}
		if ips, err = lookup(ctx, host); err != nil {
			return nil, err
		}
	}
	var out []string
	for _, ip := range ips {
		// EndpointSlices refuse loopback and link-local addresses.
		if v4 := ip.To4(); v4 != nil && !v4.IsLoopback() && !v4.IsLinkLocalUnicast() {
			out = append(out, v4.String())
		}
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) == 0 {
		return nil, fmt.Errorf("%s has no usable IPv4 address (loopback and link-local are not allowed)", host)
	}
	return out[:min(len(out), MaxAgentAddresses)], nil
}

func systemLookupIP(ctx context.Context, host string) ([]net.IP, error) {
	return net.DefaultResolver.LookupIP(ctx, "ip4", host)
}

func (s *ServiceEntries) writeService(ctx context.Context, owner metav1.OwnerReference, ep Endpoint) error {
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: ServiceName(ep)}}
	_, err := controllerutil.CreateOrUpdate(ctx, s.Client, svc, func() error {
		setLabels(&svc.ObjectMeta, map[string]string{AgentLabel: ep.Name, MetricsLabel: "true"})
		ensureOwner(&svc.ObjectMeta, owner)
		svc.Spec.Selector = nil
		svc.Spec.Ports = []corev1.ServicePort{
			servicePort(PortGRPC, portOrDefault(ep.Port)),
			servicePort(PortMetrics, DefaultMetricsPort),
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("agent %s: Service %s: %w", ep.Name, svc.Name, err)
	}
	return nil
}

func servicePort(name string, port int32) corev1.ServicePort {
	return corev1.ServicePort{Name: name, Protocol: corev1.ProtocolTCP, Port: port, TargetPort: intstr.FromInt32(port)}
}

func (s *ServiceEntries) writeSlice(ctx context.Context, owner metav1.OwnerReference, ep Endpoint, addrs []string, state ledger.AgentState) error {
	name := ServiceName(ep)
	slice := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: name}}
	ready, serving := endpointConditions(state)
	_, err := controllerutil.CreateOrUpdate(ctx, s.Client, slice, func() error {
		setLabels(&slice.ObjectMeta, map[string]string{
			AgentLabel:                   ep.Name,
			discoveryv1.LabelServiceName: name,
			discoveryv1.LabelManagedBy:   ServiceEntriesManager,
		})
		ensureOwner(&slice.ObjectMeta, owner)
		slice.AddressType = discoveryv1.AddressTypeIPv4
		slice.Ports = []discoveryv1.EndpointPort{
			endpointPort(PortGRPC, portOrDefault(ep.Port)),
			endpointPort(PortMetrics, DefaultMetricsPort),
		}
		slice.Endpoints = make([]discoveryv1.Endpoint, 0, len(addrs))
		for _, a := range addrs {
			slice.Endpoints = append(slice.Endpoints, discoveryv1.Endpoint{
				Addresses:  []string{a},
				Conditions: discoveryv1.EndpointConditions{Ready: &ready, Serving: &serving},
			})
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("agent %s: EndpointSlice %s: %w", ep.Name, name, err)
	}
	return nil
}

func endpointPort(name string, port int32) discoveryv1.EndpointPort {
	proto := corev1.ProtocolTCP
	return discoveryv1.EndpointPort{Name: &name, Protocol: &proto, Port: &port}
}

// prune deletes the managed Services and EndpointSlices whose names are
// not in keep (all of them for a nil keep).
func (s *ServiceEntries) prune(ctx context.Context, keep map[string]bool) error {
	opts := []client.ListOption{client.InNamespace(s.Namespace), client.HasLabels{AgentLabel}}
	var svcs corev1.ServiceList
	if err := s.Client.List(ctx, &svcs, opts...); err != nil {
		return fmt.Errorf("list agent Services: %w", err)
	}
	var eps discoveryv1.EndpointSliceList
	if err := s.Client.List(ctx, &eps, opts...); err != nil {
		return fmt.Errorf("list agent EndpointSlices: %w", err)
	}
	var errs []error
	for i := range svcs.Items {
		if o := &svcs.Items[i]; !keep[o.Name] {
			errs = append(errs, client.IgnoreNotFound(s.Client.Delete(ctx, o)))
		}
	}
	for i := range eps.Items {
		if o := &eps.Items[i]; !keep[o.Name] {
			errs = append(errs, client.IgnoreNotFound(s.Client.Delete(ctx, o)))
		}
	}
	return errors.Join(errs...)
}

// setLabels sets want on m, keeping other labels.
func setLabels(m *metav1.ObjectMeta, want map[string]string) {
	if m.Labels == nil {
		m.Labels = map[string]string{}
	}
	for k, v := range want {
		m.Labels[k] = v
	}
}

// ensureOwner adds owner to m unless m already references it.
func ensureOwner(m *metav1.ObjectMeta, owner metav1.OwnerReference) {
	if !slices.ContainsFunc(m.OwnerReferences, func(r metav1.OwnerReference) bool { return r.UID == owner.UID }) {
		m.OwnerReferences = append(m.OwnerReferences, owner)
	}
}

// hostConfigRef returns an owner reference to hc. It is not a controller
// reference and does not block owner deletion, so writing it needs no
// permission on HostConfig finalizers (as the PKI's references).
func hostConfigRef(hc *v1alpha1.HostConfig) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: v1alpha1.GroupVersion.String(),
		Kind:       "HostConfig",
		Name:       hc.Name,
		UID:        hc.UID,
	}
}
