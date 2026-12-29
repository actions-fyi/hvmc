package grant

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"

	"github.com/actions-fyi/hvmc/internal/agentclient"
	"github.com/actions-fyi/hvmc/internal/ledger"
)

const gi = int64(1) << 30

// host answers SetStartup with the next of errs, then succeeds.
type host struct {
	agentclient.Host
	led   *ledger.Ledger
	calls []time.Duration
	begin time.Time
	errs  []error
}

func (h *host) SetStartup(_ context.Context, vm string, n int64) (agentclient.ResizeResult, error) {
	// The ledger's lock is free during the call.
	h.led.Snapshot()
	h.calls = append(h.calls, time.Since(h.begin))
	if len(h.errs) > 0 {
		err := h.errs[0]
		h.errs = h.errs[1:]
		return agentclient.ResizeResult{}, err
	}
	time.Sleep(time.Millisecond)
	return agentclient.ResizeResult{
		Before: agentclient.VMInfo{Name: vm, Assigned: 8 * gi},
		After:  agentclient.VMInfo{Name: vm, Assigned: n, Startup: n, ObservedAt: time.Now()},
	}, nil
}

// world is a resizable node of 8Gi whose kubelet is starting; free is the
// host's free memory.
func world(free int64) (*ledger.Ledger, func(free int64)) {
	cfg := ledger.DefaultConfig()
	cfg.VMs = []ledger.VMConfig{{
		Name: "node", Node: "node", GuestOS: ledger.GuestLinux, Mode: ledger.ModeStatic, Base: 3 * gi,
		Policy: &ledger.Policy{Min: 4 * gi, Max: 16 * gi},
	}}
	led := ledger.New(cfg, ledger.SystemClock{})
	observe := func(free int64) {
		now := time.Now()
		led.Observe(ledger.Observation{
			Host:   &ledger.HostObservation{Total: 64 * gi, Free: free, ObservedAt: now},
			VMs:    []ledger.VMObservation{{Name: "node", Assigned: 8 * gi, Startup: 8 * gi, ObservedAt: now}},
			Guest:  &ledger.GuestObservation{VM: "node", Total: 8 * gi, Available: 6 * gi, KubeletStarting: true, ObservedAt: now},
			Offset: &ledger.Offset{VM: "node"},
		})
	}
	led.SetAgentState(ledger.DefaultHostAgent, ledger.AgentReady)
	observe(free)
	return led, observe
}

func assigned(l *ledger.Ledger) int64 { return l.Snapshot().VMs[0].Assigned }

// run runs Ceilings against h until the test ends.
func run(t *testing.T, h *host) {
	h.begin = time.Now()
	ctx, cancel := context.WithCancel(t.Context())
	c := &Ceilings{Ledger: h.led, Host: func() (agentclient.Host, error) { return h, nil }, Log: logr.Discard()}
	done := make(chan error, 1)
	go func() { done <- c.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

func TestCeilings(t *testing.T) {
	t.Run("grows once", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			led, _ := world(24 * gi)
			h := &host{led: led}
			run(t, h)
			time.Sleep(5 * time.Second)
			synctest.Wait()
			if assigned(led) != 16*gi || !slices.Equal(h.calls, []time.Duration{time.Second}) {
				t.Errorf("assigned %d, calls %v", assigned(led), h.calls)
			}
		})
	})
	t.Run("waits for the pool", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			led, observe := world(11 * gi)
			h := &host{led: led}
			run(t, h)
			time.Sleep(3500 * time.Millisecond)
			if len(h.calls) != 0 {
				t.Fatalf("called with a short pool: %v", h.calls)
			}
			observe(24 * gi)
			time.Sleep(time.Second)
			synctest.Wait()
			if assigned(led) != 16*gi || len(h.calls) != 1 {
				t.Errorf("assigned %d, calls %v", assigned(led), h.calls)
			}
		})
	})
	t.Run("retries a failed grow", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			led, observe := world(24 * gi)
			h := &host{led: led, errs: []error{errors.New("refused")}}
			run(t, h)
			time.Sleep(2500 * time.Millisecond)
			observe(24 * gi) // the host reports the old size again
			time.Sleep(12 * time.Second)
			synctest.Wait()
			if assigned(led) != 16*gi || !slices.Equal(h.calls, []time.Duration{time.Second, 11 * time.Second}) {
				t.Errorf("assigned %d, calls %v", assigned(led), h.calls)
			}
		})
	})
}

// refusingLedger has many VMs due and refuses every grow.
type refusingLedger struct{ CeilingLedger }

func (refusingLedger) CeilingsDue() []ledger.VMName {
	var out []ledger.VMName
	for i := range 100 {
		out = append(out, ledger.VMName(strconv.Itoa(i)))
	}
	return out
}

func (refusingLedger) ReserveCeiling(ledger.VMName) (ledger.CeilingReservation, error) {
	return ledger.CeilingReservation{}, ledger.ErrDoesNotFit
}

// TestCeilingsFailTogether: grows that fail while others are started are all
// recorded; the race detector watches the shared map.
func TestCeilingsFailTogether(t *testing.T) {
	c := &Ceilings{Ledger: refusingLedger{}, Host: func() (agentclient.Host, error) { return nil, nil }, Log: logr.Discard()}
	c.grow(t.Context())
	if len(c.failed) != 100 {
		t.Errorf("%d failures recorded, want 100", len(c.failed))
	}
}
