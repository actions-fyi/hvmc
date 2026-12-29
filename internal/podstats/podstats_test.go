package podstats

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
	"github.com/actions-fyi/hvmc/internal/ledger"
)

func container(name string, r corev1.ResourceList) corev1.Container {
	return corev1.Container{Name: name, Resources: corev1.ResourceRequirements{Requests: r}}
}

func mem(s string) corev1.ResourceList {
	return corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(s)}
}

func pod(uid string, cs ...corev1.Container) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: uid, UID: types.UID(uid)},
		Spec:       corev1.PodSpec{NodeName: "node-1", Containers: cs},
	}
}

func TestJoin(t *testing.T) {
	const gi, mi = ledger.Gi, ledger.Mi

	withInit := pod("init", container("a", mem("1Gi")), container("b", mem("1Gi")))
	withInit.Spec.InitContainers = []corev1.Container{container("i", mem("3Gi"))}
	withInit.Spec.Overhead = mem("128Mi")

	leased := pod("leased", container("a", corev1.ResourceList{
		corev1.ResourceMemory: resource.MustParse("64Mi"), ResourceRAM: resource.MustParse("6Gi"),
	}))
	static := pod("mirror-uid", container("a", mem("1Gi")))
	static.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "manifest-uid"}
	done := pod("done", container("a", mem("5Gi")))
	done.Status.Phase = corev1.PodSucceeded
	failed := pod("failed", container("a", mem("5Gi")))
	failed.Status.Phase = corev1.PodFailed

	for _, tc := range []struct {
		name  string
		pods  []corev1.Pod
		usage WorkingSets
		want  []ledger.PodUsage
	}{
		{"no pods", nil, WorkingSets{}, nil},
		{"request and usage", []corev1.Pod{pod("a", container("a", mem("4Gi")))}, WorkingSets{"a": 100 * mi}, []ledger.PodUsage{{Request: 4 * gi, WorkingSet: 100 * mi}}},
		{"no request", []corev1.Pod{pod("a", container("a", nil))}, WorkingSets{"a": gi}, []ledger.PodUsage{{WorkingSet: gi}}},
		{"bound, not reported by the kubelet yet", []corev1.Pod{pod("a", container("a", mem("4Gi")))}, WorkingSets{}, []ledger.PodUsage{{Request: 4 * gi}}},
		{"init container and overhead", []corev1.Pod{withInit}, nil, []ledger.PodUsage{{Request: 3*gi + 128*mi}}},
		{"pod with a ram limit", []corev1.Pod{leased}, WorkingSets{"leased": gi}, []ledger.PodUsage{{Lease: "pod-leased", Request: 6 * gi, WorkingSet: gi}}},
		{"static pod", []corev1.Pod{static}, WorkingSets{"manifest-uid": 2 * gi}, []ledger.PodUsage{{Request: gi, WorkingSet: 2 * gi}}},
		{"finished pods", []corev1.Pod{done, failed}, WorkingSets{"done": gi}, nil},
		{"only the kubelet knows it", nil, WorkingSets{"b": gi, "a": 2 * gi}, []ledger.PodUsage{{WorkingSet: 2 * gi}, {WorkingSet: gi}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, join(tc.pods, tc.usage)); diff != "" {
				t.Errorf("join (-want +got):\n%s", diff)
			}
		})
	}
}

// cluster is a PodLister, UsageReader and Sink in memory.
type cluster struct {
	mu    sync.Mutex
	pods  map[string][]corev1.Pod
	usage map[string]WorkingSets
	hang  map[string]bool
	reads int
	got   []ledger.PodObservation
	// capacity by node; a node without one is not found.
	capacity map[string]int64
	caps     map[ledger.VMName]int64
}

func (c *cluster) MemoryCapacity(_ context.Context, node string) (int64, time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n, ok := c.capacity[node]; ok {
		return n, time.Time{}, nil
	}
	return 0, time.Time{}, errors.New("not found")
}

func (c *cluster) OnNode(_ context.Context, node string) ([]corev1.Pod, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.pods[node]; ok {
		return p, nil
	}
	return nil, errors.New("not synced")
}

func (c *cluster) WorkingSets(ctx context.Context, node string) (WorkingSets, error) {
	c.mu.Lock()
	c.reads++
	u, ok := c.usage[node]
	hang := c.hang[node]
	c.mu.Unlock()
	if hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if !ok {
		return nil, errors.New("connection refused")
	}
	return u, nil
}

func (c *cluster) Observe(o ledger.Observation) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := o.NodeCapacity; n != nil {
		if c.caps == nil {
			c.caps = map[ledger.VMName]int64{}
		}
		c.caps[n.VM] = n.Bytes
	}
	if o.Pods != nil {
		c.got = append(c.got, *o.Pods)
	}
}

func (c *cluster) set(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f()
}

// take returns and forgets what was observed so far.
func (c *cluster) take() []ledger.PodObservation {
	c.mu.Lock()
	defer c.mu.Unlock()
	got := c.got
	c.got = nil
	return got
}

func hostConfig(nodes ...string) *v1alpha1.HostConfig {
	hc := &v1alpha1.HostConfig{Spec: v1alpha1.HostConfigSpec{VMs: []v1alpha1.VMSpec{{Name: "facade-only"}}}}
	for _, n := range nodes {
		hc.Spec.VMs = append(hc.Spec.VMs, v1alpha1.VMSpec{Name: "vm-" + n, Node: n})
	}
	return hc
}

func newCollector(c *cluster) *Collector {
	return NewCollector(Options{Pods: c, Usage: c, Nodes: c, Sink: c, Log: logr.Discard()})
}

// TestPoll: a node that cannot be read, or whose pods are not known yet,
// sends nothing instead of an incomplete list.
func TestPoll(t *testing.T) {
	c := &cluster{
		pods:  map[string][]corev1.Pod{"n1": {pod("a", container("a", mem("1Gi")))}, "n2": nil},
		usage: map[string]WorkingSets{"n1": {"a": 1}, "n3": {"x": 1}},
		// n1's capacity fails, n2's arrives although its kubelet does not answer.
		capacity: map[string]int64{"n2": 7},
	}
	col := newCollector(c)
	col.Configure(hostConfig("n1", "n2", "n3"))
	col.Poll(t.Context())
	got := c.take()
	if len(got) != 1 || got[0].VM != "vm-n1" || got[0].ObservedAt.IsZero() || len(got[0].Pods) != 1 {
		t.Errorf("observed %+v, want only vm-n1", got)
	}
	if diff := cmp.Diff(map[ledger.VMName]int64{"vm-n2": 7}, c.caps); diff != "" {
		t.Errorf("capacities (-want +got):\n%s", diff)
	}
	if c.reads != 3 {
		t.Errorf("%d kubelets read, want the 3 nodes", c.reads)
	}
	col.Configure(nil)
	col.Poll(t.Context())
	if got := c.take(); len(got) != 0 {
		t.Errorf("observed %+v without a HostConfig", got)
	}
}

// TestStart follows the collector over time: readings each interval, changed
// pods at once and with the time of the last reading, new nodes at once.
func TestStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := pod("a", container("a", mem("1Gi")))
		b := pod("b", container("b", mem("4Gi")))
		c := &cluster{
			pods:  map[string][]corev1.Pod{"n1": {a}, "n2": {}, "n3": {}},
			usage: map[string]WorkingSets{"n1": {"a": 7}, "n2": {}},
			hang:  map[string]bool{},
		}
		col := newCollector(c)
		// A change before the first reading sends nothing: there is no usage.
		col.Configure(hostConfig("n1"))
		col.PodsChanged("n1")
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); _ = col.Start(ctx) }()
		start := time.Now()
		synctest.Wait()
		if got := c.take(); len(got) == 0 || !got[0].ObservedAt.Equal(start) || len(got[0].Pods) != 1 {
			t.Errorf("first observations %+v, want a reading at the start", got)
		}

		// A pod is bound 4 s later: sent at once, as old as the reading.
		time.Sleep(4 * time.Second)
		c.set(func() { c.pods["n1"] = []corev1.Pod{a, b} })
		col.PodsChanged("n1")
		col.PodsChanged("unmanaged")
		synctest.Wait()
		want := []ledger.PodObservation{{
			VM: "vm-n1", ObservedAt: start,
			Pods: []ledger.PodUsage{{Request: ledger.Gi, WorkingSet: 7}, {Request: 4 * ledger.Gi}},
		}}
		if diff := cmp.Diff(want, c.take()); diff != "" {
			t.Errorf("after a bind (-want +got):\n%s", diff)
		}

		// A new node is read at once, without waiting for the interval.
		col.Configure(hostConfig("n1", "n2"))
		synctest.Wait()
		if got := c.take(); len(got) != 1 || got[0].VM != "vm-n2" || !got[0].ObservedAt.Equal(time.Now()) {
			t.Errorf("after adding n2: %+v", got)
		}

		// The next interval reads both.
		time.Sleep(6 * time.Second)
		synctest.Wait()
		if got := c.take(); len(got) != 2 || !got[0].ObservedAt.Equal(start.Add(DefaultInterval)) {
			t.Errorf("after the interval: %+v", got)
		}

		cancel()
		<-done
	})
}

// TestHangingKubelet: while a poll waits for one node, a change on another is
// still sent.
func TestHangingKubelet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &cluster{
			pods:  map[string][]corev1.Pod{"n1": {}, "n2": {}},
			usage: map[string]WorkingSets{"n1": {}, "n2": {}},
			hang:  map[string]bool{},
		}
		col := newCollector(c)
		col.Configure(hostConfig("n1", "n2"))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); _ = col.Start(ctx) }()
		synctest.Wait()
		c.set(func() { c.hang["n2"] = true })
		time.Sleep(DefaultInterval)
		synctest.Wait()
		c.take()
		col.PodsChanged("n1")
		synctest.Wait()
		if got := c.take(); len(got) != 1 || got[0].VM != "vm-n1" {
			t.Errorf("while n2 hangs: %+v", got)
		}
		cancel()
		<-done
	})
}
