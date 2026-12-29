package ledger

import (
	"testing"
	"time"
)

// resizableNode returns a ledger with vm-a (static, headroom 2Gi) and the
// resizable Linux node "node": assigned 8Gi, used 2Gi → floor 5Gi, headroom
// 3Gi, policy.max 16Gi, offset 256Mi. The pool is 20Gi. capacity is what the
// node reports; 0 means it was not observed.
func resizableNode(t *testing.T, capacity int64) *fixture {
	cfg := DefaultConfig()
	cfg.VMs = []VMConfig{
		{Name: "vm-a", GuestOS: GuestWindows, Mode: ModeStatic, Base: 4 * Gi},
		{Name: "node", Node: "node", GuestOS: GuestLinux, Mode: ModeStatic, Base: 3 * Gi, Policy: &Policy{Min: 4 * Gi, Max: 16 * Gi}},
	}
	f := newFixture(t, cfg)
	f.host(24 * Gi)
	f.vm("vm-a", 8*Gi, 2*Gi)
	f.vm("node", 8*Gi, 2*Gi)
	f.ready()
	f.l.Observe(Observation{Offset: &Offset{VM: "node", Bytes: 256 * Mi}})
	if capacity > 0 {
		f.capacity(capacity)
	}
	return f
}

func (f *fixture) capacity(n int64) {
	f.l.Observe(Observation{NodeCapacity: &NodeCapacity{VM: "node", Bytes: n}})
}

// TestKubeletCapacity: nothing above usableMax is granted on a resizable Linux
// node, with or without a resize.
func TestKubeletCapacity(t *testing.T) {
	const off = 256 * Mi
	for _, tc := range []struct {
		name     string
		capacity int64
		ahead    []Request
		bytes    int64
		want     wantFit
	}{
		{"grow within usableMax", 16*Gi - off, nil, 11 * Gi, wantFit{"node", true, 8 * Gi, ""}},
		{"more than policy.max", 16*Gi - off, nil, 12 * Gi, wantFit{"node", false, 9 * Gi, ReasonExceedsMax}},
		{"grow up to a stale kubelet's size", 12*Gi - off, nil, 7 * Gi, wantFit{"node", true, 4 * Gi, ""}},
		{"grow past a stale kubelet's size", 12*Gi - off, nil, 7*Gi + 1, wantFit{"node", false, 4*Gi + 256*Mi, ReasonKubeletCapacity}},
		{"stale, and more than policy.max", 12*Gi - off, nil, 12 * Gi, wantFit{"node", false, 9 * Gi, ReasonExceedsMax}},
		{"headroom kubelet cannot use", 7*Gi - off, nil, 3 * Gi, wantFit{"node", false, 0, ReasonKubeletCapacity}},
		{"requests ahead count", 12*Gi - off, []Request{ext("a", "node", 2*Gi)}, 6 * Gi, wantFit{"node", false, 5 * Gi, ReasonKubeletCapacity}},
		{"capacity unknown: no grow", 0, nil, 4 * Gi, wantFit{"node", false, 1 * Gi, ReasonKubeletCapacity}},
		{"capacity unknown: headroom is granted", 0, nil, 3 * Gi, wantFit{"node", true, 0, ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := resizableNode(t, tc.capacity)
			for _, r := range tc.ahead {
				f.enqueue(r)
			}
			f.clk.Advance(time.Millisecond)
			f.enqueue(ext("r", "node", tc.bytes))
			checkFits(t, f.l, "r", []wantFit{tc.want}, Position(len(tc.ahead)+1))
			checkReserveAgrees(t, f.l, "r", tc.want)
		})
	}
}

// TestKubeletCapacityQueue: a request only kubelet's size rules out does not
// lock the pool, and is granted once kubelet restarted at full size.
func TestKubeletCapacityQueue(t *testing.T) {
	f := resizableNode(t, 8*Gi-256*Mi)
	f.enqueue(ext("waits", "node", 6*Gi))
	f.clk.Advance(time.Millisecond)
	f.enqueue(ext("other", "vm-a", 5*Gi))
	checkFits(t, f.l, "other", []wantFit{{"vm-a", true, 3 * Gi, ""}}, 2)
	f.clk.Advance(time.Millisecond)
	f.enqueue(ext("same", "node", 1*Gi))
	checkFits(t, f.l, "same", []wantFit{{"node", false, 0, ReasonQueued}}, 3)

	f.capacity(16*Gi - 256*Mi)
	checkFits(t, f.l, "waits", []wantFit{{"node", true, 3 * Gi, ""}}, 1)
}

// TestKubeletCapacityView: the state per VM, and the tolerance of one step
// plus 1/64 of policy.max.
func TestKubeletCapacityView(t *testing.T) {
	const full, tolerated = 16*Gi - 256*Mi, 256*Mi + 16*Gi/64
	for _, tc := range []struct {
		name     string
		capacity int64
		state    KubeletCapacityState
		usable   int64
	}{
		{"unknown", 0, KubeletCapacityUnknown, 0},
		{"full size", full, KubeletCapacityCurrent, 16 * Gi},
		{"larger than policy.max", 20 * Gi, KubeletCapacityCurrent, 16 * Gi},
		{"tolerated", full - tolerated, KubeletCapacityCurrent, 16*Gi - tolerated},
		{"stale", full - tolerated - 1, KubeletCapacityStale, 16*Gi - tolerated - 1},
	} {
		f := resizableNode(t, tc.capacity)
		if v := f.vmView("node"); v.KubeletCapacity != tc.state || v.UsableMax != tc.usable {
			t.Errorf("%s: %q, usableMax %d; want %q, %d", tc.name, v.KubeletCapacity, v.UsableMax, tc.state, tc.usable)
		}
		if v := f.vmView("vm-a"); v.KubeletCapacity != "" || v.UsableMax != 0 {
			t.Errorf("%s: a Windows VM is limited: %+v", tc.name, v)
		}
	}
}

// TestPartialShrink: only what the host reports as released leaves committed.
func TestPartialShrink(t *testing.T) {
	f := resizableNode(t, 0)
	before := f.l.Snapshot()
	res, err := f.l.ReserveShrink("node", 5*Gi)
	if err != nil {
		t.Fatal(err)
	}
	f.clk.Advance(time.Second)
	out := ResizeOutcome{AssignedBefore: 8 * Gi, AssignedAfter: 7 * Gi, StartupBefore: 8 * Gi, StartupAfter: 7 * Gi, ObservedAt: f.now()}
	if err := f.l.CommitShrink(res, out); err != nil {
		t.Fatal(err)
	}
	after := f.l.Snapshot()
	if released := before.Committed - after.Committed; res.Target != 5*Gi || released != 1*Gi {
		t.Errorf("target %d, released %d; want 5Gi and the 1Gi the host reported", res.Target, released)
	}
}
