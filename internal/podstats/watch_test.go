package podstats

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/actions-fyi/hvmc/internal/ledger"
)

// TestTrimPod: the trimmed pod yields the same usage as the full one.
func TestTrimPod(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	p := pod("mirror", container("a", mem("1Gi")), container("b", mem("2Gi")))
	p.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "manifest", "other": "x"}
	sidecar := container("s", mem("512Mi"))
	sidecar.RestartPolicy = &always
	p.Spec.InitContainers = []corev1.Container{sidecar, container("i", mem("1Gi"))}
	p.Spec.Overhead = mem("64Mi")
	p.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "SECRET", Value: "x"}}
	// Resized in place: the kubelet still holds 3Gi for container a.
	p.Status.Phase = corev1.PodRunning
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "a", Image: "img", AllocatedResources: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("3Gi")},
	}}
	out, err := trimPod(p.DeepCopy())
	if err != nil {
		t.Fatal(err)
	}
	trimmed := out.(*corev1.Pod)
	usage := WorkingSets{"manifest": 5}
	want := []ledger.PodUsage{{Request: 3*ledger.Gi + 2*ledger.Gi + 512*ledger.Mi + 64*ledger.Mi, WorkingSet: 5}}
	for name, in := range map[string]corev1.Pod{"full": p, "trimmed": *trimmed} {
		if diff := cmp.Diff(want, join([]corev1.Pod{in}, usage)); diff != "" {
			t.Errorf("%s pod (-want +got):\n%s", name, diff)
		}
	}
	if trimmed.Spec.NodeName != "node-1" || len(trimmed.Annotations) != 1 || trimmed.Spec.Containers[0].Env != nil {
		t.Errorf("trimmed pod = %+v", trimmed)
	}
}
