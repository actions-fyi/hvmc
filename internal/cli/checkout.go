package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// checkJSON is the output of `hvmc check --output json`, a stable format
// for scripts, mapped from checkReport. Times are RFC 3339 in UTC; a time
// that is not known is absent.
type checkJSON struct {
	At time.Time `json:"at"`
	// Result is the worst level of all checks: ok, warning or failure.
	Result     string              `json:"result"`
	HostConfig checkHostConfigJSON `json:"hostConfig"`
	Ledger     checkLedgerJSON     `json:"ledger"`
	Agents     []checkAgentJSON    `json:"agents"`
	VMs        []checkVMJSON       `json:"vms"`
	Findings   []checkFindingJSON  `json:"findings"`
}

type checkHostConfigJSON struct {
	Found              bool  `json:"found"`
	Generation         int64 `json:"generation"`
	ObservedGeneration int64 `json:"observedGeneration"`
}

type checkLedgerJSON struct {
	Level   string `json:"level"`
	Ready   bool   `json:"ready"`
	Frozen  bool   `json:"frozen"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

type checkAgentJSON struct {
	Name          string     `json:"name"`
	Role          string     `json:"role"`
	Level         string     `json:"level"`
	State         string     `json:"state"`
	Reason        string     `json:"reason,omitempty"`
	Message       string     `json:"message,omitempty"`
	Version       string     `json:"version,omitempty"`
	LastSeen      *time.Time `json:"lastSeen,omitempty"`
	Identity      string     `json:"identity"`
	Certificate   string     `json:"certificate"`
	CertExpiry    *time.Time `json:"certExpiry,omitempty"`
	RenewAt       *time.Time `json:"renewAt,omitempty"`
	Policy        string     `json:"policy,omitempty"`
	PolicyMessage string     `json:"policyMessage,omitempty"`
}

type checkVMJSON struct {
	Name     string `json:"name"`
	Node     string `json:"node,omitempty"`
	GuestOS  string `json:"guestOS"`
	Mode     string `json:"mode"`
	Level    string `json:"level"`
	PageFile string `json:"pageFile,omitempty"`
	PodData  string `json:"podData,omitempty"`
}

type checkFindingJSON struct {
	Level   string `json:"level"`
	Subject string `json:"subject"`
	Message string `json:"message"`
}

func toCheckJSON(r *checkReport) checkJSON {
	out := checkJSON{
		At: r.At, Result: string(r.Result),
		HostConfig: checkHostConfigJSON{Found: r.Found, Generation: r.Generation, ObservedGeneration: r.ObservedGeneration},
		Ledger: checkLedgerJSON{
			Level: string(r.Ledger.Level), Ready: r.Ledger.Ready, Frozen: r.Ledger.Frozen,
			Reason: r.Ledger.Reason, Message: r.Ledger.Message,
		},
		Agents:   []checkAgentJSON{},
		VMs:      []checkVMJSON{},
		Findings: []checkFindingJSON{},
	}
	if !r.Found {
		out.Ledger.Level = ""
	}
	for _, a := range r.Agents {
		out.Agents = append(out.Agents, checkAgentJSON{
			Name: a.Name, Role: string(a.Role), Level: string(a.Level), State: a.State, Reason: a.Reason, Message: a.Message,
			Version: a.Version, LastSeen: a.LastSeen, Identity: a.Identity, Certificate: a.Certificate,
			CertExpiry: a.CertExpiry, RenewAt: a.RenewAt, Policy: a.Policy, PolicyMessage: a.PolicyMessage,
		})
	}
	for _, v := range r.VMs {
		out.VMs = append(out.VMs, checkVMJSON{Name: v.Name, Node: v.Node, GuestOS: v.GuestOS, Mode: v.Mode, Level: string(v.Level), PageFile: v.PageFile, PodData: v.PodData})
	}
	for _, f := range r.Findings {
		out.Findings = append(out.Findings, checkFindingJSON{Level: string(f.Level), Subject: f.Subject, Message: f.Message})
	}
	return out
}

func writeCheckJSON(w io.Writer, r *checkReport) error {
	data, err := json.MarshalIndent(toCheckJSON(r), "", "  ")
	if err != nil {
		return err
	}
	_, err = w.Write(append(data, '\n'))
	return err
}

// writeCheckText writes the report as aligned tables: HostConfig, ledger,
// agents, VMs, then every finding and the result.
func writeCheckText(w io.Writer, r *checkReport) error {
	var b strings.Builder
	if !r.Found {
		b.WriteString("HostConfig default: not found\n")
	} else {
		fmt.Fprintf(&b, "HostConfig default: generation %d, status for generation %d\n", r.Generation, r.ObservedGeneration)
		writeCheckLedger(&b, r.Ledger)
		writeCheckAgents(&b, r.Agents)
		writeCheckVMs(&b, r.VMs)
	}
	b.WriteString("\nFindings\n")
	if len(r.Findings) == 0 {
		b.WriteString("  none\n")
	}
	for _, f := range r.Findings {
		fmt.Fprintf(&b, "  %-7s  %s: %s\n", f.Level, f.Subject, f.Message)
	}
	fmt.Fprintf(&b, "\nResult: %s\n", r.Result)
	_, err := io.WriteString(w, b.String())
	return err
}

func writeCheckLedger(b *strings.Builder, l checkLedger) {
	b.WriteString("\nLedger\n")
	table(b, [][]string{
		{"ready", yesNo(l.Ready)},
		{"frozen", yesNo(l.Frozen)},
		{"reason", orNone(joinReason(l.Reason, l.Message))},
	})
}

func writeCheckAgents(b *strings.Builder, agents []checkAgent) {
	b.WriteString("\nAgents\n")
	if len(agents) == 0 {
		b.WriteString("  none\n")
		return
	}
	rows := [][]string{{"NAME", "ROLE", "STATE", "LAST SEEN", "VERSION", "IDENTITY", "CERTIFICATE", "EXPIRES", "POLICY"}}
	for _, a := range agents {
		policy := a.Policy
		if a.Role != "host" {
			policy = none
		}
		rows = append(rows, []string{
			a.Name, string(a.Role), orNone(a.State), timeOrNone(a.LastSeen), orNone(a.Version),
			a.Identity, a.Certificate, timeOrNone(a.CertExpiry), orNone(policy),
		})
	}
	table(b, rows)
}

func writeCheckVMs(b *strings.Builder, vms []checkVM) {
	b.WriteString("\nVMs\n")
	if len(vms) == 0 {
		b.WriteString("  none\n")
		return
	}
	rows := [][]string{{"NAME", "NODE", "OS", "MODE", "PAGE FILE", "POD DATA"}}
	for _, v := range vms {
		rows = append(rows, []string{v.Name, orNone(v.Node), v.GuestOS, v.Mode, orNone(v.PageFile), orNone(v.PodData)})
	}
	table(b, rows)
}

func orNone(s string) string {
	if s == "" {
		return none
	}
	return s
}

func timeOrNone(t *time.Time) string {
	if t == nil {
		return none
	}
	return formatTime(*t)
}
