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

	api "istio.io/api/networking/v1alpha1"
	selectorpb "istio.io/api/type/v1beta1"
	"istio.io/istio/pilot/pkg/serviceregistry/provider"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/labels"
	"istio.io/istio/pkg/config/mesh"
	"istio.io/istio/pkg/config/mesh/meshwatcher"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
	"istio.io/istio/pkg/util/sets"
)

func inboundPolicy(ns, name string, spec *api.InboundTrafficPolicy) config.Config {
	return config.Config{Meta: config.Meta{GroupVersionKind: gvk.InboundTrafficPolicy, Namespace: ns, Name: name}, Spec: spec}
}

func TestInboundTrafficPolicyResolution(t *testing.T) {
	empty := func() *api.InboundTrafficPolicy { return &api.InboundTrafficPolicy{} }
	selected := func() *api.InboundTrafficPolicy {
		return &api.InboundTrafficPolicy{Selector: &selectorpb.WorkloadSelector{MatchLabels: map[string]string{"app": "a"}}}
	}
	attached := func(group, kind, name string) *api.InboundTrafficPolicy {
		return &api.InboundTrafficPolicy{TargetRefs: []*selectorpb.PolicyTargetReference{{Group: group, Kind: kind, Name: name}}}
	}
	sidecar := &Proxy{Type: SidecarProxy, ConfigNamespace: "apps", Labels: labels.Instance{"app": "a"}}
	gateway := &Proxy{Type: Router, ConfigNamespace: "apps", Labels: labels.Instance{"gateway.networking.k8s.io/gateway-name": "ingress", "app": "a"}}
	waypoint := &Proxy{Type: Waypoint, ConfigNamespace: "hosting", Labels: labels.Instance{"gateway.networking.k8s.io/gateway-name": "waypoint", "app": "a"}}
	svc := &Service{Attributes: ServiceAttributes{Name: "service", Namespace: "apps", ServiceRegistry: provider.Kubernetes}}
	older := inboundPolicy("apps", "z", empty())
	older.CreationTimestamp = time.Unix(1, 0)
	newer := inboundPolicy("apps", "a", empty())
	newer.CreationTimestamp = time.Unix(2, 0)
	for _, tt := range []struct {
		name     string
		proxy    *Proxy
		service  *Service
		policies []config.Config
		want     string
	}{
		{name: "no policies", proxy: sidecar},
		{
			name:     "namespace before mesh",
			proxy:    sidecar,
			policies: []config.Config{inboundPolicy("root", "mesh", empty()), inboundPolicy("apps", "namespace", empty())},
			want:     "namespace",
		},
		{
			name:     "selector before namespace",
			proxy:    sidecar,
			policies: []config.Config{inboundPolicy("apps", "namespace", empty()), inboundPolicy("apps", "selector", selected())},
			want:     "selector",
		},
		{
			name:     "mismatching selector falls back",
			proxy:    &Proxy{Type: SidecarProxy, ConfigNamespace: "apps"},
			policies: []config.Config{inboundPolicy("apps", "selector", selected()), inboundPolicy("root", "mesh", empty())},
			want:     "mesh",
		},
		{name: "root selector stays local", proxy: sidecar, policies: []config.Config{inboundPolicy("root", "selector", selected())}},
		{
			name:     "root selector matches root workload",
			proxy:    &Proxy{Type: SidecarProxy, ConfigNamespace: "root", Labels: sidecar.Labels},
			policies: []config.Config{inboundPolicy("root", "mesh", empty()), inboundPolicy("root", "selector", selected())},
			want:     "selector",
		},
		{name: "oldest policy wins", proxy: sidecar, policies: []config.Config{newer, older}, want: "z"},
		{
			name:     "name breaks time tie",
			proxy:    sidecar,
			policies: []config.Config{inboundPolicy("apps", "z", empty()), inboundPolicy("apps", "a", empty())},
			want:     "a",
		},
		{
			name:     "service attachment ignored for sidecar",
			proxy:    sidecar,
			policies: []config.Config{inboundPolicy("apps", "service", attached("", "Service", "service"))},
		},
		{
			name:     "istio gateway uses selector",
			proxy:    &Proxy{Type: Router, ConfigNamespace: "apps", Labels: sidecar.Labels},
			policies: []config.Config{inboundPolicy("apps", "selector", selected())},
			want:     "selector",
		},
		{
			name:  "gateway attachment before default",
			proxy: gateway,
			policies: []config.Config{
				inboundPolicy("apps", "namespace", empty()),
				inboundPolicy("apps", "attached", attached("gateway.networking.k8s.io", "Gateway", "ingress")),
			},
			want: "attached",
		},
		{
			name:     "gateway ignores selectors",
			proxy:    gateway,
			policies: []config.Config{inboundPolicy("apps", "selector", selected()), inboundPolicy("root", "mesh", empty())},
			want:     "mesh",
		},
		{
			name:     "gateway wrong name ignored",
			proxy:    gateway,
			policies: []config.Config{inboundPolicy("apps", "other", attached("gateway.networking.k8s.io", "Gateway", "other"))},
		},
		{
			name:     "waypoint service attachment",
			proxy:    waypoint,
			service:  svc,
			policies: []config.Config{inboundPolicy("apps", "namespace", empty()), inboundPolicy("apps", "service", attached("core", "Service", "service"))},
			want:     "service",
		},
		{
			name:     "waypoint service default",
			proxy:    waypoint,
			service:  svc,
			policies: []config.Config{inboundPolicy("hosting", "hosting", empty()), inboundPolicy("apps", "namespace", empty())},
			want:     "namespace",
		},
		{
			name:     "waypoint ignores hosting default",
			proxy:    waypoint,
			service:  svc,
			policies: []config.Config{inboundPolicy("hosting", "hosting", empty()), inboundPolicy("root", "mesh", empty())},
			want:     "mesh",
		},
		{name: "waypoint ignores selectors", proxy: waypoint, service: svc, policies: []config.Config{inboundPolicy("apps", "selector", selected())}},
		{
			name:     "waypoint gateway unsupported",
			proxy:    waypoint,
			service:  svc,
			policies: []config.Config{inboundPolicy("hosting", "waypoint", attached("gateway.networking.k8s.io", "Gateway", "waypoint"))},
		},
		{name: "waypoint direct workload excluded", proxy: waypoint, policies: []config.Config{inboundPolicy("root", "mesh", empty())}},
		{
			name:     "service namespace isolation",
			proxy:    waypoint,
			service:  &Service{Attributes: ServiceAttributes{Name: "service", Namespace: "other", ServiceRegistry: provider.Kubernetes}},
			policies: []config.Config{inboundPolicy("apps", "service", attached("", "Service", "service"))},
		},
		{
			name:     "service entry is not core Service",
			proxy:    waypoint,
			service:  &Service{Attributes: ServiceAttributes{Name: "service", Namespace: "apps", ServiceRegistry: provider.External}},
			policies: []config.Config{inboundPolicy("apps", "service", attached("", "Service", "service"))},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			controller, _ := setupInboundTrafficPolicyController(t, tt.policies...)
			policies := controller.Snapshot("root")
			got := policies.Resolve(tt.proxy, tt.service)
			if tt.want == "" {
				assert.Equal(t, got == nil, true)
				return
			}
			if got == nil {
				t.Fatal("no winning policy")
			}
			assert.Equal(t, got.Name, tt.want)
		})
	}
}

func TestInboundTrafficPolicyPortReplacement(t *testing.T) {
	top := &api.HTTPSettings{Compression: &api.CompressionSettings{Response: &api.CompressionSettings_Response{}}}
	replacement := &api.HTTPSettings{}
	selected := &api.InboundTrafficPolicy{Http: top, PortLevelSettings: []*api.PortTrafficPolicy{
		{Port: &selectorpb.PortSelector{Number: 80}},
		{Port: &selectorpb.PortSelector{Number: 81}, Http: replacement},
	}}
	p := &InboundTrafficPolicies{byNamespace: map[string][]config.Config{"apps": {inboundPolicy("apps", "policy", selected)}}}
	proxy := &Proxy{Type: SidecarProxy, ConfigNamespace: "apps"}
	assert.Equal(t, p.HTTPForPort(proxy, nil, 80) == nil, true)
	assert.Equal(t, p.HTTPForPort(proxy, nil, 81) == replacement, true)
	assert.Equal(t, p.HTTPForPort(proxy, nil, 82) == top, true)
}

func TestInboundTrafficPolicyIncrementalUpdate(t *testing.T) {
	stop := test.NewStop(t)
	store := NewFakeStore()
	env := NewEnvironment()
	env.ConfigStore = store
	env.ServiceDiscovery = &localServiceDiscovery{}
	env.Watcher = meshwatcher.NewTestWatcher(mesh.DefaultMeshConfig())
	env.Init()
	env.VirtualServiceController = NewVirtualServiceController(store, VSControllerOptions{}, env.Watcher)
	env.InboundTrafficPolicyController = NewInboundTrafficPolicyController(store, InboundTrafficPolicyControllerOptions{})
	go env.InboundTrafficPolicyController.Run(stop)
	go store.Run(stop)
	go env.VirtualServiceController.Run(stop)
	kube.WaitForCacheSync("test", stop, store.HasSynced, env.VirtualServiceController.HasSynced, env.InboundTrafficPolicyController.HasSynced)
	proxy := &Proxy{Type: SidecarProxy, ConfigNamespace: "apps"}
	current := NewPushContext()
	current.InitContext(env, nil, nil)
	assert.Equal(t, current.InboundTrafficPolicies.Resolve(proxy, nil) == nil, true)
	cfg := inboundPolicy("apps", "policy", &api.InboundTrafficPolicy{})
	changed := &PushRequest{ConfigsUpdated: sets.New(ConfigKey{Kind: kind.InboundTrafficPolicy, Name: cfg.Name, Namespace: cfg.Namespace})}
	_, err := store.Create(cfg)
	assert.NoError(t, err)
	retry.UntilOrFail(t, func() bool {
		return env.InboundTrafficPolicyController.Snapshot(env.Mesh().RootNamespace).Resolve(proxy, nil) != nil
	})
	next := NewPushContext()
	next.InitContext(env, current, changed)
	assert.Equal(t, next.InboundTrafficPolicies.Resolve(proxy, nil).Name, "policy")
	assert.Equal(t, current.InboundTrafficPolicies.Resolve(proxy, nil) == nil, true)
	cfg.Spec = &api.InboundTrafficPolicy{Selector: &selectorpb.WorkloadSelector{MatchLabels: map[string]string{"app": "different"}}}
	_, err = store.Update(cfg)
	assert.NoError(t, err)
	retry.UntilOrFail(t, func() bool {
		return env.InboundTrafficPolicyController.Snapshot(env.Mesh().RootNamespace).Resolve(proxy, nil) == nil
	})
	updated := NewPushContext()
	updated.InitContext(env, next, changed)
	assert.Equal(t, updated.InboundTrafficPolicies.Resolve(proxy, nil) == nil, true)
	assert.Equal(t, next.InboundTrafficPolicies.Resolve(proxy, nil).Name, "policy")
	unrelated := NewPushContext()
	unrelated.InitContext(env, next, &PushRequest{ConfigsUpdated: sets.New(ConfigKey{Kind: kind.Telemetry})})
	assert.Equal(t, unrelated.InboundTrafficPolicies.Resolve(proxy, nil) == nil, true)
	assert.Equal(t, next.InboundTrafficPolicies.Resolve(proxy, nil).Name, "policy")
	assert.NoError(t, store.Delete(gvk.InboundTrafficPolicy, cfg.Name, cfg.Namespace, nil))
	retry.UntilOrFail(t, func() bool {
		return len(env.InboundTrafficPolicyController.Snapshot(env.Mesh().RootNamespace).byNamespace) == 0
	})
	deleted := NewPushContext()
	deleted.InitContext(env, next, changed)
	assert.Equal(t, deleted.InboundTrafficPolicies.Resolve(proxy, nil) == nil, true)
}

func TestInboundTrafficPolicyEmptyWinner(t *testing.T) {
	top := &api.HTTPSettings{Compression: &api.CompressionSettings{}}
	p := &InboundTrafficPolicies{
		rootNamespace: "root",
		byNamespace: map[string][]config.Config{
			"root": {inboundPolicy("root", "mesh", &api.InboundTrafficPolicy{Http: top})},
			"apps": {inboundPolicy("apps", "empty", &api.InboundTrafficPolicy{})},
		},
	}
	proxy := &Proxy{Type: SidecarProxy, ConfigNamespace: "apps"}
	assert.Equal(t, p.Resolve(proxy, nil).Name, "empty")
	assert.Equal(t, p.HTTPForPort(proxy, nil, 80) == nil, true)
}
