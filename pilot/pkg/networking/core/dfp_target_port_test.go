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

	listener "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	route "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	sfs "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/set_filter_state/v3"
	snidfp "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/sni_dynamic_forward_proxy/v3"
	. "github.com/onsi/gomega"
	"google.golang.org/protobuf/types/known/anypb"

	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/test/xdstest"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/wellknown"
)

const dfpTargetPortServices = `apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: a
  namespace: default
spec:
  hosts: ["*.a.com"]
  location: MESH_EXTERNAL
  resolution: DYNAMIC_DNS
  ports:
  - {number: 80, name: http, protocol: HTTP, targetPort: 18080}
  - {number: 443, name: tls, protocol: TLS, targetPort: 8443}
---
apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: b
  namespace: default
spec:
  hosts: ["*.b.com"]
  location: MESH_EXTERNAL
  resolution: DYNAMIC_DNS
  ports:
  - {number: 80, name: http, protocol: HTTP, targetPort: 19090}
---
apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: plain
  namespace: default
spec:
  hosts: ["*.plain.com"]
  location: MESH_EXTERNAL
  resolution: DYNAMIC_DNS
  ports:
  - {number: 80, name: http, protocol: HTTP}
`

// assertTargetPort checks that the per route config overrides the upstream port, or that there is none for port "".
func assertTargetPort(t *testing.T, perFilter map[string]*anypb.Any, port string) {
	t.Helper()
	g := NewWithT(t)
	cfg := perFilter["dynamic_dns_target_port"]
	if port == "" {
		g.Expect(cfg).To(BeNil())
		return
	}
	g.Expect(cfg).NotTo(BeNil())
	wrapper := xdstest.UnmarshalAny[route.FilterConfig](t, cfg)
	g.Expect(wrapper.GetIsOptional()).To(BeTrue())
	values := map[string]string{}
	for _, v := range xdstest.UnmarshalAny[sfs.Config](t, wrapper.GetConfig()).GetOnRequestHeaders() {
		values[v.GetObjectKey()] = v.GetFormatString().GetTextFormatSource().GetInlineString()
	}
	g.Expect(values).To(Equal(map[string]string{
		"envoy.upstream.dynamic_host": "%CEL(re.extract(request.host, '^([^:]+)', '\\\\1'))%",
		"envoy.upstream.dynamic_port": port,
	}))
}

func virtualHost(t *testing.T, routes []*route.RouteConfiguration, name, domain string) *route.VirtualHost {
	t.Helper()
	rc := xdstest.ExtractRouteConfigurations(routes)[name]
	for _, vh := range rc.GetVirtualHosts() {
		if slices.Contains(vh.Domains, domain) {
			return vh
		}
	}
	t.Fatalf("no virtual host for %s in %s", domain, name)
	return nil
}

// assertHTTPFilters checks that the override filter runs before the dynamic forward proxy filter, if there is one.
func assertHTTPFilters(t *testing.T, chain *listener.FilterChain) {
	t.Helper()
	g := NewWithT(t)
	override, dfp := -1, -1
	for i, f := range xdstest.ExtractHTTPConnectionManager(t, chain).GetHttpFilters() {
		switch f.Name {
		case "dynamic_dns_target_port":
			override = i
		case "envoy.filters.http.dynamic_forward_proxy":
			dfp = i
		}
	}
	g.Expect(override).To(BeNumerically(">=", 0))
	if dfp >= 0 {
		g.Expect(override).To(BeNumerically("<", dfp))
	}
}

func sniPort(t *testing.T, chains []*listener.FilterChain) uint32 {
	t.Helper()
	for _, c := range chains {
		for _, f := range c.Filters {
			if f.Name == wellknown.SNIDynamicForwardProxy {
				return xdstest.UnmarshalAny[snidfp.FilterConfig](t, f.GetTypedConfig()).GetPortValue()
			}
		}
	}
	t.Fatal("no SNI dynamic forward proxy filter")
	return 0
}

func TestSidecarDynamicDNSTargetPort(t *testing.T) {
	test.SetForTest(t, &features.EnableWildcardHostServiceEntriesForTLS, true)

	t.Run("default routes", func(t *testing.T) {
		g := NewWithT(t)
		cg := NewConfigGenTest(t, TestOptions{ConfigString: dfpTargetPortServices})
		proxy := cg.SetupProxy(&model.Proxy{Metadata: &model.NodeMetadata{DNSCapture: true, DNSAutoAllocate: true}})
		listeners := cg.Listeners(proxy)
		xdstest.ValidateListeners(t, listeners)
		routes := cg.RoutesFromListeners(proxy, listeners)
		xdstest.ValidateRouteConfigurations(t, routes)

		for domain, port := range map[string]string{"*.a.com": "18080", "*.b.com": "19090", "*.plain.com": ""} {
			vh := virtualHost(t, routes, "80", domain)
			g.Expect(vh.Routes).To(HaveLen(1))
			assertTargetPort(t, vh.Routes[0].TypedPerFilterConfig, port)
		}

		http := xdstest.ExtractListener("0.0.0.0_80", listeners)
		g.Expect(http).NotTo(BeNil())
		for _, chain := range http.FilterChains {
			if slices.ContainsFunc(chain.Filters, func(f *listener.Filter) bool { return f.Name == wellknown.HTTPConnectionManager }) {
				assertHTTPFilters(t, chain)
			}
		}

		var chains []*listener.FilterChain
		for _, l := range listeners {
			chains = append(chains, l.FilterChains...)
		}
		g.Expect(sniPort(t, chains)).To(Equal(uint32(8443)))
	})

	t.Run("weighted virtual service", func(t *testing.T) {
		g := NewWithT(t)
		cg := NewConfigGenTest(t, TestOptions{ConfigString: dfpTargetPortServices + `---
apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: a
  namespace: default
spec:
  hosts: ["*.a.com"]
  http:
  - route:
    - {destination: {host: "*.a.com"}, weight: 50}
    - {destination: {host: "*.b.com"}, weight: 30}
    - {destination: {host: "*.plain.com"}, weight: 20}
`})
		proxy := cg.SetupProxy(nil)
		routes := cg.Routes(proxy)
		xdstest.ValidateRouteConfigurations(t, routes)

		vh := virtualHost(t, routes, "80", "*.a.com")
		g.Expect(vh.Routes).To(HaveLen(1))
		assertTargetPort(t, vh.Routes[0].TypedPerFilterConfig, "")
		weighted := vh.Routes[0].GetRoute().GetWeightedClusters().GetClusters()
		g.Expect(weighted).To(HaveLen(3))
		for i, port := range []string{"18080", "19090", ""} {
			assertTargetPort(t, weighted[i].TypedPerFilterConfig, port)
		}
	})
}

func TestGatewayDynamicDNSTargetPort(t *testing.T) {
	test.SetForTest(t, &features.EnableWildcardHostServiceEntriesForTLS, true)
	g := NewWithT(t)
	cg := NewConfigGenTest(t, TestOptions{ConfigString: dfpTargetPortServices + `---
apiVersion: networking.istio.io/v1
kind: Gateway
metadata:
  name: gateway
  namespace: default
spec:
  selector: {istio: egressgateway}
  servers:
  - hosts: ["*.a.com"]
    port: {number: 80, name: http, protocol: HTTP}
  - hosts: ["*.a.com"]
    port: {number: 443, name: tls, protocol: TLS}
    tls: {mode: PASSTHROUGH}
---
apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: a
  namespace: default
spec:
  hosts: ["*.a.com"]
  gateways: [gateway]
  http:
  - route:
    - destination: {host: "*.a.com", port: {number: 80}}
  tls:
  - match: [{sniHosts: ["*.a.com"]}]
    route:
    - destination: {host: "*.a.com", port: {number: 443}}
`})
	proxy := cg.SetupProxy(&model.Proxy{
		Type:            model.Router,
		ConfigNamespace: "default",
		Labels:          map[string]string{"istio": "egressgateway"},
		Metadata:        &model.NodeMetadata{Labels: map[string]string{"istio": "egressgateway"}, Namespace: "default"},
	})
	listeners := cg.Listeners(proxy)
	xdstest.ValidateListeners(t, listeners)
	routes := cg.RoutesFromListeners(proxy, listeners)
	xdstest.ValidateRouteConfigurations(t, routes)

	vh := virtualHost(t, routes, "http.80", "*.a.com")
	g.Expect(vh.Routes).To(HaveLen(1))
	assertTargetPort(t, vh.Routes[0].TypedPerFilterConfig, "18080")

	http := xdstest.ExtractListener("0.0.0.0_80", listeners)
	g.Expect(http).NotTo(BeNil())
	assertHTTPFilters(t, http.FilterChains[0])

	tls := xdstest.ExtractListener("0.0.0.0_443", listeners)
	g.Expect(tls).NotTo(BeNil())
	g.Expect(sniPort(t, tls.FilterChains)).To(Equal(uint32(8443)))
}
