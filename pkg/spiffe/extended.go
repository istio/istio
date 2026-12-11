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

package spiffe

import (
	"regexp"
)

// An extended SPIFFE ID, spiffe://<td>/<k1>/<v1>/.../<kN>/<vN>, names the same {trust domain,
// namespace, service account} as the canonical spiffe://<td>/ns/<ns>/sa/<sa>, with extra key/value
// pairs, for example spiffe://cluster.local/tenant/t1/ns/payments/sa/api. It must have:
//
//  1. Strict SPIFFE syntax: trust domain [a-z0-9._-]+, path segments [A-Za-z0-9._-]+, no empty,
//     "." or ".." segment (so no query, fragment, port, userinfo or percent-encoding).
//  2. An even number of path segments, read as key/value pairs.
//  3. Keys "ns" and "sa" once each, ns before sa. Other pairs may go anywhere, and a value may be
//     "ns" or "sa".
//
// This keeps the mapping to {td, ns, sa} unambiguous, so it is safe for secure naming.
// ParseIdentity still accepts only the canonical form.

// RE2 has no lookahead, so "not ns/sa" and "not . or .." are spelled out as alternations.
const (
	segChar = `[A-Za-z0-9._-]`
	// segmentRegex matches any valid path segment: one or more segChar, but not "." or "..".
	segmentRegex = `(?:[A-Za-z0-9_-]` + segChar + `*|\.[A-Za-z0-9_-]` + segChar + `*|\.\.` + segChar + `+)`
	// otherKeyRegex matches a valid path segment that is not exactly "ns" or "sa".
	otherKeyRegex = `(?:` +
		`[A-Za-mo-rt-z0-9_-]` + segChar + `*` + // first char is not 'n', 's' or '.'
		`|\.[A-Za-z0-9_-]` + segChar + `*|\.\.` + segChar + `+` + // starts with '.', not "." or ".."
		`|n|n[A-Za-rt-z0-9._-]` + segChar + `*|ns` + segChar + `+` + // "n", "n?" (? != 's'), "ns?+"
		`|s|s[A-Zb-z0-9._-]` + segChar + `*|sa` + segChar + `+` + // "s", "s?" (? != 'a'), "sa?+"
		`)`
	// otherPairs matches zero or more key/value pairs whose key is not "ns" or "sa".
	otherPairs = `(?:/` + otherKeyRegex + `/` + segmentRegex + `)*`
)

// SANRegex returns an RE2 pattern that matches the canonical and every extended SPIFFE ID for
// {td, ns, sa}. If a value is outside the strict syntax (ParseIdentity allows an uppercase trust
// domain, for example), the pattern matches only the canonical ID.
func SANRegex(td, ns, sa string) string {
	if !validTrustDomain(td) || !validPathSegment(ns) || !validPathSegment(sa) {
		return "^" + regexp.QuoteMeta(URIPrefix+td+"/ns/"+ns+"/sa/"+sa) + "$"
	}
	// The ns pair must come before the sa pair, so one ordering is enough.
	return `^spiffe://` + regexp.QuoteMeta(td) +
		otherPairs + `/ns/` + regexp.QuoteMeta(ns) +
		otherPairs + `/sa/` + regexp.QuoteMeta(sa) +
		otherPairs + `$`
}

func validTrustDomain(td string) bool {
	if td == "" {
		return false
	}
	for i := 0; i < len(td); i++ {
		c := td[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func validPathSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	for i := 0; i < len(seg); i++ {
		if !isSegChar(seg[i]) {
			return false
		}
	}
	return true
}

func isSegChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
}
