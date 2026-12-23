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
	"strings"
	"testing"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	brotli "github.com/envoyproxy/go-control-plane/envoy/extensions/compression/brotli/compressor/v3"
	gzip "github.com/envoyproxy/go-control-plane/envoy/extensions/compression/gzip/compressor/v3"
	zstd "github.com/envoyproxy/go-control-plane/envoy/extensions/compression/zstd/compressor/v3"
	compressor "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/compressor/v3"
	hcm "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	"google.golang.org/protobuf/types/known/wrapperspb"

	extensions "istio.io/api/extensions/v1alpha1"
	api "istio.io/api/networking/v1alpha1"
	selectorpb "istio.io/api/type/v1beta1"
	"istio.io/istio/pilot/pkg/model"
	networking "istio.io/istio/pilot/pkg/networking"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/visibility"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/wellknown"
)

func compressionSettings() *api.HTTPSettings {
	return &api.HTTPSettings{Compression: &api.CompressionSettings{Response: &api.CompressionSettings_Response{Compressors: []*api.Compressor{
		{CompressorConfig: &api.Compressor_Zstd{Zstd: &api.ZstdCompressor{}}},
		{CompressorConfig: &api.Compressor_Gzip{Gzip: &api.GzipCompressor{}}},
		{CompressorConfig: &api.Compressor_Brotli{Brotli: &api.BrotliCompressor{}}},
	}}}}
}

func TestHTTPCompressionDefaults(t *testing.T) {
	for _, remove := range []*wrapperspb.BoolValue{nil, wrapperspb.Bool(false), wrapperspb.Bool(true)} {
		response := compressionSettings().Compression.Response
		response.RemoveAcceptEncodingHeader = remove
		filters := buildHTTPCompressors(response)
		assert.Equal(t, len(filters), 3)
		for i, codec := range []string{"zstd", "gzip", "brotli"} {
			assert.Equal(t, filters[i].Name, "envoy.filters.http.compressor."+codec)
			cfg := &compressor.Compressor{}
			assert.NoError(t, filters[i].GetTypedConfig().UnmarshalTo(cfg))
			assert.NoError(t, cfg.ValidateAll())
			assert.Equal(t, cfg.CompressorLibrary.Name, "envoy.compression."+codec+".compressor")
			assert.Equal(t, cfg.ResponseDirectionConfig.CommonConfig.MinContentLength.Value, uint32(500))
			assert.Equal(t, len(cfg.ResponseDirectionConfig.CommonConfig.ContentTypeMatcher), 0)
			assert.Equal(t, cfg.ResponseDirectionConfig.DisableOnEtagHeader, false)
			assert.Equal(t, cfg.RequestDirectionConfig == nil, true)
			assert.Equal(t, cfg.ResponseDirectionConfig.RemoveAcceptEncodingHeader, i == 2 && (remove == nil || remove.Value))
		}
	}
	assert.Equal(t, len(buildHTTPCompressors(nil)), 0)
	assert.Equal(t, len(buildHTTPCompressors(&api.CompressionSettings_Response{})), 0)
}

func TestHTTPCompressionSettings(t *testing.T) {
	response := &api.CompressionSettings_Response{DisableOnEtag: wrapperspb.Bool(true), Compressors: []*api.Compressor{
		{
			MinContentLength: wrapperspb.UInt32(1024),
			ContentType:      []string{"application/json", "text/plain"},
			CompressorConfig: &api.Compressor_Gzip{Gzip: &api.GzipCompressor{
				CompressionLevel: wrapperspb.UInt32(7), WindowBits: wrapperspb.UInt32(15), MemoryLevel: wrapperspb.UInt32(9), ChunkSize: wrapperspb.UInt32(8192),
			}},
		},
		{MinContentLength: wrapperspb.UInt32(0), CompressorConfig: &api.Compressor_Brotli{Brotli: &api.BrotliCompressor{
			Quality: wrapperspb.UInt32(0), WindowBits: wrapperspb.UInt32(24), InputBlockBits: wrapperspb.UInt32(16), ChunkSize: wrapperspb.UInt32(16384),
		}}},
		{CompressorConfig: &api.Compressor_Zstd{Zstd: &api.ZstdCompressor{CompressionLevel: wrapperspb.UInt32(22), ChunkSize: wrapperspb.UInt32(65536)}}},
	}}
	filters := buildHTTPCompressors(response)
	configs := make([]*compressor.Compressor, 3)
	for i, f := range filters {
		cfg := &compressor.Compressor{}
		assert.NoError(t, f.GetTypedConfig().UnmarshalTo(cfg))
		assert.Equal(t, cfg.ResponseDirectionConfig.DisableOnEtagHeader, true)
		assert.NoError(t, cfg.ValidateAll())
		configs[i] = cfg
	}
	assert.Equal(t, configs[0].ResponseDirectionConfig.CommonConfig.MinContentLength.Value, uint32(1024))
	contentTypes := configs[0].ResponseDirectionConfig.CommonConfig.ContentTypeMatcher
	assert.Equal(t, len(contentTypes), 2)
	for i, want := range []string{"application/json", "text/plain"} {
		assert.Equal(t, contentTypes[i].GetExact(), want)
		assert.Equal(t, contentTypes[i].IgnoreCase, true)
	}
	assert.Equal(t, configs[1].ResponseDirectionConfig.CommonConfig.MinContentLength.Value, uint32(0))
	gz := &gzip.Gzip{}
	assert.NoError(t, configs[0].CompressorLibrary.TypedConfig.UnmarshalTo(gz))
	assert.NoError(t, gz.ValidateAll())
	assert.Equal(t, gz.CompressionLevel, gzip.Gzip_COMPRESSION_LEVEL_7)
	assert.Equal(t, gz.WindowBits.Value, uint32(15))
	assert.Equal(t, gz.MemoryLevel.Value, uint32(9))
	assert.Equal(t, gz.ChunkSize.Value, uint32(8192))
	br := &brotli.Brotli{}
	assert.NoError(t, configs[1].CompressorLibrary.TypedConfig.UnmarshalTo(br))
	assert.NoError(t, br.ValidateAll())
	assert.Equal(t, br.Quality.Value, uint32(0))
	assert.Equal(t, br.WindowBits.Value, uint32(24))
	assert.Equal(t, br.InputBlockBits.Value, uint32(16))
	assert.Equal(t, br.ChunkSize.Value, uint32(16384))
	zs := &zstd.Zstd{}
	assert.NoError(t, configs[2].CompressorLibrary.TypedConfig.UnmarshalTo(zs))
	assert.NoError(t, zs.ValidateAll())
	assert.Equal(t, zs.CompressionLevel.Value, uint32(22))
	assert.Equal(t, zs.ChunkSize.Value, uint32(65536))
}

func TestInboundCompressionListenerScope(t *testing.T) {
	cfg := config.Config{Meta: config.Meta{GroupVersionKind: gvk.InboundTrafficPolicy, Name: "compression", Namespace: "foo"}, Spec: &api.InboundTrafficPolicy{
		Http: compressionSettings(), PortLevelSettings: []*api.PortTrafficPolicy{{Port: &selectorpb.PortSelector{Number: 8080}}},
	}}
	for _, tt := range []struct {
		name        string
		proxy       *model.Proxy
		class       networking.ListenerClass
		port        int
		gatewayPort uint32
		want        int
	}{
		{name: "sidecar inbound", class: networking.ListenerClassSidecarInbound, port: 8081, want: 3},
		{name: "sidecar override disables", class: networking.ListenerClassSidecarInbound, port: 8080},
		{name: "outbound unchanged", class: networking.ListenerClassSidecarOutbound, port: 8081},
		{name: "istio gateway", proxy: &model.Proxy{Type: model.Router}, class: networking.ListenerClassGateway, port: 8081, want: 3},
		{name: "istio gateway uses workload port", proxy: &model.Proxy{Type: model.Router}, class: networking.ListenerClassGateway, port: 8080, gatewayPort: 80},
		{
			name:        "gateway API uses listener port",
			proxy:       &model.Proxy{Type: model.Router, Labels: map[string]string{"gateway.networking.k8s.io/gateway-name": "ingress"}},
			class:       networking.ListenerClassGateway,
			port:        8080,
			gatewayPort: 80,
			want:        3,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cg := NewConfigGenTest(t, TestOptions{Configs: []config.Config{cfg}})
			p := tt.proxy
			if p == nil {
				p = &model.Proxy{}
			}
			p.ConfigNamespace = "foo"
			p = cg.SetupProxy(p)
			lb := NewListenerBuilder(p, cg.PushContext())
			h := lb.buildHTTPConnectionManager(&httpListenerOpts{class: tt.class, port: tt.port, gatewayListenerPort: tt.gatewayPort})
			assert.Equal(t, countHTTPCompressors(h), tt.want)
			assert.Equal(t, h.HttpFilters[len(h.HttpFilters)-1].Name, wellknown.Router)
		})
	}
}

func TestWaypointCompressionServiceIsolation(t *testing.T) {
	cfg := config.Config{Meta: config.Meta{GroupVersionKind: gvk.InboundTrafficPolicy, Name: "compression", Namespace: "foo"}, Spec: &api.InboundTrafficPolicy{
		TargetRefs: []*selectorpb.PolicyTargetReference{{Kind: "Service", Name: "service-a"}}, Http: compressionSettings(),
		PortLevelSettings: []*api.PortTrafficPolicy{{Port: &selectorpb.PortSelector{Number: 81}}},
	}}
	lb, svc, cc := newWaypointAuthzTest(t, cfg)
	cc.port.TargetPort = 8080
	check := func(s *model.Service, port int, want int) {
		t.Helper()
		cc.port.ServicePort = &model.Port{Name: "http", Port: port}
		fs := lb.buildWaypointInboundHTTPFilters(s, cc)
		h := &hcm.HttpConnectionManager{}
		assert.NoError(t, fs[0].GetTypedConfig().UnmarshalTo(h))
		assert.Equal(t, countHTTPCompressors(h), want)
		assert.Equal(t, h.HttpFilters[len(h.HttpFilters)-1].Name, wellknown.Router)
	}
	check(svc, 80, 3)
	check(svc, 81, 0)
	other := svc.DeepCopy()
	other.Attributes.Name = "service-b"
	check(other, 80, 0)
	other.Attributes.Name = "service-a"
	other.Attributes.Namespace = "other"
	check(other, 80, 0)
	check(nil, 80, 0)
}

func countHTTPCompressors(h *hcm.HttpConnectionManager) int {
	count := 0
	for _, f := range h.HttpFilters {
		if strings.HasPrefix(f.Name, "envoy.filters.http.compressor.") {
			count++
		}
	}
	return count
}

func TestInboundCompressionGeneratedListeners(t *testing.T) {
	for _, surface := range []string{"sidecar", "istio gateway", "gateway API"} {
		t.Run(surface, func(t *testing.T) {
			svc := buildHTTPService("service.foo.svc.cluster.local", visibility.Public, "10.0.0.1", "foo", 80, 81)
			svc.Attributes.Name = "service"
			var instances []*model.ServiceInstance
			for i, port := range svc.Ports {
				instances = append(instances, &model.ServiceInstance{Service: svc, ServicePort: port, Endpoint: &model.IstioEndpoint{
					Addresses: []string{"1.1.1.1"}, EndpointPort: uint32(8080 + i), ServicePortName: port.Name,
				}})
			}
			disabledPort := 8080
			proxy := &model.Proxy{Type: model.SidecarProxy, ConfigNamespace: "foo", IPAddresses: []string{"1.1.1.1"}}
			gatewayConfig := ""
			if surface != "sidecar" {
				proxy.Type = model.Router
				proxy.Labels = map[string]string{"istio": "ingressgateway"}
				if surface == "gateway API" {
					proxy.Labels["gateway.networking.k8s.io/gateway-name"] = "ingress"
					disabledPort = 80
				}
				gatewayConfig = `apiVersion: networking.istio.io/v1
kind: Gateway
metadata:
  name: ingress
  namespace: foo
spec:
  selector: {istio: ingressgateway}
  servers:
  - port: {number: 80, name: http, protocol: HTTP}
    hosts: ["*"]
  - port: {number: 81, name: http-other, protocol: HTTP}
    hosts: ["*"]
`
			}
			cfg := config.Config{Meta: config.Meta{GroupVersionKind: gvk.InboundTrafficPolicy, Namespace: "foo", Name: "compression"}, Spec: &api.InboundTrafficPolicy{
				Http: compressionSettings(), PortLevelSettings: []*api.PortTrafficPolicy{{Port: &selectorpb.PortSelector{Number: uint32(disabledPort)}}},
			}}
			cg := NewConfigGenTest(t, TestOptions{Services: []*model.Service{svc}, Instances: instances, Configs: []config.Config{cfg}, ConfigString: gatewayConfig})
			proxy = cg.SetupProxy(proxy)
			seen := map[uint32]int{}
			for _, l := range cg.Listeners(proxy) {
				for _, chain := range l.FilterChains {
					port := l.GetAddress().GetSocketAddress().GetPortValue()
					if surface == "sidecar" {
						if l.TrafficDirection != core.TrafficDirection_INBOUND {
							continue
						}
						port = chain.GetFilterChainMatch().GetDestinationPort().GetValue()
					}
					if port != 8080 && port != 8081 {
						continue
					}
					for _, f := range chain.Filters {
						if f.Name != wellknown.HTTPConnectionManager {
							continue
						}
						h := &hcm.HttpConnectionManager{}
						assert.NoError(t, f.GetTypedConfig().UnmarshalTo(h))
						want := 0
						if port == 8081 {
							want = 3
						}
						if got := countHTTPCompressors(h); got != want {
							t.Fatalf("port %d has %d compressors, want %d", port, got, want)
						}
						seen[port]++
					}
				}
			}
			assert.Equal(t, seen[8080] > 0, true)
			assert.Equal(t, seen[8081] > 0, true)
		})
	}
}

func TestInboundCompressionFilterOrder(t *testing.T) {
	for _, surface := range []string{"sidecar", "istio gateway", "gateway API", "waypoint"} {
		t.Run(surface, func(t *testing.T) {
			configs := []config.Config{{
				Meta: config.Meta{GroupVersionKind: gvk.InboundTrafficPolicy, Namespace: "foo", Name: "compression"},
				Spec: &api.InboundTrafficPolicy{Http: compressionSettings()},
			}}
			for _, phase := range []extensions.TrafficExtension_ExecutionPhase{
				extensions.TrafficExtension_AUTHN, extensions.TrafficExtension_AUTHZ,
				extensions.TrafficExtension_STATS, extensions.TrafficExtension_UNSPECIFIED,
			} {
				extension := &extensions.TrafficExtension{
					Phase: phase,
					FilterConfig: &extensions.TrafficExtension_Lua{Lua: &extensions.LuaConfig{
						InlineCode: "function envoy_on_response(h) end",
					}},
				}
				switch surface {
				case "gateway API":
					extension.TargetRefs = []*selectorpb.PolicyTargetReference{{Group: "gateway.networking.k8s.io", Kind: "Gateway", Name: "ingress"}}
				case "waypoint":
					extension.TargetRefs = []*selectorpb.PolicyTargetReference{{Kind: "Service", Name: "service-a"}}
				}
				configs = append(configs, config.Config{
					Meta: config.Meta{GroupVersionKind: gvk.TrafficExtension, Namespace: "foo", Name: "lua-" + strings.ToLower(phase.String())},
					Spec: extension,
				})
			}
			var h *hcm.HttpConnectionManager
			if surface == "waypoint" {
				lb, svc, cc := newWaypointAuthzTest(t, configs...)
				filters := lb.buildWaypointInboundHTTPFilters(svc, cc)
				h = &hcm.HttpConnectionManager{}
				assert.NoError(t, filters[0].GetTypedConfig().UnmarshalTo(h))
			} else {
				cg := NewConfigGenTest(t, TestOptions{Configs: configs})
				proxy := &model.Proxy{Type: model.SidecarProxy, ConfigNamespace: "foo"}
				class := networking.ListenerClassSidecarInbound
				if surface != "sidecar" {
					proxy.Type = model.Router
					class = networking.ListenerClassGateway
				}
				if surface == "gateway API" {
					proxy.Labels = map[string]string{"gateway.networking.k8s.io/gateway-name": "ingress"}
				}
				proxy = cg.SetupProxy(proxy)
				h = NewListenerBuilder(proxy, cg.PushContext()).buildHTTPConnectionManager(&httpListenerOpts{class: class, port: 80})
			}
			var order []string
			for _, filter := range h.HttpFilters {
				if strings.HasPrefix(filter.Name, model.TrafficExtensionResourceNamePrefix) ||
					strings.HasPrefix(filter.Name, "envoy.filters.http.compressor.") || filter.Name == wellknown.Router {
					order = append(order, filter.Name)
				}
			}
			assert.Equal(t, order, []string{
				model.TrafficExtensionResourceNamePrefix + "foo.lua-authn",
				model.TrafficExtensionResourceNamePrefix + "foo.lua-authz",
				"envoy.filters.http.compressor.zstd",
				"envoy.filters.http.compressor.gzip",
				"envoy.filters.http.compressor.brotli",
				model.TrafficExtensionResourceNamePrefix + "foo.lua-stats",
				model.TrafficExtensionResourceNamePrefix + "foo.lua-unspecified",
				wellknown.Router,
			})
			assert.Equal(t, h.HttpFilters[len(h.HttpFilters)-1].Name, wellknown.Router)
		})
	}
}
