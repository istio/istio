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

package xds_test

import (
	"strings"
	"testing"

	listener "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	hcm "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"

	api "istio.io/api/networking/v1alpha1"
	selectorpb "istio.io/api/type/v1beta1"
	"istio.io/istio/pilot/pkg/model"
	v3 "istio.io/istio/pilot/pkg/xds/v3"
	"istio.io/istio/pilot/test/xds"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/wellknown"
)

// Exercise the actual config-store -> derived controller -> push -> ADS path.
// Raw InboundTrafficPolicy events are deliberately not wired to the fake server.
func TestInboundTrafficPolicyDerivedLDSPush(t *testing.T) {
	server := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{ConfigString: `
apiVersion: networking.istio.io/v1
kind: Sidecar
metadata:
  name: app
  namespace: foo
spec:
  ingress:
  - port: {number: 8080, name: http, protocol: HTTP}
    defaultEndpoint: 127.0.0.1:8080
`})
	ads := server.ConnectADS().WithType(v3.ListenerType).
		WithID("sidecar~1.1.1.1~app.foo~foo.svc.cluster.local").
		WithMetadata(model.NodeMetadata{Namespace: "foo"})
	check := func(response *discovery.DiscoveryResponse, want string) {
		t.Helper()
		found := false
		for _, resource := range response.Resources {
			l := &listener.Listener{}
			assert.NoError(t, resource.UnmarshalTo(l))
			for _, chain := range l.FilterChains {
				for _, filter := range chain.Filters {
					if filter.Name != wellknown.HTTPConnectionManager {
						continue
					}
					http := &hcm.HttpConnectionManager{}
					assert.NoError(t, filter.GetTypedConfig().UnmarshalTo(http))
					for _, f := range http.HttpFilters {
						if !strings.HasPrefix(f.Name, "envoy.filters.http.compressor.") {
							continue
						}
						assert.Equal(t, f.Name, "envoy.filters.http.compressor."+want)
						found = true
					}
				}
			}
		}
		assert.Equal(t, found, want != "")
	}
	receive := func(want string) {
		t.Helper()
		response := ads.ExpectResponse(t)
		check(response, want)
		ads.Request(t, &discovery.DiscoveryRequest{VersionInfo: response.VersionInfo, ResponseNonce: response.Nonce})
	}
	check(ads.RequestResponseAck(t, nil), "")
	cfg := config.Config{
		Meta: config.Meta{GroupVersionKind: gvk.InboundTrafficPolicy, Namespace: "foo", Name: "compression"},
		Spec: &api.InboundTrafficPolicy{Http: &api.HTTPSettings{Compression: &api.CompressionSettings{Response: &api.CompressionSettings_Response{
			Compressors: []*api.Compressor{{CompressorConfig: &api.Compressor_Gzip{Gzip: &api.GzipCompressor{}}}},
		}}}},
	}
	fallback := cfg.DeepCopy()
	fallback.Name = "mesh-compression"
	fallback.Namespace = server.Env().Mesh().GetRootNamespace()
	fallback.Spec.(*api.InboundTrafficPolicy).Http.Compression.Response.Compressors = []*api.Compressor{
		{CompressorConfig: &api.Compressor_Brotli{Brotli: &api.BrotliCompressor{}}},
	}
	_, err := server.Store().Create(fallback)
	assert.NoError(t, err)
	receive("brotli")

	_, err = server.Store().Create(cfg)
	assert.NoError(t, err)
	receive("gzip")
	cfg = cfg.DeepCopy()
	cfg.Spec.(*api.InboundTrafficPolicy).Http.Compression.Response.Compressors = []*api.Compressor{
		{CompressorConfig: &api.Compressor_Zstd{Zstd: &api.ZstdCompressor{}}},
	}
	_, err = server.Store().Update(cfg)
	assert.NoError(t, err)
	receive("zstd")
	// Updating the winner to stop matching must promote the mesh default.
	cfg = cfg.DeepCopy()
	cfg.Spec.(*api.InboundTrafficPolicy).Selector = &selectorpb.WorkloadSelector{MatchLabels: map[string]string{"app": "different"}}
	_, err = server.Store().Update(cfg)
	assert.NoError(t, err)
	receive("brotli")
	cfg = cfg.DeepCopy()
	cfg.Spec.(*api.InboundTrafficPolicy).Selector = nil
	_, err = server.Store().Update(cfg)
	assert.NoError(t, err)
	receive("zstd")
	// Deleting the winner must also promote the mesh default.
	assert.NoError(t, server.Store().Delete(gvk.InboundTrafficPolicy, cfg.Name, cfg.Namespace, nil))
	receive("brotli")
	assert.NoError(t, server.Store().Delete(gvk.InboundTrafficPolicy, fallback.Name, fallback.Namespace, nil))
	receive("")
}
