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
	"encoding/json"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/labels"
	"istio.io/istio/pkg/config/mesh"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/util/protomarshal"
	"istio.io/istio/pkg/util/sets"
)

func TestSidecarMergeSelection(t *testing.T) {
	store := NewFakeStore()
	go store.Run(test.NewStop(t))
	addSidecarFunc := func(ns, name string, created int64, selector map[string]string) {
		// Each level sets a different field, so the merged spec shows which Sidecars contributed.
		sc := &networking.Sidecar{}
		switch {
		case selector != nil:
			sc.WorkloadSelector = &networking.WorkloadSelector{Labels: selector}
			sc.Egress = []*networking.IstioEgressListener{{Hosts: []string{name + "/*"}}}
		case ns == "root":
			sc.OutboundTrafficPolicy = &networking.OutboundTrafficPolicy{EgressProxy: &networking.Destination{Host: name}}
		default:
			sc.Ingress = []*networking.IstioIngressListener{{DefaultEndpoint: name}}
		}
		_, err := store.Create(config.Config{
			Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Name: name, Namespace: ns, CreationTimestamp: time.Unix(created, 0)},
			Spec: sc,
		})
		require.NoError(t, err)
	}
	sourcesFunc := func(scope *SidecarScope) []string {
		var out []string
		for _, l := range scope.Sidecar.Egress {
			out = append(out, l.Hosts...)
		}
		for _, l := range scope.Sidecar.Ingress {
			out = append(out, l.DefaultEndpoint)
		}
		if egressProxy := scope.Sidecar.GetOutboundTrafficPolicy().GetEgressProxy(); egressProxy != nil {
			out = append(out, egressProxy.Host)
		}
		return out
	}
	app := labels.Instance{"app": "reviews"}
	addSidecarFunc("root", "mesh-b", 1, nil)
	addSidecarFunc("root", "mesh-a", 1, nil)
	addSidecarFunc("root", "root-app", 1, app)
	addSidecarFunc("no-default", "standalone", 1, app)
	addSidecarFunc("reviews", "ns-new", 9, nil)
	addSidecarFunc("reviews", "ns-old", 2, nil)
	addSidecarFunc("reviews", "v2", 5, map[string]string{"app": "reviews", "version": "v2"})
	addSidecarFunc("reviews", "workload", 4, app)
	addSidecarFunc("reviews", "other", 1, map[string]string{"app": "other"})

	newPushContextFunc := func() *PushContext {
		ps := NewPushContext()
		ps.Mesh = mesh.DefaultMeshConfig()
		ps.Mesh.RootNamespace = "root"
		ps.initSidecarScopes(&Environment{ConfigStore: store})
		return ps
	}
	proxy := &Proxy{Type: SidecarProxy, ConfigNamespace: "reviews"}
	v2 := labels.Instance{"app": "reviews", "version": "v2"}
	for _, strategy := range []string{"Disabled", "unknown"} {
		t.Run(strategy, func(t *testing.T) {
			test.SetForTest(t, &features.SidecarMergeStrategy, strategy)
			ps := newPushContextFunc()
			sc := ps.getSidecarScope(proxy, v2)
			require.Equal(t, []string{"workload/*"}, sourcesFunc(sc))
			require.Equal(t, []string{"ns-old"}, sourcesFunc(ps.getSidecarScope(proxy, nil)))
			remote := &Proxy{Type: SidecarProxy, ConfigNamespace: "remote"}
			fallback := ps.getSidecarScope(remote, app)
			require.Equal(t, []string{"mesh-a"}, sourcesFunc(fallback))
			require.Same(t, fallback, ps.getSidecarScope(remote, nil))
		})
	}
	test.SetForTest(t, &features.SidecarMergeStrategy, "Inherit")
	ps := newPushContextFunc()
	scope := ps.getSidecarScope(proxy, v2)
	require.Equal(t, "workload", scope.Name)
	require.Equal(t, map[string]string(app), scope.Sidecar.WorkloadSelector.GetLabels())
	require.Equal(t, []string{"workload/*", "ns-old", "mesh-a"}, sourcesFunc(scope))
	for _, cfg := range store.List(gvk.Sidecar, NamespaceAll) {
		key := ConfigKey{Kind: kind.Sidecar, Name: cfg.Name, Namespace: cfg.Namespace}
		require.Equal(t, cfg.Name == "workload" || cfg.Name == "ns-old" || cfg.Name == "mesh-a", scope.DependsOnConfig(key, "root"))
	}
	require.Same(t, scope, ps.getSidecarScope(proxy, app))
	require.Equal(t, []string{"ns-old", "mesh-a"}, sourcesFunc(ps.getSidecarScope(proxy, nil)))
	root := ps.getSidecarScope(&Proxy{Type: SidecarProxy, ConfigNamespace: "root"}, app)
	require.Equal(t, []string{"root-app/*", "mesh-a"}, sourcesFunc(root))
	remote := ps.getSidecarScope(&Proxy{Type: SidecarProxy, ConfigNamespace: "remote"}, app)
	require.Equal(t, []string{"mesh-a"}, sourcesFunc(remote))
	require.Equal(t, "remote", remote.Namespace)
	standalone := ps.getSidecarScope(&Proxy{Type: SidecarProxy, ConfigNamespace: "no-default"}, app)
	require.Equal(t, []string{"standalone/*", "mesh-a"}, sourcesFunc(standalone))
	for _, typ := range []NodeType{Router, Waypoint} {
		require.Nil(t, ps.getSidecarScope(&Proxy{Type: typ, ConfigNamespace: "reviews"}, v2).Sidecar)
	}
	test.SetForTest(t, &features.ConvertSidecarScopeConcurrency, 2)
	require.NoError(t, store.Delete(gvk.Sidecar, "mesh-a", "root", nil))
	updated := newPushContextFunc().getSidecarScope(proxy, v2)
	require.Equal(t, []string{"workload/*", "ns-old", "mesh-b"}, sourcesFunc(updated))
	require.Equal(t, []string{"workload/*", "ns-old", "mesh-a"}, sourcesFunc(scope))
	require.NoError(t, store.Delete(gvk.Sidecar, "workload", "reviews", nil))
	require.NoError(t, store.Delete(gvk.Sidecar, "ns-old", "reviews", nil))
	updated = newPushContextFunc().getSidecarScope(proxy, v2)
	require.Equal(t, []string{"v2/*", "ns-new", "mesh-b"}, sourcesFunc(updated))
}

func TestSidecarMergeScopeReuse(t *testing.T) {
	test.SetForTest(t, &features.SidecarMergeStrategy, "Inherit")
	for _, lazy := range []bool{false, true} {
		test.SetForTest(t, &features.EnableLazySidecarEvaluation, lazy)
		ps := NewPushContext()
		ps.Mesh = mesh.DefaultMeshConfig()
		store := NewFakeStore()
		go store.Run(test.NewStop(t))
		_, err := store.Create(config.Config{
			Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Namespace: "reviews", Name: "app"},
			Spec: &networking.Sidecar{
				WorkloadSelector: &networking.WorkloadSelector{Labels: map[string]string{"app": "reviews"}},
				Egress:           []*networking.IstioEgressListener{{Hosts: []string{"./*"}}},
			},
		})
		require.NoError(t, err)
		ps.initSidecarScopes(&Environment{ConfigStore: store})
		proxy := &Proxy{Type: SidecarProxy, ConfigNamespace: "reviews"}
		fallback := ps.getSidecarScope(proxy, nil)
		require.Nil(t, fallback.Sidecar)
		require.Len(t, fallback.EgressListeners, 1)
		var wg sync.WaitGroup
		scopes := make([]*SidecarScope, 10)
		for i := range scopes {
			wg.Go(func() {
				scopes[i] = ps.getSidecarScope(proxy, labels.Instance{"app": "reviews", "replica": strconv.Itoa(i)})
			})
		}
		wg.Wait()
		for _, sc := range scopes {
			require.Same(t, scopes[0], sc)
			require.Equal(t, "app", sc.Name)
			require.Len(t, sc.EgressListeners, 1)
		}
	}
}

// TestSidecarInheritIncrementalUpdate verifies that updating scopes incrementally gives the same result as
// rebuilding them all, and that only a root default change rebuilds scopes in unrelated namespaces.
func TestSidecarInheritIncrementalUpdate(t *testing.T) {
	test.SetForTest(t, &features.SidecarMergeStrategy, "Inherit")
	store := NewFakeStore()
	go store.Run(test.NewStop(t))
	env := &Environment{ConfigStore: store}
	app := labels.Instance{"app": "app"}

	// Workloads set egress, while defaults set only the inbound connection limit.
	sidecarFunc := func(ns, name string, created int64, selector map[string]string, value int32) config.Config {
		sc := &networking.Sidecar{}
		if selector != nil {
			sc.WorkloadSelector = &networking.WorkloadSelector{Labels: selector}
			sc.Egress = []*networking.IstioEgressListener{{Hosts: []string{"ns" + strconv.Itoa(int(value)) + "/*"}}}
		} else {
			sc.InboundConnectionPool = &networking.ConnectionPoolSettings{
				Tcp: &networking.ConnectionPoolSettings_TCPSettings{MaxConnections: value},
			}
		}
		return config.Config{
			Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Name: name, Namespace: ns, CreationTimestamp: time.Unix(created, 0)},
			Spec: sc,
		}
	}
	createFunc := func(cfg config.Config) {
		t.Helper()
		_, err := store.Create(cfg)
		require.NoError(t, err)
	}
	updateFunc := func(cfg config.Config) {
		t.Helper()
		_, err := store.Update(cfg)
		require.NoError(t, err)
	}
	deleteFunc := func(ns, name string) {
		t.Helper()
		require.NoError(t, store.Delete(gvk.Sidecar, name, ns, nil))
	}
	newPushContextFunc := func() *PushContext {
		ps := NewPushContext()
		ps.Mesh = mesh.DefaultMeshConfig()
		ps.Mesh.RootNamespace = "root"
		return ps
	}
	scopeFunc := func(ps *PushContext, ns string, l labels.Instance) *SidecarScope {
		return ps.getSidecarScope(&Proxy{Type: SidecarProxy, ConfigNamespace: ns}, l)
	}
	limitFunc := func(ps *PushContext, ns string) int32 {
		return scopeFunc(ps, ns, app).Sidecar.GetInboundConnectionPool().GetTcp().GetMaxConnections()
	}

	createFunc(sidecarFunc("root", "mesh", 1, nil, 1))
	createFunc(sidecarFunc("root", "app", 1, app, 1))
	createFunc(sidecarFunc("reviews", "app", 1, app, 1))
	createFunc(sidecarFunc("other", "app", 1, app, 1))
	ps := newPushContextFunc()
	ps.initSidecarScopes(env)
	require.Equal(t, int32(1), limitFunc(ps, "reviews"))

	// Steps run in order, each building on the push context of the previous one.
	for _, step := range []struct {
		name    string
		apply   func()
		changed []types.NamespacedName
		// limits inherited by the app workload in each namespace
		reviews, other int32
		rebuildsOther  bool
	}{
		{
			name:    "add namespace default",
			apply:   func() { createFunc(sidecarFunc("reviews", "default", 2, nil, 10)) },
			changed: []types.NamespacedName{{Namespace: "reviews", Name: "default"}},
			reviews: 10, other: 1,
		},
		{
			name:    "edit namespace default",
			apply:   func() { updateFunc(sidecarFunc("reviews", "default", 2, nil, 20)) },
			changed: []types.NamespacedName{{Namespace: "reviews", Name: "default"}},
			reviews: 20, other: 1,
		},
		{
			name:    "edit root workload Sidecar",
			apply:   func() { updateFunc(sidecarFunc("root", "app", 1, app, 2)) },
			changed: []types.NamespacedName{{Namespace: "root", Name: "app"}},
			reviews: 20, other: 1,
		},
		{
			name: "edit root default and delete namespace default",
			apply: func() {
				updateFunc(sidecarFunc("root", "mesh", 1, nil, 2))
				deleteFunc("reviews", "default")
			},
			changed: []types.NamespacedName{{Namespace: "root", Name: "mesh"}, {Namespace: "reviews", Name: "default"}},
			reviews: 2, other: 2, rebuildsOther: true,
		},
		{
			name:    "add older root default",
			apply:   func() { createFunc(sidecarFunc("root", "older", 0, nil, 3)) },
			changed: []types.NamespacedName{{Namespace: "root", Name: "older"}},
			reviews: 3, other: 3, rebuildsOther: true,
		},
		{
			name:    "add unused root default",
			apply:   func() { createFunc(sidecarFunc("root", "newer", 5, nil, 4)) },
			changed: []types.NamespacedName{{Namespace: "root", Name: "newer"}},
			reviews: 3, other: 3,
		},
		{
			name: "delete root defaults",
			apply: func() {
				deleteFunc("root", "older")
				deleteFunc("root", "mesh")
				deleteFunc("root", "newer")
			},
			changed: []types.NamespacedName{
				{Namespace: "root", Name: "older"}, {Namespace: "root", Name: "mesh"}, {Namespace: "root", Name: "newer"},
			},
			reviews: 0, other: 0, rebuildsOther: true,
		},
		{
			name:    "delete last root Sidecar",
			apply:   func() { deleteFunc("root", "app") },
			changed: []types.NamespacedName{{Namespace: "root", Name: "app"}},
			reviews: 0, other: 0,
		},
		{
			// The workload inherited nothing before, so its previous effective spec equals its own spec.
			name:    "add first default",
			apply:   func() { createFunc(sidecarFunc("reviews", "default", 2, nil, 30)) },
			changed: []types.NamespacedName{{Namespace: "reviews", Name: "default"}},
			reviews: 30, other: 0,
		},
		{
			name:    "delete only default",
			apply:   func() { deleteFunc("reviews", "default") },
			changed: []types.NamespacedName{{Namespace: "reviews", Name: "default"}},
			reviews: 0, other: 0,
		},
	} {
		t.Run(step.name, func(t *testing.T) {
			prev := ps
			prevReviews := limitFunc(prev, "reviews")
			step.apply()

			ps = newPushContextFunc()
			ps.updateSidecarScopes(env, prev, sets.New(step.changed...))
			require.Equal(t, step.reviews, limitFunc(ps, "reviews"))
			require.Equal(t, step.other, limitFunc(ps, "other"))
			require.Equal(t, prevReviews, limitFunc(prev, "reviews"), "previous push context changed")
			require.Equal(t, step.rebuildsOther, scopeFunc(prev, "other", app) != scopeFunc(ps, "other", app))

			full := newPushContextFunc()
			full.initSidecarScopes(env)
			for _, ns := range []string{"root", "reviews", "other", "empty"} {
				for _, l := range []labels.Instance{app, nil} {
					want, got := scopeFunc(full, ns, l), scopeFunc(ps, ns, l)
					require.Equal(t, want.Name, got.Name, ns)
					require.Equal(t, want.Namespace, got.Namespace)
					require.Empty(t, cmp.Diff(want.Sidecar, got.Sidecar, protocmp.Transform()), ns)
					require.Equal(t, want.configDependencies, got.configDependencies, ns)
				}
			}
		})
	}
}

// TestSidecarInheritNamespaceReuse verifies which scopes in a namespace are rebuilt when one of its Sidecars changes.
func TestSidecarInheritNamespaceReuse(t *testing.T) {
	sidecarFunc := func(ns, name string, created int64, host string) config.Config {
		sc := &networking.Sidecar{Egress: []*networking.IstioEgressListener{{Hosts: []string{host}}}}
		if ns == "reviews" && name != "default" && name != "renamed" {
			sc.WorkloadSelector = &networking.WorkloadSelector{Labels: map[string]string{"app": name}}
		}
		return config.Config{
			Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Name: name, Namespace: ns, CreationTimestamp: time.Unix(created, 0)},
			Spec: sc,
		}
	}
	for _, strategy := range []string{"Disabled", "Inherit", "InheritAndMergeCatchAllEgress"} {
		inherit := strategy != "Disabled"
		for _, tt := range []struct {
			name    string
			apply   func(store ConfigStore) error
			changed []string
			// Whether the unchanged workload Sidecar and the namespace default are rebuilt.
			rebuildsSibling, rebuildsDefault bool
		}{
			{
				name: "edit workload",
				apply: func(store ConfigStore) error {
					_, err := store.Update(sidecarFunc("reviews", "app", 1, "b/*"))
					return err
				},
				changed: []string{"app"},
			},
			{
				name: "edit namespace default",
				apply: func(store ConfigStore) error {
					_, err := store.Update(sidecarFunc("reviews", "default", 1, "c/*"))
					return err
				},
				changed:         []string{"default"},
				rebuildsSibling: inherit,
				rebuildsDefault: true,
			},
			{
				// The event for the default has not arrived yet, but the store already has its new spec.
				name: "edit workload with pending default change",
				apply: func(store ConfigStore) error {
					if _, err := store.Update(sidecarFunc("reviews", "default", 1, "c/*")); err != nil {
						return err
					}
					_, err := store.Update(sidecarFunc("reviews", "app", 1, "b/*"))
					return err
				},
				changed: []string{"app"},
				// With Inherit, the sibling sets its own egress, so nothing it inherits changes.
				rebuildsSibling: strategy == "InheritAndMergeCatchAllEgress",
				rebuildsDefault: true,
			},
			{
				name: "replace namespace default with the same spec",
				apply: func(store ConfigStore) error {
					_, err := store.Create(sidecarFunc("reviews", "renamed", 0, "default/*"))
					return err
				},
				changed:         []string{"renamed"},
				rebuildsSibling: inherit,
				rebuildsDefault: true,
			},
			{
				name: "delete namespace default",
				apply: func(store ConfigStore) error {
					return store.Delete(gvk.Sidecar, "default", "reviews", nil)
				},
				changed:         []string{"default"},
				rebuildsSibling: inherit,
				rebuildsDefault: true,
			},
		} {
			t.Run(strategy+"/"+tt.name, func(t *testing.T) {
				test.SetForTest(t, &features.SidecarMergeStrategy, strategy)
				store := NewFakeStore()
				go store.Run(test.NewStop(t))
				for _, cfg := range []config.Config{
					sidecarFunc("root", "mesh", 1, "mesh/*"),
					sidecarFunc("reviews", "default", 1, "default/*"),
					sidecarFunc("reviews", "app", 1, "a/*"),
					sidecarFunc("reviews", "sibling", 1, "a/*"),
				} {
					_, err := store.Create(cfg)
					require.NoError(t, err)
				}
				env := &Environment{ConfigStore: store}
				newPushContextFunc := func() *PushContext {
					ps := NewPushContext()
					ps.Mesh = mesh.DefaultMeshConfig()
					ps.Mesh.RootNamespace = "root"
					return ps
				}
				scopeFunc := func(ps *PushContext, app string) *SidecarScope {
					return ps.getSidecarScope(&Proxy{Type: SidecarProxy, ConfigNamespace: "reviews"}, labels.Instance{"app": app})
				}
				old := newPushContextFunc()
				old.initSidecarScopes(env)
				require.NoError(t, tt.apply(store))
				changed := sets.New[types.NamespacedName]()
				for _, name := range tt.changed {
					changed.Insert(types.NamespacedName{Namespace: "reviews", Name: name})
				}
				updated := newPushContextFunc()
				updated.updateSidecarScopes(env, old, changed)

				require.Equal(t, tt.rebuildsSibling, scopeFunc(old, "sibling") != scopeFunc(updated, "sibling"))
				require.Equal(t, tt.rebuildsDefault, scopeFunc(old, "none") != scopeFunc(updated, "none"))
				full := newPushContextFunc()
				full.initSidecarScopes(env)
				for _, app := range []string{"app", "sibling", "none"} {
					want, got := scopeFunc(full, app), scopeFunc(updated, app)
					require.Equal(t, want.Name, got.Name)
					require.Empty(t, cmp.Diff(want.Sidecar, got.Sidecar, protocmp.Transform()), app)
					require.Equal(t, want.configDependencies, got.configDependencies, app)
				}
			})
		}
	}
}

// listHookStore calls afterList once, after the first listing of the given namespace.
type listHookStore struct {
	ConfigStore
	namespace string
	afterList func()
}

func (s *listHookStore) List(typ config.GroupVersionKind, namespace string) []config.Config {
	out := s.ConfigStore.List(typ, namespace)
	if namespace == s.namespace && s.afterList != nil {
		hook := s.afterList
		s.afterList = nil
		hook()
	}
	return out
}

// TestSidecarInheritConcurrentRootChange verifies that a root default deleted while another root Sidecar is being
// processed is still detected when its own event arrives.
func TestSidecarInheritConcurrentRootChange(t *testing.T) {
	test.SetForTest(t, &features.SidecarMergeStrategy, "Inherit")
	store := NewFakeStore()
	go store.Run(test.NewStop(t))
	app := labels.Instance{"app": "app"}
	workloadFunc := func(ns, host string) config.Config {
		return config.Config{
			Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Name: "app", Namespace: ns},
			Spec: &networking.Sidecar{
				WorkloadSelector: &networking.WorkloadSelector{Labels: app},
				Egress:           []*networking.IstioEgressListener{{Hosts: []string{host}}},
			},
		}
	}
	for _, cfg := range []config.Config{
		workloadFunc("root", "a/*"),
		workloadFunc("other", "a/*"),
		{
			Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Name: "mesh", Namespace: "root"},
			Spec: &networking.Sidecar{OutboundTrafficPolicy: &networking.OutboundTrafficPolicy{}},
		},
	} {
		_, err := store.Create(cfg)
		require.NoError(t, err)
	}
	hooked := &listHookStore{ConfigStore: store, namespace: "root"}
	env := &Environment{ConfigStore: hooked}
	newPushContextFunc := func() *PushContext {
		ps := NewPushContext()
		ps.Mesh = mesh.DefaultMeshConfig()
		ps.Mesh.RootNamespace = "root"
		return ps
	}
	policyFunc := func(ps *PushContext) *networking.OutboundTrafficPolicy {
		return ps.getSidecarScope(&Proxy{Type: SidecarProxy, ConfigNamespace: "other"}, app).Sidecar.OutboundTrafficPolicy
	}
	initial := newPushContextFunc()
	initial.initSidecarScopes(env)
	require.NotNil(t, policyFunc(initial))

	// The root default disappears right after the update for the root workload Sidecar lists the namespace.
	_, err := store.Update(workloadFunc("root", "b/*"))
	require.NoError(t, err)
	hooked.afterList = func() { require.NoError(t, store.Delete(gvk.Sidecar, "mesh", "root", nil)) }
	first := newPushContextFunc()
	first.updateSidecarScopes(env, initial, sets.New(types.NamespacedName{Namespace: "root", Name: "app"}))
	require.Nil(t, hooked.afterList)

	second := newPushContextFunc()
	second.updateSidecarScopes(env, first, sets.New(types.NamespacedName{Namespace: "root", Name: "mesh"}))
	require.Nil(t, policyFunc(second))
}

// TestMergeSidecarsEmptyLists verifies that explicitly empty, non-nil listener lists count as unset.
func TestMergeSidecarsEmptyLists(t *testing.T) {
	parent := &networking.Sidecar{
		Ingress: []*networking.IstioIngressListener{{DefaultEndpoint: "127.0.0.1:8080"}},
		Egress:  []*networking.IstioEgressListener{{Hosts: []string{"istio-system/*"}}},
	}
	got := mergeSidecars([]*config.Config{
		{Spec: &networking.Sidecar{Ingress: []*networking.IstioIngressListener{}, Egress: []*networking.IstioEgressListener{}}},
		{Spec: parent},
	})
	require.Empty(t, cmp.Diff(parent, got, protocmp.Transform()))
}

func TestMergeSidecars(t *testing.T) {
	data, err := os.ReadFile("testdata/sidecar-merge.yaml")
	require.NoError(t, err)
	var cases []struct {
		Name        string
		Workload    json.RawMessage
		Namespace   json.RawMessage
		Mesh        json.RawMessage
		Expected    json.RawMessage
		MergedHosts []string
	}
	require.NoError(t, yaml.UnmarshalStrict(data, &cases))
	require.NotEmpty(t, cases)
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			parseSidecarFunc := func(raw json.RawMessage) *networking.Sidecar {
				t.Helper()
				sc := &networking.Sidecar{}
				require.NoError(t, protomarshal.Unmarshal(raw, sc))
				return sc
			}

			var matches []*config.Config
			var originals []*networking.Sidecar
			for _, raw := range []json.RawMessage{tc.Workload, tc.Namespace, tc.Mesh} {
				if raw == nil {
					continue
				}
				sc := parseSidecarFunc(raw)
				matches = append(matches, &config.Config{Spec: sc})
				originals = append(originals, protomarshal.Clone(sc))
			}
			require.GreaterOrEqual(t, len(matches), 2)
			for _, strategy := range []string{"Inherit", "InheritAndMergeCatchAllEgress"} {
				t.Run(strategy, func(t *testing.T) {
					test.SetForTest(t, &features.SidecarMergeStrategy, strategy)
					want := parseSidecarFunc(tc.Expected)
					if strategy == "InheritAndMergeCatchAllEgress" && tc.MergedHosts != nil {
						want.Egress[len(want.Egress)-1].Hosts = tc.MergedHosts
					}
					require.Empty(t, cmp.Diff(want, mergeSidecars(matches), protocmp.Transform()))
				})
			}
			for i, cfg := range matches {
				require.Empty(t, cmp.Diff(originals[i], cfg.Spec, protocmp.Transform()), "input %d changed", i)
			}
		})
	}
}

func BenchmarkSidecarMerge(b *testing.B) {
	for _, levels := range []int{1, 3} {
		store := NewFakeStore()
		go store.Run(test.NewStop(b))
		addSidecarFunc := func(ns, name string, selector *networking.WorkloadSelector) {
			_, err := store.Create(config.Config{
				Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Namespace: ns, Name: name},
				Spec: &networking.Sidecar{
					WorkloadSelector: selector,
					Egress:           []*networking.IstioEgressListener{{Hosts: []string{"shared/*", name + "/*"}}},
				},
			})
			require.NoError(b, err)
		}
		if levels == 3 {
			addSidecarFunc("root", "mesh", nil)
			addSidecarFunc("reviews", "namespace", nil)
		}
		for i := range 100 {
			name := "app-" + strconv.Itoa(i)
			addSidecarFunc("reviews", name, &networking.WorkloadSelector{Labels: map[string]string{"app": name}})
		}
		env := &Environment{ConfigStore: store}
		for _, strategy := range []string{"Disabled", "Inherit", "InheritAndMergeCatchAllEgress"} {
			b.Run("levels="+strconv.Itoa(levels)+"/"+strategy, func(b *testing.B) {
				test.SetForTest(b, &features.SidecarMergeStrategy, strategy)
				ps := NewPushContext()
				ps.Mesh = mesh.DefaultMeshConfig()
				ps.Mesh.RootNamespace = "root"
				b.ReportAllocs()
				for b.Loop() {
					ps.initSidecarScopes(env)
				}
			})
		}
	}
}
