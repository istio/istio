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

package xds_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	udpa "github.com/cncf/xds/go/udpa/type/v1"
	matcher "github.com/cncf/xds/go/xds/type/matcher/v3"
	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	rbachttp "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/rbac/v3"
	sfshttp "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/set_filter_state/v3"
	hcm "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	rbactcp "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/rbac/v3"
	snidfp "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/sni_dynamic_forward_proxy/v3"
	upstream "github.com/envoyproxy/go-control-plane/envoy/extensions/upstreams/http/v3"
	xdstype "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	. "github.com/onsi/gomega"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"istio.io/api/label"
	meshconfig "istio.io/api/mesh/v1alpha1"
	networking "istio.io/api/networking/v1alpha3"
	networkingclient "istio.io/client-go/pkg/apis/networking/v1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/networking/util"
	pilotxds "istio.io/istio/pilot/pkg/xds"
	"istio.io/istio/pilot/pkg/xds/endpoints"
	v3 "istio.io/istio/pilot/pkg/xds/v3"
	"istio.io/istio/pilot/test/xds"
	"istio.io/istio/pilot/test/xdstest"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/mesh"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/jwt"
	"istio.io/istio/pkg/kube/kclient/clienttest"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
	"istio.io/istio/pkg/util/sets"
	"istio.io/istio/pkg/wellknown"
)

var (
	waypointSvc = `apiVersion: v1
kind: Service
metadata:
  labels:
    gateway.istio.io/managed: istio.io-mesh-controller
    gateway.networking.k8s.io/gateway-name: waypoint
    istio.io/gateway-name: waypoint
  name: waypoint
  namespace: default
spec:
  clusterIP: 3.0.0.0
  ports:
  - appProtocol: hbone
    name: mesh
    port: 15008
  selector:
    gateway.networking.k8s.io/gateway-name: waypoint
`
	waypointInstance = `apiVersion: networking.istio.io/v1
kind: WorkloadEntry
metadata:
  name: waypoint-a
  namespace: default
spec:
  address: 3.0.0.1
  labels:
    gateway.networking.k8s.io/gateway-name: waypoint
`
	waypointGateway = `apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: waypoint
  namespace: default
spec:
  gatewayClassName: waypoint
  listeners:
    - name: mesh
      port: 15008
      protocol: HBONE
status:
  addresses:
  - type: Hostname
    value: waypoint.default.svc.cluster.local
`
	appServiceEntry = `apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: app
  namespace: default
  labels:
    istio.io/use-waypoint: waypoint
    istio.io/ingress-use-waypoint: "true"
spec:
  hosts: [app.com]
  addresses: [1.2.3.4]
  ports:
  - number: 80
    name: http
    protocol: HTTP
  resolution: STATIC
  workloadSelector:
    labels:
      app: app
`
	appWorkloadEntry = `apiVersion: networking.istio.io/v1
kind: WorkloadEntry
metadata:
  name: app-a
  namespace: default
  labels:
    app: app
  annotations:
    ambient.istio.io/redirection: enabled
spec:
  address: 1.1.1.1
`
	appPod = `apiVersion: v1
kind: Pod
metadata:
  name: app-b
  namespace: default
  labels:
    app: app
  annotations:
    ambient.istio.io/redirection: enabled
spec: {}
status:
  conditions:
  - status: "True"
    type: Ready
  podIP: 1.1.1.2
  podIPs:
  - ip: 1.1.1.2
  - ip: 2001:20::2
`
	appPodNoMesh = `apiVersion: v1
kind: Pod
metadata:
  name: app-c
  namespace: default
  labels:
    app: app
spec: {}
status:
  conditions:
  - status: "True"
    type: Ready
  podIP: 1.1.1.3
  podIPs:
  - ip: 1.1.1.3
  - ip: 2001:20::3
`
)

func TestWaypointNetworkFilters(t *testing.T) {
	// Define two SE with various protocol declarations, we will check how sniffing and TLS inspection are enabled.

	appServiceEntry := `apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: app
  namespace: default
  labels:
    istio.io/use-waypoint: waypoint
spec:
  hosts: [app.com]
  ports:
  - number: 80
    name: http # HTTP, but will have another TCP port overlapping in another service
    protocol: HTTP
  - number: 81
    name: http-only # HTTP
    protocol: HTTP
  - number: 90 # Sniffed, on its own
    name: auto
    protocol: ""
  - number: 443
    name: https
    protocol: TLS
`
	app2ServiceEntry := `apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: app2
  namespace: default
  labels:
    istio.io/use-waypoint: waypoint
spec:
  hosts: [app2.com]
  ports:
  - number: 80
    name: tcp # conflicts with other HTTP port
    protocol: TCP
  - number: 91
    name: tcp-only # TCP
    protocol: HTTP
  - number: 443
    name: https
    protocol: TCP
`

	d, proxy := setupWaypointTest(t,
		waypointGateway,
		waypointSvc,
		waypointInstance,
		appServiceEntry, app2ServiceEntry)

	l := xdstest.ExtractListener("main_internal", d.Listeners(proxy))
	filters := xdstest.ExtractListenerFilters(l)

	httpInspectorDisabled := filters[wellknown.HTTPInspector].GetFilterDisabled()
	hasSniffing := func(port int, expect bool) {
		t.Helper()
		assert.Equal(t, xdstest.EvaluateListenerFilterPredicates(httpInspectorDisabled, port), !expect)
	}
	hasSniffing(80, true)   // HTTP and TCP on same port
	hasSniffing(81, false)  // HTTP
	hasSniffing(91, false)  // TCP
	hasSniffing(90, true)   // Unspecified
	hasSniffing(443, false) // TLS and TCP on the same port - HTTP inspector not needed

	tlsInspectorDisabled := filters[wellknown.TLSInspector].GetFilterDisabled()
	hasTLSInspector := func(port int, expect bool) {
		t.Helper()
		assert.Equal(t, xdstest.EvaluateListenerFilterPredicates(tlsInspectorDisabled, port), !expect)
	}
	hasTLSInspector(80, false)
	hasTLSInspector(81, false)
	hasTLSInspector(91, false)
	hasTLSInspector(90, false)
	hasTLSInspector(443, true)
}

func TestWaypointTLSInspectorWithOnlyTLSPorts(t *testing.T) {
	// Test that tls_inspector is added when only TLS ports exist.
	// This reproduces a bug where tls_inspector was only added when there
	// were non-TLS ports to exclude from inspection.

	tlsServiceEntry := `apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: tls-only
  namespace: default
  labels:
    istio.io/use-waypoint: waypoint
spec:
  hosts: ["secure.example.com"]
  addresses: ["5.5.5.5"]
  ports:
  - number: 443
    name: tls
    protocol: TLS
  resolution: STATIC`

	d, proxy := setupWaypointTest(t,
		waypointGateway,
		waypointSvc,
		waypointInstance,
		tlsServiceEntry)

	l := xdstest.ExtractListener("main_internal", d.Listeners(proxy))
	filters := xdstest.ExtractListenerFilters(l)

	// tls_inspector must be present even with only TLS ports
	tlsInspector := filters[wellknown.TLSInspector]
	assert.Equal(t, tlsInspector != nil, true)
}

func TestWaypointEndpoints(t *testing.T) {
	d, proxy := setupWaypointTest(t,
		waypointGateway,
		waypointSvc,
		appPod, appPodNoMesh,
		waypointInstance, appWorkloadEntry,
		appServiceEntry)

	eps := slices.Sort(xdstest.ExtractEndpoints(d.Endpoints(proxy)[1]))
	assert.Equal(t, eps, []string{
		// No tunnel, should get dual IPs
		"1.1.1.3:80,[2001:20::3]:80",
		"connect_originate;1.1.1.1:80",
		// Tunnel doesn't support multiple IPs
		"connect_originate;1.1.1.2:80",
	})
}

func TestHBONEConnectWaitWaypointEndpoints(t *testing.T) {
	test.SetForTest(t, &features.EnableAmbientMultiNetwork, false)
	for _, appProtocol := range []string{"HTTP", "HTTP2", "TCP"} {
		t.Run(appProtocol, func(t *testing.T) {
			d, proxy := setupWaypointTest(t,
				waypointGateway, waypointSvc, waypointInstance,
				appPod, appPodNoMesh, appWorkloadEntry,
				strings.ReplaceAll(appServiceEntry, "protocol: HTTP", "protocol: "+appProtocol))
			subset := "http"
			if appProtocol == "TCP" {
				subset = "tcp"
			}
			name := model.BuildSubsetKey(model.TrafficDirectionInboundVIP, subset, "app.com", 80)
			stock := xdstest.ExtractClusters(d.Clusters(proxy))[name]
			if stock == nil {
				t.Fatal("missing stock service cluster")
			}
			stockEndpoints := xdstest.ExtractLocalityLbEndpoints(d.Endpoints(proxy))[name]
			for _, enabled := range []bool{false, true} {
				t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
					proxy.Metadata.EnableHBONEConnectWait = model.StringBool(enabled)
					c := xdstest.ExtractClusters(d.Clusters(proxy))[name]
					if c == nil {
						t.Fatal("missing service cluster")
					}
					assert.Equal(t, c.GetUpstreamConfig().GetName() == util.HBONEConnectWaitPool, enabled)
					assignments := d.Endpoints(proxy)
					assert.Equal(t, xdstest.ExtractLocalityLbEndpoints(assignments)[name], stockEndpoints)
					assert.Equal(t, slices.Sort(xdstest.ExtractLoadAssignments(assignments)[name]), []string{
						"1.1.1.3:80,[2001:20::3]:80",
						"connect_originate;1.1.1.1:80",
						"connect_originate;1.1.1.2:80",
					})
					for _, locality := range xdstest.ExtractLocalityLbEndpoints(assignments)[name] {
						for _, ep := range locality.LbEndpoints {
							// Resolve the first matching transport using the generated EDS metadata.
							transport := c.TransportSocket
							metadata := ep.GetMetadata().GetFilterMetadata()[util.EnvoyTransportSocketMetadataKey].GetFields()
							hbone := ep.GetEndpoint().Address.GetEnvoyInternalAddress() != nil
							assert.Equal(t, metadata[model.TunnelLabelShortName].GetStringValue() == model.TunnelHTTP, hbone)
							for _, match := range c.TransportSocketMatches {
								matches := true
								for key, value := range match.Match.Fields {
									if !proto.Equal(metadata[key], value) {
										matches = false
										break
									}
								}
								if matches {
									transport = match.TransportSocket
									break
								}
							}
							if enabled && hbone {
								assert.Equal(t, transport, util.WaypointHBONEOriginationAdapterTransportSocket())
							} else {
								assert.Equal(t, transport, stock.TransportSocket)
							}
						}
					}
				})
			}
		})
	}
}

func TestWaypointSubsetEndpointHealth(t *testing.T) {
	test.SetAtomicBoolForTest(t, features.GlobalSendUnhealthyEndpoints, false)
	test.SetAtomicBoolForTest(t, features.DefaultSendUnhealthyEndpoints, true)

	const service = `apiVersion: v1
kind: Service
metadata:
  name: app
  namespace: default
  labels:
    istio.io/use-waypoint: waypoint
spec:
  clusterIP: 1.2.3.4
  ports:
  - name: auto
    port: 80
    protocol: TCP`
	const dr = `apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata:
  name: app
  namespace: default
spec:
  host: app.default.svc.cluster.local
  subsets:
  - name: v1
    labels:
      version: v1
    trafficPolicy:
      outlierDetection:
        minHealthPercent: 50`

	for _, tc := range []struct {
		name          string
		service       string
		wantThreshold float64
		wantUnhealthy int
	}{
		{name: "subset policy", service: service, wantThreshold: 50},
		// Locality failover needs unhealthy endpoints, so Envoy must not enter panic mode.
		{name: "PreferClose", service: service + "\n  trafficDistribution: PreferClose", wantUnhealthy: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, proxy := setupWaypointTest(t, waypointGateway, waypointSvc, waypointInstance, tc.service, dr)
			const host = "app.default.svc.cluster.local"
			labels := map[string]string{"version": "v1"}
			d.Discovery.EDSCacheUpdate(model.ShardKey{Cluster: "c1"}, host, "default", []*model.IstioEndpoint{
				{Addresses: []string{"10.0.0.1"}, EndpointPort: 8080, ServicePortName: "auto", Labels: labels, HealthStatus: model.Healthy},
				{Addresses: []string{"10.0.0.2"}, EndpointPort: 8080, ServicePortName: "auto", Labels: labels, HealthStatus: model.UnHealthy},
			})

			clusters := xdstest.ExtractClusters(d.Clusters(proxy))
			assignments := slices.GroupUnique(d.Endpoints(proxy), (*endpoint.ClusterLoadAssignment).GetClusterName)
			for _, subset := range []string{"http/v1", "tcp/v1"} {
				t.Run(subset, func(t *testing.T) {
					name := model.BuildSubsetKey(model.TrafficDirectionInboundVIP, subset, host, 80)
					threshold := clusters[name].GetCommonLbConfig().GetHealthyPanicThreshold()
					assert.Equal(t, threshold, &xdstype.Percent{Value: tc.wantThreshold})
					healthy, unhealthy := xdstest.ExtractHealthEndpoints(assignments[name])
					assert.Equal(t, healthy, []string{"10.0.0.1:8080"})
					assert.Equal(t, len(unhealthy), tc.wantUnhealthy)
				})
			}
		})
	}
}

func TestWaypointTelemetry(t *testing.T) {
	telemetry := `apiVersion: telemetry.istio.io/v1
kind: Telemetry
metadata:
  name: logs
  namespace: default
spec:
  targetRefs:
  - kind: ServiceEntry
    name: app
    group: networking.istio.io
  accessLogging:
  - providers:
    - name: envoy
  metrics:
  - providers:
    - name: prometheus
  tracing:
  - providers:
    - name: otel
`
	notSelectedAppServiceEntry := `apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: not-app
  namespace: default
  labels:
    istio.io/use-waypoint: waypoint
spec:
  hosts: [not-app.com]
  addresses: [2.3.4.5]
  ports:
  - number: 80
    name: http
    protocol: HTTP
  resolution: STATIC
  workloadSelector:
    labels:
      app: app`
	d, proxy := setupWaypointTest(t,
		waypointGateway, waypointSvc, waypointInstance,
		appServiceEntry, notSelectedAppServiceEntry,
		telemetry)

	l := xdstest.ExtractListener("main_internal", d.Listeners(proxy))
	app := xdstest.ExtractHTTPConnectionManager(t,
		xdstest.ExtractFilterChain(model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "http", "app.com", 80), l))
	notApp := xdstest.ExtractHTTPConnectionManager(t,
		xdstest.ExtractFilterChain(model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "http", "not-app.com", 80), l))

	// The selected service should get all 3 types
	assert.Equal(t, app.AccessLog != nil, true)
	assert.Equal(t, sets.New(slices.Map(app.HttpFilters, (*hcm.HttpFilter).GetName)...).Contains("istio.stats"), true)
	assert.Equal(t, app.Tracing.Provider != nil, true)

	// Unselected service should get none
	assert.Equal(t, notApp.AccessLog == nil, true)
	assert.Equal(t, sets.New(slices.Map(notApp.HttpFilters, (*hcm.HttpFilter).GetName)...).Contains("istio.stats"), false)
	assert.Equal(t, notApp.Tracing.Provider == nil, true)
}

func TestWaypointRequestAuth(t *testing.T) {
	// jwks mostly from https://datatracker.ietf.org/doc/html/rfc7517#appendix-A.1
	requestAuthn := `apiVersion: security.istio.io/v1
kind: RequestAuthentication
metadata:
  name: jwt-on-waypoint
  namespace: default
spec:
  targetRefs:
  - group: networking.istio.io
    kind: ServiceEntry
    name: app
  jwtRules:
  - issuer: "example.ietf.org"
    jwks: |
          {"keys":
            [
              {"kty":"EC",
              "crv":"P-256",
              "x":"MKBCTNIcKUSDii11ySs3526iDZ8AiTo7Tu6KPAqv7D4",
              "y":"4Etl6SRW2YiLUrN5vfvVHuhp7x8PxltmWWlbbM4IFyM",
              "use":"enc",
              "kid":"1"}
            ]
          }`
	notSelectedAppServiceEntry := `apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: not-app
  namespace: default
  labels:
    istio.io/use-waypoint: waypoint
spec:
  hosts: [not-app.com]
  addresses: [2.3.4.5]
  ports:
  - number: 80
    name: http
    protocol: HTTP
  resolution: STATIC
  workloadSelector:
    labels:
      app: app`
	d, proxy := setupWaypointTest(t,
		waypointGateway, waypointSvc, waypointInstance,
		appServiceEntry, notSelectedAppServiceEntry, requestAuthn)

	l := xdstest.ExtractListener("main_internal", d.Listeners(proxy))

	app := xdstest.ExtractHTTPConnectionManager(t,
		xdstest.ExtractFilterChain(model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "http", "app.com", 80), l))
	assert.Equal(t, sets.New(slices.Map(app.HttpFilters, (*hcm.HttpFilter).GetName)...).Contains("envoy.filters.http.jwt_authn"), true)

	// assert not-app.com has not gotten config from the req authn
	notApp := xdstest.ExtractHTTPConnectionManager(t,
		xdstest.ExtractFilterChain(model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "http", "not-app.com", 80), l))
	assert.Equal(t, sets.New(slices.Map(notApp.HttpFilters, (*hcm.HttpFilter).GetName)...).Contains("envoy.filters.http.jwt_authn"), false)
}

func TestWaypointRequestAuthRemoteJWKSCluster(t *testing.T) {
	test.SetForTest(t, &features.JwksFetchMode, jwt.Envoy)
	requestAuthn := `apiVersion: security.istio.io/v1
kind: RequestAuthentication
metadata:
  name: jwt-on-waypoint
  namespace: default
spec:
  targetRefs:
  - group: networking.istio.io
    kind: ServiceEntry
    name: app
  jwtRules:
  - issuer: example.ietf.org
    jwksUri: http://jwks.example.com/jwks`
	jwksServiceEntry := `apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: jwks
  namespace: default
spec:
  hosts: [jwks.example.com]
  ports:
  - number: 80
    name: http
    protocol: HTTP
  resolution: DNS`
	d, proxy := setupWaypointTest(t,
		waypointGateway, waypointSvc, waypointInstance,
		appServiceEntry, jwksServiceEntry, requestAuthn)

	clusters := xdstest.ExtractClusters(d.Clusters(proxy))
	assert.Equal(t, clusters["outbound|80||jwks.example.com"] != nil, true)
}

func TestCrossNamespaceWaypointRequestAuth(t *testing.T) {
	// jwks mostly from https://datatracker.ietf.org/doc/html/rfc7517#appendix-A.1
	requestAuthn := `apiVersion: security.istio.io/v1
kind: RequestAuthentication
metadata:
  name: jwt-on-waypoint
  namespace: app
spec:
  targetRefs:
  - group: networking.istio.io
    kind: ServiceEntry
    name: app
  jwtRules:
  - issuer: "example.ietf.org"
    jwks: |
          {"keys":
            [
              {"kty":"EC",
              "crv":"P-256",
              "x":"MKBCTNIcKUSDii11ySs3526iDZ8AiTo7Tu6KPAqv7D4",
              "y":"4Etl6SRW2YiLUrN5vfvVHuhp7x8PxltmWWlbbM4IFyM",
              "use":"enc",
              "kid":"1"}
            ]
          }`
	waypointSvc := `apiVersion: v1
kind: Service
metadata:
  labels:
    gateway.istio.io/managed: istio.io-mesh-controller
    gateway.networking.k8s.io/gateway-name: waypoint
    istio.io/gateway-name: waypoint
  name: waypoint
  namespace: default
spec:
  clusterIP: 3.0.0.0
  ports:
  - appProtocol: hbone
    name: mesh
    port: 15008
  selector:
    gateway.networking.k8s.io/gateway-name: waypoint`

	waypointInstance := `apiVersion: networking.istio.io/v1
kind: WorkloadEntry
metadata:
  name: waypoint-a
  namespace: default
spec:
  address: 3.0.0.1
  labels:
    gateway.networking.k8s.io/gateway-name: waypoint`

	waypointGateway := `apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: waypoint
  namespace: default
spec:
  gatewayClassName: waypoint
  listeners:
    - name: mesh
      port: 15008
      protocol: HBONE
      allowedRoutes:
        namespaces:
          from: All
status:
  addresses:
  - type: Hostname
    value: waypoint.default.svc.cluster.local`

	appServiceEntry := `apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: app
  namespace: app
  labels:
    istio.io/use-waypoint: waypoint
    istio.io/use-waypoint-namespace: default
spec:
  hosts: [app.com]
  addresses: [1.2.3.4]
  ports:
  - number: 80
    name: http
    protocol: HTTP
  resolution: STATIC
  workloadSelector:
    labels:
      app: app`
	notSelectedAppServiceEntry := `apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: not-app
  namespace: app
  labels:
    istio.io/use-waypoint: waypoint
    istio.io/use-waypoint-namespace: default
spec:
  hosts: [not-app.com]
  addresses: [2.3.4.5]
  ports:
  - number: 80
    name: http
    protocol: HTTP
  resolution: STATIC
  workloadSelector:
    labels:
      app: app`

	d, proxy := setupWaypointTest(t,
		waypointGateway, waypointSvc, waypointInstance,
		appServiceEntry, notSelectedAppServiceEntry, requestAuthn)

	var app, notApp *hcm.HttpConnectionManager
	retry.UntilSuccessOrFail(t, func() error {
		l := xdstest.ExtractListener("main_internal", d.Listeners(proxy))
		if l == nil {
			return fmt.Errorf("listener not found")
		}

		appFc := xdstest.ExtractFilterChain(model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "http", "app.com", 80), l)
		if appFc == nil {
			return fmt.Errorf("app filter chain not found")
		}
		app = xdstest.ExtractHTTPConnectionManager(t, appFc)
		if app == nil {
			return fmt.Errorf("app hcm not found")
		}

		notAppFc := xdstest.ExtractFilterChain(model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "http", "not-app.com", 80), l)
		if notAppFc == nil {
			return fmt.Errorf("notApp filter chain not found")
		}
		notApp = xdstest.ExtractHTTPConnectionManager(t, notAppFc)
		if notApp == nil {
			return fmt.Errorf("notApp hcm not found")
		}
		return nil
	}, retry.Timeout(time.Second*10))

	assert.Equal(t, sets.New(slices.Map(app.HttpFilters, (*hcm.HttpFilter).GetName)...).Contains("envoy.filters.http.jwt_authn"), true)

	// assert not-app.com has not gotten config from the req authn
	assert.Equal(t, sets.New(slices.Map(notApp.HttpFilters, (*hcm.HttpFilter).GetName)...).Contains("envoy.filters.http.jwt_authn"), false)
}

func TestIngressUseWaypoint(t *testing.T) {
	test.SetForTest(t, &features.EnableHBONESend, true)
	test.SetForTest(t, &features.EnableAmbientMultiNetwork, false)
	test.SetForTest(t, &features.FilterGatewayClusterConfig, false)
	d, _ := setupWaypointTest(t,
		waypointGateway,
		waypointSvc,
		appPod, appPodNoMesh,
		waypointInstance, appWorkloadEntry,
		appServiceEntry)
	for _, adapter := range []bool{false, true} {
		t.Run(fmt.Sprintf("adapter=%t", adapter), func(t *testing.T) {
			ingressProxy := d.SetupProxy(&model.Proxy{
				Type: model.Router, ConfigNamespace: "default",
				IPAddresses: []string{"3.0.0.3"},
				Metadata: &model.NodeMetadata{
					EnableHBONEConnectWait: model.StringBool(adapter),
				},
			})
			transportName := "envoy.transport_sockets.internal_upstream"
			if adapter {
				transportName = util.HBONEOriginationAdapterTransport
			}
			eps := slices.Sort(xdstest.ExtractLoadAssignments(d.Endpoints(ingressProxy))["outbound|80||app.com"])
			// Preserve the service VIP as CONNECT authority and the waypoint as outer peer.
			assert.Equal(t, eps, []string{"connect_originate;1.2.3.4:80;3.0.0.1:15008"})
			clusters := xdstest.ExtractClusters(d.Clusters(ingressProxy))
			c := clusters["outbound|80||app.com"]
			if c == nil || clusters["connect_originate"] == nil {
				t.Fatal("missing service or outer HBONE cluster")
			}
			found := false
			for _, match := range c.TransportSocketMatches {
				if match.Name == "hbone" {
					found = true
					assert.Equal(t, match.TransportSocket.Name, transportName)
				}
			}
			assert.Equal(t, found, true)
			assert.Equal(t, c.GetUpstreamConfig().GetName() == util.HBONEConnectWaitPool, adapter)
			assert.Equal(t, c.LoadBalancingPolicy == nil, true)
			listeners := d.Listeners(ingressProxy)
			assert.Equal(t, xdstest.ExtractListener("connect_originate", listeners) != nil, true)
		})
	}
}

// TestWaypointDNSClustersWithoutEndpoints checks that a DNS or DNS_ROUND_ROBIN
// ServiceEntry bound to a waypoint, whose workloadSelector matches no workloads,
// does not crash istiod during CDS generation. Its inbound-vip clusters should be
// omitted. When a WorkloadEntry provides endpoints, the clusters should be built
// with the expected DNS cluster type.
func TestWaypointDNSClustersWithoutEndpoints(t *testing.T) {
	for _, resolution := range []struct {
		name        string
		clusterType clusterv3.Cluster_DiscoveryType
	}{
		{"DNS", clusterv3.Cluster_STRICT_DNS},
		{"DNS_ROUND_ROBIN", clusterv3.Cluster_LOGICAL_DNS},
	} {
		for _, withEndpoints := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/endpoints=%t", resolution.name, withEndpoints), func(t *testing.T) {
				serviceEntry := strings.Replace(appServiceEntry, "resolution: STATIC", "resolution: "+resolution.name, 1)
				serviceEntry = strings.Replace(serviceEntry, "    protocol: HTTP", `    protocol: HTTP
  - number: 443
    name: tls
    protocol: TLS
  - number: 8080
    name: auto
    protocol: ""`, 1)
				configs := []string{waypointGateway, waypointSvc, waypointInstance, serviceEntry}
				if withEndpoints {
					configs = append(configs, appWorkloadEntry)
				}
				d, proxy := setupWaypointTest(t, configs...)
				clusters := xdstest.ExtractClusters(d.Clusters(proxy))
				assert.Equal(t, clusters["main_internal"] != nil, true)
				for _, port := range []struct {
					number int
					subset string
				}{
					{80, "http"},
					{443, "tcp"},
					{8080, "http"},
					{8080, "tcp"},
				} {
					name := model.BuildSubsetKey(model.TrafficDirectionInboundVIP, port.subset, "app.com", port.number)
					c := clusters[name]
					assert.Equal(t, c != nil, withEndpoints, name)
					if withEndpoints {
						assert.Equal(t, c.GetType(), resolution.clusterType, name)
						assert.Equal(t, len(c.GetLoadAssignment().GetEndpoints()) > 0, true, name)
					}
				}
			})
		}
	}
}

func TestWaypointClusterWithDynamicDNS(t *testing.T) {
	g := NewWithT(t)
	dynamicDNSServiceEntry := `apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: wildcard-service-entry
  namespace: default
  labels:
    istio.io/use-waypoint: waypoint
    istio.io/use-waypoint-namespace: default
spec:
  hosts: ["*.domain.com"]
  ports:
  - number: 80
    name: http
    protocol: HTTP
  resolution: DYNAMIC_DNS`
	d, p := setupWaypointTest(t,
		waypointGateway,
		waypointSvc,
		waypointInstance,
		dynamicDNSServiceEntry)

	clusters := xdstest.ExtractClusters(d.Clusters(p))
	cluster := clusters["inbound-vip|80|http|*.domain.com"]
	g.Expect(cluster).NotTo(BeNil())
	g.Expect(cluster.TransportSocket.GetTypedConfig().TypeUrl).
		To(Equal("type.googleapis.com/envoy.extensions.transport_sockets.internal_upstream.v3.InternalUpstreamTransport"))
	clusterType := cluster.ClusterDiscoveryType.(*clusterv3.Cluster_ClusterType)
	g.Expect(clusterType).NotTo(BeNil())
	g.Expect(clusterType.ClusterType.GetTypedConfig().TypeUrl).
		To(Equal("type.googleapis.com/envoy.extensions.clusters.dynamic_forward_proxy.v3.ClusterConfig"))
	po := cluster.TypedExtensionProtocolOptions["envoy.extensions.upstreams.http.v3.HttpProtocolOptions"]
	g.Expect(po).To(BeNil())
}

func TestWaypointClusterDNSConnectStrategyHappyEyeballs(t *testing.T) {
	g := NewWithT(t)
	DNSConnectStrategyServiceEntry := `apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: race-target
  namespace: default
  labels:
    istio.io/use-waypoint: waypoint
    istio.io/use-waypoint-namespace: default
  annotations:
    istio.io/connect-strategy: RACE_FIRST_TCP_CONNECT
spec:
  hosts: ["sql.example.com"]
  ports:
  - number: 1433
    name: tcp-sql
    protocol: TCP
  resolution: DNS`
	d, p := setupWaypointTest(t,
		waypointGateway,
		waypointSvc,
		waypointInstance,
		DNSConnectStrategyServiceEntry)

	clusters := xdstest.ExtractClusters(d.Clusters(p))
	c := clusters["inbound-vip|1433|tcp|sql.example.com"]
	g.Expect(c).NotTo(BeNil(), "expected inbound-vip cluster for sql.example.com")
	g.Expect(c.DnsLookupFamily).To(Equal(clusterv3.Cluster_ALL),
		"connect strategy RACE_FIRST_TCP_CONNECT should set DnsLookupFamily=ALL for happy eyeballs")
	g.Expect(c.GetType()).To(Equal(clusterv3.Cluster_LOGICAL_DNS), "connect strategy RACE_FIRST_TCP_CONNECT should be a LOGICAL_DNS cluster")
}

func TestWaypointClusterWithDynamicDNSWithoutWaypoint(t *testing.T) {
	g := NewWithT(t)
	dynamicDNSServiceEntry := `apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: wildcard-service-entry
  namespace: default
spec:
  hosts: ["*.domain.com"]
  ports:
  - number: 80
    name: http
    protocol: HTTP
  resolution: DYNAMIC_DNS`
	d, p := setupWaypointTest(t,
		waypointGateway,
		waypointSvc,
		waypointInstance,
		dynamicDNSServiceEntry)

	clusters := xdstest.ExtractClusters(d.Clusters(p))
	var clusterNames []string
	for _, c := range clusters {
		clusterNames = append(clusterNames, c.Name)
	}
	g.Expect(len(clusterNames)).To(Equal(4))
	g.Expect(clusterNames).To(ContainElements([]string{
		"connect_originate",
		"outbound|15008||waypoint.default.svc.cluster.local",
		"main_internal",
		"encap",
	}))
}

func TestWaypointClusterWithDynamicDNSAndTLSOrigination(t *testing.T) {
	g := NewWithT(t)
	dynamicDNSServiceEntry := `apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: wildcard-service-entry
  namespace: default
  labels:
    istio.io/use-waypoint: waypoint
    istio.io/use-waypoint-namespace: default
spec:
  hosts: ["*.domain.com"]
  ports:
  - number: 80
    name: outbound-tls-1
    protocol: HTTP
  - number: 81
    name: outbound-tls-2
    protocol: HTTP
  resolution: DYNAMIC_DNS`
	// TODO(jaellio): Also set trust bundle
	destinationRule := `apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata:
  name: domain-tls
  namespace: default
spec:
  host: "*.domain.com"
  trafficPolicy:
    tls:
      mode: SIMPLE`
	d, p := setupWaypointTest(t,
		waypointGateway,
		waypointSvc,
		waypointInstance,
		dynamicDNSServiceEntry,
		destinationRule)

	clusters := xdstest.ExtractClusters(d.Clusters(p))
	tlsCluster1 := clusters["inbound-vip|80|http|*.domain.com"]
	g.Expect(tlsCluster1).ToNot(BeNil())
	g.Expect(tlsCluster1.TransportSocket.GetTypedConfig().TypeUrl).
		To(Equal("type.googleapis.com/envoy.extensions.transport_sockets.internal_upstream.v3.InternalUpstreamTransport"))
	tlsCluster2 := clusters["inbound-vip|81|http|*.domain.com"]
	g.Expect(tlsCluster2).ToNot(BeNil())
	g.Expect(tlsCluster2.TransportSocket.GetTypedConfig().TypeUrl).
		To(Equal("type.googleapis.com/envoy.extensions.transport_sockets.internal_upstream.v3.InternalUpstreamTransport"))
	// Here we make sure we add validation of SAN for the upstream
	// connections generated by the DFP cluster. That's required by
	// DFP clusters when `allow_insecure_cluster_options` is false.
	po := tlsCluster1.TypedExtensionProtocolOptions["envoy.extensions.upstreams.http.v3.HttpProtocolOptions"]
	g.Expect(po).NotTo(BeNil())
	var httpOptions upstream.HttpProtocolOptions
	err := po.UnmarshalTo(&httpOptions)
	g.Expect(err).To(BeNil())

	g.Expect(httpOptions.UpstreamHttpProtocolOptions.AutoSni).To(BeTrue())
	g.Expect(httpOptions.UpstreamHttpProtocolOptions.AutoSanValidation).To(BeTrue())
}

func TestWaypointFiltersWithDynamicDns(t *testing.T) {
	g := NewWithT(t)
	dynamicDNSServiceEntry := `apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: wildcard-service-entry
  namespace: default
  labels:
    istio.io/use-waypoint: waypoint
    istio.io/use-waypoint-namespace: default
spec:
  hosts: ["*.domain.com"]
  ports:
  - number: 80
    name: http-1
    protocol: HTTP
  - number: 8080
    name: http-2
    protocol: HTTP
  resolution: DYNAMIC_DNS`
	d, p := setupWaypointTest(t,
		waypointGateway,
		waypointSvc,
		waypointInstance,
		dynamicDNSServiceEntry)

	listeners := make(map[string]*listenerv3.Listener)
	for _, l := range d.Listeners(p) {
		listeners[l.Name] = l
	}

	// Making sure the filter chains are there
	mainInternalListener := listeners["main_internal"]
	g.Expect(mainInternalListener).NotTo(BeNil())
	filterChainNames := xdstest.ExtractFilterChainNames(mainInternalListener)
	g.Expect(filterChainNames).To(ContainElements(
		"inbound-vip|80|http|*.domain.com",
		"inbound-vip|8080|http|*.domain.com",
	))

	// Making sure the virtual host matches the wildcarded domain
	// so malicious apps can't exploit the Host header.
	filterChain := xdstest.ExtractFilterChain("inbound-vip|80|http|*.domain.com", mainInternalListener)
	httpConnMngr := xdstest.ExtractHTTPConnectionManager(t, filterChain)
	g.Expect(httpConnMngr).NotTo(BeNil())
	routeConfig := httpConnMngr.GetRouteConfig()
	virtualHosts := xdstest.ExtractVirtualHosts(routeConfig)
	g.Expect(virtualHosts["*.domain.com"]).To(Equal([]string{
		"inbound-vip|80|http|*.domain.com",
	}))

	// Make sure we have the DFP filter in place
	var dfpFilter *hcm.HttpFilter
	for _, f := range httpConnMngr.HttpFilters {
		if f.Name == "envoy.filters.http.dynamic_forward_proxy" {
			dfpFilter = f
		}
	}
	g.Expect(dfpFilter).NotTo(BeNil())
	g.Expect(dfpFilter.GetTypedConfig().TypeUrl).To(Equal("type.googleapis.com/envoy.extensions.filters.http.dynamic_forward_proxy.v3.FilterConfig"))
}

func TestWaypointDynamicDNSVirtualHostDomains(t *testing.T) {
	serviceEntry := `apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: wildcard-service-entry
  namespace: default
  labels:
    istio.io/use-waypoint: waypoint
    istio.io/use-waypoint-namespace: default
spec:
  hosts: ["*.domain.com"]
  ports:
  - number: 80
    name: http-1
    protocol: HTTP
  - number: 8080
    name: http-2
    protocol: HTTP
  resolution: DYNAMIC_DNS`
	virtualService := `apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: wildcard-virtual-service
  namespace: default
spec:
  hosts: ["*.domain.com"]
  http:
  - timeout: 5s
    route:
    - destination:
        host: "*.domain.com"`

	for name, configs := range map[string][]string{
		"default route":   {serviceEntry},
		"virtual service": {serviceEntry, virtualService},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			d, p := setupWaypointTest(t, append([]string{waypointGateway, waypointSvc, waypointInstance}, configs...)...)
			mainInternal := xdstest.ExtractListener("main_internal", d.Listeners(p))
			g.Expect(mainInternal).NotTo(BeNil())

			for _, port := range []string{"80", "8080"} {
				chain := xdstest.ExtractFilterChain("inbound-vip|"+port+"|http|*.domain.com", mainInternal)
				vhosts := xdstest.ExtractHTTPConnectionManager(t, chain).GetRouteConfig().GetVirtualHosts()
				g.Expect(vhosts).To(HaveLen(1))
				g.Expect(vhosts[0].Domains).To(Equal([]string{"*.domain.com", "*.domain.com:" + port}))
			}
		})
	}
}

func TestWaypointDynamicDNSTargetPort(t *testing.T) {
	test.SetForTest(t, &features.EnableWildcardHostServiceEntriesForTLS, true)
	serviceEntry := `apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: wildcard-service-entry
  namespace: default
  labels:
    istio.io/use-waypoint: waypoint
    istio.io/use-waypoint-namespace: default
spec:
  hosts: ["*.domain.com"]
  ports:
  - number: 80
    name: http
    protocol: HTTP
    targetPort: 18080
  - number: 443
    name: tls
    protocol: TLS
    targetPort: 8443
  - number: 8080
    name: http-same
    protocol: HTTP
    targetPort: 8080
  - number: 9090
    name: http-unset
    protocol: HTTP
  resolution: DYNAMIC_DNS`
	g := NewWithT(t)
	d, p := setupWaypointTest(t, waypointGateway, waypointSvc, waypointInstance, serviceEntry)
	mainInternal := xdstest.ExtractListener("main_internal", d.Listeners(p))
	g.Expect(mainInternal).NotTo(BeNil())
	chain := func(port string) *listenerv3.FilterChain {
		c := xdstest.ExtractFilterChain("inbound-vip|"+port+"|http|*.domain.com", mainInternal)
		if c == nil {
			c = xdstest.ExtractFilterChain("inbound-vip|"+port+"|tcp|*.domain.com", mainInternal)
		}
		g.Expect(c).NotTo(BeNil())
		return c
	}
	filter := func(c *listenerv3.FilterChain, name string) *listenerv3.Filter {
		found := slices.FindFunc(c.Filters, func(f *listenerv3.Filter) bool { return f.Name == name })
		if found == nil {
			return nil
		}
		return *found
	}

	for port, override := range map[string]string{"80": "18080", "8080": "", "9090": ""} {
		c := chain(port)
		names, _ := xdstest.ExtractFilterNames(t, c)
		g.Expect(names).NotTo(ContainElement("dynamic_dns_target_port"))
		cm := xdstest.ExtractHTTPConnectionManager(t, c)
		// The Host header is not modified.
		g.Expect(cm.GetStripMatchingHostPort()).To(BeFalse())
		g.Expect(slices.FindFunc(cm.GetHttpFilters(), func(f *hcm.HttpFilter) bool { return f.Name == "dynamic_dns_target_port" })).NotTo(BeNil())

		route := cm.GetRouteConfig().GetVirtualHosts()[0].GetRoutes()[0]
		cfg := route.GetTypedPerFilterConfig()["dynamic_dns_target_port"]
		if override == "" {
			g.Expect(cfg).To(BeNil())
			continue
		}
		g.Expect(cfg).NotTo(BeNil())
		wrapper := xdstest.UnmarshalAny[routev3.FilterConfig](t, cfg)
		g.Expect(wrapper.GetIsOptional()).To(BeTrue())
		values := xdstest.UnmarshalAny[sfshttp.Config](t, wrapper.GetConfig()).GetOnRequestHeaders()
		g.Expect(values).To(HaveLen(2))
		g.Expect(values[1].GetObjectKey()).To(Equal("envoy.upstream.dynamic_port"))
		g.Expect(values[1].GetFormatString().GetTextFormatSource().GetInlineString()).To(Equal(override))
	}

	sni := xdstest.UnmarshalAny[snidfp.FilterConfig](t, filter(chain("443"), wellknown.SNIDynamicForwardProxy).GetTypedConfig())
	g.Expect(sni.GetPortValue()).To(Equal(uint32(8443)))
}

func TestWaypointPeerMetadataFilters(t *testing.T) {
	testCases := []struct {
		name                                string
		enableAmbientMultiNetwork           bool
		enableAmbientBaggage                bool
		expectedDownstreamDiscoveryMethods  []string
		expectedDownstreamPropagationMethod string
		expectedUpstreamDiscoveryMethods    []string
		expectedClusterFilters              []string
		expectedConnectFilters              []string
		expectedInnerConnectFilters         []string
	}{
		{
			name:                                "single network ambient uses workload_discovery",
			enableAmbientMultiNetwork:           false,
			enableAmbientBaggage:                false,
			expectedDownstreamDiscoveryMethods:  []string{"workload_discovery"},
			expectedDownstreamPropagationMethod: "",
			expectedUpstreamDiscoveryMethods:    []string{"workload_discovery"},
			expectedClusterFilters:              []string{},
			expectedConnectFilters:              []string{wellknown.TCPProxy},
			expectedInnerConnectFilters:         nil,
		},
		{
			name:                                "ENABLE_AMBIENT_MULTI_NETWORK=true, ENABLE_AMBIENT_BAGGAGE=false",
			enableAmbientMultiNetwork:           true,
			enableAmbientBaggage:                false,
			expectedDownstreamDiscoveryMethods:  []string{"workload_discovery"},
			expectedDownstreamPropagationMethod: "",
			expectedUpstreamDiscoveryMethods:    []string{"workload_discovery"},
			expectedClusterFilters:              []string{},
			expectedConnectFilters:              []string{"envoy.filters.network.tcp_proxy"},
			expectedInnerConnectFilters:         []string{"propagate_endpoint_metadata", wellknown.TCPProxy},
		},
		{
			name:                                "single network ambient uses baggage",
			enableAmbientMultiNetwork:           false,
			enableAmbientBaggage:                true,
			expectedDownstreamDiscoveryMethods:  []string{"baggage", "workload_discovery"},
			expectedDownstreamPropagationMethod: "baggage",
			expectedUpstreamDiscoveryMethods:    []string{"workload_discovery", "upstream_filter_state"},
			expectedClusterFilters:              []string{"upstream_hbone_peer_metadata"},
			expectedConnectFilters:              []string{"upstream_hbone_peer_metadata", wellknown.TCPProxy},
			expectedInnerConnectFilters:         nil,
		},
		{
			name:                                "multi-network ambient uses baggage",
			enableAmbientMultiNetwork:           true,
			enableAmbientBaggage:                true,
			expectedDownstreamDiscoveryMethods:  []string{"baggage", "workload_discovery"},
			expectedDownstreamPropagationMethod: "baggage",
			expectedUpstreamDiscoveryMethods:    []string{"workload_discovery", "upstream_filter_state"},
			expectedClusterFilters:              []string{"upstream_hbone_peer_metadata"},
			expectedConnectFilters:              []string{"upstream_hbone_peer_metadata", wellknown.TCPProxy},
			expectedInnerConnectFilters:         []string{"propagate_endpoint_metadata", "upstream_hbone_peer_metadata", "envoy.filters.network.tcp_proxy"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			test.SetForTest(t, &features.EnableAmbientMultiNetwork, tc.enableAmbientMultiNetwork)
			test.SetForTest(t, &features.EnableAmbientWaypointMultiNetwork, tc.enableAmbientMultiNetwork)
			test.SetForTest(t, &features.EnableAmbientBaggage, tc.enableAmbientBaggage)

			d, proxy := setupWaypointTest(t,
				waypointGateway,
				waypointSvc,
				waypointInstance,
				appServiceEntry)

			connectTerminateListener := xdstest.ExtractListener("connect_terminate", d.Listeners(proxy))
			g.Expect(connectTerminateListener).NotTo(BeNil())

			connectTerminateHCM := xdstest.ExtractHTTPConnectionManager(t,
				xdstest.ExtractFilterChain("default", connectTerminateListener))
			g.Expect(connectTerminateHCM).NotTo(BeNil(), "connect_terminate HCM should exist")

			// testing downstream first
			{
				var downstreamMetadataFilter *hcm.HttpFilter
				for _, f := range connectTerminateHCM.HttpFilters {
					if f.Name == "waypoint_downstream_peer_metadata" {
						downstreamMetadataFilter = f
						break
					}
				}
				g.Expect(downstreamMetadataFilter).NotTo(BeNil())

				typedStruct := &udpa.TypedStruct{}
				err := downstreamMetadataFilter.GetTypedConfig().UnmarshalTo(typedStruct)
				g.Expect(err).NotTo(HaveOccurred())

				g.Expect(typedStruct.TypeUrl).To(Equal("type.googleapis.com/io.istio.http.peer_metadata.Config"))

				downstreamDiscovery := typedStruct.Value.Fields["downstream_discovery"].GetListValue()
				g.Expect(downstreamDiscovery).NotTo(BeNil())
				g.Expect(len(downstreamDiscovery.Values)).To(BeNumerically("==", len(tc.expectedDownstreamDiscoveryMethods)))

				var discoveryMethods []string
				for _, v := range downstreamDiscovery.Values {
					for key := range v.GetStructValue().GetFields() {
						discoveryMethods = append(discoveryMethods, key)
					}
				}
				for _, expectedDiscoveryMethod := range tc.expectedDownstreamDiscoveryMethods {
					g.Expect(discoveryMethods).To(ContainElement(expectedDiscoveryMethod))
				}

				sharedWithUpstream := typedStruct.Value.Fields["shared_with_upstream"].GetBoolValue()
				g.Expect(sharedWithUpstream).To(BeTrue())

				if tc.expectedDownstreamPropagationMethod != "" {
					downstreamPropagation := typedStruct.Value.Fields["downstream_propagation"].GetListValue()
					g.Expect(downstreamPropagation).NotTo(BeNil())
					g.Expect(len(downstreamPropagation.Values)).To(BeNumerically("==", 1))

					propagationMethod := downstreamPropagation.Values[0].GetStructValue()
					g.Expect(propagationMethod).NotTo(BeNil())
					_, hasExpectedPropagationMethod := propagationMethod.Fields[tc.expectedDownstreamPropagationMethod]
					g.Expect(hasExpectedPropagationMethod).To(BeTrue())
				} else {
					downstreamPropagation := typedStruct.Value.Fields["downstream_propagation"].GetListValue()
					g.Expect(downstreamPropagation).To(BeNil())
				}
			}

			// Now we're going to test upstream
			{
				listeners := make(map[string]*listenerv3.Listener)
				for _, l := range d.Listeners(proxy) {
					listeners[l.Name] = l
				}

				// Making sure the filter chains are there
				mainInternalListener := listeners["main_internal"]
				filterChain := xdstest.ExtractFilterChain("inbound-vip|80|http|app.com", mainInternalListener)
				g.Expect(filterChain).NotTo(BeNil())
				httpConnMngr := xdstest.ExtractHTTPConnectionManager(t, filterChain)
				var upstreamMetadataFilter *hcm.HttpFilter
				for _, f := range httpConnMngr.HttpFilters {
					if f.Name == "waypoint_upstream_peer_metadata" {
						upstreamMetadataFilter = f
						break
					}
				}
				g.Expect(upstreamMetadataFilter).NotTo(BeNil())

				typedStruct := &udpa.TypedStruct{}
				err := upstreamMetadataFilter.GetTypedConfig().UnmarshalTo(typedStruct)
				g.Expect(err).NotTo(HaveOccurred())

				g.Expect(typedStruct.TypeUrl).To(Equal("type.googleapis.com/io.istio.http.peer_metadata.Config"))

				upstreamDiscovery := typedStruct.Value.Fields["upstream_discovery"].GetListValue()
				g.Expect(upstreamDiscovery).NotTo(BeNil())
				g.Expect(len(upstreamDiscovery.Values)).To(BeNumerically("==", len(tc.expectedUpstreamDiscoveryMethods)))

				var discoveryMethods []string
				for _, v := range upstreamDiscovery.Values {
					for key := range v.GetStructValue().GetFields() {
						discoveryMethods = append(discoveryMethods, key)
					}
				}
				for _, expectedDiscoveryMethod := range tc.expectedUpstreamDiscoveryMethods {
					g.Expect(discoveryMethods).To(ContainElement(expectedDiscoveryMethod))
				}
				// No upstream propagation expected

				c := xdstest.ExtractCluster("inbound-vip|80|http|app.com", d.Clusters(proxy))
				g.Expect(c).NotTo(BeNil())
				g.Expect(xdstest.ExtractClusterFilterNames(c.Filters)).To(HaveExactElements(tc.expectedClusterFilters))

				if tc.expectedConnectFilters == nil {
					g.Expect(listeners).NotTo(HaveKey("connect_originate"))
				} else {
					g.Expect(listeners).To(HaveKey("connect_originate"))
					l := listeners["connect_originate"]
					fc := xdstest.ExtractFilterChain("", l)
					g.Expect(fc).NotTo(BeNil())
					fs, _ := xdstest.ExtractFilterNames(t, fc)
					g.Expect(fs).To(HaveExactElements(tc.expectedConnectFilters))
				}

				if tc.expectedInnerConnectFilters == nil {
					g.Expect(listeners).NotTo(HaveKey("inner_connect_originate"))
				} else {
					g.Expect(listeners).To(HaveKey("inner_connect_originate"))
					l := listeners["inner_connect_originate"]
					fc := xdstest.ExtractFilterChain("", l)
					g.Expect(fc).NotTo(BeNil())
					fs, _ := xdstest.ExtractFilterNames(t, fc)
					g.Expect(fs).To(HaveExactElements(tc.expectedInnerConnectFilters))
				}
			}
		})
	}
}

func TestWaypointMultipleVirtualServices(t *testing.T) {
	// Test that multiple VirtualServices targeting the same host at a waypoint
	// have all their routes merged into the inbound VirtualHost.
	vs1 := `apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: vs-route-a
  namespace: default
spec:
  hosts: [app.com]
  http:
  - match:
    - uri:
        prefix: /route-a
    route:
    - destination:
        host: app.com
        port:
          number: 80
`
	vs2 := `apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: vs-route-b
  namespace: default
spec:
  hosts: [app.com]
  http:
  - match:
    - uri:
        prefix: /route-b
    route:
    - destination:
        host: app.com
        port:
          number: 80
`
	d, proxy := setupWaypointTest(t,
		waypointGateway, waypointSvc, waypointInstance,
		appServiceEntry, appWorkloadEntry,
		vs1, vs2)

	l := xdstest.ExtractListener("main_internal", d.Listeners(proxy))
	fc := xdstest.ExtractFilterChain(model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "http", "app.com", 80), l)
	hcmCfg := xdstest.ExtractHTTPConnectionManager(t, fc)
	routeConfig := hcmCfg.GetRouteConfig()

	// Collect all route prefixes across all virtual hosts
	var prefixes []string
	for _, vh := range routeConfig.GetVirtualHosts() {
		for _, r := range vh.Routes {
			if prefix := r.GetMatch().GetPrefix(); prefix != "" {
				prefixes = append(prefixes, prefix)
			}
		}
	}
	// Both VS routes must be present — prior to the fix, only the first VS's routes appeared
	assert.Equal(t, sets.New(prefixes...).Contains("/route-a"), true)
	assert.Equal(t, sets.New(prefixes...).Contains("/route-b"), true)
}

func TestWaypointSharedHostname(t *testing.T) {
	const vipA, vipB = "240.240.0.31", "240.240.0.30"
	gateway := strings.Replace(waypointGateway, "      protocol: HBONE\n", `      protocol: HBONE
      allowedRoutes:
        namespaces:
          from: All
`, 1)
	serviceEntry := func(name, ns, hostname, vip, exportTo, endpoint, ports string) string {
		return fmt.Sprintf(`apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: %s
  namespace: %s
  labels:
    istio.io/use-waypoint: waypoint
    istio.io/use-waypoint-namespace: default
spec:
  exportTo: ["%s"]
  hosts: [%s]
  addresses: [%s]
  location: MESH_EXTERNAL
  ports: [%s]
  resolution: STATIC
  endpoints: [{address: %s}]
`, name, ns, exportTo, hostname, vip, ports, endpoint)
	}
	const (
		tls     = "{name: https, number: 443, protocol: TLS}"
		tlsAlt  = "{name: https-alt, number: 8443, protocol: TLS}"
		http    = "{name: http, number: 80, protocol: HTTP}"
		svcHost = "dup.ns-a.svc.cluster.local"
	)
	kubeService := `apiVersion: v1
kind: Service
metadata:
  name: dup
  namespace: ns-a
  labels:
    istio.io/use-waypoint: waypoint
    istio.io/use-waypoint-namespace: default
spec:
  clusterIP: 240.240.0.31
  ports: [{name: tls, port: 443}]
`
	virtualService := `apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: route
  namespace: %s
spec:
  exportTo: ["."]
  hosts: [dup.example.com]
  http:
  - route:
    - destination: {host: dup.example.com, port: {number: 80}}
`

	cases := []struct {
		name    string
		configs []string
		// want maps each address and port to the endpoints its traffic must reach.
		want map[string][]string
	}{
		{
			name: "not exported",
			configs: []string{
				serviceEntry("external", "ns-a", "dup.example.com", vipA, ".", "10.9.9.1", tls),
				serviceEntry("external", "ns-b", "dup.example.com", vipB, ".", "10.9.9.2", tls),
			},
			want: map[string][]string{vipA + ":443": {"10.9.9.1:443"}, vipB + ":443": {"10.9.9.2:443"}},
		},
		{
			// One is not exported, one is exported, and one is in the namespace of the waypoint.
			name: "three namespaces",
			configs: []string{
				serviceEntry("external", "ns-a", "dup.example.com", vipA, ".", "10.9.9.1", tls),
				serviceEntry("external", "ns-b", "dup.example.com", vipB, "*", "10.9.9.2", tls),
				serviceEntry("external", "default", "dup.example.com", "240.240.0.32", "*", "10.9.9.3", tls),
			},
			want: map[string][]string{
				vipA + ":443": {"10.9.9.1:443"}, vipB + ":443": {"10.9.9.2:443"}, "240.240.0.32:443": {"10.9.9.3:443"},
			},
		},
		{
			name: "exported to all",
			configs: []string{
				serviceEntry("external", "ns-a", "dup.example.com", vipA, "*", "10.9.9.1", tls),
				serviceEntry("external", "ns-b", "dup.example.com", vipB, "*", "10.9.9.2", tls),
			},
			want: map[string][]string{vipA + ":443": {"10.9.9.1:443"}, vipB + ":443": {"10.9.9.2:443"}},
		},
		{
			name: "different ports",
			configs: []string{
				serviceEntry("external", "ns-a", "dup.example.com", vipA, "*", "10.9.9.1", tls+", "+tlsAlt),
				serviceEntry("external", "ns-b", "dup.example.com", vipB, "*", "10.9.9.2", tls),
			},
			want: map[string][]string{
				vipA + ":443": {"10.9.9.1:443"}, vipA + ":8443": {"10.9.9.1:8443"}, vipB + ":443": {"10.9.9.2:443"},
			},
		},
		{
			name: "Service and ServiceEntry",
			configs: []string{
				kubeService,
				serviceEntry("external", "ns-b", svcHost, vipB, "*", "10.9.9.2", tls),
			},
			want: map[string][]string{vipA + ":443": nil, vipB + ":443": {"10.9.9.2:443"}},
		},
		{
			name: "routes to the shared hostname",
			configs: []string{
				serviceEntry("external", "ns-a", "dup.example.com", vipA, "*", "10.9.9.1", http),
				serviceEntry("external", "ns-b", "dup.example.com", vipB, "*", "10.9.9.2", http),
				fmt.Sprintf(virtualService, "ns-a"),
				fmt.Sprintf(virtualService, "ns-b"),
			},
			want: map[string][]string{vipA + ":80": {"10.9.9.1:80"}, vipB + ":80": {"10.9.9.2:80"}},
		},
		{
			name: "same namespace",
			configs: []string{
				serviceEntry("external-1", "ns-a", "dup.example.com", vipA, "*", "10.9.9.1", tls),
				serviceEntry("external-2", "ns-a", "dup.example.com", vipA, "*", "10.9.9.2", tls),
			},
			want: map[string][]string{vipA + ":443": {"10.9.9.1:443", "10.9.9.2:443"}},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			d, proxy := setupWaypointTest(t, append([]string{gateway, waypointSvc, waypointInstance}, tt.configs...)...)
			// The services are listed in random order, so generate more than once.
			for range 20 {
				l := xdstest.ExtractListener("main_internal", d.Listeners(proxy))
				chains := map[string]*listenerv3.FilterChain{}
				for _, fc := range l.FilterChains {
					assert.Equal(t, chains[fc.Name] == nil, true, "duplicate filter chain "+fc.Name)
					chains[fc.Name] = fc
				}
				clusters := sets.New[string]()
				for _, c := range d.Clusters(proxy) {
					assert.Equal(t, clusters.InsertContains(c.Name), false, "duplicate cluster "+c.Name)
				}
				endpoints := xdstest.ExtractLoadAssignments(d.Endpoints(proxy))

				got := map[string][]string{}
				for addr, chain := range vipFilterChains(t, l) {
					fc := chains[chain]
					if fc == nil {
						t.Fatalf("%s uses unknown filter chain %q", addr, chain)
					}
					var target string
					if tcp := xdstest.ExtractTCPProxy(t, fc); tcp != nil {
						target = tcp.GetCluster()
					} else {
						target = xdstest.ExtractHTTPConnectionManager(t, fc).GetRouteConfig().VirtualHosts[0].Routes[0].GetRoute().GetCluster()
					}
					assert.Equal(t, clusters.Contains(target), true, "missing cluster "+target)
					got[addr] = endpoints[target]
				}
				assert.Equal(t, len(got), len(tt.want))
				for addr, want := range tt.want {
					eps, f := got[addr]
					assert.Equal(t, f, true, "no filter chain for "+addr)
					assert.Equal(t, slices.Sort(eps), want)
				}
			}
		})
	}
}

// Only a waypoint can use a cluster name to select a service by namespace, and only a service that it serves. The
// node type and labels come from the proxy, so they do not let it read a service that its namespace cannot see.
// Other proxies are limited to their sidecar scope.
func TestWaypointNamespacedClusterOtherProxies(t *testing.T) {
	const shared, public = "dup.example.com", "public.example.com"
	gateway := strings.Replace(waypointGateway, "      protocol: HBONE\n", `      protocol: HBONE
      allowedRoutes:
        namespaces:
          from: All
`, 1)
	serviceEntry := func(name, ns, hostname, vip, exportTo, labels string) string {
		return fmt.Sprintf(`apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: %s
  namespace: %s
  labels: {%s}
spec:
  exportTo: ["%s"]
  hosts: [%s]
  addresses: [%s]
  location: MESH_EXTERNAL
  ports: [{name: https, number: 443, protocol: TLS}]
  resolution: STATIC
  endpoints: [{address: 10.9.9.1}]
`, name, ns, labels, exportTo, hostname, vip)
	}
	d, waypoint := setupWaypointTest(t, gateway, waypointSvc, waypointInstance,
		serviceEntry("bound", "ns-a", shared, "240.240.0.31", ".",
			"istio.io/use-waypoint: waypoint, istio.io/use-waypoint-namespace: default"),
		serviceEntry("hidden", "ns-c", shared, "240.240.0.30", ".", ""),
		serviceEntry("public", "ns-c", public, "240.240.0.32", "*", ""))
	push := d.PushContext()
	// namespaceOf returns the namespace of the service that the proxy gets for a cluster name with a namespace.
	namespaceOf := func(proxy *model.Proxy, namespace string, hostname host.Name) string {
		svc := endpoints.ServiceForCluster(proxy, push, model.TrafficDirectionInboundVIP, model.BuildWaypointHostname(namespace, hostname))
		if svc == nil {
			return ""
		}
		return svc.Attributes.Namespace
	}

	assert.Equal(t, namespaceOf(waypoint, "ns-a", shared), "ns-a")
	assert.Equal(t, namespaceOf(waypoint, "ns-c", shared), "")
	assert.Equal(t, namespaceOf(waypoint, "ns-c", public), "")

	// No service is bound to a proxy that only claims to be a waypoint.
	claimed := d.SetupProxy(&model.Proxy{Type: model.Waypoint, ConfigNamespace: "ns-b"})
	assert.Equal(t, namespaceOf(claimed, "ns-a", shared), "")
	assert.Equal(t, namespaceOf(claimed, "ns-c", shared), "")
	assert.Equal(t, namespaceOf(claimed, "ns-c", public), "")

	// A proxy is not the waypoint if it has the waypoint's services but is not in their namespace, or in none.
	assert.Equal(t, len(waypoint.ServiceTargets) > 0, true)
	waypointNamespace := waypoint.ConfigNamespace
	for _, namespace := range []string{"ns-b", ""} {
		waypoint.ConfigNamespace = namespace
		assert.Equal(t, namespaceOf(waypoint, "ns-a", shared), "")
	}
	waypoint.ConfigNamespace = waypointNamespace
	assert.Equal(t, namespaceOf(waypoint, "ns-a", shared), "ns-a")

	// An east-west gateway is not bound to services. It only gets the services exported to its namespace.
	eastWest := d.SetupProxy(&model.Proxy{
		Type:            model.Waypoint,
		ConfigNamespace: "ns-b",
		Labels:          map[string]string{label.GatewayManaged.Name: constants.ManagedGatewayEastWestControllerLabel},
	})
	assert.Equal(t, namespaceOf(eastWest, "ns-a", shared), "")
	assert.Equal(t, namespaceOf(eastWest, "ns-c", shared), "")
	assert.Equal(t, namespaceOf(eastWest, "ns-c", public), "ns-c")

	sidecar := d.SetupProxy(&model.Proxy{ConfigNamespace: "ns-b"})
	assert.Equal(t, namespaceOf(sidecar, "ns-a", shared), "")
	assert.Equal(t, namespaceOf(sidecar, "ns-c", shared), "")
}

// An east-west gateway serves every global service, and a proxy is one by its own labels. A cluster name must not
// let it select a global service that is not exported to its namespace.
func TestEastWestGatewayNamespacedCluster(t *testing.T) {
	test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
	const hostname = "db.ns-a.svc.cluster.local"
	c := joinYaml(`apiVersion: v1
kind: Namespace
metadata:
  name: ns-a
`, `apiVersion: v1
kind: Service
metadata:
  name: db
  namespace: ns-a
  annotations:
    networking.istio.io/exportTo: "."
spec:
  clusterIP: 240.240.0.40
  ports: [{name: tcp, port: 8080}]
`)
	mc := mesh.DefaultMeshConfig()
	mc.ServiceScopeConfigs = []*meshconfig.MeshConfig_ServiceScopeConfigs{{Scope: meshconfig.MeshConfig_ServiceScopeConfigs_GLOBAL}}
	d := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{ConfigString: c, KubernetesObjectString: c, MeshConfig: mc})
	eastWest := func(namespace string) *model.Proxy {
		return d.SetupProxy(&model.Proxy{
			Type:            model.Waypoint,
			ConfigNamespace: namespace,
			Labels:          map[string]string{label.GatewayManaged.Name: constants.ManagedGatewayEastWestControllerLabel},
		})
	}
	push := d.PushContext()
	cluster := model.BuildWaypointHostname("ns-a", hostname)

	other := eastWest("ns-b")
	// The service is global, so it is one of the services of an east-west gateway in any namespace.
	served := slices.Map(push.ServicesForWaypoint(model.WaypointKeyForNetworkGatewayProxy(other)), func(si *model.ServiceInfo) string {
		return si.Service.Namespace + "/" + si.Service.Hostname
	})
	assert.Equal(t, slices.Contains(served, "ns-a/"+hostname), true)
	assert.Equal(t, endpoints.ServiceForCluster(other, push, model.TrafficDirectionInboundVIP, cluster), nil)

	same := eastWest("ns-a")
	got := endpoints.ServiceForCluster(same, push, model.TrafficDirectionInboundVIP, cluster)
	assert.Equal(t, got != nil && got.Attributes.Namespace == "ns-a", true)
}

// The canonical service of a hostname keeps the cluster names without a namespace, and the others always have one.
func TestWaypointCanonicalClusterNames(t *testing.T) {
	const hostname = "dup.example.com"
	gateway := strings.Replace(waypointGateway, "      protocol: HBONE\n", `      protocol: HBONE
      allowedRoutes:
        namespaces:
          from: All
`, 1)
	serviceEntry := func(ns, created, endpoint string, bound bool) string {
		labels := ""
		if bound {
			labels = "istio.io/use-waypoint: waypoint, istio.io/use-waypoint-namespace: default"
		}
		return fmt.Sprintf(`apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: external
  namespace: %s
  creationTimestamp: "%s"
  labels: {%s}
spec:
  exportTo: ["."]
  hosts: [dup.example.com]
  location: MESH_EXTERNAL
  ports: [{name: https, number: 443, protocol: TLS}]
  resolution: STATIC
  endpoints: [{address: %s}]
`, ns, created, labels, endpoint)
	}
	const older, newer = "2026-01-01T00:00:00Z", "2026-02-01T00:00:00Z"
	plain := model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "tcp", hostname, 443)
	namespaced := func(ns string) string {
		return model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "tcp", model.BuildWaypointHostname(ns, hostname), 443)
	}
	cases := []struct {
		name     string
		disabled bool
		configs  []string
		// want maps each cluster of the hostname to its endpoints.
		want map[string][]string
	}{
		{
			name:    "the oldest is canonical",
			configs: []string{serviceEntry("ns-a", older, "10.9.9.1", true), serviceEntry("ns-b", newer, "10.9.9.2", true)},
			want:    map[string][]string{plain: {"10.9.9.1:443"}, namespaced("ns-b"): {"10.9.9.2:443"}},
		},
		{
			name:    "the namespace does not decide",
			configs: []string{serviceEntry("ns-a", newer, "10.9.9.1", true), serviceEntry("ns-b", older, "10.9.9.2", true)},
			want:    map[string][]string{namespaced("ns-a"): {"10.9.9.1:443"}, plain: {"10.9.9.2:443"}},
		},
		{
			// The canonical service is not exported to the waypoint.
			name:    "canonical alone",
			configs: []string{serviceEntry("ns-a", older, "10.9.9.1", true)},
			want:    map[string][]string{plain: {"10.9.9.1:443"}},
		},
		{
			// The canonical service is not bound to the waypoint. The names do not depend on what else is bound.
			name:    "not canonical alone",
			configs: []string{serviceEntry("ns-a", older, "10.9.9.1", false), serviceEntry("ns-b", newer, "10.9.9.2", true)},
			want:    map[string][]string{namespaced("ns-b"): {"10.9.9.2:443"}},
		},
		{
			name:     "disabled",
			disabled: true,
			configs:  []string{serviceEntry("ns-a", older, "10.9.9.1", true), serviceEntry("ns-b", newer, "10.9.9.2", true)},
			// One of the two services is served, and it is not exported to the waypoint.
			want: map[string][]string{plain: nil},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			test.SetForTest(t, &features.EnableAmbientWaypointCanonicalServices, !tt.disabled)
			d, proxy := setupWaypointTest(t, append([]string{gateway, waypointSvc, waypointInstance}, tt.configs...)...)
			// The services are listed in random order, so generate more than once.
			for range 20 {
				endpoints := xdstest.ExtractLoadAssignments(d.Endpoints(proxy))
				got := map[string][]string{}
				for _, c := range d.Clusters(proxy) {
					if strings.HasSuffix(c.Name, hostname) && strings.Contains(c.Name, "|tcp|") {
						got[c.Name] = slices.Sort(endpoints[c.Name])
					}
				}
				assert.Equal(t, got, tt.want)
			}
		})
	}
}

// vipFilterChains returns the filter chain name used for each "address:port" in the listener's IP matcher.
func vipFilterChains(t *testing.T, l *listenerv3.Listener) map[string]string {
	t.Helper()
	root := l.FilterChainMatcher
	if root.GetMatcherTree().GetExactMatchMap() != nil {
		// With multi-network, hostnames are matched first and addresses are the fallback.
		root = root.GetOnNoMatch().GetMatcher()
	}
	ips := xdstest.UnmarshalAny[matcher.IPMatcher](t, root.GetMatcherTree().GetCustomMatch().GetTypedConfig())
	out := map[string]string{}
	for _, rm := range ips.GetRangeMatchers() {
		for port, onMatch := range rm.GetOnMatch().GetMatcher().GetMatcherTree().GetExactMatchMap().GetMap() {
			chain := xdstest.UnmarshalAny[wrapperspb.StringValue](t, onMatch.GetAction().GetTypedConfig()).GetValue()
			for _, r := range rm.GetRanges() {
				out[r.GetAddressPrefix()+":"+port] = chain
			}
		}
	}
	return out
}

func setupWaypointTest(t *testing.T, configs ...string) (*xds.FakeDiscoveryServer, *model.Proxy) {
	return setupWaypointTestWithOptions(t, xds.FakeOptions{}, configs...)
}

func setupWaypointTestWithOptions(t *testing.T, opts xds.FakeOptions, configs ...string) (*xds.FakeDiscoveryServer, *model.Proxy) {
	test.SetForTest(t, &features.EnableDualStack, true)
	test.SetForTest(t, &features.EnableIngressWaypointRouting, true)
	c := joinYaml(configs...)
	mc := mesh.DefaultMeshConfig()
	mc.ExtensionProviders = append(mc.ExtensionProviders, &meshconfig.MeshConfig_ExtensionProvider{
		Name: "otel",
		Provider: &meshconfig.MeshConfig_ExtensionProvider_Opentelemetry{
			// Pointing to the waypoint is silly, we just need some valid service to point to and it exists
			Opentelemetry: &meshconfig.MeshConfig_ExtensionProvider_OpenTelemetryTracingProvider{Service: "waypoint.default.svc.cluster.local", Port: 15008},
		},
	})
	// Ambient controller needs objects as kube, so apply to both
	opts.ConfigString = c
	opts.KubernetesObjectString = c
	opts.MeshConfig = mc
	d := xds.NewFakeDiscoveryServer(t, opts)
	proxy := d.SetupProxy(&model.Proxy{
		Type:            model.Waypoint,
		ConfigNamespace: "default",
		Labels: map[string]string{
			label.IoK8sNetworkingGatewayGatewayName.Name: "waypoint",
			label.GatewayManaged.Name:                    constants.ManagedGatewayMeshControllerLabel,
		},
		IPAddresses: []string{"3.0.0.1"}, // match the WE
	})
	return d, proxy
}

func joinYaml(s ...string) string {
	return strings.Join(s, "\n---\n")
}

func TestIngressGatewayListenersAndClustersMultiNetwork(t *testing.T) {
	// Ingress gateway service with network label
	ingressGatewaySvc := `apiVersion: v1
kind: Service
metadata:
  name: istio-ingressgateway
  namespace: istio-system
  labels:
    istio: ingressgateway
    topology.istio.io/network: network-1
spec:
  type: LoadBalancer
  ports:
  - name: http
    port: 80
    targetPort: 8080
`

	// Gateway resource for ingress
	ingressGateway := `apiVersion: networking.istio.io/v1
kind: Gateway
metadata:
  name: my-gateway
  namespace: istio-system
spec:
  selector:
    istio: ingressgateway
  servers:
  - port:
      number: 80
      name: http
      protocol: HTTP
    hosts:
    - "*.example.com"
`

	cases := []struct {
		name            string
		enableHBONESend bool
		expect2HBONE    bool
	}{
		{
			name:            "2HBONE listeners and clusters present when HBONESend enabled",
			enableHBONESend: true,
			expect2HBONE:    true,
		},
		{
			name:            "no 2HBONE listeners and clusters when HBONESend disabled",
			enableHBONESend: false,
			expect2HBONE:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Set feature flags before creating discovery server
			test.SetForTest(t, &features.MultiNetworkGatewayAPI, true)
			test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
			test.SetForTest(t, &features.EnableAmbientIngressMultiNetwork, true)
			test.SetForTest(t, &features.EnableHBONESend, tc.enableHBONESend)

			c := joinYaml(ingressGatewaySvc, ingressGateway)
			mc := mesh.DefaultMeshConfig()
			d := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{
				ConfigString:           c,
				KubernetesObjectString: c,
				MeshConfig:             mc,
			})

			// Create an ingress gateway proxy (Router type)
			proxy := d.SetupProxy(&model.Proxy{
				Type:            model.Router,
				ConfigNamespace: "istio-system",
				Labels: map[string]string{
					"istio":                    "ingressgateway",
					label.TopologyNetwork.Name: "network-1",
				},
				IPAddresses: []string{"10.0.0.1"},
				Metadata: &model.NodeMetadata{
					Labels: map[string]string{
						"istio":                    "ingressgateway",
						label.TopologyNetwork.Name: "network-1",
					},
				},
			})

			listeners := d.Listeners(proxy)
			clusters := d.Clusters(proxy)

			listenerNames := []string{}
			for _, l := range listeners {
				listenerNames = append(listenerNames, l.Name)
			}

			clusterNames := []string{}
			for _, c := range clusters {
				clusterNames = append(clusterNames, c.Name)
			}

			expectedListeners := []string{"inner_connect_originate", "outer_connect_originate"}
			expectedClusters := []string{"inner_connect_originate", "outer_connect_originate"}

			g := NewWithT(t)
			if tc.expect2HBONE {
				g.Expect(listenerNames).To(ContainElements(expectedListeners))
				g.Expect(clusterNames).To(ContainElements(expectedClusters))
			} else {
				g.Expect(listenerNames).ToNot(ContainElements(expectedListeners))
				g.Expect(clusterNames).ToNot(ContainElements(expectedClusters))
			}
		})
	}
}

func TestWaypointScopedAddressPush(t *testing.T) {
	d, _ := setupWaypointTest(t,
		waypointGateway, waypointSvc, waypointInstance, appServiceEntry)

	ads := d.ConnectADS().WithType(v3.ListenerType).
		WithID("waypoint~3.0.0.1~waypoint-pod.default~default.svc.cluster.local")
	ads.RequestResponseAck(t, nil)

	// Workload churn unrelated to any waypoint (pods scaling, nodes recycling, ...) only
	// produces Address updates; the waypoint's config doesn't reference it, so its
	// listeners must not be rebuilt.
	clienttest.NewWriter[*networkingclient.WorkloadEntry](t, d.KubeClient()).Create(&networkingclient.WorkloadEntry{
		ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "default"},
		Spec:       networking.WorkloadEntry{Address: "9.9.9.9"},
	})
	ads.ExpectNoResponse(t)

	// A service attaching to this waypoint arrives through the same Address update path and
	// must still trigger a listener rebuild.
	clienttest.NewWriter[*networkingclient.ServiceEntry](t, d.KubeClient()).Create(&networkingclient.ServiceEntry{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "app2",
			Namespace: "default",
			Labels:    map[string]string{label.IoIstioUseWaypoint.Name: "waypoint"},
		},
		Spec: networking.ServiceEntry{
			Hosts:      []string{"app2.com"},
			Addresses:  []string{"1.2.3.5"},
			Ports:      []*networking.ServicePort{{Number: 80, Name: "http", Protocol: "HTTP"}},
			Resolution: networking.ServiceEntry_STATIC,
		},
	})
	ads.ExpectResponse(t)
}

// TestWaypointScopedRulePush verifies that a DestinationRule or VirtualService edit only pushes to the waypoints
// that route the rule's host.
func TestWaypointScopedRulePush(t *testing.T) {
	inNamespace := func(config, ns, ip string) string {
		r := strings.NewReplacer("namespace: default", "namespace: "+ns, "3.0.0.", ip, "app.com", "app."+ns+".com",
			"1.2.3.4", "1.2.3.5", "waypoint.default.svc", "waypoint."+ns+".svc")
		return r.Replace(config)
	}
	other := func(config string) string { return inNamespace(config, "other", "3.0.1.") }
	setup := func(t *testing.T) (*xds.FakeDiscoveryServer, *xdsAdsPair) {
		// The debounce merges the several events of one change into a single push.
		d, _ := setupWaypointTestWithOptions(t, xds.FakeOptions{DebounceTime: 20 * time.Millisecond},
			waypointGateway, waypointSvc, waypointInstance, appServiceEntry,
			other(waypointGateway), other(waypointSvc), other(waypointInstance), other(appServiceEntry))
		connect := func(id string) *xdsAds {
			ads := d.ConnectADS().WithType(v3.ClusterType).WithID(id)
			ads.RequestResponseAck(t, nil)
			return ads
		}
		return d, &xdsAdsPair{
			local: connect("waypoint~3.0.0.1~waypoint-pod.default~default.svc.cluster.local"),
			other: connect("waypoint~3.0.1.1~waypoint-pod.other~other.svc.cluster.local"),
		}
	}
	rule := func(kind config.GroupVersionKind, ns string) config.Config {
		host := "app." + ns + ".com"
		if ns == "default" {
			host = "app.com"
		}
		meta := config.Meta{GroupVersionKind: kind, Name: "rule", Namespace: ns}
		if kind == gvk.DestinationRule {
			return config.Config{Meta: meta, Spec: &networking.DestinationRule{
				Host: host, Subsets: []*networking.Subset{{Name: "v1", Labels: map[string]string{"version": "v1"}}},
			}}
		}
		return config.Config{Meta: meta, Spec: &networking.VirtualService{
			Hosts: []string{host},
			Http:  []*networking.HTTPRoute{{Route: []*networking.HTTPRouteDestination{{Destination: &networking.Destination{Host: host}}}}},
		}}
	}

	for _, kind := range []config.GroupVersionKind{gvk.DestinationRule, gvk.VirtualService} {
		t.Run(kind.Kind, func(t *testing.T) {
			t.Run("filtered", func(t *testing.T) {
				d, ads := setup(t)
				create := func(ns string) func() {
					return func() {
						if _, err := d.Store().Create(rule(kind, ns)); err != nil {
							t.Fatal(err)
						}
					}
				}
				edit := func() {
					edited := d.Store().Get(kind, "rule", "default").DeepCopy()
					if kind == gvk.DestinationRule {
						spec := edited.Spec.(*networking.DestinationRule)
						spec.Subsets = append(spec.Subsets, &networking.Subset{Name: "v2", Labels: map[string]string{"version": "v2"}})
					} else {
						edited.Spec.(*networking.VirtualService).Http[0].Retries = &networking.HTTPRetry{Attempts: 3}
					}
					if _, err := d.Store().Update(edited); err != nil {
						t.Fatal(err)
					}
				}
				remove := func() {
					if err := d.Store().Delete(kind, "rule", "default", nil); err != nil {
						t.Fatal(err)
					}
				}
				steps := []struct {
					name     string
					change   func()
					pushed   func(*xdsAdsPair) *xdsAds
					unpushed func(*xdsAdsPair) *xdsAds
				}{
					{"create", create("default"), func(p *xdsAdsPair) *xdsAds { return p.local }, func(p *xdsAdsPair) *xdsAds { return p.other }},
					{"create other", create("other"), func(p *xdsAdsPair) *xdsAds { return p.other }, func(p *xdsAdsPair) *xdsAds { return p.local }},
					{"edit", edit, func(p *xdsAdsPair) *xdsAds { return p.local }, func(p *xdsAdsPair) *xdsAds { return p.other }},
					// The deleted rule's hosts are unknown, so other waypoints may be pushed.
					{"delete", remove, func(p *xdsAdsPair) *xdsAds { return p.local }, nil},
				}
				for _, step := range steps {
					step.change()
					step.pushed(ads).ExpectResponse(t)
					if step.unpushed != nil {
						step.unpushed(ads).ExpectNoResponse(t)
					}
				}
			})
			t.Run("unfiltered", func(t *testing.T) {
				test.SetForTest(t, &features.FilterWaypointConfig, false)
				d, ads := setup(t)
				if _, err := d.Store().Create(rule(kind, "default")); err != nil {
					t.Fatal(err)
				}
				ads.local.ExpectResponse(t)
				ads.other.ExpectResponse(t)
			})
		})
	}
}

type (
	xdsAds     = pilotxds.AdsTest
	xdsAdsPair struct{ local, other *xdsAds }
)

// TestWaypointDeltaClustersRouteToNonWaypointService verifies that a VirtualService-only delta push
// adds the waypoint's outbound cluster for a backend that a new route references, and removes it
// when the route is deleted. The route does not change the set of visible services, so the delta
// must reconcile against the waypoint's route-referenced services rather than the sidecar scope diff.
func TestWaypointDeltaClustersRouteToNonWaypointService(t *testing.T) {
	// Mesh routes are only indexed by the services they attach to when waypoints are enabled.
	test.SetForTest(t, &features.EnableAmbientWaypoints, true)
	backendServiceEntry := `apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: backend
  namespace: default
spec:
  hosts: [backend.com]
  addresses: [1.2.3.5]
  ports:
  - number: 80
    name: http
    protocol: HTTP
  resolution: STATIC
`
	vs := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "app-to-backend",
			Namespace:        "default",
		},
		Spec: &networking.VirtualService{
			Hosts: []string{"app.com"},
			Http: []*networking.HTTPRoute{{
				Route: []*networking.HTTPRouteDestination{{
					Destination: &networking.Destination{Host: "backend.com", Port: &networking.PortSelector{Number: 80}},
				}},
			}},
		},
	}
	vsKey := sets.New(model.ConfigKey{Kind: kind.VirtualService, Name: vs.Name, Namespace: vs.Namespace})
	backendCluster := model.BuildSubsetKey(model.TrafficDirectionOutbound, "", "backend.com", 80)
	// Clusters the waypoint always has, independent of routes. These must never be removed by the
	// outbound reconciliation.
	alwaysPresent := []string{
		model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "http", "app.com", 80),
		"main_internal",
		"encap",
		"connect_originate",
	}

	d, proxy := setupWaypointTest(t,
		waypointGateway, waypointSvc, waypointInstance,
		appServiceEntry, appWorkloadEntry, backendServiceEntry)

	// Recompute the push context and the proxy's scope after a config change, so that
	// PrevSidecarScope is set like in a real push.
	repush := func(wantVirtualServices int) {
		retry.UntilOrFail(t, func() bool {
			return len(d.Env().VirtualServiceController.MergedVirtualServices()) == wantVirtualServices
		}, retry.Timeout(time.Second*5))
		pc := model.NewPushContext()
		pc.InitContext(d.Env(), nil, nil)
		d.Env().SetPushContext(pc)
		proxy.SetSidecarScope(pc)
	}
	clusterNames := func() sets.String {
		return sets.New(slices.Map(d.Clusters(proxy), (*clusterv3.Cluster).GetName)...)
	}

	watched := clusterNames()
	for _, c := range alwaysPresent {
		assert.Equal(t, watched.Contains(c), true)
	}
	assert.Equal(t, watched.Contains(backendCluster), false)

	// Add the route. The delta must add the backend's outbound cluster.
	if _, err := d.Store().Create(vs); err != nil {
		t.Fatal(err)
	}
	repush(1)
	clusters, removed, delta := d.DeltaClusters(proxy, vsKey, &model.WatchedResource{ResourceNames: watched})
	assert.Equal(t, delta, true)
	built := sets.New(slices.Map(clusters, (*clusterv3.Cluster).GetName)...)
	assert.Equal(t, built.Contains(backendCluster), true)
	for _, c := range alwaysPresent {
		assert.Equal(t, slices.Contains(removed, c), false)
	}
	// The delta result must match a full build.
	full := clusterNames()
	assert.Equal(t, sets.SortedList(watched.Union(built).DeleteAll(removed...)), sets.SortedList(full))

	// Remove the route. The delta must remove the backend's outbound cluster.
	watched = full
	if err := d.Store().Delete(gvk.VirtualService, vs.Name, vs.Namespace, nil); err != nil {
		t.Fatal(err)
	}
	repush(0)
	clusters, removed, delta = d.DeltaClusters(proxy, vsKey, &model.WatchedResource{ResourceNames: watched})
	assert.Equal(t, delta, true)
	assert.Equal(t, slices.Contains(removed, backendCluster), true)
	built = sets.New(slices.Map(clusters, (*clusterv3.Cluster).GetName)...)
	assert.Equal(t, built.Contains(backendCluster), false)
	for _, c := range alwaysPresent {
		assert.Equal(t, slices.Contains(removed, c), false)
	}
	full = clusterNames()
	assert.Equal(t, full.Contains(backendCluster), false)
	assert.Equal(t, sets.SortedList(watched.Union(built).DeleteAll(removed...)), sets.SortedList(full))
}

const (
	httpRBACTypeURL    = "type.googleapis.com/envoy.extensions.filters.http.rbac.v3.RBAC"
	networkRBACTypeURL = "type.googleapis.com/envoy.extensions.filters.network.rbac.v3.RBAC"
	hcmTypeURL         = "type.googleapis.com/envoy.extensions.filters.network.http_connection_manager.v3.HttpConnectionManager"
)

// rbacConfigs returns the JSON of every network and HTTP RBAC filter on the listener.
func rbacConfigs(t *testing.T, l *listenerv3.Listener) []string {
	t.Helper()
	if l == nil {
		t.Fatal("listener not found")
	}
	var out []string
	for _, fc := range l.GetFilterChains() {
		for _, f := range fc.GetFilters() {
			switch f.GetTypedConfig().GetTypeUrl() {
			case networkRBACTypeURL:
				out = append(out, xdstest.Dump(t, xdstest.UnmarshalAny[rbactcp.RBAC](t, f.GetTypedConfig())))
			case hcmTypeURL:
				for _, hf := range xdstest.UnmarshalAny[hcm.HttpConnectionManager](t, f.GetTypedConfig()).GetHttpFilters() {
					if hf.GetTypedConfig().GetTypeUrl() == httpRBACTypeURL {
						out = append(out, xdstest.Dump(t, xdstest.UnmarshalAny[rbachttp.RBAC](t, hf.GetTypedConfig())))
					}
				}
			}
		}
	}
	return out
}

// assertSourceIPMatching checks how RBAC filters for the source-ip policy match ipBlocks: using the peer IP in filter
// state on internal listeners, or the direct remote address otherwise.
func assertSourceIPMatching(t *testing.T, l *listenerv3.Listener, internal bool) {
	t.Helper()
	const policy = "source-ip"
	found := false
	for _, cfg := range rbacConfigs(t, l) {
		if !strings.Contains(cfg, policy) {
			continue
		}
		found = true
		usesPeerIP := strings.Contains(cfg, `"addressMatch"`) && strings.Contains(cfg, `"io.istio.peer_direct_remote_ip"`)
		usesDirect := strings.Contains(cfg, `"directRemoteIp"`)
		if internal && (!usesPeerIP || usesDirect) {
			t.Fatalf("%s: internal listener must match ipBlocks against the peer IP in filter state:\n%s", l.GetName(), cfg)
		}
		if !internal && (usesPeerIP || !usesDirect) {
			t.Fatalf("%s: listener must match ipBlocks against the direct remote address:\n%s", l.GetName(), cfg)
		}
		// remoteIpBlocks keep matching the remote address on every listener.
		if !strings.Contains(cfg, `"remoteIp"`) {
			t.Fatalf("%s: listener must match remoteIpBlocks against the remote address:\n%s", l.GetName(), cfg)
		}
	}
	if !found {
		t.Fatalf("%s: no RBAC filter enforces %s", l.GetName(), policy)
	}
}

// assertPeerIPFilterState checks that a CONNECT terminating listener stores the direct peer of the HBONE connection
// for the internal listener.
func assertPeerIPFilterState(t *testing.T, l *listenerv3.Listener) {
	t.Helper()
	if l == nil {
		t.Fatal("listener not found")
	}
	terminate := xdstest.Dump(t, l)
	if !strings.Contains(terminate, `"io.istio.peer_direct_remote_ip"`) ||
		!strings.Contains(terminate, `"%DOWNSTREAM_DIRECT_REMOTE_ADDRESS%"`) {
		t.Fatalf("%s does not store the peer address in filter state:\n%s", l.GetName(), terminate)
	}
}

const sourceIPPolicyRules = `  rules:
  - from:
    - source:
        ipBlocks: ["10.0.0.1", "2001:db8::/32"]
  - from:
    - source:
        notIpBlocks: ["10.0.0.2"]
  - from:
    - source:
        remoteIpBlocks: ["10.0.0.3"]
  - when:
    - key: source.ip
      notValues: ["10.0.0.4"]
`

// TestWaypointSourceIPAuthorization checks that ipBlocks on a waypoint match the peer that the HBONE terminating
// listener stores in filter state, as the direct remote address of main_internal is an internal Envoy address.
// See https://github.com/istio/istio/issues/62522.
func TestWaypointSourceIPAuthorization(t *testing.T) {
	for _, action := range []string{"ALLOW", "DENY"} {
		t.Run(action, func(t *testing.T) {
			policy := `apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: source-ip
  namespace: default
spec:
  targetRefs:
  - group: networking.istio.io
    kind: ServiceEntry
    name: app
  action: ` + action + "\n" + sourceIPPolicyRules
			d, proxy := setupWaypointTest(t,
				waypointGateway, waypointSvc, waypointInstance,
				appServiceEntry, policy)
			listeners := d.Listeners(proxy)

			assertSourceIPMatching(t, xdstest.ExtractListener("main_internal", listeners), true)
			assertPeerIPFilterState(t, xdstest.ExtractListener("connect_terminate", listeners))
		})
	}
}

// TestSidecarHBONESourceIPAuthorization checks that a sidecar matches ipBlocks against the peer in filter state on its
// HBONE internal listener, and against the direct remote address on its regular inbound listener.
func TestSidecarHBONESourceIPAuthorization(t *testing.T) {
	test.SetForTest(t, &features.EnableSidecarHBONEListening, true)
	policy := `apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: source-ip
  namespace: istio-system
spec:
  action: DENY
` + sourceIPPolicyRules
	d := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{ConfigString: policy})
	proxy := d.SetupProxy(&model.Proxy{Metadata: &model.NodeMetadata{EnableHBONE: true}})
	listeners := d.Listeners(proxy)

	assertSourceIPMatching(t, xdstest.ExtractListener("main_internal", listeners), true)
	assertSourceIPMatching(t, xdstest.ExtractListener(model.VirtualInboundListenerName, listeners), false)
	assertPeerIPFilterState(t, xdstest.ExtractListener("connect_terminate", listeners))
}

func TestWaypointConnectOriginateHasHTTP2Keepalive(t *testing.T) {
	g := NewWithT(t)
	d, p := setupWaypointTest(t, waypointGateway, waypointSvc, waypointInstance)

	clusters := xdstest.ExtractClusters(d.Clusters(p))
	c := clusters["connect_originate"]
	g.Expect(c).NotTo(BeNil())

	po := c.TypedExtensionProtocolOptions["envoy.extensions.upstreams.http.v3.HttpProtocolOptions"]
	g.Expect(po).NotTo(BeNil())
	var httpOptions upstream.HttpProtocolOptions
	g.Expect(po.UnmarshalTo(&httpOptions)).To(Succeed())

	keepalive := httpOptions.GetExplicitHttpConfig().GetHttp2ProtocolOptions().GetConnectionKeepalive()
	g.Expect(keepalive).NotTo(BeNil(), "connect_originate must send HTTP/2 PINGs to detect dead peers")
	g.Expect(keepalive.GetInterval().AsDuration()).To(Equal(10 * time.Second))
	g.Expect(keepalive.GetTimeout().AsDuration()).To(Equal(20 * time.Second))
}

func TestConnectOriginateTCPKeepalive(t *testing.T) {
	meshKeepalive := &networking.ConnectionPoolSettings_TCPSettings_TcpKeepalive{
		Probes:   3,
		Time:     durationpb.New(30 * time.Second),
		Interval: durationpb.New(5 * time.Second),
	}
	wantKeepalive := &core.TcpKeepalive{
		KeepaliveProbes:   wrapperspb.UInt32(3),
		KeepaliveTime:     wrapperspb.UInt32(30),
		KeepaliveInterval: wrapperspb.UInt32(5),
	}
	waypoint := func() *model.Proxy {
		return &model.Proxy{
			Type:            model.Waypoint,
			ConfigNamespace: "default",
			Labels: map[string]string{
				label.IoK8sNetworkingGatewayGatewayName.Name: "waypoint",
				label.GatewayManaged.Name:                    constants.ManagedGatewayMeshControllerLabel,
			},
			IPAddresses: []string{"3.0.0.1"},
		}
	}
	gateway := func() *model.Proxy {
		labels := map[string]string{
			"istio":                    "ingressgateway",
			label.TopologyNetwork.Name: "network-1",
		}
		return &model.Proxy{
			Type:            model.Router,
			ConfigNamespace: "istio-system",
			Labels:          labels,
			IPAddresses:     []string{"10.0.0.1"},
			Metadata:        &model.NodeMetadata{Labels: labels},
		}
	}
	eastWest := func() *model.Proxy {
		return &model.Proxy{
			Type:            model.Waypoint,
			ConfigNamespace: "istio-system",
			Labels: map[string]string{
				label.IoK8sNetworkingGatewayGatewayName.Name: "eastwest",
				label.GatewayManaged.Name:                    constants.ManagedGatewayEastWestControllerLabel,
				label.TopologyNetwork.Name:                   "network-1",
			},
			IPAddresses: []string{"10.0.0.2"},
		}
	}
	cases := []struct {
		name         string
		proxy        func() *model.Proxy
		configs      string
		tcpKeepalive *networking.ConnectionPoolSettings_TCPSettings_TcpKeepalive
		// clusters that own a TCP connection to the HBONE peer
		clusters []string
		want     *core.TcpKeepalive
	}{
		{
			name:         "waypoint with mesh keepalive",
			proxy:        waypoint,
			configs:      joinYaml(waypointGateway, waypointSvc, waypointInstance),
			tcpKeepalive: meshKeepalive,
			clusters:     []string{"connect_originate"},
			want:         wantKeepalive,
		},
		{
			name:     "waypoint without mesh keepalive",
			proxy:    waypoint,
			configs:  joinYaml(waypointGateway, waypointSvc, waypointInstance),
			clusters: []string{"connect_originate"},
			want:     nil,
		},
		{
			name:         "gateway with mesh keepalive",
			proxy:        gateway,
			tcpKeepalive: meshKeepalive,
			clusters:     []string{"connect_originate", "outer_connect_originate"},
			want:         wantKeepalive,
		},
		{
			name:     "gateway without mesh keepalive",
			proxy:    gateway,
			clusters: []string{"connect_originate", "outer_connect_originate"},
			want:     nil,
		},
		{
			name:         "east-west gateway with mesh keepalive",
			proxy:        eastWest,
			tcpKeepalive: meshKeepalive,
			clusters:     []string{"forward_inner_connect"},
			want:         wantKeepalive,
		},
		{
			name:     "east-west gateway without mesh keepalive",
			proxy:    eastWest,
			clusters: []string{"forward_inner_connect"},
			want:     nil,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			test.SetForTest(t, &features.EnableDualStack, true)
			test.SetForTest(t, &features.EnableIngressWaypointRouting, true)
			test.SetForTest(t, &features.MultiNetworkGatewayAPI, true)
			test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
			test.SetForTest(t, &features.EnableAmbientIngressMultiNetwork, true)
			test.SetForTest(t, &features.EnableHBONESend, true)

			mc := mesh.DefaultMeshConfig()
			mc.TcpKeepalive = tt.tcpKeepalive
			d := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{
				ConfigString:           tt.configs,
				KubernetesObjectString: tt.configs,
				MeshConfig:             mc,
			})
			clusters := xdstest.ExtractClusters(d.Clusters(d.SetupProxy(tt.proxy())))

			for _, name := range tt.clusters {
				c := clusters[name]
				if c == nil {
					t.Fatalf("cluster %s not found", name)
				}
				assert.Equal(t, c.GetUpstreamConnectionOptions().GetTcpKeepalive(), tt.want)
			}
			// The inner tunnel of double HBONE connects to an internal listener, so it never gets TCP keepalive.
			if c := clusters["inner_connect_originate"]; c != nil {
				assert.Equal(t, c.GetUpstreamConnectionOptions().GetTcpKeepalive(), nil)
			}
		})
	}
}
