package svc

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/actions-fyi/hvmc/internal/agent"
	"github.com/actions-fyi/hvmc/internal/agent/host"
)

// enrollEnv is an enrollment endpoint, a /readyz server whose port the
// endpoint hands out as the health port, and the options of a first
// enrollment into a temporary directory.
type enrollEnv struct {
	t      *testing.T
	enroll *enrollEndpoint
	readyz *readyzServer
	paths  agent.Paths
	out    *strings.Builder
}

func newEnrollEnv(t *testing.T, readyStatus int) *enrollEnv {
	t.Helper()
	readyz := newReadyzServer(t, readyStatus)
	dir := t.TempDir()
	return &enrollEnv{
		t: t, enroll: newEnrollEndpoint(t, caClock{}, readyz.port), readyz: readyz,
		paths: agent.Paths{Config: filepath.Join(dir, "etc", "agent.yaml"), State: filepath.Join(dir, "state")},
		out:   &strings.Builder{},
	}
}

func (e *enrollEnv) options(role agent.Role, answer string) EnrollOptions {
	return EnrollOptions{
		Role: role, Agent: "hyperv-1", Enroll: e.enroll.URL, Token: testToken, CASHA256: e.enroll.Fingerprint,
		RootCAs: e.enroll.CA.Pool(), Paths: e.paths, Defaults: e.paths, Clock: newTestClock(),
		In: strings.NewReader(answer), Out: e.out,
	}
}

// again is the options of `hvmc agent enroll` without the enrollment flags.
func (e *enrollEnv) again(answer string) EnrollOptions {
	o := e.options("", answer)
	o.Agent, o.Enroll, o.Token, o.CASHA256 = "", "", "", ""
	return o
}

func (e *enrollEnv) policyStore() *agent.PolicyStore {
	s := agent.OpenPolicyStore(e.paths, slog.New(slog.DiscardHandler))
	if err := s.Check(context.Background()); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func checkCalls(t *testing.T, p *fakePlatform, want ...string) {
	t.Helper()
	if diff := cmp.Diff(want, p.recorded()); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}
}

func TestEnrollHost(t *testing.T) {
	e := newEnrollEnv(t, http.StatusOK)
	p := newFakePlatform()
	if err := Enroll(testCtx(t), p, e.options(agent.RoleHost, "y\n")); err != nil {
		t.Fatalf("Enroll: %v\n%s", err, e.out)
	}
	checkCalls(t, p, "HandOverState", "AddHyperVAdmin", "SetFirewallRules", "StartService")
	wantRules := []FirewallRule{
		{Name: "hvmc-agent-grpc", DisplayName: "hvmc agent (gRPC, mTLS)", Port: 9443},
		{Name: "hvmc-agent-health", DisplayName: "hvmc agent (health and metrics)", Port: e.readyz.port},
	}
	if diff := cmp.Diff(wantRules, p.rules); diff != "" {
		t.Errorf("firewall rules (-want +got):\n%s", diff)
	}
	store := e.policyStore()
	if _, pending := store.Pending(); pending || store.ActiveDigest() != testPolicy().Digest() {
		t.Errorf("active policy %s (pending %v), want %s", store.ActiveDigest(), pending, testPolicy().Digest())
	}
	for _, s := range []string{
		`Enrolled agent "hyperv-1" (role host).`, "windows-node-1", "Activate this policy", "Activated policy",
		"Hyper-V Administrators (S-1-5-32-578)", "The agent is ready", "[+] worker",
	} {
		if !strings.Contains(e.out.String(), s) {
			t.Errorf("output lacks %q:\n%s", s, e.out)
		}
	}
}

func TestEnrollGuest(t *testing.T) {
	e := newEnrollEnv(t, http.StatusOK)
	p := newFakePlatform()
	p.pwshErr = host.ErrNoPwsh // not needed by a guest
	if err := Enroll(testCtx(t), p, e.options(agent.RoleGuest, "")); err != nil {
		t.Fatalf("Enroll: %v\n%s", err, e.out)
	}
	checkCalls(t, p, "HandOverState", "SetFirewallRules", "StartService")
	if _, err := os.Stat(e.paths.PendingPolicy()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("guest pending policy: %v", err)
	}
}

// TestEnrollAgain: without the enrollment flags, enroll keeps the
// enrollment (the token is single-use), stops the running service and sets
// the machine up again.
func TestEnrollAgain(t *testing.T) {
	e := newEnrollEnv(t, http.StatusOK)
	p := newFakePlatform()
	if err := Enroll(testCtx(t), p, e.options(agent.RoleHost, "y\n")); err != nil {
		t.Fatal(err)
	}
	serving, err := os.ReadFile(e.paths.Serving())
	if err != nil {
		t.Fatal(err)
	}
	p.reset()
	e.out.Reset()
	if err := Enroll(testCtx(t), p, e.again("")); err != nil {
		t.Fatalf("again: %v\n%s", err, e.out)
	}
	checkCalls(t, p, "StopService", "HandOverState", "AddHyperVAdmin", "SetFirewallRules", "StartService")
	if after, _ := os.ReadFile(e.paths.Serving()); string(after) != string(serving) {
		t.Error("enrolling again without flags replaced the serving pair")
	}
	if e.enroll.used.Load() != 1 || !strings.Contains(e.out.String(), "keeping the configuration, keys and state") {
		t.Errorf("enrollments %d, output:\n%s", e.enroll.used.Load(), e.out)
	}
	if e.policyStore().ActiveDigest() != testPolicy().Digest() {
		t.Error("enrolling again changed the active policy")
	}
}

func TestEnrollPolicyDeclined(t *testing.T) {
	for _, answer := range []string{"n\n", "", "maybe\n"} {
		e := newEnrollEnv(t, http.StatusOK)
		p := newFakePlatform()
		err := Enroll(testCtx(t), p, e.options(agent.RoleHost, answer))
		if !errors.Is(err, ErrPolicyDeclined) || !strings.Contains(err.Error(), "hvmc agent enroll") {
			t.Fatalf("answer %q: %v, want ErrPolicyDeclined", answer, err)
		}
		// The enrollment's files only: no group, firewall or start.
		if diff := cmp.Diff([]string{"HandOverState"}, p.recorded()); diff != "" {
			t.Errorf("answer %q: calls (-want +got):\n%s", answer, diff)
		}
		store := e.policyStore()
		if _, pending := store.Pending(); !pending || len(store.Active().VMs) != 0 {
			t.Errorf("answer %q: policy activated (pending %v, active %v)", answer, pending, store.Active())
		}
	}
}

// TestEnrollAgainAfterDecline: enrolling again without flags asks again.
func TestEnrollAgainAfterDecline(t *testing.T) {
	e := newEnrollEnv(t, http.StatusOK)
	p := newFakePlatform()
	if err := Enroll(testCtx(t), p, e.options(agent.RoleHost, "no\n")); !errors.Is(err, ErrPolicyDeclined) {
		t.Fatal(err)
	}
	if err := Enroll(testCtx(t), p, e.again("yes\n")); err != nil {
		t.Fatalf("again: %v\n%s", err, e.out)
	}
	if e.policyStore().ActiveDigest() != testPolicy().Digest() || e.enroll.used.Load() != 1 {
		t.Errorf("policy %s, enrollments %d", e.policyStore().ActiveDigest(), e.enroll.used.Load())
	}
}

// TestEnrollRefusesBeforeChanges: a missing prerequisite or privilege
// changes nothing, not even the state directory.
func TestEnrollRefusesBeforeChanges(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*fakePlatform)
		want  error
	}{
		{"no pwsh", func(p *fakePlatform) { p.pwshErr = host.ErrNoPwsh }, host.ErrNoPwsh},
		{"not elevated", func(p *fakePlatform) { p.privErr = errors.New("run as Administrator") }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnrollEnv(t, http.StatusOK)
			p := newFakePlatform()
			p.setState(Running)
			tc.setup(p)
			err := Enroll(testCtx(t), p, e.options(agent.RoleHost, "y\n"))
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("Enroll: %v, want %v", err, tc.want)
			}
			if _, err := os.Stat(e.paths.State); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("state directory: %v, want none", err)
			}
			if n := e.enroll.used.Load(); n != 0 || len(p.recorded()) != 0 {
				t.Errorf("enrollments %d, calls %v", n, p.recorded())
			}
		})
	}
}

func TestEnrollUsage(t *testing.T) {
	e := newEnrollEnv(t, http.StatusOK)
	for _, tc := range []struct {
		name string
		edit func(*EnrollOptions)
		want string
	}{
		{"bad role", func(o *EnrollOptions) { o.Role = "hypervisor" }, `--role must be host or guest, got "hypervisor"`},
		{"missing flags", func(o *EnrollOptions) { o.Token, o.Enroll = "", "" }, "--enroll, --token are required"},
		{"missing flag", func(o *EnrollOptions) { o.Agent = "" }, "--agent is required"},
		{"bad fingerprint", func(o *EnrollOptions) { o.CASHA256 = "00" }, "--ca-sha256"},
		{"not enrolled", func(o *EnrollOptions) { *o = e.again("") }, "the machine is not enrolled yet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := e.options(agent.RoleHost, "y\n")
			tc.edit(&o)
			err := Enroll(testCtx(t), newFakePlatform(), o)
			if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Enroll: %v, want usage error with %q", err, tc.want)
			}
		})
	}
	o := e.options(agent.RoleGuest, "")
	o.CanRun = func(agent.Role) error { return errors.New("role guest: not implemented yet") }
	if err := Enroll(testCtx(t), newFakePlatform(), o); err == nil || !strings.Contains(err.Error(), "not implemented") {
		t.Errorf("unsupported role: %v", err)
	}
}

// TestEnrollWithoutService: where the package's service is not installed,
// or it does not read these paths, enroll writes the enrollment only.
func TestEnrollWithoutService(t *testing.T) {
	for _, tc := range []struct {
		name     string
		platform func() Platform
		other    bool
	}{
		{"no platform", func() Platform { return nil }, false},
		{"not installed", func() Platform { p := newFakePlatform(); p.setState(NotInstalled); return p }, false},
		{"other paths", func() Platform { return newFakePlatform() }, true},
	} {
		t.Run(tc.name, func(t *testing.T) { testEnrollWithoutService(t, tc.platform(), tc.other) })
	}
}

func testEnrollWithoutService(t *testing.T, p Platform, otherPaths bool) {
	t.Helper()
	e := newEnrollEnv(t, http.StatusOK)
	o, again := e.options(agent.RoleHost, "y\n"), e.again("")
	if otherPaths {
		o.Defaults = agent.Paths{Config: filepath.Join(t.TempDir(), "agent.yaml"), State: t.TempDir()}
		again.Defaults = o.Defaults
	}
	if err := Enroll(testCtx(t), p, o); err != nil {
		t.Fatalf("Enroll: %v\n%s", err, e.out)
	}
	if fp, ok := p.(*fakePlatform); ok && len(fp.recorded()) != 0 {
		t.Errorf("calls %v", fp.recorded())
	}
	for _, s := range []string{`Enrolled agent "hyperv-1" (role host).`, "NOT active", "hvmc agent policy sync", "service is not installed"} {
		if !strings.Contains(e.out.String(), s) {
			t.Errorf("output lacks %q:\n%s", s, e.out)
		}
	}
	if _, pending := e.policyStore().Pending(); !pending {
		t.Error("policy not pending")
	}
	// Without flags there is nothing to do.
	if err := Enroll(testCtx(t), p, again); !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), "nothing to do") {
		t.Errorf("again: %v, want usage error", err)
	}
}

func TestEnrollNotReady(t *testing.T) {
	e := newEnrollEnv(t, http.StatusServiceUnavailable)
	p := newFakePlatform()
	o := e.options(agent.RoleGuest, "")
	clk := newTestClock()
	o.Clock = clk
	ctx, cancel := context.WithCancel(testCtx(t))
	done := make(chan error, 1)
	go func() {
		err := Enroll(testCtx(t), p, o)
		cancel()
		done <- err
	}()
	// Advance through the poll timers until Enroll gives up.
	for clk.BlockUntil(ctx, 1) == nil {
		clk.Advance(PollInterval)
	}
	err := <-done
	if !errors.Is(err, ErrNotReady) || !strings.Contains(err.Error(), "[-] worker: pwsh exited") ||
		!strings.Contains(err.Error(), "timed out after 2m0s") {
		t.Fatalf("Enroll: %v, want ErrNotReady with the last report", err)
	}
}

func TestEnrollServiceStops(t *testing.T) {
	e := newEnrollEnv(t, http.StatusServiceUnavailable)
	p := newFakePlatform()
	p.stopOnStart = true
	err := Enroll(testCtx(t), p, e.options(agent.RoleGuest, ""))
	if !errors.Is(err, ErrNotReady) || !strings.Contains(err.Error(), "stopped while starting") {
		t.Errorf("Enroll: %v", err)
	}
}

func TestEnrollStepFails(t *testing.T) {
	e := newEnrollEnv(t, http.StatusOK)
	p := newFakePlatform()
	boom := errors.New("access denied")
	p.failOn["SetFirewallRules"] = boom
	if err := Enroll(testCtx(t), p, e.options(agent.RoleGuest, "")); !errors.Is(err, boom) {
		t.Fatalf("Enroll: %v", err)
	}
	checkCalls(t, p, "HandOverState", "SetFirewallRules")
}

func TestEnrollKubeletUnit(t *testing.T) {
	node := func() *fakePlatform {
		p := newFakePlatform()
		p.labels = &Labels{Firewall: "in ufw", RemoveFirewallRules: "Removed the ufw rules", ReleaseKubelet: "Removed the drop-in"}
		return p
	}
	e := newEnrollEnv(t, http.StatusOK)
	p := node()
	o := e.options(agent.RoleGuest, "")
	o.KubeletUnit = "k3s-agent.service"
	if err := Enroll(testCtx(t), p, o); err != nil {
		t.Fatalf("Enroll: %v\n%s", err, e.out)
	}
	checkCalls(t, p, "HandOverState", "SetFirewallRules", "HoldKubelet k3s-agent.service", "StartService")

	windows := newFakePlatform()
	absent := node()
	absent.state = NotInstalled
	for _, tc := range []struct {
		name, unit string
		role       agent.Role
		p          *fakePlatform
	}{
		{"host role", "k3s-agent.service", agent.RoleHost, node()},
		{"Windows", "k3s-agent.service", agent.RoleGuest, windows},
		{"no service", "k3s-agent.service", agent.RoleGuest, absent},
		{"not a service", "k3s-agent", agent.RoleGuest, node()},
		{"a path", "../k3s-agent.service", agent.RoleGuest, node()},
	} {
		o := newEnrollEnv(t, http.StatusOK).options(tc.role, "")
		o.KubeletUnit = tc.unit
		if err := Enroll(testCtx(t), tc.p, o); !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), "--kubelet-unit") {
			t.Errorf("%s: %v", tc.name, err)
		}
		if calls := tc.p.recorded(); len(calls) != 0 {
			t.Errorf("%s: changed the machine: %v", tc.name, calls)
		}
	}
}

// TestEnrollRefusesBrokenEnrollment: without the flags, part of an
// enrollment, or an invalid one, is not kept.
func TestEnrollRefusesBrokenEnrollment(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(agent.Paths) error
	}{
		{"no serving pair", func(p agent.Paths) error { return os.Remove(p.Serving()) }},
		{"no CA", func(p agent.Paths) error { return os.Remove(p.CA()) }},
		{"config does not parse", func(p agent.Paths) error { return os.WriteFile(p.Config, []byte("role: [\n"), 0o600) }},
		{"config only", func(p agent.Paths) error {
			return errors.Join(os.Remove(p.Serving()), os.Remove(p.CA()))
		}},
		{"foreign CA", func(p agent.Paths) error {
			other := newEnrollEndpoint(t, caClock{}, 9090)
			return os.WriteFile(p.CA(), other.CA.CertPEM(), 0o600)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnrollEnv(t, http.StatusOK)
			p := newFakePlatform()
			if err := Enroll(testCtx(t), p, e.options(agent.RoleGuest, "")); err != nil {
				t.Fatal(err)
			}
			if err := tc.damage(e.paths); err != nil {
				t.Fatal(err)
			}
			p.reset()
			err := Enroll(testCtx(t), p, e.again(""))
			if !errors.Is(err, ErrBrokenEnrollment) || !strings.Contains(err.Error(), "enroll again with the enrollment flags") {
				t.Errorf("Enroll: %v, want ErrBrokenEnrollment", err)
			}
			if len(p.recorded()) != 0 || e.enroll.used.Load() != 1 {
				t.Errorf("calls %v, enrollments %d", p.recorded(), e.enroll.used.Load())
			}
		})
	}
}
