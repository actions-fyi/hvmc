package guest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/actions-fyi/hvmc/internal/agent"
)

// The start of kubelet on a resizable Linux node (DESIGN §4.8). kubelet reads
// the size of the machine only when it starts, so `hvmc agent wait-ceiling`
// runs before it and connects to the agent's Unix socket. While it waits,
// every reading carries kubelet_starting, and the coordinator gives the VM its
// full size.
//
// The agent answers with lines: "waiting" at once, then "full" when the
// guest's total reaches full_total_bytes; or only "none" when the VM has no
// ceiling to restore. The command ends the wait by closing the connection.

const (
	// SocketPath is the agent's socket, in the RuntimeDirectory= of its unit.
	SocketPath = "/run/hvmc/" + socketName
	socketName = "agent.sock"
	// WaitTimeout is how long WaitCeiling holds back kubelet.
	WaitTimeout = 5 * time.Minute
	// answerTimeout is how long WaitCeiling waits for the agent's first line.
	answerTimeout = 5 * time.Second
	// startLinger is how long readings carry kubelet_starting after the wait,
	// so the coordinator learns of the start even if there was nothing to wait
	// for.
	startLinger = 10 * time.Second

	answerNone    = "none"
	answerWaiting = "waiting"
	answerFull    = "full"
)

// WaitCeiling returns when the VM has its full size, or when there is nothing
// to wait for: the agent does not run or answer, the VM has no ceiling, or
// WaitTimeout passed. It says why on out and never fails, because kubelet has
// to start in every case.
func WaitCeiling(ctx context.Context, socket string, out io.Writer) {
	_, _ = fmt.Fprintf(out, "hvmc: %s\n", waitCeiling(ctx, socket))
}

func waitCeiling(ctx context.Context, socket string) string {
	begin := time.Now()
	ctx, cancel := context.WithTimeout(ctx, WaitTimeout)
	defer cancel()
	conn, err := (&net.Dialer{Timeout: answerTimeout}).DialContext(ctx, "unix", socket)
	if errors.Is(err, fs.ErrNotExist) {
		return "the agent is not running on this machine; not waiting"
	}
	if err != nil {
		return fmt.Sprintf("the agent does not answer; not waiting: %v", err)
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetReadDeadline(time.Now().Add(answerTimeout))
	lines := bufio.NewScanner(conn)
	if !lines.Scan() {
		return "the agent does not answer; not waiting"
	}
	if lines.Text() == answerNone {
		return "this VM has no full size to restore"
	}
	_ = conn.SetReadDeadline(time.Time{})
	if lines.Scan() && lines.Text() == answerFull {
		return fmt.Sprintf("the VM has its full size after %s", time.Since(begin).Round(time.Second))
	}
	if ctx.Err() != nil {
		return fmt.Sprintf("the VM does not have its full size after %s; kubelet starts anyway", time.Since(begin).Round(time.Second))
	}
	return "the agent stopped while waiting; kubelet starts anyway"
}

// listenCeiling listens on the socket in the unit's runtime directory; nil
// when the agent does not run as that unit.
func listenCeiling(ctx context.Context) (net.Listener, error) {
	dir := os.Getenv("RUNTIME_DIRECTORY")
	if dir == "" {
		return nil, nil //nolint:nilnil // no unit, no socket
	}
	path := filepath.Join(dir, socketName)
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) { //nolint:gosec // G703: systemd sets the directory.
		return nil, err
	}
	lis, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil { //nolint:gosec // G703: systemd sets the directory.
		_ = lis.Close()
		return nil, err
	}
	return lis, nil
}

// serveCeiling answers every root process that connects to lis until ctx ends.
func (s *Service) serveCeiling(ctx context.Context, lis net.Listener) {
	stop := context.AfterFunc(ctx, func() { _ = lis.Close() })
	defer stop()
	for {
		conn, err := lis.Accept()
		if err != nil {
			if ctx.Err() == nil {
				s.log.Error("the socket of wait-ceiling failed; kubelet starts without waiting", "err", err)
			}
			return
		}
		go func() {
			defer func() { _ = conn.Close() }()
			if err := s.peerAllowed(conn); err != nil {
				s.log.Warn("refused a connection to the agent's socket", "err", err)
				return
			}
			s.holdKubelet(ctx, conn)
		}()
	}
}

// holdKubelet serves one waiting command.
func (s *Service) holdKubelet(ctx context.Context, conn net.Conn) {
	s.mu.Lock()
	full := s.fullTotal
	s.mu.Unlock()
	if full == 0 {
		_, _ = fmt.Fprintln(conn, answerNone)
		return
	}
	s.log.Info("kubelet is starting", "full_total_bytes", full)
	s.kubeletStarting(1)
	defer s.clk.AfterFunc(startLinger, func() { s.kubeletStarting(-1) })
	if _, err := fmt.Fprintln(conn, answerWaiting); err != nil {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		defer cancel()
		_, _ = io.Copy(io.Discard, conn) // ends when the command does
	}()
	for {
		s.mu.Lock()
		reached := s.last != nil && s.lastErr == nil && s.last.GetTotalBytes() >= s.fullTotal
		changed := s.changed
		s.mu.Unlock()
		if reached {
			s.log.Info("the VM has its full size; kubelet starts")
			_, _ = fmt.Fprintln(conn, answerFull)
			return
		}
		select {
		case <-ctx.Done():
			s.log.Warn("kubelet starts before the VM has its full size")
			return
		case <-changed:
		}
	}
}

// kubeletStarting adds n to the number of commands that wait and shows the
// change to the coordinator.
func (s *Service) kubeletStarting(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.starting += n
	if s.last == nil || s.last.GetKubeletStarting() == (s.starting > 0) {
		return
	}
	last := proto.CloneOf(s.last)
	last.KubeletStarting = s.starting > 0
	s.last = last
	s.notifyLocked()
}

// setFullTotal takes over full_total_bytes from the coordinator and stores it,
// so the agent knows it right after a boot.
func (s *Service) setFullTotal(n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n == s.fullTotal || n < 0 {
		return
	}
	s.fullTotal = n
	s.notifyLocked()
	if s.fullTotalPath == "" {
		return
	}
	if err := agent.WriteStateFile(s.fullTotalPath, []byte(strconv.FormatInt(n, 10)+"\n")); err != nil {
		s.log.Error("the full size of the VM could not be stored", "err", err)
	}
}

// loadFullTotal reads the stored full_total_bytes; 0 if there is none.
func loadFullTotal(path string) (int64, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: a file in the agent's state directory.
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s does not hold a size", path)
	}
	return n, nil
}
