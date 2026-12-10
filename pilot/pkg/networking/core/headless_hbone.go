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
// PILOT_ENABLE_HEADLESS_HBONE_SEND, the outbound cluster of such a service is built as a single-endpoint cluster
// pointing at the connect_originate internal listener, and every headless TCP filter chain records the dialed pod
// address in the envoy.filters.listener.original_dst.local_ip filter state. The original_dst listener filter on
// connect_originate restores that address, so the tunnel is CONNECT <podIP:port> to <podIP>:15008, the same as the
// EDS HBONE path.

import (
	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	listener "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	"google.golang.org/protobuf/types/known/structpb"

	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/networking/util"
	xdsfilters "istio.io/istio/pilot/pkg/xds/filters"
	"istio.io/istio/pkg/network"
	"istio.io/istio/pkg/util/protomarshal"
)

func headlessHBONESendEnabled(proxy *model.Proxy) bool {
	return features.EnableHeadlessHBONESend && features.EnableHBONESend &&
		proxy != nil && proxy.Type == model.SidecarProxy &&
		(proxy.Metadata == nil || !bool(proxy.Metadata.DisableHBONESend))
}

func isHeadlessKubernetesService(service *model.Service) bool {
	return model.IsHeadlessKubernetesService(service)
}

func (cb *ClusterBuilder) proxyNetwork() network.ID {
	if cb.proxyMetadata == nil {
		return ""
	}
	return cb.proxyMetadata.Network
}

// headlessHBONECacheKey reports the headless HBONE decision for the default cluster of service and port. It is part
// of the cluster cache key: the decision depends on the proxy network, which the key does not otherwise include for
// ORIGINAL_DST clusters.
func (cb *ClusterBuilder) headlessHBONECacheKey(service *model.Service, port *model.Port) bool {
	if !features.EnableHeadlessHBONESend || !cb.sidecarProxy() || !isHeadlessKubernetesService(service) ||
		port == nil || !port.Protocol.IsTCP() {
		return false
	}
	return cb.req.Push.HeadlessServiceNeedsHBONE(service, port, cb.proxyNetwork())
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
// is built as a headless HBONE cluster instead. policy is the DestinationRule traffic policy of the cluster.
func (cb *ClusterBuilder) useHeadlessHBONE(service *model.Service, port *model.Port, policy *networking.TrafficPolicy) bool {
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
	// Respect an explicit user choice of DISABLE, SIMPLE or MUTUAL, and PROXY protocol.
	if tls := policy.GetTls(); (tls != nil && tls.Mode != networking.ClientTLSSettings_ISTIO_MUTUAL) || policy.GetProxyProtocol() != nil {
		return false
	}
	return cb.req.Push.HeadlessServiceNeedsHBONE(service, port, cb.proxyNetwork())
}

// headlessHBONEEndpoints returns the only endpoint of a headless HBONE cluster: the connect_originate internal
// listener, which tunnels to the address that HeadlessHBONEOriginalDstFilter recorded.
func headlessHBONEEndpoints() []*endpoint.LocalityLbEndpoints {
	return util.BuildInternalEndpoint(ConnectOriginate, nil)
}

// applyHeadlessHBONETransport sends the cluster's traffic to connect_originate in plaintext. connect_originate adds
// the HBONE tunnel and mTLS. As on other HBONE clusters, metadata exchange is disabled.
func applyHeadlessHBONETransport(c *cluster.Cluster) {
	c.TransportSocket = hboneTransportSocket(xdsfilters.RawBufferTransportSocket).TransportSocket
	im := getOrCreateIstioMetadata(c)
	im.Fields["disable_mx"] = &structpb.Value{Kind: &structpb.Value_BoolValue{BoolValue: true}}
}
