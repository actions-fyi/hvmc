//go:build linux

package svc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/actions-fyi/hvmc/internal/agent"
	"github.com/actions-fyi/hvmc/internal/agent/guest"
)

// fakeSystemd is systemd's D-Bus API for the platform's tests.
type fakeSystemd struct {
	props  map[string]any
	result string
	calls  []string
}

func (f *fakeSystemd) GetUnitPropertiesContext(_ context.Context, unit string) (map[string]any, error) {
	f.calls = append(f.calls, "properties "+unit)
	return f.props, nil
}

func (f *fakeSystemd) GetUnitTypePropertiesContext(_ context.Context, unit, unitType string) (map[string]any, error) {
	f.calls = append(f.calls, "properties "+unit+" "+unitType)
	return map[string]any{"MainPID": f.props["MainPID"]}, nil
}

func (f *fakeSystemd) StartUnitContext(_ context.Context, name, mode string, ch chan<- string) (int, error) {
	f.calls = append(f.calls, "start "+name+" "+mode)
	ch <- f.result
	return 1, nil
}

func (f *fakeSystemd) StopUnitContext(_ context.Context, name, mode string, ch chan<- string) (int, error) {
	f.calls = append(f.calls, "stop "+name+" "+mode)
	ch <- f.result
	return 1, nil
}

func (f *fakeSystemd) ResetFailedUnitContext(_ context.Context, name string) error {
	f.calls = append(f.calls, "reset-failed "+name)
	return nil
}

func (f *fakeSystemd) ReloadContext(context.Context) error {
	f.calls = append(f.calls, "reload")
	return nil
}

func (f *fakeSystemd) Close() {}

func newTestPlatform(t *testing.T, sd *fakeSystemd) *linuxPlatform {
	t.Helper()
	return &linuxPlatform{
		clk:  newTestClock(),
		dial: func(context.Context) (systemd, error) { return sd, nil },
		ufw:  ufw{path: filepath.Join(t.TempDir(), "no-ufw")},
		euid: func() int { return 0 }, units: t.TempDir(),
	}
}

func TestUnitState(t *testing.T) {
	for _, tc := range []struct {
		load, active string
		pid          uint32
		want         State
		wantPID      uint32
	}{
		{"not-found", "inactive", 0, NotInstalled, 0},
		{"loaded", "inactive", 0, Stopped, 0},
		{"loaded", "failed", 0, Stopped, 0},
		{"loaded", "activating", 41, StartPending, 41},
		{"loaded", "active", 42, Running, 42},
		{"loaded", "deactivating", 42, StopPending, 42},
		{"loaded", "maintenance", 0, Other, 0},
	} {
		sd := &fakeSystemd{props: map[string]any{"LoadState": tc.load, "ActiveState": tc.active, "MainPID": tc.pid}}
		state, pid, err := newTestPlatform(t, sd).ServiceState()
		if err != nil || state != tc.want || pid != tc.wantPID {
			t.Errorf("%s/%s: %s, %d, %v; want %s, %d", tc.load, tc.active, state, pid, err, tc.want, tc.wantPID)
		}
	}
}

func TestStartStopService(t *testing.T) {
	sd := &fakeSystemd{result: "done"}
	p := newTestPlatform(t, sd)
	if err := p.StartService(context.Background()); err != nil {
		t.Errorf("start: %v", err)
	}
	if err := p.StopService(context.Background()); err != nil {
		t.Errorf("stop: %v", err)
	}
	sd.result = "failed"
	if err := p.StartService(context.Background()); err == nil || !strings.Contains(err.Error(), "journalctl -u hvmc-agent") {
		t.Errorf("failed start job: %v", err)
	}
	want := []string{
		"reset-failed " + UnitName, "start " + UnitName + " replace", "stop " + UnitName + " replace",
		"reset-failed " + UnitName, "start " + UnitName + " replace",
	}
	if !slices.Equal(sd.calls, want) {
		t.Errorf("jobs: %q, want %q", sd.calls, want)
	}
}

// TestPackagedUnit: the unit the Debian package installs runs the
// packaged binary on the default paths with the platform's timings and the
// hardening of DESIGN §4.5, and stays inactive until enrolled.
func TestPackagedUnit(t *testing.T) {
	unit := readRepoFile(t, "packaging/deb/hvmc-agent.service")
	defaults := agent.DefaultPaths()
	seconds := func(d time.Duration) string { return fmt.Sprintf("%ds", int(d.Seconds())) }
	for _, line := range []string{
		"Description=" + DisplayName,
		"ConditionPathExists=" + defaults.Config,
		"Type=notify",
		"NotifyAccess=main",
		"ExecStart=" + LinuxBinaryPath + " agent run",
		"WatchdogSec=" + seconds(WatchdogTimeout),
		"Restart=on-failure",
		"RestartSec=" + seconds(RestartDelay),
		"TimeoutStopSec=" + seconds(StopTimeout),
		"DynamicUser=yes",
		"ConfigurationDirectory=" + filepath.Base(filepath.Dir(defaults.Config)),
		"StateDirectory=" + strings.TrimPrefix(defaults.State, "/var/lib/"),
		"StateDirectoryMode=0700",
		"RuntimeDirectory=" + filepath.Base(filepath.Dir(guest.SocketPath)),
		"RuntimeDirectoryMode=0700",
		"CapabilityBoundingSet=",
		"NoNewPrivileges=yes",
		"ProtectSystem=strict",
		"ProtectHome=yes",
		"PrivateTmp=yes",
		"PrivateDevices=yes",
		"RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX",
		"SystemCallFilter=@system-service",
		"MemoryDenyWriteExecute=yes",
		"WantedBy=multi-user.target",
	} {
		if !slices.Contains(strings.Split(unit, "\n"), line) {
			t.Errorf("unit lacks %q", line)
		}
	}
	nfpm := readRepoFile(t, "packaging/nfpm.yaml")
	for _, dst := range []string{LinuxBinaryPath, UnitPath, packagedDropIn} {
		if !strings.Contains(nfpm, "dst: "+dst+"\n") {
			t.Errorf("the package does not install %s", dst)
		}
	}
}

// TestKubeletDropIn: the drop-in runs the installed binary after the agent, a
// failure never stops kubelet, and unenroll removes only what enroll wrote.
func TestKubeletDropIn(t *testing.T) {
	sd := &fakeSystemd{}
	p := newTestPlatform(t, sd)
	ctx := t.Context()
	if err := p.ReleaseKubelet(ctx); err != nil || len(sd.calls) != 0 {
		t.Errorf("release without a drop-in: %v, %v", err, sd.calls)
	}
	for _, unit := range []string{"k3s-agent.service", "kubelet.service"} {
		if err := p.HoldKubelet(ctx, unit); err != nil {
			t.Fatal(err)
		}
	}
	own := filepath.Join(p.units, "kubelet.service.d", "override.conf")
	if err := os.WriteFile(own, []byte("[Service]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(p.units, "k3s-agent.service.d", kubeletDropIn))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"After=" + UnitName, "ExecStartPre=-" + LinuxBinaryPath + " agent wait-ceiling"} {
		if !slices.Contains(strings.Split(string(data), "\n"), line) {
			t.Errorf("drop-in lacks %q", line)
		}
	}
	if err := p.ReleaseKubelet(ctx); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(p.units, "*", "*")); !slices.Equal(left, []string{own}) {
		t.Errorf("left after unenroll: %v", left)
	}
	if _, err := os.Stat(filepath.Join(p.units, "k3s-agent.service.d")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("empty directory kept: %v", err)
	}
	if !slices.Equal(sd.calls, []string{"reload", "reload", "reload"}) {
		t.Errorf("systemd calls: %v", sd.calls)
	}
}

// TestReleaseKubeletKeepsForeignFile: a drop-in hvmc did not write stays.
func TestReleaseKubeletKeepsForeignFile(t *testing.T) {
	p := newTestPlatform(t, &fakeSystemd{})
	foreign := filepath.Join(p.units, "kubelet.service.d", kubeletDropIn)
	if err := os.MkdirAll(filepath.Dir(foreign), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(foreign, []byte("[Service]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.ReleaseKubelet(t.Context()); err == nil || !strings.Contains(err.Error(), "hvmc did not write it") {
		t.Errorf("a foreign file: %v", err)
	}
}

// readRepoFile reads a file by its path from the repository's root.
func readRepoFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", filepath.FromSlash(path)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestLinuxPrerequisites(t *testing.T) {
	p := newTestPlatform(t, &fakeSystemd{})
	if err := p.CheckPrivileges(); err != nil {
		t.Errorf("root: %v", err)
	}
	p.euid = func() int { return 1000 }
	if err := p.CheckPrivileges(); err == nil || !strings.Contains(err.Error(), "sudo") {
		t.Errorf("not root: %v", err)
	}
	if _, err := p.FindPwsh(); err == nil {
		t.Error("the host role is not refused on Linux")
	}
}

// TestEnrollRefusesHostOnLinux: the host role is refused before anything
// changes, with the reason.
func TestEnrollRefusesHostOnLinux(t *testing.T) {
	e := newEnrollEnv(t, http.StatusOK)
	sd := &fakeSystemd{props: map[string]any{"LoadState": "loaded", "ActiveState": "inactive"}}
	p := newTestPlatform(t, sd)
	err := Enroll(testCtx(t), p, e.options(agent.RoleHost, "y\n"))
	if err == nil || !strings.Contains(err.Error(), "Windows Hyper-V host only") {
		t.Fatalf("Enroll --role host: %v", err)
	}
	for _, c := range sd.calls {
		if !strings.HasPrefix(c, "properties ") {
			t.Errorf("changed the unit: %q", sd.calls)
		}
	}
	if e.enroll.used.Load() != 0 {
		t.Errorf("enrolled %d times", e.enroll.used.Load())
	}
	if _, err := os.Stat(e.paths.Config); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("agent.yaml written: %v", err)
	}
}

// TestHandOver: files root writes into a state directory systemd already
// gave the dynamic user become the user's; a directory root still owns is
// left to systemd's first start.
func TestHandOver(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("chown needs root; the systemd round trip covers it in CI")
	}
	paths, private := dynamicUserState(t, false)
	const uid, gid = 61234, 61234
	if err := os.Chown(private, uid, gid); err != nil {
		t.Fatal(err)
	}
	if err := handOver(paths.State); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{private, filepath.Join(private, "ca.crt"), filepath.Join(private, "serving.pem")} {
		if got := owner(t, f); got != uid {
			t.Errorf("%s owned by %d, want %d", f, got, uid)
		}
	}
	if got := owner(t, paths.State); got != 0 {
		t.Errorf("the link itself was chowned to %d", got)
	}

	rootOwned := t.TempDir()
	f := filepath.Join(rootOwned, "serving.pem")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := handOver(rootOwned); err != nil || owner(t, f) != 0 {
		t.Errorf("root-owned directory: %v, file owner %d", err, owner(t, f))
	}
}

func owner(t *testing.T, path string) uint32 {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t).Uid
}

// TestRemoveStateDynamicUser: with DynamicUser=yes systemd moves the state
// to private/hvmc and links the public path to it; --remove-state removes
// both, and keeps them when other files are there.
func TestRemoveStateDynamicUser(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		paths, private := dynamicUserState(t, foreign)
		err := removeState(paths)
		_, linkErr := os.Lstat(paths.State)
		_, dirErr := os.Stat(private)
		switch {
		case foreign && (err == nil || linkErr != nil || dirErr != nil):
			t.Errorf("foreign file: %v; link %v, dir %v; want both kept and reported", err, linkErr, dirErr)
		case !foreign && (err != nil || !errors.Is(linkErr, os.ErrNotExist) || !errors.Is(dirErr, os.ErrNotExist)):
			t.Errorf("removeState: %v; link %v, dir %v; want both removed", err, linkErr, dirErr)
		}
	}
}

// dynamicUserState lays out state the way DynamicUser= does: the files in
// private/hvmc and hvmc a relative link to it; foreign adds a file hvmc did
// not write.
func dynamicUserState(t *testing.T, foreign bool) (agent.Paths, string) {
	t.Helper()
	root := t.TempDir()
	private := filepath.Join(root, "private", "hvmc")
	if err := os.MkdirAll(private, 0o700); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, "hvmc")
	if err := os.Symlink(filepath.Join("private", "hvmc"), state); err != nil {
		t.Fatal(err)
	}
	files := []string{"ca.crt", "serving.pem"}
	if foreign {
		files = append(files, "notes.txt")
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(private, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return agent.Paths{Config: filepath.Join(root, "etc", "agent.yaml"), State: state}, private
}
