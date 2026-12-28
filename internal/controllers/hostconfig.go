// Package controllers holds the coordinator's controllers.
package controllers

import (
	"context"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
	"github.com/actions-fyi/hvmc/internal/agentclient"
	"github.com/actions-fyi/hvmc/internal/hostconfig"
	"github.com/actions-fyi/hvmc/internal/ledger"
	"github.com/actions-fyi/hvmc/internal/pki"
)

// ComponentsRetry is how soon a HostConfig change is retried while the
// leader is still rebuilding its ledger.
const ComponentsRetry = time.Second

// Components are the leader's parts a HostConfig change is applied to. They
// exist once the leader has rebuilt its ledger (DESIGN §3.5, §6).
type Components struct {
	Ledger  *ledger.Ledger
	Tracker *agentclient.Tracker
	Entries *agentclient.ServiceEntries
	// PodData observes the pods on the VMs that are nodes.
	PodData interface {
		Configure(hc *v1alpha1.HostConfig)
	}
	// SetEvents points the tracker's events at a HostConfig object; nil
	// drops them.
	SetEvents func(agentclient.EventEmitter)
	// BeforeConfigure, if set, sees every HostConfig before the tracker
	// does, and nil when HostConfig is deleted (dev fake agents).
	BeforeConfigure func(ctx context.Context, hc *v1alpha1.HostConfig) error
}

// LeaderState reports the leader's Components; false while the ledger is
// not rebuilt yet.
type LeaderState interface {
	Components() (*Components, bool)
}

// HostConfigReconciler applies HostConfig `default` to the leader (DESIGN
// §5): the ledger's configuration, the tracker's agents, the agents'
// service entries and the bootstrap tokens. It runs on the leader only, as
// controllers do.
type HostConfigReconciler struct {
	Client   client.Client
	Recorder events.EventRecorder
	Tokens   *pki.BootstrapTokens
	Leader   LeaderState
	// ConfigMaps in the release namespace whose changes also reconcile
	// HostConfig, e.g. the dev scenario.
	Namespace  string
	ConfigMaps []string

	mu  sync.Mutex
	uid types.UID
}

// SetupWithManager registers the reconciler.
func (r *HostConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	toDefault := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: v1alpha1.HostConfigName}}}
	})
	b := ctrl.NewControllerManagedBy(mgr).
		Named("hostconfig").
		For(&v1alpha1.HostConfig{}, builder.WithPredicates(hostConfigChanged())).
		// A consumed or deleted bootstrap token Secret is replaced.
		Watches(&corev1.Secret{}, toDefault, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetNamespace() == r.Namespace && len(o.GetName()) > len(pki.BootstrapSecretPrefix) &&
				o.GetName()[:len(pki.BootstrapSecretPrefix)] == pki.BootstrapSecretPrefix
		})))
	if len(r.ConfigMaps) > 0 {
		names := map[string]bool{}
		for _, n := range r.ConfigMaps {
			names[n] = true
		}
		b = b.Watches(&corev1.ConfigMap{}, toDefault, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetNamespace() == r.Namespace && names[o.GetName()]
		})))
	}
	if err := b.Complete(r); err != nil {
		return fmt.Errorf("set up the HostConfig controller: %w", err)
	}
	return nil
}

// hostConfigChanged admits events of HostConfig `default` that change what
// the controller applies: create, delete and spec updates. Status updates,
// which the leader's status writer makes on every agent poll, leave the
// generation unchanged and are dropped, so they do not loop back into a
// reconcile. Bootstrap Secret and ConfigMap changes enqueue through their
// own watches.
func hostConfigChanged() predicate.Predicate {
	return predicate.And(
		predicate.NewPredicateFuncs(func(o client.Object) bool { return o.GetName() == v1alpha1.HostConfigName }),
		predicate.GenerationChangedPredicate{},
	)
}

// Reconcile implements reconcile.Reconciler.
func (r *HostConfigReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	if req.Name != v1alpha1.HostConfigName {
		return reconcile.Result{}, nil
	}
	var hc v1alpha1.HostConfig
	switch err := r.Client.Get(ctx, req.NamespacedName, &hc); {
	case apierrors.IsNotFound(err):
		return reconcile.Result{}, r.removed(ctx)
	case err != nil:
		return reconcile.Result{}, fmt.Errorf("get HostConfig: %w", err)
	}

	next, err := r.Tokens.Reconcile(ctx, &hc)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("bootstrap tokens: %w", err)
	}
	res := reconcile.Result{}
	if !next.IsZero() {
		res.RequeueAfter = max(time.Until(next), time.Second)
	}

	comps, ok := r.Leader.Components()
	if !ok {
		res.RequeueAfter = ComponentsRetry
		return res, nil
	}
	cfg, err := hostconfig.ToLedgerConfig(&hc)
	if err != nil {
		r.Recorder.Eventf(&hc, nil, corev1.EventTypeWarning, "InvalidHostConfig", "Configure", "%v", err)
		return res, nil // a new generation reconciles again
	}
	r.mu.Lock()
	if r.uid != hc.UID {
		// HostConfig was (re)created: events regard the new object.
		r.uid = hc.UID
		comps.SetEvents(agentclient.NewRecorderEmitter(r.Recorder, &hc))
	}
	r.mu.Unlock()
	if comps.BeforeConfigure != nil {
		if err := comps.BeforeConfigure(ctx, &hc); err != nil {
			return res, err
		}
	}
	comps.Ledger.Configure(cfg)
	comps.PodData.Configure(&hc)
	comps.Entries.Configure(&hc)
	if err := comps.Tracker.Configure(ctx, &hc); err != nil {
		// Address errors leave the agent tracked (it turns Unreachable);
		// retried with the next change or token requeue.
		r.Recorder.Eventf(&hc, nil, corev1.EventTypeWarning, "AgentConfigurationFailed", "Configure", "%v", err)
	}
	return res, nil
}

// removed handles a deleted HostConfig: its tokens and service entries go,
// the tracker drops every agent. The ledger keeps its last configuration;
// with no agents it is frozen.
func (r *HostConfigReconciler) removed(ctx context.Context) error {
	if _, err := r.Tokens.Reconcile(ctx, nil); err != nil {
		return fmt.Errorf("bootstrap tokens: %w", err)
	}
	comps, ok := r.Leader.Components()
	if !ok {
		return nil // the rebuild configures from the current state
	}
	r.mu.Lock()
	r.uid = ""
	r.mu.Unlock()
	comps.SetEvents(nil)
	comps.PodData.Configure(nil)
	comps.Entries.Configure(nil)
	if comps.BeforeConfigure != nil {
		if err := comps.BeforeConfigure(ctx, nil); err != nil {
			return err
		}
	}
	if err := comps.Tracker.Configure(ctx, nil); err != nil {
		return fmt.Errorf("tracker: %w", err)
	}
	return nil
}
