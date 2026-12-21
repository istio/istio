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
	"testing"

	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/sets"
)

func TestCdsNeedsPushGateway(t *testing.T) {
	gwKey := model.ConfigKey{Kind: kind.Gateway, Name: "ingress", Namespace: "istio-system"}
	seKey := model.ConfigKey{Kind: kind.ServiceEntry, Name: "app.default.svc.cluster.local", Namespace: "default"}
	secretKey := model.ConfigKey{Kind: kind.Secret, Name: "tls-cert", Namespace: "istio-system"}

	tests := []struct {
		name        string
		wildcardTLS bool
		merged      *model.MergedGateway
		prev        *model.PrevMergedGateway
		updates     sets.Set[model.ConfigKey]
		wantPush    bool
		wantConfigs sets.Set[model.ConfigKey]
	}{
		{
			name: "unchanged gateway skips CDS",
			merged: &model.MergedGateway{
				GatewayNames: []string{"istio-system/ingress"},
			},
			prev: &model.PrevMergedGateway{
				GatewayNames: []string{"istio-system/ingress"},
			},
			updates:     sets.New(gwKey),
			wantPush:    false,
			wantConfigs: sets.New[model.ConfigKey](),
		},
		{
			name: "unchanged gateway coalesced with ServiceEntry strips Gateway for delta CDS",
			merged: &model.MergedGateway{
				GatewayNames: []string{"istio-system/ingress"},
			},
			prev: &model.PrevMergedGateway{
				GatewayNames: []string{"istio-system/ingress"},
			},
			updates:     sets.New(gwKey, seKey),
			wantPush:    true,
			wantConfigs: sets.New(seKey),
		},
		{
			name: "backend client credential changed with ServiceEntry retains Gateway key for full rebuild",
			merged: &model.MergedGateway{
				GatewayNames:            []string{"istio-system/ingress"},
				BackendClientCredential: "kubernetes-gateway://istio-system/client-b",
			},
			prev: &model.PrevMergedGateway{
				GatewayNames:            []string{"istio-system/ingress"},
				BackendClientCredential: "kubernetes-gateway://istio-system/client-a",
			},
			updates:     sets.New(gwKey, seKey),
			wantPush:    true,
			wantConfigs: sets.New(gwKey, seKey),
		},
		{
			name: "gateway names changed pushes CDS and retains Gateway key",
			merged: &model.MergedGateway{
				GatewayNames: []string{"istio-system/ingress", "istio-system/ingress-2"},
			},
			prev: &model.PrevMergedGateway{
				GatewayNames: []string{"istio-system/ingress"},
			},
			updates:     sets.New(gwKey, secretKey),
			wantPush:    true,
			wantConfigs: sets.New(gwKey),
		},
		{
			name: "auto passthrough mode changed pushes CDS",
			merged: &model.MergedGateway{
				GatewayNames:                    []string{"istio-system/ingress"},
				ContainsAutoPassthroughGateways: true,
			},
			prev: &model.PrevMergedGateway{
				GatewayNames:                    []string{"istio-system/ingress"},
				ContainsAutoPassthroughGateways: false,
			},
			updates:     sets.New(gwKey),
			wantPush:    true,
			wantConfigs: sets.New(gwKey),
		},
		{
			name: "auto passthrough SNI hosts changed pushes CDS",
			merged: &model.MergedGateway{
				GatewayNames:                    []string{"istio-system/ingress"},
				ContainsAutoPassthroughGateways: true,
				AutoPassthroughSNIHosts:         sets.New("*.global"),
			},
			prev: &model.PrevMergedGateway{
				GatewayNames:                    []string{"istio-system/ingress"},
				ContainsAutoPassthroughGateways: true,
				AutoPassthroughSNIHosts:         sets.New("*.local"),
			},
			updates:     sets.New(gwKey),
			wantPush:    true,
			wantConfigs: sets.New(gwKey),
		},
		{
			name:        "istio mutual TLS server changed pushes CDS when wildcard TLS enabled",
			wildcardTLS: true,
			merged: &model.MergedGateway{
				GatewayNames:                        []string{"istio-system/ingress"},
				ContainsIstioMutualTLSGatewayServer: true,
			},
			prev: &model.PrevMergedGateway{
				GatewayNames:                        []string{"istio-system/ingress"},
				ContainsIstioMutualTLSGatewayServer: false,
			},
			updates:     sets.New(gwKey),
			wantPush:    true,
			wantConfigs: sets.New(gwKey),
		},
		{
			name:        "istio mutual TLS server changed with ServiceEntry retains Gateway key for full rebuild",
			wildcardTLS: true,
			merged: &model.MergedGateway{
				GatewayNames:                        []string{"istio-system/ingress"},
				ContainsIstioMutualTLSGatewayServer: true,
			},
			prev: &model.PrevMergedGateway{
				GatewayNames:                        []string{"istio-system/ingress"},
				ContainsIstioMutualTLSGatewayServer: false,
			},
			updates:     sets.New(gwKey, seKey),
			wantPush:    true,
			wantConfigs: sets.New(gwKey, seKey),
		},
		{
			name:        "istio mutual TLS server changed skips CDS when wildcard TLS disabled",
			wildcardTLS: false,
			merged: &model.MergedGateway{
				GatewayNames:                        []string{"istio-system/ingress"},
				ContainsIstioMutualTLSGatewayServer: true,
			},
			prev: &model.PrevMergedGateway{
				GatewayNames:                        []string{"istio-system/ingress"},
				ContainsIstioMutualTLSGatewayServer: false,
			},
			updates:     sets.New(gwKey),
			wantPush:    false,
			wantConfigs: sets.New[model.ConfigKey](),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			test.SetForTest(t, &features.EnableWildcardHostServiceEntriesForTLS, tt.wildcardTLS)
			proxy := &model.Proxy{
				Type:              model.Router,
				Metadata:          &model.NodeMetadata{},
				MergedGateway:     tt.merged,
				PrevMergedGateway: tt.prev,
			}
			req := &model.PushRequest{
				ConfigsUpdated: tt.updates,
				Reason:         model.NewReasonStats(model.ConfigUpdate),
				Push:           &model.PushContext{},
			}
			gotReq, gotPush := cdsNeedsPush(req, proxy)
			assert.Equal(t, gotPush, tt.wantPush)
			assert.Equal(t, gotReq.ConfigsUpdated, tt.wantConfigs)
		})
	}
}
