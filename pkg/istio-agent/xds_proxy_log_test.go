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
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	dynamic "github.com/envoyproxy/go-control-plane/envoy/extensions/dynamic_modules/v3"
	httpdynamic "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/dynamic_modules/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/anypb"

	"istio.io/istio/pilot/pkg/util/protoconv"
	"istio.io/istio/pkg/channels"
	"istio.io/istio/pkg/log"
	"istio.io/istio/pkg/model"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/trafficextension"
)

type partialFetchCache struct{}

func (partialFetchCache) Get(_ string, opts trafficextension.GetOptions) (string, error) {
	if opts.ResourceName == "failed" {
		return "", errors.New("registry unavailable")
	}
	return "/cache/module.so", nil
}

func (partialFetchCache) Cleanup() {}

func remoteModuleWithPullSecret(t *testing.T, name, secret string) *anypb.Any {
	t.Helper()
	envelope, err := (&model.DynamicModuleConfigEnvelope{PullSecret: []byte(secret), PullSecretRequired: true}).ToAny()
	assert.NoError(t, err)
	filter := &httpdynamic.DynamicModuleFilter{
		DynamicModuleConfig: &dynamic.DynamicModuleConfig{Module: &core.AsyncDataSource{
			Specifier: &core.AsyncDataSource_Remote{Remote: &core.RemoteDataSource{
				HttpUri: &core.HttpUri{Uri: "oci://registry/" + name},
			}},
		}},
		FilterConfig: envelope,
	}
	return protoconv.MessageToAny(&core.TypedExtensionConfig{Name: name, TypedConfig: protoconv.MessageToAny(filter)})
}

func TestECDSResourceNames(t *testing.T) {
	resources := []*anypb.Any{
		protoconv.MessageToAny(&core.TypedExtensionConfig{Name: "ns.native"}),
		protoconv.MessageToAny(&core.DataSource{}),
	}
	assert.Equal(t, ecdsResourceNames(resources), []string{"ns.native", "<type.googleapis.com/envoy.config.core.v3.DataSource>"})
}

func TestECDSNACKLogsOmitPullSecrets(t *testing.T) {
	const failedSecret, siblingSecret = "failed-pull-credential", "sibling-pull-credential"
	for _, transport := range []string{"sotw", "delta"} {
		t.Run(transport, func(t *testing.T) {
			logPath := filepath.Join(t.TempDir(), "agent.log")
			options := log.DefaultOptions()
			options.OutputPaths = []string{logPath}
			options.SetDefaultOutputLevel(proxyLog.Name(), log.DebugLevel)
			previousLevel := proxyLog.GetOutputLevel()
			assert.NoError(t, log.Configure(options))
			t.Cleanup(func() {
				assert.NoError(t, log.Configure(log.DefaultOptions()))
				proxyLog.SetOutputLevel(previousLevel)
			})

			proxy := &XdsProxy{extensionCache: partialFetchCache{}, enableDynamicModules: true}
			failed := remoteModuleWithPullSecret(t, "failed", failedSecret)
			sibling := remoteModuleWithPullSecret(t, "sibling", siblingSecret)
			const nonce = "update-1"
			switch transport {
			case "sotw":
				con := &ProxyConnection{requestsChan: channels.NewUnbounded[*discovery.DiscoveryRequest]()}
				resp := &discovery.DiscoveryResponse{
					TypeUrl: model.ExtensionConfigurationType, Nonce: nonce, Resources: []*anypb.Any{failed, sibling},
				}
				proxy.rewriteAndForward(con, resp, func(*discovery.DiscoveryResponse) { t.Fatal("forwarded rejected response") })
				nack := assert.ChannelHasItem(t, con.requestsChan.Get())
				assert.Equal(t, nack.ResponseNonce, nonce)
				assert.Equal(t, nack.GetErrorDetail().GetCode(), int32(codes.Internal))
			case "delta":
				con := &ProxyConnection{deltaRequestsChan: channels.NewUnbounded[*discovery.DeltaDiscoveryRequest]()}
				resp := &discovery.DeltaDiscoveryResponse{
					TypeUrl: model.ExtensionConfigurationType, Nonce: nonce,
					Resources: []*discovery.Resource{{Name: "failed", Resource: failed}, {Name: "sibling", Resource: sibling}},
				}
				proxy.deltaRewriteAndForward(con, resp, func(*discovery.DeltaDiscoveryResponse) { t.Fatal("forwarded rejected response") })
				nack := assert.ChannelHasItem(t, con.deltaRequestsChan.Get())
				assert.Equal(t, nack.ResponseNonce, nonce)
				assert.Equal(t, nack.GetErrorDetail().GetCode(), int32(codes.Internal))
			}

			output, err := os.ReadFile(logPath)
			assert.NoError(t, err)
			logs := string(output)
			if !strings.Contains(logs, "sending NACK for ECDS") || !strings.Contains(logs, "registry unavailable") {
				t.Fatal("missing NACK or failed fetch in captured debug logs")
			}
			for _, secret := range []string{failedSecret, siblingSecret} {
				if strings.Contains(logs, secret) || strings.Contains(logs, base64.StdEncoding.EncodeToString([]byte(secret))) {
					t.Fatal("pull credential appeared in agent logs")
				}
			}
		})
	}
}
