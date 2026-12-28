package podstats

import (
	"context"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"k8s.io/client-go/rest"
)

// testSummary has a Linux pod, a Windows pod without a figure of its own, and
// a pod that has not started.
const testSummary = `{
  "node": {"nodeName": "node-1", "memory": {"workingSetBytes": 999}},
  "pods": [
    {"podRef": {"name": "a", "namespace": "x", "uid": "linux"}, "memory": {"workingSetBytes": 100},
     "containers": [{"name": "c", "memory": {"workingSetBytes": 60}}]},
    {"podRef": {"name": "b", "namespace": "x", "uid": "windows"},
     "containers": [{"name": "c", "memory": {"workingSetBytes": 10}}, {"name": "d", "memory": {"workingSetBytes": 20}}, {"name": "e"}]},
    {"podRef": {"name": "c", "namespace": "x", "uid": "starting"}, "containers": null}
  ]}`

// stubKubelet serves h over TLS and returns a Kubelet for it that trusts its
// certificate if trust is set.
func stubKubelet(t *testing.T, trust bool, h http.HandlerFunc) *Kubelet {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	ca := ""
	if trust {
		ca = filepath.Join(t.TempDir(), "ca.crt")
		if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// Insecure is set to prove that it is not taken over.
	rc := &rest.Config{Host: "https://api.example.com", BearerToken: "sa-token", TLSClientConfig: rest.TLSClientConfig{Insecure: true}}
	k, err := NewKubelet(rc, ca, func(context.Context, string) (string, error) { return host, nil })
	if err != nil {
		t.Fatal(err)
	}
	if k.Port, err = strconv.Atoi(port); err != nil {
		t.Fatal(err)
	}
	return k
}

func TestKubeletWorkingSets(t *testing.T) {
	k := stubKubelet(t, true, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.String() != "/stats/summary?only_cpu_and_memory=true" || r.Header.Get("Authorization") != "Bearer sa-token" {
			t.Errorf("request %s %s, Authorization %q", r.Method, r.URL, r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(testSummary))
	})
	got, err := k.WorkingSets(t.Context(), "node-1")
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(WorkingSets{"linux": 100, "windows": 30, "starting": 0}, got); diff != "" {
		t.Errorf("working sets (-want +got):\n%s", diff)
	}
}

func TestKubeletErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		trust bool
		h     http.HandlerFunc
		want  string
	}{
		{"unknown CA", false, func(http.ResponseWriter, *http.Request) { t.Error("request sent to an unverified kubelet") }, "certificate"},
		{"forbidden", true, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no nodes/stats", http.StatusForbidden) }, "403 Forbidden"},
		{"redirect", true, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/stats/summary" {
				t.Error("redirect followed")
			}
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		}, "302 Found"},
		{"not JSON", true, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) }, "invalid character"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := stubKubelet(t, tc.trust, tc.h).WorkingSets(t.Context(), "node-1")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want %q", err, tc.want)
			}
		})
	}
}
