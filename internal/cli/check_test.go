package cli

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
	"github.com/actions-fyi/hvmc/internal/serve"
)

// checkGoldenDir holds the golden output of `hvmc check`: one .txt and one
// .json per case. The envtest cases (check_envtest_test.go) take their
// status from a real coordinator; the cases here hand-write it for what dev
// fake agents cannot produce (they serve without TLS, so there is no
// certificate) or what validation keeps out of the API.
var checkGoldenDir = filepath.Join("testdata", "check")

// runCheckGolden runs `hvmc check` (text and JSON) against r, compares both
// with the golden files of name, and checks the exit code.
func runCheckGolden(t *testing.T, name string, r client.Reader, wantCode int) {
	t.Helper()
	e := env{now: func() time.Time { return testNow }, reader: func(string, string) (client.Reader, string, error) { return r, "", nil }}
	for _, ext := range []string{".txt", ".json"} {
		args := []string{"check"}
		if ext == ".json" {
			args = append(args, "-o", "json")
		}
		code, out, errOut := runCLIEnv(t, e, args...)
		if code != wantCode {
			t.Errorf("%s%s: exit code %d, want %d (stderr %q)", name, ext, code, wantCode, errOut)
		}
		if wantCode == ExitFailure && !strings.Contains(errOut, "checks failed") {
			t.Errorf("%s%s: stderr %q lacks the failure count", name, ext, errOut)
		}
		if ext == ".json" && !json.Valid([]byte(out)) {
			t.Errorf("%s.json is not valid JSON", name)
		}
		golden(t, filepath.Join(checkGoldenDir, name+ext), out)
	}
}

func checkScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s, err := serve.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func readerWith(t *testing.T, objs ...client.Object) client.Reader {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(checkScheme(t)).WithObjects(objs...).Build()
}

func ago(d time.Duration) *metav1.Time {
	m := metav1.NewTime(testNow.Add(-d))
	return &m
}

func cond(typ string, s metav1.ConditionStatus, reason, msg string) metav1.Condition {
	return metav1.Condition{Type: typ, Status: s, Reason: reason, Message: msg, LastTransitionTime: *ago(time.Hour)}
}

// handHostConfig is a healthy HostConfig with one host agent and one
// facade-only Windows VM, its status written by hand.
func handHostConfig() *v1alpha1.HostConfig {
	base := resource.MustParse("3Gi")
	expiry := metav1.NewTime(testNow.Add(25 * 24 * time.Hour))
	agent := func(name string, host bool) v1alpha1.AgentStatus {
		a := v1alpha1.AgentStatus{
			Name: name, State: v1alpha1.AgentStateReady, Version: "v0.2.0", LastSeen: ago(3 * time.Second), CertExpiry: &expiry,
			Conditions: []metav1.Condition{
				cond(v1alpha1.ConditionReady, metav1.ConditionTrue, "Serving", ""),
				cond(v1alpha1.ConditionCertificateValid, metav1.ConditionTrue, serve.ReasonCertValid, ""),
			},
		}
		if host {
			a.Conditions = append(a.Conditions, cond(v1alpha1.ConditionPolicyInSync, metav1.ConditionTrue, serve.ReasonPolicyInSync, "active policy sha256:0123"))
		}
		return a
	}
	return &v1alpha1.HostConfig{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.HostConfigName, Generation: 1},
		Spec: v1alpha1.HostConfigSpec{
			Agents: []v1alpha1.AgentSpec{{Name: "host", Role: v1alpha1.AgentRoleHost, DNSName: "hyperv-01.example.com"}},
			VMs: []v1alpha1.VMSpec{{
				Name: "docker-host-1", GuestOS: v1alpha1.GuestOSWindows, Mode: v1alpha1.VMModeStatic, Base: base,
				GuestAgent: &v1alpha1.GuestAgentSpec{DNSName: "docker-host-1.example.com"},
			}},
		},
		Status: v1alpha1.HostConfigStatus{
			ObservedGeneration: 1,
			Agents:             []v1alpha1.AgentStatus{agent("docker-host-1", false), agent("host", true)},
			VMs:                []v1alpha1.VMStatus{{Name: "docker-host-1", State: v1alpha1.VMStateReady}},
			Conditions: []metav1.Condition{
				cond(v1alpha1.ConditionReady, metav1.ConditionTrue, serve.ReasonHostAgentReady, ""),
				cond(v1alpha1.ConditionLedgerFrozen, metav1.ConditionFalse, serve.ReasonHostAgentReady, ""),
			},
		},
	}
}

func agentEntry(hc *v1alpha1.HostConfig, name string) *v1alpha1.AgentStatus {
	for i := range hc.Status.Agents {
		if hc.Status.Agents[i].Name == name {
			return &hc.Status.Agents[i]
		}
	}
	panic("no agent " + name)
}

// addNode adds a healthy fixed Linux node whose VM entry has condition c.
func addNode(hc *v1alpha1.HostConfig, c metav1.Condition) {
	hc.Spec.VMs = append(hc.Spec.VMs, v1alpha1.VMSpec{
		Name: "linux-node-1", Node: "linux-node-1", GuestOS: v1alpha1.GuestOSLinux, Mode: v1alpha1.VMModeFixed, Base: resource.MustParse("3Gi"),
	})
	node := agentEntry(hc, "docker-host-1").DeepCopy()
	node.Name = "linux-node-1"
	hc.Status.Agents = append(hc.Status.Agents, *node)
	hc.Status.VMs = append(hc.Status.VMs, v1alpha1.VMStatus{Name: "linux-node-1", State: v1alpha1.VMStateReady, Conditions: []metav1.Condition{c}})
}

// TestCheckGoldenHandWritten covers what the dev fake agents cannot
// produce: certificates (they serve without TLS), and conditions of nodes.
func TestCheckGoldenHandWritten(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*v1alpha1.HostConfig)
		code   int
	}{
		{"cert-valid", func(*v1alpha1.HostConfig) {}, ExitOK},
		{"cert-rotation-failing", func(hc *v1alpha1.HostConfig) {
			// Inside the last third of the 30-day lifetime and not rotated.
			expiry := metav1.NewTime(testNow.Add(6 * 24 * time.Hour))
			agentEntry(hc, "host").CertExpiry = &expiry
		}, ExitOK},
		{"cert-expired", func(hc *v1alpha1.HostConfig) {
			a := agentEntry(hc, "docker-host-1")
			a.CertExpiry = ago(2 * time.Hour)
			a.State = v1alpha1.AgentStateUnreachable
			a.LastSeen = ago(2 * time.Hour)
			a.Conditions = []metav1.Condition{
				cond(v1alpha1.ConditionReady, metav1.ConditionFalse, "Unreachable",
					`rpc error: code = Unavailable desc = connection error: desc = "transport: authentication handshake failed: tls: failed to verify certificate: x509: certificate has expired or is not yet valid"`),
				cond(v1alpha1.ConditionCertificateValid, metav1.ConditionFalse, serve.ReasonCertInvalid, "the agent's certificate is outside its validity period"),
			}
		}, ExitFailure},
		{"identity-mismatch", func(hc *v1alpha1.HostConfig) {
			a := agentEntry(hc, "docker-host-1")
			a.State = v1alpha1.AgentStateUnreachable
			a.LastSeen = ago(10 * time.Minute)
			a.Conditions[0] = cond(v1alpha1.ConditionReady, metav1.ConditionFalse, "Unreachable",
				`rpc error: code = Unavailable desc = connection error: desc = "transport: authentication handshake failed: tls: failed to verify certificate: x509: certificate is valid for other-host.example.com, not docker-host-1.example.com"`)
		}, ExitFailure},
		{"ledger-not-ready", func(hc *v1alpha1.HostConfig) {
			// Ready False without LedgerFrozen: not what the coordinator
			// writes, but check must not report a freeze.
			hc.Status.Conditions[0] = cond(v1alpha1.ConditionReady, metav1.ConditionFalse, "Example", "set by hand")
		}, ExitFailure},
		{"kubelet-capacity-stale", func(hc *v1alpha1.HostConfig) {
			addNode(hc, cond(v1alpha1.ConditionKubeletCapacityStale, metav1.ConditionTrue, v1alpha1.ReasonKubeletCapacityStale,
				"kubelet started with less memory and can use 8Gi of 16Gi; 8Gi are lost to pods until kubelet restarts at full size"))
			vm := &hc.Spec.VMs[len(hc.Spec.VMs)-1]
			vm.Mode, vm.Policy = v1alpha1.VMModeStatic, &v1alpha1.VMPolicy{Min: resource.MustParse("6Gi"), Max: resource.MustParse("16Gi")}
		}, ExitOK},
		{"dynamic-memory-on", func(hc *v1alpha1.HostConfig) {
			addNode(hc, cond(v1alpha1.ConditionDynamicMemoryEnabled, metav1.ConditionTrue, v1alpha1.ReasonDynamicMemoryEnabled,
				"Hyper-V Dynamic Memory is on, but mode fixed needs static memory; turn it off while the VM is off"))
		}, ExitOK},
		{"pod-data-stale", func(hc *v1alpha1.HostConfig) {
			addNode(hc, cond(v1alpha1.ConditionPodDataFresh, metav1.ConditionFalse, v1alpha1.ReasonPodDataStale, ""))
		}, ExitOK},
		{"pod-data-missing", func(hc *v1alpha1.HostConfig) {
			addNode(hc, cond(v1alpha1.ConditionPodDataFresh, metav1.ConditionFalse, v1alpha1.ReasonPodDataMissing, ""))
		}, ExitFailure},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hc := handHostConfig()
			tc.mutate(hc)
			runCheckGolden(t, tc.name, readerWith(t, hc), tc.code)
		})
	}
}

func TestCheckUsage(t *testing.T) {
	code, _, errOut := runCLI(t, "check", "-o", "yaml")
	if code != ExitUsage || !strings.Contains(errOut, `--output "yaml"`) {
		t.Errorf("check -o yaml: code %d, stderr %q", code, errOut)
	}
	code, _, errOut = runCLI(t, "check", "extra")
	if code != ExitUsage {
		t.Errorf("check extra: code %d, stderr %q", code, errOut)
	}
	code, _, errOut = runCLI(t, "check", "--probe-resize", "--vm", "probe-1")
	if code != ExitFailure || !strings.Contains(errOut, "not implemented yet") {
		t.Errorf("check --probe-resize: code %d, stderr %q", code, errOut)
	}
}

func TestCheckReadError(t *testing.T) {
	boom := errors.New("connection refused")
	e := env{now: func() time.Time { return testNow }, reader: func(string, string) (client.Reader, string, error) { return nil, "", boom }}
	code, out, errOut := runCLIEnv(t, e, "check")
	if code != ExitFailure || out != "" || !strings.Contains(errOut, "connection refused") {
		t.Errorf("code %d, stdout %q, stderr %q", code, out, errOut)
	}
}

// TestCheckJSONKeys pins the top-level and agent keys of --output json.
func TestCheckJSONKeys(t *testing.T) {
	var out map[string]any
	data, err := json.Marshal(toCheckJSON(buildCheckReport(handHostConfig(), testNow)))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"at", "result", "hostConfig", "ledger", "agents", "vms", "findings"} {
		if _, ok := out[k]; !ok {
			t.Errorf("key %q missing", k)
		}
	}
	agent := out["agents"].([]any)[0].(map[string]any)
	for _, k := range []string{"name", "role", "level", "state", "lastSeen", "identity", "certificate", "certExpiry", "renewAt"} {
		if _, ok := agent[k]; !ok {
			t.Errorf("agent key %q missing", k)
		}
	}
}
