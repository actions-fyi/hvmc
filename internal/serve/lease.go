package serve

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

// The chart creates the leader election Lease (DESIGN §6, §11) and the
// coordinator only updates it: `helm uninstall` then removes it, and a
// replica still shutting down cannot create it again behind the uninstall.

// chartLease is a Lease lock that never creates the Lease.
type chartLease struct{ resourcelock.Interface }

func (l chartLease) Create(context.Context, resourcelock.LeaderElectionRecord) error {
	return fmt.Errorf("leader election Lease %s does not exist; the chart creates it", l.Describe())
}

// newLeaseLock returns the lock on Lease LeaderElectionID in namespace,
// held under the pod's name plus a per-process suffix.
func newLeaseLock(rc *rest.Config, namespace, pod string) (resourcelock.Interface, error) {
	cs, err := kubernetes.NewForConfig(rest.AddUserAgent(rest.CopyConfig(rc), "leader-election"))
	if err != nil {
		return nil, fmt.Errorf("leader election client: %w", err)
	}
	return chartLease{&resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Namespace: namespace, Name: LeaderElectionID},
		Client:     cs.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: pod + "_" + string(uuid.NewUUID())},
	}}, nil
}
