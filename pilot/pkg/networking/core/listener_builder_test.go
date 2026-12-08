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
	"net/netip"
	"reflect"
	"testing"
	"time"

	matcher "github.com/cncf/xds/go/xds/type/matcher/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	listener "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	header_mutationv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/header_mutation/v3"
	hcm "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	tls "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
	"k8s.io/apimachinery/pkg/types"

	meshconfig "istio.io/api/mesh/v1alpha1"
	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	istionetworking "istio.io/istio/pilot/pkg/networking"
	"istio.io/istio/pilot/pkg/networking/core/listenertest"
	"istio.io/istio/pilot/pkg/networking/plugin/authz"
	"istio.io/istio/pilot/pkg/networking/util"
	"istio.io/istio/pilot/pkg/serviceregistry"
	"istio.io/istio/pilot/pkg/serviceregistry/memory"
	"istio.io/istio/pilot/pkg/serviceregistry/provider"
	"istio.io/istio/pilot/test/xdstest"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/mesh"
	"istio.io/istio/pkg/config/protocol"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/network"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/protomarshal"
	"istio.io/istio/pkg/util/sets"
	"istio.io/istio/pkg/wellknown"
	workloadapi "istio.io/istio/pkg/workloadapi"
)

// mockAmbientIndex is a test implementation of AmbientIndexes that returns mock service info
type mockAmbientIndex struct {
	model.NoopAmbientIndexes
	serviceInfos []*model.ServiceInfo
}

func (m *mockAmbientIndex) ServiceInfo(key string) *model.ServiceInfo {
	for _, info := range m.serviceInfos {
		svcKey := fmt.Sprintf("%s/%s", info.GetNamespace(), info.Service.GetHostname())
		if key == svcKey {
			return info
		}
	}
	return nil
}

func TestVirtualListenerBuilder(t *testing.T) {
	cg := NewConfigGenTest(t, TestOptions{Services: testServices})
	proxy := cg.SetupProxy(nil)

	vo := xdstest.ExtractListener(model.VirtualOutboundListenerName, cg.Listeners(proxy))
	if vo == nil {
		t.Fatal("didn't find virtual outbound listener")
	}
}

var (
	testServices = []*model.Service{
		buildService("test.com", wildcardIPv4, protocol.HTTP, tnow),
		buildService("test.com", wildcardIPv6, protocol.HTTP, tnow),
	}
	testServicesWithQUIC = []*model.Service{
		buildService("test.com", wildcardIPv4, protocol.HTTP, tnow),
		buildService("test.com", wildcardIPv6, protocol.HTTP, tnow),
		buildService("quick.com", wildcardIPv4, protocol.UDP, tnow),
		buildService("quick.com", wildcardIPv6, protocol.UDP, tnow),
	}
)

func buildListeners(t *testing.T, o TestOptions, p *model.Proxy) []*listener.Listener {
	cg := NewConfigGenTest(t, o)
	// Hack up some instances for each Service
	for _, s := range o.Services {
		i := &model.ServiceInstance{
			Service: s,
			Endpoint: &model.IstioEndpoint{
				Addresses:    []string{"1.1.1.1"},
				EndpointPort: 8080, // service port is 80, target port is 8080
			},
			ServicePort: s.Ports[0],
		}
		cg.MemRegistry.AddInstance(i)
	}
	l := cg.Listeners(cg.SetupProxy(p))
	xdstest.ValidateListeners(t, l)
	return l
}

func buildListenersWithMulAddrsEP(t *testing.T, o TestOptions, p *model.Proxy) []*listener.Listener {
	cg := NewConfigGenTest(t, o)
	// Hack up some instances for each Service
	for _, s := range o.Services {
		i := &model.ServiceInstance{
			Service: s,
			Endpoint: &model.IstioEndpoint{
				Addresses:    []string{"1.1.1.1", "2001:1::1"},
				EndpointPort: 8080, // service port is 80, target port is 8080
			},
			ServicePort: s.Ports[0],
		}
		cg.MemRegistry.AddInstance(i)
	}
	l := cg.Listeners(cg.SetupProxy(p))
	xdstest.ValidateListeners(t, l)
	return l
}

func TestVirtualInboundListenerBuilder(t *testing.T) {
	tests := []struct {
		useExactBalance bool
	}{
		{
			useExactBalance: false,
		},
		{
			useExactBalance: true,
		},
	}

	for _, tt := range tests {
		proxy := &model.Proxy{
			Metadata: &model.NodeMetadata{
				InboundListenerExactBalance:  model.StringBool(tt.useExactBalance),
				OutboundListenerExactBalance: model.StringBool(tt.useExactBalance),
			},
		}
		testCases := [][]*listener.Listener{
			buildListeners(t, TestOptions{Services: testServices}, proxy),
			// test instance with multiple addresses
			buildListenersWithMulAddrsEP(t, TestOptions{Services: testServices}, proxy),
		}
		for _, listeners := range testCases {
			if vo := xdstest.ExtractListener(model.VirtualOutboundListenerName, listeners); vo == nil {
				t.Fatalf("expect virtual listener, found %s", listeners[0].Name)
			}
			vi := xdstest.ExtractListener(model.VirtualInboundListenerName, listeners)
			if vi == nil {
				t.Fatalf("expect virtual inbound listener, found %s", listeners[0].Name)
			}

			byListenerName := map[string]int{}

			for _, fc := range vi.FilterChains {
				byListenerName[fc.Name]++
			}

			for k, v := range byListenerName {
				if k == model.VirtualInboundListenerName && v != 3 {
					t.Fatalf("expect virtual listener has 3 passthrough filter chains, found %d", v)
				}
				if k == model.VirtualInboundCatchAllHTTPFilterChainName && v != 2 {
					t.Fatalf("expect virtual listener has 2 passthrough filter chains, found %d", v)
				}
			}

			if tt.useExactBalance {
				if vi.ConnectionBalanceConfig == nil || vi.ConnectionBalanceConfig.GetExactBalance() == nil {
					t.Fatal("expected virtual listener to have connection balance config set to exact_balance")
				}
			} else {
				if vi.ConnectionBalanceConfig != nil {
					t.Fatal("expected virtual listener to not have connection balance config set")
				}
			}
		}
	}
}

func TestVirtualInboundHasPassthroughClusters(t *testing.T) {
	testCases := [][]*listener.Listener{
		buildListeners(t, TestOptions{Services: testServices}, nil),
		// test instance with multiple addresses
		buildListenersWithMulAddrsEP(t, TestOptions{Services: testServices}, nil),
	}
	for _, listeners := range testCases {
		l := xdstest.ExtractListener(model.VirtualInboundListenerName, listeners)
		if l == nil {
			t.Fatal("failed to find virtual inbound listener")
		}
		listenertest.VerifyListener(t, l, listenertest.ListenerTest{
			FilterChains: []listenertest.FilterChainTest{
				{Name: "virtualInbound-blackhole"},
				{Name: "virtualInbound-catchall-http", Type: listenertest.MTLSHTTP},
				{Name: "virtualInbound-catchall-http", Type: listenertest.PlainHTTP},
				{Name: "virtualInbound", Type: listenertest.MTLSTCP},
				{Name: "virtualInbound", Type: listenertest.PlainTCP},
				{Name: "virtualInbound", Type: listenertest.StandardTLS},
				{Name: "0.0.0.0_8080", Type: listenertest.MTLSHTTP},
				{Name: "0.0.0.0_8080", Type: listenertest.PlainTCP},
			},
			Filters: []string{
				wellknown.OriginalDestination,
				wellknown.TLSInspector,
				wellknown.HTTPInspector,
			},
			TotalMatch: true,
		})
	}
}

func TestSidecarInboundListenerWithOriginalSrc(t *testing.T) {
	proxy := &model.Proxy{
		Metadata: &model.NodeMetadata{InterceptionMode: model.InterceptionTproxy},
	}
	testCases := [][]*listener.Listener{
		buildListeners(t, TestOptions{Services: testServices}, proxy),
		// test instance with multiple addresses
		buildListenersWithMulAddrsEP(t, TestOptions{Services: testServices}, proxy),
	}
	for _, listeners := range testCases {
		l := xdstest.ExtractListener(model.VirtualInboundListenerName, listeners)
		if l == nil {
			t.Fatal("failed to find virtual inbound listener")
		}
		if _, f := xdstest.ExtractListenerFilters(l)[wellknown.OriginalSource]; !f {
			t.Fatalf("missing %v filter", wellknown.OriginalSource)
		}
	}
}

// TestSidecarInboundListenerWithQUICConnectionBalance should not set
// exact_balance for the virtualInbound listener as QUIC uses UDP
// and this works only over TCP
func TestSidecarInboundListenerWithQUICAndExactBalance(t *testing.T) {
	proxy := &model.Proxy{
		Metadata: &model.NodeMetadata{
			InboundListenerExactBalance:  true,
			OutboundListenerExactBalance: true,
		},
	}
	testCases := [][]*listener.Listener{
		buildListeners(t, TestOptions{Services: testServicesWithQUIC}, proxy),
		// test instance with multiple addresses
		buildListenersWithMulAddrsEP(t, TestOptions{Services: testServicesWithQUIC}, proxy),
	}
	for _, listeners := range testCases {
		l := xdstest.ExtractListener(model.VirtualInboundListenerName, listeners)
		if l == nil {
			t.Fatal("failed to find virtual inbound listener")
		}
		if l.ConnectionBalanceConfig == nil || l.ConnectionBalanceConfig.GetExactBalance() == nil {
			t.Fatal("expected listener to have exact_balance set, but was empty")
		}
	}
}

func TestListenerBuilderPatchListeners(t *testing.T) {
	configPatches := []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
		{
			ApplyTo: networking.EnvoyFilter_LISTENER,
			Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
				Context: networking.EnvoyFilter_SIDECAR_OUTBOUND,
			},
			Patch: &networking.EnvoyFilter_Patch{
				Operation: networking.EnvoyFilter_Patch_ADD,
				Value:     buildPatchStruct(`{"name":"new-outbound-listener"}`),
			},
		},
		{
			ApplyTo: networking.EnvoyFilter_LISTENER,
			Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
				Context: networking.EnvoyFilter_SIDECAR_INBOUND,
			},
			Patch: &networking.EnvoyFilter_Patch{
				Operation: networking.EnvoyFilter_Patch_ADD,
				Value:     buildPatchStruct(`{"name":"new-inbound-listener"}`),
			},
		},
		{
			ApplyTo: networking.EnvoyFilter_LISTENER,
			Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
				Context: networking.EnvoyFilter_GATEWAY,
			},
			Patch: &networking.EnvoyFilter_Patch{
				Operation: networking.EnvoyFilter_Patch_ADD,
				Value:     buildPatchStruct(`{"name":"new-gateway-listener"}`),
			},
		},

		{
			ApplyTo: networking.EnvoyFilter_LISTENER,
			Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
				Context: networking.EnvoyFilter_SIDECAR_OUTBOUND,
				ObjectTypes: &networking.EnvoyFilter_EnvoyConfigObjectMatch_Listener{
					Listener: &networking.EnvoyFilter_ListenerMatch{
						PortNumber: 81,
					},
				},
			},
			Patch: &networking.EnvoyFilter_Patch{
				Operation: networking.EnvoyFilter_Patch_REMOVE,
			},
		},
		{
			ApplyTo: networking.EnvoyFilter_LISTENER,
			Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
				Context: networking.EnvoyFilter_SIDECAR_INBOUND,
				ObjectTypes: &networking.EnvoyFilter_EnvoyConfigObjectMatch_Listener{
					Listener: &networking.EnvoyFilter_ListenerMatch{
						PortNumber: 82,
					},
				},
			},
			Patch: &networking.EnvoyFilter_Patch{
				Operation: networking.EnvoyFilter_Patch_REMOVE,
			},
		},
		{
			ApplyTo: networking.EnvoyFilter_LISTENER,
			Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
				Context: networking.EnvoyFilter_GATEWAY,
				ObjectTypes: &networking.EnvoyFilter_EnvoyConfigObjectMatch_Listener{
					Listener: &networking.EnvoyFilter_ListenerMatch{
						PortNumber: 83,
					},
				},
			},
			Patch: &networking.EnvoyFilter_Patch{
				Operation: networking.EnvoyFilter_Patch_REMOVE,
			},
		},
	}
	cg := NewConfigGenTest(t, TestOptions{Configs: getEnvoyFilterConfigs(configPatches)})

	gatewayProxy := cg.SetupProxy(&model.Proxy{Type: model.Router, ConfigNamespace: "not-default"})
	sidecarProxy := cg.SetupProxy(&model.Proxy{ConfigNamespace: "not-default"})
	type fields struct {
		GatewayListeners        []*listener.Listener
		InboundListeners        []*listener.Listener
		OutboundListeners       []*listener.Listener
		HTTPProxyListener       *listener.Listener
		VirtualOutboundListener *listener.Listener
		VirtualInboundListener  *listener.Listener
	}
	tests := []struct {
		name   string
		proxy  *model.Proxy
		fields fields
		want   fields
	}{
		{
			name:  "patch add inbound and outbound listener",
			proxy: sidecarProxy,
			fields: fields{
				OutboundListeners: []*listener.Listener{
					{
						Name: "outbound-listener",
					},
				},
			},
			want: fields{
				InboundListeners: []*listener.Listener{
					{
						Name: "new-inbound-listener",
					},
				},

				OutboundListeners: []*listener.Listener{
					{
						Name: "outbound-listener",
					},
					{
						Name: "new-outbound-listener",
					},
				},
			},
		},
		{
			name:  "patch inbound and outbound listener",
			proxy: sidecarProxy,
			fields: fields{
				OutboundListeners: []*listener.Listener{
					{
						Name: "outbound-listener",
					},
					{
						Name: "remove-outbound",
						Address: &core.Address{
							Address: &core.Address_SocketAddress{
								SocketAddress: &core.SocketAddress{
									PortSpecifier: &core.SocketAddress_PortValue{
										PortValue: 81,
									},
								},
							},
						},
					},
				},
			},
			want: fields{
				InboundListeners: []*listener.Listener{
					{
						Name: "new-inbound-listener",
					},
				},

				OutboundListeners: []*listener.Listener{
					{
						Name: "outbound-listener",
					},
					{
						Name: "new-outbound-listener",
					},
				},
			},
		},
		{
			name:  "remove HTTP Proxy listener",
			proxy: sidecarProxy,
			fields: fields{
				HTTPProxyListener: &listener.Listener{
					Name: "127.0.0.1_81",
					Address: &core.Address{
						Address: &core.Address_SocketAddress{
							SocketAddress: &core.SocketAddress{
								PortSpecifier: &core.SocketAddress_PortValue{
									PortValue: 81,
								},
							},
						},
					},
					FilterChains: []*listener.FilterChain{
						{
							Filters: []*listener.Filter{
								{
									Name: wellknown.HTTPConnectionManager,
								},
							},
						},
					},
				},
			},
			want: fields{
				InboundListeners: []*listener.Listener{
					{
						Name: "new-inbound-listener",
					},
				},
				OutboundListeners: []*listener.Listener{
					{
						Name: "new-outbound-listener",
					},
				},
			},
		},
		{
			name:  "patch add gateway listener",
			proxy: gatewayProxy,
			fields: fields{
				GatewayListeners: []*listener.Listener{
					{
						Name: "gateway-listener",
					},
				},
			},
			want: fields{
				GatewayListeners: []*listener.Listener{
					{
						Name: "gateway-listener",
					},
					{
						Name: "new-gateway-listener",
					},
				},
			},
		},

		{
			name:  "patch gateway listener",
			proxy: gatewayProxy,
			fields: fields{
				GatewayListeners: []*listener.Listener{
					{
						Name: "gateway-listener",
					},
					{
						Name: "remove-gateway",
						Address: &core.Address{
							Address: &core.Address_SocketAddress{
								SocketAddress: &core.SocketAddress{
									PortSpecifier: &core.SocketAddress_PortValue{
										PortValue: 83,
									},
								},
							},
						},
					},
				},
			},
			want: fields{
				GatewayListeners: []*listener.Listener{
					{
						Name: "gateway-listener",
					},
					{
						Name: "new-gateway-listener",
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lb := &ListenerBuilder{
				node:                    tt.proxy,
				push:                    cg.PushContext(),
				envoyFilterWrapper:      cg.PushContext().EnvoyFilters(tt.proxy),
				gatewayListeners:        tt.fields.GatewayListeners,
				inboundListeners:        tt.fields.InboundListeners,
				outboundListeners:       tt.fields.OutboundListeners,
				httpProxyListener:       tt.fields.HTTPProxyListener,
				virtualOutboundListener: tt.fields.VirtualOutboundListener,
				virtualInboundListener:  tt.fields.VirtualInboundListener,
			}

			lb.patchListeners()
			got := fields{
				GatewayListeners:        lb.gatewayListeners,
				InboundListeners:        lb.inboundListeners,
				OutboundListeners:       lb.outboundListeners,
				HTTPProxyListener:       lb.httpProxyListener,
				VirtualOutboundListener: lb.virtualOutboundListener,
				VirtualInboundListener:  lb.virtualInboundListener,
			}

			assert.Equal(t, got, tt.want)
		})
	}
}

func buildPatchStruct(config string) *structpb.Struct {
	val := &structpb.Struct{}
	_ = protomarshal.UnmarshalString(config, val)
	return val
}

func getEnvoyFilterConfigs(configPatches []*networking.EnvoyFilter_EnvoyConfigObjectPatch) []config.Config {
	res := []config.Config{}
	for i, cp := range configPatches {
		res = append(res, config.Config{
			Meta: config.Meta{
				Name:             fmt.Sprintf("test-envoyfilter-%d", i),
				Namespace:        "not-default",
				GroupVersionKind: gvk.EnvoyFilter,
			},
			Spec: &networking.EnvoyFilter{
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{cp},
			},
		})
	}
	return res
}

const strictMode = `
apiVersion: security.istio.io/v1
kind: PeerAuthentication
metadata:
  name: default
  namespace: istio-system
spec:
  mtls:
    mode: STRICT
`

const disableMode = `
apiVersion: security.istio.io/v1
kind: PeerAuthentication
metadata:
  name: default
  namespace: istio-system
spec:
  mtls:
    mode: DISABLE
`

func TestInboundListenerFilters(t *testing.T) {
	testInboundListenerFilters(t, false)
	testInboundListenerFilters(t, true)
}

func testInboundListenerFilters(t *testing.T, enableDualStack bool) {
	if enableDualStack {
		test.SetForTest(t, &features.EnableDualStack, true)
	}
	services := []*model.Service{
		buildServiceWithPort("test1.com", 80, protocol.HTTP, tnow),
		buildServiceWithPort("test2.com", 81, protocol.Unsupported, tnow),
		buildServiceWithPort("test3.com", 82, protocol.TCP, tnow),
	}
	instances := make([]*model.ServiceInstance, 0, len(services))
	for _, s := range services {
		var addrs []string
		if enableDualStack {
			addrs = []string{"1.1.1.1", "2001:1::1"}
		} else {
			addrs = []string{"1.1.1.1"}
		}
		instances = append(instances, &model.ServiceInstance{
			Service: s,
			Endpoint: &model.IstioEndpoint{
				EndpointPort: uint32(s.Ports[0].Port),
				Addresses:    addrs,
			},
			ServicePort: s.Ports[0],
		})
	}
	cases := []struct {
		name   string
		config string
		http   map[int]bool
		tls    map[int]bool
	}{
		{
			name:   "permissive",
			config: "",
			http: map[int]bool{
				// Should not see HTTP inspector if we declare ports
				80: true,
				82: true,
				// But should see for passthrough or unnamed ports
				81:   false,
				1000: false,
			},
			tls: map[int]bool{
				// Permissive mode: inspector is set everywhere
				80:   false,
				82:   false,
				81:   false,
				1000: false,
			},
		},
		{
			name:   "disable",
			config: disableMode,
			http: map[int]bool{
				// Should not see HTTP inspector if we declare ports
				80: true,
				82: true,
				// But should see for passthrough or unnamed ports
				81:   false,
				1000: false,
			},
		},
		{
			name:   "strict",
			config: strictMode,
			http: map[int]bool{
				// Should not see HTTP inspector if we declare ports
				80: true,
				82: true,
				// This is 'auto', but for STRICT we always get requests over TLS so HTTP inspector is not in play
				81: true,
				// Even for passthrough, we do not need HTTP inspector because it is handled by TLS inspector
				1000: true,
			},
			tls: map[int]bool{
				// strict mode: inspector is set everywhere.
				80:   false,
				82:   false,
				81:   false,
				1000: false,
			},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			cg := NewConfigGenTest(t, TestOptions{
				Services:     services,
				Instances:    instances,
				ConfigString: tt.config,
			})
			listeners := cg.Listeners(cg.SetupProxy(nil))
			virtualInbound := xdstest.ExtractListener("virtualInbound", listeners)
			filters := xdstest.ExtractListenerFilters(virtualInbound)
			evaluateListenerFilterPredicates(t, filters[wellknown.HTTPInspector].GetFilterDisabled(), tt.http)
			if filters[wellknown.TLSInspector] == nil {
				if len(tt.tls) > 0 {
					t.Fatal("Expected tls inspector, got none")
				}
			} else {
				evaluateListenerFilterPredicates(t, filters[wellknown.TLSInspector].FilterDisabled, tt.tls)
			}
		})
	}
}

func evaluateListenerFilterPredicates(t testing.TB, predicate *listener.ListenerFilterChainMatchPredicate, expected map[int]bool) {
	t.Helper()
	for port, expect := range expected {
		got := xdstest.EvaluateListenerFilterPredicates(predicate, port)
		if got != expect {
			t.Errorf("expected port %v to have match=%v, got match=%v", port, expect, got)
		}
	}
}

func TestSidecarInboundListenerFilters(t *testing.T) {
	testSidecarInboundListenerFilters(t, false)
	testSidecarInboundListenerFilters(t, true)
}

func testSidecarInboundListenerFilters(t *testing.T, enableDualStack bool) {
	if enableDualStack {
		test.SetForTest(t, &features.EnableDualStack, true)
	}
	services := []*model.Service{buildServiceWithPort("test.com", 80, protocol.HTTPS, tnow)}

	expectIstioMTLS := func(t test.Failer, filterChain *listener.FilterChain) {
		tlsContext := &tls.DownstreamTlsContext{}
		if err := filterChain.GetTransportSocket().GetTypedConfig().UnmarshalTo(tlsContext); err != nil {
			t.Fatal(err)
		}
		commonTLSContext := tlsContext.CommonTlsContext
		if len(commonTLSContext.TlsCertificateSdsSecretConfigs) == 0 {
			t.Fatal("expected tls certificates")
		}
		if commonTLSContext.TlsCertificateSdsSecretConfigs[0].Name != "default" {
			t.Fatalf("expected certificate default, actual %s",
				commonTLSContext.TlsCertificates[0].CertificateChain.String())
		}
	}
	instances := make([]*model.ServiceInstance, 0, len(services))
	for _, s := range services {
		var addrs []string
		if enableDualStack {
			addrs = []string{"1.1.1.1", "2001:1::1"}
		} else {
			addrs = []string{"1.1.1.1"}
		}
		instances = append(instances, &model.ServiceInstance{
			Service: s,
			Endpoint: &model.IstioEndpoint{
				EndpointPort: uint32(s.Ports[0].Port),
				Addresses:    addrs,
			},
			ServicePort: s.Ports[0],
		})
	}
	cases := []struct {
		name           string
		sidecarScope   *model.SidecarScope
		mtlsMode       model.MutualTLSMode
		expectedResult func(t test.Failer, filterChain *listener.FilterChain)
	}{
		{
			name: "simulate peer auth disabled on port 80",
			sidecarScope: &model.SidecarScope{
				Sidecar: &networking.Sidecar{
					Ingress: []*networking.IstioIngressListener{
						{
							Port: &networking.SidecarPort{Name: "https-port", Protocol: "https", Number: 80},
							Tls: &networking.ServerTLSSettings{
								Mode:              networking.ServerTLSSettings_SIMPLE,
								ServerCertificate: "cert.pem",
								PrivateKey:        "privatekey.pem",
							},
						},
					},
				},
			},
			mtlsMode: model.MTLSDisable,
			expectedResult: func(t test.Failer, filterChain *listener.FilterChain) {
				tlsContext := &tls.DownstreamTlsContext{}
				if err := filterChain.GetTransportSocket().GetTypedConfig().UnmarshalTo(tlsContext); err != nil {
					t.Fatal(err)
				}
				commonTLSContext := tlsContext.CommonTlsContext
				if len(commonTLSContext.TlsCertificateSdsSecretConfigs) == 0 {
					t.Fatal("expected tls certificates")
				}
				if commonTLSContext.TlsCertificateSdsSecretConfigs[0].Name != "file-cert:cert.pem~privatekey.pem" {
					t.Fatalf("expected certificate httpbin.pem, actual %s",
						commonTLSContext.TlsCertificates[0].CertificateChain.String())
				}
				if tlsContext.RequireClientCertificate.Value {
					t.Fatal("expected RequireClientCertificate to be false")
				}
			},
		},
		{
			name: "simulate peer auth strict",
			sidecarScope: &model.SidecarScope{
				Sidecar: &networking.Sidecar{
					Ingress: []*networking.IstioIngressListener{
						{
							Port: &networking.SidecarPort{Name: "https-port", Protocol: "https", Number: 80},
							Tls: &networking.ServerTLSSettings{
								Mode:              networking.ServerTLSSettings_SIMPLE,
								ServerCertificate: "cert.pem",
								PrivateKey:        "privatekey.pem",
							},
						},
					},
				},
			},
			mtlsMode:       model.MTLSStrict,
			expectedResult: expectIstioMTLS,
		},
		{
			name: "simulate peer auth permissive",
			sidecarScope: &model.SidecarScope{
				Sidecar: &networking.Sidecar{
					Ingress: []*networking.IstioIngressListener{
						{
							Port: &networking.SidecarPort{Name: "https-port", Protocol: "https", Number: 80},
							Tls: &networking.ServerTLSSettings{
								Mode:              networking.ServerTLSSettings_SIMPLE,
								ServerCertificate: "cert.pem",
								PrivateKey:        "privatekey.pem",
							},
						},
					},
				},
			},
			mtlsMode:       model.MTLSPermissive,
			expectedResult: expectIstioMTLS,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			cg := NewConfigGenTest(t, TestOptions{
				Services:     services,
				Instances:    instances,
				ConfigString: mtlsMode(tt.mtlsMode.String()),
			})
			proxy := cg.SetupProxy(nil)
			proxy.Metadata = &model.NodeMetadata{Labels: map[string]string{"app": "foo"}}
			proxy.Labels = proxy.Metadata.Labels
			proxy.SidecarScope = tt.sidecarScope
			test.SetForTest(t, &features.EnableTLSOnSidecarIngress, true)
			listeners := cg.Listeners(proxy)
			virtualInbound := xdstest.ExtractListener("virtualInbound", listeners)
			filterChain := xdstest.ExtractFilterChain("1.1.1.1_80", virtualInbound)
			tt.expectedResult(t, filterChain)
		})
	}
}

func mtlsMode(m string) string {
	return fmt.Sprintf(`apiVersion: security.istio.io/v1
kind: PeerAuthentication
metadata:
  name: default
  namespace: istio-system
spec:
  mtls:
    mode: %s
`, m)
}

func TestHCMInternalAddressConfig(t *testing.T) {
	cg := NewConfigGenTest(t, TestOptions{})
	sidecarProxy := cg.SetupProxy(&model.Proxy{ConfigNamespace: "not-default"})
	test.SetForTest(t, &features.EnableHCMInternalNetworks, true)
	push := cg.PushContext()
	cases := []struct {
		name           string
		networks       *meshconfig.MeshNetworks
		expectedconfig *hcm.HttpConnectionManager_InternalAddressConfig
	}{
		{
			name:           "nil networks",
			expectedconfig: nil,
		},
		{
			name: "networks populated",
			networks: &meshconfig.MeshNetworks{
				Networks: map[string]*meshconfig.Network{
					"default": {
						Endpoints: []*meshconfig.Network_NetworkEndpoints{
							{
								Ne: &meshconfig.Network_NetworkEndpoints_FromCidr{
									FromCidr: "192.168.0.0/16",
								},
							},
						},
					},
				},
			},
			expectedconfig: &hcm.HttpConnectionManager_InternalAddressConfig{
				CidrRanges: []*core.CidrRange{
					{
						AddressPrefix: "192.168.0.0",
						PrefixLen:     &wrapperspb.UInt32Value{Value: 16},
					},
				},
			},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			push.Networks = tt.networks
			lb := &ListenerBuilder{
				push:               push,
				node:               sidecarProxy,
				authzCustomBuilder: &authz.Builder{},
				authzBuilder:       &authz.Builder{},
			}
			httpConnManager := lb.buildHTTPConnectionManager(&httpListenerOpts{})
			if !reflect.DeepEqual(tt.expectedconfig, httpConnManager.InternalAddressConfig) {
				t.Errorf("unexpected internal address config, expected: %v, got :%v", tt.expectedconfig, httpConnManager.InternalAddressConfig)
			}
		})
	}
}

func TestUseRemoteAddressInternalAddressConfig(t *testing.T) {
	cg := NewConfigGenTest(t, TestOptions{})
	sidecarProxy := cg.SetupProxy(&model.Proxy{ConfigNamespace: "not-default"})
	push := cg.PushContext()
	cases := []struct {
		name           string
		networks       *meshconfig.MeshNetworks
		expectedconfig *hcm.HttpConnectionManager_InternalAddressConfig
	}{
		{
			name:           "nil networks",
			expectedconfig: nil,
		},
		{
			name:           "empty networks",
			networks:       &meshconfig.MeshNetworks{},
			expectedconfig: nil,
		},
		{
			name: "networks populated",
			networks: &meshconfig.MeshNetworks{
				Networks: map[string]*meshconfig.Network{
					"default": {
						Endpoints: []*meshconfig.Network_NetworkEndpoints{
							{
								Ne: &meshconfig.Network_NetworkEndpoints_FromCidr{
									FromCidr: "192.168.0.0/16",
								},
							},
							{
								Ne: &meshconfig.Network_NetworkEndpoints_FromCidr{
									FromCidr: "172.16.0.0/12",
								},
							},
						},
					},
				},
			},
			expectedconfig: &hcm.HttpConnectionManager_InternalAddressConfig{
				CidrRanges: []*core.CidrRange{
					{
						AddressPrefix: "172.16.0.0",
						PrefixLen:     &wrapperspb.UInt32Value{Value: 12},
					},
					{
						AddressPrefix: "192.168.0.0",
						PrefixLen:     &wrapperspb.UInt32Value{Value: 16},
					},
				},
			},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			push.Networks = tt.networks
			lb := &ListenerBuilder{
				push:               push,
				node:               sidecarProxy,
				authzCustomBuilder: &authz.Builder{},
				authzBuilder:       &authz.Builder{},
			}
			httpConnManager := lb.buildHTTPConnectionManager(&httpListenerOpts{useRemoteAddress: true})
			if !reflect.DeepEqual(tt.expectedconfig, httpConnManager.InternalAddressConfig) {
				t.Errorf("unexpected internal address config, expected: %v, got :%v", tt.expectedconfig, httpConnManager.InternalAddressConfig)
			}
		})
	}
}

func TestAdditionalAddressesForIPv6(t *testing.T) {
	test.SetForTest(t, &features.EnableAdditionalIpv4OutboundListenerForIpv6Only, true)
	cg := NewConfigGenTest(t, TestOptions{Services: testServices})
	proxy := cg.SetupProxy(&model.Proxy{IPAddresses: []string{"1111:2222::1"}})

	listeners := buildListeners(t, TestOptions{Services: testServices}, proxy)
	vo := xdstest.ExtractListener(model.VirtualOutboundListenerName, listeners)
	if vo == nil {
		t.Fatal("didn't find virtual outbound listener")
	}
	if vo.AdditionalAddresses == nil || len(vo.AdditionalAddresses) != 1 {
		t.Fatal("expected additional ipv4 bind addresses")
	}
}

func TestExtProcExistForInferencePoolEnabledGateway(t *testing.T) {
	test.SetForTest(t, &features.EnableGatewayAPIInferenceExtension, true)

	cg := NewConfigGenTest(t, TestOptions{
		Services: testServices,
	})
	proxy := cg.SetupProxy(&model.Proxy{Labels: map[string]string{"gateway.networking.k8s.io/gateway-name": "foo-gateway"}, ConfigNamespace: "not-default"})
	fakeGatewayController := model.FakeController{
		GatewaysWithInferencePools: sets.New(types.NamespacedName{Name: "foo-gateway", Namespace: "not-default"}),
	}
	cg.env.PushContext().GatewayAPIController = fakeGatewayController

	lstnrs := cg.Listeners(proxy)
	vo := xdstest.ExtractListener("0.0.0.0_8080", lstnrs)
	if vo == nil {
		t.Fatal("didn't find virtual outbound listener")
	}
	for _, fc := range vo.GetFilterChains() {
		_, httpFilters := xdstest.ExtractFilterNames(t, fc)
		if slices.Contains(httpFilters, wellknown.HTTPExternalProcessing) {
			return
		}
	}
	t.Fatal("expected ext proc filter to be added")
}

// TestNoPanicForGatewayNameLabelWhenGatewayAPIDisabled is a regression test: when
// PILOT_ENABLE_GATEWAY_API is disabled the GatewayAPIController is nil. A proxy carrying the
// attacker-settable gateway.networking.k8s.io/gateway-name label must not cause a nil pointer
// dereference while building its inbound listeners.
// The vulnerable lookup is not gated by ENABLE_GATEWAY_API_INFERENCE_EXTENSION, so the test runs with
// feature flag defaults to show the crash is reachable without opting in to inference extensions.
func TestNoPanicForGatewayNameLabelWhenGatewayAPIDisabled(t *testing.T) {
	cg := NewConfigGenTest(t, TestOptions{
		Services: testServices,
	})
	proxy := cg.SetupProxy(&model.Proxy{Labels: map[string]string{"gateway.networking.k8s.io/gateway-name": "foo-gateway"}, ConfigNamespace: "not-default"})

	// GatewayAPIController is intentionally left nil (as it is when Gateway API is disabled).
	if cg.env.PushContext().GatewayAPIController != nil {
		t.Fatal("test precondition failed: expected nil GatewayAPIController")
	}

	// Must not panic.
	lstnrs := cg.Listeners(proxy)

	// No inference pool ext proc filter should be present since there is no controller.
	for _, l := range lstnrs {
		for _, fc := range l.GetFilterChains() {
			_, httpFilters := xdstest.ExtractFilterNames(t, fc)
			if slices.Contains(httpFilters, wellknown.HTTPExternalProcessing) {
				t.Fatalf("did not expect ext proc filter on listener %s when GatewayAPIController is nil", l.GetName())
			}
		}
	}
}

func TestWaypointInternalMultiNetworkAddresses(t *testing.T) {
	test.SetForTest(t, &features.EnableAmbient, true)
	test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)

	testCases := []struct {
		name           string
		addresses      []*workloadapi.NetworkAddress
		localVIPs      []string
		scope          model.ServiceScope
		proxyNetwork   string
		proxyIPs       []string
		expectedVIPs   []string
		unexpectedVIPs []string
	}{
		{
			name: "includes VIPs from same network",
			addresses: []*workloadapi.NetworkAddress{
				{Network: "network-a", Address: netip.MustParseAddr("10.0.0.1").AsSlice()},
				{Network: "network-a", Address: netip.MustParseAddr("10.0.0.2").AsSlice()},
			},
			scope:        model.Global,
			proxyNetwork: "network-a",
			expectedVIPs: []string{"10.0.0.1", "10.0.0.2"},
		},
		{
			name: "dual-stack same network gets all VIPs",
			addresses: []*workloadapi.NetworkAddress{
				{Network: "network-a", Address: netip.MustParseAddr("10.0.0.1").AsSlice()},
				{Network: "network-a", Address: netip.MustParseAddr("fd00::1").AsSlice()},
				{Network: "network-a", Address: netip.MustParseAddr("10.0.0.2").AsSlice()},
				{Network: "network-a", Address: netip.MustParseAddr("fd00::2").AsSlice()},
			},
			scope:        model.Global,
			proxyNetwork: "network-a",
			proxyIPs:     []string{"10.244.0.1", "fd00::99"},
			expectedVIPs: []string{"10.0.0.1", "10.0.0.2", "fd00::1", "fd00::2"},
		},
		{
			name: "excludes VIPs from different network",
			addresses: []*workloadapi.NetworkAddress{
				{Network: "network-a", Address: netip.MustParseAddr("10.0.0.1").AsSlice()},
				{Network: "network-b", Address: netip.MustParseAddr("10.96.0.1").AsSlice()},
			},
			scope:          model.Global,
			proxyNetwork:   "network-a",
			expectedVIPs:   []string{"10.0.0.1"},
			unexpectedVIPs: []string{"10.96.0.1"},
		},
		{
			name: "ipv4-only proxy filters ipv6 VIPs",
			addresses: []*workloadapi.NetworkAddress{
				{Network: "network-a", Address: netip.MustParseAddr("10.0.0.1").AsSlice()},
				{Network: "network-a", Address: netip.MustParseAddr("fd00::1").AsSlice()},
			},
			scope:          model.Global,
			proxyNetwork:   "network-a",
			expectedVIPs:   []string{"10.0.0.1"},
			unexpectedVIPs: []string{"fd00::1"},
		},
		{
			name: "falls back to local cluster VIP when no addresses match network",
			addresses: []*workloadapi.NetworkAddress{
				{Network: "network-b", Address: netip.MustParseAddr("10.96.0.1").AsSlice()},
			},
			scope:          model.Global,
			localVIPs:      []string{"10.0.0.1"},
			proxyNetwork:   "network-a",
			expectedVIPs:   []string{"10.0.0.1"},
			unexpectedVIPs: []string{"10.96.0.1"},
		},
		{
			name: "always includes local cluster VIP even if missing from ServiceInfo",
			addresses: []*workloadapi.NetworkAddress{
				{Network: "network-a", Address: netip.MustParseAddr("10.0.0.2").AsSlice()},
			},
			scope:        model.Global,
			localVIPs:    []string{"10.0.0.1"},
			proxyNetwork: "network-a",
			expectedVIPs: []string{"10.0.0.1", "10.0.0.2"},
		},
		{
			name: "local scope only uses local cluster VIPs",
			addresses: []*workloadapi.NetworkAddress{
				{Network: "network-a", Address: netip.MustParseAddr("10.0.0.1").AsSlice()},
				{Network: "network-a", Address: netip.MustParseAddr("10.0.0.2").AsSlice()},
			},
			scope:          model.Local,
			localVIPs:      []string{"10.0.0.1"},
			proxyNetwork:   "network-a",
			expectedVIPs:   []string{"10.0.0.1"},
			unexpectedVIPs: []string{"10.0.0.2"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &model.Service{
				Hostname: host.Name("svc.default.svc.cluster.local"),
				Attributes: model.ServiceAttributes{
					Name:      "svc",
					Namespace: "default",
				},
				Ports: model.PortList{
					&model.Port{
						Name:     "tcp",
						Port:     80,
						Protocol: protocol.TCP,
					},
				},
			}
			if len(tc.localVIPs) > 0 {
				svc.ClusterVIPs.SetAddressesFor("cluster-1", tc.localVIPs)
			}

			cg := NewConfigGenTest(t, TestOptions{
				ClusterID: "cluster-1",
				ServiceRegistries: []serviceregistry.Instance{
					serviceregistry.Simple{
						ProviderID:          provider.Kubernetes,
						ClusterID:           "cluster-1",
						DiscoveryController: memory.NewServiceDiscovery(svc),
					},
				},
			})
			cg.env.AmbientIndexes = &mockAmbientIndex{
				serviceInfos: []*model.ServiceInfo{
					{
						Service: &workloadapi.Service{
							Name:      svc.Attributes.Name,
							Namespace: svc.Attributes.Namespace,
							Hostname:  svc.Hostname.String(),
							Addresses: tc.addresses,
						},
						Scope: tc.scope,
					},
				},
			}

			proxy := &model.Proxy{
				Type:            model.Waypoint,
				ConfigNamespace: "default",
				Metadata: &model.NodeMetadata{
					ClusterID: "cluster-1",
					Network:   network.ID(tc.proxyNetwork),
				},
				IPAddresses: tc.proxyIPs,
			}
			proxy = cg.SetupProxy(proxy)

			lb := &ListenerBuilder{
				push: cg.PushContext(),
				node: proxy,
			}

			l := lb.buildWaypointInternal(nil, []*model.Service{svc})
			if l == nil {
				t.Fatal("expected listener from buildWaypointInternal")
			}

			ipMatcher := extractIPMatcherFromListener(t, l)
			if ipMatcher == nil {
				t.Fatal("could not extract IP matcher from listener")
			}

			found := map[string]bool{}
			for _, rm := range ipMatcher.RangeMatchers {
				for _, r := range rm.Ranges {
					found[r.AddressPrefix] = true
				}
			}

			for _, expected := range tc.expectedVIPs {
				if !found[expected] {
					t.Errorf("expected VIP %q in IP matcher, got %v", expected, found)
				}
			}

			for _, unexpected := range tc.unexpectedVIPs {
				if found[unexpected] {
					t.Errorf("unexpected VIP %q in IP matcher, got %v", unexpected, found)
				}
			}
		})
	}
}

func TestWaypointHTTPFilterTLSExchange(t *testing.T) {
	test.SetForTest(t, &features.EnableAmbient, true)

	testCases := []struct {
		name                    string
		enableMultiNetwork      bool
		enableTLSProxyHTTPStats bool
		wantFilter              bool
	}{
		{
			name:                    "enabled",
			enableMultiNetwork:      true,
			enableTLSProxyHTTPStats: true,
			wantFilter:              true,
		},
		{
			name:                    "multi-network disabled",
			enableMultiNetwork:      false,
			enableTLSProxyHTTPStats: true,
			wantFilter:              false,
		},
		{
			name:                    "TLS proxy HTTP metrics disabled",
			enableMultiNetwork:      true,
			enableTLSProxyHTTPStats: false,
			wantFilter:              false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			test.SetForTest(t, &features.EnableAmbientMultiNetwork, tc.enableMultiNetwork)
			test.SetForTest(t, &features.EnableAmbientTLSProxyHTTPMetrics, tc.enableTLSProxyHTTPStats)

			svc := &model.Service{
				Hostname: "svc.default.svc.cluster.local",
				Attributes: model.ServiceAttributes{
					Name:      "svc",
					Namespace: "default",
				},
				Ports: model.PortList{{
					Name:     "http",
					Port:     80,
					Protocol: protocol.HTTP,
				}},
			}
			svc.ClusterVIPs.SetAddressesFor("cluster-1", []string{"10.0.0.1"})

			cg := NewConfigGenTest(t, TestOptions{ClusterID: "cluster-1"})
			proxy := cg.SetupProxy(&model.Proxy{
				Type:            model.Waypoint,
				ConfigNamespace: "default",
				Metadata: &model.NodeMetadata{
					ClusterID: "cluster-1",
				},
			})
			lb := &ListenerBuilder{push: cg.PushContext(), node: proxy}

			l := lb.buildWaypointInternal(nil, []*model.Service{svc})
			chainName := model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "http", svc.Hostname, 80)
			filterChain := xdstest.ExtractFilterChain(chainName, l)
			if filterChain == nil {
				t.Fatalf("expected HTTP filter chain %q", chainName)
			}
			_, httpFilters := xdstest.ExtractFilterNames(t, filterChain)
			gotFilter := slices.Contains(httpFilters, "set_tls_filter_exchange")
			if gotFilter != tc.wantFilter {
				t.Fatalf("set_tls_filter_exchange present = %v, want %v; filters: %v", gotFilter, tc.wantFilter, httpFilters)
			}
			if tc.wantFilter && httpFilters[0] != "set_tls_filter_exchange" {
				t.Fatalf("set_tls_filter_exchange must be first; filters: %v", httpFilters)
			}
		})
	}
}

func TestWaypointInternalServiceInfoNilFallback(t *testing.T) {
	test.SetForTest(t, &features.EnableAmbient, true)
	test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)

	cg := NewConfigGenTest(t, TestOptions{})
	push := cg.PushContext()

	svc := &model.Service{
		Hostname: host.Name("svc.default.svc.cluster.local"),
		Attributes: model.ServiceAttributes{
			Namespace: "default",
		},
		Ports: model.PortList{
			&model.Port{
				Name:     "tcp",
				Port:     80,
				Protocol: protocol.TCP,
			},
		},
	}
	svc.ClusterVIPs.SetAddressesFor("cluster-1", []string{"10.0.0.1"})

	// No Kubernetes registry with ServiceInfo set — ServiceInfo returns nil, should fall back to local cluster VIPs
	proxy := &model.Proxy{
		Type:            model.Waypoint,
		ConfigNamespace: "default",
		Metadata: &model.NodeMetadata{
			ClusterID: "cluster-1",
			Network:   "network-a",
		},
	}
	proxy = cg.SetupProxy(proxy)

	lb := &ListenerBuilder{
		push: push,
		node: proxy,
	}

	l := lb.buildWaypointInternal(nil, []*model.Service{svc})
	if l == nil {
		t.Fatal("expected listener from buildWaypointInternal")
	}

	ipMatcher := extractIPMatcherFromListener(t, l)
	if ipMatcher == nil {
		t.Fatal("could not extract IP matcher from listener")
	}

	found := map[string]bool{}
	for _, rm := range ipMatcher.RangeMatchers {
		for _, r := range rm.Ranges {
			found[r.AddressPrefix] = true
		}
	}

	if !found["10.0.0.1"] {
		t.Errorf("expected local cluster VIP 10.0.0.1 in IP matcher, got %v", found)
	}
}

func TestWaypointInternalAutoAllocatedIPs(t *testing.T) {
	test.SetForTest(t, &features.EnableAmbient, true)
	test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)

	svc := &model.Service{
		Hostname: host.Name("fake-egress.example.com"),
		Attributes: model.ServiceAttributes{
			Namespace: "default",
		},
		AutoAllocatedIPv4Address: "240.240.0.1",
		AutoAllocatedIPv6Address: "2001:2::f001",
		Ports: model.PortList{
			&model.Port{
				Name:     "http",
				Port:     80,
				Protocol: protocol.HTTP,
			},
		},
	}

	cg := NewConfigGenTest(t, TestOptions{})

	proxy := &model.Proxy{
		Type:            model.Waypoint,
		ConfigNamespace: "default",
		Metadata: &model.NodeMetadata{
			ClusterID: "cluster-1",
			Network:   "network-a",
		},
		IPAddresses: []string{"10.244.0.1", "fd00::1"},
	}
	proxy = cg.SetupProxy(proxy)

	lb := &ListenerBuilder{
		push: cg.PushContext(),
		node: proxy,
	}

	l := lb.buildWaypointInternal(nil, []*model.Service{svc})
	if l == nil {
		t.Fatal("expected listener from buildWaypointInternal")
	}

	ipMatcher := extractIPMatcherFromListener(t, l)
	if ipMatcher == nil {
		t.Fatal("could not extract IP matcher from listener")
	}

	found := map[string]bool{}
	for _, rm := range ipMatcher.RangeMatchers {
		for _, r := range rm.Ranges {
			found[r.AddressPrefix] = true
		}
	}

	if !found["240.240.0.1"] {
		t.Errorf("expected auto-allocated IPv4 address in IP matcher, got %v", found)
	}
	if !found["2001:2::f001"] {
		t.Errorf("expected auto-allocated IPv6 address in IP matcher, got %v", found)
	}
}

// extractIPMatcherFromListener extracts the IPMatcher from a waypoint listener's filter chain matcher.
func extractIPMatcherFromListener(t *testing.T, l *listener.Listener) *matcher.IPMatcher {
	t.Helper()

	if l.FilterChainMatcher == nil {
		return nil
	}

	mt, ok := l.FilterChainMatcher.MatcherType.(*matcher.Matcher_MatcherTree_)
	if !ok || mt.MatcherTree == nil {
		return nil
	}

	// When ambient multi-network is enabled, hostnames are checked first (ExactMapMatch) and the IP matcher
	// is nested under OnNoMatch.
	var ipTree *matcher.Matcher_MatcherTree
	switch mt.MatcherTree.TreeType.(type) {
	case *matcher.Matcher_MatcherTree_CustomMatch:
		ipTree = mt.MatcherTree
	case *matcher.Matcher_MatcherTree_ExactMatchMap:
		if l.FilterChainMatcher.OnNoMatch == nil {
			return nil
		}
		sub, ok := l.FilterChainMatcher.OnNoMatch.OnMatch.(*matcher.Matcher_OnMatch_Matcher)
		if !ok || sub.Matcher == nil {
			return nil
		}
		nested, ok := sub.Matcher.MatcherType.(*matcher.Matcher_MatcherTree_)
		if !ok || nested.MatcherTree == nil {
			return nil
		}
		if _, ok := nested.MatcherTree.TreeType.(*matcher.Matcher_MatcherTree_CustomMatch); !ok {
			return nil
		}
		ipTree = nested.MatcherTree
	default:
		return nil
	}

	typedCfg, ok := ipTree.TreeType.(*matcher.Matcher_MatcherTree_CustomMatch)
	if !ok || typedCfg.CustomMatch == nil {
		return nil
	}

	ipMatcher := &matcher.IPMatcher{}
	if err := typedCfg.CustomMatch.TypedConfig.UnmarshalTo(ipMatcher); err != nil {
		return nil
	}

	return ipMatcher
}

// TestWaypointInternalHeadlessServiceNoEmptyRanges verifies that a service
// with no addresses (the shape headless services take on IPv6 clusters,
// where constants.UnspecifiedIP gets filtered out by FilterAddressesByIPFamily)
// does not produce an IPMatcher_IPRangeMatcher with an empty Ranges slice.
// An empty Ranges violates the proto's repeated.min_items=1 rule and is
// rejected by envoy. See https://github.com/istio/istio/issues/60310.
func TestWaypointInternalHeadlessServiceNoEmptyRanges(t *testing.T) {
	test.SetForTest(t, &features.EnableAmbient, true)

	cg := NewConfigGenTest(t, TestOptions{})

	// Headless service: no ClusterVIPs, no AutoAllocated address, no
	// DefaultAddress. svcAddresses in buildWaypointInternal will be empty.
	svc := &model.Service{
		Hostname: host.Name("headless.default.svc.cluster.local"),
		Attributes: model.ServiceAttributes{
			Namespace: "default",
		},
		Ports: model.PortList{
			&model.Port{
				Name:     "http",
				Port:     80,
				Protocol: protocol.HTTP,
			},
		},
	}

	proxy := &model.Proxy{
		Type:            model.Waypoint,
		ConfigNamespace: "default",
		Metadata: &model.NodeMetadata{
			ClusterID: "cluster-1",
			Network:   "network-a",
		},
	}
	proxy = cg.SetupProxy(proxy)

	lb := &ListenerBuilder{
		push: cg.PushContext(),
		node: proxy,
	}

	l := lb.buildWaypointInternal(nil, []*model.Service{svc})
	if l == nil {
		t.Fatal("expected listener from buildWaypointInternal")
	}

	// If an IPMatcher exists, none of its RangeMatchers may have empty Ranges.
	if ipMatcher := extractIPMatcherFromListener(t, l); ipMatcher != nil {
		for i, rm := range ipMatcher.RangeMatchers {
			if len(rm.Ranges) == 0 {
				t.Fatalf("IPMatcher.RangeMatchers[%d].Ranges is empty; envoy rejects this (proto min_items=1). "+
					"Headless services must elide the IPRangeMatcher entry entirely.", i)
			}
		}
	}
}

func TestPreserveHeader(t *testing.T) {
	cg := NewConfigGenTest(t, TestOptions{
		MeshConfig: &meshconfig.MeshConfig{
			DefaultConfig: &meshconfig.ProxyConfig{
				ProxyHeaders: &meshconfig.ProxyConfig_ProxyHeaders{
					PreserveHttp1HeaderCase: wrapperspb.Bool(true),
				},
			},
		},
	})

	push := cg.PushContext()
	cases := []struct {
		name       string
		opts       *httpListenerOpts
		isExpected func(*hcm.HttpConnectionManager) error
	}{
		{
			name: "when preserve header case is enabled, http 1.0 settings should be preserved",
			opts: &httpListenerOpts{
				connectionManager: &hcm.HttpConnectionManager{
					HttpProtocolOptions: &core.Http1ProtocolOptions{
						AcceptHttp_10: true,
					},
				},
			},
			isExpected: func(httpConnManager *hcm.HttpConnectionManager) error {
				if httpConnManager.HttpProtocolOptions == nil || !httpConnManager.HttpProtocolOptions.AcceptHttp_10 {
					return fmt.Errorf("http 1.0 settings not preserved")
				}
				return nil
			},
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			sidecarProxy := cg.SetupProxy(nil)
			lb := &ListenerBuilder{
				push:               push,
				node:               sidecarProxy,
				authzCustomBuilder: &authz.Builder{},
				authzBuilder:       &authz.Builder{},
			}
			assert.NoError(t, tt.isExpected(lb.buildHTTPConnectionManager(tt.opts)))
		})
	}
}

const sidecarXFCCFilterName = "istio.sidecar.xfcc_client_identity"

func TestSidecarXFCCClientIdentityFilter(t *testing.T) {
	cg := NewConfigGenTest(t, TestOptions{})
	push := cg.PushContext()

	cases := []struct {
		name       string
		proxy      *model.Proxy
		opts       *httpListenerOpts
		isExpected func(*hcm.HttpConnectionManager) error
	}{
		{
			name: "hbone + APPEND_FORWARD",
			opts: &httpListenerOpts{
				hbone: true,
				class: istionetworking.ListenerClassSidecarInbound,
				connectionManager: &hcm.HttpConnectionManager{
					ForwardClientCertDetails: hcm.HttpConnectionManager_APPEND_FORWARD,
				},
			},
			isExpected: expectXFCCAction(core.HeaderValueOption_APPEND_IF_EXISTS_OR_ADD),
		},
		{
			name: "hbone + SANITIZE_SET",
			opts: &httpListenerOpts{
				hbone: true,
				class: istionetworking.ListenerClassSidecarInbound,
				connectionManager: &hcm.HttpConnectionManager{
					ForwardClientCertDetails: hcm.HttpConnectionManager_SANITIZE_SET,
				},
			},
			isExpected: expectXFCCAction(core.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD),
		},
		{
			name: "hbone + SANITIZE",
			opts: &httpListenerOpts{
				hbone: true,
				class: istionetworking.ListenerClassSidecarInbound,
				connectionManager: &hcm.HttpConnectionManager{
					ForwardClientCertDetails: hcm.HttpConnectionManager_SANITIZE,
				},
			},
			isExpected: expectNoXFCC(),
		},
		{
			name: "hbone + FORWARD_ONLY",
			opts: &httpListenerOpts{
				hbone: true,
				class: istionetworking.ListenerClassSidecarInbound,
				connectionManager: &hcm.HttpConnectionManager{
					ForwardClientCertDetails: hcm.HttpConnectionManager_FORWARD_ONLY,
				},
			},
			isExpected: expectNoXFCC(),
		},
		{
			name: "non-hbone + APPEND_FORWARD",
			opts: &httpListenerOpts{
				hbone: false,
				class: istionetworking.ListenerClassSidecarInbound,
				connectionManager: &hcm.HttpConnectionManager{
					ForwardClientCertDetails: hcm.HttpConnectionManager_APPEND_FORWARD,
				},
			},
			isExpected: expectNoXFCC(),
		},
		{
			name: "hbone + APPEND_FORWARD + outbound",
			opts: &httpListenerOpts{
				hbone: true,
				class: istionetworking.ListenerClassSidecarOutbound,
				connectionManager: &hcm.HttpConnectionManager{
					ForwardClientCertDetails: hcm.HttpConnectionManager_APPEND_FORWARD,
				},
			},
			isExpected: expectNoXFCC(),
		},
		{
			name:  "hbone + APPEND_FORWARD + Router",
			proxy: &model.Proxy{Type: model.Router},
			opts: &httpListenerOpts{
				hbone: true,
				class: istionetworking.ListenerClassSidecarInbound,
				connectionManager: &hcm.HttpConnectionManager{
					ForwardClientCertDetails: hcm.HttpConnectionManager_APPEND_FORWARD,
				},
			},
			isExpected: expectNoXFCC(),
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			proxy := cg.SetupProxy(tt.proxy)
			lb := &ListenerBuilder{
				push:               push,
				node:               proxy,
				authzCustomBuilder: &authz.Builder{},
				authzBuilder:       &authz.Builder{},
			}
			assert.NoError(t, tt.isExpected(lb.buildHTTPConnectionManager(tt.opts)))
		})
	}
}

// expectNoXFCC returns a check that fails if the XFCC synthesis filter is present.
func expectNoXFCC() func(*hcm.HttpConnectionManager) error {
	return func(connMgr *hcm.HttpConnectionManager) error {
		if findXFCCFilter(connMgr) != nil {
			return fmt.Errorf("did not expect %q filter, but it was added", sidecarXFCCFilterName)
		}
		return nil
	}
}

// expectXFCCAction returns a check that fails unless the XFCC synthesis filter is
// present and its request header mutation uses the given append action.
func expectXFCCAction(want core.HeaderValueOption_HeaderAppendAction) func(*hcm.HttpConnectionManager) error {
	return func(connMgr *hcm.HttpConnectionManager) error {
		filter := findXFCCFilter(connMgr)
		if filter == nil {
			return fmt.Errorf("expected %q filter, but it was not added", sidecarXFCCFilterName)
		}
		hm := &header_mutationv3.HeaderMutation{}
		if err := filter.GetTypedConfig().UnmarshalTo(hm); err != nil {
			return fmt.Errorf("failed to unmarshal %q typed config: %v", sidecarXFCCFilterName, err)
		}
		muts := hm.GetMutations().GetRequestMutations()
		if len(muts) != 1 {
			return fmt.Errorf("expected exactly 1 request mutation, got %d", len(muts))
		}
		opt := muts[0].GetAppend()
		if opt == nil {
			return fmt.Errorf("expected an append mutation on the XFCC header")
		}
		if got := opt.GetHeader().GetKey(); got != "x-forwarded-client-cert" {
			return fmt.Errorf("expected header key x-forwarded-client-cert, got %q", got)
		}
		if got := opt.GetAppendAction(); got != want {
			return fmt.Errorf("expected append action %v, got %v", want, got)
		}
		return nil
	}
}

func findXFCCFilter(connMgr *hcm.HttpConnectionManager) *hcm.HttpFilter {
	for _, f := range connMgr.GetHttpFilters() {
		if f.GetName() == sidecarXFCCFilterName {
			return f
		}
	}
	return nil
}

func TestVirtualOutboundListenerAllowAnyDynamicDNS(t *testing.T) {
	meshCfg := mesh.DefaultMeshConfig()
	meshCfg.OutboundTrafficPolicy = &meshconfig.MeshConfig_OutboundTrafficPolicy{
		Mode: meshconfig.MeshConfig_OutboundTrafficPolicy_ALLOW_ANY_DYNAMIC_DNS,
	}
	listeners := buildListeners(t, TestOptions{
		Services:   testServices,
		MeshConfig: meshCfg,
	}, nil)

	vo := xdstest.ExtractListener(model.VirtualOutboundListenerName, listeners)
	if vo == nil {
		t.Fatal("didn't find virtual outbound listener")
	}

	listenertest.VerifyListener(t, vo, listenertest.ListenerTest{
		Filters: []string{wellknown.HTTPInspector},
		FilterChains: []listenertest.FilterChainTest{
			{Name: model.VirtualOutboundBlackholeFilterChainName},
			{
				Name:           model.VirtualOutboundCatchAllTCPFilterChainName + "-http",
				NetworkFilters: []string{wellknown.HTTPConnectionManager},
				HTTPFilters:    []string{"envoy.filters.http.dynamic_forward_proxy"},
				ValidateHCM: func(t test.Failer, h *hcm.HttpConnectionManager) {
					rc := h.GetRouteConfig()
					if rc == nil || len(rc.VirtualHosts) == 0 || len(rc.VirtualHosts[0].Routes) == 0 {
						t.Fatalf("expected catch-all route in HCM route config")
					}
					cluster := rc.VirtualHosts[0].Routes[0].GetRoute().GetCluster()
					assert.Equal(t, cluster, util.AllowAnyDynamicDNSCluster)
				},
			},
			{
				Name:           model.VirtualOutboundCatchAllTCPFilterChainName,
				NetworkFilters: []string{wellknown.TCPProxy},
			},
		},
		TotalMatch: true,
	})
}

func TestDFPHTTPFilterInjectedInOutboundHCM(t *testing.T) {
	meshCfg := mesh.DefaultMeshConfig()
	meshCfg.OutboundTrafficPolicy = &meshconfig.MeshConfig_OutboundTrafficPolicy{
		Mode: meshconfig.MeshConfig_OutboundTrafficPolicy_ALLOW_ANY_DYNAMIC_DNS,
	}
	listeners := buildListeners(t, TestOptions{
		Services:   testServices,
		MeshConfig: meshCfg,
	}, nil)

	for _, l := range listeners {
		if l.Name == model.VirtualOutboundListenerName || l.Name == model.VirtualInboundListenerName {
			continue
		}
		for _, fc := range l.FilterChains {
			for _, f := range fc.Filters {
				if f.Name != wellknown.HTTPConnectionManager {
					continue
				}
				hcmCfg := &hcm.HttpConnectionManager{}
				if err := f.GetTypedConfig().UnmarshalTo(hcmCfg); err != nil {
					t.Fatalf("failed to unmarshal HCM: %v", err)
				}
				foundDFP := false
				for _, hf := range hcmCfg.HttpFilters {
					if hf.Name == "envoy.filters.http.dynamic_forward_proxy" {
						foundDFP = true
						break
					}
				}
				if !foundDFP {
					t.Errorf("listener %s chain %s: expected DFP HTTP filter in outbound HCM", l.Name, fc.Name)
				}
			}
		}
	}
}

func TestBuildHTTPConnectionManagerWithConnectionSettings(t *testing.T) {
	tests := []struct {
		name          string
		cs            *meshconfig.ProxyConfig_ConnectionSettings
		nodeType      model.NodeType
		pathNormalize *meshconfig.MeshConfig_ProxyPathNormalization
		verify        func(t *testing.T, cm *hcm.HttpConnectionManager)
	}{
		{
			name: "EDGE profile on gateway applies all defaults",
			cs: &meshconfig.ProxyConfig_ConnectionSettings{
				Profile: meshconfig.ProxyConfig_ConnectionSettings_EDGE,
			},
			nodeType: model.Router,
			verify: func(t *testing.T, cm *hcm.HttpConnectionManager) {
				assert.Equal(t, int64(300), cm.StreamIdleTimeout.GetSeconds())
				assert.Equal(t, int64(300), cm.RequestTimeout.GetSeconds())
				assert.Equal(t, int64(3600), cm.CommonHttpProtocolOptions.IdleTimeout.GetSeconds())
				assert.Equal(t, true, cm.MergeSlashes)
				assert.Equal(t, hcm.HttpConnectionManager_UNESCAPE_AND_REDIRECT, cm.PathWithEscapedSlashesAction)
				assert.Equal(t, uint32(100), cm.Http2ProtocolOptions.MaxConcurrentStreams.GetValue())
				assert.Equal(t, core.HttpProtocolOptions_REJECT_REQUEST, cm.CommonHttpProtocolOptions.HeadersWithUnderscoresAction)
			},
		},
		{
			name: "EDGE profile on sidecar does not apply defaults",
			cs: &meshconfig.ProxyConfig_ConnectionSettings{
				Profile: meshconfig.ProxyConfig_ConnectionSettings_EDGE,
			},
			nodeType: model.SidecarProxy,
			verify: func(t *testing.T, cm *hcm.HttpConnectionManager) {
				// StreamIdleTimeout should be the default 0s, not the EDGE 300s
				assert.Equal(t, time.Duration(0), cm.StreamIdleTimeout.AsDuration())
				assert.Equal(t, (*core.Http2ProtocolOptions)(nil), cm.Http2ProtocolOptions)
			},
		},
		{
			name: "explicit values on sidecar are applied",
			cs: &meshconfig.ProxyConfig_ConnectionSettings{
				Profile:               meshconfig.ProxyConfig_ConnectionSettings_SIDECAR,
				HttpStreamIdleTimeout: durationpb.New(600 * time.Second),
				HttpMergeSlashes:      &wrapperspb.BoolValue{Value: true},
			},
			nodeType: model.SidecarProxy,
			verify: func(t *testing.T, cm *hcm.HttpConnectionManager) {
				assert.Equal(t, int64(600), cm.StreamIdleTimeout.GetSeconds())
				assert.Equal(t, true, cm.MergeSlashes)
			},
		},
		{
			name: "explicit overrides on gateway take precedence over EDGE defaults",
			cs: &meshconfig.ProxyConfig_ConnectionSettings{
				Profile:               meshconfig.ProxyConfig_ConnectionSettings_EDGE,
				HttpStreamIdleTimeout: durationpb.New(120 * time.Second),
				HttpMergeSlashes:      &wrapperspb.BoolValue{Value: false},
			},
			nodeType: model.Router,
			verify: func(t *testing.T, cm *hcm.HttpConnectionManager) {
				// Explicit override
				assert.Equal(t, int64(120), cm.StreamIdleTimeout.GetSeconds())
				assert.Equal(t, false, cm.MergeSlashes)
				// EDGE defaults still applied for unset fields
				assert.Equal(t, int64(3600), cm.CommonHttpProtocolOptions.IdleTimeout.GetSeconds())
				assert.Equal(t, uint32(100), cm.Http2ProtocolOptions.MaxConcurrentStreams.GetValue())
			},
		},
		{
			name: "ConnectionSettings MergeSlashes=false overrides MeshConfig MERGE_SLASHES",
			cs: &meshconfig.ProxyConfig_ConnectionSettings{
				HttpMergeSlashes: &wrapperspb.BoolValue{Value: false},
			},
			nodeType: model.SidecarProxy,
			pathNormalize: &meshconfig.MeshConfig_ProxyPathNormalization{
				Normalization: meshconfig.MeshConfig_ProxyPathNormalization_MERGE_SLASHES,
			},
			verify: func(t *testing.T, cm *hcm.HttpConnectionManager) {
				// MeshConfig sets MergeSlashes=true, but ConnectionSettings overrides to false
				assert.Equal(t, false, cm.MergeSlashes)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mc := mesh.DefaultMeshConfig()
			mc.DefaultConfig.ConnectionSettings = tt.cs
			if tt.pathNormalize != nil {
				mc.PathNormalization = tt.pathNormalize
			}
			cg := NewConfigGenTest(t, TestOptions{MeshConfig: mc})
			proxy := cg.SetupProxy(nil)
			proxy.Type = tt.nodeType
			proxy.Metadata.ProxyConfig = nil // Force fallback to mesh default
			push := cg.PushContext()
			lb := &ListenerBuilder{
				push:               push,
				node:               proxy,
				connectionSettings: resolveConnectionSettings(proxy, push),
				authzCustomBuilder: &authz.Builder{},
				authzBuilder:       &authz.Builder{},
			}
			cm := lb.buildHTTPConnectionManager(&httpListenerOpts{})
			tt.verify(t, cm)
		})
	}
}
