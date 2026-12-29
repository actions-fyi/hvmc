package ledger

import (
	"errors"
	"testing"
	"time"
)

// kubeletStart observes a guest reading of "node" with the flag as given.
func (f *fixture) kubeletStart(starting bool) {
	f.l.Observe(Observation{Guest: &GuestObservation{
		VM: "node", Total: 8 * Gi, Available: 6 * Gi, KubeletStarting: starting, ObservedAt: f.now(),
	}})
}

// report observes the capacity kubelet reports now.
func (f *fixture) report(n int64) {
	f.l.Observe(Observation{NodeCapacity: &NodeCapacity{VM: "node", Bytes: n, ReportedAt: f.now()}})
}

// TestCeiling: a starting kubelet gets its VM at policy.max ahead of the whole
// queue, and the grown memory is headroom afterwards.
func TestCeiling(t *testing.T) {
	f := resizableNode(t, 16*Gi-256*Mi)
	f.enqueue(ext("waits", "vm-a", 15*Gi)) // draws 13Gi of the 20Gi pool
	checkFits(t, f.l, "waits", []wantFit{{"vm-a", true, 13 * Gi, ""}}, 1)
	if _, err := f.l.ReserveCeiling("node"); !errors.Is(err, ErrNoCeilingDue) || len(f.l.CeilingsDue()) != 0 {
		t.Fatalf("ceiling without a kubelet start: %v", err)
	}

	f.kubeletStart(true)
	checkFits(t, f.l, "waits", []wantFit{{"vm-a", false, 13 * Gi, ReasonPoolShort}}, 1)
	if due := f.l.CeilingsDue(); len(due) != 1 || due[0] != "node" {
		t.Fatalf("CeilingsDue = %v", due)
	}
	res, err := f.l.ReserveCeiling("node")
	if err != nil || res.From != 8*Gi || res.Target != 16*Gi {
		t.Fatalf("ReserveCeiling = %+v, %v", res, err)
	}
	if s := f.l.Snapshot(); s.Pool != 12*Gi || len(f.l.CeilingsDue()) != 0 {
		t.Errorf("in flight: pool %d, due %v; want 12Gi and none", s.Pool, f.l.CeilingsDue())
	}
	if _, err := f.l.ReserveCeiling("node"); !errors.Is(err, ErrVMBusy) {
		t.Errorf("second reservation: %v", err)
	}
	f.clk.Advance(time.Second)
	if err := f.l.CommitCeiling(res, ResizeOutcome{AssignedBefore: 8 * Gi, AssignedAfter: 16 * Gi, StartupAfter: 16 * Gi, ObservedAt: f.now()}); err != nil {
		t.Fatal(err)
	}
	if v := f.vmView("node"); v.Assigned != 16*Gi || v.Headroom != 11*Gi || v.Leased != 0 || f.l.Snapshot().Pool != 12*Gi {
		t.Errorf("after the grow: %+v, pool %d", v, f.l.Snapshot().Pool)
	}
	if err := f.l.CommitCeiling(res, ResizeOutcome{}); !errors.Is(err, ErrStaleReservation) {
		t.Errorf("second commit: %v", err)
	}
}

// TestCeilingPoolShort: while the pool cannot cover the full size, nothing else
// draws from it, headroom is still granted, and the end of the start frees it.
func TestCeilingPoolShort(t *testing.T) {
	f := resizableNode(t, 16*Gi-256*Mi)
	f.host(11 * Gi) // pool 7Gi
	f.kubeletStart(true)
	if _, err := f.l.ReserveCeiling("node"); !errors.Is(err, ErrDoesNotFit) {
		t.Fatalf("ReserveCeiling = %v", err)
	}
	f.enqueue(ext("headroom", "vm-a", 2*Gi))
	checkFits(t, f.l, "headroom", []wantFit{{"vm-a", true, 0, ""}}, 1)
	f.clk.Advance(time.Millisecond)
	f.enqueue(ext("grow", "vm-a", 1*Gi))
	checkFits(t, f.l, "grow", []wantFit{{"vm-a", false, 1 * Gi, ReasonQueued}}, 2)
	f.clk.Advance(time.Second)
	f.kubeletStart(false)
	checkFits(t, f.l, "grow", []wantFit{{"vm-a", true, 1 * Gi, ""}}, 2)
}

// TestCeilingUnknownOutcome: a grow with an unknown outcome stays counted until
// the host reports the VM.
func TestCeilingUnknownOutcome(t *testing.T) {
	f := resizableNode(t, 16*Gi-256*Mi)
	f.kubeletStart(true)
	res, err := f.l.ReserveCeiling("node")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.l.CommitCeiling(res, ResizeOutcome{}); err != nil {
		t.Fatal(err)
	}
	if s := f.l.Snapshot(); s.Pool != 12*Gi {
		t.Errorf("pool %d, want 12Gi", s.Pool)
	}
	f.clk.Advance(time.Second)
	f.host(24 * Gi)
	f.vm("node", 8*Gi, 2*Gi)
	if s := f.l.Snapshot(); s.Pool != 20*Gi {
		t.Errorf("pool %d after the host reported the old size, want 20Gi", s.Pool)
	}
}

// TestCeilingNeedsOffset: after a boot the grow waits for the new offset.
func TestCeilingNeedsOffset(t *testing.T) {
	f := resizableNode(t, 16*Gi-256*Mi)
	f.l.Observe(Observation{Offset: &Offset{VM: "node", Unknown: true}})
	f.kubeletStart(true)
	if v := f.vmView("node"); v.KubeletCapacity != KubeletCapacityUnknown {
		t.Errorf("KubeletCapacity = %q without an offset", v.KubeletCapacity)
	}
	if _, err := f.l.ReserveCeiling("node"); !errors.Is(err, ErrVMUnknown) {
		t.Errorf("without an offset: %v", err)
	}
	f.l.Observe(Observation{Offset: &Offset{VM: "node", Bytes: 200 * Mi}})
	if _, err := f.l.ReserveCeiling("node"); err != nil {
		t.Errorf("with an offset: %v", err)
	}
}

// TestNoShrinkDuringKubeletStart: a starting kubelet's VM keeps its size until
// the node reports the full one, or for 5 minutes. What the Node object still
// says from before the start does not count.
func TestNoShrinkDuringKubeletStart(t *testing.T) {
	const full = 16*Gi - 256*Mi
	shrink := func(f *fixture, d time.Duration) error {
		f.clk.Advance(d)
		f.host(24 * Gi)
		f.vm("node", 8*Gi, 2*Gi) // a reading without the flag
		_, err := f.l.ReserveShrink("node", 5*Gi)
		return err
	}
	for _, tc := range []struct {
		name   string
		report int64
		after  time.Duration
		want   error
	}{
		{"not reported yet", 0, time.Second, ErrKubeletStarting},
		{"reported full size", full, time.Second, nil},
		{"reported a smaller size", 8 * Gi, time.Second, ErrKubeletStarting},
		{"not reported within 5 minutes", 0, KubeletStartHold + time.Second, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := resizableNode(t, 0)
			f.report(full) // by the previous kubelet
			f.clk.Advance(time.Second)
			f.kubeletStart(true)
			if _, err := f.l.ReserveShrink("node", 5*Gi); !errors.Is(err, ErrKubeletStarting) {
				t.Fatalf("while kubelet waits: %v", err)
			}
			if tc.report > 0 {
				f.clk.Advance(time.Second)
				f.report(tc.report)
			}
			if err := shrink(f, tc.after); !errors.Is(err, tc.want) {
				t.Errorf("ReserveShrink = %v, want %v", err, tc.want)
			}
		})
	}
}
