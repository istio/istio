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

// See https://github.com/istio/istio/issues/54921.
//
// Sidecars reach headless services through ORIGINAL_DST clusters, which can only send plaintext or legacy Istio
// mTLS. When a headless service has ambient pods, that traffic is rejected under STRICT. With
// PILOT_ENABLE_HEADLESS_HBONE_SEND and the networking.istio.io/headless-transport: hbone annotation on the
// Service, the outbound cluster is built as a single-endpoint cluster
// pointing at the connect_originate internal listener, and every headless TCP filter chain records the dialed pod
// address in the envoy.filters.listener.original_dst.local_ip filter state. The original_dst listener filter on
// connect_originate restores that address, so the tunnel is CONNECT <podIP:port> to <podIP>:15008, the same as the
// EDS HBONE path.

import (
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	listener "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	proxyprotocol "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/proxy_protocol/v3"
	"google.golang.org/protobuf/types/known/structpb"

	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/networking/util"
	"istio.io/istio/pilot/pkg/util/protoconv"
	xdsfilters "istio.io/istio/pilot/pkg/xds/filters"
	"istio.io/istio/pkg/log"
	"istio.io/istio/pkg/util/protomarshal"
	"istio.io/istio/pkg/wellknown"
)

func headlessHBONESendEnabled(proxy *model.Proxy) bool {
	return features.EnableHeadlessHBONESend && features.EnableHBONESend &&
		proxy != nil && proxy.Type == model.SidecarProxy &&
		(proxy.Metadata == nil || !bool(proxy.Metadata.DisableHBONESend))
}

func isHeadlessKubernetesService(service *model.Service) bool {
	return model.IsHeadlessKubernetesService(service)
}

// maybeAddHeadlessHBONEFilterState prepends HeadlessHBONEOriginalDstFilter to the TCP filter chains built for a
// headless Kubernetes service. It is added whether or not the cluster currently sends HBONE, so that CDS alone
// decides the transport and CDS/LDS ordering can never leave the tunnel without a destination. Nothing reads the
// filter state on chains whose cluster is ORIGINAL_DST.
func maybeAddHeadlessHBONEFilterState(opts outboundListenerOpts, chains []*filterChainOpts) {
	if !headlessHBONESendEnabled(opts.proxy) || !isHeadlessKubernetesService(opts.service) {
		return
	}
	for _, c := range chains {
		// Clone, as EnvoyFilter NETWORK_FILTER patches may modify filters in place.
		f := protomarshal.Clone(xdsfilters.HeadlessHBONEOriginalDstFilter)
		c.networkFilters = append([]*listener.Filter{f}, c.networkFilters...)
	}
}

// useHeadlessHBONE reports whether an outbound cluster of service and port, which would otherwise be ORIGINAL_DST,
// is built as a headless HBONE cluster instead. The Service must have the HeadlessTransportAnnotation. The
// DestinationRule does not change the decision: its TLS and PROXY protocol settings apply inside the tunnel. The
// result depends on DisableHBONESend in the proxy metadata, so it is part of the cluster cache key.
func (cb *ClusterBuilder) useHeadlessHBONE(service *model.Service, port *model.Port) bool {
	if !features.EnableHeadlessHBONESend || !features.EnableHBONESend || !cb.sidecarProxy() {
		return false
	}
	if cb.proxyMetadata != nil && bool(cb.proxyMetadata.DisableHBONESend) {
		return false
	}
	// Only TCP ports carry HeadlessHBONEOriginalDstFilter. HTTP and auto-detected ports are not handled.
	if !isHeadlessKubernetesService(service) || port == nil || !port.Protocol.IsTCP() {
		return false
	}
	return service.Attributes.HeadlessHBONE
}

// headlessHBONEEndpoints returns the only endpoint of a headless HBONE cluster: the connect_originate internal
// listener, which tunnels to the address that HeadlessHBONEOriginalDstFilter recorded.
func headlessHBONEEndpoints() []*endpoint.LocalityLbEndpoints {
	return util.BuildInternalEndpoint(ConnectOriginate, nil)
}

// applyHeadlessHBONETransport sends the cluster's traffic to connect_originate, which adds the HBONE tunnel and
// mTLS. As on the EDS HBONE path, ISTIO_MUTUAL is replaced by HBONE, and SIMPLE or MUTUAL TLS and PROXY protocol
// from the DestinationRule are sent inside the tunnel. With DISABLE, ISTIO_MUTUAL or no TLS setting, the tunnel
// carries plaintext. When the proxy uses HBONE CONNECT wait, the cluster uses the CONNECT wait adapter and pool,
// and the adapter starts the inner TLS or PROXY protocol after the CONNECT is accepted. As on other HBONE clusters,
// metadata exchange is disabled.
func (cb *ClusterBuilder) applyHeadlessHBONETransport(
	opts *buildClusterOpts,
	tls *networking.ClientTLSSettings,
	proxyProtocol *networking.TrafficPolicy_ProxyProtocol,
) {
	c := opts.mutable.cluster
	var inner *core.TransportSocket
	if mode := tls.GetMode(); mode == networking.ClientTLSSettings_SIMPLE || mode == networking.ClientTLSSettings_MUTUAL {
		// For SIMPLE and MUTUAL, buildUpstreamTLSSettings only replaces MUTUAL certificates with the proxy
		// metadata certificates, if there are any. SNI, auto mTLS and the service mTLS mode do not apply.
		settings, _ := cb.buildUpstreamTLSSettings(tls, opts.serviceAccounts, opts.istioMtlsSni, false,
			opts.meshExternal, opts.serviceMTLSMode)
		tlsContext, err := cb.buildUpstreamClusterTLSContext(opts, settings)
		if err != nil {
			log.Errorf("failed to build Upstream TLSContext: %s", err.Error())
		} else if tlsContext != nil {
			inner = &core.TransportSocket{
				Name:       wellknown.TransportSocketTLS,
				ConfigType: &core.TransportSocket_TypedConfig{TypedConfig: protoconv.MessageToAny(tlsContext)},
			}
		}
	}
	if proxyProtocol != nil {
		wrapped := inner
		if wrapped == nil {
			wrapped = util.RawBufferTransport()
		}
		inner = &core.TransportSocket{
			Name: wellknown.TransportSocketPROXY,
			ConfigType: &core.TransportSocket_TypedConfig{TypedConfig: protoconv.MessageToAny(&proxyprotocol.ProxyProtocolUpstreamTransport{
				Config:          &core.ProxyProtocolConfig{Version: core.ProxyProtocolConfig_Version(proxyProtocol.Version)},
				TransportSocket: wrapped,
			})},
		}
	}
	if inner != nil {
		cb.maybeDisableBaggageDiscovery(c)
	}
	switch {
	case cb.hboneConnectWait && inner == nil:
		c.TransportSocket = util.FullMetadataPassthroughHBONEOriginationAdapterTransportSocket()
		applyHBONEConnectWaitPool(c)
	case cb.hboneConnectWait:
		ts, err := util.FullMetadataPassthroughHBONEOriginationAdapterTransportSocketWithInner(inner)
		if err != nil {
			log.Errorf("failed to build the HBONE CONNECT wait adapter: %v", err)
			c.TransportSocket = util.FullMetadataPassthroughInternalUpstreamTransportSocket(inner)
			break
		}
		c.TransportSocket = ts
		applyHBONEConnectWaitPool(c)
	case inner != nil:
		c.TransportSocket = util.FullMetadataPassthroughInternalUpstreamTransportSocket(inner)
	default:
		c.TransportSocket = util.FullMetadataPassthroughInternalUpstreamTransportSocket(xdsfilters.RawBufferTransportSocket)
	}
	im := getOrCreateIstioMetadata(c)
	im.Fields["disable_mx"] = &structpb.Value{Kind: &structpb.Value_BoolValue{BoolValue: true}}
}
