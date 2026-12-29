package agentclient

import (
	"context"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/actions-fyi/hvmc/internal/agentapi/hvmc/agent/v1"
	"github.com/actions-fyi/hvmc/internal/ledger"
)

// Guest is a guest agent (DESIGN §4.4). Errors are *RPCError (errors.go).
type Guest interface {
	// GetMemory reads the guest's memory now. fullTotal tells the agent the
	// least guest total that counts as the VM's full size (§4.8): 0 for a VM
	// without a ceiling, nil while it is not known.
	GetMemory(ctx context.Context, fullTotal *int64) (GuestMemory, error)
	// WatchMemory returns the first reading as soon as the agent sends it,
	// then one every 5 s and on change. The channel is closed when the
	// stream ends; the caller watches again.
	WatchMemory(ctx context.Context) (<-chan GuestMemory, error)
}

// GuestMemory is one reading of a guest's memory. used = Total − Available.
type GuestMemory struct {
	Total     int64
	Available int64
	// CommitLimit and CommitAvailable are set by Windows guests only.
	CommitLimit     *int64
	CommitAvailable *int64
	// KubeletStarting: `hvmc agent wait-ceiling` waits on the machine.
	KubeletStarting bool
	// BootID changes with every boot; empty when the agent does not know it.
	BootID     string
	ObservedAt time.Time
	// Agent is set by GetMemory only.
	Agent AgentInfo
}

// Observation returns the reading in the ledger's form for vm.
func (m GuestMemory) Observation(vm string) *ledger.GuestObservation {
	o := &ledger.GuestObservation{
		VM: ledger.VMName(vm), Total: m.Total, Available: m.Available,
		KubeletStarting: m.KubeletStarting, ObservedAt: m.ObservedAt,
	}
	if m.CommitLimit != nil {
		o.CommitLimit = *m.CommitLimit
	}
	if m.CommitAvailable != nil {
		o.CommitAvailable = *m.CommitAvailable
	}
	return o
}

// Offset is the difference between a VM's assigned memory and its guest's
// total (firmware and kernel reservations), recorded on first contact and after every boot
// (DESIGN §4.4).
func Offset(assigned, guestTotal int64) int64 { return assigned - guestTotal }

// Baseline is a VM's offset and the assignment it was measured at.
type Baseline struct {
	Offset   int64
	Assigned int64
	// Linux: memory added above Assigned is hot-added, and the kernel uses
	// about 1/64 of it to manage it.
	Linux bool
}

// ExpectedTotal is the least guest total that shows an assignment of assigned
// (DESIGN §4.4).
func (b Baseline) ExpectedTotal(assigned, step int64) int64 {
	want := assigned - b.Offset - step/2
	if b.Linux {
		want -= max(assigned-b.Assigned, 0) / 64
	}
	return want
}

// Verified reports whether a grow to assigned is visible in the guest.
func (b Baseline) Verified(guestTotal, assigned, step int64) bool {
	return guestTotal >= b.ExpectedTotal(assigned, step)
}

func guestMemoryFromProto(m *agentv1.GuestMemory) GuestMemory {
	out := GuestMemory{
		Total: m.GetTotalBytes(), Available: m.GetAvailableBytes(),
		KubeletStarting: m.GetKubeletStarting(), BootID: m.GetBootId(), ObservedAt: timeOf(m.GetObservedAt()),
	}
	if m.CommitLimitBytes != nil {
		v := m.GetCommitLimitBytes()
		out.CommitLimit = &v
	}
	if m.CommitAvailableBytes != nil {
		v := m.GetCommitAvailableBytes()
		out.CommitAvailable = &v
	}
	return out
}

// timeOf converts a timestamp; nil is the zero time.
func timeOf(ts *timestamppb.Timestamp) time.Time {
	if ts == nil {
		return time.Time{}
	}
	return ts.AsTime()
}

// guestClient implements Guest over gRPC.
type guestClient struct {
	agent string
	c     agentv1.GuestAgentClient
}

func newGuestClient(agent string, cc grpc.ClientConnInterface) *guestClient {
	return &guestClient{agent: agent, c: agentv1.NewGuestAgentClient(cc)}
}

// GetMemory implements Guest.
func (g *guestClient) GetMemory(ctx context.Context, fullTotal *int64) (GuestMemory, error) {
	resp, err := g.c.GetMemory(ctx, &agentv1.GetMemoryRequest{FullTotalBytes: fullTotal})
	if err != nil {
		return GuestMemory{}, call{agent: g.agent, method: "GetMemory"}.wrap(err)
	}
	m := guestMemoryFromProto(resp.GetMemory())
	m.Agent = agentInfoFromProto(resp.GetAgent())
	return m, nil
}

// WatchMemory implements Guest.
func (g *guestClient) WatchMemory(ctx context.Context) (<-chan GuestMemory, error) {
	return watch(ctx, call{agent: g.agent, method: "WatchMemory"},
		func(ctx context.Context) (grpc.ServerStreamingClient[agentv1.WatchMemoryResponse], error) {
			return g.c.WatchMemory(ctx, &agentv1.WatchMemoryRequest{})
		},
		func(m *agentv1.WatchMemoryResponse) GuestMemory { return guestMemoryFromProto(m.GetMemory()) })
}
