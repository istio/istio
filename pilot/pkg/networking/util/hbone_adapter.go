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

package util

import (
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	internalupstream "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/internal_upstream/v3"

	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/util/protoconv"
	"istio.io/istio/pkg/util/protomarshal"
)

const (
	HBONEConnectWaitPool                   = "envoy.upstreams.istio_hbone"
	HBONEConnectWaitPoolTypeURL            = "type.googleapis.com/envoy.extensions.filters.network.istio_hbone.v3alpha.ConnectionPoolConfig"
	HBONEOriginationAdapterTransport       = "envoy.transport_sockets.istio_hbone"
	HBONEConnectWaitTransportSocketTypeURL = "type.googleapis.com/envoy.extensions.filters.network.istio_hbone.v3alpha.UpstreamConfig"
)

// HBONEConnectWaitEnabled opts a proxy into the complete HBONE CONNECT wait configuration.
// Supports single HBONE on sidecars, waypoints, and ingress gateways, and double HBONE
// on proxies with native double-HBONE resources.
func HBONEConnectWaitEnabled(proxy *model.Proxy) bool {
	if proxy == nil || proxy.Metadata == nil || !bool(proxy.Metadata.EnableHBONEConnectWait) ||
		bool(proxy.Metadata.DisableHBONESend) || proxy.IsProxylessGrpc() || proxy.IsAmbientEastWestGateway() {
		return false
	}
	// Enabling the transport also affects remote EDS entries. Require the nested
	// listeners and clusters before opting a multi-network proxy into the adapter.
	if features.EnableAmbientMultiNetwork && !model.ShouldCreateDoubleHBONEResources(proxy) {
		return false
	}
	return proxy.IsWaypointProxy() ||
		((proxy.Type == model.SidecarProxy || proxy.Type == model.Router) && features.EnableHBONESend)
}

// HBONEOriginationAdapterTransportSocket carries the same host/cluster metadata as the
// internal upstream transport. The adapter itself supplies its raw buffer transport.
func HBONEOriginationAdapterTransportSocket(metadata []*internalupstream.InternalUpstreamTransport_MetadataValueSource) *core.TransportSocket {
	return &core.TransportSocket{
		Name: HBONEOriginationAdapterTransport,
		ConfigType: &core.TransportSocket_TypedConfig{TypedConfig: protoconv.TypedStructWithFields(
			HBONEConnectWaitTransportSocketTypeURL, map[string]any{"passthrough_metadata": adapterPassthroughMetadata(metadata)},
		)},
	}
}

// FullMetadataPassthroughHBONEOriginationAdapterTransportSocketWithInner is
// FullMetadataPassthroughHBONEOriginationAdapterTransportSocket with an inner transport socket, such as TLS or PROXY
// protocol, in place of raw buffer. The adapter starts the inner transport only after the CONNECT is accepted.
func FullMetadataPassthroughHBONEOriginationAdapterTransportSocketWithInner(inner *core.TransportSocket) (*core.TransportSocket, error) {
	wrapped, err := protomarshal.ToJSONMap(inner)
	if err != nil {
		return nil, err
	}
	return &core.TransportSocket{
		Name: HBONEOriginationAdapterTransport,
		ConfigType: &core.TransportSocket_TypedConfig{TypedConfig: protoconv.TypedStructWithFields(
			HBONEConnectWaitTransportSocketTypeURL, map[string]any{
				"passthrough_metadata": adapterPassthroughMetadata(fullPassthroughMetadata()),
				"transport_socket":     wrapped,
			},
		)},
	}, nil
}

func adapterPassthroughMetadata(metadata []*internalupstream.InternalUpstreamTransport_MetadataValueSource) []any {
	passthrough := make([]any, 0, len(metadata))
	for _, source := range metadata {
		kind := "host"
		if source.GetKind().GetCluster() != nil {
			kind = "cluster"
		}
		passthrough = append(passthrough, map[string]any{
			"name": source.Name,
			"kind": map[string]any{kind: map[string]any{}},
		})
	}
	return passthrough
}
