package svc

import (
	"bufio"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/actions-fyi/hvmc/internal/agent"
	"github.com/actions-fyi/hvmc/internal/policy"
)

// DefaultReadyTimeout bounds how long enroll waits for the started agent
// to report ready.
const DefaultReadyTimeout = 2 * time.Minute

var (
	// ErrUsage marks a mistake in enroll's arguments.
	ErrUsage = errors.New("invalid arguments")
	// ErrPolicyDeclined means the operator did not confirm the host's
	// proposed write policy, so enroll stopped before the service.
	ErrPolicyDeclined = errors.New("the proposed write policy was not confirmed")
	// ErrNotReady means the agent did not report ready.
	ErrNotReady = errors.New("the agent is not ready")
)

// EnrollOptions configure Enroll.
type EnrollOptions struct {
	// Role, Agent, Enroll, Token and CASHA256 are the enrollment flags
	// (DESIGN §4.6). Without any of them, Enroll keeps the machine's
	// enrollment and only sets the machine up again: the token is
	// single-use.
	Role                           agent.Role
	Agent, Enroll, Token, CASHA256 string
	// RootCAs verify the enrollment endpoint; nil means the system roots.
	RootCAs *x509.CertPool
	// KubeletUnit is the systemd unit that runs kubelet, if the package ships
	// no drop-in for it (DESIGN §4.5); empty leaves the machine as it is.
	KubeletUnit string
	// Paths are the agent's files; Defaults the platform's. The packaged
	// service reads the defaults only, so other paths get the files and
	// nothing else.
	Paths, Defaults agent.Paths
	// CanRun reports why this binary cannot run a role's agent; nil
	// allows every role.
	CanRun func(agent.Role) error
	// Clock times the waits; HTTP reads /readyz (nil: a client with a
	// short timeout).
	Clock agent.Clock
	HTTP  *http.Client
	// In answers the policy confirmation; Out receives the progress.
	In  io.Reader
	Out io.Writer
	// ReadyTimeout bounds the wait for readiness (0: DefaultReadyTimeout).
	ReadyTimeout time.Duration
}

// plan is what Enroll found before changing anything.
type plan struct {
	role agent.Role
	// enroll is true when the enrollment flags were given: the machine
	// enrolls (again); otherwise it keeps its enrollment.
	enroll bool
	// service is true when the packaged service is installed and reads
	// these paths, so Enroll sets the machine up and starts it.
	service bool
}

// Enroll enrolls the agent and sets up the service the hvmc package
// installed (DESIGN §4.5). It checks everything it can before it changes
// anything: the arguments, the privileges and, for the host role,
// PowerShell 7. Then it stops a running service, enrolls, asks the operator
// to confirm a host's first write policy, adds a host's service account to
// Hyper-V Administrators, writes the firewall rules, starts the service and
// waits until the agent reports ready.
//
// Without the enrollment flags it keeps the machine's enrollment, which
// must be complete and valid, and sets the machine up again. Where the
// service is not installed (or the paths are not the defaults it reads),
// Enroll only writes the enrollment.
func Enroll(ctx context.Context, p Platform, o EnrollOptions) error {
	o.defaults()
	pl, err := prepare(p, o)
	if err != nil {
		return err
	}
	out := &printer{w: o.Out}
	if pl.service {
		if err := stopIfRunning(ctx, p); err != nil {
			return fmt.Errorf("stop service %s: %w", ServiceName, err)
		}
	}
	if err := enroll(ctx, o, pl, out); err != nil {
		return err
	}
	if !pl.service {
		return out.err
	}
	if err := p.HandOverState(o.Paths); err != nil {
		return fmt.Errorf("hand the state in %s to the service: %w", o.Paths.State, err)
	}
	if pl.role == agent.RoleHost {
		if err := confirmPolicy(ctx, o, out); err != nil {
			return err
		}
	}
	cfg, err := agent.LoadConfig(o.Paths.Config)
	if err != nil {
		return err
	}
	if err := configureMachine(p, pl, cfg, out); err != nil {
		return err
	}
	if err := holdKubelet(ctx, p, o.KubeletUnit, out); err != nil {
		return err
	}
	out.f("Starting the service...\n")
	if err := p.StartService(ctx); err != nil {
		return fmt.Errorf("start service %s: %w", ServiceName, err)
	}
	if err := waitReady(ctx, p, o, cfg, out); err != nil {
		return err
	}
	return out.err
}

// holdKubelet makes the unit of --kubelet-unit, if given, wait for the VM's
// full size.
func holdKubelet(ctx context.Context, p Platform, unit string, out *printer) error {
	if unit == "" {
		return nil
	}
	if err := p.HoldKubelet(ctx, unit); err != nil {
		return fmt.Errorf("--kubelet-unit %s: %w", unit, err)
	}
	out.f("%s waits for the VM's full size before it starts.\n", unit)
	return nil
}

func (o *EnrollOptions) defaults() {
	if o.Clock == nil {
		o.Clock = agent.SystemClock()
	}
	if o.HTTP == nil {
		o.HTTP = &http.Client{Timeout: 5 * time.Second}
	}
	if o.ReadyTimeout == 0 {
		o.ReadyTimeout = DefaultReadyTimeout
	}
	if o.In == nil {
		o.In = strings.NewReader("")
	}
	if o.Out == nil {
		o.Out = io.Discard
	}
}

// prepare checks the arguments and the machine without changing anything.
func prepare(p Platform, o EnrollOptions) (plan, error) {
	pl, err := planEnrollment(o)
	if err != nil {
		return plan{}, err
	}
	if o.CanRun != nil {
		if err := o.CanRun(pl.role); err != nil {
			return plan{}, err
		}
	}
	if pl.service, err = packagedService(p, o.Paths, o.Defaults); err != nil {
		return plan{}, err
	}
	if o.KubeletUnit != "" {
		if err := checkKubeletUnit(p, o.KubeletUnit, pl); err != nil {
			return plan{}, err
		}
	}
	if !pl.service {
		if !pl.enroll {
			return plan{}, fmt.Errorf("%w: nothing to do: the machine is enrolled and the hvmc service is not installed%s",
				ErrUsage, pathsNote(o.Paths, o.Defaults))
		}
		return pl, nil
	}
	return pl, checkMachine(p, pl.role)
}

// checkKubeletUnit refuses a unit name that is not one, before anything is
// changed: it becomes part of a path.
func checkKubeletUnit(p Platform, unit string, pl plan) error {
	switch name, ok := strings.CutSuffix(unit, ".service"); {
	case pl.role != agent.RoleGuest:
		return fmt.Errorf("%w: --kubelet-unit is for the guest role", ErrUsage)
	case !pl.service:
		return fmt.Errorf("%w: --kubelet-unit needs the installed hvmc service", ErrUsage)
	case p.Describe().ReleaseKubelet == "":
		return fmt.Errorf("%w: --kubelet-unit is for Linux nodes", ErrUsage)
	case !ok || name == "" || strings.Trim(name, unitNameChars) != "":
		return fmt.Errorf("%w: --kubelet-unit %q is not the name of a systemd service", ErrUsage, unit)
	}
	return nil
}

// unitNameChars are the characters of systemd unit names, without the
// backslash of escaped names.
const unitNameChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789:-_.@"

// planEnrollment checks the enrollment flags, or without them the
// machine's enrollment, and returns the role.
func planEnrollment(o EnrollOptions) (plan, error) {
	if o.Role != "" && o.Role != agent.RoleHost && o.Role != agent.RoleGuest {
		return plan{}, fmt.Errorf("%w: --role must be %s or %s, got %q", ErrUsage, agent.RoleHost, agent.RoleGuest, o.Role)
	}
	if enrollFlagGiven(o) {
		if err := checkEnrollFlags(o); err != nil {
			return plan{}, err
		}
		return plan{role: o.Role, enroll: true}, nil
	}
	cfg, err := enrolled(o.Paths, o.Clock)
	if err != nil {
		return plan{}, err
	}
	return plan{role: cfg.Role}, nil
}

// checkMachine checks the privileges and, for the host role, PowerShell 7.
func checkMachine(p Platform, role agent.Role) error {
	if err := p.CheckPrivileges(); err != nil {
		return err
	}
	if role == agent.RoleHost {
		if _, err := p.FindPwsh(); err != nil {
			return fmt.Errorf("refusing to enroll the host agent before anything is changed: %w", err)
		}
	}
	return nil
}

// packagedService reports whether the service the hvmc package installs
// exists and reads paths (it reads the defaults only).
func packagedService(p Platform, paths, defaults agent.Paths) (bool, error) {
	if p == nil || !samePath(paths.Config, defaults.Config) || !samePath(paths.State, defaults.State) {
		return false, nil
	}
	state, _, err := p.ServiceState()
	if err != nil {
		return false, err
	}
	return state != NotInstalled, nil
}

func pathsNote(paths, defaults agent.Paths) string {
	if samePath(paths.Config, defaults.Config) && samePath(paths.State, defaults.State) {
		return ""
	}
	return " for these paths (the service reads " + defaults.Config + " and " + defaults.State + ")"
}

// enrollFlagGiven reports whether any enrollment flag was given.
func enrollFlagGiven(o EnrollOptions) bool {
	return o.Role != "" || o.Agent != "" || o.Enroll != "" || o.Token != "" || o.CASHA256 != ""
}

// enrolled loads the machine's enrollment, which must be complete and
// valid: agent.yaml parses, the pinned CA and the serving pair load, and
// the certificate chains to the CA and is valid now.
func enrolled(paths agent.Paths, clk agent.Clock) (agent.Config, error) {
	found := false
	for _, f := range []string{paths.Config, paths.CA(), paths.Serving(), paths.PreviousServing()} {
		if _, err := os.Stat(f); err == nil {
			found = true
		}
	}
	if !found {
		return agent.Config{}, fmt.Errorf("%w: --role, --agent, --enroll, --token and --ca-sha256 are required: the machine is not enrolled yet", ErrUsage)
	}
	cfg, err := loadEnrollment(paths, clk)
	if err != nil {
		return agent.Config{}, fmt.Errorf("%w in %s: %w; enroll again with the enrollment flags",
			ErrBrokenEnrollment, paths.State, err)
	}
	return cfg, nil
}

// ErrBrokenEnrollment means the machine holds part of an enrollment, or an
// invalid one.
var ErrBrokenEnrollment = errors.New("the existing enrollment is incomplete or invalid")

func loadEnrollment(paths agent.Paths, clk agent.Clock) (agent.Config, error) {
	cfg, err := agent.LoadConfig(paths.Config)
	if err != nil {
		return agent.Config{}, err
	}
	certs, err := agent.OpenCertStore(paths, clk, slog.New(slog.DiscardHandler))
	if err != nil {
		return agent.Config{}, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(certs.CA())
	_, err = certs.Leaf().Verify(x509.VerifyOptions{
		Roots: roots, CurrentTime: clk.Now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	if err != nil {
		return agent.Config{}, fmt.Errorf("serving certificate: %w", err)
	}
	return cfg, nil
}

func checkEnrollFlags(o EnrollOptions) error {
	var missing []string
	for _, f := range []struct{ name, v string }{
		{"role", string(o.Role)}, {"agent", o.Agent}, {"enroll", o.Enroll}, {"token", o.Token}, {"ca-sha256", o.CASHA256},
	} {
		if f.v == "" {
			missing = append(missing, "--"+f.name)
		}
	}
	switch len(missing) {
	case 0:
	case 1:
		return fmt.Errorf("%w: %s is required", ErrUsage, missing[0])
	default:
		return fmt.Errorf("%w: %s are required", ErrUsage, strings.Join(missing, ", "))
	}
	if _, err := agent.ParseFingerprint(o.CASHA256); err != nil {
		return fmt.Errorf("%w: --ca-sha256: %w", ErrUsage, err)
	}
	return nil
}

// enroll enrolls when the flags were given and writes the enrollment.
func enroll(ctx context.Context, o EnrollOptions, pl plan, out *printer) error {
	if !pl.enroll {
		out.f("Enrolled as %s agent; keeping the configuration, keys and state in %s.\n", pl.role, o.Paths.State)
		return nil
	}
	ectx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	en, err := agent.Enroll(ectx, agent.EnrollOptions{
		Server: o.Enroll, Token: o.Token, CASHA256: o.CASHA256, Agent: o.Agent, Role: pl.role,
		RootCAs: o.RootCAs, Now: o.Clock.Now,
	})
	if err != nil {
		return err
	}
	pending, err := en.Write(o.Paths) //nolint:contextcheck // Write does local file I/O only
	if err != nil {
		return fmt.Errorf("store enrollment: %w", err)
	}
	out.f("Enrolled agent %q (role %s).\n", en.Config.Name, en.Config.Role)
	out.f("Certificate serial %x, valid until %s.\n", en.Leaf.SerialNumber, en.Leaf.NotAfter.UTC().Format(time.RFC3339))
	out.f("Wrote %s and %s.\n", o.Paths.Config, o.Paths.State)
	if !pl.service {
		if pending {
			store := agent.OpenPolicyStore(o.Paths, slog.New(slog.DiscardHandler))
			proposed, _ := store.Pending()
			out.f("\nProposed write policy, stored as pending and NOT active:\n%s", policy.Diff(store.Active(), proposed))
			out.f("Review and activate it on this machine with `hvmc agent policy sync`.\n")
		}
		out.f("The hvmc service is not installed%s, so nothing else was set up.\n", pathsNote(o.Paths, o.Defaults))
	}
	return nil
}

// confirmPolicy asks the operator to confirm the host's first write policy:
// a pending policy while the active one allows no write. Later proposals
// are left to `hvmc agent policy sync`.
func confirmPolicy(ctx context.Context, o EnrollOptions, out *printer) error {
	store := agent.OpenPolicyStore(o.Paths, slog.New(slog.DiscardHandler))
	if err := store.Check(ctx); err != nil {
		return err
	}
	proposed, ok := store.Pending()
	if !ok {
		return nil
	}
	if len(store.Active().VMs) > 0 {
		out.f("A proposed write policy is pending; review and activate it with `hvmc agent policy sync`.\n")
		return nil
	}
	digest := proposed.Digest()
	changes := policy.Diff(policy.Policy{}, proposed)
	out.f("\nProposed write policy %s (+ allowed writes):\n%s\n", digest, changes)
	if !changes.Empty() {
		yes, err := confirm(o.In, out, "Activate this policy and start the service? [y/N]: ")
		if err != nil {
			return err
		}
		if !yes {
			return fmt.Errorf("%w: the enrollment is stored and the policy stays pending in %s, and the service was not started; "+
				"run `hvmc agent enroll` again without the enrollment flags to review it", ErrPolicyDeclined, o.Paths.PendingPolicy())
		}
	}
	if err := store.Activate(digest); err != nil {
		return fmt.Errorf("activate policy %s: %w", digest, err)
	}
	out.f("Activated policy %s.\n", digest)
	return nil
}

// confirm asks a yes/no question; anything but y or yes, including the end
// of input, is no.
func confirm(r io.Reader, out *printer, question string) (bool, error) {
	out.f("%s", question)
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	if errors.Is(err, io.EOF) {
		out.f("\n")
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	default:
		return false, nil
	}
}

// configureMachine adds a host's service account to Hyper-V Administrators
// and writes the firewall rules.
func configureMachine(p Platform, pl plan, cfg agent.Config, out *printer) error {
	rules, err := firewallRules(cfg)
	if err != nil {
		return err
	}
	l := p.Describe()
	var steps []step
	if pl.role == agent.RoleHost {
		steps = append(steps, step{l.AddHyperVAdmin, p.AddHyperVAdmin})
	}
	steps = append(steps, step{firewallSummary(rules, l.Firewall), func() error { return p.SetFirewallRules(rules) }})
	for _, s := range steps {
		if s.what == "" {
			continue
		}
		if err := s.do(); err != nil {
			return err
		}
		out.f("%s.\n", s.what)
	}
	return nil
}

// step is one change to the machine and what to print once it is done.
type step struct {
	what string
	do   func() error
}

func firewallSummary(rules []FirewallRule, where string) string {
	parts := make([]string, 0, len(rules))
	for _, r := range rules {
		parts = append(parts, fmt.Sprintf("TCP %d", r.Port))
	}
	from := "any source"
	if len(rules) > 0 && len(rules[0].RemoteAddresses) > 0 {
		from = strings.Join(rules[0].RemoteAddresses, ", ")
	}
	return "Allowed inbound " + strings.Join(parts, " and ") + " from " + from + " " + where
}

// waitReady waits until the agent's /readyz reports ready and prints the
// report. It fails when the service stops or the timeout passes.
func waitReady(ctx context.Context, p Platform, o EnrollOptions, cfg agent.Config, out *printer) error {
	url, err := healthURL(cfg)
	if err != nil {
		return err
	}
	var last string
	var lastErr error
	err = waitUntil(ctx, o.Clock, o.ReadyTimeout, "the agent to report ready", func() (bool, error) {
		state, _, err := p.ServiceState()
		if err != nil {
			return false, err
		}
		if state == Stopped {
			return false, fmt.Errorf("service %s stopped while starting (see %s)", ServiceName, p.Describe().Logs)
		}
		report, ready, err := readiness(ctx, o.HTTP, url)
		if err != nil {
			// The health port is not up yet: keep waiting.
			lastErr = err
			return false, nil //nolint:nilerr // retried until the timeout, then reported
		}
		last = report
		return ready, nil
	})
	if err != nil {
		if last == "" && lastErr != nil {
			last = lastErr.Error() + "\n"
		}
		return fmt.Errorf("%w: %w; last readiness:\n%s", ErrNotReady, err, last)
	}
	out.f("The agent is ready:\n%s", last)
	return nil
}

// printer writes to w and keeps the first error.
type printer struct {
	w   io.Writer
	err error
}

func (p *printer) f(format string, args ...any) {
	if _, err := fmt.Fprintf(p.w, format, args...); err != nil && p.err == nil {
		p.err = err
	}
}
