package controllers

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/actions-fyi/hvmc/api/v1alpha1"
)

func hostConfig(name string, gen int64, agents int) *v1alpha1.HostConfig {
	hc := &v1alpha1.HostConfig{ObjectMeta: metav1.ObjectMeta{Name: name, Generation: gen}}
	for range agents {
		hc.Status.Agents = append(hc.Status.Agents, v1alpha1.AgentStatus{Name: "host"})
	}
	return hc
}

func TestHostConfigChanged(t *testing.T) {
	p := hostConfigChanged()
	def := v1alpha1.HostConfigName
	if !p.Create(event.CreateEvent{Object: hostConfig(def, 1, 0)}) {
		t.Error("create of HostConfig default dropped")
	}
	if !p.Delete(event.DeleteEvent{Object: hostConfig(def, 1, 0)}) {
		t.Error("delete of HostConfig default dropped")
	}
	if p.Update(event.UpdateEvent{ObjectOld: hostConfig(def, 1, 0), ObjectNew: hostConfig(def, 1, 1)}) {
		t.Error("status-only update (same generation) admitted: the status writer would retrigger the reconcile")
	}
	if !p.Update(event.UpdateEvent{ObjectOld: hostConfig(def, 1, 0), ObjectNew: hostConfig(def, 2, 0)}) {
		t.Error("spec update (new generation) dropped")
	}
	if p.Update(event.UpdateEvent{ObjectOld: hostConfig("other", 1, 0), ObjectNew: hostConfig("other", 2, 0)}) || p.Create(event.CreateEvent{Object: hostConfig("other", 1, 0)}) {
		t.Error("events of another HostConfig admitted")
	}
}
