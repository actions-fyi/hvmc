package ledger

import (
	"errors"
	"fmt"
	"time"
)

// KubeletStartHold is how long after a kubelet start a VM is not shrunk while
// its node has not reported the full size (§4.8).
const KubeletStartHold = 5 * time.Minute

// ErrNoCeilingDue is returned by ReserveCeiling for a VM whose kubelet is not
// starting, or that has its full size already.
var ErrNoCeilingDue = errors.New("ledger: no kubelet start needs the VM at full size")

// CeilingReservation is an in-flight grow of a resizable Linux node to
// policy.max, because its kubelet is about to start (§4.8). It is no lease:
// the memory is headroom of the VM once it is assigned. While the reservation
// exists it counts in committed and pool, and no other resize of the VM starts.
type CeilingReservation struct {
	VM VMName
	// From is MemoryAssigned when the grow was reserved.
	From int64
	// Target is the new assignment: policy.max.
	Target int64
	Seq    uint64
}

// CeilingsDue returns the VMs whose kubelet waits for the full size and that
// have no resize in flight, sorted by name.
func (l *Ledger) CeilingsDue() []VMName {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.compute()
	if c.frozen {
		return nil
	}
	var out []VMName
	for _, name := range c.names {
		if q := c.vms[name]; q.ceilingNeed > 0 && !q.busy {
			out = append(out, name)
		}
	}
	return out
}

// ReserveCeiling reserves the grow of vm to policy.max ahead of the queue. It
// needs only host data and offset(vm), not pod data: kubelet, which reports
// the pods, is not running yet, and a grow is always safe for the VM. If the
// pool is short, ErrDoesNotFit is returned and the queue keeps waiting for the
// pool behind this grow.
func (l *Ledger) ReserveCeiling(vm VMName) (CeilingReservation, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.compute()
	q := c.vms[vm]
	switch {
	case c.frozen:
		return CeilingReservation{}, ErrFrozen
	case q == nil || !q.managed:
		return CeilingReservation{}, fmt.Errorf("%w: %s", ErrUnknownVM, vm)
	case q.busy:
		return CeilingReservation{}, fmt.Errorf("%w: %s", ErrVMBusy, vm)
	case q.ceilingNeed <= 0:
		return CeilingReservation{}, fmt.Errorf("%w: %s", ErrNoCeilingDue, vm)
	case l.vm(vm).offset == nil:
		// Growing now would hide how much of the VM's memory its guest sees.
		return CeilingReservation{}, fmt.Errorf("%w: the offset of %s is not measured yet", ErrVMUnknown, vm)
	case !fitsOf(q.ceilingNeed, c.pool):
		return CeilingReservation{}, fmt.Errorf("%w: %s needs %d to reach its full size, pool %d", ErrDoesNotFit, vm, q.ceilingNeed, c.pool)
	}
	l.resSeq++
	res := CeilingReservation{VM: vm, From: q.assigned, Target: q.cfg.Policy.Max, Seq: l.resSeq}
	cp := res
	l.vm(vm).ceiling = &cp
	l.refresh("")
	return res, nil
}

// CommitCeiling ends a ceiling reservation, successful or not. out is what the
// host reported after the attempt; with a zero out the target stays counted
// until the host reports the VM again.
func (l *Ledger) CommitCeiling(res CeilingReservation, out ResizeOutcome) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	v := l.vms[res.VM]
	if v == nil || v.ceiling == nil || v.ceiling.Seq != res.Seq {
		return fmt.Errorf("%w: ceiling of %s", ErrStaleReservation, res.VM)
	}
	v.ceiling = nil
	if out.ObservedAt.IsZero() {
		v.addHold(res.Target, l.clk.Now())
	} else {
		l.applyOutcome(res.VM, out)
	}
	l.refresh("")
	return nil
}

// kubeletStartQuantities sets what a kubelet start needs of a VM: the grow to
// policy.max while kubelet waits, and no shrink until kubelet has read the
// size of the machine.
func (l *Ledger) kubeletStartQuantities(q *vmQ, v *vmState, now time.Time) {
	if !q.cfg.kubeletLimited() || v.guest == nil || v.kubeletStart.IsZero() {
		return
	}
	starting := v.guest.KubeletStarting
	// The Node object keeps the capacity of the previous kubelet until the new
	// one reports, so only a report after the start counts.
	reported := v.nodeReportedAt.After(v.kubeletStart) && q.kubelet == KubeletCapacityCurrent
	q.kubeletStarting = starting || !reported && now.Sub(v.kubeletStart) <= KubeletStartHold
	if starting && q.usedKnown && q.assignedFresh {
		q.ceilingNeed = max(q.cfg.Policy.Max-q.assigned-q.inflight, 0)
	}
}
