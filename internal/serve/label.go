package serve

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// LeaderLabel marks the pod of the leader that has rebuilt its ledger; the
// leader-only Services select it (DESIGN §6).
const (
	LeaderLabel      = "hvmc.fax.fyi/leader"
	LeaderLabelValue = "true"
)

// The label lives on the Pod object and survives a container restart, so
// the handover is ordered:
//
//  1. at process start every replica removes the label from its own pod
//     (clearOwnLeaderLabel), so a restarted leader stops receiving traffic;
//  2. a new leader removes it from every other pod in the namespace
//     (clearOtherLeaderLabels) before it rebuilds, which covers an old
//     leader that crashed without restarting; the Lease guarantees that
//     the old leader has stopped acting;
//  3. only after the rebuild does it label its own pod (setLeaderLabel).

func labelPatch(set bool) client.Patch {
	if set {
		return client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"`+LeaderLabel+`":"`+LeaderLabelValue+`"}}}`))
	}
	return client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"`+LeaderLabel+`":null}}}`))
}

func patchPod(ctx context.Context, c client.Client, namespace, name string, set bool) error {
	pod := &corev1.Pod{}
	pod.Namespace, pod.Name = namespace, name
	if err := c.Patch(ctx, pod, labelPatch(set)); err != nil {
		return fmt.Errorf("pod %s/%s: %w", namespace, name, err)
	}
	return nil
}

// clearOwnLeaderLabel removes the leader label from the coordinator's own
// pod.
func clearOwnLeaderLabel(ctx context.Context, c client.Client, namespace, pod string) error {
	return patchPod(ctx, c, namespace, pod, false)
}

// clearOtherLeaderLabels removes the leader label from every pod in
// namespace except self.
func clearOtherLeaderLabels(ctx context.Context, c client.Client, namespace, self string) error {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels{LeaderLabel: LeaderLabelValue}); err != nil {
		return fmt.Errorf("list leader pods: %w", err)
	}
	var errs []error
	for i := range pods.Items {
		if p := &pods.Items[i]; p.Name != self {
			errs = append(errs, client.IgnoreNotFound(patchPod(ctx, c, namespace, p.Name, false)))
		}
	}
	return errors.Join(errs...)
}

// setLeaderLabel labels the coordinator's own pod as the leader.
func setLeaderLabel(ctx context.Context, c client.Client, namespace, pod string) error {
	return patchPod(ctx, c, namespace, pod, true)
}
