package serve

import (
	"context"
	"fmt"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/matfax/hvmc/api/v1alpha1"
	"github.com/matfax/hvmc/internal/agentclient"
	"github.com/matfax/hvmc/internal/ledger"
)

// DefaultStatusInterval is the minimum time between two status writes
// (DESIGN §5: "rate-limited to once per 10 s").
const DefaultStatusInterval = 10 * time.Second

// Condition reasons of HostConfig status.
const (
	ReasonHostAgentReady  = "HostAgentReady"
	ReasonHostAgentPrefix = "HostAgent" // + the host agent's state
	ReasonCertValid       = "CertificateValid"
	ReasonCertInvalid     = "CertificateInvalid"
	ReasonCertUnknown     = "CertificateUnknown"
	ReasonPolicyInSync    = "PolicyInSync"
	ReasonPolicyOutOfSync = "PolicyOutOfSync"
	ReasonPolicyUnknown   = "PolicyUnknown"
)

// statusSource is what the status is computed from.
type statusSource interface {
	// snapshot returns the ledger's view; false before the ledger exists.
	snapshot() (ledger.Snapshot, bool)
	// agents returns the tracker's view of every agent.
	agents() []agentclient.AgentStatus
}

// statusWriter writes HostConfig status (DESIGN §5): only when it changes,
// at most once per interval; a change within the interval is written when
// the interval has passed.
type statusWriter struct {
	client   client.Client
	source   statusSource
	wake     <-chan struct{}
	interval time.Duration
	now      func() time.Time
	// writes counts successful status updates (tests).
	writes func()
}

func (w *statusWriter) Start(ctx context.Context) error {
	interval := w.interval
	if interval <= 0 {
		interval = DefaultStatusInterval
	}
	now := w.now
	if now == nil {
		now = time.Now
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	var last time.Time
	for {
		// Rate limit: a change within the interval waits for its end.
		if wait := interval - now().Sub(last); !last.IsZero() && wait > 0 && !sleep(ctx, wait) {
			return nil
		}
		wrote, err := w.writeOnce(ctx)
		if err != nil && ctx.Err() == nil {
			log.FromContext(ctx).Error(err, "writing HostConfig status failed")
		}
		if wrote {
			last = now()
		}
		// A failed write is retried with the next change or tick.
		select {
		case <-ctx.Done():
			return nil
		case <-w.wake:
		case <-tick.C:
		}
	}
}

// sleep waits for d; false if ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// writeOnce writes the status if it differs from the stored one.
func (w *statusWriter) writeOnce(ctx context.Context) (bool, error) {
	snap, ok := w.source.snapshot()
	if !ok {
		return false, nil
	}
	var hc v1alpha1.HostConfig
	if err := w.client.Get(ctx, types.NamespacedName{Name: v1alpha1.HostConfigName}, &hc); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	want := buildStatus(&hc, snap, w.source.agents())
	if equality.Semantic.DeepEqual(hc.Status, want) {
		return false, nil
	}
	hc.Status = want
	if err := w.client.Status().Update(ctx, &hc); err != nil {
		return false, fmt.Errorf("update HostConfig status: %w", err)
	}
	if w.writes != nil {
		w.writes()
	}
	return true, nil
}

// buildStatus computes the status of hc from the ledger and the tracker.
// Conditions keep their lastTransitionTime while their status is unchanged.
// Times are truncated to seconds, as the API stores them.
func buildStatus(hc *v1alpha1.HostConfig, snap ledger.Snapshot, agents []agentclient.AgentStatus) v1alpha1.HostConfigStatus {
	gen := hc.Generation
	st := v1alpha1.HostConfigStatus{
		ObservedGeneration: gen,
		ObservedHost: &v1alpha1.ObservedHost{
			Capacity: bytes(snap.Capacity), Free: bytes(snap.HostFree), Pool: bytes(snap.Pool),
			ObservedAt: timePtr(snap.HostObservedAt),
		},
		Conditions: slices.Clone(hc.Status.Conditions),
	}
	host := ledger.AgentReady
	if snap.Frozen {
		host = snap.HostAgentState
	}
	setCondition(&st.Conditions, v1alpha1.ConditionReady, !snap.Frozen, reasonOfHost(host), "", gen)
	setCondition(&st.Conditions, v1alpha1.ConditionLedgerFrozen, snap.Frozen, reasonOfHost(host), "", gen)

	prev := map[string]v1alpha1.AgentStatus{}
	for _, a := range hc.Status.Agents {
		prev[a.Name] = a
	}
	agents = slices.Clone(agents)
	slices.SortFunc(agents, func(a, b agentclient.AgentStatus) int { return compareStrings(a.Name, b.Name) })
	for _, a := range agents {
		st.Agents = append(st.Agents, agentStatus(a, prev[a.Name].Conditions, gen))
	}
	for _, v := range snap.VMs {
		if v.Managed {
			st.VMs = append(st.VMs, vmStatus(v))
		}
	}
	return st
}

func agentStatus(a agentclient.AgentStatus, prev []metav1.Condition, gen int64) v1alpha1.AgentStatus {
	out := v1alpha1.AgentStatus{
		Name:       a.Name,
		State:      agentState(a.State),
		Version:    a.Version,
		LastSeen:   timePtr(a.LastSeen),
		CertExpiry: timePtr(a.CertNotAfter),
		Conditions: slices.Clone(prev),
	}
	setCondition(&out.Conditions, v1alpha1.ConditionReady, a.State == ledger.AgentReady, a.Reason, a.Message, gen)
	switch {
	case a.CertNotAfter.IsZero():
		setConditionStatus(&out.Conditions, v1alpha1.ConditionCertificateValid, metav1.ConditionUnknown, ReasonCertUnknown, "no certificate seen yet", gen)
	case a.CertificateValid:
		setCondition(&out.Conditions, v1alpha1.ConditionCertificateValid, true, ReasonCertValid, "", gen)
	default:
		setCondition(&out.Conditions, v1alpha1.ConditionCertificateValid, false, ReasonCertInvalid, "the agent's certificate is outside its validity period", gen)
	}
	if a.Role == agentclient.RoleHost {
		switch p := a.Policy; {
		case p == nil:
			setConditionStatus(&out.Conditions, v1alpha1.ConditionPolicyInSync, metav1.ConditionUnknown, ReasonPolicyUnknown, "no policy reported yet", gen)
		case p.InSync:
			setCondition(&out.Conditions, v1alpha1.ConditionPolicyInSync, true, ReasonPolicyInSync, "active policy "+p.Active, gen)
		default:
			setCondition(&out.Conditions, v1alpha1.ConditionPolicyInSync, false, ReasonPolicyOutOfSync,
				fmt.Sprintf("active policy %s, derived from HostConfig %s", p.Active, p.Desired), gen)
		}
	}
	return out
}

// agentState maps the tracker's state; Unknown (not contacted yet) has no
// API value and is left empty.
func agentState(s ledger.AgentState) v1alpha1.AgentState {
	switch s {
	case ledger.AgentReady:
		return v1alpha1.AgentStateReady
	case ledger.AgentDegraded:
		return v1alpha1.AgentStateDegraded
	case ledger.AgentUnreachable:
		return v1alpha1.AgentStateUnreachable
	default:
		return ""
	}
}

// vmStatus is the status of a managed VM. Leased is reported even while no
// lease exists (zero until the lease store, M3); used and available only
// with a fresh guest reading.
func vmStatus(v ledger.VMView) v1alpha1.VMStatus {
	out := v1alpha1.VMStatus{
		Name:     string(v.Name),
		Assigned: bytes(v.Assigned),
		Startup:  bytes(v.Startup),
		Floor:    bytes(v.Floor),
		Headroom: bytes(v.Headroom),
		Leased:   bytes(v.Leased),
		State:    v1alpha1.VMStateUnknown,
	}
	if v.State == ledger.VMReady {
		out.State = v1alpha1.VMStateReady
	}
	if v.UsedKnown {
		out.Used, out.Available = bytes(v.Used), bytes(v.Available)
	}
	return out
}

func reasonOfHost(s ledger.AgentState) string {
	if s == ledger.AgentReady {
		return ReasonHostAgentReady
	}
	return ReasonHostAgentPrefix + string(s)
}

func setCondition(conds *[]metav1.Condition, typ string, ok bool, reason, msg string, gen int64) {
	s := metav1.ConditionFalse
	if ok {
		s = metav1.ConditionTrue
	}
	setConditionStatus(conds, typ, s, reason, msg, gen)
}

func setConditionStatus(conds *[]metav1.Condition, typ string, s metav1.ConditionStatus, reason, msg string, gen int64) {
	if reason == "" {
		reason = string(s)
	}
	meta.SetStatusCondition(conds, metav1.Condition{
		Type: typ, Status: s, Reason: reason, Message: msg, ObservedGeneration: gen,
		LastTransitionTime: metav1.NewTime(time.Now().Truncate(time.Second)),
	})
}

func bytes(n int64) *resource.Quantity { return resource.NewQuantity(n, resource.BinarySI) }

func timePtr(t time.Time) *metav1.Time {
	if t.IsZero() {
		return nil
	}
	m := metav1.NewTime(t.Truncate(time.Second))
	return &m
}

func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}
