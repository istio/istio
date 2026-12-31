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
	"log"
	"net/netip"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	listener "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	hcm "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	tcp "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/tcp_proxy/v3"
	tls "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	tracing "github.com/envoyproxy/go-control-plane/envoy/type/tracing/v3"
	xdstype "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/durationpb"
	wrappers "google.golang.org/protobuf/types/known/wrapperspb"

	extensions "istio.io/api/extensions/v1alpha1"
	"istio.io/api/label"
	meshconfig "istio.io/api/mesh/v1alpha1"
	networking "istio.io/api/networking/v1alpha3"
	security "istio.io/api/security/v1beta1"
	telemetry "istio.io/api/telemetry/v1alpha1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	istionetworking "istio.io/istio/pilot/pkg/networking"
	"istio.io/istio/pilot/pkg/networking/core/listenertest"
	"istio.io/istio/pilot/pkg/networking/util"
	"istio.io/istio/pilot/pkg/serviceregistry/provider"
	xdsfilters "istio.io/istio/pilot/pkg/xds/filters"
	"istio.io/istio/pilot/test/xdstest"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/mesh"
	"istio.io/istio/pkg/config/protocol"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/xds"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/protomarshal"
	"istio.io/istio/pkg/util/sets"
	"istio.io/istio/pkg/wellknown"
)

const (
	wildcardIPv4 = "0.0.0.0"
	wildcardIPv6 = "::"
)

func getProxy() *model.Proxy {
	pr := &model.Proxy{
		Type:        model.SidecarProxy,
		IPAddresses: []string{"1.1.1.1"},
		ID:          "v0.default",
		DNSDomain:   "default.example.org",
		Metadata: &model.NodeMetadata{
			Namespace: "not-default",
		},
		ConfigNamespace: "not-default",
	}
	pr.DiscoverIPMode()
	return pr
}

func getIPv6Proxy() *model.Proxy {
	pr := &model.Proxy{
		Type:        model.SidecarProxy,
		IPAddresses: []string{"2001:1::1"},
		Metadata: &model.NodeMetadata{
			Namespace: "not-default",
		},
		ConfigNamespace: "not-default",
	}
	return pr
}

var (
	tnow        = time.Now()
	proxyHTTP10 = model.Proxy{
		Type:        model.SidecarProxy,
		IPAddresses: []string{"1.1.1.1"},
		ID:          "v0.default",
		DNSDomain:   "default.example.org",
		Metadata: &model.NodeMetadata{
			Namespace: "not-default",
			HTTP10:    "1",
		},
		ConfigNamespace: "not-default",
	}
	// this proxy is a dual stack proxy which holds ipv4 and ipv6 addresses
	dualStackProxy = model.Proxy{
		Type:        model.SidecarProxy,
		IPAddresses: []string{"1.1.1.1", "1111:2222::1"},
		ID:          "v0.default",
		DNSDomain:   "default.example.org",
		Metadata: &model.NodeMetadata{
			Namespace: "not-default",
		},
		ConfigNamespace: "not-default",
	}
	proxyGateway = model.Proxy{
		Type:            model.Router,
		IPAddresses:     []string{"1.1.1.1"},
		ID:              "v0.default",
		DNSDomain:       "default.example.org",
		Labels:          proxyGatewayMetadata.Labels,
		Metadata:        &proxyGatewayMetadata,
		ConfigNamespace: "not-default",
	}
	proxyGatewayMetadata = model.NodeMetadata{
		Namespace: "not-default",
		Labels: map[string]string{
			"istio": "ingressgateway",
		},
	}
	virtualServiceSpec = &networking.VirtualService{
		Hosts:    []string{"test.com"},
		Gateways: []string{"mesh"},
		Tcp: []*networking.TCPRoute{
			{
				Match: []*networking.L4MatchAttributes{
					{
						DestinationSubnets: []string{"10.10.0.0/24"},
						Port:               8080,
					},
				},
				Route: []*networking.RouteDestination{
					{
						Destination: &networking.Destination{
							Host: "test.org",
							Port: &networking.PortSelector{
								Number: 80,
							},
						},
						Weight: 100,
					},
				},
			},
		},
	}
)

func TestInboundListenerConfig(t *testing.T) {
	for _, p := range []*model.Proxy{getProxy(), &proxyHTTP10, &dualStackProxy} {
		t.Run("multiple services", func(t *testing.T) {
			testInboundListenerConfig(t, p,
				buildServiceWithPort("test1.com", 15021, protocol.HTTP, tnow.Add(1*time.Second)),
				buildService("test2.com", wildcardIPv4, "unknown", tnow),
				buildService("test3.com", wildcardIPv4, protocol.HTTP, tnow.Add(2*time.Second)))
		})
		t.Run("no service", func(t *testing.T) {
			testInboundListenerConfigWithoutService(t, p)
		})
		t.Run("sidecar", func(t *testing.T) {
			testInboundListenerConfigWithSidecar(t, p,
				buildService("test.com", wildcardIPv4, protocol.HTTP, tnow))
		})
		t.Run("sidecar with service", func(t *testing.T) {
			testInboundListenerConfigWithSidecarWithoutServices(t, p)
		})
	}

	t.Run("services target port conflict with static listener", func(t *testing.T) {
		p := getProxy()
		p.Metadata.EnvoyStatusPort = 15021
		testInboundListenerConfigWithConflictPort(t, p,
			buildServiceWithPort("test1.com", 15021, protocol.HTTP, tnow.Add(1*time.Second)),
			buildService("test2.com", wildcardIPv4, "unknown", tnow),
			buildService("test3.com", wildcardIPv4, protocol.HTTP, tnow.Add(2*time.Second)))
	})

	t.Run("sidecar conflict port", func(t *testing.T) {
		p := getProxy()
		p.Metadata.EnvoyStatusPort = 15021
		p.Metadata.EnvoyPrometheusPort = 15090
		testInboundListenerConfigWithSidecarConflictPort(t, p,
			buildService("test.com", wildcardIPv4, protocol.HTTP, tnow))
	})

	t.Run("secure metrics port conflict", func(t *testing.T) {
		p := getProxy()
		p.Metadata.EnvoySecureMetricsPort = 15091
		testInboundListenerConfigWithConflictPort(t, p,
			buildServiceWithPort("test1.com", 15091, protocol.HTTP, tnow.Add(1*time.Second)),
			buildService("test2.com", wildcardIPv4, protocol.HTTP, tnow.Add(2*time.Second)))
	})

	t.Run("secure merged metrics port conflict", func(t *testing.T) {
		p := getProxy()
		p.Metadata.EnvoySecureMergedMetricsPort = 15092
		testInboundListenerConfigWithConflictPort(t, p,
			buildServiceWithPort("test1.com", 15092, protocol.HTTP, tnow.Add(1*time.Second)),
			buildService("test2.com", wildcardIPv4, protocol.HTTP, tnow.Add(2*time.Second)))
	})

	t.Run("grpc", func(t *testing.T) {
		testInboundListenerConfigWithGrpc(t, getProxy(),
			buildService("test1.com", wildcardIPv4, protocol.GRPC, tnow.Add(1*time.Second)))
	})

	t.Run("merge sidecar ingress ports and service ports", func(t *testing.T) {
		test.SetForTest(t, &features.EnableSidecarServiceInboundListenerMerge, true)
		testInboundListenerConfigWithSidecarIngressPortMergeServicePort(t, getProxy(),
			buildServiceWithPort("test1.com", 80, protocol.HTTP, tnow.Add(1*time.Second)))
	})
	t.Run("merge sidecar ingress and service ports, same port in both sidecar and service", func(t *testing.T) {
		test.SetForTest(t, &features.EnableSidecarServiceInboundListenerMerge, true)
		testInboundListenerConfigWithSidecar(t, getProxy(),
			buildService("test.com", wildcardIPv4, protocol.HTTP, tnow))
	})

	t.Run("wasm, stats, authz", func(t *testing.T) {
		tcp := buildService("tcp.example.com", wildcardIPv4, protocol.TCP, tnow)
		tcp.Ports[0].Port = 1234
		tcp.Ports[0].Name = "tcp"
		services := []*model.Service{
			tcp,
			buildService("http.example.com", wildcardIPv4, protocol.HTTP, tnow),
		}
		mc := mesh.DefaultMeshConfig()
		mc.ExtensionProviders = append(mc.ExtensionProviders, &meshconfig.MeshConfig_ExtensionProvider{
			Name: "extauthz",
			Provider: &meshconfig.MeshConfig_ExtensionProvider_EnvoyExtAuthzGrpc{
				EnvoyExtAuthzGrpc: &meshconfig.MeshConfig_ExtensionProvider_EnvoyExternalAuthorizationGrpcProvider{
					Service: "default/http.example.com",
					Port:    8080,
				},
			},
		})
		o := TestOptions{
			Services:   services,
			MeshConfig: mc,
			Configs:    filterTestConfigs,
		}

		httpFilters := []string{
			xdsfilters.MxFilterName,
			// Ext auth makes 2 filters
			wellknown.HTTPRoleBasedAccessControl,
			wellknown.HTTPExternalAuthorization,
			"extensions.istio.io/trafficextension/istio-system.extension-wasm-authn",
			"extensions.istio.io/trafficextension/istio-system.extension-lua-authn",
			"extensions.istio.io/trafficextension/istio-system.extension-wasm-authz",
			"extensions.istio.io/trafficextension/istio-system.extension-lua-authz",
			wellknown.HTTPRoleBasedAccessControl,
			"extensions.istio.io/trafficextension/istio-system.extension-wasm-stats",
			wellknown.HTTPGRPCStats,
			xdsfilters.Fault.Name,
			xdsfilters.Cors.Name,
			xds.StatsFilterName,
			wellknown.Router,
		}
		httpNetworkFilters := []string{
			xdsfilters.MxFilterName,
			"extensions.istio.io/trafficextension/istio-system.extension-wasm-network-authn",
			"extensions.istio.io/trafficextension/istio-system.extension-wasm-network-authz",
			"extensions.istio.io/trafficextension/istio-system.extension-wasm-network-stats",
			wellknown.HTTPConnectionManager,
		}
		tcpNetworkFilters := []string{
			xdsfilters.MxFilterName,
			// Ext auth makes 2 filters
			wellknown.RoleBasedAccessControl,
			wellknown.ExternalAuthorization,
			"extensions.istio.io/trafficextension/istio-system.extension-wasm-network-authn",
			"extensions.istio.io/trafficextension/istio-system.extension-wasm-network-authz",
			wellknown.RoleBasedAccessControl,
			"extensions.istio.io/trafficextension/istio-system.extension-wasm-network-stats",
			xds.StatsFilterName,
			wellknown.TCPProxy,
		}
		cg := NewConfigGenTest(t, o)
		p := getProxy()
		for _, s := range o.Services {
			i := &model.ServiceInstance{
				Service: s,
				Endpoint: &model.IstioEndpoint{
					Addresses:    []string{"1.1.1.1"},
					EndpointPort: uint32(s.Ports[0].Port),
				},
				ServicePort: s.Ports[0],
			}
			cg.MemRegistry.AddInstance(i)
		}
		listeners := cg.Listeners(cg.SetupProxy(p))
		xdstest.ValidateListeners(t, listeners)
		l := xdstest.ExtractListener(model.VirtualInboundListenerName, listeners)
		verifyInboundFilterChains(t, l, httpFilters, httpNetworkFilters, tcpNetworkFilters)
		// verifyInboundFilterChains only checks the passthrough. Ensure the main filters get created as expected, too.
		listenertest.VerifyListener(t, l, listenertest.ListenerTest{
			FilterChains: []listenertest.FilterChainTest{
				{
					Name:           "0.0.0.0_8080",
					Type:           listenertest.MTLSHTTP,
					HTTPFilters:    httpFilters,
					NetworkFilters: httpNetworkFilters,
					TotalMatch:     true,
				},
				{
					Name:           "0.0.0.0_8080",
					Type:           listenertest.PlainTCP,
					HTTPFilters:    httpFilters,
					NetworkFilters: httpNetworkFilters,
					TotalMatch:     true,
				},
				{
					Name:           "0.0.0.0_1234",
					Type:           listenertest.StandardTLS,
					HTTPFilters:    []string{},
					NetworkFilters: tcpNetworkFilters,
					TotalMatch:     true,
				},
				{
					Name:           "0.0.0.0_1234",
					Type:           listenertest.PlainTCP,
					HTTPFilters:    []string{},
					NetworkFilters: tcpNetworkFilters,
					TotalMatch:     true,
				},
			},
		})

		// test instance with multiple addresses
		cg = NewConfigGenTest(t, o)
		p = getProxy()
		for _, s := range o.Services {
			i := &model.ServiceInstance{
				Service: s,
				Endpoint: &model.IstioEndpoint{
					Addresses:    []string{"1.1.1.1", "2001:1::1"},
					EndpointPort: uint32(s.Ports[0].Port),
				},
				ServicePort: s.Ports[0],
			}
			cg.MemRegistry.AddInstance(i)
		}
		listeners = cg.Listeners(cg.SetupProxy(p))
		xdstest.ValidateListeners(t, listeners)
		l = xdstest.ExtractListener(model.VirtualInboundListenerName, listeners)
		verifyInboundFilterChains(t, l, httpFilters, httpNetworkFilters, tcpNetworkFilters)
		// verifyInboundFilterChains only checks the passthrough. Ensure the main filters get created as expected, too.
		listenertest.VerifyListener(t, l, listenertest.ListenerTest{
			FilterChains: []listenertest.FilterChainTest{
				{
					Name:           "0.0.0.0_8080",
					Type:           listenertest.MTLSHTTP,
					HTTPFilters:    httpFilters,
					NetworkFilters: httpNetworkFilters,
					TotalMatch:     true,
				},
				{
					Name:           "0.0.0.0_8080",
					Type:           listenertest.PlainTCP,
					HTTPFilters:    httpFilters,
					NetworkFilters: httpNetworkFilters,
					TotalMatch:     true,
				},
				{
					Name:           "0.0.0.0_1234",
					Type:           listenertest.StandardTLS,
					HTTPFilters:    []string{},
					NetworkFilters: tcpNetworkFilters,
					TotalMatch:     true,
				},
				{
					Name:           "0.0.0.0_1234",
					Type:           listenertest.PlainTCP,
					HTTPFilters:    []string{},
					NetworkFilters: tcpNetworkFilters,
					TotalMatch:     true,
				},
			},
		})
	})
}

func TestBuildListener_FactoryKey(t *testing.T) {
	test.SetForTest(t, &features.EnableHBONESend, true)
	test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
	test.SetForTest(t, &features.EnableAmbientWaypointMultiNetwork, true)
	cg := NewConfigGenTest(t, TestOptions{})

	waypoint := cg.SetupProxy(&model.Proxy{
		Type:            model.Waypoint,
		ConfigNamespace: "not-default",
		Labels: map[string]string{
			label.GatewayManaged.Name: constants.ManagedGatewayMeshControllerLabel,
		},
	})
	expectedCounts := map[string]int{
		"connect_terminate":       3,
		"inner_connect_originate": 1,
	}
	listeners := cg.Listeners(waypoint)

	if len(listeners) == 0 {
		t.Fatal("missing listeners")
	}
	names := sets.String{}
	for _, l := range listeners {
		names.Insert(l.Name)
		count := expectedCounts[l.Name]
		text := l.String()
		assert.Equal(t, strings.Count(text, `factory_key:"istio.hashable_string"`), count)
	}

	for k := range expectedCounts {
		if !names.Contains(k) {
			t.Errorf("no listener for count, %s", k)
		}
	}
}

func TestOutboundListenerConflict_HTTPWithCurrentUnknown(t *testing.T) {
	// The oldest service port is unknown.  We should encounter conflicts when attempting to add the HTTP ports. Purposely
	// storing the services out of time order to test that it's being sorted properly.
	testOutboundListenerConflict(t,
		buildService("test1.com", wildcardIPv4, protocol.HTTP, tnow.Add(1*time.Second)),
		buildService("test2.com", wildcardIPv4, "unknown", tnow),
		buildService("test3.com", wildcardIPv4, protocol.HTTP, tnow.Add(2*time.Second)))
}

func TestOutboundListenerConflict_WellKnowPorts(t *testing.T) {
	// The oldest service port is unknown.  We should encounter conflicts when attempting to add the HTTP ports. Purposely
	// storing the services out of time order to test that it's being sorted properly.
	testOutboundListenerConflict(t,
		buildServiceWithPort("test1.com", 3306, protocol.HTTP, tnow.Add(1*time.Second)),
		buildServiceWithPort("test2.com", 3306, protocol.MySQL, tnow))
	testOutboundListenerConflict(t,
		buildServiceWithPort("test1.com", 9999, protocol.HTTP, tnow.Add(1*time.Second)),
		buildServiceWithPort("test2.com", 9999, protocol.MySQL, tnow))
}

func TestOutboundListenerConflict_TCPWithCurrentUnknown(t *testing.T) {
	// The oldest service port is unknown.  We should encounter conflicts when attempting to add the HTTP ports. Purposely
	// storing the services out of time order to test that it's being sorted properly.
	testOutboundListenerConflict(t,
		buildService("test1.com", wildcardIPv4, protocol.TCP, tnow.Add(1*time.Second)),
		buildService("test2.com", wildcardIPv4, "unknown", tnow),
		buildService("test3.com", wildcardIPv4, protocol.TCP, tnow.Add(2*time.Second)))
}

func TestOutboundListenerConflict_UnknownWithCurrentTCP(t *testing.T) {
	// The oldest service port is TCP.  We should encounter conflicts when attempting to add the HTTP ports. Purposely
	// storing the services out of time order to test that it's being sorted properly.
	testOutboundListenerConflict(t,
		buildService("test1.com", wildcardIPv4, "unknown", tnow.Add(1*time.Second)),
		buildService("test2.com", wildcardIPv4, protocol.TCP, tnow),
		buildService("test3.com", wildcardIPv4, "unknown", tnow.Add(2*time.Second)))
}

func TestOutboundListenerConflict_UnknownWithCurrentHTTP(t *testing.T) {
	// The oldest service port is Auto.  We should encounter conflicts when attempting to add the HTTP ports. Purposely
	// storing the services out of time order to test that it's being sorted properly.
	testOutboundListenerConflict(t,
		buildService("test1.com", wildcardIPv4, "unknown", tnow.Add(1*time.Second)),
		buildService("test2.com", wildcardIPv4, protocol.HTTP, tnow),
		buildService("test3.com", wildcardIPv4, "unknown", tnow.Add(2*time.Second)))
}

func TestOutboundListenerRoute(t *testing.T) {
	testOutboundListenerRoute(t,
		buildService("test1.com", "1.2.3.4", "unknown", tnow.Add(1*time.Second)),
		buildService("test2.com", "2.3.4.5", protocol.HTTP, tnow),
		buildService("test3.com", "3.4.5.6", "unknown", tnow.Add(2*time.Second)))
}

func TestOutboundListenerConfig_WithSidecar(t *testing.T) {
	// Add a service and verify it's config
	services := []*model.Service{
		buildService("test1.com", wildcardIPv4, protocol.HTTP, tnow.Add(1*time.Second)),
		buildService("test2.com", wildcardIPv4, protocol.TCP, tnow),
		buildService("test3.com", wildcardIPv4, "unknown", tnow.Add(2*time.Second)),
	}
	service4 := &model.Service{
		CreationTime:   tnow.Add(1 * time.Second),
		Hostname:       host.Name("test4.com"),
		DefaultAddress: wildcardIPv4,
		Ports: model.PortList{
			&model.Port{
				Name:     "udp",
				Port:     9000,
				Protocol: protocol.GRPC,
			},
		},
		Resolution: model.Passthrough,
		Attributes: model.ServiceAttributes{
			Namespace: "default",
		},
	}
	services = append(services, service4)
	service5 := &model.Service{
		CreationTime:   tnow.Add(1 * time.Second),
		Hostname:       host.Name("test5.com"),
		DefaultAddress: "8.8.8.8",
		Ports: model.PortList{
			&model.Port{
				Name:     "MySQL",
				Port:     3306,
				Protocol: protocol.MySQL,
			},
		},
		Resolution: model.Passthrough,
		Attributes: model.ServiceAttributes{
			Namespace: "default",
		},
	}
	services = append(services, service5)
	service6 := &model.Service{
		CreationTime:   tnow.Add(1 * time.Second),
		Hostname:       host.Name("test6.com"),
		DefaultAddress: "2.2.2.2",
		Ports: model.PortList{
			&model.Port{
				Name:     "unknown",
				Port:     8888,
				Protocol: "unknown",
			},
		},
		Resolution: model.Passthrough,
		Attributes: model.ServiceAttributes{
			Namespace: "default",
		},
	}
	services = append(services, service6)
	testOutboundListenerConfigWithSidecar(t, services...)
}

func TestOutboundListenerConflictWithReservedListener(t *testing.T) {
	// Add a service and verify it's config
	servicesConflictWithStaticListener := []*model.Service{
		buildServiceWithPort("test1.com", 15021, protocol.HTTP, tnow.Add(1*time.Second)),
		buildServiceWithPort("test2.com", 15090, protocol.TCP, tnow),
		buildServiceWithPort("test3.com", 8080, protocol.HTTP, tnow.Add(2*time.Second)),
	}
	servicesConflictWithVirtualListener := []*model.Service{
		buildServiceWithPort("test4.com", 15001, protocol.HTTP, tnow.Add(1*time.Second)),
		buildServiceWithPort("test5.com", 15006, protocol.TCP, tnow),
		buildServiceWithPort("test6.com", 8081, protocol.HTTP, tnow.Add(2*time.Second)),
	}
	services := append([]*model.Service(nil), servicesConflictWithStaticListener...)
	services = append(services, servicesConflictWithVirtualListener...)

	// with sidecar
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
						Number:   15021,
						Protocol: "GRPC",
						Name:     "http",
					},
					Hosts: []string{"*/*"},
				},
				{
					Port: &networking.SidecarPort{
						Number:   15001,
						Protocol: "HTTP",
						Name:     "http",
					},
					Hosts: []string{"*/*"},
				},
			},
		},
	}
	testcases := []struct {
		name             string
		services         []*model.Service
		sidecar          *config.Config
		expectedListener []int
	}{
		{
			name:             "service port conflict with proxy static listener",
			services:         servicesConflictWithStaticListener,
			sidecar:          nil,
			expectedListener: []int{15090, 8080},
		},
		{
			name:             "service port conflict with proxy virtual listener",
			services:         servicesConflictWithVirtualListener,
			sidecar:          nil,
			expectedListener: []int{15006, 8081},
		},
		{
			name:             "sidecar listener port conflict with proxy reserved listener",
			services:         services,
			sidecar:          sidecarConfig,
			expectedListener: []int{},
		},
	}

	proxy := getProxy()
	proxy.Metadata.EnvoyStatusPort = 15021
	proxy.Metadata.EnvoyPrometheusPort = 15090

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			listeners := buildOutboundListeners(t, proxy, nil, tc.sidecar, tc.services...)
			if len(listeners) != len(tc.expectedListener) {
				t.Logf("listeners: %v", listeners[0].GetAddress().GetSocketAddress().GetPortValue())
				t.Fatalf("expected %d listeners, found %d", len(tc.expectedListener), len(listeners))
			}
			for _, port := range tc.expectedListener {
				l := findListenerByPort(listeners, uint32(port))
				if l == nil {
					t.Fatalf("found no listener with port %d", port)
				}
			}
		})
	}
}

// TestOutboundListenerCIDRServiceEntryReservedPort verifies that a ServiceEntry whose
// address is a CIDR (so the outbound listener falls back to the 0.0.0.0 wildcard) does
// not generate a listener on a reserved proxy port. Such a listener binds to
// 0.0.0.0:15001 and collides with the virtualOutbound listener, which rejects the whole
// LDS update and breaks the sidecar. A service on a non-reserved port must still get its
// wildcard listener.
func TestOutboundListenerCIDRServiceEntryReservedPort(t *testing.T) {
	buildCIDRServiceEntry := func(hostname string, port int) *model.Service {
		return &model.Service{
			CreationTime:   tnow,
			Hostname:       host.Name(hostname),
			DefaultAddress: "10.80.68.0/29",
			Ports: model.PortList{
				&model.Port{Name: "tls", Port: port, Protocol: protocol.TLS},
			},
			Resolution: model.Passthrough,
			Attributes: model.ServiceAttributes{
				Namespace:       "default",
				ServiceRegistry: provider.External,
			},
		}
	}

	cases := []struct {
		name         string
		port         int
		expectListen bool
	}{
		{"cidr service on reserved outbound port is skipped", 15001, false},
		{"cidr service on reserved inbound port is skipped", 15006, false},
		{"cidr service on a normal port still listens", 15010, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := buildCIDRServiceEntry("redis.example.com", tc.port)
			listeners := buildOutboundListeners(t, getProxy(), nil, nil, svc)
			l := findListenerByPort(listeners, uint32(tc.port))
			if tc.expectListen && l == nil {
				t.Fatalf("expected a listener on port %d, found none", tc.port)
			}
			if !tc.expectListen && l != nil {
				t.Fatalf("expected no listener on reserved port %d, but found %s", tc.port, l.Name)
			}
		})
	}
}

func TestOutboundListenerDualStackWildcard(t *testing.T) {
	test.SetForTest(t, &features.EnableDualStack, true)
	service := buildService("test1.com", "0.0.0.0", protocol.TCP, tnow.Add(1*time.Second))
	service.Attributes.ServiceRegistry = provider.External // Imitate a ServiceEntry with no addresses
	services := []*model.Service{service}
	for _, p := range []*model.Proxy{getProxy(), &dualStackProxy} {
		p.DiscoverIPMode()
		listeners := buildOutboundListeners(t, p, nil, nil, services...)
		if len(listeners) != 1 {
			t.Fatalf("expected %d listeners, found %d", 1, len(listeners))
		}
		if p.IsDualStack() {
			if len(listeners[0].AdditionalAddresses) != 1 {
				t.Fatalf("expected %d additional addresses, found %d", 1, len(listeners[0].AdditionalAddresses))
			}
			if listeners[0].AdditionalAddresses[0].GetAddress().GetSocketAddress().GetAddress() != wildcardIPv6 {
				t.Fatalf("expected additional address %s, found %s", wildcardIPv6, listeners[0].AdditionalAddresses[0].String())
			}
		}
	}
}

func TestOutboundListenerConflict(t *testing.T) {
	run := func(t *testing.T, s []*model.Service) {
		for _, p := range []*model.Proxy{getProxy(), &dualStackProxy} {
			p.DiscoverIPMode()
			listeners := buildOutboundListeners(t, p, nil, nil, s...)
			if len(listeners) != 1 {
				t.Fatalf("expected %d listeners, found %d", 1, len(listeners))
			}
		}
	}
	// Iterate over all protocol pairs and generate listeners
	// ValidateListeners will be called on all of them ensuring they are valid
	protos := []protocol.Instance{protocol.TCP, protocol.TLS, protocol.HTTP, protocol.Unsupported}
	for _, older := range protos {
		for _, newer := range protos {
			t.Run(fmt.Sprintf("%v then %v", older, newer), func(t *testing.T) {
				run(t, []*model.Service{
					buildService("test1.com", wildcardIPv4, older, tnow.Add(-1*time.Second)),
					buildService("test2.com", wildcardIPv4, newer, tnow),
				})
			})
		}
	}
}

func TestOutboundListenerConflict_TCPWithCurrentTCP(t *testing.T) {
	services := []*model.Service{
		buildService("test1.com", "1.2.3.4", protocol.TCP, tnow.Add(1*time.Second)),
		buildService("test2.com", "1.2.3.4", protocol.TCP, tnow),
		buildService("test3.com", "1.2.3.4", protocol.TCP, tnow.Add(2*time.Second)),
	}
	for _, p := range []*model.Proxy{getProxy(), &dualStackProxy} {
		listeners := buildOutboundListeners(t, p, nil, nil, services...)
		if len(listeners) != 1 {
			t.Fatalf("expected %d listeners, found %d", 1, len(listeners))
		}
		// The filter chains should all be merged into one.
		if len(listeners[0].FilterChains) != 1 {
			t.Fatalf("expected %d filter chains, found %d", 1, len(listeners[0].FilterChains))
		}

		oldestService := getOldestService(services...)
		oldestProtocol := oldestService.Ports[0].Protocol
		if oldestProtocol != protocol.HTTP && isHTTPListener(listeners[0]) {
			t.Fatal("expected TCP listener, found HTTP")
		} else if oldestProtocol == protocol.HTTP && !isHTTPListener(listeners[0]) {
			t.Fatal("expected HTTP listener, found TCP")
		}

		// Validate that listener conflict preserves the listener of oldest service.
		verifyOutboundTCPListenerHostname(t, listeners[0], oldestService.Hostname)
	}
}

func TestOutboundListenerTCPWithVS(t *testing.T) {
	tests := []struct {
		name           string
		CIDR           string
		expectedChains []string
	}{
		{
			name:           "same CIDR",
			CIDR:           "10.10.0.0/24",
			expectedChains: []string{"10.10.0.0"},
		},
		{
			name:           "different CIDR",
			CIDR:           "10.10.10.0/24",
			expectedChains: []string{"10.10.0.0", "10.10.10.0"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			services := []*model.Service{
				buildService("test.com", tt.CIDR, protocol.TCP, tnow),
			}

			virtualService := config.Config{
				Meta: config.Meta{
					GroupVersionKind: gvk.VirtualService,
					Name:             "test_vs",
					Namespace:        "default",
				},
				Spec: virtualServiceSpec,
			}
			for _, p := range []*model.Proxy{getProxy(), &dualStackProxy} {
				listeners := buildOutboundListeners(t, p, nil, &virtualService, services...)

				if len(listeners) != 1 {
					t.Fatalf("expected %d listeners, found %d", 1, len(listeners))
				}
				var chains []string
				for _, fc := range listeners[0].FilterChains {
					for _, cidr := range fc.FilterChainMatch.PrefixRanges {
						chains = append(chains, cidr.AddressPrefix)
					}
				}
				// There should not be multiple filter chains with same CIDR match
				if !reflect.DeepEqual(chains, tt.expectedChains) {
					t.Fatalf("expected filter chains %v, found %v", tt.expectedChains, chains)
				}

				if listeners[0].ConnectionBalanceConfig != nil {
					t.Fatalf("expected connection balance config to be set to empty, found %v", listeners[0].ConnectionBalanceConfig)
				}

				for _, l := range listeners {
					for _, fc := range l.GetFilterChains() {
						listenertest.VerifyFilterChain(t, fc, listenertest.FilterChainTest{
							NetworkFilters: []string{wellknown.TCPProxy},
							TotalMatch:     true,
						})
					}
				}
			}
		})
	}
}

func TestOutboundListenerTCPWithVSExactBalance(t *testing.T) {
	tests := []struct {
		name           string
		CIDR           string
		expectedChains []string
	}{
		{
			name:           "same CIDR",
			CIDR:           "10.10.0.0/24",
			expectedChains: []string{"10.10.0.0"},
		},
		{
			name:           "different CIDR",
			CIDR:           "10.10.10.0/24",
			expectedChains: []string{"10.10.0.0", "10.10.10.0"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			services := []*model.Service{
				buildService("test.com", tt.CIDR, protocol.TCP, tnow),
			}

			virtualService := config.Config{
				Meta: config.Meta{
					GroupVersionKind: gvk.VirtualService,
					Name:             "test_vs",
					Namespace:        "default",
				},
				Spec: virtualServiceSpec,
			}
			for _, proxy := range []*model.Proxy{getProxy(), &dualStackProxy} {
				proxy.Metadata.InboundListenerExactBalance = true
				proxy.Metadata.OutboundListenerExactBalance = true
				listeners := buildOutboundListeners(t, proxy, nil, &virtualService, services...)

				if len(listeners) != 1 {
					t.Fatalf("expected %d listeners, found %d", 1, len(listeners))
				}
				var chains []string
				for _, fc := range listeners[0].FilterChains {
					for _, cidr := range fc.FilterChainMatch.PrefixRanges {
						chains = append(chains, cidr.AddressPrefix)
					}
				}
				// There should not be multiple filter chains with same CIDR match
				if !reflect.DeepEqual(chains, tt.expectedChains) {
					t.Fatalf("expected filter chains %v, found %v", tt.expectedChains, chains)
				}

				if listeners[0].ConnectionBalanceConfig == nil || listeners[0].ConnectionBalanceConfig.GetExactBalance() == nil {
					t.Fatalf("expected connection balance config to be set to exact_balance, found %v", listeners[0].ConnectionBalanceConfig)
				}
			}
		})
	}
}

func TestOutboundListenerTCPWithVSEmptyRoute(t *testing.T) {
	// Regression test: a VirtualService with a TCP match but no routes should not
	// cause a panic in buildOutboundNetworkFilters. The VS should be skipped and
	// the default service route should be used instead.
	tests := []struct {
		name string
		vs   *networking.VirtualService
	}{
		{
			name: "tcp match with port but no routes",
			vs: &networking.VirtualService{
				Hosts:    []string{"test.com"},
				Gateways: []string{"mesh"},
				Tcp: []*networking.TCPRoute{
					{
						Match: []*networking.L4MatchAttributes{
							{
								Port: 8080,
							},
						},
						// Route intentionally left empty
					},
				},
			},
		},
		{
			name: "tcp implicit match with no routes",
			vs: &networking.VirtualService{
				Hosts:    []string{"test.com"},
				Gateways: []string{"mesh"},
				Tcp: []*networking.TCPRoute{
					{
						// No match and no route
					},
				},
			},
		},
		{
			name: "tcp match with destination subnets but no routes",
			vs: &networking.VirtualService{
				Hosts:    []string{"test.com"},
				Gateways: []string{"mesh"},
				Tcp: []*networking.TCPRoute{
					{
						Match: []*networking.L4MatchAttributes{
							{
								DestinationSubnets: []string{"10.10.0.0/24"},
								Port:               8080,
							},
						},
						// Route intentionally left empty
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			services := []*model.Service{
				buildService("test.com", "10.10.0.0/24", protocol.TCP, tnow),
			}

			virtualService := config.Config{
				Meta: config.Meta{
					GroupVersionKind: gvk.VirtualService,
					Name:             "test_vs",
					Namespace:        "default",
				},
				Spec: tt.vs,
			}
			listeners := buildOutboundListeners(t, getProxy(), nil, &virtualService, services...)

			if len(listeners) != 1 {
				t.Fatalf("expected %d listeners, found %d", 1, len(listeners))
			}

			// The VS with empty routes should be skipped, so the default service
			// route should be used. Verify we have a valid TCP filter chain.
			for _, l := range listeners {
				for _, fc := range l.GetFilterChains() {
					listenertest.VerifyFilterChain(t, fc, listenertest.FilterChainTest{
						NetworkFilters: []string{wellknown.TCPProxy},
						TotalMatch:     true,
					})
					tcpProxy := xdstest.ExtractTCPProxy(t, fc)
					if tcpProxy == nil {
						t.Fatal("expected tcp proxy filter, found none")
					}
					// Should route to the default service cluster
					if tcpProxy.GetCluster() == "" && tcpProxy.GetWeightedClusters() == nil {
						t.Fatal("expected a cluster or weighted clusters in TCP proxy, found none")
					}
				}
			}
		})
	}
}

func TestOutboundListenerTLSWithVSEmptyRoute(t *testing.T) {
	// Regression test: a VirtualService with a TLS match but no routes should not
	// cause a panic in buildSidecarOutboundTLSFilterChainOpts. The VS should be skipped.
	services := []*model.Service{
		{
			CreationTime:   tnow,
			Hostname:       host.Name("test.com"),
			DefaultAddress: wildcardIPv4,
			Ports: model.PortList{
				&model.Port{
					Name:     "https",
					Port:     8080,
					Protocol: protocol.HTTPS,
				},
			},
			Resolution: model.Passthrough,
			Attributes: model.ServiceAttributes{Namespace: "default"},
		},
	}
	virtualService := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "test_vs",
			Namespace:        "default",
		},
		Spec: &networking.VirtualService{
			Hosts:    []string{"test.com"},
			Gateways: []string{"mesh"},
			Tls: []*networking.TLSRoute{
				{
					Match: []*networking.TLSMatchAttributes{
						{
							Port:     8080,
							SniHosts: []string{"test.com"},
						},
					},
					// Route intentionally left empty
				},
			},
		},
	}
	// Should not panic.
	for _, p := range []*model.Proxy{getProxy(), &dualStackProxy} {
		buildOutboundListeners(t, p, nil, &virtualService, services...)
	}
}

func TestOutboundListenerForHeadlessServices(t *testing.T) {
	test.SetForTest(t, &features.EnableHeadlessFilterChainListener, true)
	svc := buildServiceWithPort("test.com", 9999, protocol.TCP, tnow)
	svc.Resolution = model.Passthrough
	svc.Attributes.ServiceRegistry = provider.Kubernetes
	services := []*model.Service{svc}

	autoSvc := buildServiceWithPort("test.com", 9999, protocol.Unsupported, tnow)
	autoSvc.Resolution = model.Passthrough
	autoSvc.Attributes.ServiceRegistry = provider.Kubernetes

	extSvc := buildServiceWithPort("example1.com", 9999, protocol.TCP, tnow)
	extSvc.Resolution = model.Passthrough
	extSvc.Attributes.ServiceRegistry = provider.External

	extSvcSelector := buildServiceWithPort("example2.com", 9999, protocol.TCP, tnow)
	extSvcSelector.Resolution = model.Passthrough
	extSvcSelector.Attributes.ServiceRegistry = provider.External
	extSvcSelector.Attributes.LabelSelectors = map[string]string{"foo": "bar"}

	tests := []struct {
		name                      string
		instances                 []*model.ServiceInstance
		services                  []*model.Service
		numListenersOnServicePort int
		// numFilterChainsOnListener is the expected number of non-default filter chains on the
		// single wildcard listener that now replaces per-pod listeners. Only checked when > 0.
		numFilterChainsOnListener int
	}{
		{
			name: "gen a listener per IP instance",
			instances: []*model.ServiceInstance{
				// This instance is the proxy itself, will not gen an outbound listener for it.
				buildServiceInstance(services[0], "1.1.1.1"),
				buildServiceInstance(services[0], "10.10.10.10"),
				buildServiceInstance(services[0], "11.11.11.11"),
				buildServiceInstance(services[0], "12.11.11.11"),
			},
			services: []*model.Service{svc},
			// 3 non-self pods → 1 wildcard listener with 3 per-pod CIDR filter chains
			numListenersOnServicePort: 1,
			numFilterChainsOnListener: 3,
		},
		{
			name:                      "no listeners for empty services",
			instances:                 []*model.ServiceInstance{},
			services:                  []*model.Service{svc},
			numListenersOnServicePort: 0,
		},
		{
			name: "no listeners for DNS instance",
			instances: []*model.ServiceInstance{
				buildServiceInstance([]*model.Service{svc}[0], "example.com"),
			},
			services:                  services,
			numListenersOnServicePort: 0,
		},
		{
			name:                      "external service",
			instances:                 []*model.ServiceInstance{},
			services:                  []*model.Service{extSvc},
			numListenersOnServicePort: 1,
		},
		{
			name:                      "external service with selector",
			instances:                 []*model.ServiceInstance{},
			services:                  []*model.Service{extSvcSelector},
			numListenersOnServicePort: 0,
		},
		{
			name: "external service with selector and endpoints",
			instances: []*model.ServiceInstance{
				buildServiceInstance(extSvcSelector, "10.10.10.10"),
				buildServiceInstance(extSvcSelector, "11.11.11.11"),
			},
			services: []*model.Service{extSvcSelector},
			// 2 pods → 1 wildcard listener with 2 per-pod CIDR filter chains
			numListenersOnServicePort: 1,
			numFilterChainsOnListener: 2,
		},
		{
			name:                      "no listeners for empty Kubernetes auto protocol",
			instances:                 []*model.ServiceInstance{},
			services:                  []*model.Service{autoSvc},
			numListenersOnServicePort: 0,
		},
		{
			name: "listeners per instance for Kubernetes auto protocol",
			instances: []*model.ServiceInstance{
				buildServiceInstance(autoSvc, "10.10.10.10"),
				buildServiceInstance(autoSvc, "11.11.11.11"),
			},
			services: []*model.Service{autoSvc},
			// auto-detect (Unsupported) protocol: CIDR optimization is not applied because
			// Envoy's destination-IP priority beats ALPN, which would route HTTP to TCP proxy.
			// Falls back to per-pod-IP listeners (2 pods → 2 listeners).
			numListenersOnServicePort: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cg := NewConfigGenTest(t, TestOptions{
				Services:  tt.services,
				Instances: tt.instances,
			})

			proxy := cg.SetupProxy(nil)
			proxy.Metadata.InboundListenerExactBalance = true
			proxy.Metadata.OutboundListenerExactBalance = true

			listeners := NewListenerBuilder(proxy, cg.env.PushContext()).buildSidecarOutboundListeners(proxy, cg.env.PushContext())
			var listenersToCheck []string
			var filterChainCount int
			for _, l := range listeners {
				if l.Address.GetSocketAddress().GetPortValue() == 9999 {
					listenersToCheck = append(listenersToCheck, l.Name)
					filterChainCount = len(l.FilterChains)
				}

				if l.ConnectionBalanceConfig == nil || l.ConnectionBalanceConfig.GetExactBalance() == nil {
					t.Fatalf("expected connection balance config to be set to exact_balance, found %v", listeners[0].ConnectionBalanceConfig)
				}
			}

			if len(listenersToCheck) != tt.numListenersOnServicePort {
				t.Errorf("Expected %d listeners on service port 9999, got %d (%v)", tt.numListenersOnServicePort, len(listenersToCheck), listenersToCheck)
			}
			if tt.numFilterChainsOnListener > 0 {
				if filterChainCount != tt.numFilterChainsOnListener {
					t.Errorf("Expected %d filter chains on listener, got %d", tt.numFilterChainsOnListener, filterChainCount)
				}
			}
		})
	}
}

func headlessTestService(name string, p protocol.Instance, age time.Duration) *model.Service {
	s := buildServiceWithPort(name, 8080, p, tnow.Add(age))
	s.Resolution = model.Passthrough
	s.Attributes.ServiceRegistry = provider.Kubernetes
	return s
}

func headlessTestListeners(t *testing.T, services []*model.Service, instances []*model.ServiceInstance, configs ...config.Config) []*listener.Listener {
	t.Helper()
	cg := NewConfigGenTest(t, TestOptions{Services: services, Instances: instances, Configs: configs})
	p := cg.SetupProxy(getProxy())
	listeners := NewListenerBuilder(p, cg.env.PushContext()).buildSidecarOutboundListeners(p, cg.env.PushContext())
	xdstest.ValidateListeners(t, listeners)
	return listeners
}

func headlessTestCluster(t *testing.T, chain *listener.FilterChain) string {
	t.Helper()
	for _, filter := range chain.Filters {
		if filter.Name == wellknown.TCPProxy {
			cfg := &tcp.TcpProxy{}
			assert.NoError(t, filter.GetTypedConfig().UnmarshalTo(cfg))
			return cfg.GetCluster()
		}
	}
	t.Fatal("missing TCP proxy")
	return ""
}

func TestHeadlessFilterChainSharedPortConflict(t *testing.T) {
	test.SetForTest(t, &features.EnableHeadlessFilterChainListener, true)
	for _, age := range []time.Duration{-time.Second, time.Second} {
		t.Run(fmt.Sprint(age), func(t *testing.T) {
			h := headlessTestService("headless.test", protocol.TCP, 0)
			s := buildService("ordinary.test", "10.0.0.2/32", protocol.TCP, tnow.Add(age))
			listeners := headlessTestListeners(t, []*model.Service{h, s}, []*model.ServiceInstance{
				buildServiceInstance(h, "10.0.0.2"), buildServiceInstance(h, "10.0.0.3"),
			})
			l := xdstest.ExtractListener("0.0.0.0_8080", listeners)
			if l == nil {
				t.Fatal("missing wildcard listener")
			}
			seen := map[string]string{}
			for _, fc := range l.FilterChains {
				for _, cidr := range fc.GetFilterChainMatch().PrefixRanges {
					if _, found := seen[cidr.AddressPrefix]; found {
						t.Fatalf("duplicate destination prefix across chains: %v", cidr)
					}
					seen[cidr.AddressPrefix] = headlessTestCluster(t, fc)
				}
			}
			assert.Equal(t, len(seen), 2)
			winner := "headless.test"
			if age < 0 {
				winner = "ordinary.test"
			}
			assert.Equal(t, seen["10.0.0.2"], "outbound|8080||"+winner)
			assert.Equal(t, seen["10.0.0.3"], "outbound|8080||headless.test")
		})
	}
}

func TestHeadlessFilterChainDistinctSNI(t *testing.T) {
	test.SetForTest(t, &features.EnableHeadlessFilterChainListener, true)
	a := headlessTestService("a.test", protocol.TLS, 0)
	b := headlessTestService("b.test", protocol.TLS, time.Second)
	vs := func(s *model.Service) config.Config {
		return config.Config{
			Meta: config.Meta{GroupVersionKind: gvk.VirtualService, Name: string(s.Hostname), Namespace: "default"},
			Spec: &networking.VirtualService{Hosts: []string{string(s.Hostname)}, Tls: []*networking.TLSRoute{{
				Match: []*networking.TLSMatchAttributes{{SniHosts: []string{string(s.Hostname)}}},
				Route: []*networking.RouteDestination{{Destination: &networking.Destination{Host: string(s.Hostname), Port: &networking.PortSelector{Number: 8080}}}},
			}}},
		}
	}
	listeners := headlessTestListeners(t, []*model.Service{a, b}, []*model.ServiceInstance{
		buildServiceInstance(a, "10.0.0.2"), buildServiceInstance(b, "10.0.0.2"),
	}, vs(a), vs(b))
	found := map[string]string{}
	for _, l := range listeners {
		for _, fc := range l.FilterChains {
			for _, sni := range fc.GetFilterChainMatch().ServerNames {
				found[sni] = headlessTestCluster(t, fc)
			}
		}
	}
	assert.Equal(t, found, map[string]string{"a.test": "outbound|8080||a.test", "b.test": "outbound|8080||b.test"})
}

func TestHeadlessFilterChainSubnetMatches(t *testing.T) {
	test.SetForTest(t, &features.EnableHeadlessFilterChainListener, true)
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("shared=%t", shared), func(t *testing.T) {
			b := headlessTestService("b.test", protocol.TCP, 0)
			services := []*model.Service{b}
			instances := []*model.ServiceInstance{buildServiceInstance(b, "10.0.0.2"), buildServiceInstance(b, "10.0.0.3")}
			subnet := "10.0.0.2"
			if shared {
				a := headlessTestService("a.test", protocol.TCP, -time.Second)
				services = append(services, a)
				instances = append(instances, buildServiceInstance(a, "10.0.0.2"))
				subnet = "192.168.1.0/24"
			}
			vs := config.Config{
				Meta: config.Meta{GroupVersionKind: gvk.VirtualService, Name: "b-route", Namespace: "default"},
				Spec: &networking.VirtualService{Hosts: []string{"b.test"}, Tcp: []*networking.TCPRoute{{
					Match: []*networking.L4MatchAttributes{{DestinationSubnets: []string{subnet}}},
					Route: []*networking.RouteDestination{{Destination: &networking.Destination{Host: "b.test", Port: &networking.PortSelector{Number: 8080}}}},
				}}},
			}
			listeners := headlessTestListeners(t, services, instances, vs)
			found := map[string]string{}
			for _, l := range listeners {
				for _, fc := range l.FilterChains {
					for _, cidr := range fc.GetFilterChainMatch().PrefixRanges {
						if _, exists := found[cidr.AddressPrefix]; exists {
							t.Fatalf("duplicate prefix: %v", cidr)
						}
						found[cidr.AddressPrefix] = headlessTestCluster(t, fc)
					}
				}
			}
			if shared {
				assert.Equal(t, found["192.168.1.0"], "outbound|8080||b.test")
			} else {
				assert.Equal(t, found["10.0.0.2"], "outbound|8080||b.test")
			}
			assert.Equal(t, found["10.0.0.3"], "outbound|8080||b.test")
		})
	}
}

func TestHeadlessFilterChainDuplicateEndpoints(t *testing.T) {
	test.SetForTest(t, &features.EnableHeadlessFilterChainListener, true)
	h := headlessTestService("headless.test", protocol.TCP, 0)
	listeners := headlessTestListeners(t, []*model.Service{h}, []*model.ServiceInstance{
		buildServiceInstance(h, "10.0.0.2"), buildServiceInstance(h, "10.0.0.2"),
		buildServiceInstance(h, "fd00::2"), buildServiceInstance(h, "fd00:0:0:0:0:0:0:2"),
	})
	l := xdstest.ExtractListener("0.0.0.0_8080", listeners)
	if l == nil {
		t.Fatal("missing wildcard listener")
	}
	// Each endpoint keeps its own chain; aliased duplicates are dropped.
	assert.Equal(t, len(l.FilterChains), 2)
	for _, chain := range l.FilterChains {
		assert.Equal(t, len(chain.GetFilterChainMatch().PrefixRanges), 1)
	}
}

// headlessTestEnvoyFilters returns an EnvoyFilter patching applyTo for the test proxy.
func headlessTestEnvoyFilters(applyTo networking.EnvoyFilter_ApplyTo) []config.Config {
	return getEnvoyFilterConfigs([]*networking.EnvoyFilter_EnvoyConfigObjectPatch{{
		ApplyTo: applyTo,
		Match:   &networking.EnvoyFilter_EnvoyConfigObjectMatch{Context: networking.EnvoyFilter_SIDECAR_OUTBOUND},
		Patch:   &networking.EnvoyFilter_Patch{Operation: networking.EnvoyFilter_Patch_MERGE, Value: buildPatchStruct(`{}`)},
	}})
}

// Listeners share filters unless NETWORK_FILTER patches, which may mutate them, apply to the proxy.
func TestPrecomputedNetworkFiltersListenerIsolation(t *testing.T) {
	test.SetForTest(t, &features.EnableHeadlessFilterChainListener, false)
	for _, p := range []protocol.Instance{protocol.TCP, protocol.TLS} {
		for _, applyTo := range []networking.EnvoyFilter_ApplyTo{
			networking.EnvoyFilter_INVALID, networking.EnvoyFilter_HTTP_FILTER, networking.EnvoyFilter_NETWORK_FILTER,
		} {
			t.Run(fmt.Sprintf("%s/envoyfilter=%s", p, applyTo), func(t *testing.T) {
				var configs []config.Config
				if applyTo != networking.EnvoyFilter_INVALID {
					configs = headlessTestEnvoyFilters(applyTo)
				}
				cloned := applyTo == networking.EnvoyFilter_NETWORK_FILTER
				h := headlessTestService("headless.test", p, 0)
				listeners := headlessTestListeners(t, []*model.Service{h}, []*model.ServiceInstance{
					buildServiceInstance(h, "10.0.0.2"), buildServiceInstance(h, "10.0.0.3"),
				}, configs...)
				assert.Equal(t, len(listeners), 2)
				f1, f2 := listeners[0].FilterChains[0].Filters, listeners[1].FilterChains[0].Filters
				if &f1[0] == &f2[0] {
					t.Fatal("listeners share a filter slice")
				}
				for i := range f1 {
					assert.Equal(t, f1[i] == f2[i], !cloned)
				}
				if cloned {
					before := protomarshal.Clone(f2[0])
					f1[0].Name = "mutated"
					f1[0].GetTypedConfig().Value[0] ^= 1
					assert.Equal(t, proto.Equal(f2[0], before), true)
				}
			})
		}
	}
}

func TestPrecomputedNetworkFiltersSNISelection(t *testing.T) {
	test.SetForTest(t, &features.EnableHeadlessFilterChainListener, false)
	h := headlessTestService("headless.test", protocol.TLS, 0)
	listeners := headlessTestListeners(t, []*model.Service{h}, []*model.ServiceInstance{
		buildServiceInstance(h, "0.0.0.0"), buildServiceInstance(h, "10.0.0.2"),
	})
	assert.Equal(t, len(listeners), 2)
	wildcard := xdstest.ExtractListener("0.0.0.0_8080", listeners)
	pod := xdstest.ExtractListener("10.0.0.2_8080", listeners)
	if wildcard == nil || pod == nil {
		t.Fatal("missing wildcard or pod listener")
	}
	// Filters are shared across pods, but SNI matches are still derived per pod.
	assert.Equal(t, wildcard.FilterChains[0].GetFilterChainMatch().GetServerNames(), []string{"headless.test"})
	assert.Equal(t, len(pod.FilterChains[0].GetFilterChainMatch().GetServerNames()), 0)
}

// Chains share filters unless NETWORK_FILTER patches apply, and metadata unless FILTER_CHAIN or LISTENER patches apply.
func TestPrecomputedNetworkFiltersChainIsolation(t *testing.T) {
	test.SetForTest(t, &features.EnableHeadlessFilterChainListener, true)
	for _, applyTo := range []networking.EnvoyFilter_ApplyTo{
		networking.EnvoyFilter_INVALID, networking.EnvoyFilter_NETWORK_FILTER, networking.EnvoyFilter_FILTER_CHAIN,
		networking.EnvoyFilter_LISTENER,
	} {
		t.Run(fmt.Sprintf("envoyfilter=%s", applyTo), func(t *testing.T) {
			testPrecomputedNetworkFiltersChainIsolation(t, applyTo)
		})
	}
}

func testPrecomputedNetworkFiltersChainIsolation(t *testing.T, applyTo networking.EnvoyFilter_ApplyTo) {
	configs := []config.Config{}
	if applyTo != networking.EnvoyFilter_INVALID {
		configs = headlessTestEnvoyFilters(applyTo)
	}
	h := headlessTestService("headless.test", protocol.TLS, 0)
	vs := config.Config{
		Meta: config.Meta{GroupVersionKind: gvk.VirtualService, Name: "tls-route", Namespace: "default"},
		Spec: &networking.VirtualService{Hosts: []string{"headless.test"}, Tls: []*networking.TLSRoute{{
			Match: []*networking.TLSMatchAttributes{{SniHosts: []string{"a.test"}}, {SniHosts: []string{"b.test"}}},
			Route: []*networking.RouteDestination{{Destination: &networking.Destination{Host: "headless.test"}}},
		}}},
	}
	listeners := headlessTestListeners(t, []*model.Service{h}, []*model.ServiceInstance{
		buildServiceInstance(h, "10.0.0.2"), buildServiceInstance(h, "10.0.0.3"),
	}, append(configs, vs)...)
	assert.Equal(t, len(listeners), 1)
	assert.Equal(t, len(listeners[0].FilterChains), 4)
	// Chains 0 and 2 are the a.test chains of different pods, built from the same template.
	a, b := listeners[0].FilterChains[0], listeners[0].FilterChains[2]
	assert.Equal(t, a.GetFilterChainMatch().GetServerNames(), b.GetFilterChainMatch().GetServerNames())
	assert.Equal(t, len(a.GetFilterChainMatch().PrefixRanges), 1)
	assert.Equal(t, len(b.GetFilterChainMatch().PrefixRanges), 1)
	if &a.Filters[0] == &b.Filters[0] {
		t.Fatal("chains share a filter slice")
	}
	assert.Equal(t, a.Metadata != nil, true)
	assert.Equal(t, a.Filters[0] == b.Filters[0], applyTo != networking.EnvoyFilter_NETWORK_FILTER)
	metadataPatched := applyTo == networking.EnvoyFilter_FILTER_CHAIN || applyTo == networking.EnvoyFilter_LISTENER
	assert.Equal(t, a.Metadata == b.Metadata, !metadataPatched)
	before := protomarshal.Clone(b)
	if applyTo == networking.EnvoyFilter_NETWORK_FILTER {
		a.Filters[0].GetTypedConfig().Value[0] ^= 1
	}
	if metadataPatched {
		a.Metadata.FilterMetadata = nil
	}
	assert.Equal(t, proto.Equal(b, before), true)
}

func TestHeadlessFilterChainLayouts(t *testing.T) {
	for _, cidrListener := range []bool{false, true} {
		t.Run(fmt.Sprintf("cidr=%t", cidrListener), func(t *testing.T) {
			test.SetForTest(t, &features.EnableHeadlessFilterChainListener, cidrListener)
			a := headlessTestService("a.test", protocol.TCP, 0)
			b := headlessTestService("b.test", protocol.TCP, time.Second)
			listeners := headlessTestListeners(t, []*model.Service{a, b}, []*model.ServiceInstance{
				buildServiceInstance(a, "10.0.0.2"), buildServiceInstance(a, "10.0.0.3"),
				buildServiceInstance(b, "10.0.0.4"), buildServiceInstance(b, "10.0.0.5"),
			})
			if !cidrListener {
				assert.Equal(t, len(listeners), 4)
				return
			}
			assert.Equal(t, len(listeners), 1)
			assert.Equal(t, len(listeners[0].FilterChains), 4)
			cidrs := map[string]int{}
			for _, chain := range listeners[0].FilterChains {
				cidrs[headlessTestCluster(t, chain)] += len(chain.GetFilterChainMatch().PrefixRanges)
			}
			assert.Equal(t, cidrs, map[string]int{"outbound|8080||a.test": 2, "outbound|8080||b.test": 2})
		})
	}
}

func TestTCPFilterChainServiceEntrySubnets(t *testing.T) {
	s := buildService("cidr.test", "10.1.0.0/24", protocol.TCP, tnow)
	route := []*networking.RouteDestination{{Destination: &networking.Destination{Host: "cidr.test"}}}
	svcConfigs := []config.Config{{
		Meta: config.Meta{GroupVersionKind: gvk.VirtualService, Name: "cidr-route", Namespace: "default"},
		Spec: &networking.VirtualService{Hosts: []string{"cidr.test"}, Tcp: []*networking.TCPRoute{
			{Match: []*networking.L4MatchAttributes{{DestinationSubnets: []string{"10.2.0.0/24"}}}, Route: route},
			{Match: []*networking.L4MatchAttributes{{DestinationSubnets: []string{"10.3.0.0/24"}}}, Route: route},
		}},
	}}
	listeners := headlessTestListeners(t, []*model.Service{s}, nil, svcConfigs...)
	assert.Equal(t, len(listeners[0].FilterChains), 3)
	count := 0
	for _, chain := range listeners[0].FilterChains {
		count += len(chain.GetFilterChainMatch().PrefixRanges)
	}
	assert.Equal(t, count, 3)
}

// Every pod must get the same filters it would have built itself, in its own slice. The filters
// are only cloned if an EnvoyFilter, which may mutate them, selects the proxy.
func TestPrecomputedNetworkFilters(t *testing.T) {
	for _, tc := range []struct {
		protocol     protocol.Instance
		envoyFilters bool
	}{{protocol.TCP, false}, {protocol.TCP, true}, {protocol.TLS, false}, {protocol.TLS, true}} {
		p := tc.protocol
		t.Run(fmt.Sprintf("%s/envoyfilters=%t", p, tc.envoyFilters), func(t *testing.T) {
			h := headlessTestService("headless.test", p, 0)
			route := []*networking.RouteDestination{{Destination: &networking.Destination{Host: "headless.test", Port: &networking.PortSelector{Number: 8080}}}}
			vs := &config.Config{
				Meta: config.Meta{GroupVersionKind: gvk.VirtualService, Name: "routes", Namespace: "default"},
				Spec: &networking.VirtualService{
					Hosts: []string{"headless.test"},
					Tcp:   []*networking.TCPRoute{{Match: []*networking.L4MatchAttributes{{DestinationSubnets: []string{"192.168.0.0/16"}}}, Route: route}},
					Tls: []*networking.TLSRoute{
						{Match: []*networking.TLSMatchAttributes{{SniHosts: []string{"a.test"}}}, Route: route},
						{Match: []*networking.TLSMatchAttributes{{SniHosts: []string{"b.test"}}}, Route: route},
					},
				},
			}
			cg := NewConfigGenTest(t, TestOptions{Services: []*model.Service{h}, Configs: []config.Config{*vs}})
			proxy := cg.SetupProxy(getProxy())
			opts := outboundListenerOpts{
				push: cg.env.PushContext(), proxy: proxy, port: h.Ports[0], service: h,
				precomputedTCPConfigs: []*config.Config{vs},
			}
			shared := opts
			lb := &ListenerBuilder{}
			if tc.envoyFilters {
				lb.envoyFilterWrapper = &model.MergedEnvoyFilterWrapper{Patches: map[networking.EnvoyFilter_ApplyTo][]*model.EnvoyFilterConfigPatchWrapper{
					networking.EnvoyFilter_NETWORK_FILTER: {{}},
				}}
			}
			shared.precomputedNetworkFilters = &precomputedNetworkFilters{lb: lb, filters: map[networkFiltersKey][]*listener.Filter{}}
			var previous []*filterChainOpts
			for _, ip := range []string{"10.0.0.2", "10.0.0.3"} {
				opts.cidr, shared.cidr = []string{ip}, []string{ip}
				want := buildSidecarOutboundTCPListenerOpts(opts, nil)
				got := buildSidecarOutboundTCPListenerOpts(shared, nil)
				assert.Equal(t, len(got), 2)
				assert.Equal(t, len(got), len(want))
				for i := range got {
					assert.Equal(t, got[i].destinationCIDRs, want[i].destinationCIDRs)
					assert.Equal(t, got[i].sniHosts, want[i].sniHosts)
					assert.Equal(t, got[i].networkFilters, want[i].networkFilters)
					assert.Equal(t, got[i].metadata, want[i].metadata)
					if previous != nil {
						if &got[i].networkFilters[0] == &previous[i].networkFilters[0] {
							t.Fatal("pods share a filter slice")
						}
						assert.Equal(t, got[i].networkFilters[0] == previous[i].networkFilters[0], !tc.envoyFilters)
					}
				}
				previous = got
			}
			assert.Equal(t, len(shared.precomputedNetworkFilters.filters), 2)
		})
	}
}

// legacyConflictsWith is the pairwise conflict check that filterChainMatchKey replaced.
func legacyConflictsWith(a, b *filterChainOpts) bool {
	if a.transportProtocol != b.transportProtocol {
		return false
	}
	if !slices.Equal(a.applicationProtocols, b.applicationProtocols) {
		return false
	}
	sniSet := func(sni []string) sets.String {
		if len(sni) == 0 {
			return nil
		}
		res := sets.NewWithLength[string](len(sni))
		for _, s := range sni {
			if s == "*" {
				continue
			}
			res.Insert(s)
		}
		return res
	}
	if !sniSet(a.sniHosts).Equals(sniSet(b.sniHosts)) {
		return false
	}
	cidrSet := func(cidrs []string) sets.String {
		if len(cidrs) == 0 {
			return nil
		}
		res := sets.NewWithLength[string](len(cidrs))
		for _, s := range cidrs {
			prefix, err := util.AddrStrToPrefix(s)
			if err != nil {
				continue
			}
			if prefix.Addr().String() == constants.UnspecifiedIP {
				continue
			}
			res.Insert(prefix.Masked().String())
		}
		return res
	}
	return cidrSet(a.destinationCIDRs).Equals(cidrSet(b.destinationCIDRs))
}

func TestFilterChainMatchKey(t *testing.T) {
	cidrs := [][]string{
		nil,
		{},
		{"10.0.0.1"},
		{"10.0.0.1/32"},
		{"10.0.0.2"},
		{"10.0.0.0/24"},
		{"10.0.0.1/24"},
		{"10.0.0.1", "10.0.0.2"},
		{"10.0.0.2", "10.0.0.1"},
		{"10.0.0.1", "10.0.0.1/32"},
		{"10.0.0.1", "invalid"},
		{"invalid"},
		{"0.0.0.0"},
		{"0.0.0.0/0"},
		{"::"},
		{"fd00::1"},
		{"fd00:0:0:0:0:0:0:1/128"},
		{"fd00::1", "10.0.0.1"},
		{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4", "10.0.0.5"},
		{"10.0.0.5", "10.0.0.4", "10.0.0.3", "10.0.0.2", "10.0.0.1"},
	}
	snis := [][]string{nil, {"*"}, {"a.test"}, {"*", "a.test"}, {"a.test", "b.test"}, {"b.test", "a.test", "a.test"}, {"1:a.test"}}
	alpns := [][]string{nil, {}, {"h2", "http/1.1"}, {"http/1.1", "h2"}, {"h2http/1.1"}}
	var chains []*filterChainOpts
	for _, transport := range []string{"", "tls"} {
		for _, alpn := range alpns {
			for _, sni := range snis {
				for _, cidr := range cidrs {
					chains = append(chains, &filterChainOpts{
						transportProtocol: transport, applicationProtocols: alpn, sniHosts: sni, destinationCIDRs: cidr,
					})
				}
			}
		}
	}
	keys := slices.Map(chains, (*filterChainOpts).matchKey)
	for i, a := range chains {
		for j, b := range chains {
			if want := legacyConflictsWith(a, b); (keys[i] == keys[j]) != want {
				t.Fatalf("conflict(%+v, %+v) = %v, want %v", *a, *b, !want, want)
			}
		}
	}
	headless := &filterChainOpts{destinationCIDRs: []string{"10.0.0.1"}}
	assert.Equal(t, testing.AllocsPerRun(100, func() { headless.matchKey() }), float64(0))
}

func TestMergeTCPFilterChains(t *testing.T) {
	chain := func(cidrs ...string) *filterChainOpts { return &filterChainOpts{destinationCIDRs: cidrs} }
	port := &model.Port{Port: 8080, Protocol: protocol.TCP}
	push := model.NewPushContext()
	opts := outboundListenerOpts{push: push, proxy: &model.Proxy{}, port: port}
	existing, a, b := chain("10.0.0.1"), chain("10.0.0.2"), chain("10.0.0.0/24")
	entry := &outboundListenerEntry{servicePort: port, chains: []*filterChainOpts{existing}}
	// Conflicts with an existing chain, and with a chain added earlier in the same call.
	mergeTCPFilterChains(entry, []*filterChainOpts{a, chain("10.0.0.1/32"), chain("10.0.0.2/32")}, opts)
	assert.Equal(t, len(push.GetMetric(model.ProxyStatusConflictOutboundListenerTCPOverTCP.Name())), 1)
	// A later call reuses the index, which must include the chains added before.
	mergeTCPFilterChains(entry, []*filterChainOpts{b, chain("10.0.0.2"), chain("10.0.0.5/24")}, opts)
	if !slices.Equal(entry.chains, []*filterChainOpts{existing, a, b}) {
		t.Fatalf("unexpected chains: %v", entry.chains)
	}
	assert.Equal(t, entry.chainMatchKeys.Len(), 3)
}

func TestOutboundListenerForExternalServices(t *testing.T) {
	svc := buildServiceWithPort("test.com", 9999, protocol.TCP, tnow)
	svc.Attributes.ServiceRegistry = provider.Kubernetes

	autoSvc := buildServiceWithPort("test.com", 9999, protocol.Unsupported, tnow)
	autoSvc.Attributes.ServiceRegistry = provider.External

	extSvc := buildServiceWithPort("example1.com", 9999, protocol.TCP, tnow)
	extSvc.Attributes.ServiceRegistry = provider.External

	tests := []struct {
		name        string
		instances   []*model.ServiceInstance
		services    []*model.Service
		listenersOn string
	}{
		{
			name: "internal k8s service with ipv4 & ipv6 endpoint for Kubernetes TCP protocol",
			instances: []*model.ServiceInstance{
				buildServiceInstance(svc, "10.10.10.10"),
				buildServiceInstance(svc, "fd00:10:244:1::11"),
			},
			services:    []*model.Service{svc},
			listenersOn: "0.0.0.0_9999",
		},
		{
			name: "external service with ipv4 & ipv6 endpoints for Kubernetes auto protocol",
			instances: []*model.ServiceInstance{
				buildServiceInstance(autoSvc, "10.10.10.10"),
				buildServiceInstance(autoSvc, "fd00:10:244:1::11"),
			},
			services:    []*model.Service{autoSvc},
			listenersOn: "::_9999",
		},
		{
			name: "external service with ipv4 & ipv6 endpoints for Kubernetes TCP protocol",
			instances: []*model.ServiceInstance{
				buildServiceInstance(extSvc, "10.10.10.10"),
				buildServiceInstance(extSvc, "fd00:10:244:1::11"),
			},
			services:    []*model.Service{extSvc},
			listenersOn: "::_9999",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cg := NewConfigGenTest(t, TestOptions{
				Services:  tt.services,
				Instances: tt.instances,
			})

			proxy := cg.SetupProxy(getIPv6Proxy())

			listeners := NewListenerBuilder(proxy, cg.env.PushContext()).buildSidecarOutboundListeners(proxy, cg.env.PushContext())
			for _, l := range listeners {
				if l.Address.GetSocketAddress().GetPortValue() == 9999 {
					if l.Name != tt.listenersOn {
						t.Errorf("Expected listeners on %s, got %s", tt.listenersOn, l.Name)
					}
				}
			}
		})
	}
}

func TestInboundHTTPListenerConfig(t *testing.T) {
	sidecarConfig := config.Config{
		Meta: config.Meta{
			Name:             "foo",
			Namespace:        "not-default",
			GroupVersionKind: gvk.Sidecar,
		},
		Spec: &networking.Sidecar{
			Ingress: []*networking.IstioIngressListener{
				{
					Port: &networking.SidecarPort{
						Number:   8080,
						Protocol: "HTTP",
						Name:     "uds",
					},
					Bind:            "1.1.1.1",
					DefaultEndpoint: "127.0.0.1:80",
				},
			},
		},
	}
	svc := buildService("test.com", wildcardIPv4, protocol.HTTP, tnow)
	for _, p := range []*model.Proxy{getProxy(), &proxyHTTP10, &dualStackProxy} {
		cases := []struct {
			name     string
			p        *model.Proxy
			cfg      []config.Config
			services []*model.Service
		}{
			{
				name:     "simple",
				p:        p,
				services: []*model.Service{svc},
			},
			{
				name:     "sidecar with service",
				p:        p,
				services: []*model.Service{svc},
				cfg:      []config.Config{sidecarConfig},
			},
			{
				name:     "sidecar",
				p:        p,
				services: []*model.Service{svc},
				cfg:      []config.Config{sidecarConfig},
			},
		}
		for _, tt := range cases {
			t.Run(tt.name, func(t *testing.T) {
				t.Helper()
				listeners := buildListeners(t, TestOptions{
					Services: tt.services,
					Configs:  tt.cfg,
				}, tt.p)
				l := xdstest.ExtractListener(model.VirtualInboundListenerName, listeners)
				listenertest.VerifyListener(t, l, listenertest.ListenerTest{
					FilterChains: []listenertest.FilterChainTest{
						{
							TotalMatch: true,
							Port:       8080,
							HTTPFilters: []string{
								xdsfilters.MxFilterName, xdsfilters.GrpcStats.Name, xdsfilters.Fault.Name,
								xdsfilters.Cors.Name, wellknown.Router,
							},
							ValidateHCM: func(t test.Failer, hcm *hcm.HttpConnectionManager) {
								assert.Equal(t, "istio-envoy", hcm.GetServerName(), "server name")
								statPrefixDelimeter := constants.StatPrefixDelimiter
								if len(tt.cfg) == 0 {
									assert.Equal(t, "inbound_0.0.0.0_8080"+statPrefixDelimeter, hcm.GetStatPrefix(), "stat prefix")
								} else {
									// Sidecar impacts stat prefix
									assert.Equal(t, "inbound_1.1.1.1_8080"+statPrefixDelimeter, hcm.GetStatPrefix(), "stat prefix")
								}
								assert.Equal(t, "APPEND_FORWARD", hcm.GetForwardClientCertDetails().String(), "forward client cert details")
								assert.Equal(t, true, hcm.GetSetCurrentClientCertDetails().GetSubject().GetValue(), "subject")
								assert.Equal(t, true, hcm.GetSetCurrentClientCertDetails().GetDns(), "dns")
								assert.Equal(t, true, hcm.GetSetCurrentClientCertDetails().GetUri(), "uri")
								assert.Equal(t, true, hcm.GetNormalizePath().GetValue(), "normalize path")
								assert.Equal(t, enableHTTP10(tt.p.Metadata.HTTP10), hcm.GetHttpProtocolOptions().GetAcceptHttp_10(), "http/1.0")
							},
						},
					},
				})
			})
		}
	}
}

func TestOutboundTlsTrafficWithoutTimeout(t *testing.T) {
	services := []*model.Service{
		{
			CreationTime:   tnow,
			Hostname:       host.Name("test.com"),
			DefaultAddress: wildcardIPv4,
			Ports: model.PortList{
				&model.Port{
					Name:     "https",
					Port:     8080,
					Protocol: protocol.HTTPS,
				},
			},
			Resolution: model.Passthrough,
			Attributes: model.ServiceAttributes{
				Namespace: "default",
			},
		},
		{
			CreationTime:   tnow,
			Hostname:       host.Name("test1.com"),
			DefaultAddress: wildcardIPv4,
			Ports: model.PortList{
				&model.Port{
					Name:     "foo",
					Port:     9090,
					Protocol: "unknown",
				},
			},
			Resolution: model.Passthrough,
			Attributes: model.ServiceAttributes{
				Namespace: "default",
			},
		},
	}
	testOutboundListenerFilterTimeout(t, services...)
}

var filterTestConfigs = []config.Config{
	{
		Meta: config.Meta{Name: "extension-wasm-network-authz", Namespace: "istio-system", GroupVersionKind: gvk.TrafficExtension},
		Spec: &extensions.TrafficExtension{
			Phase: extensions.TrafficExtension_AUTHZ,
			FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
				Url:  "file:///etc/istio/filters/authz.wasm",
				Type: extensions.PluginType_NETWORK,
			}},
		},
	},
	{
		Meta: config.Meta{Name: "extension-wasm-network-authn", Namespace: "istio-system", GroupVersionKind: gvk.TrafficExtension},
		Spec: &extensions.TrafficExtension{
			Phase: extensions.TrafficExtension_AUTHN,
			FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
				Url:  "file:///etc/istio/filters/authn.wasm",
				Type: extensions.PluginType_NETWORK,
			}},
		},
	},
	{
		Meta: config.Meta{Name: "extension-wasm-network-stats", Namespace: "istio-system", GroupVersionKind: gvk.TrafficExtension},
		Spec: &extensions.TrafficExtension{
			Phase: extensions.TrafficExtension_STATS,
			FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
				Url:  "file:///etc/istio/filters/stats.wasm",
				Type: extensions.PluginType_NETWORK,
			}},
		},
	},
	{
		Meta: config.Meta{Name: "extension-wasm-authz", Namespace: "istio-system", GroupVersionKind: gvk.TrafficExtension},
		Spec: &extensions.TrafficExtension{
			Phase: extensions.TrafficExtension_AUTHZ,
			FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
				Url:  "oci://example.com/http-authz:v1",
				Type: extensions.PluginType_HTTP,
			}},
		},
	},
	{
		Meta: config.Meta{Name: "extension-wasm-authn", Namespace: "istio-system", GroupVersionKind: gvk.TrafficExtension},
		Spec: &extensions.TrafficExtension{
			Phase: extensions.TrafficExtension_AUTHN,
			FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
				Url:  "oci://example.com/http-authn:v1",
				Type: extensions.PluginType_HTTP,
			}},
		},
	},
	{
		Meta: config.Meta{Name: "extension-wasm-stats", Namespace: "istio-system", GroupVersionKind: gvk.TrafficExtension},
		Spec: &extensions.TrafficExtension{
			Phase: extensions.TrafficExtension_STATS,
			FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
				Url:  "oci://example.com/http-stats:v1",
				Type: extensions.PluginType_HTTP,
			}},
		},
	},
	// Additional Lua filters
	{
		Meta: config.Meta{Name: "extension-lua-authz", Namespace: "istio-system", GroupVersionKind: gvk.TrafficExtension},
		Spec: &extensions.TrafficExtension{
			Phase: extensions.TrafficExtension_AUTHZ,
			FilterConfig: &extensions.TrafficExtension_Lua{Lua: &extensions.LuaConfig{
				InlineCode: "function envoy_on_request(request_handle) end",
			}},
		},
	},
	{
		Meta: config.Meta{Name: "extension-lua-authn", Namespace: "istio-system", GroupVersionKind: gvk.TrafficExtension},
		Spec: &extensions.TrafficExtension{
			Phase: extensions.TrafficExtension_AUTHN,
			FilterConfig: &extensions.TrafficExtension_Lua{Lua: &extensions.LuaConfig{
				InlineCode: "function envoy_on_request(request_handle) end",
			}},
		},
	},
	{
		Meta: config.Meta{Name: uuid.NewString(), Namespace: "istio-system", GroupVersionKind: gvk.AuthorizationPolicy},
		Spec: &security.AuthorizationPolicy{},
	},
	{
		Meta: config.Meta{Name: uuid.NewString(), Namespace: "istio-system", GroupVersionKind: gvk.AuthorizationPolicy},
		Spec: &security.AuthorizationPolicy{
			Selector:     nil,
			TargetRef:    nil,
			Rules:        nil,
			Action:       security.AuthorizationPolicy_CUSTOM,
			ActionDetail: &security.AuthorizationPolicy_Provider{Provider: &security.AuthorizationPolicy_ExtensionProvider{Name: "extauthz"}},
		},
	},
	{
		Meta: config.Meta{Name: uuid.NewString(), Namespace: "istio-system", GroupVersionKind: gvk.Telemetry},
		Spec: &telemetry.Telemetry{
			Metrics: []*telemetry.Metrics{{Providers: []*telemetry.ProviderRef{{Name: "prometheus"}}}},
		},
	},
}

func TestOutboundFilters(t *testing.T) {
	mc := mesh.DefaultMeshConfig()
	mc.ExtensionProviders = append(mc.ExtensionProviders, &meshconfig.MeshConfig_ExtensionProvider{
		Name: "extauthz",
		Provider: &meshconfig.MeshConfig_ExtensionProvider_EnvoyExtAuthzGrpc{
			EnvoyExtAuthzGrpc: &meshconfig.MeshConfig_ExtensionProvider_EnvoyExternalAuthorizationGrpcProvider{
				Service: "foo/example.local",
				Port:    1234,
			},
		},
	})

	t.Run("HTTP", func(t *testing.T) {
		cg := NewConfigGenTest(t, TestOptions{
			Services:   []*model.Service{buildService("test.com", wildcardIPv4, protocol.HTTP, tnow)},
			Configs:    filterTestConfigs,
			MeshConfig: mc,
		})
		proxy := cg.SetupProxy(getProxy())
		listeners := NewListenerBuilder(proxy, cg.env.PushContext()).buildSidecarOutboundListeners(proxy, cg.env.PushContext())
		xdstest.ValidateListeners(t, listeners)
		l := xdstest.ExtractListener("0.0.0.0_8080", listeners)
		listenertest.VerifyListener(t, l, listenertest.ListenerTest{
			FilterChains: []listenertest.FilterChainTest{
				{
					TotalMatch: true,
					HTTPFilters: []string{
						xdsfilters.MxFilterName,
						"extensions.istio.io/trafficextension/istio-system.extension-wasm-authn",
						"extensions.istio.io/trafficextension/istio-system.extension-lua-authn",
						"extensions.istio.io/trafficextension/istio-system.extension-wasm-authz",
						"extensions.istio.io/trafficextension/istio-system.extension-lua-authz",
						"extensions.istio.io/trafficextension/istio-system.extension-wasm-stats",
						wellknown.HTTPGRPCStats,
						xdsfilters.AlpnFilterName,
						xdsfilters.Fault.Name,
						xdsfilters.Cors.Name,
						xds.StatsFilterName,
						wellknown.Router,
					},
					NetworkFilters: []string{
						"extensions.istio.io/trafficextension/istio-system.extension-wasm-network-authn",
						"extensions.istio.io/trafficextension/istio-system.extension-wasm-network-authz",
						"extensions.istio.io/trafficextension/istio-system.extension-wasm-network-stats",
						wellknown.HTTPConnectionManager,
					},
				},
			},
		})
	})

	t.Run("TCP", func(t *testing.T) {
		cg := NewConfigGenTest(t, TestOptions{
			Services:   []*model.Service{buildService("test.com", wildcardIPv4, protocol.TCP, tnow)},
			Configs:    filterTestConfigs,
			MeshConfig: mc,
		})
		proxy := cg.SetupProxy(getProxy())
		listeners := NewListenerBuilder(proxy, cg.env.PushContext()).buildSidecarOutboundListeners(proxy, cg.env.PushContext())
		xdstest.ValidateListeners(t, listeners)
		l := xdstest.ExtractListener("0.0.0.0_8080", listeners)
		listenertest.VerifyListener(t, l, listenertest.ListenerTest{
			FilterChains: []listenertest.FilterChainTest{
				{
					TotalMatch: true,
					NetworkFilters: []string{
						"extensions.istio.io/trafficextension/istio-system.extension-wasm-network-authn",
						"extensions.istio.io/trafficextension/istio-system.extension-wasm-network-authz",
						"extensions.istio.io/trafficextension/istio-system.extension-wasm-network-stats",
						xds.StatsFilterName,
						wellknown.TCPProxy,
					},
				},
			},
		})
	})
}

func TestOutboundTls(t *testing.T) {
	services := []*model.Service{
		{
			CreationTime:   tnow,
			Hostname:       host.Name("test.com"),
			DefaultAddress: wildcardIPv4,
			Ports: model.PortList{
				&model.Port{
					Name:     "https",
					Port:     8080,
					Protocol: protocol.HTTPS,
				},
			},
			Resolution: model.Passthrough,
			Attributes: model.ServiceAttributes{
				Namespace: "default",
			},
		},
	}
	virtualService := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "test",
			Namespace:        "default",
		},
		Spec: &networking.VirtualService{
			Hosts:    []string{"test.com"},
			Gateways: []string{"mesh"},
			Tls: []*networking.TLSRoute{
				{
					Match: []*networking.TLSMatchAttributes{
						{
							DestinationSubnets: []string{"10.10.0.0/24", "11.10.0.0/24"},
							Port:               8080,
							SniHosts:           []string{"a", "b", "c"},
						},
					},
					Route: []*networking.RouteDestination{
						{
							Destination: &networking.Destination{
								Host: "test.org",
								Port: &networking.PortSelector{
									Number: 80,
								},
							},
							Weight: 100,
						},
					},
				},
			},
		},
	}
	virtualService2 := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "test2",
			Namespace:        "default",
		},
		Spec: &networking.VirtualService{
			Hosts:    []string{"test.com"},
			Gateways: []string{"mesh"},
			Tls: []*networking.TLSRoute{
				{
					Match: []*networking.TLSMatchAttributes{
						{
							DestinationSubnets: []string{"12.10.0.0/24", "13.10.0.0/24"},
							Port:               8080,
							SniHosts:           []string{"e", "f", "g"},
						},
					},
					Route: []*networking.RouteDestination{
						{
							Destination: &networking.Destination{
								Host: "test.org",
								Port: &networking.PortSelector{
									Number: 80,
								},
							},
							Weight: 100,
						},
					},
				},
			},
		},
	}
	for _, p := range []*model.Proxy{getProxy(), &dualStackProxy} {
		buildOutboundListeners(t, p, &virtualService2, &virtualService, services...)
	}
}

// Checks for scenarios like https://github.com/istio/istio/issues/49476
func TestOutboundTLSIPv6Only(t *testing.T) {
	services := []*model.Service{
		{
			CreationTime:   tnow,
			Hostname:       host.Name("test.com"),
			DefaultAddress: wildcardIPv4,
			Ports: model.PortList{
				&model.Port{
					Name:     "https",
					Port:     8080,
					Protocol: protocol.HTTPS,
				},
			},
			Resolution: model.Passthrough,
			Attributes: model.ServiceAttributes{
				Namespace:       "default",
				ServiceRegistry: provider.External,
			},
		},
	}

	p := getIPv6Proxy()
	listeners := buildOutboundListeners(t, p, nil, nil, services...)
	if len(listeners) != 1 {
		t.Fatalf("expected %d listeners, found %d", 1, len(listeners))
	}
	l := listeners[0]
	for _, fc := range l.FilterChains {
		if fc.FilterChainMatch == nil {
			t.Fatalf("expected filter chain match for chain %s to be set, found nil", fc.Name)
		}
		if len(fc.FilterChainMatch.ServerNames) == 0 {
			t.Fatalf("expected SNI to be set, found %v", fc.FilterChainMatch.ServerNames)
		}
	}
	log.Printf("Listeners: %v", listeners)
}

// TestOutboundTLSDynamicDNSWildcardServerNames verifies that a DYNAMIC_DNS wildcard ServiceEntry
// with TLS port gets filter_chain_match.server_names set (e.g. ["*.google.com"]) on the per-VIP listener.
func TestOutboundTLSDynamicDNSWildcardServerNames(t *testing.T) {
	const vip = "240.240.0.2"
	const hostname = "*.google.com"
	svc := &model.Service{
		CreationTime:             tnow,
		Hostname:                 host.Name(hostname),
		DefaultAddress:           constants.UnspecifiedIP,
		AutoAllocatedIPv4Address: vip,
		Ports: model.PortList{
			{
				Name:     "https",
				Port:     443,
				Protocol: protocol.TLS,
			},
		},
		Resolution: model.DynamicDNS,
		Attributes: model.ServiceAttributes{
			Namespace: "default",
		},
	}

	proxy := getProxy()
	proxy.Metadata.DNSCapture = true

	listeners := buildOutboundListeners(t, proxy, nil, nil, svc)

	l := xdstest.ExtractListener(vip+"_443", listeners)
	if l == nil {
		t.Fatalf("expected listener %s_443, not found in %d listeners", vip, len(listeners))
	}
	if len(l.FilterChains) == 0 {
		t.Fatal("expected at least one filter chain")
	}
	fc := l.FilterChains[0]
	if fc.FilterChainMatch == nil {
		t.Fatal("expected filter_chain_match to be set for DYNAMIC_DNS wildcard TLS")
	}
	if len(fc.FilterChainMatch.ServerNames) == 0 {
		t.Fatalf("expected filter_chain_match.server_names (e.g. [%q]), got %v", hostname, fc.FilterChainMatch.ServerNames)
	}
	if !slices.Contains(fc.FilterChainMatch.ServerNames, hostname) {
		t.Fatalf("expected server_names to contain %q, got %v", hostname, fc.FilterChainMatch.ServerNames)
	}
}

func TestOutboundListenerConfigWithSidecarHTTPProxy(t *testing.T) {
	sidecarConfig := &config.Config{
		Meta: config.Meta{
			Name:             "sidecar-with-http-proxy",
			Namespace:        "not-default",
			GroupVersionKind: gvk.Sidecar,
		},
		Spec: &networking.Sidecar{
			Egress: []*networking.IstioEgressListener{
				{
					Hosts: []string{"default/*"},
					Port: &networking.SidecarPort{
						Number:   15080,
						Protocol: "HTTP_PROXY",
						Name:     "15080",
					},
					Bind:        "127.0.0.1",
					CaptureMode: networking.CaptureMode_NONE,
				},
			},
		},
	}
	services := []*model.Service{buildService("httpbin.com", wildcardIPv4, protocol.HTTP, tnow.Add(1*time.Second))}

	for _, p := range []*model.Proxy{getProxy(), &dualStackProxy} {
		listeners := buildOutboundListeners(t, p, sidecarConfig, nil, services...)

		if expected := 1; len(listeners) != expected {
			t.Fatalf("expected %d listeners, found %d", expected, len(listeners))
		}
		l := findListenerByPort(listeners, 15080)
		if l == nil {
			t.Fatalf("expected listener on port %d, but not found", 15080)
		}
		if len(l.FilterChains) != 1 {
			t.Fatalf("expected %d filter chains, found %d", 1, len(l.FilterChains))
		} else {
			if !isHTTPFilterChain(l.FilterChains[0]) {
				t.Fatalf("expected http filter chain, found %s", l.FilterChains[1].Filters[0].Name)
			}
			if len(l.ListenerFilters) > 0 {
				t.Fatalf("expected %d listener filter, found %d", 0, len(l.ListenerFilters))
			}
		}
	}
}

func TestGetActualWildcardAndLocalHost(t *testing.T) {
	tests := []struct {
		name     string
		proxy    *model.Proxy
		expected [2]string
	}{
		{
			name: "ipv4 only",
			proxy: &model.Proxy{
				IPAddresses: []string{"1.1.1.1", "127.0.0.1", "2.2.2.2"},
			},
			expected: [2]string{WildcardAddress, LocalhostAddress},
		},
		{
			name: "ipv6 only",
			proxy: &model.Proxy{
				IPAddresses: []string{"1111:2222::1", "::1", "2222:3333::1"},
			},
			expected: [2]string{WildcardIPv6Address, LocalhostIPv6Address},
		},
		{
			name: "mixed ipv4 and ipv6",
			proxy: &model.Proxy{
				IPAddresses: []string{"1111:2222::1", "::1", "127.0.0.1", "2.2.2.2", "2222:3333::1"},
			},
			expected: [2]string{WildcardAddress, LocalhostAddress},
		},
	}
	for _, tt := range tests {
		tt.proxy.DiscoverIPMode()
		wm, lh := getActualWildcardAndLocalHost(tt.proxy)
		if wm != tt.expected[0] && lh != tt.expected[1] {
			t.Errorf("Test %s failed, expected: %s / %s got: %s / %s", tt.name, tt.expected[0], tt.expected[1], wm, lh)
		}
	}
}

func TestGetDualStackActualWildcard(t *testing.T) {
	tests := []struct {
		name     string
		proxy    *model.Proxy
		expected []string
	}{
		{
			name: "ipv4 only",
			proxy: &model.Proxy{
				IPAddresses: []string{"1.1.1.1", "127.0.0.1", "2.2.2.2"},
			},
			expected: []string{WildcardAddress},
		},
		{
			name: "ipv6 only",
			proxy: &model.Proxy{
				IPAddresses: []string{"1111:2222::1", "::1", "2222:3333::1"},
			},
			expected: []string{WildcardIPv6Address},
		},
		{
			name: "mixed ipv4 and ipv6",
			proxy: &model.Proxy{
				IPAddresses: []string{"1111:2222::1", "::1", "127.0.0.1", "2.2.2.2", "2222:3333::1"},
			},
			expected: []string{WildcardAddress, WildcardIPv6Address},
		},
	}
	for _, tt := range tests {
		tt.proxy.DiscoverIPMode()
		actualWildcards, _ := getWildcardsAndLocalHost(tt.proxy.GetIPMode())
		if len(actualWildcards) != len(tt.expected) {
			t.Errorf("Test %s failed, expected: %v got: %v", tt.name, tt.expected, actualWildcards)
		}
	}
}

func TestGetDualStackLocalHost(t *testing.T) {
	tests := []struct {
		name     string
		proxy    *model.Proxy
		expected []string
	}{
		{
			name: "ipv4 only",
			proxy: &model.Proxy{
				IPAddresses: []string{"1.1.1.1", "127.0.0.1", "2.2.2.2"},
			},
			expected: []string{LocalhostAddress},
		},
		{
			name: "ipv6 only",
			proxy: &model.Proxy{
				IPAddresses: []string{"1111:2222::1", "::1", "2222:3333::1"},
			},
			expected: []string{LocalhostIPv6Address},
		},
		{
			name: "mixed ipv4 and ipv6",
			proxy: &model.Proxy{
				IPAddresses: []string{"1111:2222::1", "::1", "127.0.0.1", "2.2.2.2", "2222:3333::1"},
			},
			expected: []string{LocalhostAddress, LocalhostIPv6Address},
		},
	}
	for _, tt := range tests {
		tt.proxy.DiscoverIPMode()
		_, actualLocalHosts := getWildcardsAndLocalHost(tt.proxy.GetIPMode())
		if len(actualLocalHosts) != len(tt.expected) {
			t.Errorf("Test %s failed, expected: %v got: %v", tt.name, tt.expected, actualLocalHosts)
		}
	}
}

// Test to catch new fields in FilterChainMatch message.
func TestFilterChainMatchFields(t *testing.T) {
	fcm := listener.FilterChainMatch{}
	e := reflect.ValueOf(&fcm).Elem()
	// If this fails, that means new fields have been added to FilterChainMatch, filterChainMatchEqual function needs to be updated.
	if e.NumField() != 14 {
		t.Fatalf("Expected 14 fields, got %v. This means we need to update filterChainMatchEqual implementation", e.NumField())
	}
}

func TestInboundListener_PrivilegedPorts(t *testing.T) {
	// Verify that an explicit ingress listener will not bind to privileged ports
	// if proxy is not using Iptables and cannot bind to privileged ports (1-1023).
	//
	// Even if a user explicitly created a Sidecar config with an ingress listener for a privileged port,
	// it is still not worth it creating such a listener if we already known that a proxy will end up
	// rejecting it.
	testPrivilegedPorts(t, func(t *testing.T, proxy *model.Proxy, port uint32) []*listener.Listener {
		// simulate user-defined Sidecar config with an ingress listener for a given port
		sidecarConfig := config.Config{
			Meta: config.Meta{
				Name:             "sidecar-with-ingress-listener",
				Namespace:        proxy.ConfigNamespace,
				GroupVersionKind: gvk.Sidecar,
			},
			Spec: &networking.Sidecar{
				Ingress: []*networking.IstioIngressListener{
					{
						Port: &networking.SidecarPort{
							Number:   port,
							Protocol: "HTTP",
							Name:     strconv.Itoa(int(port)),
						},
						DefaultEndpoint: "127.0.0.1:8080",
					},
				},
			},
		}
		return buildListeners(t, TestOptions{
			Configs: []config.Config{sidecarConfig},
		}, proxy)
	})
}

func TestOutboundListener_PrivilegedPorts(t *testing.T) {
	// Verify that an implicit catch all egress listener will not bind to privileged ports
	// if proxy is not using Iptables and cannot bind to privileged ports (1-1023).
	//
	// It is very common for the catch all egress listener to match services on ports 80 and 443.
	// Therefore, the default behavior should not force users to start from looking for a workaround.
	t.Run("implicit catch all egress listener", func(t *testing.T) {
		testPrivilegedPorts(t, func(t *testing.T, proxy *model.Proxy, port uint32) []*listener.Listener {
			return buildListeners(t, TestOptions{
				Services: []*model.Service{buildServiceWithPort("httpbin.com", int(port), protocol.HTTP, tnow)},
			}, proxy)
		})
	})

	// Verify that an explicit per-port egress listener will not bind to privileged ports
	// if proxy is not using Iptables and cannot bind to privileged ports (1-1023).
	//
	// Even if a user explicitly created a Sidecar config with an egress listener for a privileged port,
	// it is still not worth it creating such a listener if we already known that a proxy will end up
	// rejecting it.
	t.Run("explicit per-port egress listener", func(t *testing.T) {
		testPrivilegedPorts(t, func(t *testing.T, proxy *model.Proxy, port uint32) []*listener.Listener {
			// simulate user-defined Sidecar config with an egress listener for a given port
			sidecarConfig := config.Config{
				Meta: config.Meta{
					Name:             "sidecar-with-per-port-egress-listener",
					Namespace:        proxy.ConfigNamespace,
					GroupVersionKind: gvk.Sidecar,
				},
				Spec: &networking.Sidecar{
					Egress: []*networking.IstioEgressListener{
						{
							Hosts: []string{"default/*"},
							Port: &networking.SidecarPort{
								Number:   port,
								Protocol: "HTTP",
								Name:     strconv.Itoa(int(port)),
							},
						},
					},
				},
			}
			return buildListeners(t, TestOptions{
				Services: []*model.Service{buildServiceWithPort("httpbin.com", int(port), protocol.HTTP, tnow)},
				Configs:  []config.Config{sidecarConfig},
			}, proxy)
		})
	})
}

func testPrivilegedPorts(t *testing.T, buildListeners func(t *testing.T, proxy *model.Proxy, port uint32) []*listener.Listener) {
	privilegedPorts := []uint32{1, 80, 443, 1023}
	unprivilegedPorts := []uint32{1024, 8080, 8443, 15443}
	anyPorts := append(privilegedPorts, unprivilegedPorts...)

	// multiple test cases to ensure that privileged ports get treated differently
	// only under certain conditions, namely
	// 1) proxy explicitly indicated it is not using Iptables
	// 2) proxy explicitly indicated it is not a privileged process (cannot bind to  1-1023)
	cases := []struct {
		name           string
		unprivileged   bool // whether proxy is unprivileged
		mode           model.TrafficInterceptionMode
		ports          []uint32
		expectListener bool // expect listener to be generated
	}{
		{
			name:           "privileged proxy; implicit REDIRECT mode; any ports",
			unprivileged:   false,
			mode:           "",
			ports:          anyPorts,
			expectListener: true,
		},
		{
			name:           "privileged proxy; explicit REDIRECT mode; any ports",
			unprivileged:   false,
			mode:           model.InterceptionRedirect,
			ports:          anyPorts,
			expectListener: true,
		},
		{
			name:           "privileged proxy; explicit TPROXY mode; any ports",
			unprivileged:   false,
			mode:           model.InterceptionTproxy,
			ports:          anyPorts,
			expectListener: true,
		},
		{
			name:           "privileged proxy; explicit NONE mode; any ports",
			unprivileged:   false,
			mode:           model.InterceptionNone,
			ports:          anyPorts,
			expectListener: true,
		},
		{
			name:           "unprivileged proxy; implicit REDIRECT mode; any ports",
			unprivileged:   true,
			mode:           "",
			ports:          anyPorts,
			expectListener: true,
		},
		{
			name:           "unprivileged proxy; explicit REDIRECT mode; any ports",
			unprivileged:   true,
			mode:           model.InterceptionRedirect,
			ports:          anyPorts,
			expectListener: true,
		},
		{
			name:           "unprivileged proxy; explicit TPROXY mode; any ports",
			unprivileged:   true,
			mode:           model.InterceptionTproxy,
			ports:          anyPorts,
			expectListener: true,
		},
		{
			name:           "unprivileged proxy; explicit NONE mode; privileged ports",
			unprivileged:   true,
			mode:           model.InterceptionNone,
			ports:          privilegedPorts,
			expectListener: false,
		},
		{
			name:           "unprivileged proxy; explicit NONE mode; unprivileged ports",
			unprivileged:   true,
			mode:           model.InterceptionNone,
			ports:          unprivilegedPorts,
			expectListener: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, port := range tc.ports {
				t.Run(strconv.Itoa(int(port)), func(t *testing.T) {
					for _, proxy := range []*model.Proxy{getProxy(), &dualStackProxy} {
						proxy.Metadata.UnprivilegedPod = strconv.FormatBool(tc.unprivileged)
						proxy.Metadata.InterceptionMode = tc.mode

						listeners := buildListeners(t, proxy, port)
						found := hasListenerOrFilterChainForPort(listeners, port)
						if tc.expectListener {
							if !found {
								t.Fatalf("expected listener on port %d, but not found", port)
							}
						} else {
							if found {
								t.Fatalf("expected no listener on port %d, but found found one", port)
							}
						}
					}
				})
			}
		})
	}
}

func testOutboundListenerRoute(t *testing.T, services ...*model.Service) {
	t.Helper()
	for _, p := range []*model.Proxy{getProxy(), &dualStackProxy} {
		listeners := buildOutboundListeners(t, p, nil, nil, services...)
		if len(listeners) != 3 {
			t.Fatalf("expected %d listeners, found %d", 3, len(listeners))
		}

		l := findListenerByAddress(listeners, wildcardIPv4)
		if l == nil {
			t.Fatalf("expect listener %s", "0.0.0.0_8080")
		}

		f := l.FilterChains[0].Filters[0]
		cfg, _ := protomarshal.MessageToStructSlow(f.GetTypedConfig())
		rds := cfg.Fields["rds"].GetStructValue().Fields["route_config_name"].GetStringValue()
		if rds != "8080" {
			t.Fatalf("expect routes %s, found %s", "8080", rds)
		}

		l = findListenerByAddress(listeners, "1.2.3.4")
		if l == nil {
			t.Fatalf("expect listener %s", "1.2.3.4_8080")
		}
		f = l.FilterChains[0].Filters[0]
		cfg, _ = protomarshal.MessageToStructSlow(f.GetTypedConfig())
		rds = cfg.Fields["rds"].GetStructValue().Fields["route_config_name"].GetStringValue()
		if rds != "test1.com:8080" {
			t.Fatalf("expect routes %s, found %s", "test1.com:8080", rds)
		}

		l = findListenerByAddress(listeners, "3.4.5.6")
		if l == nil {
			t.Fatalf("expect listener %s", "3.4.5.6_8080")
		}
		f = l.FilterChains[0].Filters[0]
		cfg, _ = protomarshal.MessageToStructSlow(f.GetTypedConfig())
		rds = cfg.Fields["rds"].GetStructValue().Fields["route_config_name"].GetStringValue()
		if rds != "test3.com:8080" {
			t.Fatalf("expect routes %s, found %s", "test3.com:8080", rds)
		}
	}
}

func testOutboundListenerFilterTimeout(t *testing.T, services ...*model.Service) {
	for _, p := range []*model.Proxy{getProxy(), &dualStackProxy} {
		listeners := buildOutboundListeners(t, p, nil, nil, services...)
		if len(listeners) != 2 {
			t.Fatalf("expected %d listeners, found %d", 2, len(listeners))
		}

		explicit := xdstest.ExtractListener("0.0.0.0_8080", listeners)
		if explicit.ListenerFiltersTimeout == nil {
			t.Fatalf("expected timeout disabled, found ContinueOnListenerFiltersTimeout %v, ListenerFiltersTimeout %v",
				explicit.ContinueOnListenerFiltersTimeout,
				explicit.ListenerFiltersTimeout)
		}

		auto := xdstest.ExtractListener("0.0.0.0_9090", listeners)
		if !auto.ContinueOnListenerFiltersTimeout || auto.ListenerFiltersTimeout == nil {
			t.Fatalf("expected timeout enabled, found ContinueOnListenerFiltersTimeout %v, ListenerFiltersTimeout %v",
				auto.ContinueOnListenerFiltersTimeout,
				auto.ListenerFiltersTimeout)
		}
	}
}

func testOutboundListenerConflict(t *testing.T, services ...*model.Service) {
	oldestService := getOldestService(services...)
	for _, proxy := range []*model.Proxy{getProxy(), &dualStackProxy} {
		proxy.DiscoverIPMode()
		listeners := buildOutboundListeners(t, proxy, nil, nil, services...)
		if len(listeners) != 1 {
			t.Fatalf("expected %d listeners, found %d", 1, len(listeners))
		}

		oldestProtocol := oldestService.Ports[0].Protocol
		if oldestProtocol == protocol.MySQL {
			if len(listeners[0].FilterChains) != 1 {
				t.Fatalf("expected %d filter chains, found %d", 1, len(listeners[0].FilterChains))
			} else if !isTCPFilterChain(listeners[0].FilterChains[0]) {
				t.Fatalf("expected tcp filter chain, found %s", listeners[0].FilterChains[1].Filters[0].Name)
			}
		} else if oldestProtocol != protocol.HTTP && oldestProtocol != protocol.TCP {
			if len(listeners[0].FilterChains) != 1 {
				t.Fatalf("expected %d filter chains, found %d", 1, len(listeners[0].FilterChains))
			}
			if !isHTTPFilterChain(listeners[0].FilterChains[0]) {
				t.Fatalf("expected http filter chain, found %s", listeners[0].FilterChains[0].Filters[0].Name)
			}

			if !isTCPFilterChain(listeners[0].DefaultFilterChain) {
				t.Fatalf("expected tcp filter chain, found %s", listeners[0].DefaultFilterChain.Filters[0].Name)
			}

			verifyHTTPFilterChainMatch(t, listeners[0].FilterChains[0])
			verifyHTTPListenerFilters(t, listeners[0].ListenerFilters)

			if listeners[0].ListenerFiltersTimeout.GetSeconds() != 5 {
				t.Fatalf("expected timeout 5s, found  ListenerFiltersTimeout %v",
					listeners[0].ListenerFiltersTimeout)
			}

			f := listeners[0].FilterChains[0].Filters[0]
			cfg, _ := protomarshal.MessageToStructSlow(f.GetTypedConfig())
			rds := cfg.Fields["rds"].GetStructValue().Fields["route_config_name"].GetStringValue()
			expect := fmt.Sprintf("%d", oldestService.Ports[0].Port)
			if rds != expect {
				t.Fatalf("expect routes %s, found %s", expect, rds)
			}
		} else {
			if len(listeners[0].FilterChains) != 1 {
				t.Fatalf("expected %d filter chains, found %d", 1, len(listeners[0].FilterChains))
			}
			if listeners[0].DefaultFilterChain == nil {
				t.Fatal("expected default filter chains, found none")
			}

			_ = getTCPFilterChain(t, listeners[0])
			http := getHTTPFilterChain(t, listeners[0])

			verifyHTTPFilterChainMatch(t, http)
			verifyHTTPListenerFilters(t, listeners[0].ListenerFilters)

			if listeners[0].ListenerFiltersTimeout == nil {
				t.Fatalf("expected timeout, found ContinueOnListenerFiltersTimeout %v, ListenerFiltersTimeout %v",
					listeners[0].ContinueOnListenerFiltersTimeout,
					listeners[0].ListenerFiltersTimeout)
			}
		}
	}
}

func getFilterChains(l *listener.Listener) []*listener.FilterChain {
	res := l.FilterChains
	if l.DefaultFilterChain != nil {
		res = append(res, l.DefaultFilterChain)
	}
	return res
}

func getTCPFilterChain(t *testing.T, l *listener.Listener) *listener.FilterChain {
	t.Helper()
	for _, fc := range getFilterChains(l) {
		for _, f := range fc.Filters {
			if f.Name == wellknown.TCPProxy {
				return fc
			}
		}
	}
	t.Fatal("tcp filter chain not found")
	return nil
}

func getTCPFilter(fc *listener.FilterChain) *listener.Filter {
	for _, f := range fc.Filters {
		if f.Name == wellknown.TCPProxy {
			return f
		}
	}
	return nil
}

func getHTTPFilter(fc *listener.FilterChain) *listener.Filter {
	for _, f := range fc.Filters {
		if f.Name == wellknown.HTTPConnectionManager {
			return f
		}
	}
	return nil
}

func getHTTPFilterChain(t *testing.T, l *listener.Listener) *listener.FilterChain {
	t.Helper()
	for _, fc := range getFilterChains(l) {
		for _, f := range fc.Filters {
			if f.Name == wellknown.HTTPConnectionManager {
				return fc
			}
		}
	}
	t.Fatal("tcp filter chain not found")
	return nil
}

func testInboundListenerConfig(t *testing.T, proxy *model.Proxy, services ...*model.Service) {
	t.Helper()
	listeners := buildListeners(t, TestOptions{Services: services}, proxy)
	verifyFilterChainMatch(t, xdstest.ExtractListener(model.VirtualInboundListenerName, listeners))
}

func testInboundListenerConfigWithConflictPort(t *testing.T, proxy *model.Proxy, services ...*model.Service) {
	t.Helper()
	listeners := buildListeners(t, TestOptions{Services: services}, proxy)
	virtualListener := xdstest.ExtractListener(model.VirtualInboundListenerName, listeners)
	for _, fc := range virtualListener.FilterChains {
		if fc.FilterChainMatch.DestinationPort.GetValue() == 15021 {
			t.Fatal("port 15021 should not be included in inbound listener")
		}
	}
}

func testInboundListenerConfigWithGrpc(t *testing.T, proxy *model.Proxy, services ...*model.Service) {
	t.Helper()
	listeners := buildListeners(t, TestOptions{Services: services}, proxy)
	l := xdstest.ExtractListener(model.VirtualInboundListenerName, listeners)
	listenertest.VerifyListener(t, l, listenertest.ListenerTest{
		FilterChains: []listenertest.FilterChainTest{
			{
				Port:        8080,
				HTTPFilters: []string{wellknown.HTTPGRPCStats},
			},
		},
	})
}

func testInboundListenerConfigWithSidecarIngressPortMergeServicePort(t *testing.T, proxy *model.Proxy, services ...*model.Service) {
	t.Helper()
	sidecarConfig := config.Config{
		Meta: config.Meta{
			Name:             "foo",
			Namespace:        "not-default",
			GroupVersionKind: gvk.Sidecar,
		},
		Spec: &networking.Sidecar{
			Ingress: []*networking.IstioIngressListener{
				{
					Port: &networking.SidecarPort{
						Number:   8083,
						Protocol: "HTTP",
						Name:     "uds",
					},
					Bind:            "1.1.1.1",
					DefaultEndpoint: "127.0.0.1:8083",
				},
				{
					Port: &networking.SidecarPort{
						Number:   8084,
						Protocol: "HTTP",
						Name:     "uds",
					},
					Bind:            "1.1.1.1",
					DefaultEndpoint: "127.0.0.1:8084",
				},
				{
					// not conflict with service port
					Port: &networking.SidecarPort{
						Number:   80,
						Protocol: "HTTP",
						Name:     "uds",
					},
					Bind:            "1.1.1.1",
					DefaultEndpoint: "127.0.0.1:80",
				},
				{
					// conflict with service target port
					Port: &networking.SidecarPort{
						Number:   8080,
						Protocol: "HTTP",
						Name:     "uds",
					},
					Bind:            "1.1.1.1",
					DefaultEndpoint: "127.0.0.1:8080",
				},
			},
		},
	}
	listeners := buildListeners(t, TestOptions{
		Services: services,
		Configs:  []config.Config{sidecarConfig},
	}, proxy)
	l := xdstest.ExtractListener(model.VirtualInboundListenerName, listeners)
	if len(l.FilterChains) != 14 {
		t.Fatalf("expected %d listener filter chains, found %d", 14, len(l.FilterChains))
	}
	verifyFilterChainMatch(t, l)
}

func testInboundListenerConfigWithSidecar(t *testing.T, proxy *model.Proxy, services ...*model.Service) {
	t.Helper()
	sidecarConfig := config.Config{
		Meta: config.Meta{
			Name:             "foo",
			Namespace:        "not-default",
			GroupVersionKind: gvk.Sidecar,
		},
		Spec: &networking.Sidecar{
			Ingress: []*networking.IstioIngressListener{
				{
					Port: &networking.SidecarPort{
						Number:   8080,
						Protocol: "unknown",
						Name:     "uds",
					},
					Bind:            "1.1.1.1",
					DefaultEndpoint: "127.0.0.1:80",
				},
			},
		},
	}
	listeners := buildListeners(t, TestOptions{
		Services: services,
		Configs:  []config.Config{sidecarConfig},
	}, proxy)
	l := xdstest.ExtractListener(model.VirtualInboundListenerName, listeners)
	verifyFilterChainMatch(t, l)
}

func testInboundListenerConfigWithSidecarConflictPort(t *testing.T, proxy *model.Proxy, services ...*model.Service) {
	t.Helper()
	sidecarConfig := config.Config{
		Meta: config.Meta{
			Name:             "foo",
			Namespace:        "not-default",
			GroupVersionKind: gvk.Sidecar,
		},
		Spec: &networking.Sidecar{
			Ingress: []*networking.IstioIngressListener{
				{
					Port: &networking.SidecarPort{
						Number:   15021,
						Protocol: "unknown",
						Name:     "uds",
					},
					CaptureMode:     2, // None
					Bind:            "0.0.0.0",
					DefaultEndpoint: "127.0.0.1:80",
				},
			},
		},
	}
	listeners := buildListeners(t, TestOptions{
		Services: services,
		Configs:  []config.Config{sidecarConfig},
	}, proxy)
	for _, l := range listeners {
		if l.Name == "1.1.1.1_15021" {
			t.Fatalf("unexpected listener with name %s", l.Name)
		}
	}
}

func testInboundListenerConfigWithSidecarWithoutServices(t *testing.T, proxy *model.Proxy) {
	t.Helper()

	sidecarConfig := config.Config{
		Meta: config.Meta{
			Name:             "foo-without-service",
			Namespace:        "not-default",
			GroupVersionKind: gvk.Sidecar,
		},
		Spec: &networking.Sidecar{
			Ingress: []*networking.IstioIngressListener{
				{
					Port: &networking.SidecarPort{
						Number:   8080,
						Protocol: "unknown",
						Name:     "uds",
					},
					Bind:            "1.1.1.1",
					DefaultEndpoint: "127.0.0.1:80",
				},
			},
		},
	}
	listeners := buildListeners(t, TestOptions{
		Configs: []config.Config{sidecarConfig},
	}, proxy)
	l := xdstest.ExtractListener(model.VirtualInboundListenerName, listeners)
	verifyFilterChainMatch(t, l)
}

func testInboundListenerConfigWithoutService(t *testing.T, proxy *model.Proxy) {
	t.Helper()
	listeners := buildListeners(t, TestOptions{}, proxy)
	l := xdstest.ExtractListener(model.VirtualInboundListenerName, listeners)
	verifyFilterChainMatch(t, l)
}

func verifyHTTPListenerFilters(t *testing.T, lfilters []*listener.ListenerFilter) {
	t.Helper()
	if len(lfilters) != 1 {
		t.Fatalf("expected %d listener filter, found %d", 1, len(lfilters))
	}
	if lfilters[0].Name != wellknown.HTTPInspector {
		t.Fatalf("expected listener filters not found, got %v", lfilters)
	}
}

func verifyHTTPFilterChainMatch(t *testing.T, fc *listener.FilterChain) {
	t.Helper()
	if fc.FilterChainMatch.TransportProtocol != xdsfilters.RawBufferTransportProtocol {
		t.Fatalf("expect %q transport protocol, found %q", xdsfilters.RawBufferTransportProtocol, fc.FilterChainMatch.TransportProtocol)
	}

	if !reflect.DeepEqual(plaintextHTTPALPNs, fc.FilterChainMatch.ApplicationProtocols) {
		t.Fatalf("expected %d application protocols, %v got %v",
			len(plaintextHTTPALPNs), plaintextHTTPALPNs, fc.FilterChainMatch.ApplicationProtocols)
	}

	hcm := &hcm.HttpConnectionManager{}
	if err := getFilterConfig(getHTTPFilter(fc), hcm); err != nil {
		t.Fatalf("failed to get HCM, config %v", hcm)
	}

	hasAlpn := hasAlpnFilter(hcm.HttpFilters)

	if !hasAlpn {
		t.Fatal("ALPN filter is not found")
	}
}

func hasAlpnFilter(filters []*hcm.HttpFilter) bool {
	for _, f := range filters {
		if f.Name == xdsfilters.AlpnFilterName {
			return true
		}
	}
	return false
}

func isHTTPFilterChain(fc *listener.FilterChain) bool {
	return getHTTPFilter(fc) != nil
}

func isTCPFilterChain(fc *listener.FilterChain) bool {
	return getTCPFilter(fc) != nil
}

func testOutboundListenerConfigWithSidecar(t *testing.T, services ...*model.Service) {
	t.Helper()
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
						Number:   9000,
						Protocol: "GRPC",
						Name:     "uds",
					},
					Hosts: []string{"*/*"},
				},
				{
					Port: &networking.SidecarPort{
						Number:   3306,
						Protocol: string(protocol.MySQL),
						Name:     "MySQL",
					},
					Bind:  "8.8.8.8",
					Hosts: []string{"*/*"},
				},
				{
					Port: &networking.SidecarPort{
						Number:   8888,
						Protocol: "unknown",
						Name:     "unknown",
					},
					Bind:  "2.2.2.2",
					Hosts: []string{"*/*"},
				},
				{
					Hosts: []string{"*/*"},
				},
			},
		},
	}

	// enable mysql filter that is used here
	test.SetForTest(t, &features.EnableMysqlFilter, true)
	for _, p := range []*model.Proxy{getProxy(), &dualStackProxy} {
		listeners := buildOutboundListeners(t, p, sidecarConfig, nil, services...)
		if len(listeners) != 4 {
			t.Fatalf("expected %d listeners, found %d", 4, len(listeners))
		}

		l := findListenerByPort(listeners, 8080)
		if len(l.FilterChains) != 1 {
			t.Fatalf("expected %d filter chains, found %d", 1, len(l.FilterChains))
		}
		if !isHTTPFilterChain(l.FilterChains[0]) {
			t.Fatalf("expected http filter chain, found %s", l.FilterChains[0].Filters[0].Name)
		}

		if !isTCPFilterChain(l.DefaultFilterChain) {
			t.Fatalf("expected tcp filter chain, found %s", l.DefaultFilterChain.Filters[0].Name)
		}

		verifyHTTPFilterChainMatch(t, l.FilterChains[0])
		verifyHTTPListenerFilters(t, l.ListenerFilters)

		if l := findListenerByPort(listeners, 3306); !isMysqlListener(l) {
			t.Fatalf("expected MySQL listener on port 3306, found %v", l)
		}

		if l := findListenerByPort(listeners, 9000); !isHTTPListener(l) {
			t.Fatalf("expected HTTP listener on port 9000, found TCP\n%v", l)
		}

		l = findListenerByPort(listeners, 8888)
		if len(l.FilterChains) != 1 {
			t.Fatalf("expected %d filter chains, found %d", 1, len(l.FilterChains))
		}
		if !isHTTPFilterChain(l.FilterChains[0]) {
			t.Fatalf("expected http filter chain, found %s", l.FilterChains[0].Filters[0].Name)
		}

		if !isTCPFilterChain(l.DefaultFilterChain) {
			t.Fatalf("expected tcp filter chain, found %s", l.DefaultFilterChain.Filters[0].Name)
		}

		verifyHTTPFilterChainMatch(t, l.FilterChains[0])
		verifyHTTPListenerFilters(t, l.ListenerFilters)
	}
}

func TestVirtualListeners_TrafficRedirectionEnabled(t *testing.T) {
	cases := []struct {
		name string
		mode model.TrafficInterceptionMode
	}{
		{
			name: "empty value",
			mode: "",
		},
		{
			name: "unknown value",
			mode: model.TrafficInterceptionMode("UNKNOWN_VALUE"),
		},
		{
			name: string(model.InterceptionTproxy),
			mode: model.InterceptionTproxy,
		},
		{
			name: string(model.InterceptionRedirect),
			mode: model.InterceptionRedirect,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			listeners := buildListeners(t, TestOptions{}, &model.Proxy{Metadata: &model.NodeMetadata{InterceptionMode: tc.mode}})

			if l := xdstest.ExtractListener(model.VirtualInboundListenerName, listeners); l == nil {
				t.Fatal("did not generate virtual inbound listener")
			}

			if l := xdstest.ExtractListener(model.VirtualOutboundListenerName, listeners); l == nil {
				t.Fatal("did not generate virtual outbound listener")
			}
		})
	}
}

func TestVirtualListeners_TrafficRedirectionDisabled(t *testing.T) {
	listeners := buildListeners(t, TestOptions{}, &model.Proxy{Metadata: &model.NodeMetadata{InterceptionMode: model.InterceptionNone}})
	if l := xdstest.ExtractListener(model.VirtualInboundListenerName, listeners); l != nil {
		t.Fatal("unexpectedly generated virtual inbound listener")
	}

	if l := xdstest.ExtractListener(model.VirtualOutboundListenerName, listeners); l != nil {
		t.Fatal("unexpectedly generated virtual outbound listener")
	}
}

func TestOutboundListenerAccessLogs(t *testing.T) {
	m := mesh.DefaultMeshConfig()
	m.AccessLogFile = "foo"
	listeners := buildListeners(t, TestOptions{MeshConfig: m}, nil)
	validateAccessLog(t, xdstest.ExtractListener(model.VirtualOutboundListenerName, listeners), "")

	// Update MeshConfig
	m.AccessLogFormat = "format modified"
	// Trigger MeshConfig change and validate that access log is recomputed.
	accessLogBuilder.reset()
	listeners = buildListeners(t, TestOptions{MeshConfig: m}, nil)

	// Validate that access log filter uses the new format.
	validateAccessLog(t, xdstest.ExtractListener(model.VirtualOutboundListenerName, listeners), "format modified\n")
}

func TestListenerAccessLogs(t *testing.T) {
	t.Helper()
	m := mesh.DefaultMeshConfig()
	m.AccessLogFile = "foo"
	listeners := buildListeners(t, TestOptions{MeshConfig: m}, nil)
	for _, l := range listeners {
		if l.AccessLog == nil {
			t.Fatalf("expected access log configuration for %v", l)
		}
		if l.AccessLog[0].Filter == nil {
			t.Fatal("expected filter config in listener access log configuration")
		}
	}
}

func validateAccessLog(t *testing.T, l *listener.Listener, format string) {
	t.Helper()
	if l == nil {
		t.Fatal("nil listener")
	}

	fc := &tcp.TcpProxy{}
	if err := getFilterConfig(xdstest.ExtractFilterChain("virtualOutbound-catchall-tcp", l).Filters[0], fc); err != nil {
		t.Fatalf("failed to get TCP Proxy config: %s", err)
	}
	if fc.AccessLog == nil {
		t.Fatal("expected access log configuration")
	}
	cfg, _ := protomarshal.MessageToStructSlow(fc.AccessLog[0].GetTypedConfig())
	textFormat := cfg.GetFields()["log_format"].GetStructValue().GetFields()["text_format_source"].GetStructValue().
		GetFields()["inline_string"].GetStringValue()
	if format != "" && textFormat != format {
		t.Fatalf("expected format to be %s, but got %s", format, textFormat)
	}
}

func TestHttpProxyListener(t *testing.T) {
	m := mesh.DefaultMeshConfig()
	m.ProxyHttpPort = 15007
	listeners := buildListeners(t, TestOptions{MeshConfig: m}, nil)
	httpProxy := xdstest.ExtractListener("127.0.0.1_15007", listeners)
	f := httpProxy.FilterChains[0].Filters[0]
	cfg, _ := protomarshal.MessageToStructSlow(f.GetTypedConfig())

	if httpProxy.Address.GetSocketAddress().GetPortValue() != 15007 {
		t.Log(xdstest.Dump(t, httpProxy))
		t.Fatalf("expected http proxy is not listening on %d, but on port %d", 15007,
			httpProxy.Address.GetSocketAddress().GetPortValue())
	}
	if !strings.HasPrefix(cfg.Fields["stat_prefix"].GetStringValue(), "outbound_") {
		t.Log(xdstest.Dump(t, httpProxy))
		t.Fatalf("expected http proxy stat prefix to have outbound, %s", cfg.Fields["stat_prefix"].GetStringValue())
	}
}

func TestHttpProxyListenerPerWorkload(t *testing.T) {
	listeners := buildListeners(t, TestOptions{}, &model.Proxy{Metadata: &model.NodeMetadata{HTTPProxyPort: "15007"}})
	httpProxy := xdstest.ExtractListener("127.0.0.1_15007", listeners)
	f := httpProxy.FilterChains[0].Filters[0]
	cfg, _ := protomarshal.MessageToStructSlow(f.GetTypedConfig())

	if httpProxy.Address.GetSocketAddress().GetPortValue() != 15007 {
		t.Fatalf("expected http proxy is not listening on %d, but on port %d", 15007,
			httpProxy.Address.GetSocketAddress().GetPortValue())
	}
	if !strings.HasPrefix(cfg.Fields["stat_prefix"].GetStringValue(), "outbound_") {
		t.Fatalf("expected http proxy stat prefix to have outbound, %s", cfg.Fields["stat_prefix"].GetStringValue())
	}
}

func TestHttpProxyListener_Tracing(t *testing.T) {
	customTagsTest := []struct {
		name             string
		in               *meshconfig.Tracing
		out              *hcm.HttpConnectionManager_Tracing
		tproxy           *model.Proxy
		envPilotSampling float64
	}{
		{
			name:             "random-sampling-env",
			tproxy:           getProxy(),
			envPilotSampling: 80.0,
			in: &meshconfig.Tracing{
				Tracer:           nil,
				CustomTags:       nil,
				MaxPathTagLength: 0,
				Sampling:         0,
			},
			out: &hcm.HttpConnectionManager_Tracing{
				MaxPathTagLength: nil,
				ClientSampling: &xdstype.Percent{
					Value: 100.0,
				},
				RandomSampling: &xdstype.Percent{
					Value: 80.0,
				},
				OverallSampling: &xdstype.Percent{
					Value: 100.0,
				},
				CustomTags: customTracingTags(),
			},
		},
		{
			name:             "random-sampling-env-and-meshconfig",
			tproxy:           getProxy(),
			envPilotSampling: 80.0,
			in: &meshconfig.Tracing{
				Tracer:           nil,
				CustomTags:       nil,
				MaxPathTagLength: 0,
				Sampling:         10,
			},
			out: &hcm.HttpConnectionManager_Tracing{
				MaxPathTagLength: nil,
				ClientSampling: &xdstype.Percent{
					Value: 100.0,
				},
				RandomSampling: &xdstype.Percent{
					Value: 10.0,
				},
				OverallSampling: &xdstype.Percent{
					Value: 100.0,
				},
				CustomTags: customTracingTags(),
			},
		},
		{
			name:             "random-sampling-too-low-env",
			tproxy:           getProxy(),
			envPilotSampling: -1,
			in: &meshconfig.Tracing{
				Tracer:           nil,
				CustomTags:       nil,
				MaxPathTagLength: 0,
				Sampling:         300,
			},
			out: &hcm.HttpConnectionManager_Tracing{
				MaxPathTagLength: nil,
				ClientSampling: &xdstype.Percent{
					Value: 100.0,
				},
				RandomSampling: &xdstype.Percent{
					Value: 1.0,
				},
				OverallSampling: &xdstype.Percent{
					Value: 100.0,
				},
				CustomTags: customTracingTags(),
			},
		},
		{
			name:             "random-sampling-too-high-meshconfig",
			tproxy:           getProxy(),
			envPilotSampling: 80.0,
			in: &meshconfig.Tracing{
				Tracer:           nil,
				CustomTags:       nil,
				MaxPathTagLength: 0,
				Sampling:         300,
			},
			out: &hcm.HttpConnectionManager_Tracing{
				MaxPathTagLength: nil,
				ClientSampling: &xdstype.Percent{
					Value: 100.0,
				},
				RandomSampling: &xdstype.Percent{
					Value: 1.0,
				},
				OverallSampling: &xdstype.Percent{
					Value: 100.0,
				},
				CustomTags: customTracingTags(),
			},
		},
		{
			name:             "random-sampling-too-high-env",
			tproxy:           getProxy(),
			envPilotSampling: 2000.0,
			in: &meshconfig.Tracing{
				Tracer:           nil,
				CustomTags:       nil,
				MaxPathTagLength: 0,
				Sampling:         300,
			},
			out: &hcm.HttpConnectionManager_Tracing{
				MaxPathTagLength: nil,
				ClientSampling: &xdstype.Percent{
					Value: 100.0,
				},
				RandomSampling: &xdstype.Percent{
					Value: 1.0,
				},
				OverallSampling: &xdstype.Percent{
					Value: 100.0,
				},
				CustomTags: customTracingTags(),
			},
		},
		{
			// upstream will set the default to 256 per
			// its documentation
			name:   "tag-max-path-length-not-set-default",
			tproxy: getProxy(),
			in: &meshconfig.Tracing{
				Tracer:           nil,
				CustomTags:       nil,
				MaxPathTagLength: 0,
				Sampling:         0,
			},
			out: &hcm.HttpConnectionManager_Tracing{
				MaxPathTagLength: nil,
				ClientSampling: &xdstype.Percent{
					Value: 100.0,
				},
				RandomSampling: &xdstype.Percent{
					Value: 1.0,
				},
				OverallSampling: &xdstype.Percent{
					Value: 100.0,
				},
				CustomTags: customTracingTags(),
			},
		},
		{
			name:   "tag-max-path-length-set-to-1024",
			tproxy: getProxy(),
			in: &meshconfig.Tracing{
				Tracer:           nil,
				CustomTags:       nil,
				MaxPathTagLength: 1024,
				Sampling:         0,
			},
			out: &hcm.HttpConnectionManager_Tracing{
				MaxPathTagLength: &wrappers.UInt32Value{
					Value: 1024,
				},
				ClientSampling: &xdstype.Percent{
					Value: 100.0,
				},
				RandomSampling: &xdstype.Percent{
					Value: 1.0,
				},
				OverallSampling: &xdstype.Percent{
					Value: 100.0,
				},
				CustomTags: customTracingTags(),
			},
		},
		{
			name:   "custom-tags-sidecar",
			tproxy: getProxy(),
			in: &meshconfig.Tracing{
				CustomTags: map[string]*meshconfig.Tracing_CustomTag{
					"custom_tag_env": {
						Type: &meshconfig.Tracing_CustomTag_Environment{
							Environment: &meshconfig.Tracing_Environment{
								Name:         "custom_tag_env-var",
								DefaultValue: "custom-tag-env-default",
							},
						},
					},
					"custom_tag_request_header": {
						Type: &meshconfig.Tracing_CustomTag_Header{
							Header: &meshconfig.Tracing_RequestHeader{
								Name:         "custom_tag_request_header_name",
								DefaultValue: "custom-defaulted-value-request-header",
							},
						},
					},
					// leave this in non-alphanumeric order to verify
					// the stable sorting doing when creating the custom tag filter
					"custom_tag_literal": {
						Type: &meshconfig.Tracing_CustomTag_Literal{
							Literal: &meshconfig.Tracing_Literal{
								Value: "literal-value",
							},
						},
					},
				},
			},
			out: &hcm.HttpConnectionManager_Tracing{
				ClientSampling: &xdstype.Percent{
					Value: 100.0,
				},
				RandomSampling: &xdstype.Percent{
					Value: 1.0,
				},
				OverallSampling: &xdstype.Percent{
					Value: 100.0,
				},
				CustomTags: append([]*tracing.CustomTag{
					{
						Tag: "custom_tag_env",
						Type: &tracing.CustomTag_Environment_{
							Environment: &tracing.CustomTag_Environment{
								Name:         "custom_tag_env-var",
								DefaultValue: "custom-tag-env-default",
							},
						},
					},
					{
						Tag: "custom_tag_literal",
						Type: &tracing.CustomTag_Literal_{
							Literal: &tracing.CustomTag_Literal{
								Value: "literal-value",
							},
						},
					},
					{
						Tag: "custom_tag_request_header",
						Type: &tracing.CustomTag_RequestHeader{
							RequestHeader: &tracing.CustomTag_Header{
								Name:         "custom_tag_request_header_name",
								DefaultValue: "custom-defaulted-value-request-header",
							},
						},
					},
				}, customTracingTags()...),
			},
		},
		{
			name:   "custom-tracing-gateways",
			tproxy: &proxyGateway,
			in: &meshconfig.Tracing{
				MaxPathTagLength: 100,
				CustomTags: map[string]*meshconfig.Tracing_CustomTag{
					"custom_tag_request_header": {
						Type: &meshconfig.Tracing_CustomTag_Header{
							Header: &meshconfig.Tracing_RequestHeader{
								Name:         "custom_tag_request_header_name",
								DefaultValue: "custom-defaulted-value-request-header",
							},
						},
					},
				},
			},
			out: &hcm.HttpConnectionManager_Tracing{
				ClientSampling: &xdstype.Percent{
					Value: 100.0,
				},
				RandomSampling: &xdstype.Percent{
					Value: 1.0,
				},
				OverallSampling: &xdstype.Percent{
					Value: 100.0,
				},
				MaxPathTagLength: &wrappers.UInt32Value{
					Value: 100,
				},
				CustomTags: append([]*tracing.CustomTag{
					{
						Tag: "custom_tag_request_header",
						Type: &tracing.CustomTag_RequestHeader{
							RequestHeader: &tracing.CustomTag_Header{
								Name:         "custom_tag_request_header_name",
								DefaultValue: "custom-defaulted-value-request-header",
							},
						},
					},
				}, customTracingTags()...),
			},
		},
	}
	for _, tc := range customTagsTest {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envPilotSampling != 0.0 {
				test.SetForTest(t, &features.TraceSampling, tc.envPilotSampling)
			}

			m := mesh.DefaultMeshConfig()
			m.ProxyHttpPort = 15007
			m.EnableTracing = true
			m.DefaultConfig = &meshconfig.ProxyConfig{
				Tracing: &meshconfig.Tracing{
					CustomTags:       tc.in.CustomTags,
					MaxPathTagLength: tc.in.MaxPathTagLength,
					Sampling:         tc.in.Sampling,
				},
				DiscoveryAddress: "istiod.istio-system.svc:15012",
			}
			listeners := buildListeners(t, TestOptions{MeshConfig: m}, nil)
			httpProxy := xdstest.ExtractListener("127.0.0.1_15007", listeners)
			f := httpProxy.FilterChains[0].Filters[0]
			verifyHTTPConnectionManagerFilter(t, f, tc.out, tc.name)
		})
	}
}

func customTracingTags() []*tracing.CustomTag {
	return append(slices.Clone(optionalPolicyTags),
		&tracing.CustomTag{
			Tag: "istio.canonical_revision",
			Type: &tracing.CustomTag_Literal_{
				Literal: &tracing.CustomTag_Literal{
					Value: "latest",
				},
			},
		},
		&tracing.CustomTag{
			Tag: "istio.canonical_service",
			Type: &tracing.CustomTag_Literal_{
				Literal: &tracing.CustomTag_Literal{
					Value: "unknown",
				},
			},
		},
		&tracing.CustomTag{
			Tag: "istio.cluster_id",
			Type: &tracing.CustomTag_Literal_{
				Literal: &tracing.CustomTag_Literal{
					Value: "unknown",
				},
			},
		},
		&tracing.CustomTag{
			Tag: "istio.mesh_id",
			Type: &tracing.CustomTag_Literal_{
				Literal: &tracing.CustomTag_Literal{
					Value: "unknown",
				},
			},
		},
		&tracing.CustomTag{
			Tag: "istio.namespace",
			Type: &tracing.CustomTag_Literal_{
				Literal: &tracing.CustomTag_Literal{
					Value: "default",
				},
			},
		})
}

func verifyHTTPConnectionManagerFilter(t *testing.T, f *listener.Filter, expected *hcm.HttpConnectionManager_Tracing, name string) {
	t.Helper()
	if f.Name == wellknown.HTTPConnectionManager {
		cmgr := &hcm.HttpConnectionManager{}
		err := getFilterConfig(f, cmgr)
		if err != nil {
			t.Fatal(err)
		}

		if diff := cmp.Diff(cmgr.GetTracing(), expected, protocmp.Transform()); diff != "" {
			t.Fatalf("Testcase failure: %s custom tags did match not expected output; diff: %v", name, diff)
		}
	}
}

func TestOutboundListenerConfig_TCPFailThrough(t *testing.T) {
	// Add a service and verify it's config
	services := []*model.Service{
		buildService("test1.com", wildcardIPv4, protocol.HTTP, tnow),
	}
	listeners := buildListeners(t, TestOptions{Services: services}, nil)
	l := xdstest.ExtractListener("0.0.0.0_8080", listeners)
	if l == nil {
		t.Fatal("failed to find listener")
	}
	if len(l.FilterChains) != 1 {
		t.Fatalf("expected %d filter chains, found %d", 1, len(l.FilterChains))
	}

	verifyHTTPFilterChainMatch(t, l.FilterChains[0])
	verifyPassThroughTCPFilterChain(t, l.DefaultFilterChain)
	verifyHTTPListenerFilters(t, l.ListenerFilters)
}

func verifyPassThroughTCPFilterChain(t *testing.T, fc *listener.FilterChain) {
	t.Helper()
	f := fc.Filters[0]
	expectedStatPrefix := util.PassthroughCluster
	cfg, _ := protomarshal.MessageToStructSlow(f.GetTypedConfig())
	statPrefix := cfg.Fields["stat_prefix"].GetStringValue()
	if statPrefix != expectedStatPrefix {
		t.Fatalf("expected listener to contain stat_prefix %s, found %s", expectedStatPrefix, statPrefix)
	}
}

func verifyOutboundTCPListenerHostname(t *testing.T, l *listener.Listener, hostname host.Name) {
	t.Helper()
	if len(l.FilterChains) != 1 {
		t.Fatalf("expected %d filter chains, found %d", 1, len(l.FilterChains))
	}
	fc := l.FilterChains[0]
	f := getTCPFilter(fc)
	if f == nil {
		t.Fatal("expected TCP filters, found none")
	}
	expectedStatPrefix := fmt.Sprintf("outbound|8080||%s", hostname)
	cfg, _ := protomarshal.MessageToStructSlow(f.GetTypedConfig())
	statPrefix := cfg.Fields["stat_prefix"].GetStringValue()
	if statPrefix != expectedStatPrefix {
		t.Fatalf("expected listener to contain stat_prefix %s, found %s", expectedStatPrefix, statPrefix)
	}
}

func verifyFilterChainMatch(t *testing.T, listener *listener.Listener) {
	t.Helper()
	httpFilters := []string{
		xdsfilters.MxFilterName,
		xdsfilters.GrpcStats.Name,
		xdsfilters.Fault.Name,
		xdsfilters.Cors.Name,
		wellknown.Router,
	}
	httpNetworkFilters := []string{xdsfilters.MxFilterName, wellknown.HTTPConnectionManager}
	tcpNetworkFilters := []string{xdsfilters.MxFilterName, wellknown.TCPProxy}
	verifyInboundFilterChains(t, listener, httpFilters, httpNetworkFilters, tcpNetworkFilters)
}

func verifyInboundFilterChains(t *testing.T, listener *listener.Listener, httpFilters []string, httpNetworkFilters []string, tcpNetworkFilters []string) {
	t.Helper()
	listenertest.VerifyListener(t, listener, listenertest.ListenerTest{
		FilterChains: []listenertest.FilterChainTest{
			{
				Name:       model.VirtualInboundBlackholeFilterChainName,
				Port:       15006,
				TotalMatch: true,
			},
			{
				Name:           model.VirtualInboundCatchAllHTTPFilterChainName,
				Type:           listenertest.MTLSHTTP,
				HTTPFilters:    httpFilters,
				NetworkFilters: httpNetworkFilters,
				TotalMatch:     true,
			},
			{
				Name:           model.VirtualInboundCatchAllHTTPFilterChainName,
				Type:           listenertest.PlainHTTP,
				HTTPFilters:    httpFilters,
				NetworkFilters: httpNetworkFilters,
				TotalMatch:     true,
			},
			{
				Name:           model.VirtualInboundListenerName,
				Type:           listenertest.MTLSTCP,
				HTTPFilters:    []string{},
				NetworkFilters: tcpNetworkFilters,
				TotalMatch:     true,
			},
			{
				Name:           model.VirtualInboundListenerName,
				Type:           listenertest.PlainTCP,
				HTTPFilters:    []string{},
				NetworkFilters: tcpNetworkFilters,
				TotalMatch:     true,
			},
			{
				Name:           model.VirtualInboundListenerName,
				Type:           listenertest.StandardTLS,
				HTTPFilters:    []string{},
				NetworkFilters: tcpNetworkFilters,
				TotalMatch:     true,
			},
		},
	})
}

func getOldestService(services ...*model.Service) *model.Service {
	var oldestService *model.Service
	for _, s := range services {
		if oldestService == nil || s.CreationTime.Before(oldestService.CreationTime) {
			oldestService = s
		}
	}
	return oldestService
}

func getFilterConfig(filter *listener.Filter, out proto.Message) error {
	switch c := filter.ConfigType.(type) {
	case *listener.Filter_TypedConfig:
		if err := c.TypedConfig.UnmarshalTo(out); err != nil {
			return err
		}
	}
	return nil
}

func buildOutboundListeners(t *testing.T, proxy *model.Proxy, sidecarConfig *config.Config,
	virtualService *config.Config, services ...*model.Service,
) []*listener.Listener {
	t.Helper()
	m := mesh.DefaultMeshConfig()
	m.ProtocolDetectionTimeout = durationpb.New(5 * time.Second)
	cg := NewConfigGenTest(t, TestOptions{
		Services:       services,
		ConfigPointers: []*config.Config{sidecarConfig, virtualService},
		MeshConfig:     m,
	})
	listeners := NewListenerBuilder(proxy, cg.env.PushContext()).buildSidecarOutboundListeners(cg.SetupProxy(proxy), cg.env.PushContext())
	xdstest.ValidateListeners(t, listeners)
	return listeners
}

func isHTTPListener(listener *listener.Listener) bool {
	return slices.ContainsFunc(listener.GetFilterChains(), isHTTPFilterChain)
}

func isMysqlListener(listener *listener.Listener) bool {
	if len(listener.FilterChains) > 0 && len(listener.FilterChains[0].Filters) > 0 {
		return listener.FilterChains[0].Filters[0].Name == wellknown.MySQLProxy
	}
	return false
}

func hasListenerOrFilterChainForPort(listeners []*listener.Listener, port uint32) bool {
	for _, l := range listeners {
		if port == l.Address.GetSocketAddress().GetPortValue() {
			return true
		}
		for _, fc := range l.GetFilterChains() {
			if fc.GetFilterChainMatch().GetDestinationPort().GetValue() == port {
				return true
			}
		}
	}

	return false
}

func findListenerByPort(listeners []*listener.Listener, port uint32) *listener.Listener {
	for _, l := range listeners {
		if port == l.Address.GetSocketAddress().GetPortValue() {
			return l
		}
	}

	return nil
}

func findListenerByAddress(listeners []*listener.Listener, address string) *listener.Listener {
	for _, l := range listeners {
		if address == l.Address.GetSocketAddress().Address {
			return l
		}
	}

	return nil
}

func buildService(hostname string, ip string, protocol protocol.Instance, creationTime time.Time) *model.Service {
	return &model.Service{
		CreationTime:   creationTime,
		Hostname:       host.Name(hostname),
		DefaultAddress: ip,
		Ports: model.PortList{
			&model.Port{
				Name:     "default",
				Port:     8080,
				Protocol: protocol,
			},
		},
		Resolution: model.ClientSideLB,
		Attributes: model.ServiceAttributes{
			Namespace: "default",
		},
	}
}

func buildServiceWithPort(hostname string, port int, protocol protocol.Instance, creationTime time.Time) *model.Service {
	return &model.Service{
		CreationTime:   creationTime,
		Hostname:       host.Name(hostname),
		DefaultAddress: wildcardIPv4,
		Ports: model.PortList{
			&model.Port{
				Name:     "default",
				Port:     port,
				Protocol: protocol,
			},
		},
		Resolution: model.ClientSideLB,
		Attributes: model.ServiceAttributes{
			Namespace: "default",
		},
	}
}

func buildServiceInstance(service *model.Service, instanceIP string) *model.ServiceInstance {
	return &model.ServiceInstance{
		Endpoint: &model.IstioEndpoint{
			Addresses:       []string{instanceIP},
			ServicePortName: service.Ports[0].Name,
		},
		ServicePort: service.Ports[0],
		Service:     service,
	}
}

func TestOutboundListenerConfig_WithAutoAllocatedAddress(t *testing.T) {
	const tcpPort = 79
	services := []*model.Service{
		{
			CreationTime:             tnow.Add(1 * time.Second),
			Hostname:                 host.Name("test1.com"),
			DefaultAddress:           wildcardIPv4,
			AutoAllocatedIPv4Address: "240.240.0.100",
			Ports: model.PortList{
				&model.Port{
					Name:     "tcp",
					Port:     tcpPort,
					Protocol: protocol.TCP,
				},
			},
			Resolution: model.DNSLB,
			Attributes: model.ServiceAttributes{
				Namespace: "default",
			},
		},
	}

	sidecarConfig := &config.Config{
		Meta: config.Meta{
			Name:             "sidecar-with-tcp",
			Namespace:        "not-default",
			GroupVersionKind: gvk.Sidecar,
		},
		Spec: &networking.Sidecar{
			Egress: []*networking.IstioEgressListener{
				{
					Hosts: []string{"default/*"},
				},
			},
		},
	}

	sidecarConfigWithPort := &config.Config{
		Meta: config.Meta{
			Name:             "sidecar-with-tcp-port",
			Namespace:        "not-default",
			GroupVersionKind: gvk.Sidecar,
		},
		Spec: &networking.Sidecar{
			Egress: []*networking.IstioEgressListener{
				{
					Hosts: []string{"default/*"},
					Port: &networking.SidecarPort{
						Number:   tcpPort,
						Protocol: "TCP",
						Name:     "tcp",
					},
				},
			},
		},
	}

	tests := []struct {
		name                      string
		services                  []*model.Service
		sidecar                   *config.Config
		numListenersOnServicePort int
		useAutoAllocatedAddress   bool
	}{
		{
			name:                      "egress tcp with auto allocated address",
			services:                  services,
			sidecar:                   sidecarConfig,
			numListenersOnServicePort: 1,
			useAutoAllocatedAddress:   true,
		},
		{
			name:                      "egress tcp and port with auto allocated address",
			services:                  services,
			sidecar:                   sidecarConfigWithPort,
			numListenersOnServicePort: 1,
			useAutoAllocatedAddress:   true,
		},
	}

	proxy := getProxy()
	proxy.Metadata.DNSCapture = true
	proxy.Metadata.DNSAutoAllocate = true

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			listeners := buildOutboundListeners(t, proxy, tt.sidecar, nil, services...)

			listenersToCheck := make([]string, 0)
			for _, l := range listeners {
				if l.Address.GetSocketAddress().GetPortValue() == tcpPort {
					listenersToCheck = append(listenersToCheck, l.Address.GetSocketAddress().GetAddress())
				}
			}

			if len(listenersToCheck) != tt.numListenersOnServicePort {
				t.Errorf("Expected %d listeners, got %d (%v)", tt.numListenersOnServicePort, len(listenersToCheck), listenersToCheck)
			}

			if tt.useAutoAllocatedAddress {
				for _, addr := range listenersToCheck {
					if !strings.HasPrefix(addr, "240.240") {
						t.Errorf("Expected %d listeners on service port 79, got %d (%v)", tt.numListenersOnServicePort, len(listenersToCheck), listenersToCheck)
					}
				}
			}
		})
	}
}

// TestOutboundListenerConfig_WithCrossFamilyAddress verifies that a single-stack proxy can resolve and reach a
// Kubernetes Service that only exists in a cluster of the other IP family. The proxy's DNS and its TCP
// listener must agree on the stand-in address: an address that resolves but has no listener, or the other
// way round, is of no use.
func TestOutboundListenerConfig_WithCrossFamilyAddress(t *testing.T) {
	const (
		tcpPort     = 9000
		v4ClusterIP = "10.96.0.50"
		v6ClusterIP = "fd00:10:96::50"
		v4Proxy     = "10.1.0.9"
		v6Proxy     = "fd00:10:1::9"
	)
	remoteService := func(name, clusterIP string) *model.Service {
		return &model.Service{
			Hostname:       host.Name(name + ".ns.svc.cluster.local"),
			DefaultAddress: clusterIP,
			ClusterVIPs:    model.AddressMap{Addresses: map[cluster.ID][]string{"remote": {clusterIP}}},
			Ports:          model.PortList{&model.Port{Name: "tcp", Port: tcpPort, Protocol: protocol.TCP}},
			Resolution:     model.ClientSideLB,
			Attributes:     model.ServiceAttributes{Name: name, Namespace: "ns", ServiceRegistry: provider.Kubernetes},
		}
	}
	v4Only := remoteService("v4-only", v4ClusterIP)
	v6Only := remoteService("v6-only", v6ClusterIP)

	newProxy := func(cg *ConfigGenTest, ip string, dnsCapture bool) *model.Proxy {
		return cg.SetupProxy(&model.Proxy{
			IPAddresses:     []string{ip},
			ConfigNamespace: "ns",
			Metadata:        &model.NodeMetadata{ClusterID: "local", DNSCapture: model.StringBool(dnsCapture)},
		})
	}
	// dnsAddresses returns what the proxy's DNS answers for the Service.
	dnsAddresses := func(cg *ConfigGenTest, proxy *model.Proxy, svc *model.Service) []string {
		return cg.ConfigGen.BuildNameTable(proxy, cg.PushContext()).GetTable()[string(svc.Hostname)].GetIps()
	}
	// listenerAddresses returns the addresses of the proxy's outbound listeners on the Service port.
	listenerAddresses := func(cg *ConfigGenTest, proxy *model.Proxy) []string {
		var out []string
		for _, l := range cg.Listeners(proxy) {
			if l.GetTrafficDirection().String() != "OUTBOUND" {
				continue
			}
			for _, a := range append([]*listener.AdditionalAddress{{Address: l.GetAddress()}}, l.GetAdditionalAddresses()...) {
				if sa := a.GetAddress().GetSocketAddress(); sa.GetPortValue() == tcpPort {
					out = append(out, sa.GetAddress())
				}
			}
		}
		return slices.Sort(out)
	}

	t.Run("enabled", func(t *testing.T) {
		test.SetForTest(t, &features.EnableCrossFamilyServiceAddress, true)
		cg := NewConfigGenTest(t, TestOptions{Services: []*model.Service{v4Only, v6Only}})

		cases := []struct {
			name    string
			proxyIP string
			// standIn is the Service the proxy needs a stand-in for, real the one it can use as it is.
			standIn      *model.Service
			standInRange string
			real         *model.Service
			realAddress  string
		}{
			{
				name:         "IPv4 proxy",
				proxyIP:      v4Proxy,
				standIn:      v6Only,
				standInRange: features.CrossFamilyServiceAddressIPv4Prefix,
				real:         v4Only,
				realAddress:  v4ClusterIP,
			},
			{
				name:         "IPv6 proxy",
				proxyIP:      v6Proxy,
				standIn:      v4Only,
				standInRange: features.CrossFamilyServiceAddressIPv6Prefix,
				real:         v6Only,
				realAddress:  v6ClusterIP,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				proxy := newProxy(cg, tc.proxyIP, true)

				ips := dnsAddresses(cg, proxy, tc.standIn)
				if len(ips) != 1 {
					t.Fatalf("expected one DNS address for %s, got %v", tc.standIn.Hostname, ips)
				}
				addr, err := netip.ParseAddr(ips[0])
				if err != nil || !netip.MustParsePrefix(tc.standInRange).Contains(addr) {
					t.Fatalf("expected a stand-in address in %s, got %v", tc.standInRange, ips)
				}
				assert.Equal(t, dnsAddresses(cg, proxy, tc.real), []string{tc.realAddress})

				// One listener per Service, on the addresses DNS hands out.
				assert.Equal(t, listenerAddresses(cg, proxy), slices.Sort([]string{ips[0], tc.realAddress}))
			})
		}

		t.Run("without DNS capture", func(t *testing.T) {
			// The application cannot learn a stand-in, so none is used. The listener stays on the
			// address it has without the feature.
			proxy := newProxy(cg, v4Proxy, false)
			assert.Equal(t, listenerAddresses(cg, proxy), slices.Sort([]string{v4ClusterIP, v6ClusterIP}))
		})
	})

	t.Run("disabled", func(t *testing.T) {
		cg := NewConfigGenTest(t, TestOptions{Services: []*model.Service{v4Only, v6Only}})
		proxy := newProxy(cg, v4Proxy, true)
		assert.Equal(t, dnsAddresses(cg, proxy, v6Only), nil)
		assert.Equal(t, listenerAddresses(cg, proxy), slices.Sort([]string{v4ClusterIP, v6ClusterIP}))
	})
}

func TestListenerTransportSocketConnectTimeoutForSidecar(t *testing.T) {
	cases := []struct {
		name            string
		expectedTimeout int64
		timeoutDisabled bool
		configuredValue time.Duration
		services        []*model.Service
	}{
		{
			name:            "should set default timeout",
			expectedTimeout: durationpb.New(defaultGatewayTransportSocketConnectTimeout).GetSeconds(),
			services: []*model.Service{
				buildService("test.com", "1.2.3.4", protocol.TCP, tnow.Add(1*time.Second)),
			},
		},
		{
			name:            "should set custom timeout",
			expectedTimeout: 30,
			configuredValue: 30 * time.Second,
			services: []*model.Service{
				buildService("test.com", "1.2.3.4", protocol.TCP, tnow.Add(1*time.Second)),
			},
		},
		{
			name:            "should disable timeout when set to 0",
			timeoutDisabled: true,
			configuredValue: 0,
			services: []*model.Service{
				buildService("test.com", "1.2.3.4", protocol.TCP, tnow.Add(1*time.Second)),
			},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if tt.configuredValue > 0 {
				test.SetForTest(t, &features.GatewayTransportSocketConnectTimeout, tt.configuredValue)
			} else if tt.timeoutDisabled {
				test.SetForTest(t, &features.GatewayTransportSocketConnectTimeout, time.Duration(0))
			}
			p := getProxy()
			listeners := buildOutboundListeners(t, p, nil, nil, tt.services...)
			for _, l := range listeners {
				for _, fc := range l.FilterChains {
					if tt.timeoutDisabled {
						if fc.TransportSocketConnectTimeout != nil {
							t.Errorf("expected no transport socket connect timeout for listener %s filter chain %s, got %v",
								l.Name, fc.Name, fc.TransportSocketConnectTimeout)
						}
					} else if fc.TransportSocketConnectTimeout == nil || fc.TransportSocketConnectTimeout.Seconds != tt.expectedTimeout {
						t.Errorf("expected transport socket connect timeout to be %v for listener %s filter chain %s, got %v",
							tt.expectedTimeout, l.Name, fc.Name, fc.TransportSocketConnectTimeout)
					}
				}
				if l.DefaultFilterChain != nil {
					fc := l.DefaultFilterChain
					if tt.timeoutDisabled {
						if fc.TransportSocketConnectTimeout != nil {
							t.Errorf("expected no transport socket connect timeout for listener %s default filter chain, got %v",
								l.Name, fc.TransportSocketConnectTimeout)
						}
					} else if fc.TransportSocketConnectTimeout == nil || fc.TransportSocketConnectTimeout.Seconds != tt.expectedTimeout {
						t.Errorf("expected transport socket connect timeout to be %v for listener %s default filter chain, got %v",
							tt.expectedTimeout, l.Name, fc.TransportSocketConnectTimeout)
					}
				}
			}
		})
	}
}

func TestBuildListenerTLSContext(t *testing.T) {
	tests := []struct {
		name                    string
		serverTLSSettings       *networking.ServerTLSSettings
		proxy                   *model.Proxy
		push                    *model.PushContext
		transportProtocol       istionetworking.TransportProtocol
		gatewayTCPServerWithTLS bool
		expectedCertCount       int
		expectedValidation      bool
	}{
		{
			name: "single certificate with credential name",
			serverTLSSettings: &networking.ServerTLSSettings{
				Mode:           networking.ServerTLSSettings_SIMPLE,
				CredentialName: "test-cert",
			},
			proxy: &model.Proxy{
				Metadata: &model.NodeMetadata{},
			},
			push:                    &model.PushContext{Mesh: &meshconfig.MeshConfig{}},
			transportProtocol:       istionetworking.TransportProtocolTCP,
			gatewayTCPServerWithTLS: false,
			expectedCertCount:       1,
			expectedValidation:      false,
		},
		{
			name: "multiple certificates with credential names",
			serverTLSSettings: &networking.ServerTLSSettings{
				Mode:            networking.ServerTLSSettings_SIMPLE,
				CredentialNames: []string{"rsa-cert", "ecdsa-cert"},
			},
			proxy: &model.Proxy{
				Metadata: &model.NodeMetadata{},
			},
			push:                    &model.PushContext{Mesh: &meshconfig.MeshConfig{}},
			transportProtocol:       istionetworking.TransportProtocolTCP,
			gatewayTCPServerWithTLS: false,
			expectedCertCount:       2,
			expectedValidation:      false,
		},
		{
			name: "multiple certificates with mutual TLS",
			serverTLSSettings: &networking.ServerTLSSettings{
				Mode:            networking.ServerTLSSettings_MUTUAL,
				CredentialNames: []string{"rsa-cert", "ecdsa-cert"},
				SubjectAltNames: []string{"test.com"},
			},
			proxy: &model.Proxy{
				Metadata: &model.NodeMetadata{},
			},
			push:                    &model.PushContext{Mesh: &meshconfig.MeshConfig{}},
			transportProtocol:       istionetworking.TransportProtocolTCP,
			gatewayTCPServerWithTLS: false,
			expectedCertCount:       2,
			expectedValidation:      true,
		},
		{
			name: "SIMPLE and Server certificate",
			serverTLSSettings: &networking.ServerTLSSettings{
				Mode:              networking.ServerTLSSettings_SIMPLE,
				ServerCertificate: "/path/to/cert.pem",
				PrivateKey:        "/path/to/key.pem",
			},
			proxy: &model.Proxy{
				Metadata: &model.NodeMetadata{},
			},
			push:                    &model.PushContext{Mesh: &meshconfig.MeshConfig{}},
			transportProtocol:       istionetworking.TransportProtocolTCP,
			gatewayTCPServerWithTLS: false,
			expectedCertCount:       1,
			expectedValidation:      false,
		},
		{
			name: "SIMPLE and TLS certificates",
			serverTLSSettings: &networking.ServerTLSSettings{
				Mode: networking.ServerTLSSettings_SIMPLE,
				TlsCertificates: []*networking.ServerTLSSettings_TLSCertificate{
					{
						ServerCertificate: "/path/to/cert.pem",
						PrivateKey:        "/path/to/key.pem",
					},
					{
						ServerCertificate: "/path/to/cert2.pem",
						PrivateKey:        "/path/to/key2.pem",
					},
				},
			},
			proxy: &model.Proxy{
				Metadata: &model.NodeMetadata{},
			},
			push:                    &model.PushContext{Mesh: &meshconfig.MeshConfig{}},
			transportProtocol:       istionetworking.TransportProtocolTCP,
			gatewayTCPServerWithTLS: false,
			expectedCertCount:       2,
			expectedValidation:      false,
		},
		{
			name: "MUTUAL and server certificate",
			serverTLSSettings: &networking.ServerTLSSettings{
				Mode:              networking.ServerTLSSettings_MUTUAL,
				CaCertificates:    "/path/to/ca.pem",
				ServerCertificate: "/path/to/cert.pem",
				PrivateKey:        "/path/to/key.pem",
			},
			proxy: &model.Proxy{
				Metadata: &model.NodeMetadata{},
			},
			push:                    &model.PushContext{Mesh: &meshconfig.MeshConfig{}},
			transportProtocol:       istionetworking.TransportProtocolTCP,
			gatewayTCPServerWithTLS: false,
			expectedCertCount:       1,
			expectedValidation:      true,
		},
		{
			name: "MUTUAL and TLS certificates",
			serverTLSSettings: &networking.ServerTLSSettings{
				Mode:           networking.ServerTLSSettings_MUTUAL,
				CaCertificates: "/path/to/ca.pem",
				TlsCertificates: []*networking.ServerTLSSettings_TLSCertificate{
					{
						ServerCertificate: "/path/to/cert.pem",
						PrivateKey:        "/path/to/key.pem",
					},
					{
						ServerCertificate: "/path/to/cert2.pem",
						PrivateKey:        "/path/to/key2.pem",
					},
				},
			},
			proxy: &model.Proxy{
				Metadata: &model.NodeMetadata{},
			},
			push:                    &model.PushContext{Mesh: &meshconfig.MeshConfig{}},
			transportProtocol:       istionetworking.TransportProtocolTCP,
			gatewayTCPServerWithTLS: false,
			expectedCertCount:       2,
			expectedValidation:      true,
		},
		{
			name: "external SDS provider with credential name",
			serverTLSSettings: &networking.ServerTLSSettings{
				Mode:           networking.ServerTLSSettings_SIMPLE,
				CredentialName: "sds://my-credential",
			},
			proxy: &model.Proxy{
				Metadata: &model.NodeMetadata{},
			},
			push: func() *model.PushContext {
				pc := &model.PushContext{
					Mesh: &meshconfig.MeshConfig{
						ExtensionProviders: []*meshconfig.MeshConfig_ExtensionProvider{
							{
								Name: "my-sds-provider",
								Provider: &meshconfig.MeshConfig_ExtensionProvider_Sds{
									Sds: &meshconfig.MeshConfig_ExtensionProvider_SDSProvider{
										Name:    "my-sds-provider",
										Service: "sds-provider-service",
										Port:    8080,
									},
								},
							},
						},
					},
				}
				pc.ServiceIndex.HostnameAndNamespace = map[host.Name]map[string]*model.Service{
					"sds-provider-service": {
						"": &model.Service{
							Hostname: "sds-provider-service",
							Ports: []*model.Port{
								{
									Name:     "grpc",
									Port:     8080,
									Protocol: protocol.GRPC,
								},
							},
						},
					},
				}
				return pc
			}(),
			transportProtocol:       istionetworking.TransportProtocolTCP,
			gatewayTCPServerWithTLS: false,
			expectedCertCount:       1,
			expectedValidation:      false,
		},
		{
			name: "external SDS provider with mutual TLS",
			serverTLSSettings: &networking.ServerTLSSettings{
				Mode:            networking.ServerTLSSettings_MUTUAL,
				CredentialName:  "sds://my-credential",
				SubjectAltNames: []string{"test.com"},
			},
			proxy: &model.Proxy{
				Metadata: &model.NodeMetadata{},
			},
			push: func() *model.PushContext {
				pc := &model.PushContext{
					Mesh: &meshconfig.MeshConfig{
						ExtensionProviders: []*meshconfig.MeshConfig_ExtensionProvider{
							{
								Name: "my-sds-provider",
								Provider: &meshconfig.MeshConfig_ExtensionProvider_Sds{
									Sds: &meshconfig.MeshConfig_ExtensionProvider_SDSProvider{
										Name:    "my-sds-provider",
										Service: "sds-provider-service",
										Port:    8080,
									},
								},
							},
						},
					},
				}
				pc.ServiceIndex.HostnameAndNamespace = map[host.Name]map[string]*model.Service{
					"sds-provider-service": {
						"": &model.Service{
							Hostname: "sds-provider-service",
							Ports: []*model.Port{
								{
									Name:     "grpc",
									Port:     8080,
									Protocol: protocol.GRPC,
								},
							},
						},
					},
				}
				return pc
			}(),
			transportProtocol:       istionetworking.TransportProtocolTCP,
			gatewayTCPServerWithTLS: false,
			expectedCertCount:       1,
			expectedValidation:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := BuildListenerTLSContext(tt.serverTLSSettings, tt.proxy, tt.push, tt.transportProtocol, tt.gatewayTCPServerWithTLS)

			// Check certificate count
			if len(ctx.CommonTlsContext.TlsCertificateSdsSecretConfigs) != tt.expectedCertCount {
				t.Errorf("expected %d certificates, got %d", tt.expectedCertCount, len(ctx.CommonTlsContext.TlsCertificateSdsSecretConfigs))
			}

			// Check validation context
			if tt.expectedValidation {
				if ctx.CommonTlsContext.ValidationContextType == nil {
					t.Error("expected validation context to be set")
				}
				combinedCtx, ok := ctx.CommonTlsContext.ValidationContextType.(*tls.CommonTlsContext_CombinedValidationContext)
				if !ok {
					t.Error("expected CombinedValidationContext")
				}
				if combinedCtx.CombinedValidationContext == nil {
					t.Error("expected CombinedValidationContext to be set")
				}
			} else if ctx.CommonTlsContext.ValidationContextType != nil {
				t.Error("unexpected validation context")
			}
		})
	}
}

func TestApplyDownstreamTLSDefaults(t *testing.T) {
	tests := []struct {
		name        string
		tlsDefaults *meshconfig.MeshConfig_TLSConfig
		expected    *tls.TlsParameters
	}{
		{
			name:        "nil tlsDefaults",
			tlsDefaults: nil,
			expected:    nil,
		},
		{
			name: "TLS_AUTO does not set min version",
			tlsDefaults: &meshconfig.MeshConfig_TLSConfig{
				MinProtocolVersion: meshconfig.MeshConfig_TLSConfig_TLS_AUTO,
			},
			expected: nil,
		},
		{
			name: "TLSV1_2 sets correct min version",
			tlsDefaults: &meshconfig.MeshConfig_TLSConfig{
				MinProtocolVersion: meshconfig.MeshConfig_TLSConfig_TLSV1_2,
			},
			expected: &tls.TlsParameters{
				TlsMinimumProtocolVersion: tls.TlsParameters_TLSv1_2,
			},
		},
		{
			name: "TLSV1_3 sets correct min version",
			tlsDefaults: &meshconfig.MeshConfig_TLSConfig{
				MinProtocolVersion: meshconfig.MeshConfig_TLSConfig_TLSV1_3,
			},
			expected: &tls.TlsParameters{
				TlsMinimumProtocolVersion: tls.TlsParameters_TLSv1_3,
			},
		},
		{
			name: "EcdhCurves are applied",
			tlsDefaults: &meshconfig.MeshConfig_TLSConfig{
				EcdhCurves: []string{"P-256", "P-384"},
			},
			expected: &tls.TlsParameters{
				EcdhCurves: []string{"P-256", "P-384"},
			},
		},
		{
			name: "CipherSuites are applied",
			tlsDefaults: &meshconfig.MeshConfig_TLSConfig{
				CipherSuites: []string{"ECDHE-ECDSA-AES128-GCM-SHA256", "ECDHE-RSA-AES128-GCM-SHA256"},
			},
			expected: &tls.TlsParameters{
				CipherSuites: []string{"ECDHE-ECDSA-AES128-GCM-SHA256", "ECDHE-RSA-AES128-GCM-SHA256"},
			},
		},
		{
			name: "all settings combined",
			tlsDefaults: &meshconfig.MeshConfig_TLSConfig{
				MinProtocolVersion: meshconfig.MeshConfig_TLSConfig_TLSV1_3,
				EcdhCurves:         []string{"P-256"},
				CipherSuites:       []string{"ECDHE-ECDSA-AES256-GCM-SHA384"},
			},
			expected: &tls.TlsParameters{
				TlsMinimumProtocolVersion: tls.TlsParameters_TLSv1_3,
				EcdhCurves:                []string{"P-256"},
				CipherSuites:              []string{"ECDHE-ECDSA-AES256-GCM-SHA384"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := &tls.CommonTlsContext{}
			applyDownstreamTLSDefaults(tt.tlsDefaults, ctx)

			if diff := cmp.Diff(tt.expected, ctx.TlsParams, protocmp.Transform()); diff != "" {
				t.Errorf("TlsParams mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
