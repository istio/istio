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
	"strings"
	"testing"

	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"

	"istio.io/api/label"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	v3 "istio.io/istio/pilot/pkg/xds/v3"
	"istio.io/istio/pilot/test/xds"
	"istio.io/istio/pilot/test/xdstest"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/sets"
)

// waypointEDS returns the endpoints for cluster from both the EDS generator and the endpoint
// builder, which look up the DestinationRule separately.
func waypointEDS(t *testing.T, d *xds.FakeDiscoveryServer, proxy *model.Proxy, cluster string) map[string][]string {
	t.Helper()
	w := &model.WatchedResource{TypeUrl: v3.EndpointType, ResourceNames: sets.New(cluster)}
	res, _, err := d.Discovery.Generators[v3.EndpointType].Generate(proxy, w, &model.PushRequest{Forced: true, Push: d.PushContext()})
	if err != nil {
		t.Fatal(err)
	}
	loads := make([]*endpoint.ClusterLoadAssignment, 0, len(res))
	for _, r := range res {
		cla := &endpoint.ClusterLoadAssignment{}
		if err := r.Resource.UnmarshalTo(cla); err != nil {
			t.Fatal(err)
		}
		loads = append(loads, cla)
	}
	return map[string][]string{
		"generator": slices.Sort(xdstest.ExtractLoadAssignments(loads)[cluster]),
		"builder":   slices.Sort(xdstest.ExtractLoadAssignments(d.Endpoints(proxy))[cluster]),
	}
}

// TestWaypointInboundVIPDestinationRule checks that waypoint EDS picks the same DestinationRule
// policy as CDS for inbound-vip clusters.
func TestWaypointInboundVIPDestinationRule(t *testing.T) {
	allEndpoints := []string{
		"1.1.1.3:80,[2001:20::3]:80",
		"connect_originate;1.1.1.1:80",
		"connect_originate;1.1.1.2:80",
	}
	httpCluster := model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "http", "app.com", 80)
	tcpCluster := model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "tcp", "app.com", 80)
	tcpServiceEntry := strings.ReplaceAll(appServiceEntry, "protocol: HTTP", "protocol: TCP")
	subsetNamed := func(name string) string {
		return `apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata:
  name: app
  namespace: default
spec:
  host: app.com
  subsets:
  - name: ` + name + `
    labels:
      unused: "true"
`
	}
	for _, tt := range []struct {
		name    string
		se      string
		dr      string
		cluster string
		want    []string
	}{
		{
			// waypoint inbound policy ignores workload selectors, so EDS must use the subset CDS was built from
			name: "workload selector matching waypoint",
			se:   appServiceEntry,
			dr: `apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata:
  name: app
  namespace: default
spec:
  host: app.com
  subsets:
  - name: v1
    labels:
      app: app
---
apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata:
  name: app-waypoint
  namespace: default
spec:
  host: app.com
  workloadSelector:
    matchLabels:
      gateway.networking.k8s.io/gateway-name: waypoint
  subsets:
  - name: v1
    labels:
      unused: "true"
`,
			cluster: model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "http/v1", "app.com", 80),
			want:    allEndpoints,
		},
		{
			name:    "default http cluster with subset named http",
			se:      appServiceEntry,
			dr:      subsetNamed("http"),
			cluster: httpCluster,
			want:    allEndpoints,
		},
		{
			name:    "subset named http still filters",
			se:      appServiceEntry,
			dr:      subsetNamed("http"),
			cluster: model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "http/http", "app.com", 80),
			want:    []string{},
		},
		{
			name:    "default tcp cluster with subset named tcp",
			se:      tcpServiceEntry,
			dr:      subsetNamed("tcp"),
			cluster: tcpCluster,
			want:    allEndpoints,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, proxy := setupWaypointTest(t,
				waypointGateway, waypointSvc, waypointInstance,
				appPod, appPodNoMesh, appWorkloadEntry, tt.se, tt.dr)
			if xdstest.ExtractClusters(d.Clusters(proxy))[tt.cluster] == nil {
				t.Fatalf("CDS missing cluster %s", tt.cluster)
			}
			for path, got := range waypointEDS(t, d, proxy, tt.cluster) {
				t.Run(path, func(t *testing.T) {
					if got == nil {
						got = []string{}
					}
					assert.Equal(t, got, tt.want)
				})
			}
		})
	}
}

// TestWaypointListenerDestinationRule checks that waypoint listeners resolve the DestinationRule
// for attached services as inbound, matching CDS, so workload selectors are ignored.
func TestWaypointListenerDestinationRule(t *testing.T) {
	vs := `apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: app
  namespace: default
spec:
  hosts: [app.com]
  http:
  - route:
    - destination:
        host: app.com
        port:
          number: 80
`
	dr := func(selected bool) string {
		sel := ""
		if selected {
			sel = `
  workloadSelector:
    matchLabels:
      gateway.networking.k8s.io/gateway-name: waypoint`
		}
		return `apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata:
  name: app
  namespace: default
spec:
  host: app.com` + sel + `
  trafficPolicy:
    loadBalancer:
      consistentHash:
        httpHeaderName: x-hash
    connectionPool:
      tcp:
        idleTimeout: 61s
`
	}
	httpChain := model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "http", "app.com", 80)
	tcpChain := model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "tcp", "app.com", 80)
	tcpServiceEntry := strings.ReplaceAll(appServiceEntry, "protocol: HTTP", "protocol: TCP")

	for _, tt := range []struct {
		name string
		dr   string
		// whether the DR traffic policy should be applied
		want bool
	}{
		{"catch-all applies", dr(false), true},
		{"workload selector matching waypoint is ignored", dr(true), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Run("http route hash", func(t *testing.T) {
				d, proxy := setupWaypointTest(t,
					waypointGateway, waypointSvc, waypointInstance,
					appPod, appWorkloadEntry, appServiceEntry, vs, tt.dr)
				l := xdstest.ExtractListener("main_internal", d.Listeners(proxy))
				fc := xdstest.ExtractFilterChain(httpChain, l)
				hcm := xdstest.ExtractHTTPConnectionManager(t, fc)
				hashed := false
				for _, vh := range hcm.GetRouteConfig().GetVirtualHosts() {
					for _, r := range vh.GetRoutes() {
						if len(r.GetRoute().GetHashPolicy()) > 0 {
							hashed = true
						}
					}
				}
				assert.Equal(t, hashed, tt.want)
			})
			t.Run("tcp idle timeout", func(t *testing.T) {
				d, proxy := setupWaypointTest(t,
					waypointGateway, waypointSvc, waypointInstance,
					appPod, appWorkloadEntry, tcpServiceEntry, tt.dr)
				l := xdstest.ExtractListener("main_internal", d.Listeners(proxy))
				fc := xdstest.ExtractFilterChain(tcpChain, l)
				tcpProxy := xdstest.ExtractTCPProxy(t, fc)
				assert.Equal(t, tcpProxy.GetIdleTimeout() != nil, tt.want)
			})
		})
	}
}

// TestWaypointDefaultRouteConsistentHash checks that the default inbound route (no VirtualService)
// gets a hash_policy matching the lb policy CDS picks for the cluster, including port-level
// overrides, which do not inherit from the destination-level policy.
func TestWaypointDefaultRouteConsistentHash(t *testing.T) {
	dr := func(trafficPolicy string) string {
		return `apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata:
  name: app
  namespace: default
spec:
  host: app.com
  trafficPolicy:
` + trafficPolicy
	}
	httpChain := model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "http", "app.com", 80)

	for _, tt := range []struct {
		name string
		dr   string
		want bool
	}{
		{
			name: "top-level hash",
			dr: dr(`    loadBalancer:
      consistentHash:
        httpHeaderName: x-hash`),
			want: true,
		},
		{
			name: "port-level hash",
			dr: dr(`    portLevelSettings:
    - port:
        number: 80
      loadBalancer:
        consistentHash:
          httpHeaderName: x-hash`),
			want: true,
		},
		{
			// port-level settings replace the destination-level policy, so CDS gets ROUND_ROBIN
			// for this port and the route must not hash
			name: "port-level override drops top-level hash",
			dr: dr(`    loadBalancer:
      consistentHash:
        httpHeaderName: x-hash
    portLevelSettings:
    - port:
        number: 80
      loadBalancer:
        simple: ROUND_ROBIN`),
			want: false,
		},
		{
			name: "port-level hash on another port",
			dr: dr(`    portLevelSettings:
    - port:
        number: 81
      loadBalancer:
        consistentHash:
          httpHeaderName: x-hash`),
			want: false,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, proxy := setupWaypointTest(t,
				waypointGateway, waypointSvc, waypointInstance,
				appPod, appWorkloadEntry, appServiceEntry, tt.dr)
			l := xdstest.ExtractListener("main_internal", d.Listeners(proxy))
			fc := xdstest.ExtractFilterChain(httpChain, l)
			hcm := xdstest.ExtractHTTPConnectionManager(t, fc)
			hashed := false
			for _, vh := range hcm.GetRouteConfig().GetVirtualHosts() {
				for _, r := range vh.GetRoutes() {
					if len(r.GetRoute().GetHashPolicy()) > 0 {
						hashed = true
					}
				}
			}
			assert.Equal(t, hashed, tt.want)
		})
	}
}

// TestEastWestGatewayInboundVIPDestinationRule checks that EDS resolves no DestinationRule for
// east-west gateway inbound-vip clusters, since CDS builds them without one.
func TestEastWestGatewayInboundVIPDestinationRule(t *testing.T) {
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
	// A minHealthPercent policy excludes unhealthy endpoints from EDS, so whether the rule is
	// applied is visible in the endpoint list.
	const dr = `apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata:
  name: app
  namespace: default
spec:
  host: app.default.svc.cluster.local
  trafficPolicy:
    outlierDetection:
      minHealthPercent: 50`
	const host = "app.default.svc.cluster.local"
	tcpCluster := model.BuildSubsetKey(model.TrafficDirectionInboundVIP, "tcp", host, 80)

	for _, tt := range []struct {
		name     string
		eastWest bool
		want     []string
	}{
		{
			name: "waypoint applies the rule",
			want: []string{"10.0.0.1:8080"},
		},
		{
			// CDS builds the cluster with a nil DestinationRule, so EDS must not apply one either
			name:     "east-west gateway ignores the rule",
			eastWest: true,
			want:     []string{"10.0.0.1:8080", "10.0.0.2:8080"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, proxy := setupWaypointTest(t, waypointGateway, waypointSvc, waypointInstance, service, dr)
			if tt.eastWest {
				proxy = d.SetupProxy(&model.Proxy{
					Type:            model.Waypoint,
					ConfigNamespace: "default",
					Labels: map[string]string{
						label.IoK8sNetworkingGatewayGatewayName.Name: "waypoint",
						label.GatewayManaged.Name:                    constants.ManagedGatewayEastWestControllerLabel,
					},
					IPAddresses: []string{"3.0.0.1"},
				})
			}
			d.Discovery.EDSCacheUpdate(model.ShardKey{Cluster: "c1"}, host, "default", []*model.IstioEndpoint{
				{Addresses: []string{"10.0.0.1"}, EndpointPort: 8080, ServicePortName: "auto", HealthStatus: model.Healthy},
				{Addresses: []string{"10.0.0.2"}, EndpointPort: 8080, ServicePortName: "auto", HealthStatus: model.UnHealthy},
			})
			if xdstest.ExtractClusters(d.Clusters(proxy))[tcpCluster] == nil {
				t.Fatalf("CDS missing cluster %s", tcpCluster)
			}
			for path, got := range waypointEDS(t, d, proxy, tcpCluster) {
				t.Run(path, func(t *testing.T) {
					assert.Equal(t, got, tt.want)
				})
			}
		})
	}
}
