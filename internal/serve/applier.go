package serve

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
	"github.com/actions-fyi/hvmc/internal/hostconfig"
)

// The chart ships HostConfig `default` in a ConfigMap (DESIGN §11); the
// leader server-side applies it with this field manager whenever the
// ConfigMap changes. Force takes fields back from edits made with another
// manager: the chart values are the source of truth unless
// hostConfig.existing.
const (
	HostConfigKey          = "hostconfig.yaml"
	HostConfigFieldManager = "hvmc-chart"
)

// hostConfigApplier applies the HostConfig of one ConfigMap.
type hostConfigApplier struct {
	client    client.Client
	recorder  events.EventRecorder
	namespace string
	name      string
}

func (a *hostConfigApplier) setup(mgr ctrl.Manager) error {
	err := ctrl.NewControllerManagedBy(mgr).
		Named("hostconfig-configmap").
		For(&corev1.ConfigMap{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetNamespace() == a.namespace && o.GetName() == a.name
		}))).
		// A deleted HostConfig is applied again.
		Watches(&v1alpha1.HostConfig{}, handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: a.namespace, Name: a.name}}}
		}), builder.WithPredicates(predicate.Funcs{
			CreateFunc:  func(event.CreateEvent) bool { return false },
			UpdateFunc:  func(event.UpdateEvent) bool { return false },
			GenericFunc: func(event.GenericEvent) bool { return false },
		})).
		Complete(a)
	if err != nil {
		return fmt.Errorf("set up the HostConfig ConfigMap controller: %w", err)
	}
	return nil
}

func (a *hostConfigApplier) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	if req.Namespace != a.namespace || req.Name != a.name {
		return reconcile.Result{}, nil
	}
	var cm corev1.ConfigMap
	if err := a.client.Get(ctx, req.NamespacedName, &cm); err != nil {
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil // uninstall: HostConfig is not owned by the ConfigMap
		}
		return reconcile.Result{}, fmt.Errorf("get ConfigMap: %w", err)
	}
	u, err := hostConfigManifest([]byte(cm.Data[HostConfigKey]))
	if err != nil {
		a.recorder.Eventf(&cm, nil, corev1.EventTypeWarning, "InvalidHostConfig", "Apply", "%v", err)
		return reconcile.Result{}, nil // a new ConfigMap version reconciles again
	}
	err = a.client.Apply(ctx, client.ApplyConfigurationFromUnstructured(u),
		client.FieldOwner(HostConfigFieldManager), client.ForceOwnership)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("apply HostConfig from ConfigMap %s: %w", a.name, err)
	}
	return reconcile.Result{}, nil
}

// hostConfigManifest checks a HostConfig manifest strictly and returns it
// as the object to apply: HostConfig `default` with only the fields the
// manifest sets, never status.
func hostConfigManifest(data []byte) (*unstructured.Unstructured, error) {
	hc, err := hostconfig.Parse(data)
	if err != nil {
		return nil, err
	}
	if hc.Name != "" && hc.Name != v1alpha1.HostConfigName {
		return nil, fmt.Errorf("HostConfig is named %q, want %q", hc.Name, v1alpha1.HostConfigName)
	}
	var obj map[string]any
	if err := yaml.Unmarshal(data, &obj); err != nil {
		return nil, fmt.Errorf("parse HostConfig: %w", err)
	}
	u := &unstructured.Unstructured{Object: obj}
	unstructured.RemoveNestedField(u.Object, "status")
	u.SetAPIVersion(v1alpha1.GroupVersion.String())
	u.SetKind(hostconfig.Kind)
	u.SetName(v1alpha1.HostConfigName)
	return u, nil
}
