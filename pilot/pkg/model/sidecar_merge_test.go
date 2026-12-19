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
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/testing/protocmp"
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
)

func TestSidecarMergeSelection(t *testing.T) {
	store := NewFakeStore()
	go store.Run(test.NewStop(t))
	addSidecarFunc := func(ns, name string, created int64, selector map[string]string) {
		sc := &networking.Sidecar{Egress: []*networking.IstioEgressListener{{Hosts: []string{name + "/*"}}}}
		if selector != nil {
			sc.WorkloadSelector = &networking.WorkloadSelector{Labels: selector}
		}
		_, err := store.Create(config.Config{
			Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Name: name, Namespace: ns, CreationTimestamp: time.Unix(created, 0)},
			Spec: sc,
		})
		require.NoError(t, err)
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
			require.Equal(t, []string{"workload/*"}, sc.Sidecar.Egress[0].Hosts)
			require.Equal(t, []string{"ns-old/*"}, ps.getSidecarScope(proxy, nil).Sidecar.Egress[0].Hosts)
			remote := &Proxy{Type: SidecarProxy, ConfigNamespace: "remote"}
			fallback := ps.getSidecarScope(remote, app)
			require.Equal(t, []string{"mesh-a/*"}, fallback.Sidecar.Egress[0].Hosts)
			require.Same(t, fallback, ps.getSidecarScope(remote, nil))
		})
	}
	test.SetForTest(t, &features.SidecarMergeStrategy, "Merge")
	ps := newPushContextFunc()
	scope := ps.getSidecarScope(proxy, v2)
	require.Equal(t, "workload", scope.Name)
	require.Nil(t, scope.Sidecar.WorkloadSelector)
	require.Equal(t, []string{"workload/*", "ns-old/*", "mesh-a/*"}, scope.Sidecar.Egress[0].Hosts)
	for _, cfg := range store.List(gvk.Sidecar, NamespaceAll) {
		key := ConfigKey{Kind: kind.Sidecar, Name: cfg.Name, Namespace: cfg.Namespace}
		require.Equal(t, cfg.Name == "workload" || cfg.Name == "ns-old" || cfg.Name == "mesh-a", scope.DependsOnConfig(key, "root"))
	}
	require.Same(t, scope, ps.getSidecarScope(proxy, app))
	require.Equal(t, []string{"ns-old/*", "mesh-a/*"}, ps.getSidecarScope(proxy, nil).Sidecar.Egress[0].Hosts)
	root := ps.getSidecarScope(&Proxy{Type: SidecarProxy, ConfigNamespace: "root"}, app)
	require.Equal(t, []string{"root-app/*", "mesh-a/*"}, root.Sidecar.Egress[0].Hosts)
	remote := ps.getSidecarScope(&Proxy{Type: SidecarProxy, ConfigNamespace: "remote"}, app)
	require.Equal(t, []string{"mesh-a/*"}, remote.Sidecar.Egress[0].Hosts)
	require.Equal(t, "remote", remote.Namespace)
	standalone := ps.getSidecarScope(&Proxy{Type: SidecarProxy, ConfigNamespace: "no-default"}, app)
	require.Equal(t, []string{"standalone/*", "mesh-a/*"}, standalone.Sidecar.Egress[0].Hosts)
	for _, typ := range []NodeType{Router, Waypoint} {
		require.Nil(t, ps.getSidecarScope(&Proxy{Type: typ, ConfigNamespace: "reviews"}, v2).Sidecar)
	}
	test.SetForTest(t, &features.ConvertSidecarScopeConcurrency, 2)
	require.NoError(t, store.Delete(gvk.Sidecar, "mesh-a", "root", nil))
	updated := newPushContextFunc().getSidecarScope(proxy, v2)
	require.Equal(t, []string{"workload/*", "ns-old/*", "mesh-b/*"}, updated.Sidecar.Egress[0].Hosts)
	require.Equal(t, "mesh-a/*", scope.Sidecar.Egress[0].Hosts[2])
	require.NoError(t, store.Delete(gvk.Sidecar, "workload", "reviews", nil))
	require.NoError(t, store.Delete(gvk.Sidecar, "ns-old", "reviews", nil))
	updated = newPushContextFunc().getSidecarScope(proxy, v2)
	require.Equal(t, []string{"v2/*", "ns-new/*", "mesh-b/*"}, updated.Sidecar.Egress[0].Hosts)
}

func TestSidecarMergeScopeReuse(t *testing.T) {
	test.SetForTest(t, &features.SidecarMergeStrategy, "Merge")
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

func TestMergeSidecars(t *testing.T) {
	data, err := os.ReadFile("testdata/sidecar-merge.yaml")
	require.NoError(t, err)
	var cases []struct {
		Name      string
		Workload  json.RawMessage
		Namespace json.RawMessage
		Mesh      json.RawMessage
		Expected  json.RawMessage
	}
	require.NoError(t, yaml.UnmarshalStrict(data, &cases))
	require.NotEmpty(t, cases)
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			parseSidecarFunc := func(raw json.RawMessage) *networking.Sidecar {
				t.Helper()
				sc := &networking.Sidecar{}
				require.NoError(t, protojson.Unmarshal(raw, sc))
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
			want := parseSidecarFunc(tc.Expected)
			got := mergeSidecars(matches)
			require.Empty(t, cmp.Diff(want, got, protocmp.Transform()))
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
		for _, strategy := range []string{"Disabled", "Merge"} {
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
