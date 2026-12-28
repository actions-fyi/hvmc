package podstats

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
)

// KubeletPort is the kubelet's HTTPS port.
const KubeletPort = 10250

// maxSummary bounds the size of a kubelet's answer.
const maxSummary = 32 << 20

// Kubelet reads working sets from the kubelets' summary API, directly at each
// node. The kubelet authorizes the call as get on nodes/stats (DESIGN §4.8).
type Kubelet struct {
	// Address returns the host to reach the node's kubelet at.
	Address func(ctx context.Context, node string) (string, error)
	// Port is KubeletPort; tests change it.
	Port   int
	client *http.Client
}

var _ UsageReader = (*Kubelet)(nil)

// NewKubelet returns a Kubelet that authenticates like rc. The kubelets'
// certificates are always verified: against caFile, or against the cluster CA
// of rc when caFile is empty.
func NewKubelet(rc *rest.Config, caFile string, address func(ctx context.Context, node string) (string, error)) (*Kubelet, error) {
	cfg := rest.CopyConfig(rc)
	cfg.Insecure, cfg.ServerName = false, ""
	if caFile != "" {
		cfg.CAFile, cfg.CAData = caFile, nil
	}
	// Nodes are cluster-internal; a proxy for the API server is not for them.
	cfg.Proxy = func(*http.Request) (*url.URL, error) { return nil, nil }
	rt, err := rest.TransportFor(cfg)
	if err != nil {
		return nil, fmt.Errorf("kubelet client: %w", err)
	}
	return &Kubelet{
		Address: address,
		Port:    KubeletPort,
		client: &http.Client{
			Transport: rt,
			// The token is for the kubelet only: never follow it elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// summary is the part of the kubelet's stats/summary answer that is used.
type summary struct {
	Pods []struct {
		PodRef struct {
			UID types.UID `json:"uid"`
		} `json:"podRef"`
		Memory     *memoryStats `json:"memory"`
		Containers []struct {
			Memory *memoryStats `json:"memory"`
		} `json:"containers"`
	} `json:"pods"`
}

type memoryStats struct {
	WorkingSetBytes *int64 `json:"workingSetBytes"`
}

func (m *memoryStats) workingSet() (int64, bool) {
	if m == nil || m.WorkingSetBytes == nil {
		return 0, false
	}
	return *m.WorkingSetBytes, true
}

// WorkingSets implements UsageReader.
func (k *Kubelet) WorkingSets(ctx context.Context, node string) (WorkingSets, error) {
	host, err := k.Address(ctx, node)
	if err != nil {
		return nil, err
	}
	u := url.URL{
		Scheme: "https", Host: net.JoinHostPort(host, strconv.Itoa(k.Port)),
		Path: "/stats/summary", RawQuery: "only_cpu_and_memory=true",
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := k.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return nil, fmt.Errorf("GET %s: %s: %q", u.String(), resp.Status, msg)
	}
	var s summary
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxSummary)).Decode(&s); err != nil {
		return nil, fmt.Errorf("GET %s: %w", u.String(), err)
	}
	return s.workingSets(), nil
}

// workingSets takes each pod's own figure, or the sum of its containers
// where the kubelet reports none for the pod (Windows).
func (s *summary) workingSets() WorkingSets {
	out := make(WorkingSets, len(s.Pods))
	for _, p := range s.Pods {
		ws, ok := p.Memory.workingSet()
		if !ok {
			for _, c := range p.Containers {
				n, _ := c.Memory.workingSet()
				ws += n
			}
		}
		out[p.PodRef.UID] = ws
	}
	return out
}
