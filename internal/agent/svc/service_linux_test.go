//go:build linux && servicetest

package svc

// The systemd round trip on a real machine (DESIGN §4.5, §12): install the
// hvmc Debian package, enroll the guest agent against an in-process
// enrollment endpoint, check Type=notify readiness and a watchdog restart
// of a hung agent, enroll again, upgrade the package, remove it and purge
// it. It changes the machine (/usr/bin, /etc/hvmc, /var/lib/hvmc, the unit,
// ufw), so it is built only with the servicetest tag, which the org's
// Test Deb Install check sets; it needs root and systemd as PID 1 on a
// machine without hvmc and fails, rather than skips, elsewhere.
//
// SERVICETEST_DEB and SERVICETEST_DEB_UPGRADE are two builds of
// packaging/nfpm.yaml, the second with a higher version, of an hvmc binary
// built with the servicetest tag: its hooks hang the main loop or hold
// back READY=1 when a drop-in of the test sets their variables
// (hooks_servicetest_linux.go). No other build has them.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/actions-fyi/hvmc/internal/agent"
	"github.com/actions-fyi/hvmc/internal/agent/guest"
)

// kubeletUnit stands in for the unit that runs kubelet.
const kubeletUnit = "hvmc-servicetest-kubelet.service"

const dropInDir = "/etc/systemd/system/" + UnitName + ".d"

func TestServiceRoundTrip(t *testing.T) {
	requireCleanMachine(t)
	deb, upgrade := os.Getenv("SERVICETEST_DEB"), os.Getenv("SERVICETEST_DEB_UPGRADE")
	if deb == "" || upgrade == "" {
		t.Fatal("set SERVICETEST_DEB and SERVICETEST_DEB_UPGRADE to two builds of packaging/nfpm.yaml")
	}
	paths := agent.DefaultPaths()
	pl, err := NewPlatform(agent.SystemClock())
	if err != nil {
		t.Fatal(err)
	}
	p := pl.(*linuxPlatform)
	t.Cleanup(func() {
		_ = os.RemoveAll(dropInDir)
		_ = exec.Command("systemctl", "stop", kubeletUnit).Run()
		_ = os.Remove("/run/systemd/system/" + kubeletUnit)
		if out, err := exec.Command("dpkg", "--purge", "hvmc").CombinedOutput(); err != nil {
			t.Errorf("cleanup: dpkg --purge: %v\n%s", err, out)
		}
		if err := Unenroll(context.Background(), p, UnenrollOptions{Paths: paths, Out: testWriter{t}}); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	// Registered after the purge, so it runs before it: on a failure the
	// agent's journal and unit state are still there to print.
	t.Cleanup(func() {
		if t.Failed() {
			logDiagnostics(t)
		}
	})
	ufwBefore := ufwRules(t, p)
	ctx := context.Background()

	// The package installs the binary and the enabled unit, which stays
	// inactive while the machine is not enrolled.
	dpkg(t, "-i", deb)
	checkPackaged(t, p)
	if state, _, err := p.ServiceState(); err != nil || state != Stopped {
		t.Fatalf("service before enroll: %s, %v; want stopped", state, err)
	}

	// The running service checks its certificate against the real time.
	ep := newEnrollEndpoint(t, agent.SystemClock(), 9090)
	if err := Enroll(ctx, p, guestEnrollment(t, ep, paths)); err != nil {
		t.Fatalf("enroll: %v", err)
	}
	pid := checkEnrolled(t, p, paths)
	checkUFWUntouched(t, p, ufwBefore)

	// Restart=on-failure restarts a killed agent.
	if err := syscall.Kill(int(pid), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	pid = waitRunning(t, p, pid)
	t.Logf("restarted after SIGKILL as pid %d", pid)

	checkNotifyReadiness(t, p)
	checkWatchdog(t, p)

	// Enrolling again with a new token replaces the CA and the serving
	// pair, which root writes into the directory the service user owns:
	// enroll hands them over, so the restarted agent can read them.
	ep = newEnrollEndpoint(t, agent.SystemClock(), 9090)
	if err := Enroll(ctx, p, guestEnrollment(t, ep, paths)); err != nil {
		t.Fatalf("enroll again: %v", err)
	}
	checkEnrolled(t, p, paths)

	checkKubeletWaits(t, p, paths)
	checkUpgrade(t, p, upgrade, paths, ep.used.Load)
	checkRemove(t, p, paths, ufwBefore)
}

// guestEnrollment is the options of `hvmc agent enroll --role guest` with
// ep's token.
func guestEnrollment(t *testing.T, ep *enrollEndpoint, paths agent.Paths) EnrollOptions {
	return EnrollOptions{
		Role: agent.RoleGuest, Agent: "vm-1", Enroll: ep.URL, Token: testToken, CASHA256: ep.Fingerprint,
		RootCAs: ep.CA.Pool(), Paths: paths, Defaults: paths, Clock: agent.SystemClock(), Out: testWriter{t},
	}
}

// dpkg runs dpkg with args and fails the test on an error.
func dpkg(t *testing.T, args ...string) {
	t.Helper()
	out, err := exec.Command("dpkg", args...).CombinedOutput()
	t.Logf("$ dpkg %s\n%s", strings.Join(args, " "), out)
	if err != nil {
		t.Fatalf("dpkg %s: %v", strings.Join(args, " "), err)
	}
}

// checkPackaged checks what the package installed: the binary and the
// enabled unit, root's.
func checkPackaged(t *testing.T, p *linuxPlatform) {
	t.Helper()
	checkMode(t, LinuxBinaryPath, 0o755, 0)
	checkMode(t, UnitPath, 0o644, 0)
	checkMode(t, packagedDropIn, 0o644, 0)
	if props := unitProps(t, p); props["UnitFileState"] != "enabled" || props["FragmentPath"] != UnitPath {
		t.Errorf("unit file state %v at %v, want enabled at %s", props["UnitFileState"], props["FragmentPath"], UnitPath)
	}
}

// checkUpgrade installs the newer package: the agent restarts on it with
// the same enrollment, keys and config, and reports a good status.
func checkUpgrade(t *testing.T, p *linuxPlatform, deb string, paths agent.Paths, enrollments func() int32) {
	t.Helper()
	before := readFiles(t, paths.Config, paths.Serving(), paths.CA())
	_, pid, _ := p.ServiceState()
	dpkg(t, "-i", deb)
	checkPackaged(t, p)
	if after := readFiles(t, paths.Config, paths.Serving(), paths.CA()); !slices.Equal(before, after) {
		t.Error("the upgrade changed agent.yaml, the serving pair or the CA")
	}
	if n := enrollments(); n != 1 {
		t.Errorf("%d enrollments, want 1", n)
	}
	if next := checkEnrolled(t, p, paths); next == pid {
		t.Errorf("the upgrade did not restart the agent (pid %d)", pid)
	}
	var status strings.Builder
	if err := Status(context.Background(), p, StatusOptions{Paths: paths, Out: &status}); err != nil {
		t.Errorf("status: %v\n%s", err, status.String())
	}
	t.Logf("status:\n%s", status.String())
}

// checkRemove removes the package, which stops the agent and keeps the
// enrollment and state, then purges it, which deletes them.
func checkRemove(t *testing.T, p *linuxPlatform, paths agent.Paths, ufwBefore [][]string) {
	t.Helper()
	dpkg(t, "-r", "hvmc")
	checkRemoved(t, p, ufwBefore)
	for _, f := range []string{paths.Config, paths.Serving()} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("not kept after dpkg -r: %v", err)
		}
	}
	dpkg(t, "--purge", "hvmc")
	checkRemoved(t, p, ufwBefore)
	for _, dir := range []string{paths.State, "/var/lib/private/hvmc", filepath.Dir(paths.Config)} {
		if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: %v, want removed by the purge", dir, err)
		}
	}
}

// logDiagnostics prints the unit's state and the agent's journal.
func logDiagnostics(t *testing.T) {
	t.Helper()
	for _, args := range [][]string{
		{"systemctl", "status", "--no-pager", "--full", UnitName},
		{"journalctl", "-u", UnitName, "--no-pager", "-o", "short-precise", "-n", "300"},
	} {
		out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
		t.Logf("$ %s (%v)\n%s", strings.Join(args, " "), err, out)
	}
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(b []byte) (int, error) {
	w.t.Helper()
	w.t.Log(strings.TrimRight(string(b), "\n"))
	return len(b), nil
}

// requireCleanMachine fails unless the test runs as root under systemd on
// a machine without hvmc, so it never touches a real installation.
func requireCleanMachine(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Fatal("the systemd round trip needs root (sudo)")
	}
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		t.Fatalf("systemd is not PID 1 (%v); the round trip needs a systemd machine", err)
	}
	if err := exec.Command("dpkg", "-s", "hvmc").Run(); err == nil {
		t.Fatal("the hvmc package is installed; the round trip needs a machine without hvmc")
	}
	for _, f := range []string{LinuxBinaryPath, UnitPath, dropInDir, "/etc/hvmc", "/var/lib/hvmc", "/var/lib/private/hvmc"} {
		if _, err := os.Lstat(f); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s exists (%v); the round trip needs a machine without hvmc", f, err)
		}
	}
}

// unitProps returns the unit's D-Bus properties of interface Unit, or
// of Service with service set.
func unitProps(t *testing.T, p *linuxPlatform, service ...bool) map[string]any {
	t.Helper()
	var props map[string]any
	err := p.withSystemd(context.Background(), func(c systemd) error {
		var err error
		if len(service) > 0 && service[0] {
			props, err = c.GetUnitTypePropertiesContext(context.Background(), UnitName, "Service")
		} else {
			props, err = c.GetUnitPropertiesContext(context.Background(), UnitName)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return props
}

// checkEnrolled checks the enrolled machine and returns the agent's PID.
func checkEnrolled(t *testing.T, p *linuxPlatform, paths agent.Paths) uint32 {
	t.Helper()
	state, pid, err := p.ServiceState()
	if err != nil || state != Running || pid == 0 {
		t.Fatalf("service: %s, pid %d, %v; want running", state, pid, err)
	}
	// DynamicUser: the agent runs as an unprivileged user that owns its
	// state; agent.yaml is root's, readable, without secrets.
	uid := processUID(t, pid)
	if uid == 0 {
		t.Error("the agent runs as root")
	}
	checkMode(t, paths.Config, 0o644, 0)
	checkMode(t, filepath.Dir(paths.Config), 0o755, 0)
	for _, f := range []string{paths.CA(), paths.Serving()} {
		checkMode(t, f, 0o600, uid)
	}
	if target, err := os.Readlink(paths.State); err != nil || !strings.HasSuffix(target, "private/hvmc") {
		t.Errorf("%s: link %q, %v; want the DynamicUser link to private/hvmc", paths.State, target, err)
	}
	checkMode(t, "/var/lib/private/hvmc", 0o700, uid)
	if report, ready, err := readiness(context.Background(), http.DefaultClient, "http://127.0.0.1:9090/readyz"); err != nil || !ready {
		t.Errorf("readyz: ready %v, %v\n%s", ready, err, report)
	}
	return pid
}

func checkMode(t *testing.T, path string, mode fs.FileMode, uid uint32) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Error(err)
		return
	}
	st, _ := fi.Sys().(*syscall.Stat_t)
	if fi.Mode().Perm() != mode || st == nil || st.Uid != uid {
		t.Errorf("%s: mode %v, owner %v; want %v, uid %d", path, fi.Mode().Perm(), st.Uid, mode, uid)
	}
}

// processUID reads the real UID of a process from /proc.
func processUID(t *testing.T, pid uint32) uint32 {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(data)) {
		if rest, ok := strings.CutPrefix(line, "Uid:"); ok {
			f := strings.Fields(rest)
			if len(f) > 0 {
				uid, err := strconv.ParseUint(f[0], 10, 32)
				if err == nil {
					return uint32(uid)
				}
			}
		}
	}
	t.Fatalf("no Uid in /proc/%d/status", pid)
	return 0
}

// waitRunning waits until the agent runs with another PID than old.
func waitRunning(t *testing.T, p *linuxPlatform, old uint32) uint32 {
	t.Helper()
	var pid uint32
	err := waitUntil(context.Background(), agent.SystemClock(), 2*time.Minute, "the restarted agent", func() (bool, error) {
		state, cur, err := p.ServiceState()
		pid = cur
		return state == Running && cur != 0 && cur != old, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

// setDropIn writes the test's drop-in with env (none removes it), reloads
// systemd and restarts the agent; wait waits for the start job.
func setDropIn(t *testing.T, env string, wait bool) {
	t.Helper()
	if err := os.RemoveAll(dropInDir); err != nil {
		t.Fatal(err)
	}
	if env != "" {
		if err := os.MkdirAll(dropInDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dropInDir, "servicetest.conf"), []byte("[Service]\nEnvironment="+env+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	restart := []string{"restart", UnitName}
	if !wait {
		restart = []string{"restart", "--no-block", UnitName}
	}
	for _, args := range [][]string{{"daemon-reload"}, restart} {
		if out, err := exec.Command("systemctl", args...).CombinedOutput(); err != nil {
			t.Fatalf("systemctl %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}

// checkNotifyReadiness: with READY=1 held back, the unit stays activating
// although /readyz reports ready; it becomes active once READY=1 is sent.
func checkNotifyReadiness(t *testing.T, p *linuxPlatform) {
	t.Helper()
	hold := "/run/hvmc-servicetest-hold"
	if err := os.WriteFile(hold, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(hold) }()
	setDropIn(t, "HVMC_SERVICETEST_HOLD_READY="+hold, false)
	err := waitUntil(context.Background(), agent.SystemClock(), time.Minute, "/readyz while activating", func() (bool, error) {
		state, _, err := p.ServiceState()
		if err != nil || state == Running {
			return false, fmt.Errorf("service %s, %w, before READY=1", state, err)
		}
		_, ready, err := readiness(context.Background(), http.DefaultClient, "http://127.0.0.1:9090/readyz")
		return err == nil && ready && state == StartPending, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Log("ready on /readyz, unit still activating: READY=1 is held back")
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	err = waitUntil(context.Background(), agent.SystemClock(), time.Minute, "active after READY=1", func() (bool, error) {
		state, _, err := p.ServiceState()
		return state == Running, err
	})
	if err != nil {
		t.Fatal(err)
	}
	setDropIn(t, "", true)
}

// checkWatchdog: a main loop that hangs after the agent is ready stops the
// WATCHDOG=1 pings, and systemd kills and restarts the agent.
func checkWatchdog(t *testing.T, p *linuxPlatform) {
	t.Helper()
	restarts := func() uint32 {
		n, _ := unitProps(t, p, true)["NRestarts"].(uint32)
		return n
	}
	setDropIn(t, "HVMC_SERVICETEST_HANG=1", true)
	before := restarts()
	_, pid, _ := p.ServiceState()
	t.Logf("hanging agent pid %d, %d restarts so far", pid, before)
	err := waitUntil(context.Background(), agent.SystemClock(), 3*time.Minute, "a watchdog restart", func() (bool, error) {
		return restarts() > before, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// systemd's own messages about the unit (_PID=1), not the agent's
	// goroutine dump after the SIGABRT, which runs to hundreds of lines.
	out, err := exec.Command("journalctl", "-u", UnitName, "_PID=1", "--no-pager", "-o", "cat").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Failed with result 'watchdog'") {
		t.Errorf("journal shows no watchdog failure (%v):\n%s", err, out)
	}
	setDropIn(t, "", true)
	if state, _, err := p.ServiceState(); err != nil || state != Running {
		t.Fatalf("after the watchdog test: %s, %v", state, err)
	}
}

// checkKubeletWaits: a unit given to --kubelet-unit starts at once while the VM
// has no full size to restore, and waits for the agent's answer otherwise.
// This is the socket between root and the agent's dynamic user.
func checkKubeletWaits(t *testing.T, p *linuxPlatform, paths agent.Paths) {
	t.Helper()
	unit := "[Service]\nType=oneshot\nRemainAfterExit=yes\nTimeoutStartSec=0\nExecStart=/bin/true\n"
	if err := os.WriteFile("/run/systemd/system/"+kubeletUnit, []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	// Without the enrollment flags enroll only sets the machine up again.
	if err := Enroll(context.Background(), p, EnrollOptions{Paths: paths, Defaults: paths, KubeletUnit: kubeletUnit, Out: testWriter{t}}); err != nil {
		t.Fatalf("enroll --kubelet-unit: %v", err)
	}
	pid := checkEnrolled(t, p, paths)
	uid := processUID(t, pid)
	checkMode(t, "/run/hvmc/", 0o700, uid)
	checkMode(t, guest.SocketPath, 0o600, uid)
	systemctl := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("systemctl", args...).CombinedOutput(); err != nil {
			t.Fatalf("systemctl %v: %v\n%s", args, err, out)
		}
	}
	said := func(want string) {
		t.Helper()
		out, err := exec.Command("journalctl", "-u", kubeletUnit, "--no-pager", "-o", "cat").CombinedOutput()
		if err != nil || !strings.Contains(string(out), want) {
			t.Errorf("journal of %s (%v) lacks %q:\n%s", kubeletUnit, err, want, out)
		}
	}
	systemctl("start", kubeletUnit)
	said("no full size to restore")
	systemctl("stop", kubeletUnit)

	// A full size no machine has, as if the coordinator had sent it.
	if err := os.WriteFile(paths.FullTotal(), []byte("1000000000000000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.HandOverState(paths); err != nil {
		t.Fatal(err)
	}
	systemctl("restart", UnitName)
	systemctl("start", "--no-block", kubeletUnit)
	time.Sleep(3 * time.Second)
	if out, _ := exec.Command("systemctl", "is-active", kubeletUnit).Output(); strings.TrimSpace(string(out)) != "activating" {
		t.Errorf("%s is %q while the VM is too small, want activating", kubeletUnit, out)
	}
	// The agent going away does not keep kubelet down.
	systemctl("restart", UnitName)
	err := waitUntil(context.Background(), agent.SystemClock(), time.Minute, "kubelet's unit", func() (bool, error) {
		out, _ := exec.Command("systemctl", "is-active", kubeletUnit).Output()
		return strings.TrimSpace(string(out)) == "active", nil
	})
	if err != nil {
		t.Error(err)
	}
	said("kubelet starts anyway")
	if err := os.Remove(paths.FullTotal()); err != nil {
		t.Error(err)
	}
	systemctl("restart", UnitName)
}

func readFiles(t *testing.T, files ...string) []string {
	t.Helper()
	out := make([]string, len(files))
	for i, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out[i] = string(data)
	}
	return out
}

// ufwRules returns the agent's rules in `ufw show added`, if ufw is there.
func ufwRules(t *testing.T, p *linuxPlatform) [][]string {
	t.Helper()
	if ok, err := p.ufw.installed(); err != nil || !ok {
		return nil
	}
	out, err := p.ufw.run(context.Background(), p.ufw.path, "show", "added")
	if err != nil {
		t.Fatal(err)
	}
	rules, err := ownUFWRules(string(out))
	if err != nil {
		t.Fatal(err)
	}
	return rules
}

// checkUFWUntouched: the runner's ufw is inactive (the test never enables
// it, DESIGN §4.5), so enroll added no rule. The active path is covered
// by the unit tests of ufw_linux_test.go.
func checkUFWUntouched(t *testing.T, p *linuxPlatform, before [][]string) {
	t.Helper()
	active, err := p.ufw.active(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if active {
		t.Fatal("ufw is active on this machine; the round trip expects it inactive and never changes it")
	}
	if rules := ufwRules(t, p); len(rules) != len(before) {
		t.Errorf("enroll with ufw inactive added rules: %v (before: %v)", rules, before)
	}
	t.Log("ufw inactive: no firewall rule added")
}

// checkRemoved: no unit, no binary, no agent ufw rule.
func checkRemoved(t *testing.T, p *linuxPlatform, ufwBefore [][]string) {
	t.Helper()
	if state, _, err := p.ServiceState(); err != nil || state != NotInstalled {
		t.Errorf("service %s, %v; want not installed", state, err)
	}
	for _, f := range []string{UnitPath, LinuxBinaryPath, packagedDropIn, filepath.Join(systemUnits, kubeletUnit+".d")} {
		if _, err := os.Lstat(f); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: %v, want removed", f, err)
		}
	}
	if rules := ufwRules(t, p); len(rules) != 0 || len(ufwBefore) != 0 {
		t.Errorf("ufw rules of the agent: %v (before the test: %v)", rules, ufwBefore)
	}
}
