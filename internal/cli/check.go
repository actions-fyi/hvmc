package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
)

const checkLong = `Check reads HostConfig default and the status the coordinator writes for it
through your kubeconfig and reports, per agent and overall:

  - connectivity and health: each agent's state (Ready, Degraded,
    Unreachable) and when the coordinator last reached it;
  - identity: an agent that answers passed the coordinator's TLS
    verification, which requires its configured name in the certificate;
    a certificate without it shows as a mismatch;
  - the certificate: its expiry, and a warning once it is past its renewal
    time (2/3 of its lifetime) without having been rotated;
  - the host agent's policy: in sync, a proposal awaiting activation
    (hvmc agent policy sync on the host), out of sync, or a failed proposal;
  - the ledger: ready or frozen, with the reason;
  - the node requirements (DESIGN §10): a Linux node whose kubelet
    cannot use the full size of its VM, a Windows node without a page file.

Nothing is changed and no agent is contacted: the coordinator's status is
the source.

Exit codes: 0 when no check failed (warnings included), 1 when any check
failed or the cluster could not be read, 2 on usage errors. The result line
and the JSON "result" field say ok, warning or failure.

--output json prints the same as a stable JSON object for scripts: at,
result, hostConfig, ledger, agents, vms and findings.`

type checkOptions struct {
	kubeconfig  string
	output      string
	probeResize bool
	vm          string
}

func newCheckCommand(e env) *cobra.Command {
	newReader := e.reader
	if newReader == nil {
		newReader = kubeReader
	}
	var o checkOptions
	c := &cobra.Command{
		Use:   "check [--output text|json]",
		Short: "Check connectivity, identity, health and policy of every agent",
		Long:  checkLong,
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if o.output != outputText && o.output != outputJSON {
				return usageErrorf("--output %q: want %s or %s", o.output, outputText, outputJSON)
			}
			if o.probeResize || o.vm != "" {
				return fmt.Errorf("%s --probe-resize: %w", cmd.CommandPath(), ErrNotImplemented)
			}
			r, _, err := newReader(o.kubeconfig, "")
			if err != nil {
				return err
			}
			return runCheck(cmd.Context(), r, o.output, e.now(), cmd.OutOrStdout())
		},
	}
	f := c.Flags()
	f.StringVar(&o.kubeconfig, "kubeconfig", "", "path to the kubeconfig file (default: $KUBECONFIG or ~/.kube/config)")
	f.StringVarP(&o.output, "output", "o", outputText, "output format: text or json")
	f.BoolVar(&o.probeResize, "probe-resize", false, "grow and shrink a probe VM through the production path (not implemented yet)")
	f.StringVar(&o.vm, "vm", "", "probe VM (with --probe-resize)")
	return c
}

// errCheckFailed is returned when the report holds a failure, so the exit
// code is ExitFailure after the report is printed.
var errCheckFailed = errors.New("checks failed")

func runCheck(ctx context.Context, r client.Reader, output string, now time.Time, w io.Writer) error {
	hc := &v1alpha1.HostConfig{}
	err := r.Get(ctx, client.ObjectKey{Name: v1alpha1.HostConfigName}, hc)
	switch {
	case apierrors.IsNotFound(err):
		hc = nil
	case err != nil:
		return fmt.Errorf("read HostConfig %s: %w", v1alpha1.HostConfigName, err)
	}
	rep := buildCheckReport(hc, now)
	if output == outputJSON {
		err = writeCheckJSON(w, rep)
	} else {
		err = writeCheckText(w, rep)
	}
	if err != nil {
		return err
	}
	if rep.Result == levelFailure {
		n := 0
		for _, f := range rep.Findings {
			if f.Level == levelFailure {
				n++
			}
		}
		return fmt.Errorf("%w: %d failure(s)", errCheckFailed, n)
	}
	return nil
}
