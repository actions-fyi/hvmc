// Package grant is the grant executor (DESIGN §3.2): it carries out the
// ledger's reservations on the host agent, outside the ledger's lock.
//
// So far it holds the one grow that is not a lease: Ceilings gives the VM of a
// starting kubelet its full size (§4.8). Leases, shrinks and the dispatcher
// join it with the lease store.
package grant

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/go-logr/logr"

	"github.com/actions-fyi/hvmc/internal/agentclient"
	"github.com/actions-fyi/hvmc/internal/ledger"
)

const (
	// DefaultInterval is how often Ceilings looks for a starting kubelet.
	DefaultInterval = time.Second
	// DefaultRetryDelay is the wait after a failed grow of a VM.
	DefaultRetryDelay = 10 * time.Second
	// DefaultTimeout bounds one SetStartup call.
	DefaultTimeout = time.Minute
)

// CeilingLedger is the part of *ledger.Ledger that Ceilings uses.
type CeilingLedger interface {
	CeilingsDue() []ledger.VMName
	ReserveCeiling(vm ledger.VMName) (ledger.CeilingReservation, error)
	CommitCeiling(res ledger.CeilingReservation, out ledger.ResizeOutcome) error
}

// Ceilings grows the VM of every starting kubelet to policy.max. The guest
// agent, not Ceilings, decides when kubelet starts: it compares the guest's
// total with the full size, or stops waiting after 5 minutes.
type Ceilings struct {
	Ledger CeilingLedger
	// Host returns the host agent.
	Host func() (agentclient.Host, error)
	Log  logr.Logger
	// Interval, RetryDelay and Timeout default to the constants above.
	Interval, RetryDelay, Timeout time.Duration

	// failed are the last failures by VM.
	failed map[ledger.VMName]failure
}

// failure is why a VM was not grown. at is zero if only the ledger refused, so
// the next tick tries again.
type failure struct {
	at  time.Time
	err string
}

// Start runs until ctx is done. It implements manager.Runnable.
func (c *Ceilings) Start(ctx context.Context) error {
	tick := time.NewTicker(orDefault(c.Interval, DefaultInterval))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			c.grow(ctx)
		}
	}
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// grow grows every VM that is due and waits for the calls to end.
func (c *Ceilings) grow(ctx context.Context) {
	// A VM is not due while a failed grow may still have been applied, so its
	// delay is kept.
	next := map[ledger.VMName]failure{}
	for vm, f := range c.failed {
		if time.Since(f.at) < orDefault(c.RetryDelay, DefaultRetryDelay) {
			next[vm] = f
		}
	}
	due := slices.DeleteFunc(c.Ledger.CeilingsDue(), func(vm ledger.VMName) bool {
		_, delayed := next[vm]
		return delayed
	})
	var (
		mu sync.Mutex // guards next once the first grow runs
		wg sync.WaitGroup
	)
	for _, vm := range due {
		last := c.failed[vm]
		wg.Go(func() {
			err := c.growVM(ctx, vm)
			if err == nil || ctx.Err() != nil {
				return
			}
			f := c.newFailure(vm, last, err)
			mu.Lock()
			defer mu.Unlock()
			next[vm] = f
		})
	}
	wg.Wait()
	c.failed = next
}

// newFailure records err and logs it once.
func (c *Ceilings) newFailure(vm ledger.VMName, last failure, err error) failure {
	f := failure{err: err.Error()}
	if !waiting(err) {
		f.at = time.Now()
	}
	if f.err != last.err {
		c.Log.Info("kubelet waits for the full size of its VM", "vm", vm, "reason", f.err)
	}
	return f
}

// waiting reports whether only the ledger refused the grow, so it can be tried
// again at the next tick.
func waiting(err error) bool {
	for _, e := range []error{
		ledger.ErrDoesNotFit, ledger.ErrVMUnknown, ledger.ErrVMBusy, ledger.ErrFrozen, ledger.ErrNoCeilingDue, ledger.ErrUnknownVM,
	} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

func (c *Ceilings) growVM(ctx context.Context, vm ledger.VMName) error {
	host, err := c.Host()
	if err != nil {
		return err
	}
	res, err := c.Ledger.ReserveCeiling(vm)
	if err != nil {
		return err
	}
	c.Log.Info("growing the VM to its full size, because its kubelet is starting", "vm", vm, "from", res.From, "to", res.Target)
	ctx, cancel := context.WithTimeout(ctx, orDefault(c.Timeout, DefaultTimeout))
	defer cancel()
	// Without a result the outcome is unknown: the zero value keeps the
	// target counted until the host reports the VM again.
	result, err := host.SetStartup(ctx, string(vm), res.Target)
	if err != nil {
		result, _ = agentclient.ResultOf(err)
	}
	return errors.Join(err, c.Ledger.CommitCeiling(res, result.Outcome()))
}
