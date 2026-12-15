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

	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	tls "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"

	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/networking/util"
	"istio.io/istio/pilot/pkg/serviceregistry/provider"
	"istio.io/istio/pkg/config/protocol"
	"istio.io/istio/pkg/spiffe"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
)

const extendedSANServiceEntry = `
apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata:
  name: se
  namespace: default
spec:
  hosts: [se.example.com]
  location: MESH_INTERNAL
  resolution: STATIC
  subjectAltNames:
  - spiffe://cluster.local/ns/pinned/sa/pinned
  - spiffe://cluster.local/tenant/t1/ns/pinned/sa/other
  ports:
  - number: 80
    name: http
    protocol: HTTP
  endpoints:
  - address: 10.0.0.1
    serviceAccount: gen
`

const extendedSANDestinationRule = `
---
apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata:
  name: dr
  namespace: default
spec:
  host: se.example.com
  trafficPolicy:
    tls:
      mode: ISTIO_MUTUAL
      subjectAltNames:
      - spiffe://cluster.local/ns/default/sa/gen
`

// istioMutualValidationContext returns the ISTIO_MUTUAL validation context of the named cluster.
func istioMutualValidationContext(t *testing.T, clusters []*cluster.Cluster, name string) *tls.CertificateValidationContext {
	t.Helper()
	for _, c := range clusters {
		if c.Name != name {
			continue
		}
		ts := c.TransportSocket
		for _, m := range c.TransportSocketMatches {
			if m.Name == "tlsMode-istio" {
				ts = m.TransportSocket
			}
		}
		ctx := &tls.UpstreamTlsContext{}
		if err := ts.GetTypedConfig().UnmarshalTo(ctx); err != nil {
			t.Fatal(err)
		}
		return ctx.GetCommonTlsContext().GetCombinedValidationContext().GetDefaultValidationContext()
	}
	t.Fatalf("cluster %s not found", name)
	return nil
}

// Canonical SPIFFE SANs from any service source become regexes. DestinationRule subjectAltNames
// stay exact.
func TestExtendedSpiffeIDSANSources(t *testing.T) {
	name := "outbound|80||se.example.com"
	regexes := func(vc *tls.CertificateValidationContext) (re []string, exact []string) {
		for _, m := range vc.MatchTypedSubjectAltNames {
			if r := m.Matcher.GetSafeRegex().GetRegex(); r != "" {
				re = append(re, r)
			} else if m.SanType == tls.SubjectAltNameMatcher_URI {
				exact = append(exact, m.Matcher.GetExact())
			}
		}
		return re, exact
	}

	t.Run("ServiceEntry", func(t *testing.T) {
		cg := NewConfigGenTest(t, TestOptions{ConfigString: extendedSANServiceEntry})
		vc := istioMutualValidationContext(t, cg.Clusters(cg.SetupProxy(nil)), name)
		assert.Equal(t, len(vc.MatchSubjectAltNames), 0)
		re, exact := regexes(vc)
		// The extended SAN is not canonical, so it stays exact.
		assert.Equal(t, re, []string{
			spiffe.SANRegex("cluster.local", "default", "gen"),
			spiffe.SANRegex("cluster.local", "pinned", "pinned"),
		})
		assert.Equal(t, exact, []string{"spiffe://cluster.local/tenant/t1/ns/pinned/sa/other"})
	})
	t.Run("Service annotation", func(t *testing.T) {
		svc := &model.Service{
			Hostname:        "svc.default.svc.cluster.local",
			Attributes:      model.ServiceAttributes{Name: "svc", Namespace: "default", ServiceRegistry: provider.Kubernetes},
			Ports:           model.PortList{{Name: "http", Port: 80, Protocol: protocol.HTTP}},
			ServiceAccounts: []string{"spiffe://cluster.local/ns/other/sa/annotated"}, // as set from the Service annotation
		}
		cg := NewConfigGenTest(t, TestOptions{Services: []*model.Service{svc}})
		vc := istioMutualValidationContext(t, cg.Clusters(cg.SetupProxy(nil)), "outbound|80||svc.default.svc.cluster.local")
		re, _ := regexes(vc)
		assert.Equal(t, re, []string{spiffe.SANRegex("cluster.local", "other", "annotated")})
	})
	t.Run("DestinationRule", func(t *testing.T) {
		cg := NewConfigGenTest(t, TestOptions{ConfigString: extendedSANServiceEntry + extendedSANDestinationRule})
		vc := istioMutualValidationContext(t, cg.Clusters(cg.SetupProxy(nil)), name)
		assert.Equal(t, vc.MatchSubjectAltNames, util.StringToExactMatch([]string{"spiffe://cluster.local/ns/default/sa/gen"}))
		assert.Equal(t, len(vc.MatchTypedSubjectAltNames), 0)
	})
	t.Run("Disabled", func(t *testing.T) {
		test.SetForTest(t, &features.EnableExtendedSpiffeIDs, false)
		cg := NewConfigGenTest(t, TestOptions{ConfigString: extendedSANServiceEntry})
		vc := istioMutualValidationContext(t, cg.Clusters(cg.SetupProxy(nil)), name)
		assert.Equal(t, vc.MatchSubjectAltNames, util.StringToExactMatch([]string{
			"spiffe://cluster.local/ns/default/sa/gen",
			"spiffe://cluster.local/ns/pinned/sa/pinned",
			"spiffe://cluster.local/tenant/t1/ns/pinned/sa/other",
		}))
		assert.Equal(t, len(vc.MatchTypedSubjectAltNames), 0)
	})
}
