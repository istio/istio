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
	"time"

	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	proxyprotocol "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/proxy_protocol/v3"
	tlsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	http "github.com/envoyproxy/go-control-plane/envoy/extensions/upstreams/http/v3"
	matcher "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"
	metadata "github.com/envoyproxy/go-control-plane/envoy/type/metadata/v3"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	wrappers "google.golang.org/protobuf/types/known/wrapperspb"

	meshconfig "istio.io/api/mesh/v1alpha1"
	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/networking/util"
	sec_model "istio.io/istio/pilot/pkg/security/model"
	"istio.io/istio/pilot/pkg/util/protoconv"
	"istio.io/istio/pilot/pkg/xds/endpoints"
	v3 "istio.io/istio/pilot/pkg/xds/v3"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/protocol"
	"istio.io/istio/pkg/log"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/spiffe"
	"istio.io/istio/pkg/util/protomarshal"
	"istio.io/istio/pkg/wellknown"
)

// buildInternalUpstreamCluster builds a single endpoint cluster to the internal listener.
func buildInternalUpstreamCluster(name string, internalListener string, h2 bool) *cluster.Cluster {
	c := &cluster.Cluster{
		Name:                 name,
		ClusterDiscoveryType: &cluster.Cluster_Type{Type: cluster.Cluster_STATIC},
		CircuitBreakers:      &cluster.CircuitBreakers{Thresholds: []*cluster.CircuitBreakers_Thresholds{getDefaultCircuitBreakerThresholds()}},
		LoadAssignment: &endpoint.ClusterLoadAssignment{
			ClusterName: name,
			Endpoints:   util.BuildInternalEndpoint(internalListener, nil),
		},
		TransportSocket: util.DefaultInternalUpstreamTransportSocket,
	}

	if h2 {
		c.TypedExtensionProtocolOptions = map[string]*anypb.Any{
			v3.HttpProtocolOptionsType: passthroughHttpProtocolOptions,
		}
	}

	c.AltStatName = util.DelimitedStatsPrefix(name)

	return c
}

var (
	GetMainInternalCluster = func() *cluster.Cluster {
		return buildInternalUpstreamCluster(MainInternalName, MainInternalName, true)
	}

	GetEncapCluster = func(p *model.Proxy) *cluster.Cluster {
		if isAmbientEastWestGateway(p) {
			return buildInternalUpstreamCluster(EncapClusterName, ForwardInnerConnect, false)
		}
		c := buildInternalUpstreamCluster(EncapClusterName, ConnectOriginate, true)
		applyBaggageMetadataDiscovery(c)
		return c
	}
)

func (configgen *ConfigGeneratorImpl) buildInboundHBONEClusters() *cluster.Cluster {
	return GetMainInternalCluster()
}

func (configgen *ConfigGeneratorImpl) buildWaypointInboundClusters(
	cb *ClusterBuilder,
	proxy *model.Proxy,
	push *model.PushContext,
	svcs map[host.Name]*model.Service,
) []*cluster.Cluster {
	clusters := make([]*cluster.Cluster, 0)
	// Creates "main_internal" cluster to route to the main internal listener.
	// Creates "encap" cluster to route to the encap listener.
	clusters = append(clusters, GetMainInternalCluster(), GetEncapCluster(proxy))
	// Creates per-VIP load balancing upstreams.
	clusters = append(clusters, cb.buildWaypointInboundVIP(proxy, svcs, push.Mesh)...)

	// Upstream of the "encap" listener.
	if features.EnableAmbientMultiNetwork && isAmbientEastWestGateway(proxy) {
		// Creates "blackhole" cluster to avoid failures if no globally scoped services exist
		clusters = append(clusters, cb.buildWaypointForwardInnerConnect(), cb.buildBlackHoleCluster())
	} else {
		clusters = append(clusters, cb.buildWaypointConnectOriginate(proxy, push))
	}

	// This bit creates clusters needed to handle requests going to a remote network.
	// In ambient, requests going to a remote network have to be wrapped in a double-HBONE tunnel (e.g.,
	// HBONE inside another HBONE).
	//
	// For context, ambient E/W gateway will terminiate the outer HBONE tunnel and will redirect the inner
	// HBONE tunnel to either a waypoint or service backend as an opaque stream of bytes - E/W gateway does
	// not know that the data is actually an HBONE tunnel.
	if model.ShouldCreateDoubleHBONEResources(proxy) {
		clusters = append(
			clusters,
			cb.buildInnerConnectOriginateCluster(proxy, push),
			cb.buildOuterConnectOriginateCluster(proxy, push),
		)
	}

	for _, c := range clusters {
		if c.TransportSocket != nil && c.TransportSocketMatches != nil {
			log.Errorf("invalid cluster, multiple matches: %v", c.Name)
		}
	}
	return clusters
}

// `inbound-vip||hostname|port`. EDS routing to the internal listener for each pod in the VIP.
func (cb *ClusterBuilder) buildWaypointInboundVIPCluster(
	proxy *model.Proxy,
	svc *model.Service,
	port model.Port,
	subset string,
	mesh *meshconfig.MeshConfig,
	policy *networking.TrafficPolicy,
	destinationRule *model.ConsolidatedDestRule,
) *cluster.Cluster {
	// TODO: is this enough? Probably since we validate no extra listeners are present in the conversion layer
	terminate := isAmbientEastWestGateway(proxy)
	clusterName := model.BuildSubsetKey(model.TrafficDirectionInboundVIP, subset, svc.Hostname, port.Port)

	var localCluster *clusterWrapper
	var endpointBuilder *endpoints.EndpointBuilder
	// All non custom DiscoveryTypes use the same cluster creation logic
	// DynamicDNS uses a custom DiscoveryType
	if svc.Resolution != model.DynamicDNS {
		discoveryType := convertResolution(cb.proxyType, svc)
		var lbEndpoints []*endpoint.LocalityLbEndpoints
		if discoveryType == cluster.Cluster_STRICT_DNS || discoveryType == cluster.Cluster_LOGICAL_DNS {
			endpointBuilder = endpoints.NewCDSEndpointBuilder(
				proxy,
				cb.req.Push,
				clusterName,
				model.TrafficDirectionInboundVIP, subset, svc.Hostname, port.Port,
				svc, destinationRule,
			)
			lbEndpoints = endpointBuilder.FromServiceEndpoints()
		}
		localCluster = cb.buildCluster(clusterName, discoveryType, lbEndpoints,
			model.TrafficDirectionInboundVIP, &port, svc, nil, subset)
	} else {
		// DynamicDNS uses a custom cluster type and has the same cluster for HTTP and TLS protocols
		localCluster = cb.buildDFPCluster(clusterName, svc, &port)
	}
	if localCluster == nil {
		return nil
	}

	// Ensure VIP cluster has services metadata for stats filter usage
	im := getOrCreateIstioMetadata(localCluster.cluster)
	im.Fields["services"] = &structpb.Value{
		Kind: &structpb.Value_ListValue{
			ListValue: &structpb.ListValue{
				Values: []*structpb.Value{},
			},
		},
	}
	svcMetaList := im.Fields["services"].GetListValue()
	svcMetaList.Values = append(svcMetaList.Values, buildServiceMetadata(svc))

	// Apply DestinationRule configuration for the service
	connectionPool, outlierDetection, loadBalancer, tls, proxyProtocol, retryBudget := selectTrafficPolicyComponents(policy)
	// Add applicable metadata to the cluster to identify which config is applied for tooling
	if policy != nil {
		util.AddConfigInfoMetadata(localCluster.cluster.Metadata, destinationRule.GetRule().Meta)
	}
	if subset != "" {
		util.AddSubsetToMetadata(localCluster.cluster.Metadata, subset)
	}
	if connectionPool == nil {
		connectionPool = &networking.ConnectionPoolSettings{}
	}

	if terminate {
		// We're tunneling double HBONE as raw TCP, so no need for HTTP settings
		// or h2 upgrade
		connectionPool.Http = nil
		cb.applyConnectionPool(mesh, localCluster, connectionPool, retryBudget)
		applyOutlierDetection(svc, localCluster.cluster, outlierDetection)
		applyLoadBalancer(
			svc, localCluster.cluster, loadBalancer, &port, cb.locality, cb.proxyLabels, mesh, nil,
			cb.proxyType, cb.proxyID, false, cb.selfDiscoveryWarned,
		)

		// TODO: Decide if we want to support this
		if localCluster.cluster.GetType() == cluster.Cluster_ORIGINAL_DST {
			log.Warnf("Passthrough on the east/west gateway isn't expected")
			localCluster.cluster.LbPolicy = cluster.Cluster_CLUSTER_PROVIDED
		}
		maybeApplyEdsConfig(localCluster.cluster)
		// Set a transport socket since we're going to an internal listener
		transportSocket := util.RawBufferTransport()
		localCluster.cluster.TransportSocket = util.FullMetadataPassthroughInternalUpstreamTransportSocket(transportSocket)
		return localCluster.build()
	}

	// For these policies, we have the standard logic apply
	cb.applyConnectionPool(mesh, localCluster, connectionPool, retryBudget)
	cb.applyH2Upgrade(localCluster, &port, mesh, connectionPool)
	applyOutlierDetection(svc, localCluster.cluster, outlierDetection)

	// Unless the svc resolution type is DynamicDNS, we apply the LB settings
	if svc.Resolution != model.DynamicDNS {
		applyLoadBalancer(
			svc, localCluster.cluster, loadBalancer, &port, cb.locality, cb.proxyLabels, mesh, nil,
			cb.proxyType, cb.proxyID, false, cb.selfDiscoveryWarned,
		)
	}

	// Setup EDS config after apply LoadBalancer, since it can impact the result
	if localCluster.cluster.GetType() == cluster.Cluster_ORIGINAL_DST {
		localCluster.cluster.LbPolicy = cluster.Cluster_CLUSTER_PROVIDED
	}
	maybeApplyEdsConfig(localCluster.cluster)

	// TLS and PROXY are more involved, since these impact the transport socket which is customized for HBONE.
	opts := &buildClusterOpts{
		mesh:        cb.req.Push.Mesh,
		mutable:     localCluster,
		policy:      policy,
		port:        &port,
		clusterMode: DefaultClusterMode,
		direction:   model.TrafficDirectionInboundVIP,
	}
	transportSocket := util.RawBufferTransport()
	disableBaggageDiscovery := false
	if tlsContext := buildWaypointTLSContext(opts, tls); tlsContext != nil {
		transportSocket = &core.TransportSocket{
			Name:       wellknown.TransportSocketTLS,
			ConfigType: &core.TransportSocket_TypedConfig{TypedConfig: protoconv.MessageToAny(tlsContext)},
		}
		disableBaggageDiscovery = true
	}
	if proxyProtocol != nil {
		// Wrap the existing transport socket. Note this could be RawBuffer or TLS, depending on other config
		transportSocket = &core.TransportSocket{
			Name: wellknown.TransportSocketPROXY,
			ConfigType: &core.TransportSocket_TypedConfig{
				TypedConfig: protoconv.MessageToAny(&proxyprotocol.ProxyProtocolUpstreamTransport{
					Config:          &core.ProxyProtocolConfig{Version: core.ProxyProtocolConfig_Version(proxyProtocol.Version)},
					TransportSocket: transportSocket,
				},
				),
			},
		}
		disableBaggageDiscovery = true
	}

	// Endpoints marked tlsMode=istio accept istio mTLS but not HBONE (sidecars without HBONE
	// support). Without a dedicated transport they would receive plaintext on the final hop.
	// Originate istio mTLS to them, like sidecar auto-mTLS does. The endpoint metadata is
	// already PeerAuthentication-aware. A DestinationRule TLS setting takes precedence; DISABLE
	// is the per-service opt-out.
	var legacyIstioMtlsSocket *core.TransportSocket
	if features.EnableLegacyIstioMtlsTunnel && tls == nil && proxyProtocol == nil {
		serviceAccounts := cb.req.Push.ServiceAccounts(svc.Hostname, svc.Attributes.Namespace)
		istioTLS := cb.buildIstioMutualTLS(serviceAccounts, "", nil)
		if tlsContext, err := cb.buildUpstreamClusterTLSContext(opts, istioTLS); err != nil {
			log.Errorf("failed to build legacy istio mTLS context for %s: %v", clusterName, err)
		} else if tlsContext != nil {
			legacyIstioMtlsSocket = util.WaypointInternalUpstreamTransportSocket(&core.TransportSocket{
				Name:       wellknown.TransportSocketTLS,
				ConfigType: &core.TransportSocket_TypedConfig{TypedConfig: protoconv.MessageToAny(tlsContext)},
			})
		}
	}
	// Replace any existing matches with the waypoint transports.
	localCluster.cluster.TransportSocketMatches = nil

	// Wrap the transportSocket with internal listener upstream. Note this could be a raw buffer, PROXY, TLS, etc
	localCluster.cluster.TransportSocket = util.WaypointInternalUpstreamTransportSocket(transportSocket)
	legacyIstioMtlsMatch := func() *cluster.Cluster_TransportSocketMatch {
		return &cluster.Cluster_TransportSocketMatch{
			Name:            "tlsMode-" + model.IstioMutualTLSModeLabel,
			Match:           istioMtlsTransportSocketMatch,
			TransportSocket: legacyIstioMtlsSocket,
		}
	}
	if cb.hboneConnectWaitEligible(localCluster.cluster, svc, policy) {
		// Only HBONE endpoints use internal listeners. Preserve the native transport
		// for ordinary socket endpoints in mixed services.
		matches := []*cluster.Cluster_TransportSocketMatch{
			{
				Name: "hbone",
				Match: &structpb.Struct{Fields: map[string]*structpb.Value{
					model.TunnelLabelShortName: {Kind: &structpb.Value_StringValue{StringValue: model.TunnelHTTP}},
				}},
				TransportSocket: util.WaypointHBONEOriginationAdapterTransportSocket(),
			},
		}
		if legacyIstioMtlsSocket != nil {
			matches = append(matches, legacyIstioMtlsMatch())
		}
		matches = append(matches, &cluster.Cluster_TransportSocketMatch{
			Name:            "default",
			Match:           &structpb.Struct{},
			TransportSocket: localCluster.cluster.TransportSocket,
		})
		localCluster.cluster.TransportSocketMatches = matches
		localCluster.cluster.TransportSocket = nil
		applyHBONEConnectWaitPool(localCluster.cluster)
	} else if legacyIstioMtlsSocket != nil {
		localCluster.cluster.TransportSocketMatches = []*cluster.Cluster_TransportSocketMatch{
			legacyIstioMtlsMatch(),
			{
				Name:            "default",
				Match:           &structpb.Struct{},
				TransportSocket: localCluster.cluster.TransportSocket,
			},
		}
		localCluster.cluster.TransportSocket = nil
	}

	cb.maybeApplyBaggageMetadataDiscovery(localCluster)
	if disableBaggageDiscovery {
		cb.maybeDisableBaggageDiscovery(localCluster.cluster)
	}

	if svc.Attributes.K8sAttributes.DNSConnectStrategy == model.DNSConnectStrategyRaceFirstTCPConnect {
		localCluster.cluster.DnsLookupFamily = cluster.Cluster_ALL
	}

	return localCluster.build()
}

func buildWaypointTLSContext(opts *buildClusterOpts, tls *networking.ClientTLSSettings) *tlsv3.UpstreamTlsContext {
	if tls == nil {
		return nil
	}

	var tlsContext *tlsv3.UpstreamTlsContext
	var err error
	switch tls.Mode {
	case networking.ClientTLSSettings_DISABLE:
		// nothing needed
		return nil
	case networking.ClientTLSSettings_ISTIO_MUTUAL:
		// not supported (?)
		return nil
	case networking.ClientTLSSettings_SIMPLE:
		tlsContext, err = constructUpstreamTLS(opts, tls, opts.mutable, false)

	case networking.ClientTLSSettings_MUTUAL:
		tlsContext, err = constructUpstreamTLS(opts, tls, opts.mutable, true)
	}
	if err != nil {
		log.Errorf("failed to build Upstream TLSContext: %s", err.Error())
		return nil
	}
	// Compliance for Envoy TLS upstreams.
	if tlsContext != nil {
		sec_model.EnforceCompliance(tlsContext.CommonTlsContext)
	}
	return tlsContext
}

// `inbound-vip|protocol|hostname|port`. EDS routing to the internal listener for each pod in the VIP.
func (cb *ClusterBuilder) buildWaypointInboundVIP(proxy *model.Proxy, svcs map[host.Name]*model.Service, mesh *meshconfig.MeshConfig) []*cluster.Cluster {
	clusters := []*cluster.Cluster{}
	for _, svc := range svcs {
		for _, port := range svc.Ports {
			// We don't support UDP. And for dynamic DNS (dynamic forward proxy) we only support HTTP and TLS
			if port.Protocol == protocol.UDP {
				log.Debugf("skipping waypoint VIP cluster for unsupported protocol %s for service %s", port.Protocol, svc.Hostname)
				continue
			}
			// For dynamic DNS (dynamic forward proxy) resolution protocol other than HTTP and TLS are not supported
			if svc.Resolution == model.DynamicDNS && port.Protocol != protocol.HTTP && port.Protocol != protocol.TLS {
				log.Debugf("skipping waypoint VIP cluster for unsupported protocol %s for service %s with DynamicDNS resolution", port.Protocol, svc.Hostname)
				continue
			}
			if svc.Resolution == model.DynamicDNS && port.Protocol == protocol.TLS && !features.EnableWildcardHostServiceEntriesForTLS {
				log.Warnf("skipping waypoint VIP cluster for TLS protocol for service %s with DynamicDNS resolution since the feature is disabled", svc.Hostname)
				continue
			}
			if isAmbientEastWestGateway(proxy) {
				// East-west gateways don't respect DestinationRule, so don't read it here
				// TODO: Confirm this decision
				clusters = append(clusters, cb.buildWaypointInboundVIPCluster(proxy, svc, *port, "tcp", mesh, nil, nil))
				continue
			}
			destinationRule := cb.sidecarScope.DestinationRule(model.TrafficDirectionInbound, proxy, svc.Hostname)
			dr := CastDestinationRule(destinationRule.GetRule())
			policy, _ := util.GetPortLevelTrafficPolicy(dr.GetTrafficPolicy(), port)
			if port.Protocol.IsUnsupported() || port.Protocol.IsTCP() {
				clusters = append(clusters, cb.buildWaypointInboundVIPCluster(proxy, svc, *port, "tcp", mesh, policy, destinationRule))
			}
			if port.Protocol.IsUnsupported() || port.Protocol.IsHTTP() {
				clusters = append(clusters, cb.buildWaypointInboundVIPCluster(proxy, svc, *port, "http", mesh, policy, destinationRule))
			}
			for _, ss := range dr.GetSubsets() {
				policy = util.MergeSubsetTrafficPolicy(dr.GetTrafficPolicy(), ss.GetTrafficPolicy(), port)
				if port.Protocol.IsUnsupported() || port.Protocol.IsTCP() {
					clusters = append(clusters, cb.buildWaypointInboundVIPCluster(proxy, svc, *port, "tcp/"+ss.Name, mesh, policy, destinationRule))
				}
				if port.Protocol.IsUnsupported() || port.Protocol.IsHTTP() {
					clusters = append(clusters, cb.buildWaypointInboundVIPCluster(proxy, svc, *port, "http/"+ss.Name, mesh, policy, destinationRule))
				}
			}
		}
	}
	return slices.FilterInPlace(clusters, func(c *cluster.Cluster) bool { return c != nil })
}

// buildInnerConnectOriginateCluster creates a cluster that innitiate inner HBONE tunnel of double-HBONE.
// InnerConnectOrigiante cluster is responsible for creating the inner CONNECT tunnel and forwarding to an internal listener that
// will wrap the traffic into outer HBONE tunnel.
func (cb *ClusterBuilder) buildInnerConnectOriginateCluster(proxy *model.Proxy, push *model.PushContext) *cluster.Cluster {
	// Normally for clusters that just redirect to internal listeners we would use util.DefaultInternalUpstreamTransportSocket.
	// util.DefaultInternalUpstreamTransportSocket is a InternalUpstreamTransport socket wrapping a RawBufferTransport socket.
	// For double HBONE we want something slightly different - we still need to use InternalUpstreamTransport socket because
	// we redirect to an internal listener, but instead of keeping data as-is we want to encrypt it using TLS, so instead of the
	// RawBufferTransport we want to wrap a TLS transport socket.
	tlsCtx := buildCommonConnectTLSContext(proxy, push)
	sec_model.EnforceCompliance(tlsCtx)
	innerTLS := &core.TransportSocket{
		Name: "tls",
		ConfigType: &core.TransportSocket_TypedConfig{TypedConfig: protoconv.MessageToAny(&tlsv3.UpstreamTlsContext{
			CommonTlsContext: tlsCtx,
		})},
	}
	transportSocket := util.InternalUpstreamTransportSocket("internal_upstream_with_tls", innerTLS)

	c := &cluster.Cluster{
		Name:                 DoubleHBONEInnerConnectOriginate,
		ClusterDiscoveryType: &cluster.Cluster_Type{Type: cluster.Cluster_STATIC},
		CircuitBreakers: &cluster.CircuitBreakers{
			Thresholds: []*cluster.CircuitBreakers_Thresholds{getDefaultCircuitBreakerThresholds()},
		},
		LoadAssignment: &endpoint.ClusterLoadAssignment{
			ClusterName: DoubleHBONEInnerConnectOriginate,
			Endpoints:   util.BuildInternalEndpoint(DoubleHBONEOuterConnectOriginate, nil),
		},
		TypedExtensionProtocolOptions: cb.h2connectUpgradeWithNoPooling(),
		TransportSocket:               transportSocket,
	}

	if cb.hboneConnectWait {
		applyHBONEConnectWaitPool(c)
		// Gate inner TLS on the outer CONNECT and preserve an outer rejection.
		if wrapped, err := protomarshal.ToJSONMap(innerTLS); err != nil {
			log.Errorf("cannot configure outer HBONE rejection handling: %v", err)
		} else {
			c.TransportSocket = &core.TransportSocket{
				Name: util.HBONEOriginationAdapterTransport,
				ConfigType: &core.TransportSocket_TypedConfig{TypedConfig: protoconv.TypedStructWithFields(
					util.HBONEConnectWaitTransportSocketTypeURL, map[string]any{"transport_socket": wrapped},
				)},
			}
		}
	}
	c.AltStatName = util.DelimitedStatsPrefix(DoubleHBONEInnerConnectOriginate)

	return c
}

// buildOuterConnectOriginateCluster creates a cluster that finishes wrapping traffic in double HBONE by finalizing outer HBONE tunnel.
// It's basically equivalent to the regular waypoint ConnectOriginate cluster and does the same thing, the only real difference is that
// it wraps the data already wrapped into a CONNECT once.
func (cb *ClusterBuilder) buildOuterConnectOriginateCluster(proxy *model.Proxy, push *model.PushContext) *cluster.Cluster {
	ctx := buildCommonConnectTLSContext(proxy, push)
	sec_model.EnforceCompliance(ctx)
	c := &cluster.Cluster{
		Name:                          DoubleHBONEOuterConnectOriginate,
		ClusterDiscoveryType:          &cluster.Cluster_Type{Type: cluster.Cluster_ORIGINAL_DST},
		LbPolicy:                      cluster.Cluster_CLUSTER_PROVIDED,
		ConnectTimeout:                protomarshal.Clone(cb.req.Push.Mesh.ConnectTimeout),
		CleanupInterval:               durationpb.New(60 * time.Second),
		CircuitBreakers:               &cluster.CircuitBreakers{Thresholds: []*cluster.CircuitBreakers_Thresholds{getDefaultCircuitBreakerThresholds()}},
		TypedExtensionProtocolOptions: cb.h2connectUpgradeWithNoPooling(),
		LbConfig: &cluster.Cluster_OriginalDstLbConfig_{
			OriginalDstLbConfig: &cluster.Cluster_OriginalDstLbConfig{
				UpstreamPortOverride: &wrappers.UInt32Value{
					Value: model.HBoneInboundListenPort,
				},
			},
		},
		TransportSocket: &core.TransportSocket{
			Name: "tls",
			ConfigType: &core.TransportSocket_TypedConfig{TypedConfig: protoconv.MessageToAny(&tlsv3.UpstreamTlsContext{
				CommonTlsContext: ctx,
			})},
		},
	}

	if cb.hboneConnectWait {
		applyHBONEConnectWaitPool(c)
	}
	// The outer tunnel owns the TCP connection to the remote gateway, so mesh wide TCP keepalive applies here.
	setKeepAliveSettings(c, cb.req.Push.Mesh.TcpKeepalive)

	c.AltStatName = util.DelimitedStatsPrefix(DoubleHBONEOuterConnectOriginate)

	return c
}

func (cb *ClusterBuilder) buildWaypointConnectOriginate(proxy *model.Proxy, push *model.PushContext) *cluster.Cluster {
	// needed to enable cross-namespace waypoints when SkipValidateTrustDomain is set
	// this ensures the match_typed_subject_alt_names list for the envoy config cluster is always empty
	if features.SkipValidateTrustDomain {
		return cb.buildConnectOriginate(ConnectOriginate, proxy, push, nil)
	}
	m := &matcher.StringMatcher{}

	m.MatchPattern = &matcher.StringMatcher_Prefix{
		Prefix: spiffe.URIPrefix + push.Mesh.GetTrustDomain() + "/ns/" + proxy.Metadata.Namespace + "/sa/",
	}
	return cb.buildConnectOriginate(ConnectOriginate, proxy, push, m)
}

func (cb *ClusterBuilder) buildWaypointForwardInnerConnect() *cluster.Cluster {
	return cb.buildForwardInnerConnect()
}

// Create a cluster to replace connect_originate when we're forwarding a double-hbone request.
func (cb *ClusterBuilder) buildForwardInnerConnect() *cluster.Cluster {
	c := &cluster.Cluster{
		Name:                 ForwardInnerConnect,
		ClusterDiscoveryType: &cluster.Cluster_Type{Type: cluster.Cluster_ORIGINAL_DST},
		LbPolicy:             cluster.Cluster_CLUSTER_PROVIDED,
		ConnectTimeout:       protomarshal.Clone(cb.req.Push.Mesh.ConnectTimeout),
		CleanupInterval:      durationpb.New(60 * time.Second),
		CircuitBreakers:      &cluster.CircuitBreakers{Thresholds: []*cluster.CircuitBreakers_Thresholds{getDefaultCircuitBreakerThresholds()}},
		LbConfig: &cluster.Cluster_OriginalDstLbConfig_{
			OriginalDstLbConfig: &cluster.Cluster_OriginalDstLbConfig{
				UpstreamPortOverride: &wrappers.UInt32Value{
					Value: model.HBoneInboundListenPort, // Should be fine whether we're sending to destination or waypoint
				},
				// Used to override destination pods with waypoints.
				MetadataKey: &metadata.MetadataKey{
					Key: util.OriginalDstMetadataKey,
					Path: []*metadata.MetadataKey_PathSegment{{
						Segment: &metadata.MetadataKey_PathSegment_Key{
							Key: "waypoint",
						},
					}},
				},
			},
		},
	}

	// This cluster owns the TCP connection that carries the inner tunnel to the destination, so mesh wide
	// TCP keepalive applies here as it does on the originate clusters.
	setKeepAliveSettings(c, cb.req.Push.Mesh.TcpKeepalive)

	c.AltStatName = util.DelimitedStatsPrefix(ForwardInnerConnect)

	return c
}

func (cb *ClusterBuilder) buildConnectOriginate(
	name string,
	proxy *model.Proxy,
	push *model.PushContext,
	uriSanMatchers ...*matcher.StringMatcher,
) *cluster.Cluster {
	ctx := buildCommonConnectTLSContext(proxy, push)
	validationCtx := ctx.GetCombinedValidationContext().DefaultValidationContext
	for _, uriSanMatcher := range uriSanMatchers {
		if uriSanMatcher != nil {
			validationCtx.MatchTypedSubjectAltNames = append(validationCtx.MatchTypedSubjectAltNames, &tlsv3.SubjectAltNameMatcher{
				SanType: tlsv3.SubjectAltNameMatcher_URI,
				Matcher: uriSanMatcher,
			})
		}
	}
	// Compliance for Envoy tunnel upstreams.
	sec_model.EnforceCompliance(ctx)
	c := &cluster.Cluster{
		Name:                          name,
		ClusterDiscoveryType:          &cluster.Cluster_Type{Type: cluster.Cluster_ORIGINAL_DST},
		LbPolicy:                      cluster.Cluster_CLUSTER_PROVIDED,
		ConnectTimeout:                protomarshal.Clone(cb.req.Push.Mesh.ConnectTimeout),
		CleanupInterval:               durationpb.New(60 * time.Second),
		CircuitBreakers:               &cluster.CircuitBreakers{Thresholds: []*cluster.CircuitBreakers_Thresholds{getDefaultCircuitBreakerThresholds()}},
		TypedExtensionProtocolOptions: cb.h2connectUpgrade(),
		LbConfig: &cluster.Cluster_OriginalDstLbConfig_{
			OriginalDstLbConfig: &cluster.Cluster_OriginalDstLbConfig{
				UpstreamPortOverride: &wrappers.UInt32Value{
					Value: model.HBoneInboundListenPort,
				},
				// Used to override destination pods with waypoints.
				MetadataKey: &metadata.MetadataKey{
					Key: util.OriginalDstMetadataKey,
					Path: []*metadata.MetadataKey_PathSegment{{
						Segment: &metadata.MetadataKey_PathSegment_Key{
							Key: "waypoint",
						},
					}},
				},
			},
		},
		TransportSocket: &core.TransportSocket{
			Name: "tls",
			ConfigType: &core.TransportSocket_TypedConfig{TypedConfig: protoconv.MessageToAny(&tlsv3.UpstreamTlsContext{
				CommonTlsContext: ctx,
			})},
		},
	}

	if cb.hboneConnectWait {
		applyHBONEConnectWaitPool(c)
	}
	// DestinationRule connection pool settings only reach the service clusters in front of this one, whose
	// upstream is an internal listener. This cluster owns the TCP connection, so apply mesh wide TCP keepalive.
	setKeepAliveSettings(c, cb.req.Push.Mesh.TcpKeepalive)

	c.AltStatName = util.DelimitedStatsPrefix(name)

	return c
}

func (cb *ClusterBuilder) getHBONEIdleTimeout() *durationpb.Duration {
	// Use configured HBONE idle timeout from MeshConfig, or default to 1 hour if not set
	if cb.req.Push.Mesh.HboneIdleTimeout != nil {
		return cb.req.Push.Mesh.HboneIdleTimeout
	}
	return durationpb.New(3600 * time.Second)
}

// hboneConnectionKeepalive makes Envoy send HTTP/2 PINGs on outbound HBONE connections, so a
// peer that disappeared without a FIN/RST is detected even while traffic keeps flowing.
// Values match ztunnel and the waypoint's inbound listener.
func hboneConnectionKeepalive() *core.KeepaliveSettings {
	return &core.KeepaliveSettings{
		Interval: durationpb.New(h2KeepaliveInterval),
		Timeout:  durationpb.New(h2KeepaliveTimeout),
	}
}

func (cb *ClusterBuilder) h2connectUpgrade() map[string]*anypb.Any {
	return map[string]*anypb.Any{
		v3.HttpProtocolOptionsType: protoconv.MessageToAny(&http.HttpProtocolOptions{
			CommonHttpProtocolOptions: &core.HttpProtocolOptions{
				IdleTimeout: cb.getHBONEIdleTimeout(),
			},
			UpstreamProtocolOptions: &http.HttpProtocolOptions_ExplicitHttpConfig_{ExplicitHttpConfig: &http.HttpProtocolOptions_ExplicitHttpConfig{
				ProtocolConfig: &http.HttpProtocolOptions_ExplicitHttpConfig_Http2ProtocolOptions{
					Http2ProtocolOptions: &core.Http2ProtocolOptions{
						AllowConnect:                true,
						ConnectionKeepalive:         hboneConnectionKeepalive(),
						InitialStreamWindowSize:     features.HBONEInitialStreamWindowSize,
						InitialConnectionWindowSize: features.HBONEInitialConnectionWindowSize,
					},
				},
			}},
		}),
	}
}

func (cb *ClusterBuilder) h2connectUpgradeWithNoPooling() map[string]*anypb.Any {
	return map[string]*anypb.Any{
		v3.HttpProtocolOptionsType: protoconv.MessageToAny(&http.HttpProtocolOptions{
			CommonHttpProtocolOptions: &core.HttpProtocolOptions{
				// This has very little effect as there is connection pooling at the level of the service
				// cluster that already multiplexes multiple HTTP requests over the same connection before
				// this option takes effect. However doing this is better than nothing.
				//
				// In the future though a better solution is needed to achieve sensible connection pooling
				// without lasering a particular backend in the remote network.
				//
				// TODO(https://github.com/istio/istio/issues/58039): remove it after deploying a sensible
				// connection pooling fix for ambient multi-network.
				MaxRequestsPerConnection: &wrappers.UInt32Value{Value: 1},
				IdleTimeout:              cb.getHBONEIdleTimeout(),
			},
			UpstreamProtocolOptions: &http.HttpProtocolOptions_ExplicitHttpConfig_{ExplicitHttpConfig: &http.HttpProtocolOptions_ExplicitHttpConfig{
				ProtocolConfig: &http.HttpProtocolOptions_ExplicitHttpConfig_Http2ProtocolOptions{
					Http2ProtocolOptions: &core.Http2ProtocolOptions{
						AllowConnect:                true,
						ConnectionKeepalive:         hboneConnectionKeepalive(),
						InitialStreamWindowSize:     features.HBONEInitialStreamWindowSize,
						InitialConnectionWindowSize: features.HBONEInitialConnectionWindowSize,
					},
				},
			}},
		}),
	}
}
