package ledger

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"
)

const nodeVM VMName = "windows-node-1"

// nodeFixture has one static VM with a node: assigned 32Gi, base 3Gi, margin
// 2Gi. Tests add guest readings (use) and pods.
func nodeFixture(t testing.TB) *fixture {
	cfg := DefaultConfig()
	cfg.VMs = []VMConfig{{Name: nodeVM, Node: "windows-node-1", GuestOS: GuestWindows, Mode: ModeStatic, Base: 3 * Gi}}
	f := newFixture(t, cfg)
	f.host(30 * Gi)
	f.l.Observe(Observation{VMs: []VMObservation{{Name: nodeVM, Assigned: 32 * Gi, Startup: 32 * Gi, ObservedAt: f.now()}}})
	f.ready()
	return f
}

// use observes the guest's used memory without touching the pod data.
func (f *fixture) use(used int64) {
	f.l.Observe(Observation{Guest: &GuestObservation{VM: nodeVM, Total: 32 * Gi, Available: 32*Gi - used, ObservedAt: f.now()}})
}

func (f *fixture) wantFloor(when string, want int64) {
	f.t.Helper()
	if got := f.vmView(nodeVM).Floor; got != want {
		f.t.Errorf("%s: floor = %d, want %d (%+v)", when, got, want, f.vmView(nodeVM))
	}
}

// TestFloorCountsPodsBesidePartlyUsedLease is the example of DESIGN §3.1: OS
// 3Gi, ordinary pods 6Gi, an 8Gi lease using 2Gi.
func TestFloorCountsPodsBesidePartlyUsedLease(t *testing.T) {
	f := nodeFixture(t)
	f.use(3 * Gi)
	f.pods(nodeVM, f.now())
	f.enqueue(pod("job", 8*Gi, nodeVM))
	f.grant("job", nodeVM)
	f.use(11 * Gi)
	f.pods(
		nodeVM, f.now(),
		PodUsage{WorkingSet: 4 * Gi}, PodUsage{Request: Gi, WorkingSet: 2 * Gi},
		PodUsage{Lease: "job", Request: 8 * Gi, WorkingSet: 2 * Gi},
	)
	f.wantFloor("example", 19*Gi)
	if v := f.vmView(nodeVM); v.System != 3*Gi || v.Ordinary != 6*Gi || v.Leased != 8*Gi || v.EffBase != 9*Gi || v.PodData != PodDataFresh {
		t.Errorf("view = %+v", v)
	}
}

// TestBoundPodRaisesFloorByItsRequest: a pod counts with its request as soon
// as it is bound, before it uses anything.
func TestBoundPodRaisesFloorByItsRequest(t *testing.T) {
	f := nodeFixture(t)
	f.use(3 * Gi)
	f.pods(nodeVM, f.now())
	f.wantFloor("no pods", 5*Gi)
	f.pods(nodeVM, f.now(), PodUsage{Request: 4 * Gi})
	f.wantFloor("bound", 9*Gi)
	f.use(3*Gi + 100*Mi)
	f.pods(nodeVM, f.now(), PodUsage{Request: 4 * Gi, WorkingSet: 100 * Mi})
	f.wantFloor("running", 9*Gi)
}

func TestOrdinaryMinKeepsRoom(t *testing.T) {
	f := nodeFixture(t)
	f.cfg.VMs[0].OrdinaryMin = 4 * Gi
	f.l.Configure(f.cfg)
	f.use(3 * Gi)
	f.pods(nodeVM, f.now(), PodUsage{Request: Gi})
	f.wantFloor("below ordinaryMin", 9*Gi)
	f.pods(nodeVM, f.now(), PodUsage{Request: 5 * Gi})
	f.wantFloor("above ordinaryMin", 10*Gi)
}

// TestLeasedPodWithoutLeaseIsOrdinary: a running pod whose lease is gone keeps
// its RAM limit counted.
func TestLeasedPodWithoutLeaseIsOrdinary(t *testing.T) {
	f := nodeFixture(t)
	f.use(3 * Gi)
	f.pods(nodeVM, f.now(), PodUsage{Lease: "job", Request: 8 * Gi, WorkingSet: Gi})
	f.wantFloor("no lease", 13*Gi)
	f.enqueue(pod("job", 8*Gi, nodeVM))
	f.wantFloor("lease pending", 13*Gi)
	f.grant("job", nodeVM)
	f.wantFloor("lease granted", 13*Gi)
	if v := f.vmView(nodeVM); v.Ordinary != 0 || v.Leased != 8*Gi {
		t.Errorf("ordinary %d leased %d, want 0 and 8Gi", v.Ordinary, v.Leased)
	}
}

func TestStalePodData(t *testing.T) {
	f := nodeFixture(t)
	f.use(9 * Gi)
	read := f.now()
	f.pods(nodeVM, read, PodUsage{Request: 4 * Gi, WorkingSet: 2 * Gi}) // system 7Gi
	f.wantFloor("fresh", 13*Gi)

	f.clk.Advance(DefaultStaleAfter + time.Second)
	f.host(30 * Gi)
	f.l.Observe(Observation{VMs: []VMObservation{{Name: nodeVM, Assigned: 32 * Gi, Startup: 32 * Gi, ObservedAt: f.now()}}})
	f.use(4 * Gi)
	v := f.vmView(nodeVM)
	if v.PodData != PodDataStale || v.State != VMReady {
		t.Fatalf("pod data %s, state %s", v.PodData, v.State)
	}
	f.wantFloor("stale, usage fell", 13*Gi)

	f.pods(nodeVM, read, PodUsage{Request: 4 * Gi, WorkingSet: 2 * Gi}, PodUsage{Request: 3 * Gi})
	f.wantFloor("stale, pod bound", 16*Gi)
	f.pods(nodeVM, read)
	f.wantFloor("stale, pods gone", 16*Gi)

	if _, err := f.l.ReserveShrink(nodeVM, 20*Gi); !errors.Is(err, ErrVMUnknown) {
		t.Errorf("ReserveShrink with stale pod data: %v, want ErrVMUnknown", err)
	}
	f.enqueue(pod("job", 2*Gi, nodeVM))
	f.grant("job", nodeVM) // grants go on with the last known values

	f.pods(nodeVM, read.Add(-time.Second), PodUsage{Request: 20 * Gi})
	f.wantFloor("older data ignored", 18*Gi)

	f.pods(nodeVM, f.now())
	f.wantFloor("fresh again: system 4Gi, lease 2Gi", 8*Gi)
	if _, err := f.l.ReserveShrink(nodeVM, 20*Gi); err != nil {
		t.Errorf("ReserveShrink with fresh pod data: %v", err)
	}
}

// TestStaleGuestKeepsSystemAndUsed: without a fresh guest reading the last
// known usage stays in the floor.
func TestStaleGuestKeepsSystemAndUsed(t *testing.T) {
	f := nodeFixture(t)
	f.use(10 * Gi)
	f.pods(nodeVM, f.now(), PodUsage{WorkingSet: 2 * Gi})
	f.clk.Advance(DefaultStaleAfter + time.Second)
	f.pods(nodeVM, f.now(), PodUsage{WorkingSet: Gi})
	f.wantFloor("system 8Gi, ordinary 1Gi, used 10Gi", 12*Gi)
	if v := f.vmView(nodeVM); v.System != 8*Gi || v.UsedKnown {
		t.Errorf("system %d usedKnown %v", v.System, v.UsedKnown)
	}
}

func TestPodDataNeverObserved(t *testing.T) {
	f := nodeFixture(t)
	f.use(3 * Gi)
	if v := f.vmView(nodeVM); v.State != VMUnknown || v.PodData != PodDataMissing {
		t.Fatalf("state %s, pod data %s", v.State, v.PodData)
	}
	f.enqueue(pod("job", Gi, nodeVM))
	_, err := f.l.Reserve("job", nodeVM) // headroom would cover it
	if reasonOf(err) != ReasonPodDataMissing || !errors.Is(err, ErrVMUnknown) {
		t.Errorf("Reserve = %v", err)
	}
	if _, err := f.l.ReserveShrink(nodeVM, 8*Gi); !errors.Is(err, ErrVMUnknown) {
		t.Errorf("ReserveShrink = %v", err)
	}
	f.pods(nodeVM, f.now())
	f.grant("job", nodeVM)
}

// TestRebuildWithoutPodData: Granted leases stay, in-flight ones go back to
// the queue because the floor is not known.
func TestRebuildWithoutPodData(t *testing.T) {
	cfg := nodeFixture(t).cfg
	obs := []Observation{
		{
			Host: &HostObservation{Total: 64 * Gi, Free: 30 * Gi, ObservedAt: t0},
			VMs:  []VMObservation{{Name: nodeVM, Assigned: 32 * Gi, ObservedAt: t0}},
		},
		{Guest: &GuestObservation{VM: nodeVM, Total: 32 * Gi, Available: 29 * Gi, ObservedAt: t0}},
	}
	recs := []LeaseRecord{rec("g", nodeVM, 2*Gi, PhaseGranted, 0), rec("r", nodeVM, 2*Gi, PhaseResizing, time.Second)}
	kinds := func(obs []Observation) string {
		_, actions := Rebuild(cfg, recs, obs, NewFakeClock(t0))
		return fmt.Sprint(actions[0].Kind, " ", actions[1].Kind)
	}
	if got := kinds(obs); got != "Keep Requeue" {
		t.Errorf("without pod data: %s", got)
	}
	if got := kinds(append(obs, Observation{Pods: &PodObservation{VM: nodeVM, ObservedAt: t0}})); got != "Keep Verify" {
		t.Errorf("with pod data: %s", got)
	}
}

// TestPropertyPodFloor drives one node with random pods, leases and readings.
// After every step: floor ≥ used + margin; with fresh data the floor equals an
// outside model that counts every pod once; a step that brings no fresh
// reading never lowers the floor, except that a lease and its pod may end.
func TestPropertyPodFloor(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		f := nodeFixture(t)
		f.cfg.VMs[0].OrdinaryMin = rapid.Int64Range(0, 3).Draw(rt, "ordinaryMinGi") * Gi
		f.l.Configure(f.cfg)
		m := &podModel{f: f, held: map[RequestID]bool{}}
		m.readGuest(rt)
		m.readPods(rt)
		prev := f.vmView(nodeVM).Floor
		mayLower := true
		step := func(lowers bool, op func(*rapid.T)) func(*rapid.T) {
			return func(rt *rapid.T) { mayLower = lowers; op(rt) }
		}
		rt.Repeat(map[string]func(*rapid.T){
			"": func(rt *rapid.T) {
				v := f.vmView(nodeVM)
				m.check(rt, v)
				if !mayLower && v.Floor < prev {
					rt.Fatalf("floor fell from %d to %d without fresh data (%+v)", prev, v.Floor, v)
				}
				prev, mayLower = v.Floor, false
			},
			"guest": step(true, m.readGuest),
			"pods":  step(true, m.readPods),
			"watch": func(rt *rapid.T) {
				mayLower = f.vmView(nodeVM).PodData == PodDataFresh || m.leaseEnded()
				m.watch(rt)
			},
			"lease":   step(false, m.lease),
			"release": step(true, m.release),
			"wait": step(false, func(rt *rapid.T) {
				f.clk.Advance(time.Duration(rapid.IntRange(1, 40).Draw(rt, "s")) * time.Second)
			}),
		})
	})
}

// podModel is the outside model of TestPropertyPodFloor.
type podModel struct {
	f      *fixture
	used   int64
	seen   []PodUsage
	readAt time.Time
	held   map[RequestID]bool
	n      int
}

// check compares the floor with used + margin and, with fresh data, with the
// model.
func (m *podModel) check(rt *rapid.T, v VMView) {
	if v.Floor < m.used+v.Margin {
		rt.Fatalf("floor %d below used %d + margin", v.Floor, m.used)
	}
	if !v.UsedKnown || v.PodData != PodDataFresh {
		return
	}
	if want := m.floor(v.Margin); v.Floor != want {
		rt.Fatalf("floor %d, model %d (%+v, pods %+v)", v.Floor, want, v, m.seen)
	}
}

func (m *podModel) readGuest(rt *rapid.T) {
	m.used = rapid.Int64Range(0, 24*Ki).Draw(rt, "usedMi") * Mi
	m.f.use(m.used)
}

func (m *podModel) draw(rt *rapid.T) {
	m.seen = drawOrdinaryPods(rt)
	for i := range m.n {
		if rapid.Bool().Draw(rt, "leasedPodRuns") {
			m.seen = append(m.seen, PodUsage{Lease: leaseID(i), Request: Gi, WorkingSet: rapid.Int64Range(0, Ki).Draw(rt, "leasedMi") * Mi})
		}
	}
	m.f.pods(nodeVM, m.readAt, m.seen...)
}

func (m *podModel) readPods(rt *rapid.T) { m.readAt = m.f.now(); m.draw(rt) }

// watch changes the pod set without a new usage reading.
func (m *podModel) watch(rt *rapid.T) { m.draw(rt) }

// leaseEnded reports whether a pod seen last has lost its lease; once such a
// pod is gone, its memory no longer counts even while the pod data is stale.
func (m *podModel) leaseEnded() bool {
	return slices.ContainsFunc(m.seen, func(p PodUsage) bool { return p.Lease != "" && !m.held[p.Lease] })
}

func leaseID(i int) RequestID { return RequestID(fmt.Sprintf("pod-%d", i)) }

func (m *podModel) lease(rt *rapid.T) {
	id := leaseID(m.n)
	m.f.l.Observe(Observation{
		Host: &HostObservation{Total: 64 * Gi, Free: 30 * Gi, ObservedAt: m.f.now()},
		VMs:  []VMObservation{{Name: nodeVM, Assigned: 32 * Gi, Startup: 32 * Gi, ObservedAt: m.f.now()}},
	})
	m.f.enqueue(pod(id, Gi, nodeVM))
	m.n++
	if _, err := m.f.l.Reserve(id, nodeVM); err != nil {
		m.f.l.Release(id)
		return
	}
	m.held[id] = true
}

func (m *podModel) release(rt *rapid.T) {
	if m.n == 0 {
		return
	}
	id := leaseID(rapid.IntRange(0, m.n-1).Draw(rt, "id"))
	m.f.l.Release(id)
	delete(m.held, id)
}

func (m *podModel) floor(margin int64) int64 {
	cfg := m.f.cfg.VMs[0]
	var all, ordinary int64
	for _, p := range m.seen {
		all += p.WorkingSet
		if !m.held[p.Lease] {
			ordinary += max(p.Request, p.WorkingSet)
		}
	}
	system := max(cfg.Base, m.used-all)
	leased := int64(len(m.held)) * Gi
	return max(system+max(cfg.OrdinaryMin, ordinary)+leased, m.used) + margin
}
