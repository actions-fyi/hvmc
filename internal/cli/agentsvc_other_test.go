//go:build !windows

package cli

import (
	"runtime"
	"strings"
	"testing"

	"github.com/actions-fyi/hvmc/internal/agent/svc"
)

// Only Windows and Linux have a service integration, and only the MSI
// configures its service.
func TestAgentServiceCommandsUnsupported(t *testing.T) {
	cmds := []string{"configure-service"}
	if runtime.GOOS != "linux" {
		cmds = append(cmds, "unenroll", "status")
	}
	for _, cmd := range cmds {
		code, _, errOut := runCLI(t, "agent", cmd)
		if code != ExitFailure || !strings.Contains(errOut, svc.ErrUnsupported.Error()) {
			t.Errorf("agent %s: exit %d, stderr %q", cmd, code, errOut)
		}
	}
}
