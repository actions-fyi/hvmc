package podstats

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// nodeNameField indexes pods by the node they are bound to.
const nodeNameField = "spec.nodeName"

// Watch is a cluster-wide pod watch indexed by node. It has its own cache:
// the manager's only holds the release namespace, on every replica.
type Watch struct{ cache cache.Cache }

var _ PodLister = (*Watch)(nil)

// NewWatch prepares the watch; Start runs it. changed is called with the node
// of every bound pod that was added, updated or deleted.
func NewWatch(ctx context.Context, rc *rest.Config, scheme *runtime.Scheme, changed func(node string)) (*Watch, error) {
	c, err := cache.New(rc, cache.Options{Scheme: scheme, DefaultTransform: trimPod})
	if err != nil {
		return nil, fmt.Errorf("pod watch: %w", err)
	}
	if err := c.IndexField(ctx, &corev1.Pod{}, nodeNameField, func(o client.Object) []string {
		if p, ok := o.(*corev1.Pod); ok && p.Spec.NodeName != "" {
			return []string{p.Spec.NodeName}
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("pod watch: index: %w", err)
	}
	inf, err := c.GetInformer(ctx, &corev1.Pod{}, cache.BlockUntilSynced(false))
	if err != nil {
		return nil, fmt.Errorf("pod watch: %w", err)
	}
	notify := func(o any) {
		if d, ok := o.(toolscache.DeletedFinalStateUnknown); ok {
			o = d.Obj
		}
		if p, ok := o.(*corev1.Pod); ok && p.Spec.NodeName != "" {
			changed(p.Spec.NodeName)
		}
	}
	if _, err := inf.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc: notify, UpdateFunc: func(_, o any) { notify(o) }, DeleteFunc: notify,
	}); err != nil {
		return nil, fmt.Errorf("pod watch: %w", err)
	}
	return &Watch{cache: c}, nil
}

// Start runs the watch until ctx is done.
func (w *Watch) Start(ctx context.Context) error { return w.cache.Start(ctx) }

// OnNode implements PodLister; it waits for the first sync.
func (w *Watch) OnNode(ctx context.Context, node string) ([]corev1.Pod, error) {
	if !w.cache.WaitForCacheSync(ctx) {
		return nil, errors.New("the pod watch has not synced")
	}
	var list corev1.PodList
	if err := w.cache.List(ctx, &list, client.MatchingFields{nodeNameField: node}); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// trimPod keeps only what the effective request, the node and the kubelet's
// UID of a pod are computed from: the watch holds every pod of the cluster.
func trimPod(o any) (any, error) {
	p, ok := o.(*corev1.Pod)
	if !ok {
		return o, nil
	}
	out := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace, Name: p.Name, UID: p.UID, ResourceVersion: p.ResourceVersion},
		Spec: corev1.PodSpec{
			NodeName: p.Spec.NodeName, Overhead: p.Spec.Overhead, Resources: p.Spec.Resources,
			Containers: trimContainers(p.Spec.Containers), InitContainers: trimContainers(p.Spec.InitContainers),
		},
		Status: corev1.PodStatus{
			Phase: p.Status.Phase, Conditions: p.Status.Conditions,
			ContainerStatuses:     trimStatuses(p.Status.ContainerStatuses),
			InitContainerStatuses: trimStatuses(p.Status.InitContainerStatuses),
		},
	}
	if uid := p.Annotations[corev1.MirrorPodAnnotationKey]; uid != "" {
		out.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: uid}
	}
	return out, nil
}

func trimContainers(in []corev1.Container) []corev1.Container {
	out := make([]corev1.Container, 0, len(in))
	for i := range in {
		out = append(out, corev1.Container{Name: in[i].Name, Resources: in[i].Resources, RestartPolicy: in[i].RestartPolicy})
	}
	return out
}

func trimStatuses(in []corev1.ContainerStatus) []corev1.ContainerStatus {
	out := make([]corev1.ContainerStatus, 0, len(in))
	for i := range in {
		out = append(out, corev1.ContainerStatus{Name: in[i].Name, AllocatedResources: in[i].AllocatedResources, Resources: in[i].Resources})
	}
	return out
}
