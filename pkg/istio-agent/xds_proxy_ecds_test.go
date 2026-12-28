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

package istioagent

import (
	"testing"

	udpa "github.com/cncf/xds/go/udpa/type/v1"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	httpdynamic "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/dynamic_modules/v3"
	httpwasm "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/wasm/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/types/known/anypb"

	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/util/protoconv"
	"istio.io/istio/pkg/channels"
	"istio.io/istio/pkg/model"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/protomarshal"
)

// ecdsDownstream captures the response sent by the proxy's upstream response handler.
type ecdsDownstream[Req, Resp any] struct {
	grpc.BidiStreamingServer[Req, Resp]
	sent chan *Resp
}

func (d *ecdsDownstream[Req, Resp]) Send(resp *Resp) error {
	d.sent <- resp
	return nil
}

func TestECDSDynamicModuleWithWasmConversionDisabled(t *testing.T) {
	test.SetForTest(t, &features.WasmRemoteLoadConversion, false)
	wasm := &httpwasm.Wasm{}
	assert.NoError(t, prototext.Unmarshal([]byte(`config: {vm_config: {code: {remote: {http_uri: {uri: "https://example.org/plugin.wasm"}}}}}`), wasm))
	wasmStruct, err := protomarshal.MessageToStructSlow(wasm)
	assert.NoError(t, err)
	direct := protoconv.MessageToAny(&core.TypedExtensionConfig{Name: "wasm", TypedConfig: protoconv.MessageToAny(wasm)})
	wrapped := protoconv.MessageToAny(&core.TypedExtensionConfig{Name: "wrapped", TypedConfig: protoconv.MessageToAny(&udpa.TypedStruct{
		TypeUrl: model.WasmNetworkFilterType, Value: wasmStruct,
	})})

	for _, transport := range []string{"sotw", "delta"} {
		t.Run(transport, func(t *testing.T) {
			proxy := &XdsProxy{extensionCache: &fakeAckCache{}, enableDynamicModules: true}
			con := &ProxyConnection{
				stopChan:          make(chan struct{}),
				requestsChan:      channels.NewUnbounded[*discovery.DiscoveryRequest](),
				deltaRequestsChan: channels.NewUnbounded[*discovery.DeltaDiscoveryRequest](),
			}
			t.Cleanup(func() { close(con.stopChan) })
			native := remoteModuleWithPullSecret(t, "native", "registry-password")
			var resources []*anypb.Any
			switch transport {
			case "sotw":
				stream := &ecdsDownstream[discovery.DiscoveryRequest, discovery.DiscoveryResponse]{sent: make(chan *discovery.DiscoveryResponse, 1)}
				con.downstream = stream
				con.responsesChan = make(chan *discovery.DiscoveryResponse, 1)
				con.responsesChan <- &discovery.DiscoveryResponse{
					TypeUrl: model.ExtensionConfigurationType, Resources: []*anypb.Any{direct, wrapped, native},
				}
				go proxy.handleUpstreamResponse(con)
				resources = assert.ChannelHasItem(t, stream.sent).Resources
			case "delta":
				stream := &ecdsDownstream[discovery.DeltaDiscoveryRequest, discovery.DeltaDiscoveryResponse]{sent: make(chan *discovery.DeltaDiscoveryResponse, 1)}
				con.downstreamDeltas = stream
				con.deltaResponsesChan = make(chan *discovery.DeltaDiscoveryResponse, 1)
				con.deltaResponsesChan <- &discovery.DeltaDiscoveryResponse{
					TypeUrl: model.ExtensionConfigurationType, Resources: []*discovery.Resource{
						{Name: "wasm", Resource: direct}, {Name: "wrapped", Resource: wrapped}, {Name: "native", Resource: native},
					},
				}
				go proxy.handleUpstreamDeltaResponse(con)
				resources = slices.Map(assert.ChannelHasItem(t, stream.sent).Resources, (*discovery.Resource).GetResource)
			}
			assert.Equal(t, len(resources), 3)
			assert.Equal(t, resources[0], direct)
			assert.Equal(t, resources[1], wrapped)
			ec := &core.TypedExtensionConfig{}
			assert.NoError(t, resources[2].UnmarshalTo(ec))
			filter := &httpdynamic.DynamicModuleFilter{}
			assert.NoError(t, ec.TypedConfig.UnmarshalTo(filter))
			assert.Equal(t, filter.GetDynamicModuleConfig().GetModule().GetLocal().GetFilename(), "test")
			assert.Equal(t, filter.FilterConfig, (*anypb.Any)(nil))
		})
	}
}
