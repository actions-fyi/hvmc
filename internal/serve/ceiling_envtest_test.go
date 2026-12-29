//go:build !windows

package serve

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
	"github.com/actions-fyi/hvmc/internal/fake"
)

const ceilingHostConfig = `apiVersion: hvmc.fax.fyi/v1alpha1
kind: HostConfig
metadata:
  name: default
spec:
  reserve: 4Gi
  agents:
    - name: host
      dnsName: hyperv-01.example.com
  vms:
    - name: linux-node-1
      node: linux-node-1
      guestOS: linux
      mode: static
      base: 3Gi
      policy:
        min: 6Gi
        max: 16Gi
      guestAgent:
        dnsName: linux-node-1.example.com
`

const ceilingScenario = `host:
  name: host
  total: 64Gi
  overhead: 2Gi
vms:
  - name: linux-node-1
    startup: 16Gi
guests:
  - name: linux-node-1
    vm: linux-node-1
    os: linux
    total: 15616Mi
    offset: 768Mi
    used: 2Gi
`

// TestEnvtestKubeletStart follows a resizable Linux node through the
// coordinator: the guest agent learns the full size, and a VM that boots
// shrunken grows back while its kubelet waits, once the pool allows it.
func TestEnvtestKubeletStart(t *testing.T) {
	requireEnvtest(t)
	ctx := t.Context()
	ns := newNamespace(t)
	createPod(t, ns, "coord", nil)
	must(t, k8sClient.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: DevScenarioConfigMap}, Data: map[string]string{DevScenarioKey: ceilingScenario},
	}))
	must(t, k8sClient.Update(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hvmc-hostconfig"}, Data: map[string]string{HostConfigKey: ceilingHostConfig},
	}))
	r := start(t, ns, "coord")
	waitClosed(t, r.rebuilt, "coordinator rebuilt")
	r.c.dev.mu.Lock()
	sim := r.c.dev.sim
	r.c.dev.mu.Unlock()

	const node = "linux-node-1"
	assigned := func() int64 {
		vm, _ := sim.VM(node)
		return vm.GetAssignedBytes()
	}
	fullTotal := func(offset fake.Bytes) func() (bool, error) {
		return func() (bool, error) {
			full, ok := sim.FullTotal(node)
			// One step and 1/64 below the size at policy.max (DESIGN §4.4).
			upper := int64(16*fake.GiB - offset)
			return ok && full < upper && full > upper-int64(fake.GiB), nil
		}
	}
	boot := func(id string, offset fake.Bytes, overhead fake.Bytes) {
		t.Helper()
		small := 8 * fake.GiB
		must(t, sim.Update(func(sc *fake.Scenario) {
			sc.Host.Overhead = overhead
			sc.VMs[0].Startup, sc.VMs[0].Assigned = small, &small
			g := &sc.Guests[0]
			g.BootID, g.Offset, g.Total, g.KubeletStarting = id, offset, small-offset, true
		}))
	}
	grown := func() (bool, error) { return assigned() == int64(16*fake.GiB), nil }

	eventually(t, 60*time.Second, "the guest agent knows the full size", fullTotal(768*fake.MiB))
	hc := waitForStatus(t, "the VM's conditions", func(st *v1alpha1.HostConfigStatus) bool {
		return len(st.VMs) == 1 && meta.FindStatusCondition(st.VMs[0].Conditions, v1alpha1.ConditionDynamicMemoryEnabled) != nil
	})
	if meta.IsStatusConditionTrue(hc.Status.VMs[0].Conditions, v1alpha1.ConditionDynamicMemoryEnabled) {
		t.Error("DynamicMemoryEnabled is True for a VM with static memory")
	}

	// The VM reboots at its shrunken size and reserves less for its kernel.
	boot("boot-2", 512*fake.MiB, 2*fake.GiB)
	eventually(t, 60*time.Second, "the VM has its full size", grown)
	eventually(t, 60*time.Second, "the full size follows the new offset", fullTotal(512*fake.MiB))

	// 64Gi − 48Gi overhead − 8Gi assigned leaves 8Gi, 4Gi of them reserved.
	boot("boot-3", 512*fake.MiB, 48*fake.GiB)
	// Longer than the agents' poll interval and the retry delay.
	time.Sleep(12 * time.Second)
	if got := assigned(); got != int64(8*fake.GiB) {
		t.Errorf("assigned %d with a pool too short for the full size, want 8Gi", got)
	}
	must(t, sim.UpdateHost(func(h *fake.HostSpec) { h.Overhead = 2 * fake.GiB }))
	eventually(t, 60*time.Second, "the VM grows once the pool allows it", grown)
}
