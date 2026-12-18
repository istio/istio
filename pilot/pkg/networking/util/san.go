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
	tlsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	matcher "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"

	"istio.io/istio/pkg/spiffe"
)

// untypedSANTypes are the SAN types Envoy checks match_subject_alt_names against. Exact SANs are
// repeated for each of them in the typed list to keep that behavior.
var untypedSANTypes = []tlsv3.SubjectAltNameMatcher_SanType{
	tlsv3.SubjectAltNameMatcher_DNS,
	tlsv3.SubjectAltNameMatcher_URI,
	tlsv3.SubjectAltNameMatcher_EMAIL,
	tlsv3.SubjectAltNameMatcher_IP_ADDRESS,
}

// ApplySubjectAltNames sets the expected peer SANs on ctx for ISTIO_MUTUAL upstream TLS.
//
// If serviceDerived is true, each canonical SPIFFE ID becomes a URI regex that also accepts extended
// SPIFFE IDs (see spiffe.SANRegex) and other SANs stay exact. These go in
// match_typed_subject_alt_names, because Envoy ignores match_subject_alt_names when that is set.
// Otherwise, or if no SAN is a canonical SPIFFE ID, all SANs are exact untyped matchers.
func ApplySubjectAltNames(ctx *tlsv3.CertificateValidationContext, sans []string, serviceDerived bool) {
	if serviceDerived {
		if typed := typedSubjectAltNameMatchers(sans); typed != nil {
			ctx.MatchTypedSubjectAltNames = append(ctx.MatchTypedSubjectAltNames, typed...)
			return
		}
	}
	ctx.MatchSubjectAltNames = StringToExactMatch(sans)
}

// typedSubjectAltNameMatchers returns the typed matchers for sans, or nil if sans has no canonical
// SPIFFE ID.
func typedSubjectAltNameMatchers(sans []string) []*tlsv3.SubjectAltNameMatcher {
	var out []*tlsv3.SubjectAltNameMatcher
	anyCanonical := false
	for _, san := range sans {
		if id, err := spiffe.ParseIdentity(san); err == nil {
			anyCanonical = true
			out = append(out, &tlsv3.SubjectAltNameMatcher{
				SanType: tlsv3.SubjectAltNameMatcher_URI,
				Matcher: &matcher.StringMatcher{MatchPattern: &matcher.StringMatcher_SafeRegex{
					SafeRegex: &matcher.RegexMatcher{Regex: spiffe.SANRegex(id.TrustDomain, id.Namespace, id.ServiceAccount)},
				}},
			})
			continue
		}
		for _, t := range untypedSANTypes {
			out = append(out, &tlsv3.SubjectAltNameMatcher{
				SanType: t,
				Matcher: &matcher.StringMatcher{MatchPattern: &matcher.StringMatcher_Exact{Exact: san}},
			})
		}
	}
	if !anyCanonical {
		return nil
	}
	return out
}
