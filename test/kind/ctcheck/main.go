// Command ctcheck verifies a chart installation on a test cluster (the
// ct install CI job, DESIGN §11, §12), through $KUBECONFIG:
//
//	ctcheck installed   -namespace NS   every coordinator replica Ready, one
//	                                    leader pod, HostConfig Ready with its
//	                                    agents Ready and the host agent's
//	                                    policy in sync
//	ctcheck leader      -namespace NS   print the leader pod, the Lease
//	                                    holder and its transitions, to
//	                                    compare across a helm upgrade
//	ctcheck uninstalled -namespace NS   no hvmc object is left: no CRD, no
//	                                    cluster-scoped object and nothing in
//	                                    NS (Events excepted: the API server
//	                                    expires them)
//
// Every check is retried until -timeout.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
)

const (
	deployment  = "hvmc-coordinator"
	leaderLabel = "hvmc.fax.fyi/leader"
	partOfLabel = "app.kubernetes.io/part-of"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: ctcheck installed|uninstalled -namespace NS [-timeout D]")
		os.Exit(2)
	}
	mode := os.Args[1]
	fs := flag.NewFlagSet(mode, flag.ExitOnError)
	ns := fs.String("namespace", "", "release namespace")
	timeout := fs.Duration("timeout", 3*time.Minute, "how long to retry")
	_ = fs.Parse(os.Args[2:])
	if *ns == "" {
		fmt.Fprintln(os.Stderr, "-namespace is required")
		os.Exit(2)
	}
	if err := run(mode, *ns, *timeout); err != nil {
		fmt.Fprintf(os.Stderr, "ctcheck %s: %v\n", mode, err)
		os.Exit(1)
	}
	if mode != "leader" { // its output is compared verbatim
		fmt.Printf("ctcheck %s: ok\n", mode)
	}
}

func run(mode, ns string, timeout time.Duration) error {
	rc, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	switch mode {
	case "installed", "leader":
		scheme := runtime.NewScheme()
		if err := clientgoscheme.AddToScheme(scheme); err != nil {
			return err
		}
		if err := v1alpha1.AddToScheme(scheme); err != nil {
			return err
		}
		c, err := client.New(rc, client.Options{Scheme: scheme})
		if err != nil {
			return err
		}
		if mode == "leader" {
			return eventually(ctx, func() error { return leader(ctx, c, ns) })
		}
		return eventually(ctx, func() error { return installed(ctx, c, ns) })
	case "uninstalled":
		return eventually(ctx, func() error { return uninstalled(ctx, rc, ns) })
	default:
		return fmt.Errorf("unknown mode %q", mode)
	}
}

// installed: all replicas Ready, exactly one pod labelled leader, HostConfig
// Ready with every agent Ready, and PolicyInSync on every host agent: the
// dev fake agents activate the policy the coordinator proposes, so this
// covers propose → activate → in sync end to end.
func installed(ctx context.Context, c client.Client, ns string) error {
	var d appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: deployment}, &d); err != nil {
		return err
	}
	want := int32(1)
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	if want < 2 || d.Status.ReadyReplicas != want {
		return fmt.Errorf("deployment %s: %d of %d replicas ready, want at least 2 replicas all ready", deployment, d.Status.ReadyReplicas, want)
	}
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{leaderLabel: "true"}); err != nil {
		return err
	}
	if len(pods.Items) != 1 {
		return fmt.Errorf("%d pods labelled %s=true, want 1", len(pods.Items), leaderLabel)
	}
	var hc v1alpha1.HostConfig
	if err := c.Get(ctx, client.ObjectKey{Name: v1alpha1.HostConfigName}, &hc); err != nil {
		return err
	}
	return hostConfigReady(&hc)
}

// hostConfigReady: HostConfig Ready, every declared agent Ready, and
// PolicyInSync on every host agent.
func hostConfigReady(hc *v1alpha1.HostConfig) error {
	if !meta.IsStatusConditionTrue(hc.Status.Conditions, v1alpha1.ConditionReady) {
		return fmt.Errorf("HostConfig %s is not Ready: %+v", hc.Name, hc.Status.Conditions)
	}
	declared := len(hc.Spec.Agents) + len(hc.Spec.VMs)
	if len(hc.Status.Agents) != declared {
		return fmt.Errorf("HostConfig status lists %d agents, want %d", len(hc.Status.Agents), declared)
	}
	host := map[string]bool{}
	for _, a := range hc.Spec.Agents {
		host[a.Name] = true
	}
	for _, a := range hc.Status.Agents {
		if a.State != v1alpha1.AgentStateReady {
			return fmt.Errorf("agent %s is %q, want Ready", a.Name, a.State)
		}
		if c := meta.FindStatusCondition(a.Conditions, v1alpha1.ConditionPolicyInSync); host[a.Name] && (c == nil || c.Status != metav1.ConditionTrue) {
			return fmt.Errorf("host agent %s: PolicyInSync is %+v, want True", a.Name, c)
		}
	}
	return nil
}

// leader prints "<pod> <holderIdentity> <leaseTransitions>" once exactly
// one pod is labelled leader and the Lease has a holder.
func leader(ctx context.Context, c client.Client, ns string) error {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{leaderLabel: "true"}); err != nil {
		return err
	}
	if len(pods.Items) != 1 {
		return fmt.Errorf("%d pods labelled %s=true, want 1", len(pods.Items), leaderLabel)
	}
	var lease coordinationv1.Lease
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: deployment}, &lease); err != nil {
		return err
	}
	holder := lease.Spec.HolderIdentity
	if holder == nil || *holder == "" {
		return fmt.Errorf("lease %s has no holder", deployment)
	}
	var transitions int32
	if lease.Spec.LeaseTransitions != nil {
		transitions = *lease.Spec.LeaseTransitions
	}
	fmt.Printf("%s %s %d\n", pods.Items[0].Name, *holder, transitions)
	return nil
}

// uninstalled lists every listable resource type, cluster-scoped and in
// ns, and reports objects that belong to hvmc: named hvmc*, labelled
// part-of=hvmc, or of an hvmc.fax.fyi type (whose CRDs must be gone).
func uninstalled(ctx context.Context, rc *rest.Config, ns string) error {
	disc, err := discovery.NewDiscoveryClientForConfig(rc)
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(rc)
	if err != nil {
		return err
	}
	// A group that fails discovery is not looked at, so it fails the
	// check (retried until -timeout) rather than passing it.
	lists, err := discovery.ServerPreferredResources(disc)
	if err != nil {
		return fmt.Errorf("discovery: %w", err)
	}
	var left []string
	for _, l := range lists {
		found, err := leftovers(ctx, dyn, l, ns)
		if err != nil {
			return err
		}
		left = append(left, found...)
	}
	if len(left) > 0 {
		return errors.New("left after uninstall: " + strings.Join(left, ", "))
	}
	return nil
}

// leftovers returns the hvmc objects of one API group version.
func leftovers(ctx context.Context, dyn dynamic.Interface, l *metav1.APIResourceList, ns string) ([]string, error) {
	gv, err := schema.ParseGroupVersion(l.GroupVersion)
	if err != nil {
		return nil, err
	}
	if gv.Group == v1alpha1.GroupVersion.Group {
		return []string{"API group " + gv.Group + " is still served"}, nil
	}
	var left []string
	for _, r := range l.APIResources {
		if !slices.Contains(r.Verbs, "list") || strings.Contains(r.Name, "/") || r.Name == "events" {
			continue
		}
		objs, err := listAll(ctx, dyn.Resource(gv.WithResource(r.Name)), r.Namespaced, ns)
		switch {
		case apierrors.IsForbidden(err), apierrors.IsMethodNotSupported(err), apierrors.IsNotFound(err):
			continue // a type that cannot be listed (or is gone): nothing of it can be left
		case err != nil:
			return nil, fmt.Errorf("list %s: %w", gv.WithResource(r.Name), err)
		}
		for _, o := range objs {
			if isHVMC(o) {
				left = append(left, fmt.Sprintf("%s %s/%s", gv.WithResource(r.Name), o.GetNamespace(), o.GetName()))
			}
		}
	}
	return left, nil
}

func isHVMC(o metav1.Object) bool {
	return strings.HasPrefix(o.GetName(), "hvmc") || o.GetLabels()[partOfLabel] == "hvmc"
}

func listAll(ctx context.Context, ri dynamic.NamespaceableResourceInterface, namespaced bool, ns string) ([]metav1.Object, error) {
	var lister dynamic.ResourceInterface = ri
	if namespaced {
		lister = ri.Namespace(ns)
	}
	list, err := lister.List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]metav1.Object, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, &list.Items[i])
	}
	return out, nil
}

// eventually retries check every 2 s until it passes or ctx ends; the last
// failure is the error.
func eventually(ctx context.Context, check func() error) error {
	for {
		err := check()
		if err == nil {
			return nil
		}
		fmt.Fprintf(os.Stderr, "not yet: %v\n", err)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(2 * time.Second):
		}
	}
}
