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
	"testing"

	udpa "github.com/cncf/xds/go/udpa/type/v1"
	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	listener "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	internalupstream "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/internal_upstream/v3"
	proxyprotocol "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/proxy_protocol/v3"
	tlsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	"google.golang.org/protobuf/types/known/wrapperspb"

	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/networking/util"
	"istio.io/istio/pilot/pkg/serviceregistry/provider"
	xdsfilters "istio.io/istio/pilot/pkg/xds/filters"
	"istio.io/istio/pilot/test/xdstest"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/protocol"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/wellknown"
)

const (
	headlessHost        = "kafka-brokers.kafka.svc.cluster.local"
	headlessTCPCluster  = "outbound|9091||" + headlessHost
	headlessHTTPCluster = "outbound|8080||" + headlessHost
)

type headlessPod struct {
	ip      string
	sidecar bool // has an Istio sidecar: tlsMode=istio and tunnel=http
	ambient bool // ambient-only: tunnel=http, no tlsMode
}

func headlessInstances(svc *model.Service, pods []headlessPod) []*model.ServiceInstance {
	var out []*model.ServiceInstance
	for _, p := range pods {
		for _, port := range svc.Ports {
			labels := map[string]string{}
			tlsMode := model.DisabledTLSModeLabel
			if p.sidecar {
				tlsMode = model.IstioMutualTLSModeLabel
			}
			if p.sidecar || p.ambient {
				labels[model.TunnelLabel] = model.TunnelHTTP
			}
			out = append(out, &model.ServiceInstance{
				Service:     svc,
				ServicePort: port,
				Endpoint: &model.IstioEndpoint{
					Addresses:       []string{p.ip},
					ServicePortName: port.Name,
					EndpointPort:    uint32(port.Port),
					Labels:          labels,
					TLSMode:         tlsMode,
				},
			})
		}
	}
	return out
}

func buildHeadlessHBONETest(t *testing.T, pods []headlessPod, dr *networking.DestinationRule) ([]*cluster.Cluster, []*listener.Listener) {
	return buildHeadlessHBONETestWith(t, pods, dr, true, nil)
}

// buildHeadlessHBONETestWith builds the clusters and listeners of a sidecar for one headless Service. annotated sets
// the HeadlessTransportAnnotation on the Service.
func buildHeadlessHBONETestWith(t *testing.T, pods []headlessPod, dr *networking.DestinationRule, annotated bool,
	meta *model.NodeMetadata,
) ([]*cluster.Cluster, []*listener.Listener) {
	svc := &model.Service{
		Hostname:       host.Name(headlessHost),
		DefaultAddress: constants.UnspecifiedIP,
		Ports: model.PortList{
			{Name: "tcp-replication", Port: 9091, Protocol: protocol.TCP},
			{Name: "http-admin", Port: 8080, Protocol: protocol.HTTP},
		},
		Resolution: model.Passthrough,
		Attributes: model.ServiceAttributes{
			Namespace:       "kafka",
			ServiceRegistry: provider.Kubernetes,
			K8sAttributes:   model.K8sAttributes{HeadlessHBONE: annotated},
		},
	}
	var configs []config.Config
	if dr != nil {
		configs = append(configs, config.Config{
			Meta: config.Meta{GroupVersionKind: gvk.DestinationRule, Name: "dr", Namespace: "kafka"},
			Spec: dr,
		})
	}
	cg := NewConfigGenTest(t, TestOptions{
		Services:  []*model.Service{svc},
		Instances: headlessInstances(svc, pods),
		Configs:   configs,
	})
	if meta == nil {
		meta = &model.NodeMetadata{Namespace: "kafka"}
	}
	proxy := cg.SetupProxy(&model.Proxy{
		Type:        model.SidecarProxy,
		IPAddresses: []string{"10.0.0.99"},
		Metadata:    meta,
	})
	return cg.Clusters(proxy), cg.Listeners(proxy)
}

// isHeadlessHBONECluster reports whether c is a headless HBONE cluster: one endpoint, the connect_originate
// internal listener.
func isHeadlessHBONECluster(c *cluster.Cluster) bool {
	if c.GetType() != cluster.Cluster_STATIC || len(c.GetLoadAssignment().GetEndpoints()) != 1 {
		return false
	}
	lbe := c.GetLoadAssignment().GetEndpoints()[0].GetLbEndpoints()
	return len(lbe) == 1 &&
		lbe[0].GetEndpoint().GetAddress().GetEnvoyInternalAddress().GetServerListenerName() == ConnectOriginate
}

func assertOriginalDst(t *testing.T, c *cluster.Cluster) {
	t.Helper()
	assert.Equal(t, c.GetType(), cluster.Cluster_ORIGINAL_DST)
	assert.Equal(t, isHeadlessHBONECluster(c), false)
}

func assertHeadlessHBONE(t *testing.T, c *cluster.Cluster) {
	t.Helper()
	assert.Equal(t, c.GetType(), cluster.Cluster_STATIC)
	assert.Equal(t, isHeadlessHBONECluster(c), true)
	assert.Equal(t, c.GetLbPolicy(), cluster.Cluster_ROUND_ROBIN)
	assert.Equal(t, c.GetLbConfig() == nil, true)
	assert.Equal(t, c.GetOutlierDetection() == nil, true)
	assert.Equal(t, len(c.GetTransportSocketMatches()), 0)
	assert.Equal(t, c.GetMetadata().GetFilterMetadata()[util.IstioMetadataKey].GetFields()["disable_mx"].GetBoolValue(), true)
}

// headlessInnerSocket returns the transport socket that the headless HBONE cluster c sends inside the tunnel.
func headlessInnerSocket(t *testing.T, c *cluster.Cluster) *core.TransportSocket {
	t.Helper()
	assert.Equal(t, c.GetTransportSocket().GetName(), "envoy.transport_sockets.internal_upstream")
	iu := &internalupstream.InternalUpstreamTransport{}
	if err := c.GetTransportSocket().GetTypedConfig().UnmarshalTo(iu); err != nil {
		t.Fatal(err)
	}
	return iu.GetTransportSocket()
}

func assertInnerRaw(t *testing.T, c *cluster.Cluster) {
	t.Helper()
	assert.Equal(t, headlessInnerSocket(t, c).GetName(), xdsfilters.RawBufferTransportSocket.GetName())
}

func assertInnerTLS(t *testing.T, ts *core.TransportSocket, sni string) {
	t.Helper()
	assert.Equal(t, ts.GetName(), wellknown.TransportSocketTLS)
	tlsCtx := &tlsv3.UpstreamTlsContext{}
	if err := ts.GetTypedConfig().UnmarshalTo(tlsCtx); err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, tlsCtx.GetSni(), sni)
}

// headlessAdapterConfig returns the CONNECT wait adapter config of the headless HBONE cluster c, and checks that the
// cluster uses the CONNECT wait pool.
func headlessAdapterConfig(t *testing.T, c *cluster.Cluster) map[string]any {
	t.Helper()
	assert.Equal(t, c.GetTransportSocket().GetName(), util.HBONEOriginationAdapterTransport)
	assert.Equal(t, c.GetUpstreamConfig().GetName(), util.HBONEConnectWaitPool)
	ts := &udpa.TypedStruct{}
	if err := c.GetTransportSocket().GetTypedConfig().UnmarshalTo(ts); err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, ts.GetTypeUrl(), util.HBONEConnectWaitTransportSocketTypeURL)
	return ts.GetValue().AsMap()
}

// innerProxyProtocol returns the socket that the PROXY protocol socket ts wraps.
func innerProxyProtocol(t *testing.T, ts *core.TransportSocket) *core.TransportSocket {
	t.Helper()
	assert.Equal(t, ts.GetName(), wellknown.TransportSocketPROXY)
	pp := &proxyprotocol.ProxyProtocolUpstreamTransport{}
	if err := ts.GetTypedConfig().UnmarshalTo(pp); err != nil {
		t.Fatal(err)
	}
	return pp.GetTransportSocket()
}

func TestHeadlessHBONECluster(t *testing.T) {
	test.SetForTest(t, &features.EnableHBONESend, true)
	sidecars := []headlessPod{{ip: "10.0.0.10", sidecar: true}, {ip: "10.0.0.11", sidecar: true}}
	mixed := []headlessPod{{ip: "10.0.0.10", sidecar: true}, {ip: "10.0.0.11", ambient: true}}

	t.Run("flag off: annotated Service stays ORIGINAL_DST", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, false)
		clusters, _ := buildHeadlessHBONETest(t, mixed, nil)
		assertOriginalDst(t, xdstest.ExtractCluster(headlessTCPCluster, clusters))
	})
	t.Run("Service without the annotation stays ORIGINAL_DST", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		clusters, _ := buildHeadlessHBONETestWith(t, mixed, nil, false, nil)
		assertOriginalDst(t, xdstest.ExtractCluster(headlessTCPCluster, clusters))
	})
	t.Run("annotated Service with only sidecars uses HBONE", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		clusters, _ := buildHeadlessHBONETest(t, sidecars, nil)
		assertHeadlessHBONE(t, xdstest.ExtractCluster(headlessTCPCluster, clusters))
	})
	t.Run("annotated Service uses HBONE on TCP ports only", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		clusters, _ := buildHeadlessHBONETest(t, mixed, nil)
		assertHeadlessHBONE(t, xdstest.ExtractCluster(headlessTCPCluster, clusters))
		assertOriginalDst(t, xdstest.ExtractCluster(headlessHTTPCluster, clusters))
	})
	t.Run("no DestinationRule sends plaintext inside the tunnel", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		clusters, _ := buildHeadlessHBONETest(t, mixed, nil)
		c := xdstest.ExtractCluster(headlessTCPCluster, clusters)
		assertInnerRaw(t, c)
	})
	for _, mode := range []networking.ClientTLSSettings_TLSmode{
		networking.ClientTLSSettings_DISABLE, networking.ClientTLSSettings_ISTIO_MUTUAL,
	} {
		t.Run("DestinationRule tls "+mode.String()+" sends plaintext inside the tunnel", func(t *testing.T) {
			test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
			clusters, _ := buildHeadlessHBONETest(t, mixed, &networking.DestinationRule{
				Host:          headlessHost,
				TrafficPolicy: &networking.TrafficPolicy{Tls: &networking.ClientTLSSettings{Mode: mode}},
			})
			c := xdstest.ExtractCluster(headlessTCPCluster, clusters)
			assertHeadlessHBONE(t, c)
			assertInnerRaw(t, c)
		})
	}
	t.Run("DestinationRule tls SIMPLE is sent inside the tunnel", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		clusters, _ := buildHeadlessHBONETest(t, mixed, &networking.DestinationRule{
			Host: headlessHost,
			TrafficPolicy: &networking.TrafficPolicy{
				Tls: &networking.ClientTLSSettings{Mode: networking.ClientTLSSettings_SIMPLE, Sni: "kafka.example.com"},
			},
		})
		c := xdstest.ExtractCluster(headlessTCPCluster, clusters)
		assertHeadlessHBONE(t, c)
		assertInnerTLS(t, headlessInnerSocket(t, c), "kafka.example.com")
	})
	t.Run("DestinationRule tls MUTUAL is sent inside the tunnel", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		clusters, _ := buildHeadlessHBONETest(t, mixed, &networking.DestinationRule{
			Host: headlessHost,
			TrafficPolicy: &networking.TrafficPolicy{
				Tls: &networking.ClientTLSSettings{
					Mode:              networking.ClientTLSSettings_MUTUAL,
					CaCertificates:    "root-cert.pem",
					ClientCertificate: "cert-chain.pem",
					PrivateKey:        "key.pem",
					Sni:               "kafka.example.com",
				},
			},
		})
		c := xdstest.ExtractCluster(headlessTCPCluster, clusters)
		assertHeadlessHBONE(t, c)
		inner := headlessInnerSocket(t, c)
		assertInnerTLS(t, inner, "kafka.example.com")
		tlsCtx := &tlsv3.UpstreamTlsContext{}
		if err := inner.GetTypedConfig().UnmarshalTo(tlsCtx); err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, len(tlsCtx.GetCommonTlsContext().GetTlsCertificateSdsSecretConfigs()), 1)
	})
	t.Run("DestinationRule port-level tls SIMPLE is sent inside the tunnel", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		clusters, _ := buildHeadlessHBONETest(t, mixed, &networking.DestinationRule{
			Host: headlessHost,
			TrafficPolicy: &networking.TrafficPolicy{
				PortLevelSettings: []*networking.TrafficPolicy_PortTrafficPolicy{{
					Port: &networking.PortSelector{Number: 9091},
					Tls:  &networking.ClientTLSSettings{Mode: networking.ClientTLSSettings_SIMPLE, Sni: "port.example.com"},
				}},
			},
		})
		c := xdstest.ExtractCluster(headlessTCPCluster, clusters)
		assertHeadlessHBONE(t, c)
		assertInnerTLS(t, headlessInnerSocket(t, c), "port.example.com")
	})
	t.Run("TLS inside the tunnel disables baggage discovery", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		test.SetForTest(t, &features.EnableAmbientBaggage, true)
		dr := &networking.DestinationRule{
			Host: headlessHost,
			TrafficPolicy: &networking.TrafficPolicy{
				Tls: &networking.ClientTLSSettings{Mode: networking.ClientTLSSettings_SIMPLE},
			},
		}
		disabled := func(c *cluster.Cluster) bool {
			return c.GetMetadata().GetFilterMetadata()[util.IstioPeerMetadataKey].GetFields()["disable_baggage_discovery"].GetBoolValue()
		}
		clusters, _ := buildHeadlessHBONETest(t, mixed, dr)
		assert.Equal(t, disabled(xdstest.ExtractCluster(headlessTCPCluster, clusters)), true)
		clusters, _ = buildHeadlessHBONETest(t, mixed, nil)
		assert.Equal(t, disabled(xdstest.ExtractCluster(headlessTCPCluster, clusters)), false)
	})
	t.Run("DestinationRule PROXY protocol is sent inside the tunnel", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		clusters, _ := buildHeadlessHBONETest(t, mixed, &networking.DestinationRule{
			Host: headlessHost,
			TrafficPolicy: &networking.TrafficPolicy{
				ProxyProtocol: &networking.TrafficPolicy_ProxyProtocol{Version: networking.TrafficPolicy_ProxyProtocol_V2},
			},
		})
		c := xdstest.ExtractCluster(headlessTCPCluster, clusters)
		assertHeadlessHBONE(t, c)
		assert.Equal(t, innerProxyProtocol(t, headlessInnerSocket(t, c)).GetName(), "raw_buffer")
	})
	t.Run("DestinationRule tls SIMPLE and PROXY protocol are sent inside the tunnel", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		clusters, _ := buildHeadlessHBONETest(t, mixed, &networking.DestinationRule{
			Host: headlessHost,
			TrafficPolicy: &networking.TrafficPolicy{
				Tls:           &networking.ClientTLSSettings{Mode: networking.ClientTLSSettings_SIMPLE, Sni: "kafka.example.com"},
				ProxyProtocol: &networking.TrafficPolicy_ProxyProtocol{Version: networking.TrafficPolicy_ProxyProtocol_V2},
			},
		})
		c := xdstest.ExtractCluster(headlessTCPCluster, clusters)
		assertHeadlessHBONE(t, c)
		assertInnerTLS(t, innerProxyProtocol(t, headlessInnerSocket(t, c)), "kafka.example.com")
	})
	connectWait := &model.NodeMetadata{Namespace: "kafka", EnableHBONEConnectWait: true}
	t.Run("HBONE CONNECT wait: plaintext in the tunnel uses the adapter and pool", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		clusters, _ := buildHeadlessHBONETestWith(t, mixed, nil, true, connectWait)
		c := xdstest.ExtractCluster(headlessTCPCluster, clusters)
		assertHeadlessHBONE(t, c)
		cfg := headlessAdapterConfig(t, c)
		assert.Equal(t, cfg["transport_socket"], nil)
		assert.Equal(t, c.GetTransportSocket(), util.FullMetadataPassthroughHBONEOriginationAdapterTransportSocket())
		// connect_originate must use the CONNECT wait pool too.
		assert.Equal(t, xdstest.ExtractCluster(ConnectOriginate, clusters).GetUpstreamConfig().GetName(), util.HBONEConnectWaitPool)
	})
	// fullPassthrough is the passthrough metadata of the CONNECT wait adapter without an inner transport socket.
	fullPassthrough := func(t *testing.T) any {
		ts := &udpa.TypedStruct{}
		if err := util.FullMetadataPassthroughHBONEOriginationAdapterTransportSocket().GetTypedConfig().UnmarshalTo(ts); err != nil {
			t.Fatal(err)
		}
		return ts.GetValue().AsMap()["passthrough_metadata"]
	}
	innerName := func(cfg map[string]any) any {
		inner, _ := cfg["transport_socket"].(map[string]any)
		return inner["name"]
	}
	t.Run("HBONE CONNECT wait: TLS in the tunnel uses the adapter and pool", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		clusters, _ := buildHeadlessHBONETestWith(t, mixed, &networking.DestinationRule{
			Host: headlessHost,
			TrafficPolicy: &networking.TrafficPolicy{
				Tls: &networking.ClientTLSSettings{Mode: networking.ClientTLSSettings_SIMPLE, Sni: "kafka.example.com"},
			},
		}, true, connectWait)
		c := xdstest.ExtractCluster(headlessTCPCluster, clusters)
		assertHeadlessHBONE(t, c)
		cfg := headlessAdapterConfig(t, c)
		assert.Equal(t, cfg["passthrough_metadata"], fullPassthrough(t))
		assert.Equal(t, innerName(cfg), wellknown.TransportSocketTLS)
		inner, _ := cfg["transport_socket"].(map[string]any)
		typed, _ := inner["typedConfig"].(map[string]any)
		assert.Equal(t, typed["sni"], "kafka.example.com")
	})
	t.Run("HBONE CONNECT wait: PROXY protocol in the tunnel uses the adapter and pool", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		clusters, _ := buildHeadlessHBONETestWith(t, mixed, &networking.DestinationRule{
			Host: headlessHost,
			TrafficPolicy: &networking.TrafficPolicy{
				ProxyProtocol: &networking.TrafficPolicy_ProxyProtocol{Version: networking.TrafficPolicy_ProxyProtocol_V2},
			},
		}, true, connectWait)
		c := xdstest.ExtractCluster(headlessTCPCluster, clusters)
		assertHeadlessHBONE(t, c)
		assert.Equal(t, innerName(headlessAdapterConfig(t, c)), wellknown.TransportSocketPROXY)
	})
	t.Run("HBONE CONNECT wait: subsets use the adapter and pool", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		clusters, _ := buildHeadlessHBONETestWith(t, mixed, &networking.DestinationRule{
			Host: headlessHost,
			Subsets: []*networking.Subset{
				{Name: "v1", Labels: map[string]string{"version": "v1"}},
				{Name: "tls", Labels: map[string]string{"version": "v2"}, TrafficPolicy: &networking.TrafficPolicy{
					Tls: &networking.ClientTLSSettings{Mode: networking.ClientTLSSettings_SIMPLE},
				}},
			},
		}, true, connectWait)
		v1 := xdstest.ExtractCluster("outbound|9091|v1|"+headlessHost, clusters)
		assertHeadlessHBONE(t, v1)
		assert.Equal(t, headlessAdapterConfig(t, v1)["transport_socket"], nil)
		v2 := xdstest.ExtractCluster("outbound|9091|tls|"+headlessHost, clusters)
		assertHeadlessHBONE(t, v2)
		assert.Equal(t, innerName(headlessAdapterConfig(t, v2)), wellknown.TransportSocketTLS)
	})
	t.Run("DestinationRule outlier detection is cleared", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		clusters, _ := buildHeadlessHBONETest(t, mixed, &networking.DestinationRule{
			Host: headlessHost,
			TrafficPolicy: &networking.TrafficPolicy{
				OutlierDetection: &networking.OutlierDetection{ConsecutiveGatewayErrors: &wrapperspb.UInt32Value{Value: 5}},
			},
		})
		assertHeadlessHBONE(t, xdstest.ExtractCluster(headlessTCPCluster, clusters))
	})
	t.Run("DestinationRule connection pool is applied", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		clusters, _ := buildHeadlessHBONETest(t, mixed, &networking.DestinationRule{
			Host: headlessHost,
			TrafficPolicy: &networking.TrafficPolicy{
				ConnectionPool: &networking.ConnectionPoolSettings{Tcp: &networking.ConnectionPoolSettings_TCPSettings{MaxConnections: 7}},
			},
		})
		c := xdstest.ExtractCluster(headlessTCPCluster, clusters)
		assertHeadlessHBONE(t, c)
		assert.Equal(t, c.GetCircuitBreakers().GetThresholds()[0].GetMaxConnections().GetValue(), uint32(7))
	})
	t.Run("DestinationRule subsets get headless HBONE clusters", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		clusters, _ := buildHeadlessHBONETest(t, mixed, &networking.DestinationRule{
			Host: headlessHost,
			Subsets: []*networking.Subset{
				{Name: "v1", Labels: map[string]string{"version": "v1"}},
				{Name: "tls", Labels: map[string]string{"version": "v2"}, TrafficPolicy: &networking.TrafficPolicy{
					Tls: &networking.ClientTLSSettings{Mode: networking.ClientTLSSettings_SIMPLE, Sni: "v2.example.com"},
				}},
			},
		})
		assertHeadlessHBONE(t, xdstest.ExtractCluster(headlessTCPCluster, clusters))
		v1 := xdstest.ExtractCluster("outbound|9091|v1|"+headlessHost, clusters)
		assertHeadlessHBONE(t, v1)
		assertInnerRaw(t, v1)
		v2 := xdstest.ExtractCluster("outbound|9091|tls|"+headlessHost, clusters)
		assertHeadlessHBONE(t, v2)
		assertInnerTLS(t, headlessInnerSocket(t, v2), "v2.example.com")
	})
	t.Run("proxy with DisableHBONESend keeps ORIGINAL_DST", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		clusters, _ := buildHeadlessHBONETestWith(t, mixed, nil, true, &model.NodeMetadata{Namespace: "kafka", DisableHBONESend: true})
		assertOriginalDst(t, xdstest.ExtractCluster(headlessTCPCluster, clusters))
	})
}

func TestHeadlessHBONEListenerFilterState(t *testing.T) {
	test.SetForTest(t, &features.EnableHBONESend, true)
	mixed := []headlessPod{{ip: "10.0.0.10", sidecar: true}, {ip: "10.0.0.11", ambient: true}}

	firstFilters := func(t *testing.T, listeners []*listener.Listener) []string {
		t.Helper()
		l := xdstest.ExtractListener("10.0.0.11_9091", listeners)
		if l == nil {
			t.Fatalf("per-pod listener 10.0.0.11_9091 not found in %v", xdstest.ExtractListenerNames(listeners))
		}
		var names []string
		for _, fc := range l.GetFilterChains() {
			names = append(names, fc.GetFilters()[0].GetName())
		}
		return names
	}

	t.Run("flag on: every chain records the dialed address first", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		_, listeners := buildHeadlessHBONETest(t, mixed, nil)
		for _, name := range firstFilters(t, listeners) {
			assert.Equal(t, name, xdsfilters.HeadlessHBONEOriginalDstFilter.GetName())
		}
	})
	t.Run("flag on, all sidecars: filter is still present", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
		_, listeners := buildHeadlessHBONETest(t, []headlessPod{{ip: "10.0.0.10", sidecar: true}, {ip: "10.0.0.11", sidecar: true}}, nil)
		for _, name := range firstFilters(t, listeners) {
			assert.Equal(t, name, xdsfilters.HeadlessHBONEOriginalDstFilter.GetName())
		}
	})
	t.Run("flag off: no filter", func(t *testing.T) {
		test.SetForTest(t, &features.EnableHeadlessHBONESend, false)
		_, listeners := buildHeadlessHBONETest(t, mixed, nil)
		for _, name := range firstFilters(t, listeners) {
			if name == xdsfilters.HeadlessHBONEOriginalDstFilter.GetName() {
				t.Fatalf("unexpected %s filter with the flag off", name)
			}
		}
	})
}

// The headless HBONE decision depends on DisableHBONESend in the proxy metadata, which the cluster cache key does not
// otherwise include. Two sidecars that differ only in this setting must not share a cached cluster.
func TestHeadlessHBONEClusterCacheKey(t *testing.T) {
	test.SetForTest(t, &features.EnableHBONESend, true)
	test.SetForTest(t, &features.EnableHeadlessHBONESend, true)
	svc := &model.Service{
		Hostname:       host.Name(headlessHost),
		DefaultAddress: constants.UnspecifiedIP,
		Ports:          model.PortList{{Name: "tcp-replication", Port: 9091, Protocol: protocol.TCP}},
		Resolution:     model.Passthrough,
		Attributes: model.ServiceAttributes{
			Namespace:       "kafka",
			ServiceRegistry: provider.Kubernetes,
			K8sAttributes:   model.K8sAttributes{HeadlessHBONE: true},
		},
	}
	instances := headlessInstances(svc, []headlessPod{{ip: "10.0.0.10", sidecar: true}, {ip: "10.0.0.11", ambient: true}})
	cg := NewConfigGenTest(t, TestOptions{Services: []*model.Service{svc}, Instances: instances})
	key := func(disable bool) clusterCache {
		proxy := cg.SetupProxy(&model.Proxy{
			Type:        model.SidecarProxy,
			IPAddresses: []string{"10.0.0.99"},
			Metadata:    &model.NodeMetadata{Namespace: "kafka", DisableHBONESend: model.StringBool(disable)},
		})
		cb := NewClusterBuilder(proxy, &model.PushRequest{Push: cg.PushContext()}, nil)
		return buildClusterKey(svc, svc.Ports[0], cb, proxy, nil)
	}
	enabled, disabled := key(false), key(true)
	assert.Equal(t, enabled.headlessHBONE, true)
	assert.Equal(t, disabled.headlessHBONE, false)
	if enabled.Key() == disabled.Key() {
		t.Fatal("proxies with and without DisableHBONESend share a cluster cache key")
	}
}
