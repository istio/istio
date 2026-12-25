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

package xds

import (
	"fmt"
	"testing"

	envoycore "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	"k8s.io/apimachinery/pkg/types"

	"istio.io/api/label"
	mesh "istio.io/api/mesh/v1alpha1"
	networking "istio.io/api/networking/v1alpha3"
	security "istio.io/api/security/v1beta1"
	"istio.io/api/type/v1beta1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/model/credentials"
	"istio.io/istio/pilot/pkg/networking/core"
	v3 "istio.io/istio/pilot/pkg/xds/v3"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/protocol"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/config/visibility"
	"istio.io/istio/pkg/jwt"
	"istio.io/istio/pkg/spiffe"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/sets"
	"istio.io/istio/pkg/workloadapi"
)

func TestGatewayBackendClientCredentialEDS(t *testing.T) {
	services := []*model.Service{}
	clusters := sets.New[string]()
	for _, name := range []string{"eds-1.default.svc.cluster.local", "eds-2.default.svc.cluster.local"} {
		services = append(services, &model.Service{
			Hostname: host.Name(name),
			Ports: model.PortList{{
				Name: "http", Port: 80, Protocol: protocol.HTTP,
			}},
			Attributes: model.ServiceAttributes{Namespace: "default"},
		})
		clusters.Insert("outbound|80||" + name)
	}
	cg := core.NewConfigGenTest(t, core.TestOptions{
		Services: services,
		Configs: []config.Config{{
			Meta: config.Meta{
				GroupVersionKind: gvk.Gateway, Name: "gateway", Namespace: "default",
				Annotations: map[string]string{constants.InternalGatewayParent: "default/gateway"},
			},
			Spec: &networking.Gateway{Servers: []*networking.Server{{
				Port: &networking.Port{Number: 80, Name: "http", Protocol: "HTTP"}, Hosts: []string{"*"},
			}}},
		}},
	})
	parent := types.NamespacedName{Namespace: "default", Name: "gateway"}
	refs := map[types.NamespacedName]string{}
	push := cg.PushContext()
	push.GatewayAPIController = model.FakeController{BackendClientCredentials: refs}
	gen := &EdsGenerator{Cache: model.DisabledCache{}, EndpointIndex: cg.Env().EndpointIndex}
	watch := &model.WatchedResource{TypeUrl: v3.EndpointType, ResourceNames: clusters}
	const (
		a = "kubernetes-gateway://default/client-a"
		b = "kubernetes-gateway://default/client-b"
	)
	for _, tt := range []struct {
		name, previous, current string
	}{
		{"unconfigured", "", ""},
		{"unchanged", a, a},
		{"added", "", a},
		{"replaced", a, b},
		{"removed", a, ""},
		{"invalidated", a, credentials.InvalidSecretTypeURI},
		{"recovered", credentials.InvalidSecretTypeURI, a},
	} {
		t.Run(tt.name, func(t *testing.T) {
			refs[parent] = tt.previous
			proxy := cg.SetupProxy(&model.Proxy{Type: model.Router})
			refs[parent] = tt.current
			proxy.SetGatewaysForProxy(push)
			for _, mixed := range []bool{false, true} {
				t.Run(fmt.Sprintf("mixed=%v", mixed), func(t *testing.T) {
					updates := sets.New(model.ConfigKey{Kind: kind.Gateway, Name: "gateway", Namespace: "default"})
					want := sets.New[string]()
					if mixed {
						updates.Insert(model.ConfigKey{Kind: kind.Endpoints, Name: "eds-1.default.svc.cluster.local", Namespace: "default"})
						want.Insert("outbound|80||eds-1.default.svc.cluster.local")
					}
					if tt.previous != tt.current {
						want = clusters
					}
					req := &model.PushRequest{Push: push, ConfigsUpdated: updates}
					resources, _, err := gen.Generate(proxy, watch, req)
					assert.NoError(t, err)
					delta, removed, _, _, err := gen.GenerateDeltas(proxy, req, watch)
					assert.NoError(t, err)
					assert.Equal(t, len(removed), 0)
					for _, result := range []model.Resources{resources, delta} {
						got := sets.New[string]()
						for _, resource := range result {
							got.Insert(resource.Name)
						}
						assert.Equal(t, got, want)
					}
				})
			}
		})
	}
}

func TestWorkloadSubscriberNeedsAddressPush(t *testing.T) {
	test.SetForTest(t, &features.ScopedAddressPushes, true)
	push := core.NewConfigGenTest(t, core.TestOptions{}).PushContext()
	const addr = "Kubernetes//Pod/default/x"
	for _, nodeType := range []model.NodeType{model.Router, model.SidecarProxy} {
		for _, subscribed := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/subscribed=%v", nodeType, subscribed), func(t *testing.T) {
				proxy := &model.Proxy{
					Type:             nodeType,
					Metadata:         &model.NodeMetadata{},
					WatchedResources: map[string]*model.WatchedResource{},
				}
				if subscribed {
					proxy.NewWatchedResource(v3.WorkloadType, nil)
				}
				req := &model.PushRequest{
					Push:             push,
					AddressesUpdated: sets.New(addr),
					ConfigsUpdated:   sets.New(model.ConfigKey{Kind: kind.Address, Name: addr}),
				}
				filtered, needsPush := DefaultProxyNeedsPush(proxy, req)
				assert.Equal(t, needsPush, subscribed)
				assert.Equal(t, len(filtered.ConfigsUpdated), 0)
				assert.Equal(t, filtered.AddressesUpdated, sets.New(addr))
				assert.Equal(t, req.ConfigsUpdated, sets.New(model.ConfigKey{Kind: kind.Address, Name: addr}))

				req.AddressesUpdated = nil
				_, needsPush = DefaultProxyNeedsPush(proxy, req)
				assert.Equal(t, needsPush, false)
			})
		}
	}
}

func TestGatewayScopeDependencies(t *testing.T) {
	const gatewayNamespace = "gateway"
	const serviceNamespace = "backend"
	const rootNamespace = "root"
	const serviceHost = "backend.example.com"
	service := &model.Service{
		Hostname: serviceHost,
		Attributes: model.ServiceAttributes{
			Namespace: serviceNamespace,
			ExportTo:  sets.New(visibility.Public),
		},
	}
	destinationRule := config.Config{
		Meta: config.Meta{GroupVersionKind: gvk.DestinationRule, Name: "dr", Namespace: serviceNamespace},
		Spec: &networking.DestinationRule{Host: serviceHost},
	}
	peerAuthentication := config.Config{
		Meta: config.Meta{GroupVersionKind: gvk.PeerAuthentication, Name: "pa", Namespace: serviceNamespace},
		Spec: &security.PeerAuthentication{},
	}
	old := core.NewConfigGenTest(t, core.TestOptions{
		Services:   []*model.Service{service},
		Configs:    []config.Config{destinationRule, peerAuthentication},
		MeshConfig: &mesh.MeshConfig{RootNamespace: rootNamespace},
	})
	current := core.NewConfigGenTest(t, core.TestOptions{
		Services:   []*model.Service{service},
		MeshConfig: &mesh.MeshConfig{RootNamespace: rootNamespace},
	})
	proxy := &model.Proxy{Type: model.Router, ConfigNamespace: gatewayNamespace, Metadata: &model.NodeMetadata{}}
	proxy.SetSidecarScope(old.PushContext())
	proxy.SetSidecarScope(current.PushContext())

	t.Run("removed dependencies", func(t *testing.T) {
		for _, k := range []kind.Kind{kind.DestinationRule, kind.PeerAuthentication} {
			name := "dr"
			if k == kind.PeerAuthentication {
				name = "pa"
			}
			key := model.ConfigKey{Kind: k, Name: name, Namespace: serviceNamespace}
			assert.Equal(t, proxy.SidecarScope.DependsOnConfig(key, rootNamespace), false)
			assert.Equal(t, proxy.PrevSidecarScope.DependsOnConfig(key, rootNamespace), true)
			_, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{
				Push: current.PushContext(), ConfigsUpdated: sets.New(key),
			})
			assert.Equal(t, needsPush, true)
		}
	})

	t.Run("current dependencies", func(t *testing.T) {
		proxy := &model.Proxy{Type: model.Router, ConfigNamespace: gatewayNamespace, Metadata: &model.NodeMetadata{}}
		proxy.SetSidecarScope(old.PushContext())
		for _, cfg := range []config.Config{destinationRule, peerAuthentication} {
			_, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{
				Push: old.PushContext(), ConfigsUpdated: sets.New(model.ConfigKey{
					Kind: gvk.MustToKind(cfg.GroupVersionKind), Name: cfg.Name, Namespace: cfg.Namespace,
				}),
			})
			assert.Equal(t, needsPush, true)
		}
	})

	t.Run("service visibility", func(t *testing.T) {
		// Without filtered gateway clusters, ServiceEntry updates follow the scope's dependencies like
		// any other config: the visible service by hostname and namespace, not by hostname alone.
		test.SetForTest(t, &features.FilterGatewayClusterConfig, false)
		for _, tt := range []struct {
			key  model.ConfigKey
			want bool
		}{
			{model.ConfigKey{Kind: kind.ServiceEntry, Name: serviceHost, Namespace: serviceNamespace}, true},
			{model.ConfigKey{Kind: kind.ServiceEntry, Name: serviceHost, Namespace: "unrelated"}, false},
			{model.ConfigKey{Kind: kind.ServiceEntry, Name: "other.example.com", Namespace: serviceNamespace}, false},
		} {
			filtered, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{
				Push: current.PushContext(), ConfigsUpdated: sets.New(tt.key),
			})
			assert.Equal(t, needsPush, tt.want, tt.key.String())
			assert.Equal(t, filtered.ConfigsUpdated.Contains(tt.key), tt.want, tt.key.String())
		}
	})

	for _, k := range []kind.Kind{
		kind.EnvoyFilter, kind.RequestAuthentication, kind.AuthorizationPolicy,
		kind.Telemetry, kind.TrafficExtension, kind.WasmPlugin,
	} {
		for _, ns := range []string{rootNamespace, gatewayNamespace, "unrelated"} {
			t.Run(k.String()+"/"+ns, func(t *testing.T) {
				key := model.ConfigKey{Kind: k, Name: "policy", Namespace: ns}
				req := &model.PushRequest{Push: current.PushContext(), ConfigsUpdated: sets.New(key)}
				filtered, needsPush := DefaultProxyNeedsPush(proxy, req)
				want := ns != "unrelated"
				assert.Equal(t, needsPush, want)
				assert.Equal(t, filtered.ConfigsUpdated.Contains(key), want)
				assert.Equal(t, req.ConfigsUpdated.Contains(key), true)
			})
		}
	}

	for _, k := range []kind.Kind{kind.DestinationRule, kind.PeerAuthentication, kind.VirtualService, kind.Gateway} {
		t.Run(k.String(), func(t *testing.T) {
			_, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{
				Push: current.PushContext(), ConfigsUpdated: sets.New(model.ConfigKey{
					Kind: k, Name: "unrelated", Namespace: "unrelated",
				}),
			})
			assert.Equal(t, needsPush, k == kind.Gateway)
		})
	}

	t.Run("service update merged with unrelated filter", func(t *testing.T) {
		serviceKey := model.ConfigKey{Kind: kind.ServiceEntry, Name: serviceHost, Namespace: serviceNamespace}
		filterKey := model.ConfigKey{Kind: kind.EnvoyFilter, Name: "filter", Namespace: "unrelated"}
		for _, forced := range []bool{false, true} {
			req := &model.PushRequest{
				Push: current.PushContext(), ConfigsUpdated: sets.New(serviceKey, filterKey), Forced: forced,
			}
			filtered, needsPush := DefaultProxyNeedsPush(proxy, req)
			assert.Equal(t, needsPush, true)
			assert.Equal(t, filtered.ConfigsUpdated.Contains(serviceKey), true)
			assert.Equal(t, filtered.ConfigsUpdated.Contains(filterKey), forced)
			assert.Equal(t, req.ConfigsUpdated.Contains(filterKey), true)
		}
	})
}

func TestEnvoyFilterWorkloadSelectorNeedsPush(t *testing.T) {
	const (
		rootNamespace = "root"
		proxyNs       = "app"
		otherNs       = "other"
	)
	envoyFilter := func(ns string, selector map[string]string) config.Config {
		spec := &networking.EnvoyFilter{}
		if selector != nil {
			spec.WorkloadSelector = &networking.WorkloadSelector{Labels: selector}
		}
		return config.Config{
			Meta: config.Meta{GroupVersionKind: gvk.EnvoyFilter, Name: "ef", Namespace: ns},
			Spec: spec,
		}
	}
	newPush := func(cfgs ...config.Config) *model.PushContext {
		return core.NewConfigGenTest(t, core.TestOptions{
			Configs:    cfgs,
			MeshConfig: &mesh.MeshConfig{RootNamespace: rootNamespace},
		}).PushContext()
	}
	matching := map[string]string{"app": "a"}
	nonMatching := map[string]string{"app": "b"}

	cases := []struct {
		name string
		// previous is the PushContext the proxy was last evaluated against, nil if there is none.
		previous *model.PushContext
		current  *model.PushContext
		key      model.ConfigKey
		want     bool
	}{
		{
			name:    "selector matches proxy",
			current: newPush(envoyFilter(proxyNs, matching)),
			key:     model.ConfigKey{Kind: kind.EnvoyFilter, Name: "ef", Namespace: proxyNs},
			want:    true,
		},
		{
			name:    "no selector matches proxy",
			current: newPush(envoyFilter(rootNamespace, nil)),
			key:     model.ConfigKey{Kind: kind.EnvoyFilter, Name: "ef", Namespace: rootNamespace},
			want:    true,
		},
		{
			name:     "selector does not match proxy, was never selecting it",
			previous: newPush(envoyFilter(proxyNs, nonMatching)),
			current:  newPush(envoyFilter(proxyNs, nonMatching)),
			key:      model.ConfigKey{Kind: kind.EnvoyFilter, Name: "ef", Namespace: proxyNs},
			want:     false,
		},
		{
			name:     "root namespace selector does not match proxy",
			previous: newPush(envoyFilter(rootNamespace, nonMatching)),
			current:  newPush(envoyFilter(rootNamespace, nonMatching)),
			key:      model.ConfigKey{Kind: kind.EnvoyFilter, Name: "ef", Namespace: rootNamespace},
			want:     false,
		},
		{
			name:     "selector no longer matches proxy",
			previous: newPush(envoyFilter(proxyNs, matching)),
			current:  newPush(envoyFilter(proxyNs, nonMatching)),
			key:      model.ConfigKey{Kind: kind.EnvoyFilter, Name: "ef", Namespace: proxyNs},
			want:     true,
		},
		{
			name:     "selector starts matching proxy",
			previous: newPush(envoyFilter(proxyNs, nonMatching)),
			current:  newPush(envoyFilter(proxyNs, matching)),
			key:      model.ConfigKey{Kind: kind.EnvoyFilter, Name: "ef", Namespace: proxyNs},
			want:     true,
		},
		{
			name:     "matching EnvoyFilter deleted",
			previous: newPush(envoyFilter(proxyNs, matching)),
			current:  newPush(),
			key:      model.ConfigKey{Kind: kind.EnvoyFilter, Name: "ef", Namespace: proxyNs},
			want:     true,
		},
		{
			name:     "non matching EnvoyFilter deleted",
			previous: newPush(envoyFilter(proxyNs, nonMatching)),
			current:  newPush(),
			key:      model.ConfigKey{Kind: kind.EnvoyFilter, Name: "ef", Namespace: proxyNs},
			want:     false,
		},
		{
			name:    "no previous PushContext assumes it may apply",
			current: newPush(envoyFilter(proxyNs, nonMatching)),
			key:     model.ConfigKey{Kind: kind.EnvoyFilter, Name: "ef", Namespace: proxyNs},
			want:    true,
		},
		{
			name:     "EnvoyFilter in an unrelated namespace is still skipped",
			previous: newPush(envoyFilter(otherNs, matching)),
			current:  newPush(envoyFilter(otherNs, matching)),
			key:      model.ConfigKey{Kind: kind.EnvoyFilter, Name: "ef", Namespace: otherNs},
			want:     false,
		},
	}
	for _, nodeType := range []model.NodeType{model.SidecarProxy, model.Router} {
		for _, tt := range cases {
			t.Run(fmt.Sprintf("%s/%s", nodeType, tt.name), func(t *testing.T) {
				proxy := &model.Proxy{
					Type:            nodeType,
					ConfigNamespace: proxyNs,
					Labels:          map[string]string{"app": "a"},
					Metadata:        &model.NodeMetadata{},
				}
				proxy.SetSidecarScope(tt.current)
				proxy.PrevPushContext = tt.previous
				_, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{
					Push: tt.current, ConfigsUpdated: sets.New(tt.key),
				})
				assert.Equal(t, needsPush, tt.want)
			})
		}
	}

	t.Run("unrelated update still pushes alongside a skipped EnvoyFilter", func(t *testing.T) {
		current := newPush(envoyFilter(proxyNs, nonMatching))
		proxy := &model.Proxy{
			Type: model.SidecarProxy, ConfigNamespace: proxyNs, Labels: map[string]string{"app": "a"},
			Metadata: &model.NodeMetadata{},
		}
		proxy.SetSidecarScope(current)
		proxy.PrevPushContext = current
		efKey := model.ConfigKey{Kind: kind.EnvoyFilter, Name: "ef", Namespace: proxyNs}
		authzKey := model.ConfigKey{Kind: kind.AuthorizationPolicy, Name: "ap", Namespace: proxyNs}
		filtered, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{
			Push: current, ConfigsUpdated: sets.New(efKey, authzKey),
		})
		assert.Equal(t, needsPush, true)
		assert.Equal(t, filtered.ConfigsUpdated.Contains(efKey), false)
	})
}

func TestGatewayVirtualServiceDependencies(t *testing.T) {
	for _, change := range []string{"rebound", "deleted", "hidden"} {
		t.Run(change, func(t *testing.T) {
			route := config.Config{
				Meta: config.Meta{GroupVersionKind: gvk.VirtualService, Name: "route", Namespace: "routes"},
				Spec: &networking.VirtualService{Hosts: []string{"example.com"}, Gateways: []string{"gateways/a"}},
			}
			old := core.NewConfigGenTest(t, core.TestOptions{Configs: []config.Config{route}})
			var updated []config.Config
			if change != "deleted" {
				route = route.DeepCopy()
				if change == "rebound" {
					route.Spec.(*networking.VirtualService).Gateways = []string{"gateways/b"}
				} else {
					route.Spec.(*networking.VirtualService).ExportTo = []string{"."}
				}
				updated = []config.Config{route}
			}
			current := core.NewConfigGenTest(t, core.TestOptions{Configs: updated})
			key := model.ConfigKey{Kind: kind.VirtualService, Name: "route", Namespace: "routes"}
			for _, gateway := range []string{"a", "b", "unrelated"} {
				names := []string{"gateways/" + gateway}
				proxy := &model.Proxy{
					Type: model.Router, ConfigNamespace: "proxy", Metadata: &model.NodeMetadata{},
					MergedGateway: &model.MergedGateway{GatewayNames: names, GatewayScopeKey: model.NewGatewayScopeKey(model.Router, "proxy", names)},
				}
				proxy.SetSidecarScope(old.PushContext())
				proxy.SetSidecarScope(current.PushContext())
				rootNamespace := current.PushContext().Mesh.RootNamespace
				assert.Equal(t, proxy.SidecarScope.DependsOnConfig(key, rootNamespace), gateway == "b" && change == "rebound")
				assert.Equal(t, proxy.PrevSidecarScope.DependsOnConfig(key, rootNamespace), gateway == "a")
				filtered, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{
					Push: current.PushContext(), ConfigsUpdated: sets.New(key),
				})
				want := gateway == "a" || (gateway == "b" && change == "rebound")
				assert.Equal(t, needsPush, want)
				assert.Equal(t, filtered.ConfigsUpdated.Contains(key), want)
			}
		})
	}
}

func TestGatewaySidecarScopeReselection(t *testing.T) {
	test.SetForTest(t, &features.ScopeGatewayToNamespace, false)
	gateway := func(name string, ports ...uint32) config.Config {
		servers := make([]*networking.Server, 0, len(ports))
		for _, port := range ports {
			servers = append(servers, &networking.Server{
				Hosts: []string{"*"}, Port: &networking.Port{Number: port, Name: fmt.Sprint("http-", port), Protocol: "HTTP"},
			})
		}
		return config.Config{
			Meta: config.Meta{GroupVersionKind: gvk.Gateway, Name: name, Namespace: "gateways"},
			Spec: &networking.Gateway{Selector: map[string]string{"app": "gateway"}, Servers: servers},
		}
	}
	proxyTypes := []struct {
		name   string
		typ    model.NodeType
		labels map[string]string
	}{
		{"router", model.Router, map[string]string{"app": "gateway"}},
		{"east-west", model.Waypoint, map[string]string{
			"app": "gateway", label.GatewayManaged.Name: constants.ManagedGatewayEastWestControllerLabel,
		}},
	}
	cases := []struct {
		name            string
		gateways        []config.Config
		wantNames       sets.Set[string]
		wantReselection bool
	}{
		{"server count changed", []config.Config{gateway("a", 80, 81)}, sets.New("gateways/a"), false},
		{"gateway added", []config.Config{gateway("a", 80), gateway("b", 80)}, sets.New("gateways/a", "gateways/b"), true},
		{"gateway replaced", []config.Config{gateway("b", 80)}, sets.New("gateways/b"), true},
		{"gateway removed", nil, sets.New[string](), true},
	}
	for _, pt := range proxyTypes {
		for _, tt := range cases {
			t.Run(pt.name+"/"+tt.name, func(t *testing.T) {
				routes := []config.Config{
					{
						Meta: config.Meta{GroupVersionKind: gvk.VirtualService, Name: "a", Namespace: "routes"},
						Spec: &networking.VirtualService{Hosts: []string{"a.example.com"}, Gateways: []string{"gateways/a"}},
					},
					{
						Meta: config.Meta{GroupVersionKind: gvk.VirtualService, Name: "b", Namespace: "routes"},
						Spec: &networking.VirtualService{Hosts: []string{"b.example.com"}, Gateways: []string{"gateways/b"}},
					},
				}
				old := core.NewConfigGenTest(t, core.TestOptions{Configs: append([]config.Config{gateway("a", 80)}, routes...)})
				proxy := &model.Proxy{
					Type: pt.typ, ConfigNamespace: "proxy",
					Metadata: &model.NodeMetadata{Labels: pt.labels}, XdsNode: &envoycore.Node{}, LastPushContext: old.PushContext(),
				}
				server := &DiscoveryServer{Env: old.Env()}
				server.computeProxyState(proxy, nil)
				oldScope := proxy.SidecarScope
				rootNamespace := old.PushContext().Mesh.RootNamespace
				assert.Equal(t, oldScope.DependsOnConfig(model.ConfigKey{Kind: kind.VirtualService, Name: "a", Namespace: "routes"}, rootNamespace), true)
				assert.Equal(t, len(proxy.SidecarScope.GatewayVirtualServices("gateways/a")), 1)
				current := core.NewConfigGenTest(t, core.TestOptions{Configs: append(tt.gateways, routes...)})
				server.Env = current.Env()
				server.computeProxyState(proxy, &model.PushRequest{
					Push: current.PushContext(), ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Gateway, Name: "a", Namespace: "gateways"}),
				})
				assert.Equal(t, proxy.PrevMergedGateway.GatewayNames, []string{"gateways/a"})
				gatewayNames := proxy.MergedGateway.GetGatewayNames()
				assert.Equal(t, sets.New(gatewayNames...), tt.wantNames)
				assert.Equal(t, proxy.SidecarScope != oldScope, tt.wantReselection)
				for _, name := range []string{"a", "b"} {
					bound := tt.wantNames.Contains("gateways/" + name)
					assert.Equal(t, proxy.SidecarScope.DependsOnConfig(model.ConfigKey{Kind: kind.VirtualService, Name: name, Namespace: "routes"},
						rootNamespace), bound)
					// Generation reads gateway VirtualServices from the scope, which must follow the merged gateways.
					virtualServices := proxy.SidecarScope.GatewayVirtualServices("gateways/" + name)
					assert.Equal(t, len(virtualServices) == 1 && virtualServices[0].Name == name, bound)
				}
				key := model.ConfigKey{Kind: kind.VirtualService, Name: "a", Namespace: "routes"}
				if tt.wantReselection {
					assert.Equal(t, proxy.PrevSidecarScope == oldScope, true)
					assert.Equal(t, proxy.PrevSidecarScope.DependsOnConfig(key, rootNamespace), true)
				}
				// Removing a gateway reselects the scope, but its previously imported VirtualServices
				// must still be classified as dependencies through the previous scope.
				assert.Equal(t, proxyDependentOnConfig(proxy, key, current.PushContext()), true)
				filtered, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{
					Push: current.PushContext(), ConfigsUpdated: sets.New(key),
				})
				assert.Equal(t, needsPush, true)
				assert.Equal(t, filtered.ConfigsUpdated.Contains(key), true)
				_, needsPush = DefaultProxyNeedsPush(proxy, &model.PushRequest{
					Push: current.PushContext(), ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Gateway, Name: "a", Namespace: "gateways"}),
				})
				assert.Equal(t, needsPush, true)
			})
		}
	}
}

func TestGatewaySidecarScopeFromNoGateways(t *testing.T) {
	test.SetForTest(t, &features.ScopeGatewayToNamespace, false)
	gateway := config.Config{
		Meta: config.Meta{GroupVersionKind: gvk.Gateway, Name: "a", Namespace: "gateways"},
		Spec: &networking.Gateway{Selector: map[string]string{"app": "gateway"}, Servers: []*networking.Server{{
			Hosts: []string{"*"}, Port: &networking.Port{Number: 80, Name: "http", Protocol: "HTTP"},
		}}},
	}
	route := config.Config{
		Meta: config.Meta{GroupVersionKind: gvk.VirtualService, Name: "a", Namespace: "routes"},
		Spec: &networking.VirtualService{Hosts: []string{"a.example.com"}, Gateways: []string{"gateways/a"}},
	}
	key := model.ConfigKey{Kind: kind.VirtualService, Name: "a", Namespace: "routes"}
	for _, pt := range []struct {
		name   string
		typ    model.NodeType
		labels map[string]string
	}{
		{"router", model.Router, map[string]string{"app": "gateway"}},
		{"east-west", model.Waypoint, map[string]string{
			"app": "gateway", label.GatewayManaged.Name: constants.ManagedGatewayEastWestControllerLabel,
		}},
	} {
		t.Run(pt.name, func(t *testing.T) {
			// The proxy connects before any Gateway selects it, so it has no merged gateway and
			// sits on the namespace scope, which neither depends on nor serves gateway routes.
			old := core.NewConfigGenTest(t, core.TestOptions{Configs: []config.Config{route}})
			proxy := &model.Proxy{
				Type: pt.typ, ConfigNamespace: "proxy",
				Metadata: &model.NodeMetadata{Labels: pt.labels}, XdsNode: &envoycore.Node{}, LastPushContext: old.PushContext(),
			}
			server := &DiscoveryServer{Env: old.Env()}
			server.computeProxyState(proxy, nil)
			assert.Equal(t, proxy.MergedGateway == nil, true)
			baseScope := proxy.SidecarScope
			assert.Equal(t, baseScope.DependsOnConfig(key, old.PushContext().Mesh.RootNamespace), false)
			assert.Equal(t, len(proxy.SidecarScope.GatewayVirtualServices("gateways/a")), 0)
			_, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{Push: old.PushContext(), ConfigsUpdated: sets.New(key)})
			assert.Equal(t, needsPush, pt.typ != model.Router)

			// Creating the Gateway moves the proxy from no gateways to {a}. That alone must reselect
			// the scope, or generation would read an empty gateway VirtualService list.
			current := core.NewConfigGenTest(t, core.TestOptions{Configs: []config.Config{gateway, route}})
			server.Env = current.Env()
			server.computeProxyState(proxy, &model.PushRequest{
				Push: current.PushContext(), ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Gateway, Name: "a", Namespace: "gateways"}),
			})
			assert.Equal(t, proxy.MergedGateway.GetGatewayNames(), []string{"gateways/a"})
			assert.Equal(t, len(proxy.PrevMergedGateway.GetGatewayNames()), 0)
			assert.Equal(t, proxy.SidecarScope != baseScope, true)
			assert.Equal(t, proxy.PrevSidecarScope == baseScope, true)
			assert.Equal(t, proxy.SidecarScope.DependsOnConfig(key, current.PushContext().Mesh.RootNamespace), true)
			virtualServices := proxy.SidecarScope.GatewayVirtualServices("gateways/a")
			assert.Equal(t, len(virtualServices), 1)
			assert.Equal(t, virtualServices[0].Name, "a")
			assert.Equal(t, proxyDependentOnConfig(proxy, key, current.PushContext()), true)
			_, needsPush = DefaultProxyNeedsPush(proxy, &model.PushRequest{Push: current.PushContext(), ConfigsUpdated: sets.New(key)})
			assert.Equal(t, needsPush, true)
		})
	}
}

func TestProxyNeedsPush(t *testing.T) {
	const (
		svcName        = "svc1.com"
		privateSvcName = "private.com"
		drName         = "dr1"
		vsName         = "vs1"
		scName         = "sc1"
		nsName         = "ns1"
		nsRoot         = "rootns"
		generalName    = "name1"

		invalidNameSuffix = "invalid"
	)

	type Case struct {
		name        string
		proxy       *model.Proxy
		configs     sets.Set[model.ConfigKey]
		forced      bool
		want        bool
		wantConfigs sets.Set[model.ConfigKey]
	}

	sidecar := &model.Proxy{
		Type: model.SidecarProxy, IPAddresses: []string{"127.0.0.1"}, Metadata: &model.NodeMetadata{},
		SidecarScope: &model.SidecarScope{Name: generalName, Namespace: nsName},
	}
	gateway := &model.Proxy{
		Type:            model.Router,
		ConfigNamespace: nsName,
		Metadata:        &model.NodeMetadata{Namespace: nsName},
		Labels:          map[string]string{"gateway": "gateway"},
	}
	// A sidecar-type proxy subscribed to Workload Address resources (e.g. WDS on-demand clients)
	// must keep receiving Address pushes.
	workloadClient := &model.Proxy{
		Type: model.SidecarProxy, IPAddresses: []string{"127.0.0.2"}, Metadata: &model.NodeMetadata{},
		SidecarScope:     &model.SidecarScope{Name: generalName, Namespace: nsName},
		WatchedResources: map[string]*model.WatchedResource{},
	}
	workloadClient.NewWatchedResource(v3.AddressType, nil)

	sidecarScopeKindNames := map[kind.Kind]string{
		kind.ServiceEntry: svcName, kind.VirtualService: vsName, kind.DestinationRule: drName, kind.Sidecar: scName,
	}
	for kind, name := range sidecarScopeKindNames {
		sidecar.SidecarScope.AddConfigDependencies(model.ConfigKey{Kind: kind, Name: name, Namespace: nsName}.HashCode())
	}
	for kind := range UnAffectedConfigKinds[model.SidecarProxy] {
		sidecar.SidecarScope.AddConfigDependencies(model.ConfigKey{
			Kind:      kind,
			Name:      generalName,
			Namespace: nsName,
		}.HashCode())
	}

	cases := []Case{
		{"no namespace or configs", sidecar, nil, false, false, nil},
		{"forced push with no namespace or configs", sidecar, nil, true, true, nil},
		{
			"gateway config for sidecar", sidecar,
			sets.New(model.ConfigKey{Kind: kind.Gateway, Name: generalName, Namespace: nsName}),
			false,
			false,
			sets.New[model.ConfigKey](),
		},
		{
			"gateway config for gateway", gateway,
			sets.New(model.ConfigKey{Kind: kind.Gateway, Name: generalName, Namespace: nsName}),
			false,
			true,
			sets.New(model.ConfigKey{Kind: kind.Gateway, Name: generalName, Namespace: nsName}),
		},
		{
			"sidecar config for gateway", gateway, sets.New(model.ConfigKey{Kind: kind.Sidecar, Name: scName, Namespace: nsName}),
			false,
			false,
			sets.New[model.ConfigKey](),
		},
		{
			"invalid config for sidecar", sidecar,
			sets.New(model.ConfigKey{Kind: kind.Kind(255), Name: generalName, Namespace: nsName}),
			false,
			true,
			sets.New(model.ConfigKey{Kind: kind.Kind(255), Name: generalName, Namespace: nsName}),
		},
		{
			"mixture matched and unmatched config for sidecar",
			sidecar,
			sets.New(
				model.ConfigKey{Kind: kind.DestinationRule, Name: drName, Namespace: nsName},
				model.ConfigKey{Kind: kind.ServiceEntry, Name: svcName + invalidNameSuffix, Namespace: nsName},
			),
			false,
			true,
			sets.New(
				model.ConfigKey{Kind: kind.DestinationRule, Name: drName, Namespace: nsName},
			),
		},
		{
			"mixture unmatched and unmatched config for sidecar",
			sidecar,
			sets.New(
				model.ConfigKey{Kind: kind.DestinationRule, Name: drName + invalidNameSuffix, Namespace: nsName},
				model.ConfigKey{Kind: kind.ServiceEntry, Name: svcName + invalidNameSuffix, Namespace: nsName},
			),
			false,
			false,
			sets.New[model.ConfigKey](),
		},
		{
			"forced push with mixture unmatched and unmatched config for sidecar",
			sidecar,
			sets.New(
				model.ConfigKey{Kind: kind.DestinationRule, Name: drName + invalidNameSuffix, Namespace: nsName},
				model.ConfigKey{Kind: kind.ServiceEntry, Name: svcName + invalidNameSuffix, Namespace: nsName},
			),
			true,
			true,
			sets.New(
				model.ConfigKey{Kind: kind.DestinationRule, Name: drName + invalidNameSuffix, Namespace: nsName},
				model.ConfigKey{Kind: kind.ServiceEntry, Name: svcName + invalidNameSuffix, Namespace: nsName},
			),
		},
		{
			"address config for sidecar", sidecar,
			sets.New(model.ConfigKey{Kind: kind.Address, Name: "Kubernetes//Pod/default/app"}),
			false,
			false,
			sets.New[model.ConfigKey](),
		},
		{
			"address config for workload-subscribed sidecar", workloadClient,
			sets.New(model.ConfigKey{Kind: kind.Address, Name: "Kubernetes//Pod/default/app"}),
			false,
			true,
			sets.New(model.ConfigKey{Kind: kind.Address, Name: "Kubernetes//Pod/default/app"}),
		},
		{
			"address config for gateway", gateway,
			sets.New(model.ConfigKey{Kind: kind.Address, Name: "Kubernetes//Pod/default/app"}),
			false,
			false,
			sets.New[model.ConfigKey](),
		},
		{
			"empty configsUpdated for sidecar",
			sidecar,
			nil,
			false,
			false,
			nil,
		},
		{
			"forced push with empty configsUpdated for sidecar",
			sidecar,
			nil,
			true,
			true,
			nil,
		},
	}

	for k, name := range sidecarScopeKindNames {
		cases = append(cases, Case{ // valid name
			name:        fmt.Sprintf("%s config for sidecar", k.String()),
			proxy:       sidecar,
			configs:     sets.New(model.ConfigKey{Kind: k, Name: name, Namespace: nsName}),
			want:        true,
			wantConfigs: sets.New(model.ConfigKey{Kind: k, Name: name, Namespace: nsName}),
		}, Case{ // invalid name
			name:        fmt.Sprintf("%s unmatched config for sidecar", k.String()),
			proxy:       sidecar,
			configs:     sets.New(model.ConfigKey{Kind: k, Name: name + invalidNameSuffix, Namespace: nsName}),
			want:        false,
			wantConfigs: sets.New[model.ConfigKey](),
		})
	}

	sidecarNamespaceScopeTypes := []kind.Kind{
		kind.EnvoyFilter, kind.AuthorizationPolicy, kind.RequestAuthentication, kind.WasmPlugin, kind.TrafficExtension,
	}
	for _, k := range sidecarNamespaceScopeTypes {
		cases = append(
			cases,
			Case{
				name:        fmt.Sprintf("%s config for sidecar in same namespace", k.String()),
				proxy:       sidecar,
				configs:     sets.New(model.ConfigKey{Kind: k, Name: generalName, Namespace: nsName}),
				want:        true,
				wantConfigs: sets.New(model.ConfigKey{Kind: k, Name: generalName, Namespace: nsName}),
			},
			Case{
				name:        fmt.Sprintf("%s config for sidecar in different namespace", k.String()),
				proxy:       sidecar,
				configs:     sets.New(model.ConfigKey{Kind: k, Name: generalName, Namespace: "invalid-namespace"}),
				want:        false,
				wantConfigs: sets.New[model.ConfigKey](),
			},
			Case{
				name:        fmt.Sprintf("%s config in the root namespace", k.String()),
				proxy:       sidecar,
				configs:     sets.New(model.ConfigKey{Kind: k, Name: generalName, Namespace: nsRoot}),
				want:        true,
				wantConfigs: sets.New(model.ConfigKey{Kind: k, Name: generalName, Namespace: nsRoot}),
			},
		)
	}

	// tests for kind-affect-proxy.
	for _, nodeType := range []model.NodeType{model.Router, model.SidecarProxy} {
		proxy := gateway
		if nodeType == model.SidecarProxy {
			proxy = sidecar
		}
		for k := range UnAffectedConfigKinds[proxy.Type] {
			cases = append(cases, Case{
				name:        fmt.Sprintf("kind %s not affect %s", k.String(), nodeType),
				proxy:       proxy,
				configs:     sets.New(model.ConfigKey{Kind: k, Name: generalName + invalidNameSuffix, Namespace: nsName}),
				want:        false,
				wantConfigs: sets.New[model.ConfigKey](),
			})
		}
	}

	// test for gateway proxy dependencies.
	cg := core.NewConfigGenTest(t, core.TestOptions{
		Services: []*model.Service{
			{
				Hostname: svcName,
				Attributes: model.ServiceAttributes{
					ExportTo:  sets.New(visibility.Public),
					Namespace: nsName,
				},
			},
			{
				Hostname: privateSvcName,
				Attributes: model.ServiceAttributes{
					ExportTo:  sets.New(visibility.None),
					Namespace: nsName,
				},
			},
			{
				Hostname: "foo",
				Attributes: model.ServiceAttributes{
					ExportTo:  sets.New(visibility.Public),
					Namespace: nsName,
				},
			},
		},
	})
	gateway.SetSidecarScope(cg.PushContext())

	// service visibility updated
	cg = core.NewConfigGenTest(t, core.TestOptions{
		Services: []*model.Service{
			{
				Hostname: svcName,
				Attributes: model.ServiceAttributes{
					ExportTo:  sets.New(visibility.Public),
					Namespace: nsName,
				},
			},
			{
				Hostname: privateSvcName,
				Attributes: model.ServiceAttributes{
					ExportTo:  sets.New(visibility.None),
					Namespace: nsName,
				},
			},
			{
				Hostname: "foo",
				Attributes: model.ServiceAttributes{
					// service visibility changed from public to none
					ExportTo:  sets.New(visibility.None),
					Namespace: nsName,
				},
			},
		},
	})
	gateway.SetSidecarScope(cg.PushContext())

	cases = append(
		cases,
		Case{
			name:        "service with public visibility for gateway",
			proxy:       gateway,
			configs:     sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: svcName, Namespace: nsName}),
			want:        true,
			wantConfigs: sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: svcName, Namespace: nsName}),
		},
		Case{
			name:        "service with none visibility for gateway",
			proxy:       gateway,
			configs:     sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: privateSvcName, Namespace: nsName}),
			want:        false,
			wantConfigs: sets.New[model.ConfigKey](),
		},
		Case{
			name:        "service visibility changed from public to none",
			proxy:       gateway,
			configs:     sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: "foo", Namespace: nsName}),
			want:        true,
			wantConfigs: sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: "foo", Namespace: nsName}),
		},
	)

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			cg.PushContext().Mesh.RootNamespace = nsRoot
			newReq, got := DefaultProxyNeedsPush(tt.proxy, &model.PushRequest{ConfigsUpdated: tt.configs, Push: cg.PushContext(), Forced: tt.forced})
			if got != tt.want {
				t.Fatalf("Got needs push = %v, expected %v", got, tt.want)
			}
			if tt.wantConfigs == nil && newReq.ConfigsUpdated != nil {
				t.Fatalf("Got configs updated = %v, expected none", newReq.ConfigsUpdated)
			}
			if tt.wantConfigs != nil && !tt.wantConfigs.Equals(newReq.ConfigsUpdated) {
				t.Fatalf("Got configs updated = %v, expected %v", newReq.ConfigsUpdated, tt.wantConfigs)
			}
		})
	}

	// test for gateway proxy dependencies with PILOT_FILTER_GATEWAY_CLUSTER_CONFIG enabled.
	test.SetForTest(t, &features.FilterGatewayClusterConfig, true)
	test.SetForTest(t, &features.JwksFetchMode, jwt.Envoy)

	const (
		fooSvc       = "foo"
		extensionSvc = "extension"
		jwksSvc      = "jwks"
	)

	cg = core.NewConfigGenTest(t, core.TestOptions{
		Services: []*model.Service{
			{
				Hostname: fooSvc,
				Attributes: model.ServiceAttributes{
					ExportTo:  sets.New(visibility.Public),
					Namespace: nsName,
				},
			},
			{
				Hostname: svcName,
				Attributes: model.ServiceAttributes{
					ExportTo:  sets.New(visibility.Public),
					Namespace: nsName,
				},
			},
			{
				Hostname: extensionSvc,
				Attributes: model.ServiceAttributes{
					ExportTo:  sets.New(visibility.Public),
					Namespace: nsName,
				},
			},
			{
				Hostname: jwksSvc,
				Attributes: model.ServiceAttributes{
					ExportTo:  sets.New(visibility.Public),
					Namespace: nsName,
				},
			},
		},
		Configs: []config.Config{
			{
				Meta: config.Meta{
					GroupVersionKind: gvk.VirtualService,
					Name:             svcName,
					Namespace:        nsName,
				},
				Spec: &networking.VirtualService{
					Hosts:    []string{"*"},
					Gateways: []string{generalName},
					Http: []*networking.HTTPRoute{
						{
							Route: []*networking.HTTPRouteDestination{
								{
									Destination: &networking.Destination{
										Host: svcName,
									},
								},
							},
						},
					},
				},
			},
			{
				Meta: config.Meta{
					GroupVersionKind: gvk.RequestAuthentication,
					Name:             jwksSvc,
					Namespace:        nsName,
				},
				Spec: &security.RequestAuthentication{
					Selector: &v1beta1.WorkloadSelector{MatchLabels: gateway.Labels},
					JwtRules: []*security.JWTRule{{JwksUri: "https://" + jwksSvc}},
				},
			},
			{
				Meta: config.Meta{
					GroupVersionKind: gvk.RequestAuthentication,
					Name:             fooSvc,
					Namespace:        nsName,
				},
				Spec: &security.RequestAuthentication{
					// not matching the gateway
					Selector: &v1beta1.WorkloadSelector{MatchLabels: map[string]string{"foo": "bar"}},
					JwtRules: []*security.JWTRule{{JwksUri: "https://" + fooSvc}},
				},
			},
		},
		MeshConfig: &mesh.MeshConfig{
			ExtensionProviders: []*mesh.MeshConfig_ExtensionProvider{
				{
					Provider: &mesh.MeshConfig_ExtensionProvider_EnvoyExtAuthzHttp{
						EnvoyExtAuthzHttp: &mesh.MeshConfig_ExtensionProvider_EnvoyExternalAuthorizationHttpProvider{
							Service: extensionSvc,
						},
					},
				},
			},
		},
	})

	mergedGatewayNames := []string{nsName + "/" + generalName}
	gateway.MergedGateway = &model.MergedGateway{
		GatewayNames:    mergedGatewayNames,
		GatewayScopeKey: model.NewGatewayScopeKey(gateway.Type, gateway.ConfigNamespace, mergedGatewayNames),
	}
	gateway.SetSidecarScope(cg.PushContext())

	cases = []Case{
		{
			name:        "service without vs attached to gateway",
			proxy:       gateway,
			configs:     sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: fooSvc, Namespace: nsName}),
			want:        false,
			wantConfigs: sets.New[model.ConfigKey](),
		},
		{
			name:        "service with vs attached to gateway",
			proxy:       gateway,
			configs:     sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: svcName, Namespace: nsName}),
			want:        true,
			wantConfigs: sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: svcName, Namespace: nsName}),
		},
		{
			name:        "mesh config extensions",
			proxy:       gateway,
			configs:     sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: extensionSvc, Namespace: nsName}),
			want:        true,
			wantConfigs: sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: extensionSvc, Namespace: nsName}),
		},
		{
			name:        "jwks servers",
			proxy:       gateway,
			configs:     sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: jwksSvc, Namespace: nsName}),
			want:        true,
			wantConfigs: sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: jwksSvc, Namespace: nsName}),
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			newReq, got := DefaultProxyNeedsPush(tt.proxy, &model.PushRequest{ConfigsUpdated: tt.configs, Push: cg.PushContext()})
			if got != tt.want {
				t.Fatalf("Got needs push = %v, expected %v", got, tt.want)
			}
			if tt.wantConfigs == nil && newReq.ConfigsUpdated != nil {
				t.Fatalf("Got configs updated = %v, expected none", newReq.ConfigsUpdated)
			}
			if tt.wantConfigs != nil && !tt.wantConfigs.Equals(newReq.ConfigsUpdated) {
				t.Fatalf("Got configs updated = %v, expected %v", newReq.ConfigsUpdated, tt.wantConfigs)
			}
		})
	}

	gateway.MergedGateway.ContainsAutoPassthroughGateways = true
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			newReq, push := DefaultProxyNeedsPush(tt.proxy, &model.PushRequest{ConfigsUpdated: tt.configs, Push: cg.PushContext()})
			if !push {
				t.Fatalf("Got needs push = %v, expected %v", push, true)
			}
			if !tt.configs.Equals(newReq.ConfigsUpdated) {
				t.Fatalf("Got configs updated = %v, expected %v", newReq.ConfigsUpdated, tt.configs)
			}
		})
	}
}

// TestProxyNeedsPushServiceTargets verifies how updates for the proxy's own service
// (LocalService / ServiceTargets) and its previous local service (PrevLocalService) are
// filtered when those services are not part of the proxy's egress (sidecar) scope.
//
// ServiceEntry updates for the current ServiceTargets are always kept (pre-existing
// inbound behavior). Endpoints updates for the local/previous-local service, and any
// PrevLocalService update, are only kept when the proxy has self-discovery enabled — this
// is what keeps the zone-aware local_cluster in sync as the proxy's own endpoints change.
func TestProxyNeedsPushServiceTargets(t *testing.T) {
	const (
		ownSvc   = "own.ns1.svc.cluster.local"
		prevSvc  = "prev.ns1.svc.cluster.local"
		otherSvc = "other.ns1.svc.cluster.local"
		ns       = "ns1"
		otherNs  = "ns2"
		nsRoot   = "rootns"
	)

	cg := core.NewConfigGenTest(t, core.TestOptions{})
	cg.PushContext().Mesh.RootNamespace = nsRoot

	// A sidecar whose egress scope does NOT include its own service, so DependsOnConfig
	// alone would filter out ServiceEntry/Endpoints updates for it. Only the
	// ServiceTargets / LocalService / PrevLocalService handling in filterRelevantUpdates
	// re-adds them. LocalService mirrors ServiceTargets[0], as SetServiceTargets populates it.
	newSidecar := func(selfDiscovery bool) *model.Proxy {
		return &model.Proxy{
			Type:         model.SidecarProxy,
			IPAddresses:  []string{"127.0.0.1"},
			Metadata:     &model.NodeMetadata{EnableSelfDiscovery: model.StringBool(selfDiscovery)},
			SidecarScope: &model.SidecarScope{Name: "sc1", Namespace: ns},
			ServiceTargets: []model.ServiceTarget{
				{Service: &model.Service{
					Hostname:   ownSvc,
					Attributes: model.ServiceAttributes{Namespace: ns},
				}},
			},
			LocalService:     model.LocalServiceInfo{Name: ownSvc, Namespace: ns},
			PrevLocalService: model.LocalServiceInfo{Name: prevSvc, Namespace: ns},
		}
	}

	key := func(k kind.Kind, name, namespace string) model.ConfigKey {
		return model.ConfigKey{Kind: k, Name: name, Namespace: namespace}
	}

	cases := []struct {
		name          string
		selfDiscovery bool
		configs       sets.Set[model.ConfigKey]
		want          bool
		wantConfigs   sets.Set[model.ConfigKey]
	}{
		// ServiceEntry for the current ServiceTargets is kept regardless of self-discovery.
		{
			name:          "service entry for own service kept without self-discovery",
			selfDiscovery: false,
			configs:       sets.New(key(kind.ServiceEntry, ownSvc, ns)),
			want:          true,
			wantConfigs:   sets.New(key(kind.ServiceEntry, ownSvc, ns)),
		},
		// Endpoints for the own service are dropped without self-discovery (out of scope).
		{
			name:          "endpoints for own service filtered without self-discovery",
			selfDiscovery: false,
			configs:       sets.New(key(kind.Endpoints, ownSvc, ns)),
			want:          false,
			wantConfigs:   sets.New[model.ConfigKey](),
		},
		// PrevLocalService is only relevant to self-discovery, so it is dropped otherwise.
		{
			name:          "previous local service filtered without self-discovery",
			selfDiscovery: false,
			configs:       sets.New(key(kind.ServiceEntry, prevSvc, ns), key(kind.Endpoints, prevSvc, ns)),
			want:          false,
			wantConfigs:   sets.New[model.ConfigKey](),
		},
		// With self-discovery, both ServiceEntry and Endpoints for the local service are kept.
		{
			name:          "endpoints for own service kept with self-discovery",
			selfDiscovery: true,
			configs:       sets.New(key(kind.Endpoints, ownSvc, ns)),
			want:          true,
			wantConfigs:   sets.New(key(kind.Endpoints, ownSvc, ns)),
		},
		{
			name:          "endpoints for previous local service kept with self-discovery",
			selfDiscovery: true,
			configs:       sets.New(key(kind.Endpoints, prevSvc, ns)),
			want:          true,
			wantConfigs:   sets.New(key(kind.Endpoints, prevSvc, ns)),
		},
		{
			name:          "service entry for previous local service kept with self-discovery",
			selfDiscovery: true,
			configs:       sets.New(key(kind.ServiceEntry, prevSvc, ns)),
			want:          true,
			wantConfigs:   sets.New(key(kind.ServiceEntry, prevSvc, ns)),
		},
		// Unrelated out-of-scope services are filtered even with self-discovery enabled.
		{
			name:          "endpoints for unrelated out-of-scope service filtered with self-discovery",
			selfDiscovery: true,
			configs:       sets.New(key(kind.Endpoints, otherSvc, ns)),
			want:          false,
			wantConfigs:   sets.New[model.ConfigKey](),
		},
		// Namespace must match: same name in a different namespace does not match the local service.
		{
			name:          "previous local service name but wrong namespace filtered with self-discovery",
			selfDiscovery: true,
			configs:       sets.New(key(kind.Endpoints, prevSvc, otherNs)),
			want:          false,
			wantConfigs:   sets.New[model.ConfigKey](),
		},
		{
			name:          "mixed: own-service endpoints kept, unrelated endpoints filtered with self-discovery",
			selfDiscovery: true,
			configs: sets.New(
				key(kind.Endpoints, ownSvc, ns),
				key(kind.Endpoints, otherSvc, ns),
			),
			want:        true,
			wantConfigs: sets.New(key(kind.Endpoints, ownSvc, ns)),
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			newReq, got := DefaultProxyNeedsPush(newSidecar(tt.selfDiscovery), &model.PushRequest{ConfigsUpdated: tt.configs, Push: cg.PushContext()})
			if got != tt.want {
				t.Fatalf("Got needs push = %v, expected %v", got, tt.want)
			}
			if !tt.wantConfigs.Equals(newReq.ConfigsUpdated) {
				t.Fatalf("Got configs updated = %v, expected %v", newReq.ConfigsUpdated, tt.wantConfigs)
			}
		})
	}
}

func TestCanSendPartialFullPushesIgnoresSkippedConfigs(t *testing.T) {
	endpoint := model.ConfigKey{Kind: kind.Endpoints, Name: "service.example"}
	for skippedKind := range skippedEdsConfigs {
		if skippedKind == kind.Address {
			continue
		}
		t.Run(skippedKind.String(), func(t *testing.T) {
			assert.Equal(t, canSendPartialFullPushes(&model.PushRequest{
				ConfigsUpdated: sets.New(
					endpoint,
					model.ConfigKey{Kind: skippedKind, Name: "unrelated"},
				),
			}, &model.Proxy{Type: model.SidecarProxy}), true)
		})
	}
}

func TestCanSendPartialFullPushesConservativeFallbacks(t *testing.T) {
	endpoint := model.ConfigKey{Kind: kind.Endpoints, Name: "service.example"}
	tests := []struct {
		name string
		req  *model.PushRequest
	}{
		{
			name: "Address",
			req: &model.PushRequest{ConfigsUpdated: sets.New(
				endpoint,
				model.ConfigKey{Kind: kind.Address, Name: "address"},
			)},
		},
		{
			name: "unclassified kind",
			req: &model.PushRequest{ConfigsUpdated: sets.New(
				endpoint,
				model.ConfigKey{Kind: kind.Kind(255), Name: "unknown"},
			)},
		},
		{
			name: "root PeerAuthentication",
			req: &model.PushRequest{
				ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.PeerAuthentication, Name: "default", Namespace: "istio-system"}),
				Push:           &model.PushContext{Mesh: &mesh.MeshConfig{RootNamespace: "istio-system"}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, canSendPartialFullPushes(tt.req, &model.Proxy{Type: model.SidecarProxy}), false)
		})
	}
}

func TestCheckConnectionIdentity(t *testing.T) {
	cases := []struct {
		name      string
		identity  []string
		sa        string
		namespace string
		success   bool
	}{
		{
			name:      "single match",
			identity:  []string{spiffe.Identity{TrustDomain: "cluster.local", Namespace: "namespace", ServiceAccount: "serviceaccount"}.String()},
			sa:        "serviceaccount",
			namespace: "namespace",
			success:   true,
		},
		{
			name: "second match",
			identity: []string{
				spiffe.Identity{TrustDomain: "cluster.local", Namespace: "bad", ServiceAccount: "serviceaccount"}.String(),
				spiffe.Identity{TrustDomain: "cluster.local", Namespace: "namespace", ServiceAccount: "serviceaccount"}.String(),
			},
			sa:        "serviceaccount",
			namespace: "namespace",
			success:   true,
		},
		{
			name: "no match namespace",
			identity: []string{
				spiffe.Identity{TrustDomain: "cluster.local", Namespace: "bad", ServiceAccount: "serviceaccount"}.String(),
			},
			sa:        "serviceaccount",
			namespace: "namespace",
			success:   false,
		},
		{
			name: "no match service account",
			identity: []string{
				spiffe.Identity{TrustDomain: "cluster.local", Namespace: "namespace", ServiceAccount: "bad"}.String(),
			},
			sa:        "serviceaccount",
			namespace: "namespace",
			success:   false,
		},
		{
			name: "empty identity namespace without proxy namespace",
			identity: []string{
				spiffe.Identity{TrustDomain: "cluster.local", Namespace: "", ServiceAccount: "serviceaccount"}.String(),
			},
			sa:      "serviceaccount",
			success: false,
		},
		{
			name: "empty identity namespace skipped for later match",
			identity: []string{
				spiffe.Identity{TrustDomain: "cluster.local", Namespace: "", ServiceAccount: "serviceaccount"}.String(),
				spiffe.Identity{TrustDomain: "cluster.local", Namespace: "namespace", ServiceAccount: "serviceaccount"}.String(),
			},
			sa:      "serviceaccount",
			success: true,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			proxy := &model.Proxy{ConfigNamespace: tt.namespace, Metadata: &model.NodeMetadata{ServiceAccount: tt.sa}}
			if _, err := checkConnectionIdentity(proxy, tt.identity); (err == nil) != tt.success {
				t.Fatalf("expected success=%v, got err=%v", tt.success, err)
			}
		})
	}
}

func TestWaypointNeedsPush(t *testing.T) {
	const (
		waypointHost = "waypoint.default.svc.cluster.local"
		waypointVIP  = "3.0.0.0"
	)
	waypoint := &model.Proxy{
		Type:            model.Waypoint,
		ConfigNamespace: "default",
		Metadata:        &model.NodeMetadata{ClusterID: "c1", Network: "net1"},
		ServiceTargets: []model.ServiceTarget{{
			Service: &model.Service{
				Hostname:    waypointHost,
				ClusterVIPs: model.AddressMap{Addresses: map[cluster.ID][]string{"c1": {waypointVIP}}},
			},
		}},
	}
	eastwest := &model.Proxy{
		Type:            model.Waypoint,
		ConfigNamespace: "default",
		Metadata:        &model.NodeMetadata{ClusterID: "c1", Network: "net1"},
		Labels: map[string]string{
			label.GatewayManaged.Name: constants.ManagedGatewayEastWestControllerLabel,
		},
	}

	addressUpdate := func(refs ...model.WaypointReference) *model.PushRequest {
		return &model.PushRequest{
			ConfigsUpdated:   sets.New(model.ConfigKey{Kind: kind.Address, Name: "Kubernetes//Pod/default/app"}),
			WaypointsUpdated: sets.New(refs...),
		}
	}

	cases := []struct {
		name  string
		proxy *model.Proxy
		req   *model.PushRequest
		want  bool
	}{
		{
			name:  "no address updates",
			proxy: waypoint,
			req:   &model.PushRequest{ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: "svc1.com", Namespace: "default"})},
			want:  false,
		},
		{
			// Ordinary pod churn: addresses changed but none of them attached to a waypoint
			name:  "address update without waypoint references",
			proxy: waypoint,
			req:   addressUpdate(),
			want:  false,
		},
		{
			name:  "address update attached to this waypoint by hostname",
			proxy: waypoint,
			req:   addressUpdate(model.WaypointReference{Namespace: "default", Hostname: waypointHost}),
			want:  true,
		},
		{
			name:  "address update attached to another waypoint",
			proxy: waypoint,
			req:   addressUpdate(model.WaypointReference{Namespace: "other", Hostname: "waypoint.other.svc.cluster.local"}),
			want:  false,
		},
		{
			name:  "address update attached to this waypoint by address",
			proxy: waypoint,
			req:   addressUpdate(model.WaypointReference{Network: "net1", Address: waypointVIP}),
			want:  true,
		},
		{
			name:  "address update attached to the same address on another network",
			proxy: waypoint,
			req:   addressUpdate(model.WaypointReference{Network: "net2", Address: waypointVIP}),
			want:  false,
		},
		{
			// East-west gateways serve global services rather than attached ones, so they
			// cannot be scoped by attachment
			name:  "east-west gateway",
			proxy: eastwest,
			req:   addressUpdate(),
			want:  true,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, waypointNeedsPush(tt.req, tt.proxy), tt.want)
		})
	}

	t.Run("scoping disabled", func(t *testing.T) {
		test.SetForTest(t, &features.ScopedAddressPushes, false)
		assert.Equal(t, waypointNeedsPush(addressUpdate(), waypoint), true)
	})
}

// A Sidecar can import a hostname from different namespaces on different egress listeners. Only one service per
// hostname is kept for CDS, but listeners and the name table still use the others, so updates to them must push.
func TestShadowedServiceNeedsPush(t *testing.T) {
	cg := core.NewConfigGenTest(t, core.TestOptions{ConfigString: `
apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: se
  namespace: a
spec:
  hosts: [h.com]
  addresses: [240.0.0.1]
  ports: [{number: 8080, name: http, protocol: HTTP}]
  resolution: STATIC
  endpoints: [{address: 1.1.1.1}]
---
apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: se
  namespace: b
spec:
  hosts: [h.com]
  addresses: [240.0.0.2]
  ports: [{number: 9090, name: http, protocol: HTTP}]
  resolution: STATIC
  endpoints: [{address: 2.2.2.2}]
---
apiVersion: networking.istio.io/v1
kind: Sidecar
metadata:
  name: sidecar
  namespace: default
spec:
  egress:
  - port: {number: 8080, protocol: HTTP, name: http}
    hosts: [a/h.com]
  - port: {number: 9090, protocol: HTTP, name: http}
    hosts: [b/h.com]
`})
	nt := cg.ConfigGen.BuildNameTable(cg.SetupProxy(nil), cg.PushContext())
	assert.Equal(t, nt.Table["h.com"].GetIps(), []string{"240.0.0.1", "240.0.0.2"})

	for _, nds := range []bool{false, true} {
		proxy := cg.SetupProxy(&model.Proxy{WatchedResources: map[string]*model.WatchedResource{}})
		if nds {
			proxy.NewWatchedResource(v3.NameTableType, nil)
		}
		for _, tt := range []struct {
			key  model.ConfigKey
			want bool
		}{
			{model.ConfigKey{Kind: kind.ServiceEntry, Name: "h.com", Namespace: "a"}, true},
			{model.ConfigKey{Kind: kind.ServiceEntry, Name: "h.com", Namespace: "b"}, true},
			// Only NDS uses DNSName.
			{model.ConfigKey{Kind: kind.DNSName, Name: "h.com", Namespace: "b"}, nds},
			// EDS only uses the merged service, from namespace a.
			{model.ConfigKey{Kind: kind.Endpoints, Name: "h.com", Namespace: "b"}, false},
			{model.ConfigKey{Kind: kind.ServiceEntry, Name: "h.com", Namespace: "unrelated"}, false},
			{model.ConfigKey{Kind: kind.DNSName, Name: "h.com", Namespace: "unrelated"}, false},
		} {
			_, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{
				Push: cg.PushContext(), ConfigsUpdated: sets.New(tt.key),
			})
			assert.Equal(t, needsPush, tt.want, fmt.Sprintf("nds=%v %v", nds, tt.key))
		}
	}
}

// Gateway routes use the service in the VirtualService's namespace, so they depend on same-hostname services that
// are shadowed by the merged one even without an NDS watch.
func TestShadowedServiceNeedsPushGatewayRoute(t *testing.T) {
	setup := func(bPort int) (*core.ConfigGenTest, *model.Proxy) {
		cg := core.NewConfigGenTest(t, core.TestOptions{ConfigString: fmt.Sprintf(`
apiVersion: networking.istio.io/v1
kind: Gateway
metadata:
  name: gw
  namespace: gw
spec:
  selector: {istio: ingressgateway}
  servers: [{port: {number: 80, name: http, protocol: HTTP}, hosts: ["*/*"]}]
---
apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: vs
  namespace: b
spec:
  hosts: [vs.com]
  gateways: [gw/gw]
  http: [{route: [{destination: {host: h.com}}]}]
---
apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: se
  namespace: a
spec:
  hosts: [h.com]
  ports: [{number: 8080, name: http, protocol: HTTP}, {number: 9090, name: http2, protocol: HTTP}]
  resolution: DNS
---
apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: se
  namespace: b
spec:
  hosts: [h.com]
  ports: [{number: %d, name: http, protocol: HTTP}]
  resolution: DNS
`, bPort)})
		proxy := cg.SetupProxy(&model.Proxy{
			Type:             model.Router,
			ConfigNamespace:  "gw",
			Labels:           map[string]string{"istio": "ingressgateway"},
			Metadata:         &model.NodeMetadata{Labels: map[string]string{"istio": "ingressgateway"}},
			WatchedResources: map[string]*model.WatchedResource{},
		})
		assert.Equal(t, proxy.SidecarScope.GetService("h.com").Attributes.Namespace, "a")
		return cg, proxy
	}
	routeCluster := func(cg *core.ConfigGenTest, proxy *model.Proxy) string {
		for _, rc := range cg.Routes(proxy) {
			for _, vh := range rc.GetVirtualHosts() {
				for _, r := range vh.GetRoutes() {
					if c := r.GetRoute().GetCluster(); c != "" {
						return c
					}
				}
			}
		}
		return ""
	}

	for port, want := range map[int]string{8080: "outbound|8080||h.com", 9090: "outbound|9090||h.com"} {
		cg, proxy := setup(port)
		assert.Equal(t, routeCluster(cg, proxy), want)
		_, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{
			Push: cg.PushContext(), ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: "h.com", Namespace: "b"}),
		})
		assert.Equal(t, needsPush, true)
	}
}

// A gateway name table uses every service exported to its namespace. DNSName updates only push gateways with an
// NDS watch.
func TestShadowedServiceNeedsPushGatewayNameTable(t *testing.T) {
	cg := core.NewConfigGenTest(t, core.TestOptions{ConfigString: `
apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: se
  namespace: a
spec:
  hosts: [h.com]
  addresses: [240.0.0.1]
  ports: [{number: 8080, name: http, protocol: HTTP}]
  resolution: STATIC
  endpoints: [{address: 1.1.1.1}]
---
apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: se
  namespace: b
spec:
  hosts: [h.com]
  addresses: [240.0.0.2]
  ports: [{number: 8080, name: http, protocol: HTTP}]
  resolution: STATIC
  endpoints: [{address: 2.2.2.2}]
`})
	for _, nds := range []bool{false, true} {
		proxy := cg.SetupProxy(&model.Proxy{Type: model.Router, WatchedResources: map[string]*model.WatchedResource{}})
		if nds {
			proxy.NewWatchedResource(v3.NameTableType, nil)
		}
		for _, tt := range []struct {
			key  model.ConfigKey
			want bool
		}{
			{model.ConfigKey{Kind: kind.ServiceEntry, Name: "h.com", Namespace: "a"}, true},
			{model.ConfigKey{Kind: kind.ServiceEntry, Name: "h.com", Namespace: "b"}, true},
			{model.ConfigKey{Kind: kind.DNSName, Name: "h.com", Namespace: "a"}, nds},
			{model.ConfigKey{Kind: kind.DNSName, Name: "h.com", Namespace: "b"}, nds},
			{model.ConfigKey{Kind: kind.ServiceEntry, Name: "h.com", Namespace: "unrelated"}, false},
		} {
			_, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{
				Push: cg.PushContext(), ConfigsUpdated: sets.New(tt.key),
			})
			assert.Equal(t, needsPush, tt.want, fmt.Sprintf("nds=%v %v", nds, tt.key))
		}
	}
}

// A ServiceEntry key without a gateway cluster, e.g. behind a wildcard route, is requeued as DNSName for NDS only.
func TestGatewayFilteredNameTableNeedsPush(t *testing.T) {
	test.SetForTest(t, &features.FilterGatewayClusterConfig, true)
	cg := core.NewConfigGenTest(t, core.TestOptions{ConfigString: `
apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: se
  namespace: a
spec:
  hosts: [backend.com]
  addresses: [240.0.0.1]
  ports: [{number: 80, name: http, protocol: HTTP}]
  resolution: STATIC
  endpoints: [{address: 1.1.1.1}]
---
apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: se
  namespace: private
spec:
  hosts: [private.com]
  exportTo: ["."]
  addresses: [240.0.0.2]
  ports: [{number: 80, name: http, protocol: HTTP}]
  resolution: STATIC
  endpoints: [{address: 2.2.2.2}]
`})
	backend := model.ConfigKey{Kind: kind.ServiceEntry, Name: "backend.com", Namespace: "a"}
	vs := model.ConfigKey{Kind: kind.VirtualService, Name: "vs", Namespace: "unrelated"}
	for _, tt := range []struct {
		name    string
		nds     bool
		updates sets.Set[model.ConfigKey]
		want    sets.Set[model.ConfigKey]
	}{
		{"service", true, sets.New(backend), sets.New(model.ConfigKey{Kind: kind.DNSName, Name: "backend.com", Namespace: "a"})},
		{"service and virtual service", true, sets.New(backend, vs), sets.New(model.ConfigKey{Kind: kind.DNSName, Name: "backend.com", Namespace: "a"})},
		{"no nds", false, sets.New(backend), nil},
		{"not visible", true, sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: "private.com", Namespace: "private"}), nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proxy := cg.SetupProxy(&model.Proxy{Type: model.Router, WatchedResources: map[string]*model.WatchedResource{}})
			if tt.nds {
				proxy.NewWatchedResource(v3.NameTableType, nil)
			}
			req, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{Push: cg.PushContext(), ConfigsUpdated: tt.updates})
			assert.Equal(t, needsPush, tt.want != nil)
			if tt.want != nil {
				assert.Equal(t, req.ConfigsUpdated, tt.want)
			}
		})
	}
}

// A ServiceEntry or DNSName key that matches neither scope is requeued as DNSName, which only NDS pushes, for a
// hostname the proxy has a Delta NDS resource for. Neither scope has renamed.com, as when its delete lands a push after
// the add of the new host.
func TestStaleNameTableNeedsPush(t *testing.T) {
	cg := core.NewConfigGenTest(t, core.TestOptions{ConfigString: `
apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: se
  namespace: a
spec:
  hosts: [h.com]
  addresses: [240.0.0.1]
  ports: [{number: 80, name: http, protocol: HTTP}]
  resolution: STATIC
  endpoints: [{address: 1.1.1.1}]
`})
	for _, sent := range []bool{false, true} {
		proxy := cg.SetupProxy(&model.Proxy{WatchedResources: map[string]*model.WatchedResource{}})
		proxy.PrevSidecarScope = proxy.SidecarScope
		var names []string
		if sent {
			names = []string{"h.com", "renamed.com"}
		}
		proxy.NewWatchedResource(v3.NameTableType, names)
		for _, tt := range []struct {
			key   model.ConfigKey
			stale bool
		}{
			// The old host of a renamed ServiceEntry, no longer in either scope.
			{model.ConfigKey{Kind: kind.ServiceEntry, Name: "renamed.com", Namespace: "a"}, true},
			{model.ConfigKey{Kind: kind.DNSName, Name: "renamed.com", Namespace: "a"}, true},
			// The removed address of a hostname shared across namespaces.
			{model.ConfigKey{Kind: kind.ServiceEntry, Name: "h.com", Namespace: "b"}, true},
			// Routine endpoint churn is not affected.
			{model.ConfigKey{Kind: kind.Endpoints, Name: "h.com", Namespace: "b"}, false},
			{model.ConfigKey{Kind: kind.ServiceEntry, Name: "unknown.com", Namespace: "a"}, false},
			// Other kinds are not keyed by hostname.
			{model.ConfigKey{Kind: kind.DestinationRule, Name: "renamed.com", Namespace: "a"}, false},
		} {
			msg := fmt.Sprintf("sent=%v %v", sent, tt.key)
			req, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{
				Push: cg.PushContext(), ConfigsUpdated: sets.New(tt.key),
			})
			assert.Equal(t, needsPush, sent && tt.stale, msg)
			if needsPush {
				want := model.ConfigKey{Kind: kind.DNSName, Name: tt.key.Name, Namespace: tt.key.Namespace}
				assert.Equal(t, req.ConfigsUpdated, sets.New(want), msg)
			}
		}
		// A key the scope depends on is kept, so every xDS type is pushed.
		inScope := model.ConfigKey{Kind: kind.ServiceEntry, Name: "h.com", Namespace: "a"}
		req, _ := DefaultProxyNeedsPush(proxy, &model.PushRequest{Push: cg.PushContext(), ConfigsUpdated: sets.New(inScope)})
		assert.Equal(t, req.ConfigsUpdated, sets.New(inScope), fmt.Sprintf("sent=%v", sent))
	}
}

type attachedServicesIndex struct {
	model.NoopAmbientIndexes
	attached []*model.ServiceInfo
}

func (a attachedServicesIndex) ServicesForWaypoint(model.WaypointKey) []*model.ServiceInfo {
	return a.attached
}

func TestWaypointSkipsPushForUnrelatedService(t *testing.T) {
	svc := func(name string) *model.Service {
		return &model.Service{
			Hostname:   host.Name(name + ".backend.svc.cluster.local"),
			Attributes: model.ServiceAttributes{Name: name, Namespace: "backend", ExportTo: sets.New(visibility.Public)},
		}
	}
	attached, unrelated, waypointSvc := svc("attached"), svc("unrelated"), svc("waypoint")
	cg := core.NewConfigGenTest(t, core.TestOptions{Services: []*model.Service{attached, unrelated, waypointSvc}})
	env := cg.Env()
	env.AmbientIndexes = attachedServicesIndex{attached: []*model.ServiceInfo{{
		Service: &workloadapi.Service{Namespace: "backend", Hostname: attached.Hostname.String()},
	}}}
	push := model.NewPushContext()
	push.InitContext(env, nil, nil)

	proxy := &model.Proxy{
		Type:             model.Waypoint,
		ConfigNamespace:  "backend",
		Metadata:         &model.NodeMetadata{},
		ServiceTargets:   []model.ServiceTarget{{Service: waypointSvc}},
		WatchedResources: map[string]*model.WatchedResource{},
	}
	proxy.SetSidecarScope(push)

	serviceKey := func(s *model.Service) model.ConfigKey {
		return model.ConfigKey{Kind: kind.ServiceEntry, Name: s.Hostname.String(), Namespace: "backend"}
	}
	_, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{Push: push, ConfigsUpdated: sets.New(serviceKey(unrelated))})
	assert.Equal(t, needsPush, false)
	_, needsPush = DefaultProxyNeedsPush(proxy, &model.PushRequest{Push: push, ConfigsUpdated: sets.New(serviceKey(attached))})
	assert.Equal(t, needsPush, true)

	for name, req := range map[string]*model.PushRequest{
		"own service": {ConfigsUpdated: sets.New(serviceKey(waypointSvc))},
		"other kind": {ConfigsUpdated: sets.New(
			serviceKey(unrelated), model.ConfigKey{Kind: kind.AuthorizationPolicy, Name: "p", Namespace: "other"},
		)},
		"no config keys": {},
	} {
		req.Push = push
		_, needsPush := DefaultProxyNeedsPush(proxy, req)
		assert.Equal(t, needsPush, true, name)
	}
	// Address updates keep the push only for waypoints that watch workloads.
	addrReq := &model.PushRequest{Push: push, ConfigsUpdated: sets.New(serviceKey(unrelated)), AddressesUpdated: sets.New("addr")}
	_, needsPush = DefaultProxyNeedsPush(proxy, addrReq)
	assert.Equal(t, needsPush, false)
	proxy.NewWatchedResource(v3.WorkloadType, nil)
	_, needsPush = DefaultProxyNeedsPush(proxy, addrReq)
	assert.Equal(t, needsPush, true)
	proxy.DeleteWatchedResource(v3.WorkloadType)

	// Irrelevant keys are dropped from the request so per-type generators do not push for them.
	filtered, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{
		Push: push, ConfigsUpdated: sets.New(serviceKey(unrelated), serviceKey(attached)),
	})
	assert.Equal(t, needsPush, true)
	assert.Equal(t, filtered.ConfigsUpdated, sets.New(serviceKey(attached)))

	// A real Service add also carries an Address key; only the waypoints it is attached to need the push.
	test.SetForTest(t, &features.ScopedAddressPushes, true)
	addressKey := model.ConfigKey{Kind: kind.Address, Name: "Kubernetes//Service/backend/unrelated"}
	for name, tt := range map[string]struct {
		waypoints sets.Set[model.WaypointReference]
		want      bool
	}{
		"attached elsewhere": {sets.New(model.WaypointReference{Namespace: "other", Hostname: "waypoint.other.svc.cluster.local"}), false},
		"unattached":         {nil, false},
		"attached here":      {sets.New(model.WaypointReference{Namespace: "backend", Hostname: waypointSvc.Hostname.String()}), true},
	} {
		_, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{
			Push: push, ConfigsUpdated: sets.New(serviceKey(unrelated), addressKey), WaypointsUpdated: tt.waypoints,
		})
		assert.Equal(t, needsPush, tt.want, name)
	}
	endpoints := model.ConfigKey{Kind: kind.Endpoints, Name: unrelated.Hostname.String(), Namespace: "backend"}
	_, needsPush = DefaultProxyNeedsPush(proxy, &model.PushRequest{Push: push, ConfigsUpdated: sets.New(endpoints)})
	assert.Equal(t, needsPush, false)

	// The filter can be turned off to push every update.
	test.SetForTest(t, &features.FilterWaypointConfig, false)
	_, needsPush = DefaultProxyNeedsPush(proxy, &model.PushRequest{Push: push, ConfigsUpdated: sets.New(serviceKey(unrelated))})
	assert.Equal(t, needsPush, true)
	test.SetForTest(t, &features.FilterWaypointConfig, true)

	// A service attached from another namespace is outside the scope but its endpoints still matter.
	remote := model.ConfigKey{Kind: kind.Endpoints, Name: "remote.other.svc.cluster.local", Namespace: "other"}
	_, needsPush = DefaultProxyNeedsPush(proxy, &model.PushRequest{Push: push, ConfigsUpdated: sets.New(remote)})
	assert.Equal(t, needsPush, false)
	env.AmbientIndexes = attachedServicesIndex{attached: []*model.ServiceInfo{
		{Service: &workloadapi.Service{Namespace: "backend", Hostname: attached.Hostname.String()}},
		{Service: &workloadapi.Service{Namespace: "other", Hostname: "remote.other.svc.cluster.local"}},
	}}
	remotePush := model.NewPushContext()
	remotePush.InitContext(env, nil, nil)
	proxy.SetSidecarScope(remotePush)
	_, needsPush = DefaultProxyNeedsPush(proxy, &model.PushRequest{Push: remotePush, ConfigsUpdated: sets.New(remote)})
	assert.Equal(t, needsPush, true)
}

func TestWaypointScopeFollowsAttachment(t *testing.T) {
	svc := func(name string) *model.Service {
		return &model.Service{
			Hostname:   host.Name(name + ".backend.svc.cluster.local"),
			Attributes: model.ServiceAttributes{Name: name, Namespace: "backend", ExportTo: sets.New(visibility.Public)},
		}
	}
	first, second, waypointSvc := svc("first"), svc("second"), svc("waypoint")
	cg := core.NewConfigGenTest(t, core.TestOptions{Services: []*model.Service{first, second, waypointSvc}})
	env := cg.Env()
	info := func(s *model.Service) *model.ServiceInfo {
		return &model.ServiceInfo{Service: &workloadapi.Service{Namespace: "backend", Hostname: s.Hostname.String()}}
	}
	newPush := func(attached ...*model.ServiceInfo) *model.PushContext {
		env.AmbientIndexes = attachedServicesIndex{attached: attached}
		push := model.NewPushContext()
		push.InitContext(env, nil, nil)
		return push
	}
	proxy := &model.Proxy{
		Type:            model.Waypoint,
		ConfigNamespace: "backend",
		Metadata:        &model.NodeMetadata{},
		XdsNode:         &envoycore.Node{},
		ServiceTargets:  []model.ServiceTarget{{Service: waypointSvc}},
	}
	server := &DiscoveryServer{Env: env}
	push := newPush(info(first))
	proxy.LastPushContext = push
	proxy.SetSidecarScope(push)
	assert.Equal(t, proxy.SidecarScope.GetService(second.Hostname) == nil, true)

	// Attaching a service, for example through a namespace label, only produces an Address update.
	push = newPush(info(first), info(second))
	server.computeProxyState(proxy, &model.PushRequest{
		Push:             push,
		ConfigsUpdated:   sets.New(model.ConfigKey{Kind: kind.Address, Name: "Kubernetes//Service/backend/second"}),
		WaypointsUpdated: sets.New(model.WaypointReference{Namespace: "backend", Hostname: waypointSvc.Hostname.String()}),
	})
	assert.Equal(t, proxy.SidecarScope.GetService(second.Hostname) != nil, true)

	// Detaching it records the waypoint it left, and the scope drops it again.
	push = newPush(info(first))
	server.computeProxyState(proxy, &model.PushRequest{
		Push:             push,
		ConfigsUpdated:   sets.New(model.ConfigKey{Kind: kind.Address, Name: "Kubernetes//Service/backend/second"}),
		WaypointsUpdated: sets.New(model.WaypointReference{Namespace: "backend", Hostname: waypointSvc.Hostname.String()}),
	})
	assert.Equal(t, proxy.SidecarScope.GetService(second.Hostname) == nil, true)
	assert.Equal(t, proxy.SidecarScope.GetService(first.Hostname) != nil, true)
}

func TestComputeProxyStateSidecarScopedReset(t *testing.T) {
	sc := func(ns, name string, hosts ...string) config.Config {
		return config.Config{
			Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Namespace: ns, Name: name},
			Spec: &networking.Sidecar{Egress: []*networking.IstioEgressListener{{Hosts: hosts}}},
		}
	}

	rootNS := "istio-system"
	cg := core.NewConfigGenTest(t, core.TestOptions{
		Configs: []config.Config{
			sc(rootNS, "root-default", "./*"),
			sc("ns-a", "sc-a", "./*"),
		},
	})
	server := &DiscoveryServer{Env: cg.Env()}
	push1 := cg.PushContext()

	newProxy := func(typ model.NodeType, ns string) *model.Proxy {
		p := &model.Proxy{
			Type:            typ,
			ConfigNamespace: ns,
			Metadata:        &model.NodeMetadata{},
			XdsNode:         &envoycore.Node{},
			LastPushContext: push1,
		}
		server.computeProxyState(p, nil)
		return p
	}

	sidecarA := newProxy(model.SidecarProxy, "ns-a")
	sidecarB := newProxy(model.SidecarProxy, "ns-b")
	sidecarRoot := newProxy(model.SidecarProxy, rootNS)
	router := newProxy(model.Router, "ns-a")
	waypoint := newProxy(model.Waypoint, "ns-a")

	oldA, oldB, oldRoot := sidecarA.SidecarScope, sidecarB.SidecarScope, sidecarRoot.SidecarScope
	oldRouter, oldWaypoint := router.SidecarScope, waypoint.SidecarScope

	// Deleting ns-a/sc-a resets only SidecarProxy in ns-a; other namespaces, routers, and waypoints keep their scopes.
	assert.NoError(t, cg.Env().ConfigStore.Delete(gvk.Sidecar, "sc-a", "ns-a", nil))
	deleteA := model.ConfigKey{Kind: kind.Sidecar, Namespace: "ns-a", Name: "sc-a"}
	push2 := model.NewPushContext()
	push2.InitContext(cg.Env(), push1, &model.PushRequest{ConfigsUpdated: sets.New(deleteA)})
	reqA := &model.PushRequest{Push: push2, ConfigsUpdated: sets.New(deleteA)}

	for _, p := range []*model.Proxy{sidecarA, sidecarB, sidecarRoot, router, waypoint} {
		server.computeProxyState(p, reqA)
	}
	assert.Equal(t, sidecarA.SidecarScope != oldA, true)
	assert.Equal(t, sidecarA.PrevSidecarScope == oldA, true)
	assert.Equal(t, sidecarA.SidecarScope.Name, "root-default")
	_, needsPushA := DefaultProxyNeedsPush(sidecarA, reqA)
	assert.Equal(t, needsPushA, true)

	assert.Equal(t, sidecarB.SidecarScope == oldB, true)
	assert.Equal(t, sidecarB.PrevSidecarScope == nil, true)
	assert.Equal(t, sidecarRoot.SidecarScope == oldRoot, true)
	assert.Equal(t, router.SidecarScope == oldRouter, true)
	assert.Equal(t, router.PrevSidecarScope == nil, true)
	assert.Equal(t, waypoint.SidecarScope == oldWaypoint, true)
	assert.Equal(t, waypoint.PrevSidecarScope == nil, true)

	// A selector-bearing Sidecar in rootNS resets only proxies in rootNS, not other namespaces.
	rootSelected := config.Config{
		Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Namespace: rootNS, Name: "root-selected"},
		Spec: &networking.Sidecar{
			WorkloadSelector: &networking.WorkloadSelector{Labels: map[string]string{"app": "foo"}},
			Egress:           []*networking.IstioEgressListener{{Hosts: []string{"./*"}}},
		},
	}
	_, err := cg.Env().ConfigStore.Create(rootSelected)
	assert.NoError(t, err)
	selKey := model.ConfigKey{Kind: kind.Sidecar, Namespace: rootNS, Name: "root-selected"}
	pushSel := model.NewPushContext()
	pushSel.InitContext(cg.Env(), push2, &model.PushRequest{ConfigsUpdated: sets.New(selKey)})
	reqSel := &model.PushRequest{Push: pushSel, ConfigsUpdated: sets.New(selKey)}

	server.computeProxyState(sidecarB, reqSel)
	server.computeProxyState(sidecarRoot, reqSel)
	assert.Equal(t, sidecarB.SidecarScope == oldB, true)
	assert.Equal(t, sidecarB.PrevSidecarScope == nil, true)
	assert.Equal(t, sidecarRoot.PrevSidecarScope == oldRoot, true)

	// Deleting root-default resets SidecarProxy in ns-b (not Router) and triggers push via PrevSidecarScope.
	assert.NoError(t, cg.Env().ConfigStore.Delete(gvk.Sidecar, "root-default", rootNS, nil))
	deleteRoot := model.ConfigKey{Kind: kind.Sidecar, Namespace: rootNS, Name: "root-default"}
	push3 := model.NewPushContext()
	push3.InitContext(cg.Env(), pushSel, &model.PushRequest{ConfigsUpdated: sets.New(deleteRoot)})
	reqRoot := &model.PushRequest{Push: push3, ConfigsUpdated: sets.New(deleteRoot)}

	server.computeProxyState(sidecarB, reqRoot)
	server.computeProxyState(router, reqRoot)
	assert.Equal(t, sidecarB.SidecarScope != oldB, true)
	assert.Equal(t, sidecarB.PrevSidecarScope == oldB, true)
	_, needsPushB := DefaultProxyNeedsPush(sidecarB, reqRoot)
	assert.Equal(t, needsPushB, true)
	assert.Equal(t, router.SidecarScope == oldRouter, true)
}

func TestWaypointAndEastWestGatewaySkipSidecarUpdates(t *testing.T) {
	cg := core.NewConfigGenTest(t, core.TestOptions{})
	push := cg.PushContext()

	waypoint := &model.Proxy{
		Type:            model.Waypoint,
		ConfigNamespace: "default",
		Metadata:        &model.NodeMetadata{},
	}
	waypoint.SetSidecarScope(push)

	eastWest := &model.Proxy{
		Type:            model.Waypoint,
		ConfigNamespace: "istio-system",
		Metadata:        &model.NodeMetadata{},
		Labels: map[string]string{
			label.GatewayManaged.Name: constants.ManagedGatewayEastWestControllerLabel,
		},
	}
	eastWest.SetSidecarScope(push)

	sidecarKey := model.ConfigKey{Kind: kind.Sidecar, Name: "sc", Namespace: "default"}
	vsKey := model.ConfigKey{Kind: kind.AuthorizationPolicy, Name: "ap", Namespace: "default"}

	for _, tc := range []struct {
		name       string
		proxy      *model.Proxy
		filterFlag bool
	}{
		{name: "waypoint/filter-on", proxy: waypoint, filterFlag: true},
		{name: "waypoint/filter-off", proxy: waypoint, filterFlag: false},
		{name: "east-west-gateway", proxy: eastWest, filterFlag: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			test.SetForTest(t, &features.FilterWaypointConfig, tc.filterFlag)

			_, needsPush := DefaultProxyNeedsPush(tc.proxy, &model.PushRequest{
				Push:           push,
				ConfigsUpdated: sets.New(sidecarKey),
			})
			assert.Equal(t, needsPush, false)

			filtered, needsPush := DefaultProxyNeedsPush(tc.proxy, &model.PushRequest{
				Push:           push,
				ConfigsUpdated: sets.New(sidecarKey, vsKey),
			})
			assert.Equal(t, needsPush, true)
			assert.Equal(t, filtered.ConfigsUpdated, sets.New(vsKey))

			_, needsPush = DefaultProxyNeedsPush(tc.proxy, &model.PushRequest{
				Push:           push,
				ConfigsUpdated: sets.New(sidecarKey),
				Forced:         true,
			})
			assert.Equal(t, needsPush, true)

			_, needsPush = DefaultProxyNeedsPush(tc.proxy, &model.PushRequest{
				Push: push,
			})
			assert.Equal(t, needsPush, true)
		})
	}
}

// A root default Sidecar deletion picked up by an unrelated push must still reset scopes built from it.
func TestComputeProxyStateRootSidecarDeletedAfterUnrelatedPush(t *testing.T) {
	root := config.Config{
		Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Namespace: "istio-system", Name: "root-default"},
		Spec: &networking.Sidecar{Egress: []*networking.IstioEgressListener{{Hosts: []string{"./*"}}}},
	}
	cg := core.NewConfigGenTest(t, core.TestOptions{Configs: []config.Config{root}})
	server := &DiscoveryServer{Env: cg.Env()}
	push0 := cg.PushContext()
	p := &model.Proxy{
		Type: model.SidecarProxy, ConfigNamespace: "ns-b", Metadata: &model.NodeMetadata{},
		XdsNode: &envoycore.Node{}, LastPushContext: push0,
	}
	server.computeProxyState(p, nil)
	assert.Equal(t, p.SidecarScope.Name, "root-default")

	// Delete is visible in the store, but an unrelated EnvoyFilter push rebuilds the index first.
	assert.NoError(t, cg.Env().ConfigStore.Delete(gvk.Sidecar, "root-default", "istio-system", nil))
	ef := model.ConfigKey{Kind: kind.EnvoyFilter, Namespace: "ns-x", Name: "ef"}
	push1 := model.NewPushContext()
	push1.InitContext(cg.Env(), push0, &model.PushRequest{ConfigsUpdated: sets.New(ef)})
	server.computeProxyState(p, &model.PushRequest{Push: push1, ConfigsUpdated: sets.New(ef)})

	// Now the delete event is processed.
	del := model.ConfigKey{Kind: kind.Sidecar, Namespace: "istio-system", Name: "root-default"}
	push2 := model.NewPushContext()
	push2.InitContext(cg.Env(), push1, &model.PushRequest{ConfigsUpdated: sets.New(del)})
	server.computeProxyState(p, &model.PushRequest{Push: push2, ConfigsUpdated: sets.New(del)})

	assert.Equal(t, p.SidecarScope.Name, "default-sidecar")
}

// Former consumers of a root default Sidecar are pushed when it stops applying to them, but not on later edits.
func TestComputeProxyStateFormerRootSidecarConsumers(t *testing.T) {
	root := func(selector string) config.Config {
		spec := &networking.Sidecar{Egress: []*networking.IstioEgressListener{{Hosts: []string{"./*"}}}}
		if selector != "" {
			spec.WorkloadSelector = &networking.WorkloadSelector{Labels: map[string]string{"app": selector}}
		}
		return config.Config{Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Namespace: "istio-system", Name: "root"}, Spec: spec}
	}
	cg := core.NewConfigGenTest(t, core.TestOptions{Configs: []config.Config{root("")}})
	server := &DiscoveryServer{Env: cg.Env()}
	p := &model.Proxy{
		Type: model.SidecarProxy, ConfigNamespace: "ns-b", Metadata: &model.NodeMetadata{},
		XdsNode: &envoycore.Node{}, LastPushContext: cg.PushContext(),
	}
	server.computeProxyState(p, nil)
	assert.Equal(t, p.SidecarScope.Name, "root")

	key := model.ConfigKey{Kind: kind.Sidecar, Namespace: "istio-system", Name: "root"}
	for _, tc := range []struct {
		selector  string
		needsPush bool
	}{
		{selector: "foo", needsPush: true},
		{selector: "bar", needsPush: false},
	} {
		_, err := cg.Env().ConfigStore.Update(root(tc.selector))
		assert.NoError(t, err)
		push := model.NewPushContext()
		push.InitContext(cg.Env(), p.LastPushContext, &model.PushRequest{ConfigsUpdated: sets.New(key)})
		req := &model.PushRequest{Push: push, ConfigsUpdated: sets.New(key)}
		server.computeProxyState(p, req)
		_, needsPush := DefaultProxyNeedsPush(p, req)
		assert.Equal(t, needsPush, tc.needsPush)
		assert.Equal(t, p.SidecarScope.Name, "default-sidecar")
	}
}

func TestScopeSidecarUpdatesDisabled(t *testing.T) {
	test.SetForTest(t, &features.ScopeSidecarUpdates, false)
	sc := func(ns, name string) config.Config {
		return config.Config{
			Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Namespace: ns, Name: name},
			Spec: &networking.Sidecar{Egress: []*networking.IstioEgressListener{{Hosts: []string{"./*"}}}},
		}
	}
	cg := core.NewConfigGenTest(t, core.TestOptions{Configs: []config.Config{sc("ns-a", "sc-a"), sc("ns-b", "sc-b")}})
	server := &DiscoveryServer{Env: cg.Env()}
	push1 := cg.PushContext()
	p := &model.Proxy{
		Type: model.SidecarProxy, ConfigNamespace: "ns-b", Metadata: &model.NodeMetadata{},
		XdsNode: &envoycore.Node{}, LastPushContext: push1,
	}
	server.computeProxyState(p, nil)
	old := p.SidecarScope

	// A Sidecar change in another namespace rebuilds every scope and resets every sidecar proxy.
	key := model.ConfigKey{Kind: kind.Sidecar, Namespace: "ns-a", Name: "sc-a"}
	assert.NoError(t, cg.Env().ConfigStore.Delete(gvk.Sidecar, "sc-a", "ns-a", nil))
	push2 := model.NewPushContext()
	push2.InitContext(cg.Env(), push1, &model.PushRequest{ConfigsUpdated: sets.New(key)})
	server.computeProxyState(p, &model.PushRequest{Push: push2, ConfigsUpdated: sets.New(key)})
	assert.Equal(t, p.SidecarScope != old, true)
	assert.Equal(t, p.PrevSidecarScope == old, true)
	assert.Equal(t, p.SidecarScope.Name, "sc-b")
}

func TestWaypointSkipsPushForUnrelatedDestinationRuleAndVirtualService(t *testing.T) {
	svc := func(name string) *model.Service {
		return &model.Service{
			Hostname:   host.Name(name + ".backend.svc.cluster.local"),
			Attributes: model.ServiceAttributes{Name: name, Namespace: "backend", ExportTo: sets.New(visibility.Public)},
		}
	}
	attached, unrelated, waypointSvc := svc("attached"), svc("unrelated"), svc("waypoint")
	rules := func(name string) string {
		return fmt.Sprintf(`
apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata:
  name: dr-%[1]s
  namespace: backend
spec:
  host: %[1]s.backend.svc.cluster.local
  subsets:
  - name: v1
    labels:
      version: v1
---
apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: vs-%[1]s
  namespace: backend
spec:
  hosts: [%[1]s.backend.svc.cluster.local]
  http:
  - route:
    - destination:
        host: %[1]s.backend.svc.cluster.local
---
`, name)
	}
	cg := core.NewConfigGenTest(t, core.TestOptions{
		Services:     []*model.Service{attached, unrelated, waypointSvc},
		ConfigString: rules("attached") + rules("unrelated"),
	})
	env := cg.Env()
	env.AmbientIndexes = attachedServicesIndex{attached: []*model.ServiceInfo{{
		Service: &workloadapi.Service{Namespace: "backend", Hostname: attached.Hostname.String()},
	}}}
	push := model.NewPushContext()
	push.InitContext(env, nil, nil)

	proxy := &model.Proxy{
		Type:             model.Waypoint,
		ConfigNamespace:  "backend",
		Metadata:         &model.NodeMetadata{},
		ServiceTargets:   []model.ServiceTarget{{Service: waypointSvc}},
		WatchedResources: map[string]*model.WatchedResource{},
	}
	proxy.SetSidecarScope(push)

	key := func(k kind.Kind, name string) model.ConfigKey {
		return model.ConfigKey{Kind: k, Name: name, Namespace: "backend"}
	}
	for _, k := range []kind.Kind{kind.DestinationRule, kind.VirtualService} {
		prefix := map[kind.Kind]string{kind.DestinationRule: "dr-", kind.VirtualService: "vs-"}[k]
		_, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{
			Push: push, ConfigsUpdated: sets.New(key(k, prefix+"unrelated")),
		})
		assert.Equal(t, needsPush, false, k.String()+" unrelated")
		_, needsPush = DefaultProxyNeedsPush(proxy, &model.PushRequest{
			Push: push, ConfigsUpdated: sets.New(key(k, prefix+"attached")),
		})
		assert.Equal(t, needsPush, true, k.String()+" attached")
	}

	filtered, needsPush := DefaultProxyNeedsPush(proxy, &model.PushRequest{
		Push: push, ConfigsUpdated: sets.New(key(kind.DestinationRule, "dr-unrelated"), key(kind.VirtualService, "vs-attached")),
	})
	assert.Equal(t, needsPush, true)
	assert.Equal(t, filtered.ConfigsUpdated, sets.New(key(kind.VirtualService, "vs-attached")))

	// The scope is only rebuilt for rules of the waypoint's services.
	ds := &DiscoveryServer{Env: env}
	for _, k := range []kind.Kind{kind.DestinationRule, kind.VirtualService} {
		prefix := map[kind.Kind]string{kind.DestinationRule: "dr-", kind.VirtualService: "vs-"}[k]
		for name, tt := range map[string]struct {
			key     model.ConfigKey
			rebuilt bool
		}{
			"unrelated": {key(k, prefix+"unrelated"), false},
			"attached":  {key(k, prefix+"attached"), true},
			"deleted":   {key(k, prefix+"deleted"), true},
		} {
			next := model.NewPushContext()
			next.InitContext(env, nil, nil)
			before := proxy.SidecarScope
			ds.computeProxyState(proxy, &model.PushRequest{Push: next, ConfigsUpdated: sets.New(tt.key)})
			assert.Equal(t, proxy.SidecarScope != before, tt.rebuilt, k.String()+" "+name)
		}
	}

	test.SetForTest(t, &features.FilterWaypointConfig, false)
	_, needsPush = DefaultProxyNeedsPush(proxy, &model.PushRequest{
		Push: push, ConfigsUpdated: sets.New(key(kind.DestinationRule, "dr-unrelated")),
	})
	assert.Equal(t, needsPush, true)
	next := model.NewPushContext()
	next.InitContext(env, nil, nil)
	before := proxy.SidecarScope
	ds.computeProxyState(proxy, &model.PushRequest{Push: next, ConfigsUpdated: sets.New(key(kind.DestinationRule, "dr-unrelated"))})
	assert.Equal(t, proxy.SidecarScope != before, true)
}
