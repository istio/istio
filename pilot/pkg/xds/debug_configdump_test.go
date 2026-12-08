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
	"strings"
	"testing"
	"time"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	httpwasm "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/wasm/v3"
	networkwasm "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/wasm/v3"
	wasmextensions "github.com/envoyproxy/go-control-plane/envoy/extensions/wasm/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"google.golang.org/protobuf/proto"
	anypb "google.golang.org/protobuf/types/known/anypb"

	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/util/protoconv"
	v3 "istio.io/istio/pilot/pkg/xds/v3"
	"istio.io/istio/pkg/util/protomarshal"
	"istio.io/istio/pkg/util/sets"
)

// wasmPullCredential is the resolved content of a kubernetes.io/dockerconfigjson Secret, as istiod
// places it into an ECDS resource so that istio-agent can pull the Wasm module. wasmPullAuth is the
// registry credential inside it, and is what the dumped output is searched for: it is the only part
// that survives JSON string escaping byte for byte.
const (
	wasmPullAuth       = "c2VjcmV0LXVzZXI6c2VjcmV0LXBhc3N3b3Jk"
	wasmPullCredential = `{"auths":{"example.com":{"auth":"` + wasmPullAuth + `"}}}`
)

type fakeEcdsGenerator struct {
	resources model.Resources
}

func (f fakeEcdsGenerator) Generate(*model.Proxy, *model.WatchedResource, *model.PushRequest) (model.Resources, model.XdsLogDetails, error) {
	return f.resources, model.DefaultXdsLogDetails, nil
}

func wasmPluginConfigWithPullSecret(name string) *wasmextensions.PluginConfig {
	return &wasmextensions.PluginConfig{
		Name: name,
		Vm: &wasmextensions.PluginConfig_VmConfig{
			VmConfig: &wasmextensions.VmConfig{
				Runtime: "envoy.wasm.runtime.v8",
				EnvironmentVariables: &wasmextensions.EnvironmentVariables{
					KeyValues: map[string]string{
						model.WasmSecretEnv:          wasmPullCredential,
						model.WasmResourceVersionEnv: "1",
					},
				},
			},
		},
	}
}

func ecdsResource(name string, filter proto.Message) *discovery.Resource {
	return &discovery.Resource{
		Name: name,
		Resource: protoconv.MessageToAny(&core.TypedExtensionConfig{
			Name:        name,
			TypedConfig: protoconv.MessageToAny(filter),
		}),
	}
}

// TestConfigDumpRedactsWasmPullSecret asserts that the image pull secret istiod resolves into an
// ECDS resource is never served back out of the debug interface, for every Wasm filter type.
// /debug/config_dump is reachable by any authenticated proxy, including proxies outside the control
// plane namespace, so a plaintext registry credential in its output is a disclosure to callers that
// have no permission to read the Secret itself.
func TestConfigDumpRedactsWasmPullSecret(t *testing.T) {
	cases := []struct {
		name string
		// filter is the ECDS payload istiod generated, and pluginConfig reads the Wasm plugin
		// config back out of the dumped resource so the redaction is asserted on the message
		// rather than on its JSON, which escapes the angle brackets of the placeholder.
		filter       proto.Message
		pluginConfig func(*anypb.Any) (*wasmextensions.PluginConfig, error)
	}{
		{
			name:   "http wasm filter",
			filter: &httpwasm.Wasm{Config: wasmPluginConfigWithPullSecret("default.http-extension")},
			pluginConfig: func(res *anypb.Any) (*wasmextensions.PluginConfig, error) {
				w := &httpwasm.Wasm{}
				err := res.UnmarshalTo(w)
				return w.GetConfig(), err
			},
		},
		{
			name:   "network wasm filter",
			filter: &networkwasm.Wasm{Config: wasmPluginConfigWithPullSecret("default.network-extension")},
			pluginConfig: func(res *anypb.Any) (*wasmextensions.PluginConfig, error) {
				w := &networkwasm.Wasm{}
				err := res.UnmarshalTo(w)
				return w.GetConfig(), err
			},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			s := &DiscoveryServer{}
			con := newConnection("", &fakeStream{})
			con.SetID("proxy")
			con.proxy = &model.Proxy{
				Metadata: &model.NodeMetadata{},
				WatchedResources: map[string]*model.WatchedResource{
					v3.ExtensionConfigurationType: {
						TypeUrl:       v3.ExtensionConfigurationType,
						ResourceNames: sets.New("default.extension"),
					},
				},
				XdsResourceGenerator: fakeEcdsGenerator{
					resources: model.Resources{ecdsResource("default.extension", tt.filter)},
				},
			}

			dumps := s.getConfigDumpByResourceType(con, &model.PushRequest{Start: time.Now(), Forced: true},
				[]string{v3.ExtensionConfigurationType})
			got := dumps[v3.ExtensionConfigurationType]
			if len(got) != 1 {
				t.Fatalf("got %d extension config resources, want 1", len(got))
			}

			dumped, err := protomarshal.ToJSON(got[0].GetResource())
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(dumped, wasmPullAuth) {
				t.Errorf("config dump leaked the Wasm image pull secret: %v", dumped)
			}

			cfg, err := tt.pluginConfig(got[0].GetResource())
			if err != nil {
				t.Fatalf("dumped resource is not a %T: %v", tt.filter, err)
			}
			if v := cfg.GetVmConfig().GetEnvironmentVariables().GetKeyValues()[model.WasmSecretEnv]; v != "<Redacted>" {
				t.Errorf("config dump did not redact the Wasm image pull secret, got %q", v)
			}
		})
	}
}
