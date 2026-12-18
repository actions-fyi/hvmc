package svc

import (
	"net/http"
	"strings"
	"testing"

	"github.com/actions-fyi/hvmc/internal/agent"
)

// TestEmptyLabelsSkipSteps: a platform without Hyper-V Administrators
// leaves its labels empty, and unenroll neither calls nor prints the step.
func TestEmptyLabelsSkipSteps(t *testing.T) {
	e := newEnrollEnv(t, http.StatusOK)
	p := newFakePlatform()
	p.labels = &Labels{Firewall: "in ufw", RemoveFirewallRules: "Removed the ufw rules", Logs: "journalctl -u hvmc-agent"}
	if err := Enroll(testCtx(t), p, e.options(agent.RoleGuest, "")); err != nil {
		t.Fatalf("Enroll: %v\n%s", err, e.out)
	}
	if !strings.Contains(e.out.String(), "in ufw.\n") {
		t.Errorf("enroll output lacks the firewall label:\n%s", e.out)
	}
	p.reset()
	var out strings.Builder
	if err := Unenroll(testCtx(t), p, UnenrollOptions{Paths: e.paths, KeepState: true, Out: &out}); err != nil {
		t.Fatal(err)
	}
	checkCalls(t, p, "StopService", "RemoveFirewallRules")
	if strings.Contains(out.String(), "Hyper-V") || !strings.Contains(out.String(), "Removed the ufw rules.\n") {
		t.Errorf("unenroll output:\n%s", out.String())
	}
}
