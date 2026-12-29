package serve

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
	"github.com/actions-fyi/hvmc/internal/agentclient"
	"github.com/actions-fyi/hvmc/internal/fake"
	"github.com/actions-fyi/hvmc/internal/ledger"
	"github.com/actions-fyi/hvmc/internal/pki"
)

func TestEnrollGateRefusesWithoutLeader(t *testing.T) {
	var g enrollGate
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, pki.EnrollPath, strings.NewReader("{}")))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
	var resp pki.EnrollErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Error != errNotLeader {
		t.Errorf("body = %q (%v)", rec.Body.String(), err)
	}

	// Once the leader sets a handler, requests reach it; clearing it
	// refuses again.
	g.set(&pki.EnrollHandler{})
	rec = httptest.NewRecorder()
	g.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, pki.EnrollPath, nil))
	if rec.Code == http.StatusServiceUnavailable {
		t.Error("gate with a handler answered 503")
	}
	g.set(nil)
	rec = httptest.NewRecorder()
	g.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, pki.EnrollPath, nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("gate after set(nil) = %d, want 503", rec.Code)
	}
}

func TestBuildStatus(t *testing.T) {
	now := time.Now()
	hc := &v1alpha1.HostConfig{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.HostConfigName, Generation: 3}}
	snap := ledger.Snapshot{
		Capacity: 60 << 30, HostFree: 20 << 30, Pool: 10 << 30, HostObservedAt: now,
		Frozen: true, HostAgentState: ledger.AgentUnreachable,
		VMs: []ledger.VMView{
			{Name: "vm-a", Managed: true, Assigned: 8 << 30, Startup: 8 << 30, Floor: 5 << 30, Headroom: 1 << 30, State: ledger.VMReady, UsedKnown: true, Used: 3 << 30, Available: 5 << 30},
			{Name: "vm-b", Managed: true, Assigned: 4 << 30, State: ledger.VMUnknown},
			{Name: "unmanaged"},
		},
	}
	agents := []agentclient.AgentStatus{
		{Name: "vm-a", Role: agentclient.RoleGuest, State: ledger.AgentReady, Version: "v1", LastSeen: now, CertNotAfter: now.Add(time.Hour), CertificateValid: true},
		{Name: "host", Role: agentclient.RoleHost, State: ledger.AgentUnreachable, Reason: "Unreachable", Policy: &agentclient.PolicyStatus{InSync: false, Active: "a", Desired: "b"}},
		{Name: "vm-b", Role: agentclient.RoleGuest},
	}
	st := buildStatus(hc, snap, agents)

	if st.ObservedGeneration != 3 {
		t.Errorf("observedGeneration = %d", st.ObservedGeneration)
	}
	if h := st.ObservedHost; h.Capacity.Value() != 60<<30 || h.Free.Value() != 20<<30 || h.Pool.Value() != 10<<30 || h.ObservedAt == nil {
		t.Errorf("observedHost = %+v", h)
	}
	if !meta.IsStatusConditionFalse(st.Conditions, v1alpha1.ConditionReady) || !meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionLedgerFrozen) {
		t.Errorf("conditions with a frozen ledger = %+v", st.Conditions)
	}
	if c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionReady); c.Reason != "HostAgentUnreachable" {
		t.Errorf("Ready reason = %q", c.Reason)
	}

	checkAgentStatuses(t, st.Agents)
	checkVMStatuses(t, st.VMs)

	// An unchanged condition keeps its transition time.
	hc.Status = st
	old := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionReady).LastTransitionTime
	time.Sleep(1100 * time.Millisecond)
	again := buildStatus(hc, snap, agents)
	if got := meta.FindStatusCondition(again.Conditions, v1alpha1.ConditionReady).LastTransitionTime; !got.Equal(&old) {
		t.Errorf("lastTransitionTime moved from %v to %v without a change", old, got)
	}
}

func TestHostConfigManifest(t *testing.T) {
	u, err := hostConfigManifest([]byte("spec:\n  reserve: 4Gi\nstatus:\n  observedGeneration: 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	if u.GetName() != v1alpha1.HostConfigName || u.GetKind() != "HostConfig" || u.GetAPIVersion() != v1alpha1.GroupVersion.String() {
		t.Errorf("identity = %s %s %s", u.GetAPIVersion(), u.GetKind(), u.GetName())
	}
	if _, ok := u.Object["status"]; ok {
		t.Error("status is applied")
	}
	for _, bad := range []string{
		"spec:\n  bogus: 1\n",
		"metadata:\n  name: other\n",
		"apiVersion: v1\nkind: HostConfig\n",
	} {
		if _, err := hostConfigManifest([]byte(bad)); err == nil {
			t.Errorf("manifest %q accepted", bad)
		}
	}
}

func TestLeaseRecord(t *testing.T) {
	created := metav1.NewTime(time.Unix(1000, 0))
	l := &v1alpha1.MemoryLease{
		ObjectMeta: metav1.ObjectMeta{Name: "l-1", CreationTimestamp: created},
		Spec: v1alpha1.MemoryLeaseSpec{
			Owner: v1alpha1.LeaseOwner{Kind: v1alpha1.OwnerKind(ledger.KindPod)},
			VM:    "vm-a", CandidateVMs: []string{"vm-a", "vm-b"}, Bytes: resource.MustParse("1Gi"),
		},
	}
	rec, ok := leaseRecord(l)
	if !ok || rec.Phase != ledger.PhasePending || rec.Request.ID != "l-1" || rec.Request.Bytes != 1<<30 ||
		!rec.Request.EnqueuedAt.Equal(created.Time) || len(rec.Request.Candidates) != 2 {
		t.Errorf("lease without phase = %+v, %v", rec, ok)
	}
	for phase, want := range map[v1alpha1.LeasePhase]ledger.Phase{
		v1alpha1.LeaseReserved: ledger.PhaseReserved, v1alpha1.LeaseResizing: ledger.PhaseResizing, v1alpha1.LeaseGranted: ledger.PhaseGranted,
	} {
		l.Status.Phase = phase
		if rec, ok := leaseRecord(l); !ok || rec.Phase != want {
			t.Errorf("phase %s = %v, %v", phase, rec.Phase, ok)
		}
	}
	for _, phase := range []v1alpha1.LeasePhase{v1alpha1.LeaseReleased, v1alpha1.LeaseFailed} {
		l.Status.Phase = phase
		if _, ok := leaseRecord(l); ok {
			t.Errorf("terminal phase %s is part of the ledger", phase)
		}
	}
}

func TestDerivedScenario(t *testing.T) {
	q := resource.MustParse
	margin := q("1Gi")
	hc := &v1alpha1.HostConfig{Spec: v1alpha1.HostConfigSpec{
		DefaultMargin: new(q("2Gi")),
		Agents:        []v1alpha1.AgentSpec{{Name: "hyperv-1"}},
		VMs: []v1alpha1.VMSpec{
			{Name: "linux-1", GuestOS: v1alpha1.GuestOSLinux, Mode: v1alpha1.VMModeFixed, Base: q("3Gi")},
			{Name: "win-1", GuestOS: v1alpha1.GuestOSWindows, Mode: v1alpha1.VMModeDynamic, Base: q("4Gi"), Margin: &margin},
		},
	}}
	sc := derivedScenario(hc)
	if err := sc.Validate(); err != nil {
		t.Fatalf("derived scenario invalid: %v", err)
	}
	if sc.Host.Name != "hyperv-1" || len(sc.VMs) != 2 || len(sc.Guests) != 2 {
		t.Fatalf("scenario = %+v", sc)
	}
	if sc.VMs[0].Startup != 5*fake.GiB || sc.VMs[1].Startup != 5*fake.GiB || sc.VMs[1].DynamicMemory == nil {
		t.Errorf("VMs = %+v", sc.VMs)
	}
	if sc.Guests[0].OS != fake.OSLinux || sc.Guests[1].OS != fake.OSWindows {
		t.Errorf("guests = %+v", sc.Guests)
	}
	// Windows guests have a page file, so check finds no §10 warning.
	if sc.Guests[0].PageFile != 0 || sc.Guests[1].PageFile != sc.Guests[1].Total {
		t.Errorf("page files = %v, %v", sc.Guests[0].PageFile, sc.Guests[1].PageFile)
	}
	if _, err := fake.New(sc); err != nil {
		t.Errorf("fake.New(derived): %v", err)
	}
}

func TestDerivedScenarioDefaults(t *testing.T) {
	hc := &v1alpha1.HostConfig{Spec: v1alpha1.HostConfigSpec{VMs: []v1alpha1.VMSpec{
		{Name: "vm-a", GuestOS: v1alpha1.GuestOSWindows, Mode: v1alpha1.VMModeStatic, Base: resource.MustParse("3Gi")},
	}}}
	sc := derivedScenario(hc)
	if sc.Host.Name != "host" || sc.VMs[0].Startup != 5*fake.GiB {
		t.Errorf("scenario without agents or defaultMargin = %+v", sc)
	}
}

func checkAgentStatuses(t *testing.T, agents []v1alpha1.AgentStatus) {
	t.Helper()
	// Agents are sorted; every field and condition is set.
	if len(agents) != 3 || agents[0].Name != "host" || agents[1].Name != "vm-a" || agents[2].Name != "vm-b" {
		t.Fatalf("agents = %+v", agents)
	}
	host, vmA, vmB := agents[0], agents[1], agents[2]
	if host.State != v1alpha1.AgentStateUnreachable || !meta.IsStatusConditionFalse(host.Conditions, v1alpha1.ConditionPolicyInSync) {
		t.Errorf("host agent = %+v", host)
	}
	if vmA.Version != "v1" || vmA.LastSeen == nil || vmA.CertExpiry == nil ||
		!meta.IsStatusConditionTrue(vmA.Conditions, v1alpha1.ConditionReady) ||
		!meta.IsStatusConditionTrue(vmA.Conditions, v1alpha1.ConditionCertificateValid) {
		t.Errorf("vm-a agent = %+v", vmA)
	}
	if meta.FindStatusCondition(vmA.Conditions, v1alpha1.ConditionPolicyInSync) != nil {
		t.Error("guest agent has a PolicyInSync condition")
	}
	if vmB.State != "" || meta.FindStatusCondition(vmB.Conditions, v1alpha1.ConditionCertificateValid).Status != metav1.ConditionUnknown {
		t.Errorf("uncontacted agent = %+v", vmB)
	}
}

func checkVMStatuses(t *testing.T, vms []v1alpha1.VMStatus) {
	t.Helper()
	// Managed VMs only; leased is always present (zero before M3), used
	// and available only with a guest reading.
	if len(vms) != 2 {
		t.Fatalf("vms = %+v", vms)
	}
	a, b := vms[0], vms[1]
	if a.State != v1alpha1.VMStateReady || a.Used.Value() != 3<<30 || a.Available.Value() != 5<<30 || a.Floor.Value() != 5<<30 || a.Headroom.Value() != 1<<30 || a.Leased == nil {
		t.Errorf("vm-a = %+v", a)
	}
	if b.State != v1alpha1.VMStateUnknown || b.Used != nil || b.Available != nil || b.Leased == nil || !b.Leased.IsZero() {
		t.Errorf("vm-b = %+v", b)
	}
}

func TestPolicyCondition(t *testing.T) {
	refused := fmt.Errorf("agent host: ProposePolicy: digest mismatch (InvalidArgument)")
	cases := []struct {
		name    string
		policy  *agentclient.PolicyStatus
		status  metav1.ConditionStatus
		reason  string
		message string
	}{
		{"unknown", nil, metav1.ConditionUnknown, ReasonPolicyUnknown, "no policy reported yet"},
		{"in sync", &agentclient.PolicyStatus{InSync: true, Active: "a", Desired: "a"}, metav1.ConditionTrue, ReasonPolicyInSync, "active policy a"},
		{
			"pending", &agentclient.PolicyStatus{Active: "a", Desired: "b", Pending: "b"}, metav1.ConditionFalse, ReasonPolicyPending,
			"proposed policy b awaits activation on the host; active policy a",
		},
		{
			"pending an older digest", &agentclient.PolicyStatus{Active: "a", Desired: "c", Pending: "b"}, metav1.ConditionFalse, ReasonPolicyOutOfSync,
			"active policy a, derived from HostConfig c",
		},
		{
			"proposal failed", &agentclient.PolicyStatus{Active: "a", Desired: "b", Err: refused}, metav1.ConditionFalse, ReasonPolicyProposalFailed,
			"proposing policy b failed: " + refused.Error(),
		},
		{
			"out of sync", &agentclient.PolicyStatus{Active: "a", Desired: "b"}, metav1.ConditionFalse, ReasonPolicyOutOfSync,
			"active policy a, derived from HostConfig b",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := agentStatus(agentclient.AgentStatus{Name: "host", Role: agentclient.RoleHost, State: ledger.AgentReady, Policy: tc.policy}, nil, 1)
			c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionPolicyInSync)
			if c == nil || c.Status != tc.status || c.Reason != tc.reason || c.Message != tc.message {
				t.Errorf("PolicyInSync = %+v, want %s %s %q", c, tc.status, tc.reason, tc.message)
			}
		})
	}
}

func TestPageFileCondition(t *testing.T) {
	win := func(usedKnown bool, total, limit int64) ledger.VMView {
		return ledger.VMView{Name: "vm", Managed: true, GuestOS: ledger.GuestWindows, UsedKnown: usedKnown, GuestTotal: total, CommitLimit: limit}
	}
	cases := []struct {
		name   string
		vm     ledger.VMView
		prev   []metav1.Condition
		status metav1.ConditionStatus // "" means no condition
		reason string
	}{
		{"page file", win(true, 4<<30, 8<<30), nil, metav1.ConditionTrue, v1alpha1.ReasonPageFileEnabled},
		{"no page file", win(true, 4<<30, 4<<30), nil, metav1.ConditionFalse, v1alpha1.ReasonPageFileDisabled},
		{"no reading yet", win(false, 0, 0), nil, "", ""},
		{"linux", ledger.VMView{Name: "vm", Managed: true, GuestOS: ledger.GuestLinux, UsedKnown: true, GuestTotal: 4 << 30}, nil, "", ""},
		{
			"stale reading keeps the last value", win(false, 0, 0),
			[]metav1.Condition{{Type: v1alpha1.ConditionPageFileEnabled, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonPageFileDisabled}},
			metav1.ConditionFalse, v1alpha1.ReasonPageFileDisabled,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := vmStatus(tc.vm, tc.prev, 1)
			c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionPageFileEnabled)
			switch {
			case tc.status == "" && c != nil:
				t.Errorf("unexpected condition %+v", c)
			case tc.status != "" && (c == nil || c.Status != tc.status || c.Reason != tc.reason):
				t.Errorf("PageFileEnabled = %+v, want %s %s", c, tc.status, tc.reason)
			}
		})
	}
}

// TestPodDataStatus: only VMs with a node have pod data; system and ordinary
// appear once it was observed.
func TestPodDataStatus(t *testing.T) {
	for _, tc := range []struct {
		state ledger.PodDataState
		want  string // condition status and reason, system, ordinary
	}{
		{"", "- <nil> <nil>"},
		{ledger.PodDataFresh, "True/PodDataFresh 3Gi 1Gi"},
		{ledger.PodDataStale, "False/PodDataStale 3Gi 1Gi"},
		{ledger.PodDataMissing, "False/PodDataMissing <nil> <nil>"},
	} {
		// The previous condition is one the state must replace or remove.
		prev := []metav1.Condition{{Type: v1alpha1.ConditionPodDataFresh, Status: metav1.ConditionUnknown, Reason: "Old"}}
		st := vmStatus(ledger.VMView{Name: "vm", Managed: true, PodData: tc.state, System: 3 << 30, Ordinary: 1 << 30}, prev, 1)
		cond := "-"
		if c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionPodDataFresh); c != nil {
			cond = string(c.Status) + "/" + c.Reason
		}
		if got := fmt.Sprintf("%s %v %v", cond, st.System, st.Ordinary); got != tc.want {
			t.Errorf("state %q: %s, want %s", tc.state, got, tc.want)
		}
	}
}

// TestKubeletCapacityStatus: only a VM kubelet limits has the condition, once
// its capacity is known; the message says what is lost.
func TestKubeletCapacityStatus(t *testing.T) {
	for _, tc := range []struct {
		state ledger.KubeletCapacityState
		want  string
	}{
		{"", "-"},
		{ledger.KubeletCapacityUnknown, "-"},
		{ledger.KubeletCapacityCurrent, "False/KubeletCapacityCurrent "},
		{ledger.KubeletCapacityStale, "True/KubeletCapacityStale kubelet started with less memory and can use 12Gi of 16Gi; 4Gi are lost to pods until kubelet restarts at full size"},
	} {
		prev := []metav1.Condition{{Type: v1alpha1.ConditionKubeletCapacityStale, Status: metav1.ConditionUnknown, Reason: "Old"}}
		st := vmStatus(ledger.VMView{Name: "vm", Managed: true, KubeletCapacity: tc.state, UsableMax: 12 << 30, PolicyMax: 16 << 30}, prev, 1)
		got := "-"
		if c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionKubeletCapacityStale); c != nil {
			got = fmt.Sprintf("%s/%s %s", c.Status, c.Reason, c.Message)
		}
		if got != tc.want {
			t.Errorf("state %q: %s, want %s", tc.state, got, tc.want)
		}
	}
}

// TestDynamicMemoryStatus: only a fixed or static VM has the condition, and a
// VM the host does not report keeps the last value.
func TestDynamicMemoryStatus(t *testing.T) {
	on := &ledger.DynamicMemory{}
	for _, tc := range []struct {
		name string
		v    ledger.VMView
		want string
	}{
		{"fixed, on", ledger.VMView{Mode: ledger.ModeFixed, State: ledger.VMReady, Dynamic: on}, "True"},
		{"static, on", ledger.VMView{Mode: ledger.ModeStatic, State: ledger.VMReady, Dynamic: on}, "True"},
		{"static, off", ledger.VMView{Mode: ledger.ModeStatic, State: ledger.VMReady}, "False"},
		{"dynamic, on", ledger.VMView{Mode: ledger.ModeDynamic, State: ledger.VMReady, Dynamic: on}, "-"},
		{"not reported", ledger.VMView{Mode: ledger.ModeStatic, State: ledger.VMMissing}, "Unknown"},
	} {
		prev := []metav1.Condition{{Type: v1alpha1.ConditionDynamicMemoryEnabled, Status: metav1.ConditionUnknown, Reason: "Old"}}
		tc.v.Name, tc.v.Managed = "vm", true
		got := "-"
		if c := meta.FindStatusCondition(vmStatus(tc.v, prev, 1).Conditions, v1alpha1.ConditionDynamicMemoryEnabled); c != nil {
			got = string(c.Status)
		}
		if got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// TestDevApplyUnchanged: re-applying an unchanged scenario keeps the policy
// the coordinator proposed; a changed one replaces the simulation's state.
func TestDevApplyUnchanged(t *testing.T) {
	sc := &fake.Scenario{Host: fake.HostSpec{Name: "host", Total: 64 * fake.GiB}}
	d := newDevAgents()
	t.Cleanup(d.stop)
	if err := d.apply(sc); err != nil {
		t.Fatal(err)
	}
	if err := d.sim.Update(func(s *fake.Scenario) { s.PendingPolicy = &fake.PolicySpec{} }); err != nil {
		t.Fatal(err)
	}
	same := &fake.Scenario{Host: fake.HostSpec{Name: "host", Total: 64 * fake.GiB}}
	if err := d.apply(same); err != nil {
		t.Fatal(err)
	}
	if d.sim.Scenario().PendingPolicy == nil {
		t.Error("re-applying the same scenario dropped the pending policy")
	}
	changed := &fake.Scenario{Host: fake.HostSpec{Name: "host", Total: 80 * fake.GiB}}
	if err := d.apply(changed); err != nil {
		t.Fatal(err)
	}
	if d.sim.Scenario().PendingPolicy != nil {
		t.Error("a changed scenario kept the previous pending policy")
	}
}

// TestDevApplyRetriesFailedServe: a scenario whose agents failed to start
// is not taken as applied, so the controller's retry serves them.
func TestDevApplyRetriesFailedServe(t *testing.T) {
	sc := &fake.Scenario{Host: fake.HostSpec{Name: "host", Total: 64 * fake.GiB}}
	d := newDevAgents()
	t.Cleanup(d.stop)
	listen := d.listen
	d.listen = func() (net.Listener, error) { return nil, errors.New("listen refused") }
	if err := d.apply(sc); err == nil {
		t.Fatal("apply succeeded although no agent could be served")
	}
	d.listen = listen
	if err := d.apply(sc); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if _, ok := d.servers["host"]; !ok {
		t.Error("the retry of an unchanged scenario did not serve the host agent")
	}
}
