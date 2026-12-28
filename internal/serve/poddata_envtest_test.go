//go:build !windows

package serve

import (
	"context"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
)

const podDataHostConfig = `apiVersion: hvmc.fax.fyi/v1alpha1
kind: HostConfig
metadata:
  name: default
spec:
  staleAfter: 1h
  agents:
    - name: host
      dnsName: hyperv-01.example.com
      address: 127.0.0.1
      port: 1
  vms:
    - name: node-vm
      node: pod-data-node
      guestOS: linux
      mode: fixed
      base: 3Gi
      guestAgent:
        address: 127.0.0.1
        port: 1
`

// TestEnvtestPodData runs the coordinator without fake agents against a stub
// kubelet: a pod in another namespace counts by its request once it is bound,
// next to the usage the kubelet reports, and is gone when it is deleted.
func TestEnvtestPodData(t *testing.T) {
	requireEnvtest(t)
	ctx := t.Context()

	var summary atomic.Value
	summary.Store(`{"pods": []}`)
	kubelet := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, summary.Load())
	}))
	t.Cleanup(kubelet.Close)
	ca := filepath.Join(t.TempDir(), "ca.crt")
	must(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: kubelet.Certificate().Raw}), 0o600))
	host, port, err := net.SplitHostPort(kubelet.Listener.Addr().String())
	must(t, err)

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "pod-data-node"}}
	must(t, k8sClient.Create(ctx, node))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), node) })
	node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: host}}
	must(t, k8sClient.Status().Update(ctx, node))

	ns := newNamespace(t)
	createPod(t, ns, "coord", nil)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hvmc-hostconfig"}, Data: map[string]string{HostConfigKey: podDataHostConfig}}
	must(t, k8sClient.Update(ctx, cm))

	c, err := New(restConfig, Options{
		HTTPAddr: "0", MetricsAddr: "0", HealthAddr: "0", HostConfigConfigMap: cm.Name,
		KubeletCAFile: ca, PodName: "coord", PodNamespace: ns,
	}, testr.New(t), func(c *runConfig) {
		c.registry, c.skipNameValidation = prometheus.NewRegistry(), true
		c.statusInterval = 200 * time.Millisecond
		c.kubeletPort, err = strconv.Atoi(port)
	})
	must(t, err)
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Start(runCtx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("coordinator: %v", err)
		}
	})

	ordinary := func(want string) func(*v1alpha1.HostConfigStatus) bool {
		q := resource.MustParse(want)
		return func(st *v1alpha1.HostConfigStatus) bool {
			return len(st.VMs) == 1 && meta.IsStatusConditionTrue(st.VMs[0].Conditions, v1alpha1.ConditionPodDataFresh) &&
				st.VMs[0].Ordinary != nil && st.VMs[0].Ordinary.Cmp(q) == 0
		}
	}
	waitForStatus(t, "no pods on the node", ordinary("0"))

	other := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns + "-workloads"}}
	must(t, k8sClient.Create(ctx, other))
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: other.Name, Name: "etl"},
		Spec: corev1.PodSpec{NodeName: node.Name, Containers: []corev1.Container{{
			Name: "etl", Image: "etl.invalid/etl",
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")}},
		}}},
	}
	must(t, k8sClient.Create(ctx, p))
	waitForStatus(t, "the bound pod's request", ordinary("4Gi"))

	summary.Store(fmt.Sprintf(`{"pods": [{"podRef": {"uid": %q}, "memory": {"workingSetBytes": %d}}]}`, p.UID, int64(5)<<30))
	waitForStatus(t, "usage above the request", ordinary("5Gi"))

	summary.Store(`{"pods": []}`)
	must(t, k8sClient.Delete(ctx, p, client.GracePeriodSeconds(0)))
	waitForStatus(t, "the pod gone", ordinary("0"))
}
