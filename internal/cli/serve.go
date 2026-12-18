package cli

import (
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/actions-fyi/hvmc/internal/serve"
	"github.com/actions-fyi/hvmc/internal/version"
)

// newServeCommand runs the coordinator (DESIGN §6). The chart sets its
// flags and the downward-API variables POD_NAME and POD_NAMESPACE; the
// cluster connection is the in-cluster configuration or $KUBECONFIG.
func newServeCommand() *cobra.Command {
	var opts serve.Options
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the coordinator",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts.FromEnv()
			if err := opts.Validate(); err != nil {
				return err
			}
			handler := slog.NewJSONHandler(cmd.ErrOrStderr(), &slog.HandlerOptions{Level: slog.LevelInfo})
			slog.SetDefault(slog.New(handler))
			log := logr.FromSlogHandler(handler)
			ctrl.SetLogger(log)
			if opts.DevFakeAgents {
				log.Info("WARNING: --dev-fake-agents is set: in-process fake agents, no real host is managed (dev/CI only)")
			}
			rc, err := ctrl.GetConfig()
			if err != nil {
				return err
			}
			c, err := serve.New(rc, opts, log.WithValues("version", version.String()))
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return c.Start(ctx)
		},
	}
	opts.AddFlags(cmd.Flags())
	return cmd
}
