package svc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/actions-fyi/hvmc/internal/agent"
)

// UnenrollOptions configure Unenroll.
type UnenrollOptions struct {
	// Paths are the agent's files.
	Paths agent.Paths
	// KeepState keeps agent.yaml, the keys, the pending policy, the audit
	// log and the logs, so `hvmc agent enroll` without the enrollment
	// flags sets the machine up again. The package's removal passes it.
	KeepState bool
	// Out receives the progress.
	Out io.Writer
}

// Unenroll reverses Enroll (DESIGN §4.5): it stops the service and removes
// the service account from Hyper-V Administrators, the firewall rules, the
// drop-in of --kubelet-unit and,
// unless KeepState, the enrollment and the agent's state. The service and
// the binary belong to the hvmc package, which removes them. Unenroll runs
// every step even when one fails and returns the errors joined.
func Unenroll(ctx context.Context, p Platform, o UnenrollOptions) error {
	if o.Out == nil {
		o.Out = io.Discard
	}
	if err := p.CheckPrivileges(); err != nil {
		return err
	}
	out := &printer{w: o.Out}
	l := p.Describe()
	steps := []step{
		{"Stopped the service", func() error { return stopIfRunning(ctx, p) }},
		{l.RemoveHyperVAdmin, p.RemoveHyperVAdmin},
		{l.RemoveFirewallRules, p.RemoveFirewallRules},
		{l.ReleaseKubelet, func() error { return p.ReleaseKubelet(ctx) }},
	}
	if !o.KeepState {
		steps = append(steps, step{"Removed the configuration and state in " + o.Paths.State, func() error { return removeState(o.Paths) }})
	}
	var errs []error
	for _, s := range steps {
		if s.what == "" {
			continue
		}
		if err := s.do(); err != nil {
			errs = append(errs, err)
			out.f("Failed: %s: %v\n", strings.ToLower(s.what[:1])+s.what[1:], err)
			continue
		}
		out.f("%s.\n", s.what)
	}
	if o.KeepState {
		out.f("Kept the configuration, keys and state (%s, %s).\n", o.Paths.Config, o.Paths.State)
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("unenroll incomplete: %w", err)
	}
	return out.err
}

func stopIfRunning(ctx context.Context, p Platform) error {
	state, _, err := p.ServiceState()
	if err != nil || state == NotInstalled || state == Stopped {
		return err
	}
	return p.StopService(ctx)
}

// removeState removes the files the agent creates: agent.yaml, the
// pinned CA, the serving pairs, the pending policy, the audit log and the
// log files with their rotations, and leftover temporary files of their
// atomic writes. Then it removes the log, state and configuration
// directories if that leaves them empty. It never deletes a tree: a
// mistyped --state-dir loses nothing that hvmc did not write, and a
// directory that still holds other files is kept and reported.
func removeState(paths agent.Paths) error {
	var errs []error
	errs = append(errs, removeOwn(filepath.Dir(paths.Config), filepath.Base(paths.Config)))
	errs = append(errs, removeOwn(paths.State, filepath.Base(paths.CA()), filepath.Base(paths.Serving()),
		filepath.Base(paths.PreviousServing()), filepath.Base(paths.PendingPolicy()), filepath.Base(paths.AuditLog()), filepath.Base(paths.FullTotal())))
	if paths.Logs != "" {
		errs = append(errs, removeOwn(paths.Logs, logFile), removeEmptyDir(paths.Logs))
	}
	errs = append(errs, removeEmptyDir(paths.State))
	if dir := filepath.Dir(paths.Config); !samePath(dir, paths.State) {
		errs = append(errs, removeEmptyDir(dir))
	}
	return errors.Join(errs...)
}

// removeOwn removes the files of dir that are one of names, a rotation of
// one (name.N) or a temporary file of an atomic write (.name.tmp-*).
func removeOwn(dir string, names ...string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if e.IsDir() || !ownFile(e.Name(), names) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func ownFile(file string, names []string) bool {
	for _, n := range names {
		if strings.EqualFold(file, n) || strings.HasPrefix(file, "."+n+".tmp-") {
			return true
		}
		if rest, ok := strings.CutPrefix(file, n+"."); ok && rest != "" && strings.Trim(rest, "0123456789") == "" {
			return true
		}
	}
	return false
}

// logFile is the agent's log file in Paths.Logs (agent.NewLogger).
const logFile = "agent.log"

// removeEmptyDir removes dir if it is empty; a directory that still holds
// files is an error that names it, a missing one is not. A symbolic link
// to a directory is removed with the directory it points to: systemd's
// DynamicUser= keeps the state in /var/lib/private/hvmc and links
// /var/lib/hvmc to it.
func removeEmptyDir(dir string) error {
	if fi, err := os.Lstat(dir); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		target, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return err
		}
		if err := removeEmptyDir(target); err != nil {
			return err
		}
		return os.Remove(dir)
	}
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case len(entries) > 0:
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return fmt.Errorf("kept %s: it holds files hvmc did not create (%s)", dir, strings.Join(names, ", "))
	}
	return os.Remove(dir)
}
