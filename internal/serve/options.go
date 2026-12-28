// Package serve runs the coordinator (`hvmc serve`, DESIGN §6): a
// controller-runtime manager whose leader owns the ledger, talks to the
// agents, publishes their service entries and writes HostConfig status.
package serve

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/pflag"
)

// Environment variables the chart sets from the downward API (DESIGN §6).
const (
	EnvPodName      = "POD_NAME"
	EnvPodNamespace = "POD_NAMESPACE"
)

// LeaderElectionID is the Lease the coordinator replicas compete for.
const LeaderElectionID = "hvmc-coordinator"

// Options is the process interface the chart relies on (DESIGN §6).
type Options struct {
	// LeaderElect enables leader election; without it the process acts as
	// the leader (single replica, tests).
	LeaderElect bool
	// HTTPAddr serves the enrollment endpoint (and, from M4, the facade).
	HTTPAddr string
	// MetricsAddr serves Prometheus metrics; "0" disables them.
	MetricsAddr string
	// HealthAddr serves /healthz and /readyz.
	HealthAddr string
	// HostConfigConfigMap names the ConfigMap holding the chart-rendered
	// HostConfig; empty when hostConfig.existing (HostConfig is managed
	// directly).
	HostConfigConfigMap string
	// ExistingCASecret names an operator-provided CA Secret.
	ExistingCASecret string
	// KubeletCAFile holds the CA certificates that sign the kubelets' serving
	// certificates; empty: the cluster CA of the ServiceAccount.
	KubeletCAFile string
	// DevFakeAgents runs in-process fake agents (dev and CI only).
	DevFakeAgents bool

	// PodName and PodNamespace identify the coordinator's own pod; the
	// namespace is the release namespace.
	PodName      string
	PodNamespace string
}

// AddFlags registers the flags of `hvmc serve` on fs.
func (o *Options) AddFlags(fs *pflag.FlagSet) {
	fs.BoolVar(&o.LeaderElect, "leader-elect", false, "enable leader election (Lease "+LeaderElectionID+" in the release namespace)")
	fs.StringVar(&o.HTTPAddr, "http-bind-address", ":8080", "address of the HTTP listener (enrollment)")
	fs.StringVar(&o.MetricsAddr, "metrics-bind-address", ":9090", `address of the metrics listener; "0" disables it`)
	fs.StringVar(&o.HealthAddr, "health-probe-bind-address", ":8081", "address of /healthz and /readyz")
	fs.StringVar(&o.HostConfigConfigMap, "hostconfig-configmap", "", "ConfigMap holding the chart-rendered HostConfig (key hostconfig.yaml); empty when HostConfig is managed directly")
	fs.StringVar(&o.ExistingCASecret, "existing-ca-secret", "", "operator-provided CA Secret (kubernetes.io/tls) instead of the generated hvmc-ca")
	fs.StringVar(&o.KubeletCAFile, "kubelet-ca-file", "", "CA certificates (PEM) that sign the kubelets' serving certificates; empty: the cluster CA")
	fs.BoolVar(&o.DevFakeAgents, "dev-fake-agents", false, "DEV/CI ONLY: run in-process fake agents instead of connecting to real ones")
}

// FromEnv fills PodName and PodNamespace from the downward API variables
// where they are not set yet.
func (o *Options) FromEnv() {
	if o.PodName == "" {
		o.PodName = os.Getenv(EnvPodName)
	}
	if o.PodNamespace == "" {
		o.PodNamespace = os.Getenv(EnvPodNamespace)
	}
}

// Validate reports missing settings.
func (o *Options) Validate() error {
	var errs []error
	if o.PodNamespace == "" {
		errs = append(errs, fmt.Errorf("%s is not set (the release namespace)", EnvPodNamespace))
	}
	if o.PodName == "" {
		errs = append(errs, fmt.Errorf("%s is not set (the coordinator's pod)", EnvPodName))
	}
	return errors.Join(errs...)
}
