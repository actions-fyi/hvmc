package cli

import (
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
	"github.com/actions-fyi/hvmc/internal/agentclient"
	"github.com/actions-fyi/hvmc/internal/pki"
	"github.com/actions-fyi/hvmc/internal/serve"
)

// level is the outcome of one check. A report's result is its worst level.
type level string

const (
	levelOK      level = "ok"
	levelWarning level = "warning"
	levelFailure level = "failure"
)

func (l level) rank() int {
	switch l {
	case levelFailure:
		return 2
	case levelWarning:
		return 1
	default:
		return 0
	}
}

func worst(a, b level) level {
	if b.rank() > a.rank() {
		return b
	}
	return a
}

// Values of checkAgent.Identity and checkAgent.Certificate.
const (
	identityVerified = "verified"
	identityMismatch = "mismatch"

	certValid        = "valid"
	certRenewalDue   = "rotation-failing"
	certExpired      = "expired"
	certInvalid      = "invalid"
	policyInSync     = "in-sync"
	policyPending    = "pending"
	policyOutOfSync  = "out-of-sync"
	policyFailed     = "proposal-failed"
	pageFileEnabled  = "enabled"
	pageFileDisabled = "disabled"
	podDataFresh     = "fresh"
	podDataStale     = "stale"
	podDataMissing   = "missing"
	unknown          = "unknown"
)

// checkReport is what `hvmc check` found. It is computed from HostConfig
// `default` alone (spec and the coordinator's status) and the time.
type checkReport struct {
	At     time.Time
	Result level
	// Found is false when HostConfig `default` does not exist.
	Found              bool
	Generation         int64
	ObservedGeneration int64
	Ledger             checkLedger
	Agents             []checkAgent
	VMs                []checkVM
	// Findings explain every warning and failure, in report order.
	Findings []checkFinding
}

type checkLedger struct {
	Level   level
	Ready   bool
	Frozen  bool
	Reason  string
	Message string
}

type checkAgent struct {
	Name  string
	Role  agentclient.Role
	Level level
	// State is the coordinator's state of the agent; empty while it was
	// not contacted yet.
	State    string
	Reason   string
	Message  string
	Version  string
	LastSeen *time.Time
	// Identity: verified (the agent answered with a certificate carrying
	// its configured name), mismatch, or unknown.
	Identity string
	// Certificate: valid, rotation-failing (past its renewal time), expired, invalid or unknown.
	Certificate string
	CertExpiry  *time.Time
	// RenewAt is when the certificate is due for renewal.
	RenewAt *time.Time
	// Policy (host agents only): in-sync, pending, out-of-sync,
	// proposal-failed or unknown.
	Policy        string
	PolicyMessage string
}

type checkVM struct {
	Name    string
	Node    string
	GuestOS string
	Mode    string
	Level   level
	// PageFile (Windows VMs mapped to a node): enabled, disabled or
	// unknown; empty where it does not apply.
	PageFile string
	// PodData (VMs mapped to a node): fresh, stale, missing or unknown;
	// empty where it does not apply.
	PodData string
}

type checkFinding struct {
	Level   level
	Subject string
	Message string
}

func (r *checkReport) add(l level, subject, format string, args ...any) level {
	r.Findings = append(r.Findings, checkFinding{Level: l, Subject: subject, Message: fmt.Sprintf(format, args...)})
	r.Result = worst(r.Result, l)
	return l
}

// buildCheckReport evaluates hc (nil: HostConfig `default` does not exist)
// at now.
func buildCheckReport(hc *v1alpha1.HostConfig, now time.Time) *checkReport {
	r := &checkReport{At: now.UTC(), Result: levelOK}
	if hc == nil {
		r.add(levelFailure, "hostconfig", "HostConfig %q not found: hvmc is not installed or the coordinator has not applied it yet", v1alpha1.HostConfigName)
		return r
	}
	r.Found = true
	r.Generation, r.ObservedGeneration = hc.Generation, hc.Status.ObservedGeneration
	switch {
	case hc.Status.ObservedGeneration == 0:
		r.add(levelFailure, "hostconfig", "no status: no coordinator leader has written it yet")
	case hc.Status.ObservedGeneration < hc.Generation:
		r.add(levelWarning, "hostconfig", "status is for generation %d, the spec is at %d: the coordinator has not caught up yet",
			hc.Status.ObservedGeneration, hc.Generation)
	}
	r.Ledger = checkLedgerOf(r, hc.Status.Conditions)
	r.Agents = checkAgents(r, hc, now)
	r.VMs = checkVMs(r, hc)
	return r
}

func checkLedgerOf(r *checkReport, conds []metav1.Condition) checkLedger {
	l := checkLedger{Level: levelOK}
	ready := meta.FindStatusCondition(conds, v1alpha1.ConditionReady)
	frozen := meta.FindStatusCondition(conds, v1alpha1.ConditionLedgerFrozen)
	if ready == nil || frozen == nil {
		l.Level = r.add(levelFailure, "ledger", "no Ready or LedgerFrozen condition yet")
		return l
	}
	l.Ready = ready.Status == metav1.ConditionTrue
	l.Frozen = frozen.Status == metav1.ConditionTrue
	switch {
	case l.Frozen:
		l.Reason, l.Message = frozen.Reason, frozen.Message
		l.Level = r.add(levelFailure, "ledger", "frozen (%s): grants, binds and resizes wait until the host agent is Ready", joinReason(frozen.Reason, frozen.Message))
	case !l.Ready:
		// The coordinator writes Ready = !LedgerFrozen, so this is status
		// it did not write; report what Ready says instead of a freeze.
		l.Reason, l.Message = ready.Reason, ready.Message
		l.Level = r.add(levelFailure, "ledger", "not ready (%s) although LedgerFrozen is not True", joinReason(ready.Reason, ready.Message))
	default:
		l.Reason, l.Message = frozen.Reason, frozen.Message
	}
	return l
}

func checkAgents(r *checkReport, hc *v1alpha1.HostConfig, now time.Time) []checkAgent {
	byName := map[string]v1alpha1.AgentStatus{}
	for _, a := range hc.Status.Agents {
		byName[a.Name] = a
	}
	eps := agentclient.Endpoints(hc)
	out := make([]checkAgent, 0, len(eps))
	for _, ep := range eps {
		st, ok := byName[ep.Name]
		a := checkAgent{Name: ep.Name, Role: ep.Role, Level: levelOK, Identity: unknown, Certificate: unknown}
		subject := "agent " + ep.Name
		if !ok {
			a.Level = r.add(levelFailure, subject, "not in status: the coordinator has not reported it yet")
			out = append(out, a)
			continue
		}
		a.State, a.Version, a.LastSeen = string(st.State), st.Version, timeOf(st.LastSeen)
		if c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionReady); c != nil {
			a.Reason, a.Message = c.Reason, c.Message
		}
		a.Level = worst(a.Level, agentHealth(r, &a, subject, ep.ServerName))
		a.Level = worst(a.Level, agentCertificate(r, &a, st, subject, now))
		if ep.Role == agentclient.RoleHost {
			a.Level = worst(a.Level, agentPolicy(r, &a, st, subject))
		}
		out = append(out, a)
	}
	return out
}

// agentHealth checks state and identity. An agent that answers (Ready or
// Degraded) passed the coordinator's TLS verification, which requires its
// configured name as a SAN (DESIGN §4.6, §4.8).
func agentHealth(r *checkReport, a *checkAgent, subject, serverName string) level {
	switch v1alpha1.AgentState(a.State) {
	case v1alpha1.AgentStateReady:
		a.Identity = identityVerified
		return levelOK
	case v1alpha1.AgentStateDegraded:
		a.Identity = identityVerified
		return r.add(levelFailure, subject, "Degraded (%s)", joinReason(a.Reason, a.Message))
	case v1alpha1.AgentStateUnreachable:
		if isNameMismatch(a.Message) {
			a.Identity = identityMismatch
			return r.add(levelFailure, subject, "Unreachable: its certificate does not carry the configured name %q (%s)", serverName, a.Message)
		}
		return r.add(levelFailure, subject, "Unreachable (%s)", joinReason(a.Reason, a.Message))
	default:
		return r.add(levelFailure, subject, "not contacted yet")
	}
}

// isNameMismatch reports a TLS hostname verification error (crypto/x509
// HostnameError) in a connection error message.
func isNameMismatch(msg string) bool {
	return strings.Contains(msg, "x509: certificate is valid for") ||
		strings.Contains(msg, "x509: certificate is not valid for any names")
}

// agentCertificate checks the serving certificate's validity and whether
// it is past its renewal time (2/3 of the leaf lifetime, DESIGN §4.6),
// which the coordinator should already have rotated.
func agentCertificate(r *checkReport, a *checkAgent, st v1alpha1.AgentStatus, subject string, now time.Time) level {
	a.CertExpiry = timeOf(st.CertExpiry)
	c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionCertificateValid)
	if a.CertExpiry == nil || c == nil || c.Status == metav1.ConditionUnknown {
		return levelOK
	}
	renew := a.CertExpiry.Add(-pki.LeafValidity / 3)
	a.RenewAt = &renew
	switch {
	case !now.Before(*a.CertExpiry):
		a.Certificate = certExpired
		return r.add(levelFailure, subject, "certificate expired at %s; re-enroll the agent", formatTime(*a.CertExpiry))
	case c.Status == metav1.ConditionFalse:
		a.Certificate = certInvalid
		return r.add(levelFailure, subject, "certificate is not valid (%s)", joinReason(c.Reason, c.Message))
	case !now.Before(renew):
		a.Certificate = certRenewalDue
		return r.add(levelWarning, subject, "certificate rotation is failing: it was due for renewal at %s and expires at %s; see the coordinator's CertificateRotationFailed events",
			formatTime(renew), formatTime(*a.CertExpiry))
	default:
		a.Certificate = certValid
		return levelOK
	}
}

// agentPolicy checks the host agent's PolicyInSync condition.
func agentPolicy(r *checkReport, a *checkAgent, st v1alpha1.AgentStatus, subject string) level {
	c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionPolicyInSync)
	if c == nil || c.Status == metav1.ConditionUnknown {
		a.Policy = unknown
		return levelOK
	}
	a.PolicyMessage = c.Message
	switch {
	case c.Status == metav1.ConditionTrue:
		a.Policy = policyInSync
		return levelOK
	case c.Reason == serve.ReasonPolicyPending:
		a.Policy = policyPending
		return r.add(levelWarning, subject, "policy pending: run `hvmc agent policy sync` on the host to activate it (%s)", c.Message)
	case c.Reason == serve.ReasonPolicyProposalFailed:
		a.Policy = policyFailed
		return r.add(levelFailure, subject, "policy proposal failed (%s)", c.Message)
	default:
		a.Policy = policyOutOfSync
		return r.add(levelFailure, subject, "policy out of sync (%s)", joinReason(c.Reason, c.Message))
	}
}

// checkVMs applies the node requirements of DESIGN §10 to every VM mapped
// to a node.
func checkVMs(r *checkReport, hc *v1alpha1.HostConfig) []checkVM {
	status := map[string]v1alpha1.VMStatus{}
	for _, v := range hc.Status.VMs {
		status[v.Name] = v
	}
	out := make([]checkVM, 0, len(hc.Spec.VMs))
	for _, vm := range hc.Spec.VMs {
		v := checkVM{Name: vm.Name, Node: vm.Node, GuestOS: string(vm.GuestOS), Mode: string(vm.Mode), Level: levelOK}
		subject := "vm " + vm.Name
		if vm.Node != "" {
			switch vm.GuestOS {
			case v1alpha1.GuestOSLinux:
				v.Level = kubeletCapacityLevel(r, subject, vm.Node, status[vm.Name].Conditions)
			case v1alpha1.GuestOSWindows:
				v.PageFile = pageFileOf(status[vm.Name].Conditions)
				if v.PageFile == pageFileDisabled {
					v.Level = r.add(levelWarning, subject,
						"Windows node %s has no page file: its commit limit equals its RAM, so kubelet eviction acts earlier than expected (DESIGN §10)", vm.Node)
				}
			}
			v.PodData = podDataOf(status[vm.Name].Conditions)
			v.Level = worst(v.Level, podDataLevel(r, subject, vm.Node, v.PodData))
		}
		v.Level = worst(v.Level, dynamicMemoryLevel(r, subject, status[vm.Name].Conditions))
		out = append(out, v)
	}
	return out
}

// dynamicMemoryLevel reports a fixed or static VM whose size Hyper-V changes on
// its own.
func dynamicMemoryLevel(r *checkReport, subject string, conds []metav1.Condition) level {
	c := meta.FindStatusCondition(conds, v1alpha1.ConditionDynamicMemoryEnabled)
	if c == nil || c.Status != metav1.ConditionTrue {
		return levelOK
	}
	return r.add(levelWarning, subject, "%s (DESIGN §4.2)", c.Message)
}

// kubeletCapacityLevel reports a node whose kubelet started with less memory
// than its VM may have.
func kubeletCapacityLevel(r *checkReport, subject, node string, conds []metav1.Condition) level {
	c := meta.FindStatusCondition(conds, v1alpha1.ConditionKubeletCapacityStale)
	if c == nil || c.Status != metav1.ConditionTrue {
		return levelOK
	}
	return r.add(levelWarning, subject, "node %s: %s (DESIGN §3.1)", node, c.Message)
}

// podDataLevel reports a node whose pods the coordinator does not know.
func podDataLevel(r *checkReport, subject, node, state string) level {
	switch state {
	case podDataStale:
		return r.add(levelWarning, subject,
			"pod data of node %s is stale: its last known values stay in use and the VM is not shrunk (DESIGN §3.1)", node)
	case podDataMissing:
		return r.add(levelFailure, subject,
			"no pod data of node %s since the coordinator leader started: the VM gets no new grants; the coordinator's log has the cause (DESIGN §4.8)", node)
	default:
		return levelOK
	}
}

func podDataOf(conds []metav1.Condition) string {
	c := meta.FindStatusCondition(conds, v1alpha1.ConditionPodDataFresh)
	switch {
	case c == nil:
		return unknown
	case c.Status == metav1.ConditionTrue:
		return podDataFresh
	case c.Reason == v1alpha1.ReasonPodDataStale:
		return podDataStale
	default:
		return podDataMissing
	}
}

func pageFileOf(conds []metav1.Condition) string {
	c := meta.FindStatusCondition(conds, v1alpha1.ConditionPageFileEnabled)
	switch {
	case c == nil || c.Status == metav1.ConditionUnknown:
		return unknown
	case c.Status == metav1.ConditionTrue:
		return pageFileEnabled
	default:
		return pageFileDisabled
	}
}

func joinReason(reason, msg string) string {
	switch {
	case msg == "":
		return reason
	case reason == "":
		return msg
	default:
		return reason + ": " + msg
	}
}

func timeOf(t *metav1.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }
