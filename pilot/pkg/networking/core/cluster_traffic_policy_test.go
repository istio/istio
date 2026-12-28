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
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	clientsidewrr "github.com/envoyproxy/go-control-plane/envoy/extensions/load_balancing_policies/client_side_weighted_round_robin/v3"
	lbcommon "github.com/envoyproxy/go-control-plane/envoy/extensions/load_balancing_policies/common/v3"
	proxyprotocol "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/proxy_protocol/v3"
	tls "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	xdstype "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"google.golang.org/protobuf/types/known/durationpb"
	wrappers "google.golang.org/protobuf/types/known/wrapperspb"

	meshconfig "istio.io/api/mesh/v1alpha1"
	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/networking/core/loadbalancer"
	"istio.io/istio/pilot/pkg/networking/util"
	"istio.io/istio/pkg/config/protocol"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/wellknown"
)

func TestApplyDefaultTrafficPolicy(t *testing.T) {
	meshConnPool := &networking.ConnectionPoolSettings{
		Tcp: &networking.ConnectionPoolSettings_TCPSettings{MaxConnections: 100},
	}
	meshOutlier := &networking.OutlierDetection{
		Consecutive_5XxErrors: &wrappers.UInt32Value{Value: 5},
	}
	drConnPool := &networking.ConnectionPoolSettings{
		Tcp: &networking.ConnectionPoolSettings_TCPSettings{MaxConnections: 7},
	}
	drOutlier := &networking.OutlierDetection{
		Consecutive_5XxErrors: &wrappers.UInt32Value{Value: 9},
	}
	bothDefault := &meshconfig.MeshConfig_DefaultTrafficPolicy{
		ConnectionPool:   meshConnPool,
		OutlierDetection: meshOutlier,
	}

	tests := []struct {
		name         string
		meshDefault  *meshconfig.MeshConfig_DefaultTrafficPolicy
		policy       *networking.TrafficPolicy
		wantConnPool *networking.ConnectionPoolSettings
		wantOutlier  *networking.OutlierDetection
		wantNil      bool
	}{
		{
			name:        "no mesh default, nil policy stays nil",
			meshDefault: nil,
			policy:      nil,
			wantNil:     true,
		},
		{
			name:         "no mesh default leaves DR policy untouched",
			meshDefault:  &meshconfig.MeshConfig_DefaultTrafficPolicy{},
			policy:       &networking.TrafficPolicy{ConnectionPool: drConnPool},
			wantConnPool: drConnPool,
		},
		{
			name:         "no DR inherits both baseline blocks",
			meshDefault:  bothDefault,
			policy:       nil,
			wantConnPool: meshConnPool,
			wantOutlier:  meshOutlier,
		},
		{
			name:         "DR connectionPool overrides, outlier inherited",
			meshDefault:  bothDefault,
			policy:       &networking.TrafficPolicy{ConnectionPool: drConnPool},
			wantConnPool: drConnPool,
			wantOutlier:  meshOutlier,
		},
		{
			name:         "DR sets both, baseline ignored",
			meshDefault:  bothDefault,
			policy:       &networking.TrafficPolicy{ConnectionPool: drConnPool, OutlierDetection: drOutlier},
			wantConnPool: drConnPool,
			wantOutlier:  drOutlier,
		},
		{
			name:         "baseline only connectionPool, DR sets outlier",
			meshDefault:  &meshconfig.MeshConfig_DefaultTrafficPolicy{ConnectionPool: meshConnPool},
			policy:       &networking.TrafficPolicy{OutlierDetection: drOutlier},
			wantConnPool: meshConnPool,
			wantOutlier:  drOutlier,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := applyDefaultTrafficPolicy(tt.meshDefault, tt.policy)
			if tt.wantNil {
				assert.Equal(t, got == nil, true)
				return
			}
			assert.Equal(t, got.GetConnectionPool(), tt.wantConnPool)
			assert.Equal(t, got.GetOutlierDetection(), tt.wantOutlier)
		})
	}
}

func TestApplyUpstreamProxyProtocol(t *testing.T) {
	istioMutualTLSSettings := &networking.ClientTLSSettings{
		Mode:            networking.ClientTLSSettings_ISTIO_MUTUAL,
		SubjectAltNames: []string{"custom.foo.com"},
		Sni:             "custom.foo.com",
	}
	mutualTLSSettingsWithCerts := &networking.ClientTLSSettings{
		Mode:              networking.ClientTLSSettings_MUTUAL,
		CaCertificates:    "root-cert.pem",
		ClientCertificate: "cert-chain.pem",
		PrivateKey:        "key.pem",
		SubjectAltNames:   []string{"custom.foo.com"},
		Sni:               "custom.foo.com",
	}
	simpleTLSSettingsWithCerts := &networking.ClientTLSSettings{
		Mode:            networking.ClientTLSSettings_SIMPLE,
		CaCertificates:  "root-cert.pem",
		SubjectAltNames: []string{"custom.foo.com"},
		Sni:             "custom.foo.com",
	}

	tests := []struct {
		name                       string
		mtlsCtx                    mtlsContextType
		discoveryType              cluster.Cluster_DiscoveryType
		tls                        *networking.ClientTLSSettings
		proxyProtocolSettings      *networking.TrafficPolicy_ProxyProtocol
		expectTransportSocket      bool
		expectTransportSocketMatch bool
		expectRawBuffer            bool

		validateTLSContext func(t *testing.T, ctx *tls.UpstreamTlsContext)
	}{
		{
			name:          "user specified without tls",
			mtlsCtx:       userSupplied,
			discoveryType: cluster.Cluster_EDS,
			tls:           nil,
			proxyProtocolSettings: &networking.TrafficPolicy_ProxyProtocol{
				Version: networking.TrafficPolicy_ProxyProtocol_V2,
			},
			expectTransportSocket:      true,
			expectTransportSocketMatch: false,
		},
		{
			name:          "user specified with istio_mutual tls",
			mtlsCtx:       userSupplied,
			discoveryType: cluster.Cluster_EDS,
			tls:           istioMutualTLSSettings,
			proxyProtocolSettings: &networking.TrafficPolicy_ProxyProtocol{
				Version: networking.TrafficPolicy_ProxyProtocol_V2,
			},
			expectTransportSocket:      true,
			expectTransportSocketMatch: false,
			validateTLSContext: func(t *testing.T, ctx *tls.UpstreamTlsContext) {
				if got := ctx.CommonTlsContext.GetAlpnProtocols(); !reflect.DeepEqual(got, util.ALPNInMeshWithMxc) {
					t.Fatalf("expected alpn list %v; got %v", util.ALPNInMeshWithMxc, got)
				}
			},
		},
		{
			name:          "user specified simple tls",
			mtlsCtx:       userSupplied,
			discoveryType: cluster.Cluster_EDS,
			tls:           simpleTLSSettingsWithCerts,
			proxyProtocolSettings: &networking.TrafficPolicy_ProxyProtocol{
				Version: networking.TrafficPolicy_ProxyProtocol_V2,
			},
			expectTransportSocket:      true,
			expectTransportSocketMatch: false,
			validateTLSContext: func(t *testing.T, ctx *tls.UpstreamTlsContext) {
				rootName := "file-root:" + mutualTLSSettingsWithCerts.CaCertificates
				if got := ctx.CommonTlsContext.GetCombinedValidationContext().GetValidationContextSdsSecretConfig().GetName(); rootName != got {
					t.Fatalf("expected root name %v got %v", rootName, got)
				}
				if got := ctx.CommonTlsContext.GetAlpnProtocols(); got != nil {
					t.Fatalf("expected alpn list nil as not h2 or Istio_Mutual TLS Setting; got %v", got)
				}
				if got := ctx.GetSni(); got != simpleTLSSettingsWithCerts.Sni {
					t.Fatalf("expected TLSContext SNI %v; got %v", simpleTLSSettingsWithCerts.Sni, got)
				}
			},
		},
		{
			name:          "user specified mutual tls",
			mtlsCtx:       userSupplied,
			discoveryType: cluster.Cluster_EDS,
			tls:           mutualTLSSettingsWithCerts,
			proxyProtocolSettings: &networking.TrafficPolicy_ProxyProtocol{
				Version: networking.TrafficPolicy_ProxyProtocol_V2,
			},
			expectTransportSocket:      true,
			expectTransportSocketMatch: false,
			validateTLSContext: func(t *testing.T, ctx *tls.UpstreamTlsContext) {
				rootName := "file-root:" + mutualTLSSettingsWithCerts.CaCertificates
				certName := fmt.Sprintf("file-cert:%s~%s", mutualTLSSettingsWithCerts.ClientCertificate, mutualTLSSettingsWithCerts.PrivateKey)
				if got := ctx.CommonTlsContext.GetCombinedValidationContext().GetValidationContextSdsSecretConfig().GetName(); rootName != got {
					t.Fatalf("expected root name %v got %v", rootName, got)
				}
				if got := ctx.CommonTlsContext.GetTlsCertificateSdsSecretConfigs()[0].GetName(); certName != got {
					t.Fatalf("expected cert name %v got %v", certName, got)
				}
				if got := ctx.CommonTlsContext.GetAlpnProtocols(); got != nil {
					t.Fatalf("expected alpn list nil as not h2 or Istio_Mutual TLS Setting; got %v", got)
				}
				if got := ctx.GetSni(); got != mutualTLSSettingsWithCerts.Sni {
					t.Fatalf("expected TLSContext SNI %v; got %v", mutualTLSSettingsWithCerts.Sni, got)
				}
			},
		},
		{
			name:          "auto detect with tls",
			mtlsCtx:       autoDetected,
			discoveryType: cluster.Cluster_EDS,
			tls:           istioMutualTLSSettings,
			proxyProtocolSettings: &networking.TrafficPolicy_ProxyProtocol{
				Version: networking.TrafficPolicy_ProxyProtocol_V2,
			},
			expectTransportSocket:      false,
			expectTransportSocketMatch: true,
			validateTLSContext: func(t *testing.T, ctx *tls.UpstreamTlsContext) {
				if got := ctx.CommonTlsContext.GetAlpnProtocols(); !reflect.DeepEqual(got, util.ALPNInMeshWithMxc) {
					t.Fatalf("expected alpn list %v; got %v", util.ALPNInMeshWithMxc, got)
				}
			},
		},
	}

	proxy := &model.Proxy{
		Type:         model.SidecarProxy,
		Metadata:     &model.NodeMetadata{},
		IstioVersion: &model.IstioVersion{Major: 1, Minor: 5},
	}
	push := model.NewPushContext()
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cb := NewClusterBuilder(proxy, &model.PushRequest{Push: push}, model.DisabledCache{})
			opts := &buildClusterOpts{
				mutable: newClusterWrapper(&cluster.Cluster{
					ClusterDiscoveryType: &cluster.Cluster_Type{Type: test.discoveryType},
				}),
				mesh: push.Mesh,
			}
			cb.applyUpstreamTLSSettings(opts, test.tls, test.mtlsCtx)
			// apply proxy protocol settings
			cb.applyUpstreamProxyProtocol(opts, test.proxyProtocolSettings)
			cluster := opts.mutable.cluster
			if test.expectTransportSocket && cluster.TransportSocket == nil ||
				!test.expectTransportSocket && cluster.TransportSocket != nil {
				t.Errorf("Expected TransportSocket %v", test.expectTransportSocket)
			}
			if test.expectTransportSocketMatch && cluster.TransportSocketMatches == nil ||
				!test.expectTransportSocketMatch && cluster.TransportSocketMatches != nil {
				t.Errorf("Expected TransportSocketMatch %v", test.expectTransportSocketMatch)
			}
			upstreamProxyProtocol := &proxyprotocol.ProxyProtocolUpstreamTransport{}
			if cluster.TransportSocket != nil {
				if got := cluster.TransportSocket.Name; got != "envoy.transport_sockets.upstream_proxy_protocol" {
					t.Errorf("Expected TransportSocket name %v, got %v", "envoy.transport_sockets.upstream_proxy_protocol", got)
				}
				if err := cluster.TransportSocket.GetTypedConfig().UnmarshalTo(upstreamProxyProtocol); err != nil {
					t.Fatal(err)
				}
				if upstreamProxyProtocol.Config.Version != core.ProxyProtocolConfig_Version(test.proxyProtocolSettings.Version) {
					t.Errorf("Expected proxy protocol version %v, got %v", test.proxyProtocolSettings.Version, upstreamProxyProtocol.Config.Version)
				}
				if test.validateTLSContext != nil {
					ctx := &tls.UpstreamTlsContext{}
					if err := upstreamProxyProtocol.TransportSocket.GetTypedConfig().UnmarshalTo(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if test.expectRawBuffer {
					assert.Equal(t, upstreamProxyProtocol.TransportSocket.Name, util.RawBufferTransport().Name)
				}
			}

			for i, match := range cluster.TransportSocketMatches {
				if err := match.TransportSocket.GetTypedConfig().UnmarshalTo(upstreamProxyProtocol); err != nil {
					t.Fatal(err)
				}
				if upstreamProxyProtocol.Config.Version != core.ProxyProtocolConfig_Version(test.proxyProtocolSettings.Version) {
					t.Errorf("Expected proxy protocol version %v, got %v", test.proxyProtocolSettings.Version, upstreamProxyProtocol.Config.Version)
				}
				if test.validateTLSContext != nil && i == 0 {
					ctx := &tls.UpstreamTlsContext{}
					if err := upstreamProxyProtocol.TransportSocket.GetTypedConfig().UnmarshalTo(ctx); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}

// TestApplyZoneAwareLoadBalancer covers the cluster-level zone-aware wiring:
//   - With enableSelfDiscovery=true, sets CommonLbConfig.ZoneAwareLbConfig
//     and propagates MinClusterSize from the ZoneAwareLoadBalancerSetting.
//   - With enableSelfDiscovery=false, leaves CommonLbConfig.LocalityConfigSpecifier unset.
//   - Region-bucketing on the cluster's LoadAssignment is delegated to the loadbalancer
//     package and exercised end-to-end here.
func TestApplyZoneAwareLoadBalancer(t *testing.T) {
	proxyLocality := &core.Locality{Region: "region1", Zone: "zone1", SubZone: "subzone1"}

	newCluster := func() *cluster.Cluster {
		return &cluster.Cluster{
			Name:           "outbound|80||svc.default.svc.cluster.local",
			CommonLbConfig: &cluster.Cluster_CommonLbConfig{},
			LoadAssignment: &endpoint.ClusterLoadAssignment{
				Endpoints: []*endpoint.LocalityLbEndpoints{
					{Locality: &core.Locality{Region: "region1", Zone: "zone1", SubZone: "subzone1"}},
					{Locality: &core.Locality{Region: "region1", Zone: "zone2", SubZone: "subzone1"}},
					{Locality: &core.Locality{Region: "region2", Zone: "zone1", SubZone: "subzone1"}},
				},
			},
		}
	}

	t.Run("sets ZoneAwareLbConfig with MinClusterSize", func(t *testing.T) {
		c := newCluster()
		za := &networking.ZoneAwareLoadBalancerSetting{
			Enabled:        wrappers.Bool(true),
			MinClusterSize: &wrappers.UInt32Value{Value: 7},
		}
		loadbalancer.ZoneAwareLBSettings{Setting: za}.ApplyToCluster(c, nil, proxyLocality, nil, false, "test-proxy", true, nil)
		zaCfg := c.CommonLbConfig.GetZoneAwareLbConfig()
		if zaCfg == nil {
			t.Fatal("expected CommonLbConfig.ZoneAwareLbConfig to be set")
		}
		if zaCfg.GetMinClusterSize().GetValue() != 7 {
			t.Errorf("MinClusterSize = %v, want 7", zaCfg.GetMinClusterSize())
		}
	})

	t.Run("sets ZoneAwareLbConfig with nil MinClusterSize", func(t *testing.T) {
		c := newCluster()
		za := &networking.ZoneAwareLoadBalancerSetting{Enabled: wrappers.Bool(true)}
		loadbalancer.ZoneAwareLBSettings{Setting: za}.ApplyToCluster(c, nil, proxyLocality, nil, false, "test-proxy", true, nil)
		zaCfg := c.CommonLbConfig.GetZoneAwareLbConfig()
		if zaCfg == nil {
			t.Fatal("expected ZoneAwareLbConfig to be set even without MinClusterSize")
		}
		if zaCfg.GetMinClusterSize() != nil {
			t.Errorf("MinClusterSize = %v, want nil", zaCfg.GetMinClusterSize())
		}
	})

	t.Run("self-discovery off still sets ZoneAwareLbConfig and emits warning", func(t *testing.T) {
		c := newCluster()
		za := &networking.ZoneAwareLoadBalancerSetting{
			Enabled:        wrappers.Bool(true),
			MinClusterSize: &wrappers.UInt32Value{Value: 7},
		}
		// ZoneAwareLbConfig is always set; enableSelfDiscovery=false only triggers a warning.
		loadbalancer.ZoneAwareLBSettings{Setting: za}.ApplyToCluster(c, nil, proxyLocality, nil, false, "test-proxy", false, nil)
		if c.CommonLbConfig.GetZoneAwareLbConfig() == nil {
			t.Error("expected ZoneAwareLbConfig to be set even when self-discovery is off")
		}
	})

	t.Run("region-buckets CLA priorities", func(t *testing.T) {
		c := newCluster()
		za := &networking.ZoneAwareLoadBalancerSetting{Enabled: wrappers.Bool(true)}
		loadbalancer.ZoneAwareLBSettings{Setting: za}.ApplyToCluster(c, nil, proxyLocality, nil, false, "test-proxy", true, nil)
		// region1 endpoints (any zone) → 0, region2 → 1.
		want := []uint32{0, 0, 1}
		for i, ep := range c.LoadAssignment.Endpoints {
			if ep.Priority != want[i] {
				t.Errorf("endpoint[%d] locality %v: got priority %d, want %d",
					i, ep.Locality, ep.Priority, want[i])
			}
		}
	})

	t.Run("nil LoadAssignment is safe", func(t *testing.T) {
		c := &cluster.Cluster{CommonLbConfig: &cluster.Cluster_CommonLbConfig{}}
		za := &networking.ZoneAwareLoadBalancerSetting{Enabled: wrappers.Bool(true)}
		loadbalancer.ZoneAwareLBSettings{Setting: za}.ApplyToCluster(c, nil, proxyLocality, nil, false, "test-proxy", true, nil)
		// ZoneAwareLbConfig still gets set even without a LoadAssignment.
		if c.CommonLbConfig.GetZoneAwareLbConfig() == nil {
			t.Error("expected ZoneAwareLbConfig set even with nil LoadAssignment")
		}
	})

	t.Run("disabled sets routing_enabled 0% and leaves priorities untouched", func(t *testing.T) {
		c := newCluster()
		za := &networking.ZoneAwareLoadBalancerSetting{Enabled: wrappers.Bool(false)}
		loadbalancer.ZoneAwareLBSettings{Setting: za}.ApplyToCluster(c, nil, proxyLocality, nil, false, "test-proxy", true, nil)
		zaCfg := c.CommonLbConfig.GetZoneAwareLbConfig()
		if zaCfg == nil {
			t.Fatal("expected ZoneAwareLbConfig to be set even when disabled")
		}
		if zaCfg.GetRoutingEnabled() == nil || zaCfg.GetRoutingEnabled().GetValue() != 0 {
			t.Errorf("RoutingEnabled = %v, want 0", zaCfg.GetRoutingEnabled())
		}
		// Priorities should be untouched (all 0 from newCluster).
		for i, ep := range c.LoadAssignment.Endpoints {
			if ep.Priority != 0 {
				t.Errorf("endpoint[%d] priority = %d, want 0 (priorities untouched when disabled)", i, ep.Priority)
			}
		}
	})
}

// TestClusterBuilderPassesSelfDiscoveryWarned checks that a ClusterBuilder gives the flag of its proxy
// to the log about zone-aware load balancing without proxy self-discovery. A ClusterBuilder is
// created for each CDS generation, so the flag of the proxy is what makes the warning one per connection.
func TestClusterBuilderPassesSelfDiscoveryWarned(t *testing.T) {
	mesh := &meshconfig.MeshConfig{ZoneAwareLbSetting: &networking.ZoneAwareLoadBalancerSetting{Enabled: wrappers.Bool(true)}}
	push := model.NewPushContext()
	push.Mesh = mesh
	svc := &model.Service{Hostname: "svc.default.svc.cluster.local"}
	for _, tt := range []struct {
		name          string
		selfDiscovery bool
	}{
		{name: "self-discovery off"},
		{name: "self-discovery on", selfDiscovery: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proxy := &model.Proxy{
				Type:                model.Router,
				Metadata:            &model.NodeMetadata{EnableSelfDiscovery: model.StringBool(tt.selfDiscovery)},
				SelfDiscoveryWarned: new(atomic.Bool),
			}
			cb := NewClusterBuilder(proxy, &model.PushRequest{Push: push}, nil)
			c := &cluster.Cluster{ClusterDiscoveryType: &cluster.Cluster_Type{Type: cluster.Cluster_EDS}}
			cb.applyTrafficPolicy(svc, buildClusterOpts{
				mutable: newClusterWrapper(c), mesh: mesh,
				direction: model.TrafficDirectionOutbound, clusterMode: SniDnatClusterMode,
			})
			// The flag does not change the cluster.
			assert.Equal(t, c.GetCommonLbConfig().GetZoneAwareLbConfig() != nil, true)
			// Only the log sets the flag, so it is set only for the proxy without self-discovery.
			assert.Equal(t, proxy.SelfDiscoveryWarned.Load(), !tt.selfDiscovery)
		})
	}
}

func TestApplyBackendUtilizationLoadBalancer(t *testing.T) {
	// unmarshalPolicy extracts the client_side_weighted_round_robin config from the cluster's
	// extension based load_balancing_policy.
	unmarshalPolicy := func(t *testing.T, c *cluster.Cluster) *clientsidewrr.ClientSideWeightedRoundRobin {
		t.Helper()
		policies := c.GetLoadBalancingPolicy().GetPolicies()
		if len(policies) != 1 {
			t.Fatalf("expected exactly 1 load balancing policy, got %d", len(policies))
		}
		tec := policies[0].GetTypedExtensionConfig()
		if tec.GetName() != wellknown.EnvoyClientSideWeightedRoundRobinLbPolicy {
			t.Fatalf("policy name = %q, want %q", tec.GetName(), wellknown.EnvoyClientSideWeightedRoundRobinLbPolicy)
		}
		got := &clientsidewrr.ClientSideWeightedRoundRobin{}
		if err := tec.GetTypedConfig().UnmarshalTo(got); err != nil {
			t.Fatalf("failed to unmarshal typed config: %v", err)
		}
		return got
	}

	t.Run("empty config only sets the error utilization penalty", func(t *testing.T) {
		c := &cluster.Cluster{CommonLbConfig: &cluster.Cluster_CommonLbConfig{}}
		applyBackendUtilizationLoadBalancer(c, &networking.LoadBalancerSettings_BackendUtilizationLB{})

		// Envoy defaults the penalty to 1.0 while the Istio API defaults it to 0, so it is always
		// set explicitly. Every other field is left unset so Envoy applies its own defaults, which
		// already match the ones documented in the Istio API.
		assert.Equal(t, unmarshalPolicy(t, c), &clientsidewrr.ClientSideWeightedRoundRobin{
			ErrorUtilizationPenalty: &wrappers.FloatValue{Value: 0},
		})
		assert.Equal(t, c.LbPolicy, cluster.Cluster_LOAD_BALANCING_POLICY_CONFIG)
	})

	t.Run("all fields are translated", func(t *testing.T) {
		c := &cluster.Cluster{CommonLbConfig: &cluster.Cluster_CommonLbConfig{}}
		applyBackendUtilizationLoadBalancer(c, &networking.LoadBalancerSettings_BackendUtilizationLB{
			WeightStabilizationPeriod:          durationpb.New(20 * time.Second),
			WeightExpirationPeriod:             durationpb.New(5 * time.Minute),
			WeightUpdatePeriod:                 durationpb.New(500 * time.Millisecond),
			ErrorUtilizationPenaltyPercent:     150,
			MetricNamesForComputingUtilization: []string{"named_metrics.foo", "named_metrics.bar"},
		})

		assert.Equal(t, unmarshalPolicy(t, c), &clientsidewrr.ClientSideWeightedRoundRobin{
			BlackoutPeriod:                     durationpb.New(20 * time.Second),
			WeightExpirationPeriod:             durationpb.New(5 * time.Minute),
			WeightUpdatePeriod:                 durationpb.New(500 * time.Millisecond),
			ErrorUtilizationPenalty:            &wrappers.FloatValue{Value: 1.5},
			MetricNamesForComputingUtilization: []string{"named_metrics.foo", "named_metrics.bar"},
		})
	})

	outOfBandReporting := []struct {
		name string
		oob  *networking.LoadBalancerSettings_BackendUtilizationLB_OutOfBandReporting
		want *clientsidewrr.ClientSideWeightedRoundRobin
	}{
		{
			// The period is left unset, so that Envoy applies its own default of 10s, which matches the
			// one documented in the Istio API.
			name: "defaults",
			oob:  &networking.LoadBalancerSettings_BackendUtilizationLB_OutOfBandReporting{},
			want: &clientsidewrr.ClientSideWeightedRoundRobin{},
		},
		{
			name: "reporting period",
			oob: &networking.LoadBalancerSettings_BackendUtilizationLB_OutOfBandReporting{
				ReportingPeriod: durationpb.New(30 * time.Second),
			},
			want: &clientsidewrr.ClientSideWeightedRoundRobin{
				OobReportingPeriod: durationpb.New(30 * time.Second),
			},
		},
		{
			name: "port and authority",
			oob: &networking.LoadBalancerSettings_BackendUtilizationLB_OutOfBandReporting{
				Port:      9001,
				Authority: "orca.example.com",
			},
			want: &clientsidewrr.ClientSideWeightedRoundRobin{
				OobReportingConfig: &lbcommon.OrcaOobReportingConfig{
					PortValue: 9001,
					Authority: "orca.example.com",
				},
			},
		},
	}
	for _, test := range outOfBandReporting {
		t.Run("out-of-band reporting with "+test.name, func(t *testing.T) {
			c := &cluster.Cluster{CommonLbConfig: &cluster.Cluster_CommonLbConfig{}}
			lb := &networking.LoadBalancerSettings{
				LbPolicy: &networking.LoadBalancerSettings_BackendUtilization{
					BackendUtilization: &networking.LoadBalancerSettings_BackendUtilizationLB{OutOfBandReporting: test.oob},
				},
			}
			applyLoadBalancer(nil, c, lb, &model.Port{Protocol: protocol.HTTP}, nil, nil, &meshconfig.MeshConfig{}, nil,
				model.SidecarProxy, "", false, nil)

			test.want.EnableOobLoadReport = &wrappers.BoolValue{Value: true}
			test.want.ErrorUtilizationPenalty = &wrappers.FloatValue{Value: 0}
			assert.Equal(t, unmarshalPolicy(t, c), test.want)
		})
	}

	// Envoy rejects a cluster combining load_balancing_policy with any of the partial
	// common_lb_config fields:
	//
	//	cluster: load_balancing_policy cannot be combined with partial fields
	//	(zone_aware_lb_config, locality_weighted_lb_config, consistent_hashing_lb_config)
	//	of common_lb_config
	conflicting := map[string]*cluster.Cluster_CommonLbConfig{
		"locality_weighted_lb_config": {
			LocalityConfigSpecifier: &cluster.Cluster_CommonLbConfig_LocalityWeightedLbConfig_{
				LocalityWeightedLbConfig: &cluster.Cluster_CommonLbConfig_LocalityWeightedLbConfig{},
			},
		},
		"zone_aware_lb_config": {
			LocalityConfigSpecifier: &cluster.Cluster_CommonLbConfig_ZoneAwareLbConfig_{
				ZoneAwareLbConfig: &cluster.Cluster_CommonLbConfig_ZoneAwareLbConfig{
					MinClusterSize: &wrappers.UInt64Value{Value: 7},
				},
			},
		},
		"consistent_hashing_lb_config": {
			ConsistentHashingLbConfig: &cluster.Cluster_CommonLbConfig_ConsistentHashingLbConfig{
				UseHostnameForHashing: true,
			},
		},
	}
	for name, common := range conflicting {
		t.Run("clears conflicting "+name, func(t *testing.T) {
			c := &cluster.Cluster{CommonLbConfig: common}
			applyBackendUtilizationLoadBalancer(c, &networking.LoadBalancerSettings_BackendUtilizationLB{})

			assert.Equal(t, c.CommonLbConfig.GetLocalityConfigSpecifier(), nil)
			assert.Equal(t, c.CommonLbConfig.GetConsistentHashingLbConfig(), nil)
		})
	}

	t.Run("clears any previous lb config", func(t *testing.T) {
		// A stale LbConfig left over from an earlier policy would not apply anyway.
		c := &cluster.Cluster{
			CommonLbConfig: &cluster.Cluster_CommonLbConfig{},
			LbConfig: &cluster.Cluster_RingHashLbConfig_{
				RingHashLbConfig: &cluster.Cluster_RingHashLbConfig{},
			},
		}
		applyBackendUtilizationLoadBalancer(c, &networking.LoadBalancerSettings_BackendUtilizationLB{})

		assert.Equal(t, c.LbConfig, nil)
	})

	t.Run("non-conflicting common_lb_config fields are preserved", func(t *testing.T) {
		// Only the three partial fields above conflict; the rest of common_lb_config is fine.
		c := &cluster.Cluster{
			CommonLbConfig: &cluster.Cluster_CommonLbConfig{
				HealthyPanicThreshold: &xdstype.Percent{Value: 0},
			},
		}
		applyBackendUtilizationLoadBalancer(c, &networking.LoadBalancerSettings_BackendUtilizationLB{})

		if c.CommonLbConfig.GetHealthyPanicThreshold() == nil {
			t.Error("expected HealthyPanicThreshold to be preserved")
		}
	})

	t.Run("nil CommonLbConfig is safe", func(t *testing.T) {
		c := &cluster.Cluster{}
		applyBackendUtilizationLoadBalancer(c, &networking.LoadBalancerSettings_BackendUtilizationLB{})

		assert.Equal(t, unmarshalPolicy(t, c).GetErrorUtilizationPenalty(), &wrappers.FloatValue{Value: 0})
	})

	t.Run("applied through applyLoadBalancer", func(t *testing.T) {
		c := &cluster.Cluster{
			ClusterDiscoveryType: &cluster.Cluster_Type{Type: cluster.Cluster_EDS},
			LoadAssignment:       &endpoint.ClusterLoadAssignment{},
			CommonLbConfig:       &cluster.Cluster_CommonLbConfig{},
		}
		lb := &networking.LoadBalancerSettings{
			LbPolicy: &networking.LoadBalancerSettings_BackendUtilization{
				BackendUtilization: &networking.LoadBalancerSettings_BackendUtilizationLB{
					WeightUpdatePeriod: durationpb.New(time.Second),
				},
			},
		}
		applyLoadBalancer(nil, c, lb, &model.Port{Protocol: protocol.HTTP}, nil, nil, &meshconfig.MeshConfig{}, nil,
			model.SidecarProxy, "", false, nil)

		assert.Equal(t, unmarshalPolicy(t, c).GetWeightUpdatePeriod(), durationpb.New(time.Second))
	})
}
