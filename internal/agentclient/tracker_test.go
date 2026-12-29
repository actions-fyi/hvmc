package agentclient_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
	"github.com/actions-fyi/hvmc/internal/agentclient"
	"github.com/actions-fyi/hvmc/internal/fake"
	"github.com/actions-fyi/hvmc/internal/ledger"
	"github.com/actions-fyi/hvmc/internal/policy"
)

// grant puts a 1Gi lease on vm-a into Granted (no resize needed: vm-a has
// 8Gi assigned, floor 4Gi base + 2Gi margin).
func (e *env) grant(id ledger.RequestID) {
	e.t.Helper()
	_, err := e.led.Enqueue(ledger.Request{ID: id, Kind: ledger.KindExternal, VM: "vm-a", Bytes: gib})
	must(e.t, err)
	res, err := e.led.Reserve(id, "vm-a")
	must(e.t, err)
	must(e.t, e.led.Commit(res, ledger.ResizeOutcome{}))
}

// wantGranted fails unless the lease ext-a is Granted.
func (e *env) wantGranted() {
	e.t.Helper()
	const id ledger.RequestID = "ext-a"
	lv, ok := e.led.Lease(id)
	if !ok || lv.Phase != ledger.PhaseGranted {
		e.t.Fatalf("lease %s = %+v, %v; want Granted", id, lv, ok)
	}
}

// wantOffsetFromSecondRound fails unless offset(vm-a) is missing after one
// round and 256Mi after the next: it needs a host reading on either side of
// the guest reading.
func (e *env) wantOffsetFromSecondRound(tr *agentclient.Tracker) {
	e.t.Helper()
	if _, ok := tr.Baseline("vm-a"); ok {
		e.t.Error("offset(vm-a) recorded from a single host reading")
	}
	tr.Poll(e.ctx)
	if off, ok := tr.Baseline("vm-a"); !ok || off.Offset != 256*mib {
		e.t.Errorf("offset(vm-a) = %d, %v; want 256Mi", off.Offset, ok)
	}
}

func TestTrackerFeedsLedger(t *testing.T) {
	e := newEnv(t)
	tr := e.tracker()
	e.wantState(tr, "host", ledger.AgentUnknown)
	if !e.led.Snapshot().Frozen {
		t.Fatal("ledger not frozen before the host agent was seen")
	}

	tr.Poll(e.ctx)
	e.wantState(tr, "host", ledger.AgentReady)
	e.wantState(tr, "vm-a", ledger.AgentReady)
	snap := e.led.Snapshot()
	if snap.Frozen || snap.HostFree != 46*gib || snap.Agents["host"] != ledger.AgentReady || snap.Agents["vm-a"] != ledger.AgentReady {
		t.Fatalf("ledger snapshot = %+v", snap)
	}
	vm := e.vmA()
	if vm.State != ledger.VMReady || vm.Assigned != 8*gib || !vm.UsedKnown || vm.Used != 3*gib {
		t.Errorf("vm-a = %+v", vm)
	}
	e.wantOffsetFromSecondRound(tr)

	st, _ := tr.Status("host")
	if st.Version != fake.DefaultAgentVersion || !st.LastSeen.Equal(t0) || st.Reason != agentclient.StateReasonServing ||
		!st.CertificateValid || st.CertNotAfter.IsZero() || st.Role != agentclient.RoleHost {
		t.Errorf("host status = %+v", st)
	}
	if got := len(tr.Statuses()); got != 2 {
		t.Errorf("%d statuses", got)
	}
	if e.events.count("host", agentclient.ReasonAgentReady) != 1 || e.events.count("vm-a", agentclient.ReasonAgentReady) != 1 {
		t.Errorf("events = %+v", e.events.events)
	}
	if up := e.gauge("hvmc_agent_up", map[string]string{"agent": "host", "role": "host"}); up != 1 {
		t.Errorf("hvmc_agent_up = %v", up)
	}
	if exp := e.gauge("hvmc_agent_cert_expiry_seconds", map[string]string{"agent": "vm-a"}); exp != float64(st.CertNotAfter.Unix()) && exp <= 0 {
		t.Errorf("hvmc_agent_cert_expiry_seconds = %v", exp)
	}
}

// Acceptance: the host agent going down freezes the ledger after three
// failed checks; nothing is revoked.
func TestHostAgentDownFreezesLedger(t *testing.T) {
	e := newEnv(t)
	tr := e.tracker()
	tr.Poll(e.ctx)
	e.grant("ext-a")

	e.stop("host")
	for i := 1; i <= 2; i++ {
		tr.Poll(e.ctx)
		e.wantState(tr, "host", ledger.AgentReady)
		if e.led.Snapshot().Frozen {
			t.Fatalf("ledger frozen after %d failed checks", i)
		}
	}
	tr.Poll(e.ctx)
	e.wantState(tr, "host", ledger.AgentUnreachable)
	st, _ := tr.Status("host")
	if st.ConsecutiveFailures != 3 || st.Reason != agentclient.StateReasonUnreachable {
		t.Errorf("host status = %+v", st)
	}
	if !e.led.Snapshot().Frozen {
		t.Fatal("ledger not frozen with the host agent Unreachable")
	}
	e.wantGranted()
	_, err := e.led.Enqueue(ledger.Request{ID: "ext-b", Kind: ledger.KindExternal, VM: "vm-a", Bytes: gib})
	must(t, err)
	_, err = e.led.Reserve("ext-b", "vm-a")
	wantErr(t, err, ledger.ErrFrozen)
	e.wantState(tr, "vm-a", ledger.AgentReady)

	tr.Poll(e.ctx)
	if n := e.events.count("host", agentclient.ReasonAgentUnreachable); n != 1 {
		t.Errorf("%d AgentUnreachable events", n)
	}
	if v := e.gauge("hvmc_agent_state", map[string]string{"agent": "host", "state": "Unreachable"}); v != 1 {
		t.Errorf("hvmc_agent_state{Unreachable} = %v", v)
	}
	if v := e.gauge("hvmc_agent_up", map[string]string{"agent": "host"}); v != 0 {
		t.Errorf("hvmc_agent_up = %v", v)
	}

	// The agent comes back on a new address: one good check unfreezes.
	e.restart(tr, "host")
	tr.Poll(e.ctx)
	e.wantState(tr, "host", ledger.AgentReady)
	if e.led.Snapshot().Frozen {
		t.Error("ledger still frozen after the host agent recovered")
	}
	e.wantGranted()
	if n := e.events.count("host", agentclient.ReasonAgentReady); n != 2 {
		t.Errorf("%d AgentReady events", n)
	}
}

// Acceptance: a guest agent going down makes its VM Unknown; leases stay.
func TestGuestAgentDownMakesVMUnknown(t *testing.T) {
	e := newEnv(t)
	tr := e.tracker()
	tr.Poll(e.ctx)
	e.grant("ext-a")

	e.stop("vm-a")
	for range 3 {
		tr.Poll(e.ctx)
	}
	e.wantState(tr, "vm-a", ledger.AgentUnreachable)
	e.wantState(tr, "host", ledger.AgentReady)
	if vm := e.vmA(); vm.State != ledger.VMUnknown {
		t.Errorf("vm-a state = %s, want Unknown", vm.State)
	}
	snap := e.led.Snapshot()
	if snap.Frozen {
		t.Error("ledger frozen by a guest agent")
	}
	e.wantGranted()

	// A grant that needs no resize is still possible on an Unknown VM.
	_, err := e.led.Enqueue(ledger.Request{ID: "ext-b", Kind: ledger.KindExternal, VM: "vm-a", Bytes: 512 * mib})
	must(t, err)
	_, err = e.led.Reserve("ext-b", "vm-a")
	must(t, err)
}

func TestDegraded(t *testing.T) {
	e := newEnv(t)
	tr := e.tracker()
	tr.Poll(e.ctx)

	// NOT_SERVING → Degraded at the next check; the VM is Unknown.
	must(t, e.sim.SetNotServing("vm-a", true))
	tr.Poll(e.ctx)
	e.wantState(tr, "vm-a", ledger.AgentDegraded)
	if st, _ := tr.Status("vm-a"); st.Reason != agentclient.StateReasonNotServing {
		t.Errorf("reason = %s", st.Reason)
	}
	if vm := e.vmA(); vm.State != ledger.VMUnknown {
		t.Errorf("vm-a state = %s", vm.State)
	}
	must(t, e.sim.SetNotServing("vm-a", false))
	tr.Poll(e.ctx)
	e.wantState(tr, "vm-a", ledger.AgentReady)

	// Stale host data → Degraded → frozen.
	must(t, e.sim.SetStale("host", 0))
	e.clk.Advance(31 * time.Second)
	tr.Poll(e.ctx)
	e.wantState(tr, "host", ledger.AgentDegraded)
	if st, _ := tr.Status("host"); st.Reason != agentclient.StateReasonDataStale {
		t.Errorf("reason = %s", st.Reason)
	}
	if !e.led.Snapshot().Frozen {
		t.Error("ledger not frozen with stale host data")
	}
	if n := e.events.count("host", agentclient.ReasonAgentDegraded); n != 1 {
		t.Errorf("%d AgentDegraded events", n)
	}
	must(t, e.sim.ClearStale("host"))
	tr.Poll(e.ctx)
	e.wantState(tr, "host", ledger.AgentReady)
}

func TestTrackerRunsWatchesAndLoops(t *testing.T) {
	e := newEnv(t)
	tr := e.tracker()
	ctx := e.ctx
	done := make(chan error, 1)
	go func() { done <- tr.Start(ctx) }()
	changes, cancel := tr.Subscribe()
	defer cancel()

	// The health watch alone makes an agent Ready once data is in: the
	// WatchMemory stream delivers the guest's data.
	eventually(t, "the guest is Ready from its watches", func() bool {
		return e.state(tr, "vm-a") == ledger.AgentReady
	})
	select {
	case <-changes:
	default:
		t.Error("no change notification")
	}

	// WatchVMs delivers VM changes without a poll.
	must(t, e.sim.UpdateVM("vm-a", func(v *fake.VMSpec) { v.Startup = 9 * fake.GiB; v.Assigned = nil }))
	eventually(t, "the ledger sees the new assignment", func() bool {
		v := e.vmA()
		return v.Assigned == 9*gib
	})
	// The health watch reports NOT_SERVING without a poll.
	must(t, e.sim.SetNotServing("vm-a", true))
	eventually(t, "the guest is Degraded", func() bool { return e.state(tr, "vm-a") == ledger.AgentDegraded })

	// The loop checks once per interval of the clock.
	before := e.sim.CallCount("host", "GetHost")
	eventually(t, "the loop polled the host", func() bool {
		e.clk.Advance(agentclient.DefaultCheckInterval)
		return e.sim.CallCount("host", "GetHost") > before
	})
	if err := tr.Start(ctx); err == nil {
		t.Error("second Start succeeded")
	}
}

func TestConfigureRemovesAgents(t *testing.T) {
	e := newEnv(t)
	tr := e.tracker()
	tr.Poll(e.ctx)
	e.hc.Spec.VMs = nil
	must(t, tr.Configure(e.ctx, e.hc))
	if _, ok := tr.Status("vm-a"); ok {
		t.Error("vm-a still tracked")
	}
	if s := e.led.Snapshot().Agents["vm-a"]; s != ledger.AgentUnknown {
		t.Errorf("ledger state of vm-a = %s", s)
	}
	if v := e.gauge("hvmc_agent_up", map[string]string{"agent": "vm-a"}); v != -1 {
		t.Errorf("hvmc_agent_up for a removed agent = %v", v)
	}
	if _, ok := tr.Baseline("vm-a"); ok {
		t.Error("offset kept for a removed agent")
	}
}

// A check that was in flight when its agent was removed (it returns
// context.Canceled) must not bring the agent's ledger state or metrics back.
func TestRemovedAgentIgnoresInFlightResults(t *testing.T) {
	e := newEnv(t)
	tr := e.tracker()
	tr.Poll(e.ctx)
	e.wantState(tr, "vm-a", ledger.AgentReady)
	old := agentclient.TrackedForTest(tr, "vm-a")
	e.hc.Spec.VMs = nil
	must(t, tr.Configure(e.ctx, e.hc))
	for range agentclient.DefaultFailureThreshold {
		agentclient.RecordCheckForTest(tr, old, context.Canceled)
	}
	if s := e.led.Snapshot().Agents["vm-a"]; s != ledger.AgentUnknown {
		t.Errorf("ledger state of the removed vm-a = %s, want Unknown", s)
	}
	if v := e.gauge("hvmc_agent_up", map[string]string{"agent": "vm-a"}); v != -1 {
		t.Errorf("hvmc_agent_up for the removed vm-a = %v, want no series", v)
	}
	if n := e.events.count("vm-a", agentclient.ReasonAgentUnreachable); n != 0 {
		t.Errorf("%d Unreachable events for the removed vm-a", n)
	}
}

// Readings that were in flight when their agent was removed must not reach
// the ledger, which removeLocked has already reset for that agent.
func TestRemovedAgentReadingsDoNotReachLedger(t *testing.T) {
	e := newEnv(t)
	tr := e.tracker()
	tr.Poll(e.ctx)
	guest := agentclient.TrackedForTest(tr, "vm-a")
	host := agentclient.TrackedForTest(tr, "host")
	before := e.led.Snapshot()
	usedBefore := e.vmA().Used
	e.hc.Spec.VMs, e.hc.Spec.Agents = nil, nil
	must(t, tr.Configure(e.ctx, e.hc))

	e.clk.Advance(time.Second)
	agentclient.ObserveGuestForTest(tr, guest, agentclient.GuestMemory{
		Total: 8 * gib, Available: gib, ObservedAt: e.clk.Now(),
	})
	agentclient.ObserveHostForTest(tr, host, agentclient.HostInfo{
		Name: "host", Total: 64 * gib, Free: 10 * gib, ObservedAt: e.clk.Now(),
	}, nil)
	if used := e.vmA().Used; used != usedBefore {
		t.Errorf("used of vm-a = %d after a late reading, want %d", used, usedBefore)
	}
	if free := e.led.Snapshot().HostFree; free != before.HostFree {
		t.Errorf("host free = %d after a late reading, want %d", free, before.HostFree)
	}
}

// A reading an agent dates in the future (its clock is ahead) counts as
// observed when the coordinator received it, so the agent still turns
// stale once no newer data arrives.
func TestFutureTimestampsAreClampedToReceiveTime(t *testing.T) {
	e := newEnv(t)
	tr := e.tracker()
	tr.Poll(e.ctx)
	e.wantState(tr, "vm-a", ledger.AgentReady)
	guest := agentclient.TrackedForTest(tr, "vm-a")
	agentclient.ObserveGuestForTest(tr, guest, agentclient.GuestMemory{
		Total: 8 * gib, Available: 5 * gib, ObservedAt: e.clk.Now().Add(time.Hour),
	})
	e.clk.Advance(ledger.DefaultStaleAfter + time.Second)
	agentclient.RecordCheckForTest(tr, guest, nil)
	if st, _ := tr.Status("vm-a"); st.State != ledger.AgentDegraded || st.Reason != agentclient.StateReasonDataStale {
		t.Errorf("vm-a = %s/%s after staleAfter with a future-dated reading, want Degraded/%s", st.State, st.Reason, agentclient.StateReasonDataStale)
	}
	if vm := e.vmA(); vm.UsedKnown {
		t.Errorf("ledger still uses vm-a's future-dated reading: %+v", vm)
	}
}

// A hung agent costs one Check timeout per round, not the longer deadline
// of the data polls, so it turns Unreachable after FailureThreshold
// rounds of about CheckInterval + CheckTimeout (DESIGN §4.8).
func TestHungAgentFailsWithinCheckTimeout(t *testing.T) {
	e := newEnv(t)
	tr := e.tracker(func(o *agentclient.TrackerOptions) {
		o.CallTimeout, o.CheckTimeout = time.Second, 100*time.Millisecond
	})
	// The first poll also dials the agent (TCP and TLS on loopback), which a
	// cold CI runner may not finish within the 100ms Check timeout; poll
	// until the connection is up. Only the hung polls below are timed.
	for range 5 {
		if tr.Poll(e.ctx); e.state(tr, "host") == ledger.AgentReady {
			break
		}
	}
	e.wantState(tr, "host", ledger.AgentReady)
	must(t, e.sim.SetHang("host", "*"))
	for range agentclient.DefaultFailureThreshold {
		start := time.Now()
		tr.Poll(e.ctx)
		if d := time.Since(start); d >= 600*time.Millisecond {
			t.Fatalf("a poll of the hung host took %s, want about the Check timeout (100ms), not the data deadline (1s)", d)
		}
	}
	e.wantState(tr, "host", ledger.AgentUnreachable)
}

// A frozen reading from an agent whose clock runs ahead keeps the time it
// was first received: polling it again does not make it fresh again.
func TestRepeatedFutureReadingKeepsFirstReceiveTime(t *testing.T) {
	e := newEnv(t)
	tr := e.tracker()
	tr.Poll(e.ctx)
	guest := agentclient.TrackedForTest(tr, "vm-a")
	frozen := agentclient.GuestMemory{Total: 8 * gib, Available: 5 * gib, ObservedAt: e.clk.Now().Add(time.Hour)}
	agentclient.ObserveGuestForTest(tr, guest, frozen)
	e.clk.Advance(ledger.DefaultStaleAfter / 2)
	agentclient.ObserveGuestForTest(tr, guest, frozen) // the same reading again
	e.clk.Advance(ledger.DefaultStaleAfter/2 + time.Second)
	agentclient.RecordCheckForTest(tr, guest, nil)
	if st, _ := tr.Status("vm-a"); st.State != ledger.AgentDegraded || st.Reason != agentclient.StateReasonDataStale {
		t.Errorf("vm-a = %s/%s with a frozen future-dated reading, want Degraded/%s", st.State, st.Reason, agentclient.StateReasonDataStale)
	}
}

// The ledger covers one Hyper-V host, so a HostConfig with a second host
// agent is refused and the tracker keeps its previous configuration.
func TestConfigureRefusesSecondHostAgent(t *testing.T) {
	e := newEnv(t)
	tr := e.tracker()
	tr.Poll(e.ctx)
	two := e.hc.DeepCopy()
	two.Spec.Agents = append(two.Spec.Agents, v1alpha1.AgentSpec{Name: "host-2", DNSName: "host-2.example.com"})
	if err := tr.Configure(e.ctx, two); !errors.Is(err, agentclient.ErrSeveralHostAgents) {
		t.Fatalf("Configure(two host agents) = %v, want ErrSeveralHostAgents", err)
	}
	if _, ok := tr.Status("host-2"); ok {
		t.Error("the second host agent is tracked")
	}
	e.wantState(tr, "host", ledger.AgentReady)
}

// offset(vm) is recorded only from a guest reading taken between two host
// readings that report the same assigned memory, so a resize between the
// host and the guest reading cannot bake a wrong offset in.
func TestOffsetNotTakenAcrossResize(t *testing.T) {
	e := newEnv(t)
	tr := e.tracker()
	host := agentclient.TrackedForTest(tr, "host")
	guest := agentclient.TrackedForTest(tr, "vm-a")
	hostAt := func(assigned int64) {
		agentclient.ObserveHostForTest(tr, host, agentclient.HostInfo{Name: "host", Total: 64 * gib, Free: 40 * gib, ObservedAt: e.clk.Now()},
			[]agentclient.VMInfo{{Name: "vm-a", State: agentclient.VMStateRunning, Assigned: assigned, Startup: assigned, ObservedAt: e.clk.Now()}})
		e.clk.Advance(time.Second)
	}
	guestAt := func(total int64) {
		agentclient.ObserveGuestForTest(tr, guest, agentclient.GuestMemory{Total: total, Available: gib, ObservedAt: e.clk.Now()})
		e.clk.Advance(time.Second)
	}
	hostAt(8 * gib)
	guestAt(10*gib - 256*mib) // the VM was grown to 10Gi in between
	hostAt(10 * gib)
	if off, ok := tr.Baseline("vm-a"); ok {
		t.Fatalf("offset(vm-a) = %d recorded across a resize", off.Offset)
	}
	hostAt(10 * gib)
	guestAt(10*gib - 256*mib)
	if _, ok := tr.Baseline("vm-a"); ok {
		t.Fatal("offset(vm-a) recorded before a host reading followed the guest reading")
	}
	hostAt(10 * gib)
	if off, ok := tr.Baseline("vm-a"); !ok || off.Offset != 256*mib {
		t.Errorf("offset(vm-a) = %d, %v; want 256Mi", off.Offset, ok)
	}
}

// Agents that share a name (a VM named like the host agent) are refused by
// the tracker and the pool alike, and neither changes.
func TestDuplicateAgentNamesRefused(t *testing.T) {
	e := newEnv(t)
	tr := e.tracker()
	tr.Poll(e.ctx)
	dup := e.hc.DeepCopy()
	dup.Spec.VMs = append(dup.Spec.VMs, v1alpha1.VMSpec{Name: "host", GuestAgent: &v1alpha1.GuestAgentSpec{Address: "127.0.0.1"}})
	if err := tr.Configure(e.ctx, dup); !errors.Is(err, agentclient.ErrDuplicateAgent) {
		t.Fatalf("Tracker.Configure(duplicate) = %v, want ErrDuplicateAgent", err)
	}
	if err := e.pool.Sync(e.ctx, agentclient.Endpoints(dup)); !errors.Is(err, agentclient.ErrDuplicateAgent) {
		t.Fatalf("Pool.Sync(duplicate) = %v, want ErrDuplicateAgent", err)
	}
	if st, ok := tr.Status("host"); !ok || st.Role != agentclient.RoleHost {
		t.Errorf("host status after a refused configuration = %+v, %v", st, ok)
	}
	if _, err := e.pool.Host("host"); err != nil {
		t.Errorf("Pool.Host(host) after a refused Sync = %v", err)
	}
	tr.Poll(e.ctx)
	e.wantState(tr, "host", ledger.AgentReady)
}

// Acceptance: a policy mismatch sends the proposal exactly once per digest.
func TestPolicyProposedOncePerDigest(t *testing.T) {
	e := newEnv(t)
	tr := e.tracker()
	for range 3 {
		tr.Poll(e.ctx)
	}
	if n := e.sim.CallCount("host", "ProposePolicy"); n != 1 {
		t.Fatalf("ProposePolicy called %d times, want 1", n)
	}
	st, _ := tr.Status("host")
	want := agentclient.DesiredPolicy(e.hc, 64*gib).Digest()
	if p := st.Policy; p == nil || p.InSync || p.Desired != want || p.Pending != want || p.Err != nil {
		t.Fatalf("policy status = %+v", p)
	}
	if _, pending := e.sim.PolicyDigests(); pending != want {
		t.Errorf("agent's pending digest = %s, want %s", pending, want)
	}
	if e.events.count("host", agentclient.ReasonPolicyOutOfSync) != 1 || e.events.count("host", agentclient.ReasonPolicyProposed) != 1 {
		t.Errorf("events = %+v", e.events.events)
	}

	// A HostConfig change makes a new digest: proposed once more.
	e.hc.Spec.VMs[0].Policy = &v1alpha1.VMPolicy{Min: mustQuantity("6Gi"), Max: mustQuantity("24Gi")}
	must(t, tr.Configure(e.ctx, e.hc))
	for range 2 {
		tr.Poll(e.ctx)
	}
	if n := e.sim.CallCount("host", "ProposePolicy"); n != 2 {
		t.Fatalf("ProposePolicy called %d times after the change, want 2", n)
	}

	// Activating the pending policy on the host brings it in sync.
	must(t, e.sim.ActivatePendingPolicy())
	tr.Poll(e.ctx)
	if st, _ := tr.Status("host"); st.Policy == nil || !st.Policy.InSync {
		t.Errorf("policy status after activation = %+v", st.Policy)
	}
	if e.events.count("host", agentclient.ReasonPolicyInSync) != 1 {
		t.Errorf("events = %+v", e.events.events)
	}
	if n := e.sim.CallCount("host", "ProposePolicy"); n != 2 {
		t.Errorf("ProposePolicy called %d times in sync", n)
	}
}

func TestPolicyProposalRetriedOnlyWhenRetryable(t *testing.T) {
	e := newEnv(t)
	tr := e.tracker(func(o *agentclient.TrackerOptions) { o.CallTimeout = 300 * time.Millisecond })
	must(t, e.sim.SetHang("host", "ProposePolicy"))
	tr.Poll(e.ctx)
	st, _ := tr.Status("host")
	if st.Policy == nil || !errors.Is(st.Policy.Err, agentclient.ErrDeadlineExceeded) {
		t.Fatalf("policy status = %+v", st.Policy)
	}
	must(t, e.sim.SetHang("host"))
	tr.Poll(e.ctx)
	if n := e.sim.CallCount("host", "ProposePolicy"); n != 2 {
		t.Errorf("ProposePolicy called %d times, want a retry after the timeout", n)
	}
	if e.events.count("host", agentclient.ReasonPolicyProposalFailed) != 1 {
		t.Errorf("events = %+v", e.events.events)
	}

	// An agent whose digest disagrees refuses every proposal with
	// INVALID_ARGUMENT, which is not retried.
	e2 := newEnv(t, withScenario(func(sc *fake.Scenario) { sc.Host.PolicyDigestSkew = true }))
	tr2 := e2.tracker()
	for range 3 {
		tr2.Poll(e2.ctx)
	}
	if n := e2.sim.CallCount("host", "ProposePolicy"); n != 1 {
		t.Errorf("ProposePolicy called %d times on a refusing agent, want 1", n)
	}
	if st, _ := tr2.Status("host"); st.Policy == nil || !errors.Is(st.Policy.Err, agentclient.ErrInvalidArgument) {
		t.Errorf("policy status = %+v", st.Policy)
	}
}

func TestDesiredPolicy(t *testing.T) {
	e := newEnv(t)
	unobserved := agentclient.DesiredPolicy(e.hc, 0)
	observed := agentclient.DesiredPolicy(e.hc, 64*gib)
	if unobserved.Digest() == observed.Digest() {
		t.Error("observing the host does not change the derived policy")
	}
	vm, ok := observed.Lookup("vm-a")
	if !ok || vm.Min != 4*gib || vm.Max != 60*gib {
		t.Errorf("vm-a = %+v", vm)
	}
	e.hc.Spec.Capacity = new(mustQuantity("32Gi"))
	vm, _ = agentclient.DesiredPolicy(e.hc, 64*gib).Lookup("vm-a")
	if vm.Max != 28*gib {
		t.Errorf("vm-a with spec.capacity = %+v", vm)
	}
	if e.hc.Status.ObservedHost != nil {
		t.Error("DesiredPolicy changed its input")
	}
}

// proposals counts ProposePolicy calls; the other Host methods are unused.
type proposals struct {
	agentclient.Host
	n int
}

func (p *proposals) ProposePolicy(context.Context, policy.Policy) error {
	p.n++
	return nil
}

// A host that was in sync and drifts away again gets the derived policy
// proposed again: once per drift, not once per process.
func TestPolicyReproposedAfterDrift(t *testing.T) {
	e := newEnv(t)
	desired := agentclient.DesiredPolicy(e.hc, 64*gib).Digest()
	h := &proposals{}
	var s agentclient.PolicySync
	sync := func(active string) agentclient.PolicyStatus {
		return s.Sync(e.ctx, h, e.hc, agentclient.HostInfo{Total: 64 * gib, PolicyDigest: active})
	}

	sync("before")        // mismatch: proposed
	sync("before")        // still the same mismatch: not again
	sync(desired)         // the operator activated it
	st := sync("drifted") // the active policy changed on the host
	if h.n != 2 || !st.Proposed {
		t.Errorf("ProposePolicy called %d times, proposed on drift = %v; want 2, true", h.n, st.Proposed)
	}
	sync("drifted")
	if h.n != 2 {
		t.Errorf("ProposePolicy called %d times for one drift, want 2", h.n)
	}
}

// TestTrackerReportsOffset: the ledger learns offset(vm), which usableMax of a
// resizable Linux node needs, together with the tracker.
func TestTrackerReportsOffset(t *testing.T) {
	e := newEnv(t)
	vm := &e.hc.Spec.VMs[0]
	cfg := ledger.DefaultConfig()
	cfg.VMs = []ledger.VMConfig{{
		Name: "vm-a", Node: "node-1", GuestOS: ledger.GuestLinux, Mode: ledger.ModeStatic, Base: vm.Base.Value(),
		Policy: &ledger.Policy{Max: 16 * gib},
	}}
	e.led.Configure(cfg)
	e.led.Observe(ledger.Observation{NodeCapacity: &ledger.NodeCapacity{VM: "vm-a", Bytes: 12*gib - 256*mib}})
	tr := e.tracker()
	usable := func() int64 {
		for _, v := range e.led.Snapshot().VMs {
			if v.Name == "vm-a" {
				return v.UsableMax
			}
		}
		return -1
	}
	tr.Poll(e.ctx)
	if got := usable(); got != 0 {
		t.Errorf("usableMax %d before the offset is known", got)
	}
	tr.Poll(e.ctx)
	if got := usable(); got != 12*gib {
		t.Errorf("usableMax %d, want 12Gi", got)
	}
}

// TestTrackerBoot: the offset of a VM is measured again after it booted, since
// its kernel may reserve another amount at another size.
func TestTrackerBoot(t *testing.T) {
	e := newEnv(t)
	tr := e.tracker()
	host := agentclient.TrackedForTest(tr, "host")
	guest := agentclient.TrackedForTest(tr, "vm-a")
	round := func(boot string, assigned, total int64) {
		for range 2 {
			agentclient.ObserveHostForTest(tr, host, agentclient.HostInfo{Name: "host", Total: 64 * gib, Free: 40 * gib, ObservedAt: e.clk.Now()},
				[]agentclient.VMInfo{{Name: "vm-a", State: agentclient.VMStateRunning, Assigned: assigned, Startup: assigned, ObservedAt: e.clk.Now()}})
			e.clk.Advance(time.Second)
			agentclient.ObserveGuestForTest(tr, guest, agentclient.GuestMemory{Total: total, Available: gib, BootID: boot, ObservedAt: e.clk.Now()})
			e.clk.Advance(time.Second)
		}
	}
	for _, tc := range []struct {
		boot                    string
		assigned, total, offset int64
	}{
		{"one", 10 * gib, 10*gib - 512*mib, 512 * mib},
		{"one", 8 * gib, 8*gib - 600*mib, 512 * mib}, // a resize alone keeps it
		{"two", 8 * gib, 8*gib - 256*mib, 256 * mib},
	} {
		round(tc.boot, tc.assigned, tc.total)
		if b, ok := tr.Baseline("vm-a"); !ok || b.Offset != tc.offset {
			t.Errorf("boot %s at %d: offset %d, %v; want %d", tc.boot, tc.assigned, b.Offset, ok, tc.offset)
		}
	}
	agentclient.ObserveGuestForTest(tr, guest, agentclient.GuestMemory{Total: gib, BootID: "three", ObservedAt: e.clk.Now()})
	if _, ok := tr.Baseline("vm-a"); ok {
		t.Error("the offset outlives the boot it was measured in")
	}
}
