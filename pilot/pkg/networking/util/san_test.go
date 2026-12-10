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

package util

import (
	"regexp"
	"testing"

	tlsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	matcher "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"

	"istio.io/istio/pkg/spiffe"
	"istio.io/istio/pkg/test/util/assert"
)

const (
	canonicalSAN = "spiffe://cluster.local/ns/payments/sa/api"
	extendedSAN  = "spiffe://cluster.local/tenant/t1/ns/payments/sa/api"
	pinnedSAN    = "spiffe://cluster.local/tenant/t1/ns/payments/sa/other"
	dnsSAN       = "api.example.com"
)

func TestApplySubjectAltNames(t *testing.T) {
	apply := func(sans []string, serviceDerived bool) *tlsv3.CertificateValidationContext {
		ctx := &tlsv3.CertificateValidationContext{}
		ApplySubjectAltNames(ctx, sans, serviceDerived)
		return ctx
	}
	exact := func(sans ...string) *tlsv3.CertificateValidationContext {
		return &tlsv3.CertificateValidationContext{MatchSubjectAltNames: StringToExactMatch(sans)}
	}

	assert.Equal(t, apply(nil, true), &tlsv3.CertificateValidationContext{})
	// No canonical SPIFFE ID: untyped exact.
	assert.Equal(t, apply([]string{dnsSAN, pinnedSAN}, true), exact(dnsSAN, pinnedSAN))
	// DestinationRule SANs: untyped exact.
	assert.Equal(t, apply([]string{canonicalSAN}, false), exact(canonicalSAN))

	// Canonical SPIFFE ID: URI regex. Other SANs: exact on every SAN type.
	ctx := apply([]string{canonicalSAN, dnsSAN, pinnedSAN}, true)
	assert.Equal(t, len(ctx.MatchSubjectAltNames), 0)
	assert.Equal(t, len(ctx.MatchTypedSubjectAltNames), 1+2*len(untypedSANTypes))
	assert.Equal(t, ctx.MatchTypedSubjectAltNames[0].SanType, tlsv3.SubjectAltNameMatcher_URI)
	assert.Equal(t, ctx.MatchTypedSubjectAltNames[0].Matcher.GetSafeRegex().GetRegex(), spiffe.SANRegex("cluster.local", "payments", "api"))
	for i, typ := range untypedSANTypes {
		assert.Equal(t, ctx.MatchTypedSubjectAltNames[1+i].SanType, typ)
		assert.Equal(t, ctx.MatchTypedSubjectAltNames[1+i].Matcher.GetExact(), dnsSAN)
	}

	uri, dns := tlsv3.SubjectAltNameMatcher_URI, tlsv3.SubjectAltNameMatcher_DNS
	for _, c := range []struct {
		typ  tlsv3.SubjectAltNameMatcher_SanType
		san  string
		want bool
	}{
		{uri, canonicalSAN, true},
		{uri, extendedSAN, true},
		{uri, "spiffe://cluster.local/env/prod/ns/payments/sa/api/k/v", true},
		{uri, pinnedSAN, true},
		{dns, pinnedSAN, true}, // exact matches any SAN type
		{dns, dnsSAN, true},
		{dns, canonicalSAN, false}, // regex is URI only
		{uri, "spiffe://cluster.local/sa/api/ns/payments", false}, // sa pair before ns pair
		{uri, "spiffe://cluster.local/tenant/t1/ns/payments/sa/other2", false},
		{uri, "spiffe://other.td/tenant/t1/ns/payments/sa/api", false},
	} {
		if got := envoyAccepts(t, ctx, c.typ, c.san); got != c.want {
			t.Errorf("%v SAN %q: accepted=%v, want %v", c.typ, c.san, got, c.want)
		}
	}
}

// envoyAccepts mimics Envoy's SAN check on ctx for a peer certificate whose only SAN is san of type typ.
func envoyAccepts(t *testing.T, ctx *tlsv3.CertificateValidationContext, typ tlsv3.SubjectAltNameMatcher_SanType, san string) bool {
	t.Helper()
	match := func(m *matcher.StringMatcher) bool {
		if re := m.GetSafeRegex().GetRegex(); re != "" {
			return regexp.MustCompile("^(?:" + re + ")$").MatchString(san)
		}
		return m.GetExact() == san
	}
	if len(ctx.MatchTypedSubjectAltNames) > 0 {
		for _, m := range ctx.MatchTypedSubjectAltNames {
			if m.SanType == typ && match(m.Matcher) {
				return true
			}
		}
		return false
	}
	for _, m := range ctx.MatchSubjectAltNames {
		if match(m) {
			return true
		}
	}
	return false
}
