// Copyright Istio Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package model

import (
	"testing"
	"time"

	meta "istio.io/api/meta/v1alpha1"
	api "istio.io/api/networking/v1alpha1"
	selectorpb "istio.io/api/type/v1beta1"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
	"istio.io/istio/pkg/util/sets"
)

func setupInboundTrafficPolicyController(t *testing.T, configs ...config.Config) (*InboundTrafficPolicyController, *FakeStore) {
	t.Helper()
	return setupInboundTrafficPolicyControllerWithUpdater(t, nil, configs...)
}

func setupInboundTrafficPolicyControllerWithUpdater(t *testing.T, updater XDSUpdater, configs ...config.Config) (*InboundTrafficPolicyController, *FakeStore) {
	t.Helper()
	stop := test.NewStop(t)
	store := NewFakeStore()
	for _, cfg := range configs {
		_, err := store.Create(cfg)
		assert.NoError(t, err)
	}
	controller := NewInboundTrafficPolicyController(store, InboundTrafficPolicyControllerOptions{
		KrtDebugger: krt.GlobalDebugHandler, XDSUpdater: updater,
	})
	if recorder, ok := updater.(*inboundPolicyUpdater); ok {
		recorder.controller = controller
	}
	go store.Run(stop)
	go controller.Run(stop)
	if !kube.WaitForCacheSync("test", stop, store.HasSynced, controller.HasSynced) {
		t.Fatal("policy controller did not sync")
	}
	return controller, store
}

func TestInboundTrafficPolicyControllerSnapshot(t *testing.T) {
	first := inboundPolicy("apps", "a", &api.InboundTrafficPolicy{})
	second := inboundPolicy("apps", "b", &api.InboundTrafficPolicy{})
	first.CreationTimestamp = time.Unix(1, 0)
	second.CreationTimestamp = time.Unix(2, 0)
	other := inboundPolicy("other", "default", &api.InboundTrafficPolicy{})
	controller, store := setupInboundTrafficPolicyController(t, second, first, other)
	original := controller.Snapshot("root")
	assert.Equal(t, original.byNamespace["apps"][0].Name, "a")
	assert.Equal(t, original.byNamespace["apps"][1].Name, "b")
	otherGroup := *controller.namespaces.GetKey("other")

	// Updating a creation time changes the tie-break order, even when the spec is identical.
	first.CreationTimestamp = time.Unix(3, 0)
	_, err := store.Update(first)
	assert.NoError(t, err)
	assert.EventuallyEqual(t, func() string { return controller.Snapshot("root").byNamespace["apps"][0].Name }, "b")
	current := controller.Snapshot("root")
	assert.Equal(t, original.byNamespace["apps"][0].Name, "a")
	assert.Equal(t, original.byNamespace["apps"][0].CreationTimestamp, time.Unix(1, 0))
	assert.Equal(t, *controller.namespaces.GetKey("other") == otherGroup, true)
	assert.Equal(t, &original.byNamespace["other"][0] == &current.byNamespace["other"][0], true)

	assert.NoError(t, store.Delete(gvk.InboundTrafficPolicy, "b", "apps", nil))
	assert.EventuallyEqual(t, func() int { return len(controller.Snapshot("root").byNamespace["apps"]) }, 1)
	assert.NoError(t, store.Delete(gvk.InboundTrafficPolicy, "a", "apps", nil))
	assert.EventuallyEqual(t, func() bool { _, exists := controller.Snapshot("root").byNamespace["apps"]; return exists }, false)
	assert.Equal(t, len(original.byNamespace["apps"]), 2)
	assert.Equal(t, len(current.byNamespace["apps"]), 2)
	assert.Equal(t, len(controller.Snapshot("another-root").byNamespace), 1)
	assert.Equal(t, controller.Snapshot("another-root").rootNamespace, "another-root")
	assert.Equal(t, original.rootNamespace, "root")
}

type inboundPolicyPush struct {
	request  *PushRequest
	snapshot *InboundTrafficPolicies
}

type inboundPolicyUpdater struct {
	fakeXDSUpdater
	controller *InboundTrafficPolicyController
	events     chan inboundPolicyPush
}

func (u *inboundPolicyUpdater) ConfigUpdate(request *PushRequest) {
	// Capture the collection inside the callback: the push must never precede
	// publication of the derived candidates it asks the generators to use.
	u.events <- inboundPolicyPush{request: request, snapshot: u.controller.Snapshot("root")}
}

func TestInboundTrafficPolicyControllerPushOrdering(t *testing.T) {
	updater := &inboundPolicyUpdater{events: make(chan inboundPolicyPush, 10)}
	_, store := setupInboundTrafficPolicyControllerWithUpdater(t, updater)
	proxy := &Proxy{Type: SidecarProxy, ConfigNamespace: "apps", Labels: map[string]string{"app": "selected"}}
	fallback := inboundPolicy("apps", "fallback", &api.InboundTrafficPolicy{})
	fallback.Annotations = map[string]string{constants.AlwaysPushLabel: "true"}
	cfg := inboundPolicy("apps", "policy", &api.InboundTrafficPolicy{
		Selector: &selectorpb.WorkloadSelector{MatchLabels: map[string]string{"app": "selected"}},
	})
	next := func(name string) inboundPolicyPush {
		t.Helper()
		select {
		case event := <-updater.events:
			// The unchanged candidate must never be reported as a changed resource.
			want := sets.New(ConfigKey{Kind: kind.InboundTrafficPolicy, Namespace: "apps", Name: name})
			assert.Equal(t, event.request.ConfigsUpdated.Equals(want), true)
			return event
		case <-time.After(time.Second * 5):
			t.Fatal("no derived policy push")
			return inboundPolicyPush{}
		}
	}
	_, err := store.Create(fallback)
	assert.NoError(t, err)
	assert.Equal(t, next(fallback.Name).snapshot.Resolve(proxy, nil).Name, fallback.Name)
	_, err = store.Create(cfg)
	assert.NoError(t, err)
	created := next(cfg.Name)
	assert.Equal(t, created.snapshot.Resolve(proxy, nil).Name, cfg.Name)
	cfg.Spec = &api.InboundTrafficPolicy{Selector: &selectorpb.WorkloadSelector{MatchLabels: map[string]string{"app": "different"}}}
	_, err = store.Update(cfg)
	assert.NoError(t, err)
	updated := next(cfg.Name)
	assert.Equal(t, updated.snapshot.Resolve(proxy, nil).Name, fallback.Name)
	assert.Equal(t, created.snapshot.Resolve(proxy, nil).Name, cfg.Name)
	cfg.CreationTimestamp = time.Unix(1, 0)
	_, err = store.Update(cfg)
	assert.NoError(t, err)
	next(cfg.Name)
	cfg.Spec = &api.InboundTrafficPolicy{Selector: &selectorpb.WorkloadSelector{MatchLabels: map[string]string{"app": "selected"}}}
	_, err = store.Update(cfg)
	assert.NoError(t, err)
	assert.Equal(t, next(cfg.Name).snapshot.Resolve(proxy, nil).Name, cfg.Name)
	assert.NoError(t, store.Delete(gvk.InboundTrafficPolicy, cfg.Name, cfg.Namespace, nil))
	deleted := next(cfg.Name)
	assert.Equal(t, deleted.snapshot.Resolve(proxy, nil).Name, fallback.Name)
	assert.NoError(t, store.Delete(gvk.InboundTrafficPolicy, fallback.Name, fallback.Namespace, nil))
	assert.Equal(t, len(next(fallback.Name).snapshot.byNamespace), 0)
}

func TestInboundTrafficPolicyControllerBatchChanges(t *testing.T) {
	updater := &inboundPolicyUpdater{events: make(chan inboundPolicyPush, 10)}
	changed := inboundPolicy("apps", "shared", &api.InboundTrafficPolicy{})
	deleted := inboundPolicy("apps", "deleted", &api.InboundTrafficPolicy{})
	unchanged := inboundPolicy("apps", "unchanged", &api.InboundTrafficPolicy{})
	other := inboundPolicy("other", "shared", &api.InboundTrafficPolicy{})
	controller, store := setupInboundTrafficPolicyControllerWithUpdater(t, updater, changed, deleted, unchanged, other)
	// Initial synchronization is complete, including any startup notifications.
	for len(updater.events) > 0 {
		<-updater.events
	}
	original := controller.Snapshot("root")
	changed.Spec = &api.InboundTrafficPolicy{Http: &api.HTTPSettings{}}
	other.Spec = &api.InboundTrafficPolicy{Selector: &selectorpb.WorkloadSelector{MatchLabels: map[string]string{"app": "selected"}}}
	added := inboundPolicy("apps", "added", &api.InboundTrafficPolicy{})
	// Reset publishes one input batch containing additions, updates and deletions.
	store.store[gvk.InboundTrafficPolicy].collection.Reset([]config.Config{changed, unchanged, other, added})
	select {
	case event := <-updater.events:
		want := sets.New(
			ConfigKey{Kind: kind.InboundTrafficPolicy, Namespace: "apps", Name: "shared"},
			ConfigKey{Kind: kind.InboundTrafficPolicy, Namespace: "apps", Name: "deleted"},
			ConfigKey{Kind: kind.InboundTrafficPolicy, Namespace: "apps", Name: "added"},
			ConfigKey{Kind: kind.InboundTrafficPolicy, Namespace: "other", Name: "shared"},
		)
		assert.Equal(t, event.request.ConfigsUpdated.Equals(want), true)
		assert.Equal(t, event.snapshot.byNamespace["apps"], []config.Config{added, changed, unchanged})
		assert.Equal(t, event.snapshot.byNamespace["other"], []config.Config{other})
		assert.Equal(t, original.byNamespace["apps"][0].Name, "deleted")
		assert.Equal(t, original.byNamespace["other"][0].Spec.(*api.InboundTrafficPolicy).Selector, nil)
	case <-time.After(time.Second * 5):
		t.Fatal("no derived policy push")
	}
}

func TestInboundTrafficPolicyControllerAlwaysPush(t *testing.T) {
	updater := &inboundPolicyUpdater{events: make(chan inboundPolicyPush, 10)}
	cfg := inboundPolicy("apps", "policy", &api.InboundTrafficPolicy{})
	cfg.Annotations = map[string]string{constants.AlwaysPushLabel: "true"}
	control := inboundPolicy("apps", "control", &api.InboundTrafficPolicy{})
	controller, store := setupInboundTrafficPolicyControllerWithUpdater(t, updater, cfg, control)
	for len(updater.events) > 0 {
		<-updater.events
	}
	original := controller.Snapshot("root")
	next := func(name string) inboundPolicyPush {
		t.Helper()
		select {
		case event := <-updater.events:
			want := sets.New(ConfigKey{Kind: kind.InboundTrafficPolicy, Namespace: "apps", Name: name})
			assert.Equal(t, event.request.ConfigsUpdated.Equals(want), true)
			return event
		case <-time.After(time.Second * 5):
			t.Fatal("no derived policy push")
			return inboundPolicyPush{}
		}
	}
	// A status-only change to the marked policy must be suppressed even when
	// another policy in the same namespace causes the group to be republished.
	beforeStatus := &inboundTrafficPolicyNamespace{Namespace: cfg.Namespace, Policies: []config.Config{cfg}}
	cfg.Status = &meta.IstioStatus{ObservedGeneration: 1}
	afterStatus := &inboundTrafficPolicyNamespace{Namespace: cfg.Namespace, Policies: []config.Config{cfg}}
	assert.Equal(t, beforeStatus.Equals(afterStatus), true)
	assert.Equal(t, afterStatus.Equals(beforeStatus), true)
	control.Spec = &api.InboundTrafficPolicy{Http: &api.HTTPSettings{}}
	store.store[gvk.InboundTrafficPolicy].collection.Reset([]config.Config{cfg, control})
	next(control.Name)

	cfg.Spec = &api.InboundTrafficPolicy{Selector: &selectorpb.WorkloadSelector{MatchLabels: map[string]string{"app": "selected"}}}
	_, err := store.Update(cfg)
	assert.NoError(t, err)
	updated := next(cfg.Name)
	proxy := &Proxy{Type: SidecarProxy, ConfigNamespace: "apps", Labels: map[string]string{"app": "selected"}}
	assert.Equal(t, updated.snapshot.Resolve(proxy, nil).Name, cfg.Name)
	assert.Equal(t, original.Resolve(proxy, nil).Name, control.Name)
}

func TestInboundTrafficPolicyNamespaceEquality(t *testing.T) {
	cfg := inboundPolicy("apps", "policy", &api.InboundTrafficPolicy{})
	original := &inboundTrafficPolicyNamespace{Namespace: "apps", Policies: []config.Config{cfg}}
	for _, tc := range []struct {
		name  string
		edit  func(*config.Config)
		equal bool
	}{
		{name: "status", edit: func(c *config.Config) { c.Status = &meta.IstioStatus{ObservedGeneration: 1} }, equal: true},
		{name: "resource version", edit: func(c *config.Config) { c.ResourceVersion = "2" }, equal: true},
		{name: "tool metadata", edit: func(c *config.Config) { c.Annotations = map[string]string{"meta.helm.sh/release-name": "updated"} }, equal: true},
		{name: "creation time", edit: func(c *config.Config) { c.CreationTimestamp = time.Unix(1, 0) }},
		{name: "spec", edit: func(c *config.Config) { c.Spec = &api.InboundTrafficPolicy{Http: &api.HTTPSettings{}} }},
		{name: "istio metadata", edit: func(c *config.Config) { c.Labels = map[string]string{"istio.io/rev": "canary"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := cfg.DeepCopy()
			tc.edit(&changed)
			candidate := &inboundTrafficPolicyNamespace{Namespace: cfg.Namespace, Policies: []config.Config{changed}}
			assert.Equal(t, original.Equals(candidate), tc.equal)
		})
	}
}

func TestInboundTrafficPolicyControllerSuppressesMetadataPush(t *testing.T) {
	updater := &fakeXDSUpdater{}
	cfg := inboundPolicy("apps", "policy", &api.InboundTrafficPolicy{})
	controller, store := setupInboundTrafficPolicyControllerWithUpdater(t, updater, cfg)
	old := *controller.namespaces.GetKey("apps")
	before := updater.pushCount.Load()
	cfg.ResourceVersion = "updated"
	cfg.Status = &meta.IstioStatus{ObservedGeneration: 1}
	_, err := store.Update(cfg)
	assert.NoError(t, err)
	// Wait for a different namespace to propagate through the same controller,
	// ensuring the controller remains functional while observing push suppression.
	other := inboundPolicy("other", "policy", &api.InboundTrafficPolicy{})
	_, err = store.Create(other)
	assert.NoError(t, err)
	retry.UntilOrFail(t, func() bool {
		return controller.namespaces.GetKey("other") != nil && updater.pushCount.Load() > before
	})
	assert.EventuallyEqual(t, func() int32 { return updater.pushCount.Load() }, before+1, retry.Converge(10))
	assert.Equal(t, *controller.namespaces.GetKey("apps") == old, true)
}
