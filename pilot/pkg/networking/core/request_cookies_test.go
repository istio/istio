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
	"slices"
	"testing"

	headermutation "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/header_mutation/v3"
	hcm "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"

	extensions "istio.io/api/extensions/v1alpha1"
	networking "istio.io/api/networking/v1alpha3"
	security "istio.io/api/security/v1beta1"
	selectorpb "istio.io/api/type/v1beta1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/networking/util"
	"istio.io/istio/pilot/pkg/security/authz/builder"
	xdsfilters "istio.io/istio/pilot/pkg/xds/filters"
	"istio.io/istio/pilot/test/xdstest"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/wellknown"
)

var (
	requestCookiesVersion    = &model.IstioVersion{Major: 1, Minor: 33}
	noRequestCookiesVersion  = &model.IstioVersion{Major: 1, Minor: 32, Patch: 9}
	requestCookiesTestConfig = `
apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: orders
  namespace: default
spec:
  hosts: [orders.example.com]
  addresses: [240.240.1.1]
  ports:
  - number: 80
    name: http
    protocol: HTTP
  resolution: STATIC
  endpoints:
  - address: 10.0.0.1
---
apiVersion: networking.istio.io/v1
kind: Gateway
metadata:
  name: gateway
  namespace: default
spec:
  selector:
    istio: ingressgateway
  servers:
  - hosts: ["*"]
    port:
      number: 80
      name: http
      protocol: HTTP
---
apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: orders
  namespace: default
spec:
  hosts: [orders.example.com]
  gateways: [mesh, gateway]
  http:
  - name: payment
    match:
    - uri:
        prefix: /orders/payment
    requestCookies:
      allow:
      - exact: SESSION
      - exact: PAYMENT_TOKEN
    route:
    - destination:
        host: orders.example.com
  - name: orders
    match:
    - uri:
        prefix: /orders
    requestCookies:
      allow:
      - exact: SESSION
    route:
    - destination:
        host: orders.example.com
  - name: default-route
    route:
    - destination:
        host: orders.example.com
`
)

func requestCookiesTestProxy(nodeType model.NodeType, version *model.IstioVersion) *model.Proxy {
	proxy := &model.Proxy{Type: nodeType, ConfigNamespace: "default", IstioVersion: version}
	if nodeType == model.Router {
		proxy.Labels = map[string]string{"istio": "ingressgateway"}
		proxy.Metadata = &model.NodeMetadata{Namespace: "default", Labels: proxy.Labels}
	}
	return proxy
}

func assertRequestCookiesFilterOrder(t *testing.T, filters []string, before ...string) {
	t.Helper()
	idx := slices.Index(filters, xdsfilters.RequestCookiesFilterName)
	if idx == -1 {
		t.Fatalf("filter %s not found in %v", xdsfilters.RequestCookiesFilterName, filters)
	}
	for _, name := range before {
		if i := slices.Index(filters, name); i == -1 || i > idx {
			t.Errorf("filter %s must be before %s in %v", name, xdsfilters.RequestCookiesFilterName, filters)
		}
	}
	assert.Equal(t, filters[len(filters)-1], wellknown.Router)
	if idx == len(filters)-1 {
		t.Errorf("filter %s must be before the router", xdsfilters.RequestCookiesFilterName)
	}
}

func TestRequestCookiesListenerFilter(t *testing.T) {
	test.SetAtomicBoolForTest(t, features.EnablePersistentSessionFilter, true)
	for _, tc := range []struct {
		name     string
		nodeType model.NodeType
		listener string
		version  *model.IstioVersion
		want     bool
	}{
		{"sidecar outbound", model.SidecarProxy, "0.0.0.0_80", requestCookiesVersion, true},
		{"sidecar outbound, old proxy", model.SidecarProxy, "0.0.0.0_80", noRequestCookiesVersion, false},
		{"sidecar inbound", model.SidecarProxy, model.VirtualInboundListenerName, requestCookiesVersion, false},
		{"gateway", model.Router, "0.0.0.0_80", requestCookiesVersion, true},
		{"gateway, old proxy", model.Router, "0.0.0.0_80", noRequestCookiesVersion, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cg := NewConfigGenTest(t, TestOptions{ConfigString: requestCookiesTestConfig})
			listeners := cg.Listeners(cg.SetupProxy(requestCookiesTestProxy(tc.nodeType, tc.version)))
			l := xdstest.ExtractListener(tc.listener, listeners)
			if l == nil {
				t.Fatalf("listener %s not found in %v", tc.listener, xdstest.ExtractListenerNames(listeners))
			}
			chains := l.GetFilterChains()
			if l.GetDefaultFilterChain() != nil {
				chains = append(chains, l.GetDefaultFilterChain())
			}
			httpChains := 0
			for _, fc := range chains {
				_, filters := xdstest.ExtractFilterNames(t, fc)
				if len(filters) == 0 {
					continue
				}
				httpChains++
				if tc.want {
					assertRequestCookiesFilterOrder(t, filters, xdsfilters.Cors.Name, util.StatefulSessionFilter)
				} else {
					assert.Equal(t, slices.Contains(filters, xdsfilters.RequestCookiesFilterName), false)
				}
			}
			if httpChains == 0 {
				t.Fatal("no HTTP filter chain found")
			}
		})
	}
}

func TestRequestCookiesWaypoint(t *testing.T) {
	// Moves the service level ALLOW policy after the common filters.
	test.SetForTest(t, &features.EnableGatewayAPIHTTPRouteAuth, true)
	const extensionName = "lua"
	configs := []config.Config{
		waypointAuthzPolicy("service-allow", gvk.Service, "service-a", security.AuthorizationPolicy_ALLOW),
		waypointAuthzPolicy("service-deny", gvk.Service, "service-a", security.AuthorizationPolicy_DENY),
		{
			Meta: config.Meta{Name: extensionName, Namespace: "foo", GroupVersionKind: gvk.TrafficExtension},
			Spec: &extensions.TrafficExtension{
				TargetRefs: []*selectorpb.PolicyTargetReference{{Group: gvk.Service.Group, Kind: gvk.Service.Kind, Name: "service-a"}},
				FilterConfig: &extensions.TrafficExtension_Lua{Lua: &extensions.LuaConfig{
					InlineCode: "function envoy_on_request(h) h:headers():get('cookie') end",
				}},
			},
		},
		{
			Meta: config.Meta{Name: "cookies", Namespace: "foo", GroupVersionKind: gvk.VirtualService},
			Spec: &networking.VirtualService{
				Hosts: []string{"service-a.foo.svc.cluster.local"},
				Http: []*networking.HTTPRoute{{
					Name: "cookies",
					RequestCookies: &networking.RequestCookies{
						Allow: []*networking.StringMatch{{MatchType: &networking.StringMatch_Exact{Exact: "SESSION"}}},
					},
					Route: []*networking.HTTPRouteDestination{{Destination: &networking.Destination{Host: "service-a.foo.svc.cluster.local"}}},
				}},
			},
		},
	}
	for _, tc := range []struct {
		name    string
		version *model.IstioVersion
		want    bool
	}{
		{"supported", requestCookiesVersion, true},
		{"old proxy", noRequestCookiesVersion, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lb, svc, cc := newWaypointAuthzTest(t, configs...)
			lb.node.IstioVersion = tc.version
			h := &hcm.HttpConnectionManager{}
			assert.NoError(t, lb.buildWaypointInboundHTTPFilters(svc, cc)[0].GetTypedConfig().UnmarshalTo(h))
			var filters []string
			for _, f := range h.HttpFilters {
				filters = append(filters, f.Name)
			}
			if tc.want {
				assertRequestCookiesFilterOrder(t, filters, wellknown.HTTPRoleBasedAccessControl, builder.RBACFilterNameAllow,
					model.TrafficExtensionResourceNamePrefix+"foo."+extensionName)
			} else {
				assert.Equal(t, slices.Contains(filters, xdsfilters.RequestCookiesFilterName), false)
			}

			routes := 0
			for _, vh := range h.GetRouteConfig().GetVirtualHosts() {
				for _, r := range vh.Routes {
					routes++
					_, ok := r.TypedPerFilterConfig[xdsfilters.RequestCookiesFilterName]
					assert.Equal(t, ok, tc.want)
				}
			}
			assert.Equal(t, routes, 1)
		})
	}
}

func TestRequestCookiesRoutes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		nodeType model.NodeType
		version  *model.IstioVersion
		want     map[string][]string
	}{
		{"sidecar", model.SidecarProxy, requestCookiesVersion, map[string][]string{"payment": {"SESSION", "PAYMENT_TOKEN"}, "orders": {"SESSION"}}},
		{"gateway", model.Router, requestCookiesVersion, map[string][]string{"payment": {"SESSION", "PAYMENT_TOKEN"}, "orders": {"SESSION"}}},
		{"old proxy", model.Router, noRequestCookiesVersion, map[string][]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cg := NewConfigGenTest(t, TestOptions{ConfigString: requestCookiesTestConfig})
			routes := cg.Routes(cg.SetupProxy(requestCookiesTestProxy(tc.nodeType, tc.version)))
			xdstest.ValidateRouteConfigurations(t, routes)
			got := map[string][]string{}
			names := map[string]bool{}
			for _, rc := range routes {
				for _, vh := range rc.VirtualHosts {
					for _, r := range vh.Routes {
						names[r.Name] = true
						cfg, ok := r.TypedPerFilterConfig[xdsfilters.RequestCookiesFilterName]
						if !ok {
							continue
						}
						perRoute := &headermutation.HeaderMutationPerRoute{}
						assert.NoError(t, cfg.UnmarshalTo(perRoute))
						var allowed []string
						for _, p := range perRoute.GetMutations().GetRequestCookieRules().GetAllowedCookies().GetPatterns() {
							allowed = append(allowed, p.GetExact())
						}
						got[r.Name] = allowed
					}
				}
			}
			for _, name := range []string{"payment", "orders", "default-route"} {
				assert.Equal(t, names[name], true, "route "+name+" must be generated")
			}
			assert.Equal(t, got, tc.want)
		})
	}
}
