package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/actions-fyi/hvmc/internal/agent"
	"github.com/actions-fyi/hvmc/internal/agent/guest"
	"github.com/actions-fyi/hvmc/internal/agent/host"
	"github.com/actions-fyi/hvmc/internal/agent/svc"
	"github.com/actions-fyi/hvmc/internal/version"
)

// agentServices maps a role to the constructor of its gRPC service: the
// host agent (internal/agent/host) and the guest agent
// (internal/agent/guest).
var agentServices = map[agent.Role]func() agent.Service{
	agent.RoleHost:  host.New,
	agent.RoleGuest: func() agent.Service { return guest.New() },
}

// addAgentPathFlags adds --config and --state-dir with the platform's
// defaults (DESIGN §4.5).
func addAgentPathFlags(cmd *cobra.Command) {
	d := agent.DefaultPaths()
	cmd.Flags().String("config", d.Config, "agent configuration file")
	cmd.Flags().String("state-dir", d.State, "directory for keys, certificates, the pending policy and the audit log")
}

func agentPaths(cmd *cobra.Command) agent.Paths {
	p := agent.DefaultPaths()
	p.Config, _ = cmd.Flags().GetString("config")
	p.State, _ = cmd.Flags().GetString("state-dir")
	if p.Logs != "" {
		// The logs live in the state directory (DESIGN §4.5) and move with it.
		p.Logs = filepath.Join(p.State, "logs")
	}
	return p
}

func newAgentRunCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run the agent in the foreground",
		Args:  noArgs,
		RunE:  runAgent,
	}
	addAgentPathFlags(cmd)
	return cmd
}

// runAgent runs the agent in the foreground until SIGINT or SIGTERM, or,
// when the service manager (the Windows Service Control Manager, systemd)
// started it, as the service.
func runAgent(cmd *cobra.Command, _ []string) error {
	paths := agentPaths(cmd)
	isService, err := svc.IsService()
	if err != nil {
		return err
	}
	stderr := cmd.ErrOrStderr()
	if isService && !svc.LogsToStderr {
		stderr = nil // no console: the Event Log and the log file
	}
	log, closeLog, err := agent.NewLogger(agent.LogOptions{Stderr: stderr, Dir: paths.Logs})
	if err != nil {
		return err
	}
	defer func() { _ = closeLog() }()
	clk := agent.SystemClock()
	build := func(hooks svc.Hooks) (svc.Agent, error) {
		cfg, err := agent.LoadConfig(paths.Config)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %w", svc.ErrNotEnrolled, err)
		}
		if err != nil {
			return nil, err
		}
		newService, ok := agentServices[cfg.Role]
		if !ok {
			return nil, fmt.Errorf("%s: role %s: %w", cmd.CommandPath(), cfg.Role, ErrNotImplemented)
		}
		return agent.New(agent.Options{
			Config: cfg, Paths: paths, Service: newService(), Clock: clk, Logger: log, Version: version.String(),
			OnTick: hooks.OnTick, OnReadyChange: hooks.OnReadyChange,
		})
	}
	if isService {
		return svc.RunService(log, clk, build)
	}
	a, err := build(svc.Hooks{})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return a.Run(ctx)
}
