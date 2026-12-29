package podstats

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Nodes reads node capacities through a client.
type Nodes struct{ Client client.Reader }

var _ CapacityReader = Nodes{}

// MemoryCapacity implements CapacityReader. Kubelet sets the capacity when it
// starts; a node without one has not started yet. The heartbeat of the Ready
// condition is when kubelet last wrote the status.
func (n Nodes) MemoryCapacity(ctx context.Context, node string) (int64, time.Time, error) {
	var obj corev1.Node
	if err := n.Client.Get(ctx, client.ObjectKey{Name: node}, &obj); err != nil {
		return 0, time.Time{}, err
	}
	b := obj.Status.Capacity.Memory().Value()
	if b <= 0 {
		return 0, time.Time{}, fmt.Errorf("node %s reports no memory capacity", node)
	}
	var at time.Time
	for _, c := range obj.Status.Conditions {
		if c.Type == corev1.NodeReady {
			at = c.LastHeartbeatTime.Time
		}
	}
	return b, at, nil
}
