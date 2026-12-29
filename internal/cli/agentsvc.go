package cli

import (
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/actions-fyi/hvmc/internal/agent"
	"github.com/actions-fyi/hvmc/internal/agent/guest"
	"github.com/actions-fyi/hvmc/internal/agent/svc"
)

const agentEnrollLong = `Enroll the agent with the coordinator's CA and start the service the hvmc
package installed (DESIGN §4.5, §4.6), run as Administrator (Windows) or root
(Linux).

It generates the agent's key, sends a CSR with the single-use bootstrap token
to the enrollment URL and stores the certificate, the pinned CA and the
agent's settings. Where the package's service is installed, it then shows a
host's proposed write policy and activates it after confirmation, adds a
host's service account to Hyper-V Administrators, writes the firewall rules
(on Linux in ufw, while ufw is active), starts the service and waits until
the agent reports ready. The host role runs on Windows only and requires
PowerShell 7; without it nothing is changed.

Without the enrollment flags it keeps the machine's enrollment and sets the
machine up again. Where the service is not installed, or --config or
--state-dir differ from the paths it reads, only the enrollment is written.`

func newAgentEnrollCommand(e env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "enroll",
		Short: "Enroll the agent and start the installed service",
		Long:  agentEnrollLong,
		Args:  noArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return runAgentEnroll(cmd, e) },
	}
	addEnrollFlags(cmd, "enroll")
	cmd.Flags().String("kubelet-unit", "", "systemd service that runs kubelet on this node, if it is not rke2-agent.service:\nit then waits for the VM's full size before it starts")
	addAgentPathFlags(cmd)
	return cmd
}

func runAgentEnroll(cmd *cobra.Command, e env) error {
	o := svc.EnrollOptions{
		RootCAs: e.rootCAs, Paths: agentPaths(cmd), Defaults: agent.DefaultPaths(), Clock: e.clock(),
		In: cmd.InOrStdin(), Out: cmd.OutOrStdout(), CanRun: canRun,
	}
	for _, f := range []struct {
		name string
		dst  *string
	}{{"enroll", &o.Enroll}, {"token", &o.Token}, {"ca-sha256", &o.CASHA256}, {"agent", &o.Agent}, {"kubelet-unit", &o.KubeletUnit}} {
		*f.dst, _ = cmd.Flags().GetString(f.name)
	}
	role, _ := cmd.Flags().GetString("role")
	o.Role = agent.Role(role)
	p, err := e.platform(o.Clock)
	if errors.Is(err, svc.ErrUnsupported) {
		p, err = nil, nil // no service integration: the enrollment only
	}
	if err != nil {
		return err
	}
	return usageIf(svc.Enroll(cmd.Context(), p, o))
}

// canRun refuses roles this binary has no agent for yet.
func canRun(role agent.Role) error {
	if _, ok := agentServices[role]; !ok {
		return fmt.Errorf("role %s: %w", role, ErrNotImplemented)
	}
	return nil
}

// usageIf turns svc's argument errors into usage errors (exit code 2).
func usageIf(err error) error {
	if errors.Is(err, svc.ErrUsage) {
		return &usageError{err: err}
	}
	return err
}

func newAgentUnenrollCommand(e env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "unenroll",
		Short: "Stop the agent and remove its enrollment and machine setup",
		Long: "Stop the service and remove its firewall rules, the drop-in of --kubelet-unit, a host's Hyper-V Administrators\n" +
			"membership, agent.yaml, the keys, the pending policy, the audit log and the logs, run\n" +
			"as Administrator (Windows) or root (Linux). With --keep-state the files stay, so\n" +
			"`hvmc agent enroll` sets the machine up again without a new token. The hvmc package\n" +
			"removes the service and the binary; its removal runs this command with --keep-state.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, err := e.platform(e.clock())
			if err != nil {
				return err
			}
			keep, _ := cmd.Flags().GetBool("keep-state")
			return svc.Unenroll(cmd.Context(), p, svc.UnenrollOptions{
				Paths: agentPaths(cmd), KeepState: keep, Out: cmd.OutOrStdout(),
			})
		},
	}
	cmd.Flags().Bool("keep-state", false, "keep agent.yaml, the keys, the pending policy, the audit log and the logs")
	addAgentPathFlags(cmd)
	return cmd
}

// newAgentWaitCeilingCommand is what holds back kubelet on a resizable Linux
// node (DESIGN §4.8).
func newAgentWaitCeilingCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "wait-ceiling",
		Short: "Wait until this VM has its full size (run before kubelet starts)",
		Long: "kubelet reads the size of the machine only when it starts. On a Linux node whose VM\n" +
			"hvmc resizes, this command returns once the VM has its full size, and at the latest\n" +
			"after 5 minutes. On any other machine it returns at once. It never fails, so it\n" +
			"cannot keep kubelet from starting. The package runs it before rke2-agent.service;\n" +
			"for another unit see `hvmc agent enroll --kubelet-unit`.",
		Args: noArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			guest.WaitCeiling(cmd.Context(), guest.SocketPath, cmd.OutOrStdout())
		},
	}
}

// newAgentConfigureServiceCommand is the MSI's configuration step: it
// applies the service settings Windows Installer cannot set reliably.
func newAgentConfigureServiceCommand(e env) *cobra.Command {
	return &cobra.Command{
		Use:    "configure-service",
		Short:  "Apply the service settings of the installed hvmc service (run by the MSI)",
		Hidden: true,
		Args:   noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := svc.ConfigurePackagedService(e.clock()); err != nil {
				return err
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "Configured service %s.\n", svc.ServiceName)
			return err
		},
	}
}

func newAgentStatusCommand(e env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Print service state, health checks and certificate expiry",
		Long:  "Print the service's state, the readiness checks, the serving certificate's expiry and\nthe host's active and pending policy. It fails unless the agent runs and is ready.",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			clk := e.clock()
			p, err := e.platform(clk)
			if err != nil {
				return err
			}
			return svc.Status(cmd.Context(), p, svc.StatusOptions{Paths: agentPaths(cmd), Clock: clk, Out: cmd.OutOrStdout()})
		},
	}
	addAgentPathFlags(cmd)
	return cmd
}

// envClock is the system clock with env.now as its wall clock.
type envClock struct {
	agent.Clock
	now func() time.Time
}

func (c envClock) Now() time.Time { return c.now() }
