package serve

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
	"github.com/actions-fyi/hvmc/internal/ledger"
)

// LeaseSource lists the persisted leases the ledger is rebuilt from (DESIGN
// §3.5). It only reads: the lease store that writes MemoryLeases comes with
// WP 3.1.
type LeaseSource interface {
	List(ctx context.Context) ([]ledger.LeaseRecord, error)
}

// memoryLeases is the LeaseSource over MemoryLease objects.
type memoryLeases struct{ r client.Reader }

// NewMemoryLeaseSource returns a LeaseSource that lists MemoryLeases
// through r.
func NewMemoryLeaseSource(r client.Reader) LeaseSource { return memoryLeases{r: r} }

func (m memoryLeases) List(ctx context.Context) ([]ledger.LeaseRecord, error) {
	var list v1alpha1.MemoryLeaseList
	if err := m.r.List(ctx, &list); err != nil {
		return nil, fmt.Errorf("list MemoryLeases: %w", err)
	}
	out := make([]ledger.LeaseRecord, 0, len(list.Items))
	for i := range list.Items {
		if rec, ok := leaseRecord(&list.Items[i]); ok {
			out = append(out, rec)
		}
	}
	return out, nil
}

// leaseRecord converts a MemoryLease; terminal leases (Released, Failed)
// are not part of the ledger and yield false. A lease without a phase has
// not been seen by the ledger yet and counts as Pending.
func leaseRecord(l *v1alpha1.MemoryLease) (ledger.LeaseRecord, bool) {
	var phase ledger.Phase
	switch l.Status.Phase {
	case "", v1alpha1.LeasePending:
		phase = ledger.PhasePending
	case v1alpha1.LeaseReserved:
		phase = ledger.PhaseReserved
	case v1alpha1.LeaseResizing:
		phase = ledger.PhaseResizing
	case v1alpha1.LeaseGranted:
		phase = ledger.PhaseGranted
	default: // Released, Failed
		return ledger.LeaseRecord{}, false
	}
	req := ledger.Request{
		ID:            ledger.RequestID(l.Name),
		Kind:          ledger.Kind(l.Spec.Owner.Kind),
		VM:            ledger.VMName(l.Spec.VM),
		Bytes:         l.Spec.Bytes.Value(),
		PriorityClass: l.Spec.PriorityClass,
		EnqueuedAt:    timeOf(l.Status.EnqueuedAt),
		Deadline:      timeOf(l.Spec.Deadline),
	}
	for _, c := range l.Spec.CandidateVMs {
		req.Candidates = append(req.Candidates, ledger.VMName(c))
	}
	if req.EnqueuedAt.IsZero() {
		req.EnqueuedAt = l.CreationTimestamp.Time
	}
	return ledger.LeaseRecord{Request: req, Phase: phase, GrantedAt: timeOf(l.Status.GrantedAt)}, true
}

func timeOf(t *metav1.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.Time
}
