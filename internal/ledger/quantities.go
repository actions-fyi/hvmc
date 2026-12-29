package ledger

import (
	"slices"
	"strings"
	"time"
)

// The formulas of DESIGN §3.1, as pure functions.

// quantizeUp rounds x up to a multiple of step; x ≤ 0 yields 0.
func quantizeUp(x, step int64) int64 {
	if x <= 0 {
		return 0
	}
	if step <= 1 {
		return x
	}
	return ((x-1)/step + 1) * step
}

// effBaseOf = max(base, used − leased); used counts only when known.
func effBaseOf(base, used int64, usedKnown bool, leased int64) int64 {
	if !usedKnown {
		return base
	}
	return max(base, used-leased)
}

// systemOf = max(base, used − podUsed): the OS, kubelet and container runtime
// of a VM with a node. nonPodUsed is used − podUsed.
func systemOf(base, nonPodUsed int64) int64 { return max(base, nonPodUsed) }

// ordinaryOf = max(ordinaryMin, Σ max(request, working set)) over the pods
// that hold no lease; leased reports whether a request holds memory.
func ordinaryOf(ordinaryMin int64, pods []PodUsage, leased func(RequestID) bool) int64 {
	var sum int64
	for _, p := range pods {
		if p.Lease == "" || !leased(p.Lease) {
			sum += max(p.Request, p.WorkingSet)
		}
	}
	return max(ordinaryMin, sum)
}

// nodeFloorOf = max(system + ordinary + leased, used) + margin, the floor of a
// VM with a node.
func nodeFloorOf(system, ordinary, leased, used, margin int64) int64 {
	return max(system+ordinary+leased, used) + margin
}

// floorOf = effBase + leased + margin, the floor of a VM without a node.
func floorOf(effBase, leased, margin int64) int64 { return effBase + leased + margin }

// committedInput are the inputs of committedOf.
type committedInput struct {
	managed  bool
	mode     Mode
	dmAcct   DMAccounting
	assigned int64
	floor    int64
	// dynamicMax is the DM maximum; only meaningful when dynamic is set.
	dynamic    bool
	dynamicMax int64
	// inflightTarget is the highest assignment an in-flight grow may reach.
	inflightTarget int64
}

// committedOf implements committed(vm). In-flight grow targets are included so
// that a reservation counts in committed before the resize lands (§3.2).
func committedOf(in committedInput) int64 {
	if !in.managed {
		if in.dynamic {
			return in.dynamicMax
		}
		return in.assigned
	}
	switch in.mode {
	case ModeFixed:
		return in.assigned
	case ModeDynamic:
		if in.dmAcct == DMAccountingMaximum && in.dynamic {
			return max(in.dynamicMax, in.assigned, in.inflightTarget)
		}
		return max(in.assigned, in.floor, in.inflightTarget)
	default:
		return max(in.assigned, in.floor, in.inflightTarget)
	}
}

// poolOf = min(capacity − reserve − Σ committed, hostFree − reserve).
func poolOf(capacity, reserve, sumCommitted, hostFree int64) int64 {
	return min(capacity-reserve-sumCommitted, hostFree-reserve)
}

// deltaOf = quantize_up(bytes − max(headroom, 0), step).
func deltaOf(bytes, headroom, step int64) int64 {
	return quantizeUp(bytes-max(headroom, 0), step)
}

// fitsOf = delta == 0 OR pool ≥ delta.
func fitsOf(delta, pool int64) bool { return delta == 0 || pool >= delta }

// usableMaxOf = min(policy.max, node capacity + offset): the largest
// assignment kubelet can hand to pods.
func usableMaxOf(policyMax, capacity, offset int64) int64 { return min(policyMax, capacity+offset) }

// kubeletStaleOf reports whether kubelet can use less than policy.max by more
// than a step plus what the kernel may need to manage hot-added memory (1/64).
func kubeletStaleOf(policyMax, usableMax, step int64) bool {
	return policyMax-usableMax > step+policyMax/64
}

// vmQ are the computed quantities of one VM at one instant.
type vmQ struct {
	managed       bool
	cfg           VMConfig
	state         VMState
	assigned      int64
	assignedFresh bool
	startup       int64
	dynamic       *DynamicMemory
	observedAt    time.Time
	used          int64
	available     int64
	usedKnown     bool
	guestTotal    int64
	commitLimit   int64
	margin        int64
	leased        int64
	effBase       int64
	system        int64
	ordinary      int64
	podData       PodDataState
	kubelet       KubeletCapacityState
	usableMax     int64
	// kubeletStarting: kubelet is starting or has not reported its capacity
	// since, so the VM must not shrink. ceilingNeed is what the VM still has
	// to grow for it.
	kubeletStarting bool
	ceilingNeed     int64
	floor           int64
	headroom        int64
	committed       int64
	inflight        int64
	// busy: a grow with a resize, a hold, a shrink or a ceiling is in flight.
	busy bool
}

func (q *vmQ) view(name VMName) VMView {
	v := VMView{
		Name: name, Managed: q.managed, Mode: q.cfg.Mode, GuestOS: q.cfg.GuestOS, State: q.state,
		Assigned: q.assigned, Startup: q.startup, ObservedAt: q.observedAt,
		UsedKnown: q.usedKnown, Used: q.used, Available: q.available,
		GuestTotal: q.guestTotal, CommitLimit: q.commitLimit,
		Base: q.cfg.Base, Margin: q.margin, Leased: q.leased, EffBase: q.effBase,
		System: q.system, Ordinary: q.ordinary, PodData: q.podData,
		KubeletCapacity: q.kubelet, UsableMax: q.usableMax,
		Floor: q.floor, Headroom: q.headroom, Committed: q.committed,
	}
	if q.cfg.Policy != nil {
		v.PolicyMax = q.cfg.Policy.Max
	}
	if q.dynamic != nil {
		d := *q.dynamic
		v.Dynamic = &d
	}
	return v
}

// calc is the ledger's quantities at one instant.
type calc struct {
	now       time.Time
	frozen    bool
	capacity  int64
	committed int64
	inflight  int64
	debt      int64
	pool      int64
	names     []VMName
	vms       map[VMName]*vmQ
}

type vmAgg struct {
	leased int64
	target int64
	busy   bool
}

func (l *Ledger) fresh(now, at time.Time) bool {
	return !at.IsZero() && now.Sub(at) <= l.cfg.StaleAfter
}

// compute derives every quantity from the current state.
func (l *Ledger) compute() *calc {
	now := l.clk.Now()
	c := &calc{now: now, vms: map[VMName]*vmQ{}}
	c.frozen = l.agentState(l.cfg.HostAgent) != AgentReady || !l.host.seen || !l.fresh(now, l.host.observedAt)

	agg := l.aggregateLeases()
	c.names = l.vmNames()
	for _, name := range c.names {
		a := agg[name]
		if a == nil {
			a = &vmAgg{}
		}
		q := l.vmQuantities(name, now, a)
		c.vms[name] = q
		c.committed += q.committed
		c.inflight += q.inflight
	}
	for _, d := range l.debts {
		c.debt += d.bytes
	}
	c.capacity = l.cfg.Capacity
	if c.capacity <= 0 {
		c.capacity = l.host.total
	}
	c.pool = poolOf(c.capacity, l.cfg.Reserve, c.committed, l.host.free-c.inflight-c.debt)
	return c
}

// aggregateLeases sums, per VM, the bytes of leases holding memory and the
// highest target of in-flight growing reservations.
func (l *Ledger) aggregateLeases() map[VMName]*vmAgg {
	agg := map[VMName]*vmAgg{}
	for _, le := range l.leases {
		if !le.phase.holdsMemory() || le.req.VM == "" {
			continue
		}
		a := agg[le.req.VM]
		if a == nil {
			a = &vmAgg{}
			agg[le.req.VM] = a
		}
		a.leased += le.req.Bytes
		if le.phase.inFlight() && le.res.Delta > 0 {
			a.target = max(a.target, le.res.Target)
			a.busy = true
		}
	}
	return agg
}

// vmNames returns the configured VMs plus the unmanaged VMs the host
// reports, sorted by name.
func (l *Ledger) vmNames() []VMName {
	var names []VMName
	for name := range l.vmCfg {
		names = append(names, name)
	}
	for name, v := range l.vms {
		if _, ok := l.vmCfg[name]; !ok && v.hostSeen {
			names = append(names, name)
		}
	}
	slices.SortFunc(names, func(a, b VMName) int { return strings.Compare(string(a), string(b)) })
	return names
}

func (l *Ledger) vmQuantities(name VMName, now time.Time, a *vmAgg) *vmQ {
	v := l.vms[name]
	if v == nil {
		v = &vmState{}
	}
	cfg, managed := l.vmCfg[name]
	q := &vmQ{managed: managed, cfg: cfg, leased: a.leased, busy: a.busy}
	if v.hostSeen {
		q.assigned, q.startup, q.observedAt = v.assigned, v.startup, v.observedAt
		q.dynamic = v.dynamic
		q.assignedFresh = l.fresh(now, v.observedAt)
	}
	if !managed {
		q.state = VMUnmanaged
		q.committed = committedOf(committedInput{
			assigned: q.assigned, dynamic: q.dynamic != nil, dynamicMax: dynMax(q.dynamic),
		})
		return q
	}
	if g := v.guest; g != nil && l.fresh(now, g.ObservedAt) {
		q.usedKnown = true
		q.used = g.used()
		q.available = g.Available
		q.guestTotal, q.commitLimit = g.Total, g.CommitLimit
	}
	q.margin = l.cfg.margin(cfg)
	if cfg.Node == "" {
		q.effBase = effBaseOf(cfg.Base, q.used, q.usedKnown, q.leased)
		q.floor = floorOf(q.effBase, q.leased, q.margin)
	} else {
		l.nodeQuantities(q, v, now)
	}
	l.kubeletQuantities(q, v)

	target := a.target
	if v.holdTarget > 0 {
		target = max(target, v.holdTarget)
		q.busy = true
	}
	if v.ceiling != nil {
		target = max(target, v.ceiling.Target)
		q.busy = true
	}
	forHeadroom := q.assigned
	if v.shrink != nil {
		forHeadroom = min(forHeadroom, v.shrink.Target)
		q.busy = true
	}
	q.headroom = forHeadroom - q.floor
	if target > q.assigned {
		q.inflight = target - q.assigned
	}
	l.kubeletStartQuantities(q, v, now)
	q.committed = committedOf(committedInput{
		managed: true, mode: cfg.Mode, dmAcct: l.cfg.DMAccounting,
		assigned: q.assigned, floor: q.floor,
		dynamic: q.dynamic != nil, dynamicMax: dynMax(q.dynamic),
		inflightTarget: target,
	})

	switch {
	case !q.assignedFresh:
		q.state = VMMissing
	case !q.usedKnown || l.agentState(cfg.GuestAgent) != AgentReady || q.podData == PodDataMissing:
		q.state = VMUnknown
	default:
		q.state = VMReady
	}
	return q
}

// nodeQuantities sets the pod-aware quantities of a VM with a node. Values
// whose readings are stale keep their last known value, so stale data never
// lowers the floor (§3.1).
func (l *Ledger) nodeQuantities(q *vmQ, v *vmState, now time.Time) {
	q.system = systemOf(q.cfg.Base, v.nonPodUsed)
	q.ordinary = q.cfg.OrdinaryMin
	switch {
	case v.pods == nil:
		q.podData = PodDataMissing
	case l.fresh(now, v.pods.ObservedAt):
		q.podData = PodDataFresh
		q.ordinary = ordinaryOf(q.cfg.OrdinaryMin, v.pods.Pods, l.holdsMemory)
	default:
		q.podData = PodDataStale
		q.ordinary = max(
			ordinaryOf(q.cfg.OrdinaryMin, v.pods.Pods, l.holdsMemory),
			ordinaryOf(q.cfg.OrdinaryMin, v.heldPods, l.holdsMemory),
		)
	}
	q.effBase = q.system + q.ordinary
	q.floor = nodeFloorOf(q.system, q.ordinary, q.leased, v.guest.used(), q.margin)
}

// kubeletQuantities sets usableMax on a VM that kubelet's start size limits.
func (l *Ledger) kubeletQuantities(q *vmQ, v *vmState) {
	if !q.cfg.kubeletLimited() {
		return
	}
	if v.nodeCapacity <= 0 || v.offset == nil {
		q.kubelet = KubeletCapacityUnknown
		return
	}
	q.kubelet = KubeletCapacityCurrent
	q.usableMax = usableMaxOf(q.cfg.Policy.Max, v.nodeCapacity, *v.offset)
	if kubeletStaleOf(q.cfg.Policy.Max, q.usableMax, l.cfg.Step) {
		q.kubelet = KubeletCapacityStale
	}
}

// holdsMemory reports whether request id is a lease that counts in leased(vm).
func (l *Ledger) holdsMemory(id RequestID) bool {
	le, ok := l.leases[id]
	return ok && le.phase.holdsMemory()
}

func dynMax(d *DynamicMemory) int64 {
	if d == nil {
		return 0
	}
	return d.Maximum
}
