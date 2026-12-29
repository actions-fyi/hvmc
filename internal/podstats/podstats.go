// Package podstats reports the pods on every managed node to the ledger
// (DESIGN §4.8): their memory requests from a cluster-wide pod watch and
// their working sets from each node's kubelet. It only observes; what the
// numbers mean is up to the ledger (§3.1).
package podstats

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-helpers/resource"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
	"github.com/actions-fyi/hvmc/internal/ledger"
)

const (
	// DefaultInterval is the time between two kubelet readings of a node.
	DefaultInterval = 10 * time.Second
	// DefaultTimeout bounds one reading of a node, including the wait for
	// the pod watch to sync. It is shorter than DefaultInterval, so a hung
	// kubelet does not delay the next reading of the others.
	DefaultTimeout = 8 * time.Second
)

// ResourceRAM is the extended resource whose limit makes a pod hold a lease.
const ResourceRAM corev1.ResourceName = "hvmc.fax.fyi/ram"

// LeaseName is the name of the MemoryLease of the pod with the given UID.
func LeaseName(uid types.UID) string { return "pod-" + string(uid) }

// PodLister lists the pods bound to a node. It fails while the watch behind
// it has not synced.
type PodLister interface {
	OnNode(ctx context.Context, node string) ([]corev1.Pod, error)
}

// UsageReader reads the working sets of the pods running on a node.
type UsageReader interface {
	WorkingSets(ctx context.Context, node string) (WorkingSets, error)
}

// CapacityReader reads the memory capacity a node reports in its status.
type CapacityReader interface {
	// MemoryCapacity returns the capacity and when kubelet last reported the
	// node's status.
	MemoryCapacity(ctx context.Context, node string) (int64, time.Time, error)
}

// WorkingSets are bytes by pod UID, as the kubelet reports it: a static pod
// has the UID of its manifest, not of its mirror pod.
type WorkingSets map[types.UID]int64

// Sink receives the observations; the ledger in production.
type Sink interface {
	Observe(o ledger.Observation)
}

// Options configure a Collector. Interval, Timeout and Now are optional.
type Options struct {
	Pods  PodLister
	Usage UsageReader
	Nodes CapacityReader
	Sink  Sink
	Log   logr.Logger
	// Interval and Timeout default to DefaultInterval and DefaultTimeout.
	Interval time.Duration
	Timeout  time.Duration
	// Now defaults to time.Now.
	Now func() time.Time
}

// Collector observes the pods of every VM that HostConfig maps to a node.
type Collector struct {
	o Options
	// kick asks Start for work before the next tick.
	kick chan struct{}

	mu    sync.Mutex
	nodes map[ledger.VMName]*nodeState
}

// nodeState is what is known about one VM's node.
type nodeState struct {
	node string
	// sending serializes list + Observe, so an older pod list never
	// replaces a newer one in the ledger.
	sending sync.Mutex

	// The fields below are guarded by Collector.mu.
	usage  WorkingSets
	readAt time.Time // zero before the first reading
	// changed: pods on the node changed since they were last sent.
	changed bool
	failing bool
}

// NewCollector returns a Collector without nodes; Configure sets them.
func NewCollector(o Options) *Collector {
	if o.Interval <= 0 {
		o.Interval = DefaultInterval
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Collector{o: o, kick: make(chan struct{}, 1), nodes: map[ledger.VMName]*nodeState{}}
}

// Configure sets the nodes to observe from hc; nil observes none. A new node
// is read right away once Start runs.
func (c *Collector) Configure(hc *v1alpha1.HostConfig) {
	next := map[ledger.VMName]*nodeState{}
	c.mu.Lock()
	defer c.mu.Unlock()
	if hc != nil {
		for i := range hc.Spec.VMs {
			vm := &hc.Spec.VMs[i]
			if vm.Node == "" {
				continue
			}
			name := ledger.VMName(vm.Name)
			if s, ok := c.nodes[name]; ok && s.node == vm.Node {
				next[name] = s
				continue
			}
			next[name] = &nodeState{node: vm.Node}
		}
	}
	c.nodes = next
	c.wake()
}

// PodsChanged tells the collector that the pods on node changed: a bound pod
// counts before the kubelet reports it.
func (c *Collector) PodsChanged(node string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.nodes {
		if s.node == node {
			s.changed = true
			c.wake()
		}
	}
}

func (c *Collector) wake() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// Start reads every node each interval, and sends a node's pods again as soon
// as they change, until ctx is done. The two run side by side, so a kubelet
// that hangs does not hold up the pods of other nodes.
func (c *Collector) Start(ctx context.Context) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() {
		tick := time.NewTicker(c.o.Interval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				c.Poll(ctx)
			}
		}
	})
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-c.kick:
			c.catchUp(ctx)
		}
	}
}

// Poll reads every node once and returns when all readings have ended. A
// node that fails sends nothing: its data in the ledger turns stale, or stays
// missing.
func (c *Collector) Poll(ctx context.Context) {
	c.each(ctx, func(*nodeState) bool { return true }, c.read)
}

// catchUp reads the nodes that were never tried and sends the changed pods of
// the others.
func (c *Collector) catchUp(ctx context.Context) {
	c.each(ctx, func(s *nodeState) bool { return s.readAt.IsZero() && !s.failing }, c.read)
	c.each(ctx, func(s *nodeState) bool { return s.changed && !s.readAt.IsZero() }, c.send)
}

// each runs f concurrently, each with its own timeout, for the nodes want
// selects, and logs when a node starts or stops failing.
func (c *Collector) each(ctx context.Context, want func(*nodeState) bool, f func(context.Context, ledger.VMName, *nodeState) error) {
	c.mu.Lock()
	nodes := maps.Clone(c.nodes)
	maps.DeleteFunc(nodes, func(_ ledger.VMName, s *nodeState) bool { return !want(s) })
	c.mu.Unlock()
	var wg sync.WaitGroup
	for vm, s := range nodes {
		wg.Go(func() {
			nctx, cancel := context.WithTimeout(ctx, c.o.Timeout)
			defer cancel()
			err := f(nctx, vm, s)
			if ctx.Err() != nil {
				return
			}
			c.mu.Lock()
			was := s.failing
			s.failing = err != nil
			c.mu.Unlock()
			switch {
			case err != nil && !was:
				c.o.Log.Error(err, "reading pod data failed", "vm", vm, "node", s.node)
			case err == nil && was:
				c.o.Log.Info("reading pod data works again", "vm", vm, "node", s.node)
			}
		})
	}
	wg.Wait()
}

// read reads the node's capacity and pods; one failing does not keep the
// other from the ledger.
func (c *Collector) read(ctx context.Context, vm ledger.VMName, s *nodeState) error {
	return errors.Join(c.readCapacity(ctx, vm, s), c.readPods(ctx, vm, s))
}

func (c *Collector) readCapacity(ctx context.Context, vm ledger.VMName, s *nodeState) error {
	n, at, err := c.o.Nodes.MemoryCapacity(ctx, s.node)
	if err != nil {
		return fmt.Errorf("node capacity: %w", err)
	}
	c.o.Sink.Observe(ledger.Observation{NodeCapacity: &ledger.NodeCapacity{VM: vm, Bytes: n, ReportedAt: at}})
	return nil
}

// readPods reads the node's working sets and sends its pods.
func (c *Collector) readPods(ctx context.Context, vm ledger.VMName, s *nodeState) error {
	usage, err := c.o.Usage.WorkingSets(ctx, s.node)
	if err != nil {
		return fmt.Errorf("kubelet: %w", err)
	}
	c.mu.Lock()
	s.usage, s.readAt = usage, c.o.Now()
	c.mu.Unlock()
	return c.send(ctx, vm, s)
}

// send joins the node's current pods with its last working sets. ObservedAt
// is the time of that reading, so resending changed pods does not make old
// usage look fresh.
func (c *Collector) send(ctx context.Context, vm ledger.VMName, s *nodeState) error {
	s.sending.Lock()
	defer s.sending.Unlock()
	c.mu.Lock()
	s.changed = false
	usage, at := s.usage, s.readAt
	c.mu.Unlock()
	pods, err := c.o.Pods.OnNode(ctx, s.node)
	if err != nil {
		c.mu.Lock()
		s.changed = true
		c.mu.Unlock()
		return fmt.Errorf("pods: %w", err)
	}
	c.o.Sink.Observe(ledger.Observation{Pods: &ledger.PodObservation{VM: vm, Pods: join(pods, usage), ObservedAt: at}})
	return nil
}

// join returns the usage of every pod that is bound and not finished. A pod
// only the kubelet knows (just deleted, or not seen by the watch yet) counts
// as an ordinary pod with its working set.
func join(pods []corev1.Pod, usage WorkingSets) []ledger.PodUsage {
	rest := maps.Clone(usage)
	var out []ledger.PodUsage
	for i := range pods {
		p := &pods[i]
		uid := kubeletUID(p)
		ws := rest[uid]
		delete(rest, uid)
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		out = append(out, podUsage(p, ws))
	}
	for _, uid := range slices.SortedFunc(maps.Keys(rest), func(a, b types.UID) int { return strings.Compare(string(a), string(b)) }) {
		out = append(out, ledger.PodUsage{WorkingSet: rest[uid]})
	}
	return out
}

// podUsage computes the pod's effective request as the scheduler does.
func podUsage(p *corev1.Pod, workingSet int64) ledger.PodUsage {
	req := resource.PodRequests(p, resource.PodResourcesOptions{UseStatusResources: true})
	u := ledger.PodUsage{Request: req.Memory().Value(), WorkingSet: workingSet}
	if ram, ok := req[ResourceRAM]; ok && !ram.IsZero() {
		u.Lease, u.Request = ledger.RequestID(LeaseName(p.UID)), ram.Value()
	}
	return u
}

// kubeletUID is the UID the kubelet reports p under: for the mirror pod of a
// static pod the UID from the manifest, which the mirror annotation carries.
func kubeletUID(p *corev1.Pod) types.UID {
	if uid := p.Annotations[corev1.MirrorPodAnnotationKey]; uid != "" {
		return types.UID(uid)
	}
	return p.UID
}
