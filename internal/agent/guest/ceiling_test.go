//go:build linux

package guest_test

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/actions-fyi/hvmc/internal/agent"
	"github.com/actions-fyi/hvmc/internal/agent/guest"
	agentv1 "github.com/actions-fyi/hvmc/internal/agentapi/hvmc/agent/v1"
	"github.com/actions-fyi/hvmc/internal/fake"
)

// nodeEnv is a running guest agent with a state directory and the socket of
// wait-ceiling. Its guest has 4 GiB.
type nodeEnv struct {
	*env
	socket string
	state  string
}

func newNodeEnv(t *testing.T, state string) *nodeEnv {
	t.Helper()
	return newNodeEnvPeers(t, state, func(net.Conn) error { return nil })
}

// newNodeEnvPeers is newNodeEnv with a check of who may use the socket.
func newNodeEnvPeers(t *testing.T, state string, peers func(net.Conn) error) *nodeEnv {
	t.Helper()
	dir, err := os.MkdirTemp("", "hvmc") // t.TempDir can exceed the length of a socket path
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("RUNTIME_DIRECTORY", dir)
	e := &env{t: t, clk: testClock{fake.NewManualClock(t0)}, src: &source{r: guest.Reading{Total: 4 * gib, Available: 3 * gib}}}
	e.svc = guest.NewWithSource(e.src.read, agentv1.OperatingSystem_OPERATING_SYSTEM_LINUX)
	guest.AllowPeersForTest(e.svc, peers)
	log := slog.New(slog.DiscardHandler)
	e.ready = agent.NewReadiness(e.clk, log)
	srv := grpc.NewServer()
	if err := e.svc.Register(srv, agent.Deps{Clock: e.clk, Log: log, Readiness: e.ready, Paths: agent.Paths{State: state}}); err != nil {
		t.Fatal(err)
	}
	e.client = agentv1.NewGuestAgentClient(serve(t, srv))
	e.run()
	e.clk.waitTimers(t, 1)
	return &nodeEnv{env: e, socket: filepath.Join(dir, "agent.sock"), state: state}
}

// tell is the coordinator's GetMemory with full_total_bytes.
func (e *nodeEnv) tell(full *int64) *agentv1.GuestMemory {
	e.t.Helper()
	resp, err := e.client.GetMemory(ctxFor(e.t), &agentv1.GetMemoryRequest{FullTotalBytes: full})
	if err != nil {
		e.t.Fatal(err)
	}
	return resp.GetMemory()
}

// wait runs WaitCeiling and returns what it said.
func (e *nodeEnv) wait(ctx context.Context) <-chan string {
	out := make(chan string, 1)
	go func() {
		var b strings.Builder
		guest.WaitCeiling(ctx, e.socket, &b)
		out <- b.String()
	}()
	return out
}

func (e *nodeEnv) said(ch <-chan string, want string) {
	e.t.Helper()
	select {
	case got := <-ch:
		if !strings.Contains(got, want) {
			e.t.Errorf("WaitCeiling said %q, want %q", got, want)
		}
	case <-time.After(10 * time.Second):
		e.t.Fatalf("WaitCeiling still waits; want %q", want)
	}
}

// starting waits until readings carry kubelet_starting as given.
func (e *nodeEnv) starting(want bool) {
	e.t.Helper()
	for range 1000 {
		if e.tell(nil).GetKubeletStarting() == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.t.Fatalf("kubelet_starting is never %v", want)
}

func TestWaitCeiling(t *testing.T) {
	e := newNodeEnv(t, t.TempDir())
	e.said(e.wait(t.Context()), "no full size to restore")
	if e.tell(new(8 * gib)).GetKubeletStarting() {
		t.Error("kubelet_starting without a waiting command")
	}

	stream, err := e.client.WatchMemory(ctxFor(t), &agentv1.WatchMemoryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	ch := e.wait(t.Context())
	if m, err := stream.Recv(); err != nil || !m.GetMemory().GetKubeletStarting() {
		t.Fatalf("the stream did not report the start: %v, %v", m, err)
	}
	e.src.set(guest.Reading{Total: 8*gib - 1, Available: gib}, nil)
	e.tell(nil)
	select {
	case got := <-ch:
		t.Fatalf("returned below the full size: %q", got)
	case <-time.After(50 * time.Millisecond):
	}
	e.src.set(guest.Reading{Total: 8 * gib, Available: gib}, nil)
	e.tell(nil)
	e.said(ch, "has its full size")

	// The start stays visible for 10 s after the wait.
	e.starting(true)
	e.clk.waitTimers(t, 3) // poller, stream, linger
	e.clk.Advance(11 * time.Second)
	e.starting(false)
}

// TestWaitCeilingFailsOpen: kubelet starts whatever goes wrong.
func TestWaitCeilingFailsOpen(t *testing.T) {
	e := newNodeEnv(t, t.TempDir())
	e.tell(new(8 * gib))
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	e.said(e.wait(ctx), "kubelet starts anyway")
	e.clk.waitTimers(t, 2) // poller, linger
	e.clk.Advance(11 * time.Second)
	e.starting(false)

	ch := e.wait(t.Context())
	e.starting(true)
	e.tell(new(int64(0))) // the VM became fixed
	e.said(ch, "has its full size")

	e.socket = filepath.Join(t.TempDir(), "agent.sock")
	e.said(e.wait(t.Context()), "not running")
}

// TestWaitCeilingRootOnly: the agent refuses any process that is not root's.
func TestWaitCeilingRootOnly(t *testing.T) {
	e := newNodeEnvPeers(t, t.TempDir(), guest.RootPeerForTest)
	want := "no full size to restore"
	if os.Geteuid() != 0 {
		want = "does not answer"
	}
	e.said(e.wait(t.Context()), want)
}

// TestFullTotalIsStored: the agent knows the full size right after a boot, and
// a coordinator that does not know it yet does not change it.
func TestFullTotalIsStored(t *testing.T) {
	state := t.TempDir()
	e := newNodeEnv(t, state)
	e.tell(new(8 * gib))
	e.tell(nil)
	again := newNodeEnv(t, state)
	ch := again.wait(t.Context())
	again.starting(true)
	again.src.set(guest.Reading{Total: 8 * gib, Available: gib}, nil)
	again.tell(nil)
	again.said(ch, "has its full size")
}
