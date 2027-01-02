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

package core

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	route "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	rbachttp "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/rbac/v3"
	statefulsession "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/stateful_session/v3"
	hcm "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	cookiev3 "github.com/envoyproxy/go-control-plane/envoy/extensions/http/stateful_session/cookie/v3"
	headerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/http/stateful_session/header/v3"
	httpv3 "github.com/envoyproxy/go-control-plane/envoy/type/http/v3"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
	"k8s.io/apimachinery/pkg/types"

	meshapi "istio.io/api/mesh/v1alpha1"
	networking "istio.io/api/networking/v1alpha3"
	security "istio.io/api/security/v1beta1"
	selectorpb "istio.io/api/type/v1beta1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/networking/core/route/retry"
	"istio.io/istio/pilot/pkg/networking/telemetry"
	"istio.io/istio/pilot/pkg/networking/util"
	authzbuilder "istio.io/istio/pilot/pkg/security/authz/builder"
	"istio.io/istio/pilot/pkg/serviceregistry/provider"
	"istio.io/istio/pilot/pkg/util/protoconv"
	"istio.io/istio/pilot/test/xdstest"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/mesh"
	"istio.io/istio/pkg/config/protocol"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/config/visibility"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/sets"
)

func TestGenerateVirtualHostDomains(t *testing.T) {
	cases := []struct {
		name            string
		service         *model.Service
		port            int
		node            *model.Proxy
		want            []string
		enableDualStack bool
	}{
		{
			name: "same domain",
			service: &model.Service{
				Hostname:     "foo.local.campus.net",
				MeshExternal: false,
			},
			port: 80,
			node: &model.Proxy{
				DNSDomain: "local.campus.net",
			},
			want: []string{
				"foo.local.campus.net",
				"foo.local.campus.net.",
				"foo",
			},
		},
		{
			name: "different domains with some shared dns",
			service: &model.Service{
				Hostname:     "foo.local.campus.net",
				MeshExternal: false,
			},
			port: 80,
			node: &model.Proxy{
				DNSDomain: "remote.campus.net",
			},
			want: []string{
				"foo.local.campus.net",
				"foo.local.campus.net.",
				"foo.local",
				"foo.local.campus",
			},
		},
		{
			name: "different domains with no shared dns",
			service: &model.Service{
				Hostname:     "foo.local.campus.net",
				MeshExternal: false,
			},
			port: 80,
			node: &model.Proxy{
				DNSDomain: "example.com",
			},
			want: []string{
				"foo.local.campus.net",
				"foo.local.campus.net.",
			},
		},
		{
			name: "k8s service with default domain",
			service: &model.Service{
				Hostname:     "echo.default.svc.cluster.local",
				MeshExternal: false,
			},
			port: 8123,
			node: &model.Proxy{
				DNSDomain: "default.svc.cluster.local",
			},
			want: []string{
				"echo.default.svc.cluster.local",
				"echo.default.svc.cluster.local.",
				"echo",
				"echo.default.svc",
				"echo.default",
			},
		},
		{
			name: "non-k8s service",
			service: &model.Service{
				Hostname:     "foo.default.svc.bar.baz",
				MeshExternal: false,
			},
			port: 8123,
			node: &model.Proxy{
				DNSDomain: "default.svc.cluster.local",
			},
			want: []string{
				"foo.default.svc.bar.baz",
				"foo.default.svc.bar.baz.",
			},
		},
		{
			name: "k8s service with default domain and different namespace",
			service: &model.Service{
				Hostname:     "echo.default.svc.cluster.local",
				MeshExternal: false,
			},
			port: 8123,
			node: &model.Proxy{
				DNSDomain: "mesh.svc.cluster.local",
			},
			want: []string{
				"echo.default.svc.cluster.local",
				"echo.default.svc.cluster.local.",
				"echo.default",
				"echo.default.svc",
			},
		},
		{
			name: "k8s service with custom domain 2",
			service: &model.Service{
				Hostname:     "google.local",
				MeshExternal: false,
			},
			port: 8123,
			node: &model.Proxy{
				DNSDomain: "foo.svc.custom.k8s.local",
			},
			want: []string{
				"google.local",
				"google.local.",
			},
		},
		{
			name: "ipv4 domain",
			service: &model.Service{
				Hostname:     "1.2.3.4",
				MeshExternal: false,
			},
			port: 8123,
			node: &model.Proxy{
				DNSDomain: "example.com",
			},
			want: []string{"1.2.3.4"},
		},
		{
			name: "ipv6 domain",
			service: &model.Service{
				Hostname:     "2406:3003:2064:35b8:864:a648:4b96:e37d",
				MeshExternal: false,
			},
			port: 8123,
			node: &model.Proxy{
				DNSDomain: "example.com",
			},
			want: []string{"[2406:3003:2064:35b8:864:a648:4b96:e37d]"},
		},
		{
			name: "back subset of cluster domain in address",
			service: &model.Service{
				Hostname:     "aaa.example.local",
				MeshExternal: true,
			},
			port: 7777,
			node: &model.Proxy{
				DNSDomain: "tests.svc.cluster.local",
			},
			want: []string{
				"aaa.example.local",
				"aaa.example.local.",
			},
		},
		{
			name: "front subset of cluster domain in address",
			service: &model.Service{
				Hostname:     "aaa.example.my",
				MeshExternal: true,
			},
			port: 7777,
			node: &model.Proxy{
				DNSDomain: "tests.svc.my.long.domain.suffix",
			},
			want: []string{
				"aaa.example.my",
				"aaa.example.my.",
			},
		},
		{
			name: "large subset of cluster domain in address",
			service: &model.Service{
				Hostname:     "aaa.example.my.long",
				MeshExternal: true,
			},
			port: 7777,
			node: &model.Proxy{
				DNSDomain: "tests.svc.my.long.domain.suffix",
			},
			want: []string{
				"aaa.example.my.long",
				"aaa.example.my.long.",
			},
		},
		{
			name: "no overlap of cluster domain in address",
			service: &model.Service{
				Hostname:     "aaa.example.com",
				MeshExternal: true,
			},
			port: 7777,
			node: &model.Proxy{
				DNSDomain: "tests.svc.cluster.local",
			},
			want: []string{
				"aaa.example.com",
				"aaa.example.com.",
			},
		},
		{
			name: "wildcard",
			service: &model.Service{
				Hostname:     "headless.default.svc.cluster.local",
				MeshExternal: true,
				Resolution:   model.Passthrough,
				Attributes:   model.ServiceAttributes{ServiceRegistry: provider.Kubernetes},
			},
			port: 7777,
			node: &model.Proxy{
				DNSDomain: "default.svc.cluster.local",
			},
			want: []string{
				"headless.default.svc.cluster.local",
				"headless.default.svc.cluster.local.",
				"headless",
				"headless.default.svc",
				"headless.default",
				"*.headless.default.svc.cluster.local",
				"*.headless.default.svc.cluster.local.",
				"*.headless",
				"*.headless.default.svc",
				"*.headless.default",
			},
		},
		{
			name: "dual stack k8s service with default domain",
			service: &model.Service{
				Hostname:       "echo.default.svc.cluster.local",
				MeshExternal:   false,
				DefaultAddress: "1.2.3.4",
				ClusterVIPs: model.AddressMap{
					Addresses: map[cluster.ID][]string{
						"cluster-1": {"1.2.3.4", "2406:3003:2064:35b8:864:a648:4b96:e37d"},
						"cluster-2": {"4.3.2.1"}, // ensure other clusters aren't being populated in domains slice
					},
				},
			},
			port: 8123,
			node: &model.Proxy{
				DNSDomain: "default.svc.cluster.local",
				Metadata: &model.NodeMetadata{
					ClusterID: "cluster-1",
				},
			},
			want: []string{
				"echo.default.svc.cluster.local",
				"echo.default.svc.cluster.local.",
				"echo",
				"echo.default.svc",
				"echo.default",
				"1.2.3.4",
				// "[2406:3003:2064:35b8:864:a648:4b96:e37d]", not included because the proxy does not support ipv6
			},
			enableDualStack: true,
		},
		{
			name: "service entry with multiple VIPs, IPv4 only",
			service: &model.Service{
				Hostname:       "echo.default.svc.cluster.local",
				MeshExternal:   false,
				DefaultAddress: "1.2.3.4",
				ClusterVIPs: model.AddressMap{
					Addresses: map[cluster.ID][]string{
						"cluster-1": {"1.2.3.4", "1.2.3.5", "2406:3003:2064:35b8:864:a648:4b96:e37d"},
						"cluster-2": {"4.3.2.1"}, // ensure other clusters aren't being populated in domains slice
					},
				},
			},
			port: 8123,
			node: &model.Proxy{
				DNSDomain: "default.svc.cluster.local",
				Metadata: &model.NodeMetadata{
					ClusterID: "cluster-1",
				},
				IPAddresses: []string{"1.1.1.1"},
			},
			want: []string{
				"echo.default.svc.cluster.local",
				"echo.default.svc.cluster.local.",
				"echo",
				"echo.default.svc",
				"echo.default",
				"1.2.3.4",
				"1.2.3.5",
			},
		},
		{
			name: "service entry with multiple VIPs, IPv6 only",
			service: &model.Service{
				Hostname:       "echo.default.svc.cluster.local",
				MeshExternal:   false,
				DefaultAddress: "1.2.3.4",
				ClusterVIPs: model.AddressMap{
					Addresses: map[cluster.ID][]string{
						"cluster-1": {"1.2.3.4", "1.2.3.5", "2001:2::f0f0:239", "2001:2::f0f0:240"},
						"cluster-2": {"4.3.2.1"}, // ensure other clusters aren't being populated in domains slice
					},
				},
			},
			port: 8123,
			node: &model.Proxy{
				DNSDomain: "default.svc.cluster.local",
				Metadata: &model.NodeMetadata{
					ClusterID: "cluster-1",
				},
				IPAddresses: []string{"2406:3003:2064:35b8:864:a648:4b96:e37d"},
			},
			want: []string{
				"echo.default.svc.cluster.local",
				"echo.default.svc.cluster.local.",
				"echo",
				"echo.default.svc",
				"echo.default",
				"[2001:2::f0f0:239]",
				"[2001:2::f0f0:240]",
			},
		},
		{
			name: "alias",
			service: &model.Service{
				Hostname:     "foo.local.campus.net",
				MeshExternal: false,
				Attributes:   model.ServiceAttributes{Aliases: []model.NamespacedHostname{{Hostname: "alias.local.campus.net", Namespace: "ns"}}},
			},
			port: 80,
			node: &model.Proxy{
				DNSDomain: "local.campus.net",
			},
			want: []string{
				"foo.local.campus.net",
				"foo.local.campus.net.",
				"foo",
				"alias.local.campus.net",
				"alias.local.campus.net.",
				"alias",
			},
		},
	}

	testFn := func(t test.Failer, service *model.Service, port int, node *model.Proxy, want []string) {
		node.DiscoverIPMode()
		out, _ := generateVirtualHostDomains(service, port, port, node)
		assert.Equal(t, out, want)
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			test.SetForTest[bool](t, &features.EnableDualStack, c.enableDualStack)
			testFn(t, c.service, c.port, c.node, c.want)
		})
	}
}

func TestSidecarOutboundHTTPRouteConfigWithDuplicateHosts(t *testing.T) {
	virtualServiceSpec := &networking.VirtualService{
		Hosts:    []string{"test-duplicate-domains.default.svc.cluster.local", "test-duplicate-domains.default"},
		Gateways: []string{"mesh"},
		Http: []*networking.HTTPRoute{
			{
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							Host: "test-duplicate-domains.default",
						},
					},
				},
			},
		},
	}
	virtualServiceSpecDuplicate := &networking.VirtualService{
		Hosts:    []string{"Test-duplicate-domains.default.svc.cluster.local"},
		Gateways: []string{"mesh"},
		Http: []*networking.HTTPRoute{
			{
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							Host: "test-duplicate-domains.default",
						},
					},
				},
			},
		},
	}
	virtualServiceSpecDefault := &networking.VirtualService{
		Hosts:    []string{"test.default"},
		Gateways: []string{"mesh"},
		Http: []*networking.HTTPRoute{
			{
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							Host: "test.default",
						},
					},
				},
			},
		},
	}

	cases := []struct {
		name                string
		services            []*model.Service
		config              []config.Config
		expectedHosts       map[string][]string
		expectedDestination map[string]string
	}{
		{
			"more exact first",
			[]*model.Service{
				buildHTTPService("test.local", visibility.Public, "", "default", 80),
				buildHTTPService("test", visibility.Public, "", "default", 80),
			},
			nil,
			map[string][]string{
				"allow_any":     {"*"},
				"test.local:80": {"test.local", "test.local."},
				"test:80":       {"test", "test."},
			},
			map[string]string{
				"allow_any":     "PassthroughCluster",
				"test.local:80": "outbound|80||test.local",
				"test:80":       "outbound|80||test",
			},
		},
		{
			"more exact first with full cluster domain",
			[]*model.Service{
				buildHTTPService("test.default.svc.cluster.local", visibility.Public, "", "default", 80),
				buildHTTPService("test", visibility.Public, "", "default", 80),
			},
			nil,
			map[string][]string{
				"allow_any": {"*"},
				"test.default.svc.cluster.local:80": {
					"test.default.svc.cluster.local",
					"test.default.svc.cluster.local.",
					"test.default.svc",
					"test.default",
				},
				"test:80": {"test", "test."},
			},
			map[string]string{
				"allow_any":                         "PassthroughCluster",
				"test.default.svc.cluster.local:80": "outbound|80||test.default.svc.cluster.local",
				"test:80":                           "outbound|80||test",
			},
		},
		{
			"more exact second",
			[]*model.Service{
				buildHTTPService("test", visibility.Public, "", "default", 80),
				buildHTTPService("test.local", visibility.Public, "", "default", 80),
			},
			nil,
			map[string][]string{
				"allow_any":     {"*"},
				"test.local:80": {"test.local", "test.local."},
				"test:80":       {"test", "test."},
			},
			map[string]string{
				"allow_any":     "PassthroughCluster",
				"test.local:80": "outbound|80||test.local",
				"test:80":       "outbound|80||test",
			},
		},
		{
			"virtual service",
			[]*model.Service{
				buildHTTPService("test-duplicate-domains.default.svc.cluster.local", visibility.Public, "", "default", 80),
			},
			[]config.Config{{
				Meta: config.Meta{
					GroupVersionKind: gvk.VirtualService,
					Name:             "acme",
				},
				Spec: virtualServiceSpec,
			}},
			map[string][]string{
				"allow_any": {"*"},
				"test-duplicate-domains.default.svc.cluster.local:80": {
					"test-duplicate-domains.default.svc.cluster.local",
					"test-duplicate-domains.default.svc.cluster.local.",
					"test-duplicate-domains",
					"test-duplicate-domains.default.svc",
				},
				"test-duplicate-domains.default:80": {"test-duplicate-domains.default"},
			},
			map[string]string{
				"allow_any": "PassthroughCluster",
				// Virtual service destination takes precedence
				"test-duplicate-domains.default.svc.cluster.local:80": "outbound|80||test-duplicate-domains.default",
				"test-duplicate-domains.default:80":                   "outbound|80||test-duplicate-domains.default",
			},
		},
		{
			"virtual service duplicate case sensitive domains",
			[]*model.Service{
				buildHTTPService("test-duplicate-domains.default.svc.cluster.local", visibility.Public, "", "default", 80),
			},
			[]config.Config{
				{
					Meta: config.Meta{
						GroupVersionKind: gvk.VirtualService,
						Name:             "acme",
					},
					Spec: virtualServiceSpec,
				},
				{
					Meta: config.Meta{
						GroupVersionKind: gvk.VirtualService,
						Name:             "acme-duplicate",
					},
					Spec: virtualServiceSpecDuplicate,
				},
			},
			map[string][]string{
				"allow_any": {"*"},
				"test-duplicate-domains.default.svc.cluster.local:80": {
					"test-duplicate-domains.default.svc.cluster.local",
					"test-duplicate-domains.default.svc.cluster.local.",
					"test-duplicate-domains",
					"test-duplicate-domains.default.svc",
				},
				"test-duplicate-domains.default:80": {"test-duplicate-domains.default"},
			},
			map[string]string{
				"allow_any": "PassthroughCluster",
				// Virtual service destination takes precedence
				"test-duplicate-domains.default.svc.cluster.local:80": "outbound|80||test-duplicate-domains.default",
				"test-duplicate-domains.default:80":                   "outbound|80||test-duplicate-domains.default",
			},
		},
		{
			"virtual service conflict",
			[]*model.Service{
				buildHTTPService("test.default.svc.cluster.local", visibility.Public, "", "default", 80),
			},
			[]config.Config{{
				Meta: config.Meta{
					GroupVersionKind: gvk.VirtualService,
					Name:             "acme",
				},
				Spec: virtualServiceSpecDefault,
			}},
			map[string][]string{
				"allow_any": {"*"},
				"test.default.svc.cluster.local:80": {
					"test.default.svc.cluster.local",
					"test.default.svc.cluster.local.",
					"test",
					"test.default.svc",
				},
				"test.default:80": {"test.default"},
			},
			map[string]string{
				"allow_any": "PassthroughCluster",
				// From the service, go to the service
				"test.default.svc.cluster.local:80": "outbound|80||test.default.svc.cluster.local",
				"test.default:80":                   "outbound|80||test.default",
			},
		},
		{
			"multiple ports",
			[]*model.Service{
				buildHTTPService("test.local", visibility.Public, "", "default", 70, 80, 90),
			},
			nil,
			map[string][]string{
				"allow_any":     {"*"},
				"test.local:80": {"test.local", "test.local."},
			},
			map[string]string{
				"allow_any":     "PassthroughCluster",
				"test.local:80": "outbound|80||test.local",
			},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			// ensure services are ordered
			t0 := time.Now()
			for _, svc := range tt.services {
				svc.CreationTime = t0
				t0 = t0.Add(time.Minute)
			}
			cg := NewConfigGenTest(t, TestOptions{
				Services: tt.services,
				Configs:  tt.config,
			})

			vHostCache := make(map[int][]*route.VirtualHost)
			resource, _ := cg.ConfigGen.buildSidecarOutboundHTTPRouteConfig(
				cg.SetupProxy(nil), &model.PushRequest{Push: cg.PushContext()}, "80", vHostCache, nil, nil)
			routeCfg := &route.RouteConfiguration{}
			resource.Resource.UnmarshalTo(routeCfg)
			xdstest.ValidateRouteConfiguration(t, routeCfg)

			got := map[string][]string{}
			clusters := map[string]string{}
			for _, vh := range routeCfg.VirtualHosts {
				got[vh.Name] = vh.Domains
				clusters[vh.Name] = vh.GetRoutes()[0].GetRoute().GetCluster()
			}

			if !reflect.DeepEqual(tt.expectedHosts, got) {
				t.Fatalf("unexpected virtual hosts\n%v, wanted\n%v", got, tt.expectedHosts)
			}

			if !reflect.DeepEqual(tt.expectedDestination, clusters) {
				t.Fatalf("unexpected destinations\n%v, wanted\n%v", clusters, tt.expectedDestination)
			}
		})
	}
}

func TestSidecarStatefulsessionFilter(t *testing.T) {
	test.SetAtomicBoolForTest(t, features.EnablePersistentSessionFilter, true)
	virtualServiceSpec := &networking.VirtualService{
		Hosts:    []string{"test-service.default.svc.cluster.local", "test-service.svc.mesh.acme.net"},
		Gateways: []string{"mesh"},
		Http: []*networking.HTTPRoute{
			{
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							Host: "test-service.default.svc.cluster.local",
						},
					},
				},
			},
		},
	}

	// TODO(ramaraochavali): Add more test cases.
	cases := []struct {
		name                  string
		services              []*model.Service
		config                []config.Config
		expectStatefulSession *statefulsession.StatefulSessionPerRoute
	}{
		{
			"session filter with no labels on service",
			[]*model.Service{
				buildHTTPService("test-service.default.svc.cluster.local", visibility.Public, "", "default", 80),
			},
			[]config.Config{{
				Meta: config.Meta{
					GroupVersionKind: gvk.VirtualService,
					Name:             "acme",
				},
				Spec: virtualServiceSpec,
			}},
			nil,
		},
		{
			"session filter with header",
			[]*model.Service{
				buildHTTPServiceWithLabels("test-service.default.svc.cluster.local", visibility.Public, "", "default",
					map[string]string{"istio.io/persistent-session-header": "x-session-header"}, 80),
			},
			[]config.Config{{
				Meta: config.Meta{
					GroupVersionKind: gvk.VirtualService,
					Name:             "acme",
				},
				Spec: virtualServiceSpec,
			}},
			&statefulsession.StatefulSessionPerRoute{
				Override: &statefulsession.StatefulSessionPerRoute_StatefulSession{
					StatefulSession: &statefulsession.StatefulSession{
						SessionState: &core.TypedExtensionConfig{
							Name: "envoy.http.stateful_session.header",
							TypedConfig: protoconv.MessageToAny(&headerv3.HeaderBasedSessionState{
								Name: "x-session-header",
							}),
						},
					},
				},
			},
		},
		{
			"session filter with cookie",
			[]*model.Service{
				buildHTTPServiceWithLabels("test-service.default.svc.cluster.local", visibility.Public, "", "default",
					map[string]string{"istio.io/persistent-session": "x-session-id"}, 80),
			},
			[]config.Config{{
				Meta: config.Meta{
					GroupVersionKind: gvk.VirtualService,
					Name:             "acme",
				},
				Spec: virtualServiceSpec,
			}},
			&statefulsession.StatefulSessionPerRoute{
				Override: &statefulsession.StatefulSessionPerRoute_StatefulSession{
					StatefulSession: &statefulsession.StatefulSession{
						SessionState: &core.TypedExtensionConfig{
							Name: "envoy.http.stateful_session.cookie",
							TypedConfig: protoconv.MessageToAny(&cookiev3.CookieBasedSessionState{
								Cookie: &httpv3.Cookie{
									Name: "x-session-id",
									Path: "/",
								},
							}),
						},
					},
				},
			},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			// ensure services are ordered
			t0 := time.Now()
			for _, svc := range tt.services {
				svc.CreationTime = t0
				t0 = t0.Add(time.Minute)
			}
			cg := NewConfigGenTest(t, TestOptions{
				Services: tt.services,
				Configs:  tt.config,
			})

			vHostCache := make(map[int][]*route.VirtualHost)
			resource, _ := cg.ConfigGen.buildSidecarOutboundHTTPRouteConfig(
				cg.SetupProxy(nil), &model.PushRequest{Push: cg.PushContext()}, "80", vHostCache, nil, nil)
			routeCfg := &route.RouteConfiguration{}
			resource.Resource.UnmarshalTo(routeCfg)
			xdstest.ValidateRouteConfiguration(t, routeCfg)

			for _, vh := range routeCfg.VirtualHosts {
				if vh.Name == "allow_any" {
					continue
				}
				if len(vh.Routes) == 0 {
					t.Fatalf("expected routes to be found but not %s", vh.Name)
				}
				for _, r := range vh.Routes {
					if tt.expectStatefulSession == nil {
						if r.TypedPerFilterConfig != nil &&
							r.TypedPerFilterConfig["envoy.filters.http.stateful_session"] != nil {
							t.Fatalf("stateful session config is not expected but found for %s, %s", vh.Name, r.Name)
						}
					} else {
						if r.TypedPerFilterConfig == nil && r.TypedPerFilterConfig["envoy.filters.http.stateful_session"] == nil {
							t.Fatalf("expected stateful session config but not found for %s, %s", vh.Name, r.Name)
						}
						incomingStatefulSession := &statefulsession.StatefulSessionPerRoute{}
						r.TypedPerFilterConfig["envoy.filters.http.stateful_session"].UnmarshalTo(incomingStatefulSession)
						assert.Equal(t, incomingStatefulSession, tt.expectStatefulSession)
					}
				}
			}
		})
	}
}

func TestSidecarVirtualServiceDestinationServices(t *testing.T) {
	test.SetAtomicBoolForTest(t, features.EnablePersistentSessionFilter, true)
	labeled := func(svc *model.Service) *model.Service {
		svc.Attributes.Labels = map[string]string{"istio.io/persistent-session": "x-session-id"}
		return svc
	}
	destination := func(name string, port uint32) *networking.Destination {
		d := &networking.Destination{Host: name}
		if port != 0 {
			d.Port = &networking.PortSelector{Number: port}
		}
		return d
	}
	weighted := func(names ...string) *networking.HTTPRoute {
		r := &networking.HTTPRoute{}
		for _, name := range names {
			r.Route = append(r.Route, &networking.HTTPRouteDestination{Destination: destination(name, 0), Weight: 50})
		}
		return r
	}
	single := func(name string, port uint32) *networking.HTTPRoute {
		return &networking.HTTPRoute{Route: []*networking.HTTPRouteDestination{{Destination: destination(name, port)}}}
	}
	mirrored := single("front.com", 0)
	mirrored.Mirrors = []*networking.HTTPMirrorPolicy{{Destination: destination("back8080.com", 0)}}

	const onlyFront, everything = "default/front.com", "*/*"
	cases := []struct {
		name         string
		egressHost   string
		route        *networking.HTTPRoute
		wantClusters []string
		wantSession  bool
		// wantDependencies are the destinations tracked by the RDS cache in addition to the listener services
		wantDependencies []string
	}{
		{"imported", everything, single("back.com", 0), []string{"outbound|80||back.com"}, true, nil},
		{"only via virtual service", onlyFront, single("back.com", 0), []string{"outbound|80||back.com"}, true, []string{"back.com"}},
		{
			"imported, other port", everything, single("back8080.com", 8080),
			[]string{"outbound|8080||back8080.com"},
			true,
			[]string{"back8080.com"},
		},
		{
			"imported, other port inferred", everything, single("back8080.com", 0),
			[]string{"outbound|8080||back8080.com"},
			true,
			[]string{"back8080.com"},
		},
		{
			"only via virtual service, other port inferred", onlyFront, single("back8080.com", 0),
			[]string{"outbound|8080||back8080.com"},
			true,
			[]string{"back8080.com"},
		},
		{"unknown destination", onlyFront, single("unknown.com", 0), []string{"outbound|80||unknown.com"}, false, nil},
		{
			"weighted, labeled first", onlyFront, weighted("back.com", "front.com"),
			[]string{"outbound|80||back.com", "outbound|80||front.com"},
			true,
			[]string{"back.com"},
		},
		{
			"weighted, labeled last", onlyFront, weighted("front.com", "back.com"),
			[]string{"outbound|80||front.com", "outbound|80||back.com"},
			true,
			[]string{"back.com"},
		},
		{
			"mirror", onlyFront, mirrored,
			[]string{"outbound|80||front.com", "outbound|8080||back8080.com"},
			false,
			[]string{"back8080.com"},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			cg := NewConfigGenTest(t, TestOptions{
				Services: []*model.Service{
					buildHTTPService("front.com", visibility.Public, "", "default", 80),
					labeled(buildHTTPService("back.com", visibility.Public, "", "default", 80)),
					labeled(buildHTTPService("back8080.com", visibility.Public, "", "default", 8080)),
				},
				Configs: []config.Config{
					{
						Meta: config.Meta{GroupVersionKind: gvk.VirtualService, Name: "vs", Namespace: "default"},
						Spec: &networking.VirtualService{Hosts: []string{"front.com"}, Http: []*networking.HTTPRoute{tt.route}},
					},
					{
						Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Name: "sidecar", Namespace: "default"},
						Spec: &networking.Sidecar{Egress: []*networking.IstioEgressListener{{Hosts: []string{tt.egressHost}}}},
					},
				},
			})
			proxy := cg.SetupProxy(&model.Proxy{ConfigNamespace: "default"})
			vhosts, _, cache := BuildSidecarOutboundVirtualHosts(proxy, cg.PushContext(), "80", 80, nil, model.DisabledCache{})

			var names []string
			var got *route.Route
			for _, vh := range vhosts {
				names = append(names, vh.Name)
				if vh.Name == "front.com:80" {
					got = vh.Routes[0]
				}
			}
			// Destinations must not get their own virtual host unless the listener imports them.
			wantNames := []string{"front.com:80"}
			if tt.egressHost == everything {
				wantNames = append(wantNames, "back.com:80")
			}
			assert.Equal(t, sets.New(names...), sets.New(wantNames...))

			var clusters []string
			if c := got.GetRoute().GetCluster(); c != "" {
				clusters = append(clusters, c)
			}
			for _, c := range got.GetRoute().GetWeightedClusters().GetClusters() {
				clusters = append(clusters, c.Name)
			}
			for _, m := range got.GetRoute().GetRequestMirrorPolicies() {
				clusters = append(clusters, m.Cluster)
			}
			assert.Equal(t, clusters, tt.wantClusters)
			assert.Equal(t, got.TypedPerFilterConfig["envoy.filters.http.stateful_session"] != nil, tt.wantSession)

			var dependencies []string
			for _, svc := range cache.DestinationServices {
				dependencies = append(dependencies, string(svc.Hostname))
			}
			assert.Equal(t, dependencies, tt.wantDependencies)
		})
	}
}

func TestSidecarOutboundHTTPRouteConfig(t *testing.T) {
	services := []*model.Service{
		buildHTTPService("bookinfo.com", visibility.Public, wildcardIPv4, "default", 9999, 70),
		buildHTTPService("private.com", visibility.Private, wildcardIPv4, "default", 9999, 80),
		buildHTTPService("test.com", visibility.Public, "8.8.8.8", "not-default", 8080),
		buildHTTPService("test-private.com", visibility.Private, "9.9.9.9", "not-default", 80, 70),
		buildHTTPService("test-private-2.com", visibility.Private, "9.9.9.10", "not-default", 60),
		buildHTTPService("test-headless.com", visibility.Public, wildcardIPv4, "not-default", 8888),
		buildHTTPService("service-A.default.svc.cluster.local", visibility.Public, "", "default", 7777),
	}

	sidecarConfig := &config.Config{
		Meta: config.Meta{
			Name:             "foo",
			Namespace:        "not-default",
			GroupVersionKind: gvk.Sidecar,
		},
		Spec: &networking.Sidecar{
			Egress: []*networking.IstioEgressListener{
				{
					Port: &networking.SidecarPort{
						// A port that is not in any of the services
						Number:   9000,
						Protocol: "HTTP",
						Name:     "something",
					},
					Bind:  "1.1.1.1",
					Hosts: []string{"*/bookinfo.com"},
				},
				{
					Port: &networking.SidecarPort{
						// Unix domain socket listener
						Number:   0,
						Protocol: "HTTP",
						Name:     "something",
					},
					Bind:  "unix://foo/bar/baz",
					Hosts: []string{"*/bookinfo.com"},
				},
				{
					Port: &networking.SidecarPort{
						// Unix domain socket listener
						Number:   0,
						Protocol: "HTTP",
						Name:     "something",
					},
					Bind:  "unix://foo/bar/headless",
					Hosts: []string{"*/test-headless.com"},
				},
				{
					Port: &networking.SidecarPort{
						// A port that is in one of the services
						Number:   8080,
						Protocol: "HTTP",
						Name:     "foo",
					},
					Hosts: []string{"default/bookinfo.com", "not-default/test.com"},
				},
				{
					// Wildcard egress importing from all namespaces
					Hosts: []string{"*/*"},
				},
			},
		},
	}
	sidecarConfigWithWildcard := &config.Config{
		Meta: config.Meta{
			Name:             "foo",
			Namespace:        "not-default",
			GroupVersionKind: gvk.Sidecar,
		},
		Spec: &networking.Sidecar{
			Egress: []*networking.IstioEgressListener{
				{
					Port: &networking.SidecarPort{
						Number:   7443,
						Protocol: "HTTP",
						Name:     "something",
					},
					Hosts: []string{"*/*"},
				},
			},
		},
	}
	sidecarConfigWitHTTPProxy := &config.Config{
		Meta: config.Meta{
			Name:             "foo",
			Namespace:        "not-default",
			GroupVersionKind: gvk.Sidecar,
		},
		Spec: &networking.Sidecar{
			Egress: []*networking.IstioEgressListener{
				{
					Port: &networking.SidecarPort{
						Number:   7443,
						Protocol: "HTTP_PROXY",
						Name:     "something",
					},
					Hosts: []string{"*/*"},
				},
			},
		},
	}
	sidecarConfigWithRegistryOnly := &config.Config{
		Meta: config.Meta{
			Name:             "foo",
			Namespace:        "not-default",
			GroupVersionKind: gvk.Sidecar,
		},
		Spec: &networking.Sidecar{
			Egress: []*networking.IstioEgressListener{
				{
					Port: &networking.SidecarPort{
						// A port that is not in any of the services
						Number:   9000,
						Protocol: "HTTP",
						Name:     "something",
					},
					Bind:  "1.1.1.1",
					Hosts: []string{"*/bookinfo.com"},
				},
				{
					Port: &networking.SidecarPort{
						// Unix domain socket listener
						Number:   0,
						Protocol: "HTTP",
						Name:     "something",
					},
					Bind:  "unix://foo/bar/baz",
					Hosts: []string{"*/bookinfo.com"},
				},
				{
					Port: &networking.SidecarPort{
						Number:   0,
						Protocol: "HTTP",
						Name:     "something",
					},
					Bind:  "unix://foo/bar/headless",
					Hosts: []string{"*/test-headless.com"},
				},
				{
					Port: &networking.SidecarPort{
						Number:   18888,
						Protocol: "HTTP",
						Name:     "foo",
					},
					Hosts: []string{"*/test-headless.com"},
				},
				{
					// Wildcard egress importing from all namespaces
					Hosts: []string{"*/*"},
				},
			},
			OutboundTrafficPolicy: &networking.OutboundTrafficPolicy{
				Mode: networking.OutboundTrafficPolicy_REGISTRY_ONLY,
			},
		},
	}
	sidecarConfigWithAllowAny := &config.Config{
		Meta: config.Meta{
			Name:             "foo",
			Namespace:        "not-default",
			GroupVersionKind: gvk.Sidecar,
		},
		Spec: &networking.Sidecar{
			Egress: []*networking.IstioEgressListener{
				{
					Port: &networking.SidecarPort{
						// A port that is not in any of the services
						Number:   9000,
						Protocol: "HTTP",
						Name:     "something",
					},
					Bind:  "1.1.1.1",
					Hosts: []string{"*/bookinfo.com"},
				},
				{
					Port: &networking.SidecarPort{
						// Unix domain socket listener
						Number:   0,
						Protocol: "HTTP",
						Name:     "something",
					},
					Bind:  "unix://foo/bar/baz",
					Hosts: []string{"*/bookinfo.com"},
				},
				{
					Port: &networking.SidecarPort{
						// A port that is in one of the services
						Number:   8080,
						Protocol: "HTTP",
						Name:     "foo",
					},
					Hosts: []string{"default/bookinfo.com", "not-default/test.com"},
				},
				{
					// Wildcard egress importing from all namespaces
					Hosts: []string{"*/*"},
				},
			},
			OutboundTrafficPolicy: &networking.OutboundTrafficPolicy{
				Mode: networking.OutboundTrafficPolicy_ALLOW_ANY,
			},
		},
	}
	virtualServiceSpec1 := &networking.VirtualService{
		Hosts:    []string{"test-private-2.com"},
		Gateways: []string{"mesh"},
		Http: []*networking.HTTPRoute{
			{
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							// Subset: "some-subset",
							Host: "example.org",
							Port: &networking.PortSelector{
								Number: 61,
							},
						},
						Weight: 100,
					},
				},
			},
		},
	}
	virtualServiceSpec2 := &networking.VirtualService{
		Hosts:    []string{"test-private-2.com"},
		Gateways: []string{"mesh"},
		Http: []*networking.HTTPRoute{
			{
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							Host: "test.org",
							Port: &networking.PortSelector{
								Number: 62,
							},
						},
						Weight: 100,
					},
				},
			},
		},
	}
	// Copy of virtualServiceSpec2
	wildcardVirtualServiceSpec := &networking.VirtualService{
		Hosts:    []string{"*-private-2.COM"},
		Gateways: []string{"mesh"},
		Http: []*networking.HTTPRoute{
			{
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							Host: "test.org",
							Port: &networking.PortSelector{
								Number: 62,
							},
						},
						Weight: 100,
					},
				},
			},
		},
	}
	virtualServiceSpec3 := &networking.VirtualService{
		Hosts:    []string{"test-private-3.com"},
		Gateways: []string{"mesh"},
		Http: []*networking.HTTPRoute{
			{
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							Host: "test.org",
							Port: &networking.PortSelector{
								Number: 63,
							},
						},
						Weight: 100,
					},
				},
			},
		},
	}
	virtualServiceSpec4 := &networking.VirtualService{
		Hosts:    []string{"test-headless.com", "example.com"},
		Gateways: []string{"mesh"},
		Http: []*networking.HTTPRoute{
			{
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							Host: "test.org",
							Port: &networking.PortSelector{
								Number: 64,
							},
						},
						Weight: 100,
					},
				},
			},
		},
	}
	virtualServiceSpec5 := &networking.VirtualService{
		Hosts:    []string{"test-svc.testns.svc.cluster.local"},
		Gateways: []string{"mesh"},
		Http: []*networking.HTTPRoute{
			{
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							Host: "test-svc.testn.svc.cluster.local",
						},
						Weight: 100,
					},
				},
			},
		},
	}
	virtualServiceSpec6 := &networking.VirtualService{
		Hosts:    []string{"match-no-service"},
		Gateways: []string{"mesh"},
		Http: []*networking.HTTPRoute{
			{
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							Host: "non-exist-service",
						},
						Weight: 100,
					},
				},
			},
		},
	}
	virtualServiceSpec7 := &networking.VirtualService{
		Hosts:    []string{"service-A.default.svc.cluster.local", "service-A.v2", "service-A.v3"},
		Gateways: []string{"mesh"},
		Http: []*networking.HTTPRoute{
			{
				Match: []*networking.HTTPMatchRequest{
					{
						Headers: map[string]*networking.StringMatch{":authority": {MatchType: &networking.StringMatch_Exact{Exact: "service-A.v2"}}},
					},
				},
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							Host:   "service-A",
							Subset: "v2",
						},
					},
				},
			},
			{
				Match: []*networking.HTTPMatchRequest{
					{
						Headers: map[string]*networking.StringMatch{":authority": {MatchType: &networking.StringMatch_Exact{Exact: "service-A.v3"}}},
					},
				},
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							Host:   "service-A",
							Subset: "v3",
						},
					},
				},
			},
		},
	}
	virtualService1 := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "acme2-v1",
			Namespace:        "not-default",
		},
		Spec: virtualServiceSpec1,
	}
	virtualService2 := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "acme-v2",
			Namespace:        "not-default",
		},
		Spec: virtualServiceSpec2,
	}
	wildcardVirtualService2 := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "acme-v2",
			Namespace:        "not-default",
		},
		Spec: wildcardVirtualServiceSpec,
	}
	virtualService3 := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "acme-v3",
			Namespace:        "not-default",
		},
		Spec: virtualServiceSpec3,
	}
	virtualService4 := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "acme-v4",
			Namespace:        "not-default",
		},
		Spec: virtualServiceSpec4,
	}
	virtualService5 := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "acme-v3",
			Namespace:        "not-default",
		},
		Spec: virtualServiceSpec5,
	}
	virtualService6 := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "acme-v3",
			Namespace:        "not-default",
		},
		Spec: virtualServiceSpec6,
	}
	virtualService7 := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "vs-1",
			Namespace:        "default",
		},
		Spec: virtualServiceSpec7,
	}

	// With the config above, RDS should return a valid route for the following route names
	// port 9000 - [bookinfo.com:9999, *.bookinfo.com:9990], [bookinfo.com:70, *.bookinfo.com:70] but no bookinfo.com
	// unix://foo/bar/baz - [bookinfo.com:9999, *.bookinfo.com:9999], [bookinfo.com:70, *.bookinfo.com:70] but no bookinfo.com
	// port 8080 - [test.com, test.com:8080, 8.8.8.8, 8.8.8.8:8080], but no bookinfo.com or test.com
	// port 9999 - [bookinfo.com, bookinfo.com:9999, *.bookinfo.com, *.bookinfo.com:9999]
	// port 80 - [test-private.com, test-private.com:80, 9.9.9.9:80, 9.9.9.9]
	// port 70 - [test-private.com, test-private.com:70, 9.9.9.9, 9.9.9.9:70], [bookinfo.com, bookinfo.com:70]

	// Without sidecar config [same as wildcard egress listener], expect routes
	// 9999 - [bookinfo.com, bookinfo.com:9999, *.bookinfo.com, *.bookinfo.com:9999],
	// 8080 - [test.com, test.com:8080, 8.8.8.8, 8.8.8.8:8080]
	// 80 - [test-private.com, test-private.com:80, 9.9.9.9:80, 9.9.9.9]
	// 70 - [bookinfo.com, bookinfo.com:70, *.bookinfo.com:70],[test-private.com, test-private.com:70, 9.9.9.9:70, 9.9.9.9]
	cases := []struct {
		name                  string
		routeName             string
		sidecarConfig         *config.Config
		virtualServiceConfigs []*config.Config
		// virtualHost Name and domains
		expectedHosts  map[string]map[string]bool
		expectedRoutes int
		registryOnly   bool
	}{
		{
			name:                  "sidecar config port that is not in any service",
			routeName:             "9000",
			sidecarConfig:         sidecarConfig,
			virtualServiceConfigs: nil,
			expectedHosts: map[string]map[string]bool{
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "sidecar config with unix domain socket listener",
			routeName:             "unix://foo/bar/baz",
			sidecarConfig:         sidecarConfig,
			virtualServiceConfigs: nil,
			expectedHosts: map[string]map[string]bool{
				"bookinfo.com:9999": {"bookinfo.com:9999": true, "*.bookinfo.com:9999": true, "bookinfo.com.:9999": true, "*.bookinfo.com.:9999": true},
				"bookinfo.com:70":   {"bookinfo.com:70": true, "*.bookinfo.com:70": true, "bookinfo.com.:70": true, "*.bookinfo.com.:70": true},
				"allow_any": {
					"*": true,
				},
			},
		},
		{
			name:                  "sidecar config port that is in one of the services",
			routeName:             "8080",
			sidecarConfig:         sidecarConfig,
			virtualServiceConfigs: nil,
			expectedHosts: map[string]map[string]bool{
				"test.com:8080": {"test.com": true, "8.8.8.8": true, "test.com.": true},
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "sidecar config with fallthrough and registry only and allow any mesh config",
			routeName:             "80",
			sidecarConfig:         sidecarConfigWithRegistryOnly,
			virtualServiceConfigs: nil,
			expectedHosts: map[string]map[string]bool{
				"test-private.com:80": {
					"test-private.com": true, "9.9.9.9": true, "test-private.com.": true,
				},
				"block_all": {
					"*": true,
				},
			},
			registryOnly: false,
		},
		{
			name:                  "sidecar config with fallthrough and allow any and registry only mesh config",
			routeName:             "80",
			sidecarConfig:         sidecarConfigWithAllowAny,
			virtualServiceConfigs: nil,
			expectedHosts: map[string]map[string]bool{
				"test-private.com:80": {
					"test-private.com": true, "9.9.9.9": true, "test-private.com.": true,
				},
				"allow_any": {
					"*": true,
				},
			},
			registryOnly: false,
		},

		{
			name:                  "sidecar config with allow any and virtual service includes non existing service",
			routeName:             "80",
			sidecarConfig:         sidecarConfigWithAllowAny,
			virtualServiceConfigs: []*config.Config{&virtualService6},
			expectedHosts: map[string]map[string]bool{
				// does not include `match-no-service`
				"test-private.com:80": {
					"test-private.com": true, "9.9.9.9": true, "test-private.com.": true,
				},
				"match-no-service.not-default:80": {"match-no-service.not-default": true},
				"allow_any": {
					"*": true,
				},
			},
			registryOnly: false,
		},

		{
			name:                  "sidecar config with allow any and virtual service includes non existing service",
			routeName:             "80",
			sidecarConfig:         sidecarConfigWithAllowAny,
			virtualServiceConfigs: []*config.Config{&virtualService6},
			expectedHosts: map[string]map[string]bool{
				// does not include `match-no-service`
				"test-private.com:80": {
					"test-private.com": true, "9.9.9.9": true, "test-private.com.": true,
				},
				"match-no-service.not-default:80": {"match-no-service.not-default": true},
				"allow_any": {
					"*": true,
				},
			},
			registryOnly: false,
		},

		{
			name:                  "wildcard egress importing from all namespaces: 9999",
			routeName:             "9999",
			sidecarConfig:         sidecarConfig,
			virtualServiceConfigs: nil,
			expectedHosts: map[string]map[string]bool{
				"bookinfo.com:9999": {
					"bookinfo.com":    true,
					"*.bookinfo.com":  true,
					"bookinfo.com.":   true,
					"*.bookinfo.com.": true,
				},
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "wildcard egress importing from all namespaces: 80",
			routeName:             "80",
			sidecarConfig:         sidecarConfig,
			virtualServiceConfigs: nil,
			expectedHosts: map[string]map[string]bool{
				"test-private.com:80": {
					"test-private.com": true, "9.9.9.9": true, "test-private.com.": true,
				},
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "wildcard egress importing from all namespaces: 70",
			routeName:             "70",
			sidecarConfig:         sidecarConfig,
			virtualServiceConfigs: nil,
			expectedHosts: map[string]map[string]bool{
				"test-private.com:70": {
					"test-private.com": true, "9.9.9.9": true, "test-private.com.": true,
				},
				"bookinfo.com:70": {
					"bookinfo.com":    true,
					"*.bookinfo.com":  true,
					"bookinfo.com.":   true,
					"*.bookinfo.com.": true,
				},
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "no sidecar config - import public service from other namespaces: 9999",
			routeName:             "9999",
			sidecarConfig:         nil,
			virtualServiceConfigs: nil,
			expectedHosts: map[string]map[string]bool{
				"bookinfo.com:9999": {
					"bookinfo.com":    true,
					"*.bookinfo.com":  true,
					"bookinfo.com.":   true,
					"*.bookinfo.com.": true,
				},
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "no sidecar config - import public service from other namespaces: 8080",
			routeName:             "8080",
			sidecarConfig:         nil,
			virtualServiceConfigs: nil,
			expectedHosts: map[string]map[string]bool{
				"test.com:8080": {
					"test.com": true, "8.8.8.8": true, "test.com.": true,
				},
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "no sidecar config - import public services from other namespaces: 80",
			routeName:             "80",
			sidecarConfig:         nil,
			virtualServiceConfigs: nil,
			expectedHosts: map[string]map[string]bool{
				"test-private.com:80": {
					"test-private.com": true, "9.9.9.9": true, "test-private.com.": true,
				},
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "no sidecar config - import public services from other namespaces: 70",
			routeName:             "70",
			sidecarConfig:         nil,
			virtualServiceConfigs: nil,
			expectedHosts: map[string]map[string]bool{
				"test-private.com:70": {
					"test-private.com": true, "9.9.9.9": true, "test-private.com.": true,
				},
				"bookinfo.com:70": {
					"bookinfo.com":    true,
					"*.bookinfo.com":  true,
					"bookinfo.com.":   true,
					"*.bookinfo.com.": true,
				},
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "no sidecar config - import public services from other namespaces: 70 with sniffing",
			routeName:             "test-private.com:70",
			sidecarConfig:         nil,
			virtualServiceConfigs: nil,
			expectedHosts: map[string]map[string]bool{
				"test-private.com:70": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "no sidecar config - import public services from other namespaces: 80 with fallthrough",
			routeName:             "80",
			sidecarConfig:         nil,
			virtualServiceConfigs: nil,
			expectedHosts: map[string]map[string]bool{
				"test-private.com:80": {
					"test-private.com": true, "9.9.9.9": true, "test-private.com.": true,
				},
				"allow_any": {
					"*": true,
				},
			},
			registryOnly: false,
		},
		{
			name:                  "no sidecar config - import public services from other namespaces: 80 with fallthrough and registry only",
			routeName:             "80",
			sidecarConfig:         nil,
			virtualServiceConfigs: nil,
			expectedHosts: map[string]map[string]bool{
				"test-private.com:80": {
					"test-private.com": true, "9.9.9.9": true, "test-private.com.": true,
				},
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "no sidecar config with virtual services with duplicate entries",
			routeName:             "60",
			sidecarConfig:         nil,
			virtualServiceConfigs: []*config.Config{&virtualService1, &virtualService2},
			expectedHosts: map[string]map[string]bool{
				"test-private-2.com:60": {
					"test-private-2.com": true, "9.9.9.10": true, "test-private-2.com.": true,
				},
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "no sidecar config with virtual services with wildcard",
			routeName:             "60",
			sidecarConfig:         nil,
			virtualServiceConfigs: []*config.Config{&wildcardVirtualService2},
			expectedHosts: map[string]map[string]bool{
				"test-private-2.com:60": {
					"test-private-2.com": true, "9.9.9.10": true, "test-private-2.com.": true,
				},
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "no sidecar config with virtual services with no service in registry",
			routeName:             "80", // no service for the host in registry; use port 80 by default
			sidecarConfig:         nil,
			virtualServiceConfigs: []*config.Config{&virtualService3},
			expectedHosts: map[string]map[string]bool{
				"test-private.com:80": {
					"test-private.com": true, "9.9.9.9": true, "test-private.com.": true,
				},
				"test-private-3.com:80": {
					"test-private-3.com": true,
				},
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "no sidecar config - import headless service from other namespaces: 8888",
			routeName:             "8888",
			sidecarConfig:         nil,
			virtualServiceConfigs: nil,
			expectedHosts: map[string]map[string]bool{
				"test-headless.com:8888": {
					"test-headless.com": true, "*.test-headless.com": true, "test-headless.com.": true,
					"*.test-headless.com.": true,
				},
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "no sidecar config with virtual services - import headless service from other namespaces: 8888",
			routeName:             "8888",
			sidecarConfig:         nil,
			virtualServiceConfigs: []*config.Config{&virtualService4},
			expectedHosts: map[string]map[string]bool{
				"test-headless.com:8888": {
					"test-headless.com": true, "*.test-headless.com": true, "test-headless.com.": true,
					"*.test-headless.com.": true,
				},
				"example.com:8888": {
					"example.com": true,
				},
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "sidecar config with unix domain socket listener - import headless service",
			routeName:             "unix://foo/bar/headless",
			sidecarConfig:         sidecarConfig,
			virtualServiceConfigs: nil,
			expectedHosts: map[string]map[string]bool{
				"test-headless.com:8888": {
					"test-headless.com:8888":    true,
					"*.test-headless.com:8888":  true,
					"test-headless.com.:8888":   true,
					"*.test-headless.com.:8888": true,
				},
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "sidecar config port - import headless service",
			routeName:             "18888",
			sidecarConfig:         sidecarConfigWithRegistryOnly,
			virtualServiceConfigs: nil,
			expectedHosts: map[string]map[string]bool{
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "wild card sidecar config, with non matching virtual service",
			routeName:             "7443",
			sidecarConfig:         sidecarConfigWithWildcard,
			virtualServiceConfigs: []*config.Config{&virtualService5},
			expectedHosts: map[string]map[string]bool{
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "http proxy sidecar config, with non matching virtual service",
			routeName:             "7443",
			sidecarConfig:         sidecarConfigWitHTTPProxy,
			virtualServiceConfigs: []*config.Config{&virtualService5},
			expectedHosts: map[string]map[string]bool{
				"bookinfo.com:9999": {
					"bookinfo.com:9999":    true,
					"*.bookinfo.com:9999":  true,
					"bookinfo.com.:9999":   true,
					"*.bookinfo.com.:9999": true,
				},
				"bookinfo.com:70": {
					"bookinfo.com:70":    true,
					"*.bookinfo.com:70":  true,
					"bookinfo.com.:70":   true,
					"*.bookinfo.com.:70": true,
				},
				"test-headless.com:8888": {
					"test-headless.com:8888":    true,
					"*.test-headless.com:8888":  true,
					"test-headless.com.:8888":   true,
					"*.test-headless.com.:8888": true,
				},
				"test-private-2.com:60": {
					"test-private-2.com:60":  true,
					"9.9.9.10:60":            true,
					"test-private-2.com.:60": true,
				},
				"test-private.com:70": {
					"test-private.com:70":  true,
					"9.9.9.9:70":           true,
					"test-private.com.:70": true,
				},
				"test-private.com:80": {
					"test-private.com":     true,
					"test-private.com:80":  true,
					"9.9.9.9":              true,
					"9.9.9.9:80":           true,
					"test-private.com.":    true,
					"test-private.com.:80": true,
				},
				"test.com:8080": {
					"test.com:8080":  true,
					"8.8.8.8:8080":   true,
					"test.com.:8080": true,
				},
				"service-A.default.svc.cluster.local:7777": {
					"service-A.default.svc.cluster.local:7777":  true,
					"service-A.default.svc.cluster.local.:7777": true,
				},
				"block_all": {
					"*": true,
				},
			},
			registryOnly: true,
		},
		{
			name:                  "virtual service hosts with subsets and with existing service",
			routeName:             "7777",
			sidecarConfig:         sidecarConfigWithAllowAny,
			virtualServiceConfigs: []*config.Config{&virtualService7},
			expectedHosts: map[string]map[string]bool{
				"allow_any": {
					"*": true,
				},
				"service-a.default.svc.cluster.local:7777": {
					"service-a.default.svc.cluster.local":  true,
					"service-a.default.svc.cluster.local.": true,
				},
				"service-a.v2:7777": {
					"service-a.v2": true,
				},
				"service-a.v3:7777": {
					"service-a.v3": true,
				},
			},
			expectedRoutes: 7,
			registryOnly:   false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			testSidecarRDSVHosts(t, services, c.sidecarConfig, c.virtualServiceConfigs,
				c.routeName, c.expectedHosts, c.expectedRoutes, c.registryOnly)
		})
	}
}

func TestSelectVirtualService(t *testing.T) {
	services := []*model.Service{
		buildHTTPService("bookinfo.com", visibility.Public, wildcardIPv4, "default", 9999, 70),
		buildHTTPService("private.com", visibility.Private, wildcardIPv4, "default", 9999, 80),
		buildHTTPService("test.com", visibility.Public, "8.8.8.8", "not-default", 8080),
		buildHTTPService("test-private.com", visibility.Private, "9.9.9.9", "not-default", 80, 70),
		buildHTTPService("test-private-2.com", visibility.Private, "9.9.9.10", "not-default", 60),
		buildHTTPService("test-headless.com", visibility.Public, wildcardIPv4, "not-default", 8888),
	}

	servicesByName := make(map[host.Name]*model.Service, len(services))
	for _, svc := range services {
		servicesByName[svc.Hostname] = svc
	}

	virtualServiceSpec1 := &networking.VirtualService{
		Hosts:    []string{"test-private-2.com"},
		Gateways: []string{"mesh"},
		Http: []*networking.HTTPRoute{
			{
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							// Subset: "some-subset",
							Host: "example.org",
							Port: &networking.PortSelector{
								Number: 61,
							},
						},
						Weight: 100,
					},
				},
			},
		},
	}
	virtualServiceSpec2 := &networking.VirtualService{
		Hosts:    []string{"test-private-2.com"},
		Gateways: []string{"mesh"},
		Http: []*networking.HTTPRoute{
			{
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							Host: "test.org",
							Port: &networking.PortSelector{
								Number: 62,
							},
						},
						Weight: 100,
					},
				},
			},
		},
	}
	virtualServiceSpec3 := &networking.VirtualService{
		Hosts:    []string{"test-private-3.com"},
		Gateways: []string{"mesh"},
		Http: []*networking.HTTPRoute{
			{
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							Host: "test.org",
							Port: &networking.PortSelector{
								Number: 63,
							},
						},
						Weight: 100,
					},
				},
			},
		},
	}
	virtualServiceSpec4 := &networking.VirtualService{
		Hosts:    []string{"test-headless.com", "example.com"},
		Gateways: []string{"mesh"},
		Http: []*networking.HTTPRoute{
			{
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							Host: "test.org",
							Port: &networking.PortSelector{
								Number: 64,
							},
						},
						Weight: 100,
					},
				},
			},
		},
	}
	virtualServiceSpec5 := &networking.VirtualService{
		Hosts:    []string{"test-svc.testns.svc.cluster.local"},
		Gateways: []string{"mesh"},
		Http: []*networking.HTTPRoute{
			{
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							Host: "test-svc.testn.svc.cluster.local",
						},
						Weight: 100,
					},
				},
			},
		},
	}
	virtualServiceSpec6 := &networking.VirtualService{
		Hosts:    []string{"match-no-service"},
		Gateways: []string{"mesh"},
		Http: []*networking.HTTPRoute{
			{
				Route: []*networking.HTTPRouteDestination{
					{
						Destination: &networking.Destination{
							Host: "non-exist-service",
						},
						Weight: 100,
					},
				},
			},
		},
	}
	virtualService1 := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "acme2-v1",
			Namespace:        "not-default",
		},
		Spec: virtualServiceSpec1,
	}
	virtualService2 := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "acme-v2",
			Namespace:        "not-default",
		},
		Spec: virtualServiceSpec2,
	}
	virtualService3 := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "acme-v3",
			Namespace:        "not-default",
		},
		Spec: virtualServiceSpec3,
	}
	virtualService4 := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "acme-v4",
			Namespace:        "not-default",
		},
		Spec: virtualServiceSpec4,
	}
	virtualService5 := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "acme-v3",
			Namespace:        "not-default",
		},
		Spec: virtualServiceSpec5,
	}
	virtualService6 := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "acme-v3",
			Namespace:        "not-default",
		},
		Spec: virtualServiceSpec6,
	}
	configs := selectVirtualServices(
		[]*config.Config{&virtualService1, &virtualService2, &virtualService3, &virtualService4, &virtualService5, &virtualService6},
		servicesByName)
	expectedVS := []string{virtualService1.Name, virtualService2.Name, virtualService4.Name}
	if len(expectedVS) != len(configs) {
		t.Fatalf("Unexpected virtualService, got %d, expected %d", len(configs), len(expectedVS))
	}
	for i, config := range configs {
		if config.Name != expectedVS[i] {
			t.Fatalf("Unexpected virtualService, got %s, expected %s", config.Name, expectedVS[i])
		}
	}
}

// BenchmarkSelectVirtualServices isolates the cost of selectVirtualServices, which
// buildSidecarOutboundHTTPRouteConfig currently runs only after the RDS cache lookup (on a miss), so that a
// cache hit never pays for it. This measures what a hit would additionally cost if the filtering were moved
// earlier so the same filtered list could be used for both the cache key and the miss-path build.
func BenchmarkSelectVirtualServices(b *testing.B) {
	for _, n := range []int{100, 1000} {
		servicesByName, virtualServices := buildSelectVSBenchInput(n, false)
		b.Run(fmt.Sprintf("exact-match/%d", n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				selectVirtualServices(virtualServices, servicesByName)
			}
		})
	}
	for _, n := range []int{100, 1000} {
		servicesByName, virtualServices := buildSelectVSBenchInput(n, true)
		b.Run(fmt.Sprintf("wildcard-vs-hosts/%d", n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				selectVirtualServices(virtualServices, servicesByName)
			}
		})
	}
}

// buildSelectVSBenchInput builds n services and n VirtualServices, mirroring the shape of the
// "virtualservice"/"gateways" benchmark fixtures used in pilot/pkg/xds/bench_test.go: one VirtualService per
// service, each with a single host. When wildcardVS is true, every VirtualService host is instead the
// wildcard "*.host.example", which matches every service and forces selectVirtualServices onto its slow path
// (looping over all service hosts) instead of the O(1) exact-match lookup.
func buildSelectVSBenchInput(n int, wildcardVS bool) (map[host.Name]*model.Service, []*config.Config) {
	servicesByName := make(map[host.Name]*model.Service, n)
	virtualServices := make([]*config.Config, 0, n)
	for i := 0; i < n; i++ {
		hostname := fmt.Sprintf("random-%d.host.example", i)
		svc := buildHTTPService(hostname, visibility.Public, "1.2.3.4", "default", 80)
		servicesByName[svc.Hostname] = svc

		vsHost := hostname
		if wildcardVS {
			vsHost = "*.host.example"
		}
		spec := &networking.VirtualService{
			Hosts: []string{vsHost},
			Http: []*networking.HTTPRoute{{
				Route: []*networking.HTTPRouteDestination{{
					Destination: &networking.Destination{Host: hostname},
					Weight:      100,
				}},
			}},
		}
		virtualServices = append(virtualServices, &config.Config{
			Meta: config.Meta{GroupVersionKind: gvk.VirtualService, Name: fmt.Sprintf("vs-%d", i), Namespace: "default"},
			Spec: spec,
		})
	}
	return servicesByName, virtualServices
}

func testSidecarRDSVHosts(t *testing.T, services []*model.Service,
	sidecarConfig *config.Config, virtualServices []*config.Config, routeName string,
	expectedHosts map[string]map[string]bool, expectedRoutes int, registryOnly bool,
) {
	m := mesh.DefaultMeshConfig()
	if registryOnly {
		m.OutboundTrafficPolicy = &meshapi.MeshConfig_OutboundTrafficPolicy{Mode: meshapi.MeshConfig_OutboundTrafficPolicy_REGISTRY_ONLY}
	}
	cg := NewConfigGenTest(t, TestOptions{
		MeshConfig:     m,
		Services:       services,
		ConfigPointers: append(virtualServices, sidecarConfig),
	})

	proxy := &model.Proxy{ConfigNamespace: "not-default", DNSDomain: "default.example.org"}
	vHostCache := make(map[int][]*route.VirtualHost)
	resource, _ := cg.ConfigGen.buildSidecarOutboundHTTPRouteConfig(
		cg.SetupProxy(proxy), &model.PushRequest{Push: cg.PushContext()}, routeName, vHostCache, nil, nil)
	routeCfg := &route.RouteConfiguration{}
	resource.Resource.UnmarshalTo(routeCfg)
	xdstest.ValidateRouteConfiguration(t, routeCfg)

	if expectedRoutes == 0 {
		expectedRoutes = len(expectedHosts)
	}
	numberOfRoutes := 0
	for _, vhost := range routeCfg.VirtualHosts {
		numberOfRoutes += len(vhost.Routes)
		if _, found := expectedHosts[vhost.Name]; !found {
			t.Fatalf("unexpected vhost block %s for route %s",
				vhost.Name, routeName)
		}

		for _, domain := range vhost.Domains {
			if !expectedHosts[vhost.Name][domain] {
				t.Fatalf("unexpected vhost domain %s in vhost %s, for route %s", domain, vhost.Name, routeName)
			}
		}
		for want := range expectedHosts[vhost.Name] {
			found := false
			for _, got := range vhost.Domains {
				if got == want {
					found = true
				}
			}
			if !found {
				t.Fatalf("expected vhost domain %s in vhost %s, for route %s not found. got domains %v", want, vhost.Name, routeName, vhost.Domains)
			}
		}

		if !vhost.GetIncludeRequestAttemptCount() {
			t.Fatal("Expected that include request attempt count is set to true, but set to false")
		}
	}
	if (expectedRoutes >= 0) && (numberOfRoutes != expectedRoutes) {
		t.Errorf("Wrong number of routes. expected: %v, Got: %v", expectedRoutes, numberOfRoutes)
	}
}

func buildHTTPServiceWithLabels(hostname string, v visibility.Instance, ip, namespace string, labels map[string]string, ports ...int) *model.Service {
	svc := buildHTTPService(hostname, v, ip, namespace, ports...)
	svc.Attributes.Labels = labels
	return svc
}

func buildHTTPService(hostname string, v visibility.Instance, ip, namespace string, ports ...int) *model.Service {
	service := &model.Service{
		CreationTime:   tnow,
		Hostname:       host.Name(hostname),
		DefaultAddress: ip,
		Resolution:     model.DNSLB,
		Attributes: model.ServiceAttributes{
			ServiceRegistry: provider.Kubernetes,
			Namespace:       namespace,
			ExportTo:        sets.New(v),
		},
	}
	if ip == wildcardIPv4 {
		service.Resolution = model.Passthrough
	}

	Ports := make([]*model.Port, 0)

	for _, p := range ports {
		Ports = append(Ports, &model.Port{
			Name:     fmt.Sprintf("http-%d", p),
			Port:     p,
			Protocol: protocol.HTTP,
		})
	}

	service.Ports = Ports
	return service
}

func TestInboundHTTPRouteConfig(t *testing.T) {
	svc := buildHTTPService("service-A.default.svc.cluster.local", visibility.Public, "", "default", 8080)

	cases := []struct {
		name          string
		proxy         *model.Proxy
		meshConfig    *meshapi.MeshConfig
		validateRoute bool
		expectedRetry *route.RetryPolicy
	}{
		{
			name:          "sidecar",
			proxy:         &model.Proxy{Type: model.SidecarProxy},
			validateRoute: false,
			expectedRetry: &route.RetryPolicy{
				NumRetries: wrapperspb.UInt32(2),
				RetryOn:    "reset-before-request",
			},
		},
		{
			name:  "sidecar with mesh wide inbound retry policy",
			proxy: &model.Proxy{Type: model.SidecarProxy},
			meshConfig: func() *meshapi.MeshConfig {
				m := mesh.DefaultMeshConfig()
				m.DefaultInboundHttpRetryPolicy = &networking.HTTPRetry{Attempts: 4, RetryOn: "reset"}
				return m
			}(),
			validateRoute: false,
			expectedRetry: &route.RetryPolicy{
				NumRetries: wrapperspb.UInt32(4),
				RetryOn:    "reset",
			},
		},
		{
			name:  "sidecar with inbound retries disabled mesh wide",
			proxy: &model.Proxy{Type: model.SidecarProxy},
			meshConfig: func() *meshapi.MeshConfig {
				m := mesh.DefaultMeshConfig()
				m.DefaultInboundHttpRetryPolicy = &networking.HTTPRetry{}
				return m
			}(),
			validateRoute: false,
			expectedRetry: nil,
		},
		{
			name:          "waypoint",
			proxy:         &model.Proxy{Type: model.Waypoint},
			validateRoute: true,
			expectedRetry: retry.DefaultPolicy(),
		},
		{
			name:  "waypoint ignores mesh wide inbound retry policy",
			proxy: &model.Proxy{Type: model.Waypoint},
			meshConfig: func() *meshapi.MeshConfig {
				m := mesh.DefaultMeshConfig()
				m.DefaultInboundHttpRetryPolicy = &networking.HTTPRetry{}
				return m
			}(),
			validateRoute: true,
			expectedRetry: retry.DefaultPolicy(),
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			cg := NewConfigGenTest(t, TestOptions{MeshConfig: tt.meshConfig})
			proxy := cg.SetupProxy(tt.proxy)
			lb := NewListenerBuilder(proxy, cg.PushContext())

			cc := inboundChainConfig{
				telemetryMetadata: telemetry.FilterChainMetadata{InstanceHostname: svc.Hostname},
				port:              model.ServiceInstancePort{ServicePort: &model.Port{Port: 8080}, TargetPort: 8080},
				clusterName:       model.BuildInboundSubsetKey(8080),
				hbone:             lb.node.IsWaypointProxy(),
			}
			routeCfg := buildSidecarInboundHTTPRouteConfig(svc, lb, cc)
			if tt.validateRoute {
				xdstest.ValidateRouteConfiguration(t, routeCfg)
			}

			for _, vh := range routeCfg.VirtualHosts {
				for _, r := range vh.Routes {
					if a, e := r.GetRoute().RetryPolicy, tt.expectedRetry; !proto.Equal(a, e) {
						t.Errorf("retry policy mismatch got: %v want: %v", a, e)
					}
				}
			}
		})
	}
}

func TestWaypointHTTPRouteAuthorization(t *testing.T) {
	const (
		allow = authzbuilder.RBACFilterNameAllow
		deny  = authzbuilder.RBACFilterNameRouteDeny
	)
	match := func(path string) *networking.HTTPMatchRequest {
		return &networking.HTTPMatchRequest{Uri: &networking.StringMatch{
			MatchType: &networking.StringMatch_Prefix{Prefix: path},
		}}
	}
	destination := []*networking.HTTPRouteDestination{{
		Destination: &networking.Destination{Host: "service-b.foo.svc.cluster.local", Port: &networking.PortSelector{Number: 80}},
	}}
	vs := config.Config{
		Meta: config.Meta{Name: "merged-routes", Namespace: "foo", GroupVersionKind: gvk.VirtualService},
		Spec: &networking.VirtualService{
			Hosts: []string{"service-a.foo.svc.cluster.local"},
			Http: []*networking.HTTPRoute{
				{Match: []*networking.HTTPMatchRequest{{SourceLabels: map[string]string{"app": "ignored"}}}, Route: destination},
				{Match: []*networking.HTTPMatchRequest{match("/a"), match("/b")}, Route: destination},
				{Match: []*networking.HTTPMatchRequest{match("/redirect")}, Redirect: &networking.HTTPRedirect{Uri: "/elsewhere"}},
				{Match: []*networking.HTTPMatchRequest{match("/direct")}, DirectResponse: &networking.HTTPDirectResponse{Status: 200}},
				{Route: destination},
			},
		},
		Extra: map[string]any{constants.ConfigExtraHTTPRouteOrigins: []types.NamespacedName{
			{Namespace: "foo", Name: "skipped"},
			{Namespace: "foo", Name: "route-a"},
			{Namespace: "foo", Name: "route-b"},
			{Namespace: "foo", Name: "route-c"},
			{},
		}},
	}
	ordinaryVS := vs
	ordinaryVS.Extra = nil
	type expectedRoute struct {
		path     string
		action   string
		policies map[string][]string
	}
	unprotected := []expectedRoute{
		{"/a", "forward", nil},
		{"/b", "forward", nil},
		{"/redirect", "redirect", nil},
		{"/direct", "direct response", nil},
		{"/", "forward", nil},
	}
	servicePolicies := []config.Config{
		waypointAuthzPolicy("service-allow", gvk.Service, "service-a", security.AuthorizationPolicy_ALLOW),
		waypointAuthzPolicy("service-deny", gvk.Service, "service-a", security.AuthorizationPolicy_DENY),
	}
	for _, tc := range []struct {
		name            string
		enabled         bool
		virtualService  *config.Config
		servicePolicies []config.Config
		directPod       bool
		want            []expectedRoute
	}{
		{
			name: "route-only policies", enabled: true, virtualService: &vs,
			want: []expectedRoute{
				{"/a", "forward", map[string][]string{allow: {"a-allow"}, deny: {"a-deny"}}},
				{"/b", "forward", map[string][]string{allow: {"a-allow"}, deny: {"a-deny"}}},
				{"/redirect", "redirect", map[string][]string{deny: {"b-deny"}}},
				{"/direct", "direct response", map[string][]string{allow: {"c-allow"}}},
				{"/", "forward", nil},
			},
		},
		{
			name: "incoming service policies, not backend policies", enabled: true, virtualService: &vs, servicePolicies: servicePolicies,
			want: []expectedRoute{
				{"/a", "forward", map[string][]string{allow: {"a-allow", "service-allow"}, deny: {"a-deny"}}},
				{"/b", "forward", map[string][]string{allow: {"a-allow", "service-allow"}, deny: {"a-deny"}}},
				{"/redirect", "redirect", map[string][]string{deny: {"b-deny"}}},
				{"/direct", "direct response", map[string][]string{allow: {"c-allow", "service-allow"}}},
				{"/", "forward", nil},
			},
		},
		{
			name: "disabled", virtualService: &vs, servicePolicies: servicePolicies,
			want: unprotected,
		},
		{
			name: "ordinary virtual service", enabled: true, virtualService: &ordinaryVS, servicePolicies: servicePolicies,
			want: unprotected,
		},
		{
			name: "default route", enabled: true, servicePolicies: servicePolicies,
			want: []expectedRoute{{"/", "forward", nil}},
		},
		{
			name: "direct pod", enabled: true, virtualService: &vs, directPod: true,
			want: []expectedRoute{{"/", "forward", nil}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			test.SetForTest(t, &features.EnableGatewayAPIHTTPRouteAuth, tc.enabled)
			configs := []config.Config{
				waypointAuthzPolicy("a-allow", gvk.HTTPRoute, "route-a", security.AuthorizationPolicy_ALLOW),
				waypointAuthzPolicy("a-deny", gvk.HTTPRoute, "route-a", security.AuthorizationPolicy_DENY),
				waypointAuthzPolicy("b-deny", gvk.HTTPRoute, "route-b", security.AuthorizationPolicy_DENY),
				waypointAuthzPolicy("c-allow", gvk.HTTPRoute, "route-c", security.AuthorizationPolicy_ALLOW),
				waypointAuthzPolicy("backend-allow", gvk.Service, "service-b", security.AuthorizationPolicy_ALLOW),
			}
			configs = append(configs, tc.servicePolicies...)
			if tc.virtualService != nil {
				configs = append(configs, *tc.virtualService)
			}
			lb, svc, cc := newWaypointAuthzTest(t, configs...)
			if tc.directPod {
				svc = nil
			}
			filters := lb.buildWaypointInboundHTTPFilters(svc, cc)
			http := &hcm.HttpConnectionManager{}
			assert.NoError(t, filters[0].GetTypedConfig().UnmarshalTo(http))
			assert.Equal(t, http.GetRds() == nil, true)
			routeConfig := http.GetRouteConfig()
			assert.Equal(t, routeConfig != nil, true)
			assert.NoError(t, routeConfig.ValidateAll())
			filterNames := sets.New[string]()
			for _, filter := range http.HttpFilters {
				filterNames.Insert(filter.Name)
			}
			routes := routeConfig.VirtualHosts[0].Routes
			assert.Equal(t, len(routes), len(tc.want))
			for i, r := range routes {
				want := tc.want[i]
				assert.Equal(t, r.GetMatch().GetPrefix(), want.path)
				switch want.action {
				case "forward":
					assert.Equal(t, r.GetRoute() != nil, true)
				case "redirect":
					assert.Equal(t, r.GetRedirect() != nil, true)
				case "direct response":
					assert.Equal(t, r.GetDirectResponse() != nil, true)
				}
				assert.Equal(t, len(r.TypedPerFilterConfig), len(want.policies))
				for name, policyNames := range want.policies {
					override := &rbachttp.RBACPerRoute{}
					raw := r.TypedPerFilterConfig[name]
					if raw == nil {
						t.Fatalf("route %d missing override %s", i, name)
					}
					assert.NoError(t, raw.UnmarshalTo(override))
					rules := override.GetRbac().GetRules()
					assert.Equal(t, len(rules.GetPolicies()), len(policyNames))
					for _, policyName := range policyNames {
						assert.Equal(t, rules.GetPolicies()["ns[foo]-policy["+policyName+"]-rule[0]"] != nil, true)
					}
					assert.Equal(t, filterNames.Contains(name), true, "route override must name an installed filter")
				}
			}
		})
	}
}

func TestWaypointHTTPRouteInvalidOrigins(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		wantErr bool
	}{
		{"enabled rejects mismatched origins", true, true},
		{"disabled ignores origins", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			test.SetForTest(t, &features.EnableGatewayAPIHTTPRouteAuth, tc.enabled)
			lb, _, _ := newWaypointAuthzTest(t)
			vs := config.Config{
				Meta: config.Meta{Name: "invalid-origins", Namespace: "foo", GroupVersionKind: gvk.VirtualService},
				Spec: &networking.VirtualService{Http: []*networking.HTTPRoute{{
					DirectResponse: &networking.HTTPDirectResponse{Status: 200},
				}}},
				Extra: map[string]any{constants.ConfigExtraHTTPRouteOrigins: []types.NamespacedName{}},
			}
			_, err := lb.waypointInboundRoute(nil, vs, 80, nil)
			assert.Equal(t, err != nil, tc.wantErr)
		})
	}
}

func waypointAuthzPolicy(name string, target config.GroupVersionKind, targetName string, action security.AuthorizationPolicy_Action) config.Config {
	return config.Config{
		Meta: config.Meta{Name: name, Namespace: "foo", GroupVersionKind: gvk.AuthorizationPolicy},
		Spec: &security.AuthorizationPolicy{
			TargetRefs: []*selectorpb.PolicyTargetReference{{Group: target.Group, Kind: target.Kind, Name: targetName}},
			Action:     action,
			Rules: []*security.Rule{{From: []*security.Rule_From{{
				Source: &security.Source{Principals: []string{"cluster.local/ns/foo/sa/" + name}},
			}}}},
		},
	}
}

func newWaypointAuthzTest(t *testing.T, configs ...config.Config) (*ListenerBuilder, *model.Service, inboundChainConfig) {
	t.Helper()
	svc := buildHTTPService("service-a.foo.svc.cluster.local", visibility.Public, "10.0.0.1", "foo", 80)
	svc.Attributes.Name = "service-a"
	backend := buildHTTPService("service-b.foo.svc.cluster.local", visibility.Public, "10.0.0.2", "foo", 80)
	backend.Attributes.Name = "service-b"
	cg := NewConfigGenTest(t, TestOptions{Services: []*model.Service{svc, backend}, Configs: configs})
	proxy := cg.SetupProxy(&model.Proxy{
		Type: model.Waypoint, ConfigNamespace: "foo",
		Labels: map[string]string{"gateway.networking.k8s.io/gateway-name": "waypoint"},
	})
	cc := inboundChainConfig{
		telemetryMetadata: telemetry.FilterChainMetadata{InstanceHostname: svc.Hostname},
		port:              model.ServiceInstancePort{ServicePort: svc.Ports[0], TargetPort: 80},
		clusterName:       model.BuildInboundSubsetKey(80),
		hbone:             true,
	}
	return NewListenerBuilder(proxy, cg.PushContext()), svc, cc
}

func TestWaypointInboundRouteHashPolicy(t *testing.T) {
	hostname := "helloworld.default.svc.cluster.local"
	svc := buildHTTPService(hostname, visibility.Public, "", "default", 5000)

	cases := []struct {
		name           string
		configs        []config.Config
		expectHash     bool
		expectedCookie string
	}{
		{
			name:       "no destination rule",
			configs:    nil,
			expectHash: false,
		},
		{
			name: "destination rule with consistentHash cookie",
			configs: []config.Config{
				{
					Meta: config.Meta{
						GroupVersionKind: gvk.DestinationRule,
						Name:             "helloworld-dr",
						Namespace:        "default",
					},
					Spec: &networking.DestinationRule{
						Host: hostname,
						TrafficPolicy: &networking.TrafficPolicy{
							LoadBalancer: &networking.LoadBalancerSettings{
								LbPolicy: &networking.LoadBalancerSettings_ConsistentHash{
									ConsistentHash: &networking.LoadBalancerSettings_ConsistentHashLB{
										HashKey: &networking.LoadBalancerSettings_ConsistentHashLB_HttpCookie{
											HttpCookie: &networking.LoadBalancerSettings_ConsistentHashLB_HTTPCookie{
												Name: "user-session",
											},
										},
									},
								},
							},
						},
					},
				},
			},
			expectHash:     true,
			expectedCookie: "user-session",
		},
		{
			name: "destination rule with consistentHash header",
			configs: []config.Config{
				{
					Meta: config.Meta{
						GroupVersionKind: gvk.DestinationRule,
						Name:             "helloworld-dr",
						Namespace:        "default",
					},
					Spec: &networking.DestinationRule{
						Host: hostname,
						TrafficPolicy: &networking.TrafficPolicy{
							LoadBalancer: &networking.LoadBalancerSettings{
								LbPolicy: &networking.LoadBalancerSettings_ConsistentHash{
									ConsistentHash: &networking.LoadBalancerSettings_ConsistentHashLB{
										HashKey: &networking.LoadBalancerSettings_ConsistentHashLB_HttpHeaderName{
											HttpHeaderName: "x-session-id",
										},
									},
								},
							},
						},
					},
				},
			},
			expectHash: true,
		},
		{
			name: "destination rule without consistentHash",
			configs: []config.Config{
				{
					Meta: config.Meta{
						GroupVersionKind: gvk.DestinationRule,
						Name:             "helloworld-dr",
						Namespace:        "default",
					},
					Spec: &networking.DestinationRule{
						Host: hostname,
						TrafficPolicy: &networking.TrafficPolicy{
							LoadBalancer: &networking.LoadBalancerSettings{
								LbPolicy: &networking.LoadBalancerSettings_Simple{
									Simple: networking.LoadBalancerSettings_ROUND_ROBIN,
								},
							},
						},
					},
				},
			},
			expectHash: false,
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			cg := NewConfigGenTest(t, TestOptions{
				Services: []*model.Service{svc},
				Configs:  tt.configs,
			})
			proxy := cg.SetupProxy(&model.Proxy{Type: model.Waypoint})
			lb := NewListenerBuilder(proxy, cg.PushContext())

			cc := inboundChainConfig{
				telemetryMetadata: telemetry.FilterChainMetadata{InstanceHostname: svc.Hostname},
				port:              model.ServiceInstancePort{ServicePort: &model.Port{Port: 5000}, TargetPort: 5000},
				clusterName:       model.BuildInboundSubsetKey(5000),
				hbone:             true,
			}
			routeCfg := buildSidecarInboundHTTPRouteConfig(svc, lb, cc)
			xdstest.ValidateRouteConfiguration(t, routeCfg)

			for _, vh := range routeCfg.VirtualHosts {
				for _, r := range vh.Routes {
					hp := r.GetRoute().HashPolicy
					if tt.expectHash {
						if len(hp) == 0 {
							t.Fatalf("expected hash_policy on waypoint inbound route but got none")
						}
						if tt.expectedCookie != "" {
							cookie := hp[0].GetCookie()
							if cookie == nil {
								t.Fatalf("expected cookie hash policy but got %v", hp[0].PolicySpecifier)
							}
							if cookie.Name != tt.expectedCookie {
								t.Errorf("expected cookie name %q, got %q", tt.expectedCookie, cookie.Name)
							}
						}
					} else if len(hp) != 0 {
						t.Fatalf("expected no hash_policy on waypoint inbound route but got %v", hp)
					}
				}
			}
		})
	}
}

func TestWaypointInboundRouteHashPolicyNilService(t *testing.T) {
	cg := NewConfigGenTest(t, TestOptions{})
	proxy := cg.SetupProxy(&model.Proxy{Type: model.Waypoint})
	lb := NewListenerBuilder(proxy, cg.PushContext())

	cc := inboundChainConfig{
		telemetryMetadata: telemetry.FilterChainMetadata{InstanceHostname: "unknown.default.svc.cluster.local"},
		port:              model.ServiceInstancePort{ServicePort: &model.Port{Port: 8080}, TargetPort: 8080},
		clusterName:       model.BuildInboundSubsetKey(8080),
		hbone:             true,
	}
	routeCfg := buildSidecarInboundHTTPRouteConfig(nil, lb, cc)
	xdstest.ValidateRouteConfiguration(t, routeCfg)

	for _, vh := range routeCfg.VirtualHosts {
		for _, r := range vh.Routes {
			if hp := r.GetRoute().HashPolicy; len(hp) != 0 {
				t.Fatalf("expected no hash_policy when svc is nil, got %v", hp)
			}
		}
	}
}

func TestBuildDeltaHTTPRoutes(t *testing.T) {
	services := []*model.Service{
		buildHTTPService("svc-a.default.svc.cluster.local", visibility.Public, wildcardIPv4, "default", 8080),
		buildHTTPService("svc-b.default.svc.cluster.local", visibility.Public, wildcardIPv4, "default", 9090),
	}
	sidecarConfig := &config.Config{
		Meta: config.Meta{
			Name:             "sc",
			Namespace:        "default",
			GroupVersionKind: gvk.Sidecar,
		},
		Spec: &networking.Sidecar{
			Egress: []*networking.IstioEgressListener{
				{
					Port:  &networking.SidecarPort{Number: 8080, Protocol: "HTTP", Name: "a"},
					Hosts: []string{"default/svc-a.default.svc.cluster.local"},
				},
				{
					Port:  &networking.SidecarPort{Number: 9090, Protocol: "HTTP", Name: "b"},
					Hosts: []string{"default/svc-b.default.svc.cluster.local"},
				},
			},
		},
	}
	virtualServiceA := &config.Config{
		Meta: config.Meta{
			Name:             "vs-a",
			Namespace:        "default",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &networking.VirtualService{
			Hosts: []string{"svc-a.default.svc.cluster.local"},
			Http: []*networking.HTTPRoute{{
				Route: []*networking.HTTPRouteDestination{{
					Destination: &networking.Destination{Host: "svc-b.default.svc.cluster.local"},
				}},
			}},
		},
	}
	destinationRuleA := &config.Config{
		Meta: config.Meta{
			Name:             "dr-a",
			Namespace:        "default",
			GroupVersionKind: gvk.DestinationRule,
		},
		Spec: &networking.DestinationRule{
			Host: "*.default.svc.cluster.local",
		},
	}

	cg := NewConfigGenTest(t, TestOptions{
		Services:       services,
		ConfigPointers: []*config.Config{sidecarConfig, virtualServiceA, destinationRuleA},
	})
	proxy := cg.SetupProxy(&model.Proxy{ConfigNamespace: "default"})
	watched := &model.WatchedResource{ResourceNames: sets.New("8080", "9090")}

	cases := []struct {
		name       string
		cfgs       sets.Set[model.ConfigKey]
		wantDelta  bool
		wantRoutes sets.String
	}{
		{
			name:       "service entry falls back to a full rebuild",
			cfgs:       sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: "svc-a.default.svc.cluster.local", Namespace: "default"}),
			wantDelta:  false,
			wantRoutes: sets.New("8080", "9090"),
		},
		{
			name:       "virtual service affects only the port it's bound to",
			cfgs:       sets.New(model.ConfigKey{Kind: kind.VirtualService, Name: "vs-a", Namespace: "default"}),
			wantDelta:  true,
			wantRoutes: sets.New("8080"),
		},
		{
			name:       "wildcard destination rule for a virtual service destination falls back to a full rebuild",
			cfgs:       sets.New(model.ConfigKey{Kind: kind.DestinationRule, Name: "dr-a", Namespace: "default"}),
			wantDelta:  false,
			wantRoutes: sets.New("8080", "9090"),
		},
		{
			name:       "unmappable kind falls back to a full rebuild",
			cfgs:       sets.New(model.ConfigKey{Kind: kind.Sidecar, Name: "sc", Namespace: "default"}),
			wantDelta:  false,
			wantRoutes: sets.New("8080", "9090"),
		},
	}

	test.SetForTest(t, &features.EnableDeltaRDS, true)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := &model.PushRequest{Push: cg.PushContext(), ConfigsUpdated: c.cfgs}
			routes, removed, _, usedDelta := cg.ConfigGen.BuildDeltaHTTPRoutes(proxy, req, watched)
			if usedDelta != c.wantDelta {
				t.Fatalf("usedDelta = %v, want %v", usedDelta, c.wantDelta)
			}
			if len(removed) != 0 {
				t.Fatalf("unexpected removed routes: %v", removed)
			}
			got := sets.New[string]()
			for _, r := range routes {
				got.Insert(r.Name)
			}
			if !got.Equals(c.wantRoutes) {
				t.Fatalf("got routes %v, want %v", got, c.wantRoutes)
			}
		})
	}

	t.Run("feature flag off falls back to a full rebuild", func(t *testing.T) {
		test.SetForTest(t, &features.EnableDeltaRDS, false)
		req := &model.PushRequest{
			Push: cg.PushContext(),
			ConfigsUpdated: sets.New(model.ConfigKey{
				Kind: kind.ServiceEntry, Name: "svc-a.default.svc.cluster.local", Namespace: "default",
			}),
		}
		routes, _, _, usedDelta := cg.ConfigGen.BuildDeltaHTTPRoutes(proxy, req, watched)
		if usedDelta {
			t.Fatalf("expected usedDelta=false when feature flag is disabled")
		}
		if len(routes) != 2 {
			t.Fatalf("expected all watched routes rebuilt, got %d", len(routes))
		}
	})

	t.Run("waypoint virtual service update selects routes backed by its egress listener", func(t *testing.T) {
		waypoint := cg.SetupProxy(&model.Proxy{Type: model.Waypoint, ConfigNamespace: "default"})
		routes, _, _, usedDelta := cg.ConfigGen.BuildDeltaHTTPRoutes(waypoint, &model.PushRequest{
			Push: cg.PushContext(),
			ConfigsUpdated: sets.New(model.ConfigKey{
				Kind: kind.VirtualService, Name: virtualServiceA.Name, Namespace: virtualServiceA.Namespace,
			}),
		}, watched)
		if !usedDelta {
			t.Fatal("expected a delta response")
		}
		got := sets.New[string]()
		for _, route := range routes {
			got.Insert(route.Name)
		}
		// Waypoints have a single catch-all egress listener, so every watched route resolves to
		// that listener and is rebuilt when one of its VirtualServices changes.
		if !got.Equals(sets.New("8080", "9090")) {
			t.Fatalf("got routes %v, want [8080 9090]", got)
		}
	})

	t.Run("deleted virtual service is selected from the previous scope", func(t *testing.T) {
		previous := NewConfigGenTest(t, TestOptions{
			Services:       services,
			ConfigPointers: []*config.Config{sidecarConfig, virtualServiceA},
		})
		previousProxy := previous.SetupProxy(&model.Proxy{ConfigNamespace: "default"})
		current := NewConfigGenTest(t, TestOptions{
			Services:       services,
			ConfigPointers: []*config.Config{sidecarConfig},
		})
		proxy := current.SetupProxy(&model.Proxy{ConfigNamespace: "default"})
		proxy.PrevSidecarScope = previousProxy.SidecarScope

		routes, _, _, usedDelta := current.ConfigGen.BuildDeltaHTTPRoutes(proxy, &model.PushRequest{
			Push: current.PushContext(),
			ConfigsUpdated: sets.New(model.ConfigKey{
				Kind: kind.VirtualService, Name: virtualServiceA.Name, Namespace: virtualServiceA.Namespace,
			}),
		}, watched)
		if !usedDelta {
			t.Fatal("expected a delta response")
		}
		got := sets.New[string]()
		for _, route := range routes {
			got.Insert(route.Name)
		}
		if !got.Equals(sets.New("8080")) {
			t.Fatalf("got routes %v, want [8080]", got)
		}
	})
}

func TestBuildDeltaHTTPRoutesGateway(t *testing.T) {
	gatewayA := &config.Config{
		Meta: config.Meta{
			Name:             "gw-a",
			Namespace:        "default",
			GroupVersionKind: gvk.Gateway,
		},
		Spec: &networking.Gateway{
			Selector: map[string]string{"istio": "ingressgateway"},
			Servers: []*networking.Server{{
				Hosts: []string{"a.example.com"},
				Port:  &networking.Port{Name: "http-a", Number: 80, Protocol: "HTTP"},
			}},
		},
	}
	gatewayB := &config.Config{
		Meta: config.Meta{
			Name:             "gw-b",
			Namespace:        "default",
			GroupVersionKind: gvk.Gateway,
		},
		Spec: &networking.Gateway{
			Selector: map[string]string{"istio": "ingressgateway"},
			Servers: []*networking.Server{{
				Hosts: []string{"b.example.com"},
				Port:  &networking.Port{Name: "http-b", Number: 8080, Protocol: "HTTP"},
			}},
		},
	}
	virtualServiceA := &config.Config{
		Meta: config.Meta{
			Name:             "vs-a",
			Namespace:        "default",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &networking.VirtualService{
			Hosts:    []string{"a.example.com"},
			Gateways: []string{"gw-a"},
			Http: []*networking.HTTPRoute{{
				Route: []*networking.HTTPRouteDestination{{
					Destination: &networking.Destination{Host: "svc-a.default.svc.cluster.local"},
				}},
			}},
		},
	}
	virtualServiceB := &config.Config{
		Meta: config.Meta{
			Name:             "vs-b",
			Namespace:        "default",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &networking.VirtualService{
			Hosts:    []string{"b.example.com"},
			Gateways: []string{"gw-b"},
			Http: []*networking.HTTPRoute{{
				Route: []*networking.HTTPRouteDestination{{
					Destination: &networking.Destination{Host: "svc-b.default.svc.cluster.local"},
				}},
			}},
		},
	}

	services := []*model.Service{
		buildHTTPService("svc-a.default.svc.cluster.local", visibility.Public, wildcardIPv4, "default", 8080),
		buildHTTPService("svc-b.default.svc.cluster.local", visibility.Public, wildcardIPv4, "default", 9090),
	}

	cg := NewConfigGenTest(t, TestOptions{
		Services:       services,
		ConfigPointers: []*config.Config{gatewayA, gatewayB, virtualServiceA, virtualServiceB},
	})
	test.SetForTest(t, &features.EnableDeltaRDS, true)
	gatewayLabels := map[string]string{"istio": "ingressgateway"}
	proxy := cg.SetupProxy(&model.Proxy{
		Type:            model.Router,
		ConfigNamespace: "default",
		Labels:          gatewayLabels,
		Metadata:        &model.NodeMetadata{Labels: gatewayLabels},
	})
	watched := &model.WatchedResource{ResourceNames: sets.New("http.80", "http.8080")}

	cases := []struct {
		name       string
		cfgs       sets.Set[model.ConfigKey]
		wantDelta  bool
		wantRoutes sets.String
	}{
		{
			name:       "gateway update falls back to a full rebuild",
			cfgs:       sets.New(model.ConfigKey{Kind: kind.Gateway, Name: "gw-a", Namespace: "default"}),
			wantDelta:  false,
			wantRoutes: sets.New("http.80", "http.8080"),
		},
		{
			name:       "virtual service update affects only routes for gateways it's attached to",
			cfgs:       sets.New(model.ConfigKey{Kind: kind.VirtualService, Name: "vs-b", Namespace: "default"}),
			wantDelta:  true,
			wantRoutes: sets.New("http.8080"),
		},
		{
			name:       "service entry falls back to a full rebuild",
			cfgs:       sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: "svc-a.default.svc.cluster.local", Namespace: "default"}),
			wantDelta:  false,
			wantRoutes: sets.New("http.80", "http.8080"),
		},
		{
			name:       "unmapped kind falls back to a full rebuild",
			cfgs:       sets.New(model.ConfigKey{Kind: kind.DestinationRule, Name: "dr-a", Namespace: "default"}),
			wantDelta:  false,
			wantRoutes: sets.New("http.80", "http.8080"),
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := &model.PushRequest{Push: cg.PushContext(), ConfigsUpdated: c.cfgs}
			routes, removed, _, usedDelta := cg.ConfigGen.BuildDeltaHTTPRoutes(proxy, req, watched)
			if usedDelta != c.wantDelta {
				t.Fatalf("usedDelta = %v, want %v", usedDelta, c.wantDelta)
			}
			if len(removed) != 0 {
				t.Fatalf("unexpected removed routes: %v", removed)
			}
			got := sets.New[string]()
			for _, r := range routes {
				got.Insert(r.Name)
			}
			if !got.Equals(c.wantRoutes) {
				t.Fatalf("got routes %v, want %v", got, c.wantRoutes)
			}
		})
	}

	t.Run("route no longer present in merged gateway preserves draining RDS resource", func(t *testing.T) {
		// http.9090 is watched but no current gateway server maps to it (e.g. the gateway
		// that used to own it was deleted); PrevMergedGateway does not track ServersByRouteName,
		// so it must be conservatively treated as affected whenever anything changes. Uses a
		// VirtualService update, since Gateway-kind updates are no longer delta-eligible and
		// always fall back to a full rebuild before reaching this logic.
		req := &model.PushRequest{
			Push: cg.PushContext(),
			ConfigsUpdated: sets.New(model.ConfigKey{
				Kind: kind.VirtualService, Name: "vs-a", Namespace: "default",
			}),
		}
		watchedWithDeletedRoute := &model.WatchedResource{ResourceNames: sets.New("http.80", "http.8080", "http.9090")}
		routes, removed, _, usedDelta := cg.ConfigGen.BuildDeltaHTTPRoutes(proxy, req, watchedWithDeletedRoute)
		if !usedDelta {
			t.Fatal("expected a delta response")
		}
		// The incremental generator leaves http.9090 unchanged while its listener
		// drains. The full-response fallback computes removals separately in pushDeltaXds.
		if len(removed) != 0 {
			t.Fatalf("got removed routes %v, want none while the old listener drains", removed)
		}
		got := sets.New[string]()
		for _, r := range routes {
			got.Insert(r.Name)
		}
		if !got.Equals(sets.New("http.80")) {
			t.Fatalf("got routes %v, want [http.80]", got)
		}
	})

	t.Run("feature flag off falls back to a full rebuild", func(t *testing.T) {
		test.SetForTest(t, &features.EnableDeltaRDS, false)
		req := &model.PushRequest{
			Push: cg.PushContext(),
			ConfigsUpdated: sets.New(model.ConfigKey{
				Kind: kind.Gateway, Name: "gw-a", Namespace: "default",
			}),
		}
		routes, _, _, usedDelta := cg.ConfigGen.BuildDeltaHTTPRoutes(proxy, req, watched)
		if usedDelta {
			t.Fatalf("expected usedDelta=false when feature flag is disabled")
		}
		if len(routes) != 2 {
			t.Fatalf("expected all watched routes rebuilt, got %d", len(routes))
		}
	})
}

// A VirtualService can route to a different port than its Sidecar egress listener.
// The route's destination cluster must be imported without exposing additional
// services or ports on the listener.
func TestSidecarVirtualServiceDestinationPorts(t *testing.T) {
	for _, namespace := range []string{"default", "other"} {
		for _, tt := range []struct {
			name          string
			backendPorts  []int
			importBackend bool
		}{
			{name: "single port", backendPorts: []int{8080}},
			{name: "multiple ports", backendPorts: []int{8080, 9090}},
			{name: "includes listener port", backendPorts: []int{80, 8080, 9090}},
			{name: "merge with direct import", backendPorts: []int{80, 8080, 9090}, importBackend: true},
		} {
			t.Run(namespace+"/"+tt.name, func(t *testing.T) {
				backend := &model.Service{
					Hostname:       "backend.example.com",
					DefaultAddress: "10.0.0.2",
					Attributes:     model.ServiceAttributes{Name: "backend", Namespace: namespace},
				}
				for _, port := range tt.backendPorts {
					backend.Ports = append(backend.Ports, &model.Port{
						Name: fmt.Sprintf("http-%d", port), Port: port, Protocol: protocol.HTTP,
					})
				}
				cg := NewConfigGenTest(t, TestOptions{
					Services: []*model.Service{
						{
							Hostname:       "frontend.example.com",
							DefaultAddress: "10.0.0.1",
							Attributes:     model.ServiceAttributes{Name: "frontend", Namespace: "default"},
							Ports: model.PortList{
								{Name: "http", Port: 80, Protocol: protocol.HTTP},
								{Name: "http-unused", Port: 9090, Protocol: protocol.HTTP},
							},
						},
						backend,
					},
					ConfigTemplateInput: tt.importBackend,
					ConfigString: `
apiVersion: networking.istio.io/v1
kind: Sidecar
metadata:
  name: default
  namespace: default
spec:
  egress:
  - port:
      number: 80
      name: http
      protocol: HTTP
    hosts:
    - "*/frontend.example.com"
{{ if . }}
    - "*/backend.example.com"
{{ end }}
---
apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: frontend
  namespace: default
spec:
  hosts:
  - frontend.example.com
  http:
  - route:
    - destination:
        host: backend.example.com
        port:
          number: 8080
`,
				})
				proxy := cg.SetupProxy(&model.Proxy{ConfigNamespace: "default"})
				const destinationCluster = "outbound|8080||backend.example.com"
				foundRoute := false
				for _, rc := range cg.Routes(proxy) {
					for _, vh := range rc.VirtualHosts {
						if vh.Name == "frontend.example.com:80" {
							assert.Equal(t, len(vh.Routes), 1)
							assert.Equal(t, vh.Routes[0].GetRoute().GetCluster(), destinationCluster)
							foundRoute = true
						}
					}
				}
				assert.Equal(t, foundRoute, true)
				clusters := xdstest.ExtractClusters(cg.Clusters(proxy))
				if clusters[destinationCluster] == nil {
					t.Errorf("HTTP route references missing cluster %s", destinationCluster)
				}
				assert.Equal(t, clusters["outbound|80||backend.example.com"] != nil, tt.importBackend)
				assert.Equal(t, clusters["outbound|9090||backend.example.com"] == nil, true)
				assert.Equal(t, clusters["outbound|9090||frontend.example.com"] == nil, true)
				for _, svc := range proxy.SidecarScope.EgressListeners[0].Services() {
					assert.Equal(t, len(svc.Ports), 1)
					assert.Equal(t, svc.Ports[0].Port, 80)
				}
			})
		}
	}
}

// TestSidecarRouteCacheEgressProxy verifies that workloads with the same imports but different outbound
// traffic policies do not share cached routes.
func TestSidecarRouteCacheEgressProxy(t *testing.T) {
	const egressProxyFmt = `
  outboundTrafficPolicy:
    mode: ALLOW_ANY
    egressProxy:
      host: %s
      port:
        number: 8080`
	sidecarFunc := func(name, spec string) string {
		return fmt.Sprintf(`---
apiVersion: networking.istio.io/v1
kind: Sidecar
metadata:
  name: %s
  namespace: reviews
spec:%s
`, name, spec)
	}
	selectorFunc := func(app string) string {
		return fmt.Sprintf(`
  workloadSelector:
    labels:
      app: %s`, app)
	}
	sidecars := sidecarFunc("app-proxy", selectorFunc("app-proxy")+fmt.Sprintf(egressProxyFmt, "app.example.com")) +
		sidecarFunc("shared-proxy", selectorFunc("shared-proxy")+fmt.Sprintf(egressProxyFmt, "shared.example.com")) +
		sidecarFunc("shared-proxy-2", selectorFunc("shared-proxy-2")+fmt.Sprintf(egressProxyFmt, "shared.example.com")) +
		sidecarFunc("passthrough", selectorFunc("passthrough")+`
  outboundTrafficPolicy:
    mode: ALLOW_ANY`)

	cg := NewConfigGenTest(t, TestOptions{
		Services: []*model.Service{
			buildHTTPService("app.example.com", visibility.Public, "10.0.0.1", "app", 8080),
			buildHTTPService("shared.example.com", visibility.Public, "10.0.0.2", "shared", 8080),
		},
		ConfigString: sidecars,
	})
	cg.ConfigGen.Cache = model.NewXdsCache()
	req := &model.PushRequest{Push: cg.PushContext(), Start: time.Now()}
	catchAllFunc := func(app string) string {
		proxy := cg.SetupProxy(&model.Proxy{ConfigNamespace: "reviews", Labels: map[string]string{"app": app}})
		resources, _ := cg.ConfigGen.BuildHTTPRoutes(proxy, req, []string{"8080"})
		require.Len(t, resources, 1)
		rc := &route.RouteConfiguration{}
		require.NoError(t, resources[0].Resource.UnmarshalTo(rc))
		for _, vh := range rc.VirtualHosts {
			if vh.Name == util.Passthrough {
				return vh.Routes[0].GetRoute().GetCluster()
			}
		}
		return ""
	}
	require.Equal(t, "outbound|8080||app.example.com", catchAllFunc("app-proxy"))
	require.Equal(t, "outbound|8080||shared.example.com", catchAllFunc("shared-proxy"))
	require.Equal(t, util.PassthroughCluster, catchAllFunc("passthrough"))
	require.Len(t, cg.ConfigGen.Cache.Keys(model.RDSType), 3)

	// Workloads with the same effective policy still share an entry.
	require.Equal(t, "outbound|8080||shared.example.com", catchAllFunc("shared-proxy-2"))
	require.Len(t, cg.ConfigGen.Cache.Keys(model.RDSType), 3)

	// Sniffed routes have no catch-all virtual host, so they are shared regardless of the outbound policy.
	cg.ConfigGen.Cache = model.NewXdsCache()
	var sniffed *route.RouteConfiguration
	for _, app := range []string{"app-proxy", "shared-proxy", "passthrough"} {
		proxy := cg.SetupProxy(&model.Proxy{ConfigNamespace: "reviews", Labels: map[string]string{"app": app}})
		resources, _ := cg.ConfigGen.BuildHTTPRoutes(proxy, req, []string{"app.example.com:8080"})
		require.Len(t, resources, 1)
		rc := &route.RouteConfiguration{}
		require.NoError(t, resources[0].Resource.UnmarshalTo(rc))
		require.Len(t, rc.VirtualHosts, 1)
		require.Equal(t, "app.example.com:8080", rc.VirtualHosts[0].Name)
		if sniffed == nil {
			sniffed = rc
		}
		require.True(t, proto.Equal(sniffed, rc))
		require.Len(t, cg.ConfigGen.Cache.Keys(model.RDSType), 1)
	}
}

// TestSidecarRouteCacheEgressProxyUpdate verifies that changing only the egress proxy of a Sidecar does not
// leave the workload with the previously cached route. Cached routes do not depend on the Sidecar, so the
// update does not evict them.
func TestSidecarRouteCacheEgressProxyUpdate(t *testing.T) {
	cache := model.NewXdsCache()
	catchAllFunc := func(egressHost string) string {
		cg := NewConfigGenTest(t, TestOptions{
			Services: []*model.Service{
				buildHTTPService("old.example.com", visibility.Public, "10.0.0.1", "old", 8080),
				buildHTTPService("new.example.com", visibility.Public, "10.0.0.2", "new", 8080),
			},
			ConfigString: fmt.Sprintf(`
apiVersion: networking.istio.io/v1
kind: Sidecar
metadata:
  name: default
  namespace: reviews
spec:
  outboundTrafficPolicy:
    mode: ALLOW_ANY
    egressProxy:
      host: %s
      port:
        number: 8080
`, egressHost),
		})
		cg.ConfigGen.Cache = cache
		proxy := cg.SetupProxy(&model.Proxy{ConfigNamespace: "reviews"})
		req := &model.PushRequest{Push: cg.PushContext(), Start: time.Now()}
		resources, _ := cg.ConfigGen.BuildHTTPRoutes(proxy, req, []string{"8080"})
		require.Len(t, resources, 1)
		rc := &route.RouteConfiguration{}
		require.NoError(t, resources[0].Resource.UnmarshalTo(rc))
		for _, vh := range rc.VirtualHosts {
			if vh.Name == util.Passthrough {
				return vh.Routes[0].GetRoute().GetCluster()
			}
		}
		return ""
	}

	require.Equal(t, "outbound|8080||old.example.com", catchAllFunc("old.example.com"))
	require.Len(t, cache.Keys(model.RDSType), 1)

	// Invalidate the cache the same way a push for the Sidecar update does.
	cache.Clear(sets.New(model.ConfigKey{Kind: kind.Sidecar, Name: "default", Namespace: "reviews"}))
	require.Equal(t, "outbound|8080||new.example.com", catchAllFunc("new.example.com"))
}
