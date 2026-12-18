// envtest runs in the Linux CI job only (DESIGN §12); controller-runtime's
// envtest process package does not build for Windows.

//go:build !windows

package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/prometheus/client_golang/prometheus"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
	"github.com/actions-fyi/hvmc/internal/serve"
)

// k8sClient and restConfig talk to the envtest API server started by
// TestMain; nil when KUBEBUILDER_ASSETS is not set.
var (
	k8sClient  client.Client
	restConfig *rest.Config
)

func TestMain(m *testing.M) {
	os.Exit(runMain(m))
}

func runMain(m *testing.M) int {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		return m.Run() // envtest tests skip or fail in requireEnvtest
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start envtest: %v\n", err)
		return 1
	}
	defer func() {
		if err := env.Stop(); err != nil {
			fmt.Fprintf(os.Stderr, "stop envtest: %v\n", err)
		}
	}()
	scheme, err := serve.Scheme()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if k8sClient, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		fmt.Fprintf(os.Stderr, "client: %v\n", err)
		return 1
	}
	restConfig = cfg
	return m.Run()
}

// requireEnvtest skips the test when no envtest binaries are available,
// except in CI (CI=true), where envtest is mandatory; `task test` provides
// the binaries.
func requireEnvtest(t *testing.T) {
	t.Helper()
	if k8sClient != nil {
		return
	}
	if os.Getenv("CI") == "true" {
		t.Fatal("envtest binaries missing (KUBEBUILDER_ASSETS unset) in CI")
	}
	t.Skip("envtest binaries missing; run `task test`")
}

// checkHostConfig declares a host agent, a Linux and a Windows node and a
// facade-only Windows VM.
const checkHostConfig = `apiVersion: hvmc.fax.fyi/v1alpha1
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
      mode: fixed
      base: 3Gi
    - name: windows-node-1
      node: windows-node-1
      guestOS: windows
      mode: static
      base: 4Gi
    - name: docker-host-1
      guestOS: windows
      mode: static
      base: 3Gi
      guestAgent:
        dnsName: docker-host-1.example.com
`

// devScenario is the fake-agent scenario (ConfigMap hvmc-dev-scenario) of
// checkHostConfig on a host of total; each case adds to the host and the
// two Windows guests (the Linux guest stays healthy).
func devScenario(total, host, windows, docker string) string {
	return `host: {name: host, total: ` + total + `, overhead: 2Gi` + host + `}
vms:
  - {name: linux-node-1, state: Running, startup: 5Gi}
  - {name: windows-node-1, state: Running, startup: 6Gi}
  - {name: docker-host-1, state: Running, startup: 5Gi}
guests:
  - {name: linux-node-1, vm: linux-node-1, os: linux, used: 1Gi}
  - {name: windows-node-1, vm: windows-node-1, os: windows, used: 2Gi` + windows + `}
  - {name: docker-host-1, vm: docker-host-1, os: windows, used: 1Gi, pageFile: 2Gi` + docker + `}
`
}

const withPageFile = ", pageFile: 6Gi"

// runCounter names each run's release namespace (go test -count).
var runCounter atomic.Int32

// checkCase is one coordinator state: the scenario that produces it and
// the status that shows it.
type checkCase struct {
	name     string
	scenario string
	ready    func(*v1alpha1.HostConfigStatus) bool
	code     int
}

func agentNamed(st *v1alpha1.HostConfigStatus, name string) *v1alpha1.AgentStatus {
	for i := range st.Agents {
		if st.Agents[i].Name == name {
			return &st.Agents[i]
		}
	}
	return nil
}

func vmNamed(st *v1alpha1.HostConfigStatus, name string) *v1alpha1.VMStatus {
	for i := range st.VMs {
		if st.VMs[i].Name == name {
			return &st.VMs[i]
		}
	}
	return nil
}

func agentState(name string, s v1alpha1.AgentState) func(*v1alpha1.HostConfigStatus) bool {
	return func(st *v1alpha1.HostConfigStatus) bool {
		a := agentNamed(st, name)
		return a != nil && a.State == s
	}
}

func policyReason(reason string) func(*v1alpha1.HostConfigStatus) bool {
	return func(st *v1alpha1.HostConfigStatus) bool {
		a := agentNamed(st, "host")
		if a == nil {
			return false
		}
		c := meta.FindStatusCondition(a.Conditions, v1alpha1.ConditionPolicyInSync)
		return c != nil && c.Reason == reason
	}
}

func pageFile(vm string, s metav1.ConditionStatus) func(*v1alpha1.HostConfigStatus) bool {
	return func(st *v1alpha1.HostConfigStatus) bool {
		v := vmNamed(st, vm)
		if v == nil {
			return false
		}
		c := meta.FindStatusCondition(v.Conditions, v1alpha1.ConditionPageFileEnabled)
		return c != nil && c.Status == s
	}
}

func all(fs ...func(*v1alpha1.HostConfigStatus) bool) func(*v1alpha1.HostConfigStatus) bool {
	return func(st *v1alpha1.HostConfigStatus) bool {
		for _, f := range fs {
			if !f(st) {
				return false
			}
		}
		return true
	}
}

// states pins every agent's state (host, windows-node-1, docker-host-1;
// linux-node-1 is always Ready), so a case never shows an agent still
// recovering from the previous one.
func states(host, windows, docker v1alpha1.AgentState) func(*v1alpha1.HostConfigStatus) bool {
	return all(agentState("host", host), agentState("linux-node-1", ready),
		agentState("windows-node-1", windows), agentState("docker-host-1", docker))
}

const (
	ready       = v1alpha1.AgentStateReady
	degraded    = v1alpha1.AgentStateDegraded
	unreachable = v1alpha1.AgentStateUnreachable
)

// healthy: every agent Ready, the policy in sync, both Windows VMs with a
// page file, the ledger Ready.
var healthy = all(
	states(ready, ready, ready),
	policyReason(serve.ReasonPolicyInSync),
	pageFile("windows-node-1", metav1.ConditionTrue), pageFile("docker-host-1", metav1.ConditionTrue),
	func(st *v1alpha1.HostConfigStatus) bool {
		return meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionReady)
	},
)

// The cases run in order against one coordinator. Every scenario change
// resets the fake host's policy, and a policy proposal is not repeated for
// the same digest until the host was in sync in between (DESIGN §4.8), so
// every case before pending waits for the policy to be in sync again,
// pending follows an in-sync case, out-of-sync follows pending (the skewed host refuses nothing it is
// not sent), and proposal-failed changes the host total to get a new
// digest.
var checkCases = []checkCase{
	{"healthy", devScenario("64Gi", "", withPageFile, ""), healthy, ExitOK},
	{
		"agent-degraded", devScenario("64Gi", "", withPageFile+", notServing: true", ""),
		all(states(ready, degraded, ready), policyReason(serve.ReasonPolicyInSync)), ExitFailure,
	},
	{
		"agent-unreachable", devScenario("64Gi", "", withPageFile, `, hang: ["*"]`),
		all(states(ready, ready, unreachable), policyReason(serve.ReasonPolicyInSync)), ExitFailure,
	},
	{
		"ledger-frozen", devScenario("64Gi", ", notServing: true", withPageFile, ""),
		all(states(degraded, ready, ready), policyReason(serve.ReasonPolicyInSync), func(st *v1alpha1.HostConfigStatus) bool {
			return meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionLedgerFrozen)
		}), ExitFailure,
	},
	{
		"page-file-disabled", devScenario("64Gi", "", "", ""),
		all(states(ready, ready, ready), pageFile("windows-node-1", metav1.ConditionFalse),
			policyReason(serve.ReasonPolicyInSync)), ExitOK,
	},
	{
		"policy-pending", devScenario("64Gi", ", holdPendingPolicy: true", withPageFile, ""),
		all(states(ready, ready, ready), policyReason(serve.ReasonPolicyPending)), ExitOK,
	},
	{
		"policy-out-of-sync", devScenario("64Gi", ", policyDigestSkew: true", withPageFile, ""),
		all(states(ready, ready, ready), policyReason(serve.ReasonPolicyOutOfSync)), ExitFailure,
	},
	{
		"policy-proposal-failed", devScenario("80Gi", ", policyDigestSkew: true", withPageFile, ""),
		all(states(ready, ready, ready), policyReason(serve.ReasonPolicyProposalFailed)), ExitFailure,
	},
}

// TestCheckGoldenCoordinator runs the real coordinator (HostConfig
// controller, agent tracker, ledger and status writer of internal/serve)
// against its dev fake agents, drives every case through the dev scenario
// ConfigMap, and checks `hvmc check` against the status it writes. Times
// the output prints are normalized: lastSeen to 3 s before the check.
func TestCheckGoldenCoordinator(t *testing.T) {
	requireEnvtest(t)
	ctx := t.Context()

	// Before anything is installed: HostConfig missing.
	runCheckGolden(t, "hostconfig-missing", k8sClient, ExitFailure)

	ns := fmt.Sprintf("hvmc-check-%d", runCounter.Add(1))
	must(t, k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	must(t, k8sClient.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hvmc-hostconfig"},
		Data:       map[string]string{serve.HostConfigKey: checkHostConfig},
	}))
	scenarioCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: serve.DevScenarioConfigMap},
		Data:       map[string]string{serve.DevScenarioKey: checkCases[0].scenario},
	}
	must(t, k8sClient.Create(ctx, scenarioCM))
	must(t, k8sClient.Create(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: serve.LeaderElectionID}}))
	must(t, k8sClient.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "coord"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "coordinator", Image: "hvmc.invalid/hvmc"}}},
	}))
	startCoordinator(t, ns)

	for i, tc := range checkCases {
		if i > 0 {
			scenarioCM.Data[serve.DevScenarioKey] = tc.scenario
			must(t, k8sClient.Update(ctx, scenarioCM))
		}
		hc := waitForStatus(t, tc.name, tc.ready)
		normalize(hc)
		runCheckGolden(t, tc.name, readerWith(t, hc), tc.code)
	}
}

func startCoordinator(t *testing.T, ns string) {
	t.Helper()
	c, err := serve.New(restConfig, serve.Options{
		HTTPAddr: "0", MetricsAddr: "0", HealthAddr: "0",
		HostConfigConfigMap: "hvmc-hostconfig", DevFakeAgents: true,
		PodName: "coord", PodNamespace: ns,
	}, testr.NewWithOptions(t, testr.Options{Verbosity: 0}), serve.WithStatusInterval(200*time.Millisecond), serve.WithIsolation(prometheus.NewRegistry()))
	must(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("coordinator: %v", err)
		}
		// HostConfig is cluster-scoped: the next run starts without it.
		ctx := context.Background()
		hc := &v1alpha1.HostConfig{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.HostConfigName}}
		if err := k8sClient.Delete(ctx, hc); client.IgnoreNotFound(err) != nil {
			t.Errorf("delete HostConfig: %v", err)
		}
		err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hc), hc)
			return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
		})
		if err != nil {
			t.Errorf("HostConfig not deleted: %v", err)
		}
	})
}

// waitForStatus waits until HostConfig status satisfies ok (an unreachable
// agent takes three failed checks of 5 s) and returns HostConfig.
func waitForStatus(t *testing.T, what string, ok func(*v1alpha1.HostConfigStatus) bool) *v1alpha1.HostConfig {
	t.Helper()
	var hc v1alpha1.HostConfig
	err := wait.PollUntilContextTimeout(t.Context(), 100*time.Millisecond, 60*time.Second, true, func(ctx context.Context) (bool, error) {
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: v1alpha1.HostConfigName}, &hc); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		return ok(&hc.Status), nil
	})
	if err != nil {
		var evs corev1.EventList
		_ = k8sClient.List(context.Background(), &evs)
		for _, e := range evs.Items {
			t.Logf("event %s: %s", e.Reason, e.Message)
		}
		t.Fatalf("%s: %v; status: %+v", what, err, hc.Status)
	}
	return &hc
}

// normalize pins what varies between runs: lastSeen (3 s before the check,
// or 1 min for an agent that is not Ready), the generation, and the
// stored-object metadata the fake reader rejects.
func normalize(hc *v1alpha1.HostConfig) {
	hc.ResourceVersion, hc.UID, hc.ManagedFields = "", "", nil
	hc.CreationTimestamp = metav1.Time{}
	hc.Generation, hc.Status.ObservedGeneration = 1, 1
	for i := range hc.Status.Agents {
		a := &hc.Status.Agents[i]
		if a.LastSeen == nil {
			continue
		}
		d := 3 * time.Second
		if a.State != v1alpha1.AgentStateReady {
			d = time.Minute
		}
		a.LastSeen = ago(d)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
