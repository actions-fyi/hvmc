//go:build windows && servicetest

package svc

// The service round trip on a real machine (DESIGN §4.5): install the hvmc
// MSI, enroll the host agent, upgrade the MSI and uninstall it, against an
// in-process enrollment endpoint. It changes the machine (Program Files,
// ProgramData, the service, Hyper-V Administrators, the firewall, the
// Event Log), so it is built only with the servicetest tag, which the
// Windows CI job sets in its own step; it needs an elevated administrator
// on a machine without hvmc and fails, rather than skips, elsewhere.
//
// HVMC_SERVICETEST_MSI and HVMC_SERVICETEST_MSI_UPGRADE are two builds of
// the MSI from packaging/msi, the second with a higher version.
//
// Where vmms runs, the agent runs as installed, on the machine's Hyper-V.
// Where it cannot run, the start fails on the vmms dependency; the test
// asserts that, then clears the dependency and points the worker at the
// mock Hyper-V module of internal/agent/host/testdata through the
// service's Environment value (the SCM's per-service environment, set by
// the test only) and starts it.

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/actions-fyi/hvmc/internal/agent"
	"github.com/actions-fyi/hvmc/internal/fileacl"
)

func TestServiceRoundTrip(t *testing.T) {
	requireCleanMachine(t)
	msi, upgrade := os.Getenv("HVMC_SERVICETEST_MSI"), os.Getenv("HVMC_SERVICETEST_MSI_UPGRADE")
	if msi == "" || upgrade == "" {
		t.Fatal("set HVMC_SERVICETEST_MSI and HVMC_SERVICETEST_MSI_UPGRADE to two builds of packaging/msi")
	}
	paths := agent.DefaultPaths()
	p, err := NewPlatform(agent.SystemClock())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, m := range []string{upgrade, msi} {
			_ = exec.Command("msiexec", "/x", m, "/qn", "/norestart").Run()
		}
		if err := Unenroll(context.Background(), p, UnenrollOptions{Paths: paths, Out: testWriter{t}}); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	ctx := context.Background()
	r := &roundTrip{t: t, p: p, vmms: vmmsRuns(t)}

	// The MSI registers the service, which stops cleanly while the machine
	// is not enrolled.
	msiexec(t, "/i", msi)
	checkPackaged(t)
	checkStoppedCleanly(t)

	// The running service checks its certificate against the real time.
	ep := newEnrollEndpoint(t, agent.SystemClock(), 9443, 9090)
	r.enroll(EnrollOptions{
		Role: agent.RoleHost, Agent: "hyperv-1", Enroll: ep.URL, Token: testToken, CASHA256: ep.Fingerprint,
		RootCAs: ep.CA.Pool(), Paths: paths, Defaults: paths, Clock: agent.SystemClock(),
		In: strings.NewReader("y\n"), Out: testWriter{t},
	})
	checkEnrolled(t, paths)
	pid := checkProcess(t, p)

	// Recovery restarts a killed agent.
	killProcess(t, pid)
	pid = waitRestart(t, p, pid)
	t.Logf("restarted after the kill as pid %d", pid)

	// A major upgrade replaces the binary and the service and keeps the
	// enrollment, the keys, the policy and the machine setup.
	before := readFiles(t, paths.Config, paths.Serving(), paths.CA())
	msiexec(t, "/i", upgrade)
	checkPackaged(t)
	r.afterUpgrade(paths)
	if after := readFiles(t, paths.Config, paths.Serving(), paths.CA()); !slices.Equal(before, after) {
		t.Error("the upgrade changed agent.yaml, the serving pair or the CA")
	}
	if n := ep.used.Load(); n != 1 {
		t.Errorf("%d enrollments, want 1", n)
	}
	checkEnrolled(t, paths)
	if next := checkProcess(t, p); next == pid {
		t.Errorf("the upgrade did not restart the agent (pid %d)", pid)
	}
	var status strings.Builder
	if err := Status(ctx, p, StatusOptions{Paths: paths, Out: &status}); err != nil {
		t.Errorf("status: %v\n%s", err, status.String())
	}
	t.Logf("status:\n%s", status.String())

	// Uninstalling the MSI removes the service, the binary, the Event Log
	// source and (through unenroll --keep-state) the machine setup, and
	// keeps the state.
	msiexec(t, "/x", upgrade)
	checkRemoved(t, p)
	if _, err := os.Stat(paths.Serving()); err != nil {
		t.Errorf("state not kept: %v", err)
	}
	// Unenroll removes the state too, without the service.
	if err := Unenroll(ctx, p, UnenrollOptions{Paths: paths, Out: testWriter{t}}); err != nil {
		t.Fatalf("unenroll: %v", err)
	}
	checkRemoved(t, p)
	if _, err := os.Stat(paths.State); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s: %v, want removed", paths.State, err)
	}
}

// msiexec runs msiexec quietly with a verbose log, which it prints when
// msiexec fails.
func msiexec(t *testing.T, op, msi string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "msiexec.log")
	out, err := exec.Command("msiexec", op, msi, "/qn", "/norestart", "/l*v", log).CombinedOutput()
	if err != nil {
		data, _ := os.ReadFile(log)
		t.Fatalf("msiexec %s %s: %v\n%s\n%s", op, msi, err, out, utf16Log(data))
	}
}

// utf16Log decodes msiexec's log, which is UTF-16LE.
func utf16Log(b []byte) string {
	if len(b) < 2 {
		return string(b)
	}
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		u = append(u, uint16(b[i])|uint16(b[i+1])<<8)
	}
	return windows.UTF16ToString(u)
}

// checkStoppedCleanly waits until the freshly installed service, which
// finds no agent.yaml, has stopped with exit code 0, and checks that
// recovery does not restart it (the first restart would follow after 5 s).
func checkStoppedCleanly(t *testing.T) {
	t.Helper()
	query := func() (svc.Status, error) {
		var q svc.Status
		err := withService(func(_ *mgr.Mgr, s *mgr.Service) error {
			if s == nil {
				return errors.New("not installed")
			}
			var err error
			q, err = s.Query()
			return err
		})
		return q, err
	}
	err := waitUntil(context.Background(), agent.SystemClock(), time.Minute, "the unenrolled service to stop", func() (bool, error) {
		q, err := query()
		return err == nil && q.State == svc.Stopped, err
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Second)
	q, err := query()
	if err != nil || q.State != svc.Stopped || q.Win32ExitCode != 0 || q.ServiceSpecificExitCode != 0 {
		t.Errorf("unenrolled service: %+v, %v; want stopped with exit code 0", q, err)
	}
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(b []byte) (int, error) {
	w.t.Helper()
	w.t.Log(strings.TrimRight(string(b), "\n"))
	return len(b), nil
}

// requireCleanMachine fails unless the test runs elevated on a machine
// without hvmc, so it never touches a real installation.
func requireCleanMachine(t *testing.T) {
	t.Helper()
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Fatal("the service round trip needs an elevated administrator (go test -tags servicetest from an elevated prompt)")
	}
	p := &winPlatform{clk: agent.SystemClock()}
	if state, _, err := p.ServiceState(); err != nil || state != NotInstalled {
		t.Fatalf("service %s: %s, %v; the round trip needs a machine without hvmc", ServiceName, state, err)
	}
	for _, dir := range []string{filepath.Dir(p.BinaryPath()), agent.DefaultPaths().State} {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s exists (%v); the round trip needs a machine without hvmc", dir, err)
		}
	}
}

// stageMock copies the mock Hyper-V module and the host fixture to a
// directory the service account can read (once), and points the service at
// them through its Environment value (test only).
func stageMock(t *testing.T, copyFiles bool) {
	t.Helper()
	dir := filepath.Join(os.Getenv("ProgramData"), "hvmc-servicetest")
	if copyFiles {
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		copyMock(t, dir)
	}
	setServiceEnvironment(t, dir)
}

// copyMock copies the mock and the fixture into dir, readable by the
// service account.
func copyMock(t *testing.T, dir string) {
	t.Helper()
	src := filepath.Join("..", "host", "testdata")
	for from, to := range map[string]string{
		filepath.Join(src, "mock", "Hyper-V", "Hyper-V.psm1"): filepath.Join(dir, "mock", "Hyper-V", "Hyper-V.psm1"),
		filepath.Join(src, "hyperv", "host.json"):             filepath.Join(dir, "fixture", "host.json"),
		filepath.Join(src, "hyperv", "errors.json"):           filepath.Join(dir, "fixture", "errors.json"),
	} {
		data, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	setDACL(t, dir, "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;"+fileacl.ServiceSID(ServiceName)+")")
}

func setServiceEnvironment(t *testing.T, dir string) {
	t.Helper()
	// SCM keeps a service's environment in the REG_MULTI_SZ value
	// Environment of its registry key and applies it at the next start;
	// neither the Win32 service API nor x/sys/windows/svc/mgr has a setter
	// for it, so the test writes the value directly. Only this test does.
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\`+ServiceName, registry.SET_VALUE)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = k.Close() }()
	if err := k.SetStringsValue("Environment", []string{
		"PSModulePath=" + filepath.Join(dir, "mock"),
		"HVMC_HYPERV_FIXTURE=" + filepath.Join(dir, "fixture", "host.json"),
	}); err != nil {
		t.Fatal(err)
	}
}

func setDACL(t *testing.T, path, sddl string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
}

// roundTrip enrolls the host agent the way the machine allows.
type roundTrip struct {
	t      *testing.T
	p      Platform
	vmms   bool // vmms runs here
	staged bool
}

// enroll runs Enroll. Where vmms cannot run, the service's start must fail
// with the vmms dependency; the fallback then runs the agent on the mock.
func (r *roundTrip) enroll(o EnrollOptions) {
	t := r.t
	t.Helper()
	err := Enroll(context.Background(), r.p, o)
	if r.vmms {
		if err != nil {
			t.Fatalf("enroll: %v", err)
		}
		return
	}
	if !errors.Is(err, windows.ERROR_SERVICE_DEPENDENCY_FAIL) {
		t.Fatalf("enroll without a running vmms: %v, want the dependency failure", err)
	}
	t.Logf("fallback: the start failed on the vmms dependency as expected (%v); clearing it and using the mock", err)
	r.startOnMock(o.Paths)
}

// afterUpgrade waits until the service the upgrade started serves; the
// fallback first runs it on the mock again, because the upgrade
// registered the service anew.
func (r *roundTrip) afterUpgrade(paths agent.Paths) {
	r.t.Helper()
	if !r.vmms {
		r.startOnMock(paths)
		return
	}
	r.waitReady(paths)
}

// startOnMock clears the vmms dependency, points the service at the mock
// Hyper-V module and starts it.
func (r *roundTrip) startOnMock(paths agent.Paths) {
	t := r.t
	t.Helper()
	ctx := context.Background()
	if err := r.p.StopService(ctx); err != nil {
		t.Fatal(err)
	}
	err := withService(func(_ *mgr.Mgr, s *mgr.Service) error { return setDependencies(s.Handle, nil) })
	if err != nil {
		t.Fatal(err)
	}
	stageMock(t, !r.staged)
	r.staged = true
	if err := r.p.StartService(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	r.waitReady(paths)
}

func (r *roundTrip) waitReady(paths agent.Paths) {
	t := r.t
	t.Helper()
	cfg, err := agent.LoadConfig(paths.Config)
	if err != nil {
		t.Fatal(err)
	}
	o := EnrollOptions{Clock: agent.SystemClock(), HTTP: &http.Client{Timeout: 5 * time.Second}, ReadyTimeout: DefaultReadyTimeout}
	if err := waitReady(context.Background(), r.p, o, cfg, &printer{w: testWriter{t}}); err != nil {
		t.Fatalf("ready: %v", err)
	}
}

// vmmsRuns reports whether vmms runs, starting it if needed.
func vmmsRuns(t *testing.T) bool {
	t.Helper()
	m, err := mgr.Connect()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Disconnect() }()
	v, err := m.OpenService(VMMS)
	if err != nil {
		t.Fatalf("open vmms: %v", err)
	}
	defer func() { _ = v.Close() }()
	q, err := v.Query()
	if err == nil && q.State != svc.Running {
		if err = v.Start(); err == nil {
			err = waitUntil(context.Background(), agent.SystemClock(), time.Minute, "vmms", func() (bool, error) {
				q, err := v.Query()
				return err == nil && q.State == svc.Running, err
			})
		}
	}
	if err != nil {
		t.Logf("vmms does not run on this machine: %v", err)
		return false
	}
	t.Log("vmms runs; the agent runs on this machine's Hyper-V")
	return true
}

// checkPackaged checks what the MSI installed: the binary, the service's
// configuration and the Event Log source.
func checkPackaged(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(binaryPath()); err != nil {
		t.Errorf("binary: %v", err)
	}
	checkServiceConfig(t)
	if ok, err := eventSourceExists(); err != nil || !ok {
		t.Errorf("Event Log source %s: %v, %v", agent.EventSource, ok, err)
	}
}

// checkEnrolled checks what enroll set up: the ACLs, the group and the
// firewall rules.
func checkEnrolled(t *testing.T, paths agent.Paths) {
	t.Helper()
	sid := fileacl.ServiceSID(ServiceName)
	for path, want := range map[string]string{
		paths.State:  "(A;OICI;0x1301bf;;;" + sid + ")",
		paths.Config: "(A;;FR;;;" + sid + ")",
	} {
		sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		if s := sd.String(); !strings.HasPrefix(s, "D:P") || !strings.Contains(s, want) || strings.Contains(s, ";;;BU)") {
			t.Errorf("%s: DACL %s, want protected with %s", path, s, want)
		}
	}
	if !slices.Contains(hyperVAdminMembers(t), sid) {
		t.Errorf("%s is not a member of %s", ServiceAccount, HyperVAdminsSID)
	}
	rules := firewallRulesOnMachine(t)
	want := []string{
		"hvmc-agent-grpc 9443 " + binaryPath() + " hvmc-agent Any",
		"hvmc-agent-health 9090 " + binaryPath() + " hvmc-agent Any",
	}
	if !slices.Equal(rules, want) {
		t.Errorf("firewall rules\n got %q\nwant %q", rules, want)
	}
}

func binaryPath() string { return (&winPlatform{}).BinaryPath() }

// eventSourceExists reports whether the Event Log source is registered.
func eventSourceExists() (bool, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SYSTEM\CurrentControlSet\Services\EventLog\Application\`+agent.EventSource, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_ = k.Close()
	return true, nil
}

func checkServiceConfig(t *testing.T) {
	t.Helper()
	err := withService(func(_ *mgr.Mgr, s *mgr.Service) error {
		if s == nil {
			return errors.New("not installed")
		}
		c, err := s.Config()
		if err != nil {
			return err
		}
		hyperV, err := serviceExists(VMMS)
		if err != nil {
			return err
		}
		var deps []string
		if hyperV {
			deps = []string{VMMS}
		}
		if c.ServiceStartName != ServiceAccount || c.StartType != mgr.StartAutomatic || !c.DelayedAutoStart ||
			!slices.Equal(c.Dependencies, deps) || c.SidType != windows.SERVICE_SID_TYPE_UNRESTRICTED ||
			c.DisplayName != DisplayName || c.BinaryPathName != `"`+binaryPath()+`" agent run` {
			t.Errorf("service config %+v", c)
		}
		if got := preshutdownTimeout(t, s.Handle); got != 30*time.Second {
			t.Errorf("preshutdown timeout %s, want 30s", got)
		}
		return checkRecovery(t, s)
	})
	if err != nil {
		t.Fatalf("service %s: %v", ServiceName, err)
	}
}

func checkRecovery(t *testing.T, s *mgr.Service) error {
	t.Helper()
	actions, err := s.RecoveryActions()
	if err != nil {
		return err
	}
	var delays []time.Duration
	for _, a := range actions {
		if a.Type != mgr.ServiceRestart {
			t.Errorf("recovery action %+v", a)
		}
		delays = append(delays, a.Delay)
	}
	reset, err := s.ResetPeriod()
	if err != nil {
		return err
	}
	nonCrash, err := s.RecoveryActionsOnNonCrashFailures()
	if err != nil {
		return err
	}
	if !slices.Equal(delays, RecoveryDelays) || reset != 86400 || !nonCrash {
		t.Errorf("recovery %v, reset %d s, on stops with errors %v", delays, reset, nonCrash)
	}
	return nil
}

func preshutdownTimeout(t *testing.T, h windows.Handle) time.Duration {
	t.Helper()
	var info preshutdownInfo
	var needed uint32
	if err := windows.QueryServiceConfig2(h, windows.SERVICE_CONFIG_PRESHUTDOWN_INFO,
		(*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), &needed); err != nil {
		t.Fatalf("query preshutdown timeout: %v", err)
	}
	return time.Duration(info.timeoutMillis) * time.Millisecond
}

// checkProcess checks that the running agent is the virtual account, with
// Hyper-V Administrators in its token, and returns its PID.
func checkProcess(t *testing.T, p Platform) uint32 {
	t.Helper()
	state, pid, err := p.ServiceState()
	if err != nil || state != Running || pid == 0 {
		t.Fatalf("service %s, pid %d, %v", state, pid, err)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var tok windows.Token
	if err := windows.OpenProcessToken(h, windows.TOKEN_QUERY, &tok); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tok.Close() }()
	user, err := tok.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	if got := user.User.Sid.String(); got != fileacl.ServiceSID(ServiceName) {
		t.Errorf("the agent runs as %s, want %s (%s)", got, ServiceAccount, fileacl.ServiceSID(ServiceName))
	}
	groups, err := tok.GetTokenGroups()
	if err != nil {
		t.Fatal(err)
	}
	var member bool
	for _, g := range groups.AllGroups() {
		member = member || g.Sid.String() == HyperVAdminsSID
	}
	if !member {
		t.Errorf("the agent's token lacks %s (Hyper-V Administrators)", HyperVAdminsSID)
	}
	return pid
}

func killProcess(t *testing.T, pid uint32) {
	t.Helper()
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	if err := windows.TerminateProcess(h, 1); err != nil {
		t.Fatal(err)
	}
}

// waitRestart waits until SCM recovery has the service running in a new
// process (the first restart is after 5 s).
func waitRestart(t *testing.T, p Platform, old uint32) uint32 {
	t.Helper()
	var pid uint32
	err := waitUntil(context.Background(), agent.SystemClock(), 2*time.Minute, "the recovery restart", func() (bool, error) {
		state, cur, err := p.ServiceState()
		pid = cur
		return state == Running && cur != 0 && cur != old, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

// checkRemoved checks that the MSI's uninstall left nothing behind but the
// state.
func checkRemoved(t *testing.T, p Platform) {
	t.Helper()
	if state, _, err := p.ServiceState(); err != nil || state != NotInstalled {
		t.Errorf("service %s, %v", state, err)
	}
	if slices.Contains(hyperVAdminMembers(t), fileacl.ServiceSID(ServiceName)) {
		t.Errorf("%s is still in Hyper-V Administrators", ServiceAccount)
	}
	if rules := firewallRulesOnMachine(t); len(rules) != 0 {
		t.Errorf("firewall rules left: %q", rules)
	}
	if ok, err := eventSourceExists(); err != nil || ok {
		t.Errorf("Event Log source left: %v, %v", ok, err)
	}
	if _, err := os.Stat(filepath.Dir(binaryPath())); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s: %v, want removed", filepath.Dir(binaryPath()), err)
	}
}

func readFiles(t *testing.T, paths ...string) []string {
	t.Helper()
	var out []string
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	return out
}

var (
	procNetLocalGroupGetMembers = netapi32.NewProc("NetLocalGroupGetMembers")
	procNetAPIBufferFree        = netapi32.NewProc("NetApiBufferFree")
)

// hyperVAdminMembers returns the SIDs of the group's members.
func hyperVAdminMembers(t *testing.T) []string {
	t.Helper()
	group, err := hyperVAdminsName()
	if err != nil {
		t.Fatalf("Hyper-V Administrators: %v", err)
	}
	g, _ := windows.UTF16PtrFromString(group)
	var (
		buf          *localGroupMembersInfo0
		read, total  uint32
		resumeHandle uintptr
	)
	r, _, _ := procNetLocalGroupGetMembers.Call(0, uintptr(unsafe.Pointer(g)), 0, uintptr(unsafe.Pointer(&buf)),
		uintptr(0xFFFFFFFF), uintptr(unsafe.Pointer(&read)), uintptr(unsafe.Pointer(&total)), uintptr(unsafe.Pointer(&resumeHandle)))
	if r != 0 {
		t.Fatalf("NetLocalGroupGetMembers: %v", windows.Errno(r))
	}
	defer func() { _, _, _ = procNetAPIBufferFree.Call(uintptr(unsafe.Pointer(buf))) }()
	var sids []string
	for _, m := range unsafe.Slice(buf, read) {
		sids = append(sids, m.sid.String())
	}
	return sids
}

// listRulesScript prints the agent's rules: name, port, program, service
// and remote addresses.
const listRulesScript = `Get-NetFirewallRule -Group hvmc-agent -ErrorAction SilentlyContinue | Sort-Object Name | ForEach-Object {
  $port = ($_ | Get-NetFirewallPortFilter).LocalPort
  $prog = ($_ | Get-NetFirewallApplicationFilter).Program
  $svc = ($_ | Get-NetFirewallServiceFilter).Service
  $addr = (($_ | Get-NetFirewallAddressFilter).RemoteAddress) -join ','
  "$($_.Name) $port $prog $svc $addr"
}
exit 0`

func firewallRulesOnMachine(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command(windowsPowerShell(), "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", listRulesScript).CombinedOutput()
	if err != nil {
		t.Fatalf("list firewall rules: %v\n%s", err, out)
	}
	var rules []string
	for l := range strings.SplitSeq(string(bytes.TrimSpace(out)), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			rules = append(rules, l)
		}
	}
	return rules
}
