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
	"strings"
	"testing"
)

// parseExtended is a reference parser for extended SPIFFE IDs, used to check SANRegex.
func parseExtended(id string) (td, ns, sa string, ok bool) {
	rest, found := strings.CutPrefix(id, URIPrefix)
	if !found {
		return "", "", "", false
	}
	td, path, found := strings.Cut(rest, "/")
	if !found || !validTrustDomain(td) {
		return "", "", "", false
	}
	segs := strings.Split(path, "/")
	if len(segs)%2 != 0 {
		return "", "", "", false
	}
	for _, s := range segs {
		if !validPathSegment(s) {
			return "", "", "", false
		}
	}
	var haveNs, haveSa bool
	for i := 0; i < len(segs); i += 2 {
		switch segs[i] {
		case NamespaceSegment:
			if haveNs {
				return "", "", "", false
			}
			haveNs, ns = true, segs[i+1]
		case ServiceAccountSegment:
			if haveSa || !haveNs {
				return "", "", "", false
			}
			haveSa, sa = true, segs[i+1]
		}
	}
	if !haveNs || !haveSa {
		return "", "", "", false
	}
	return td, ns, sa, true
}

// cases lists IDs and the {td, ns, sa} they name; ns is empty if they name none.
var cases = []struct {
	id         string
	td, ns, sa string
}{
	{"spiffe://cluster.local/ns/payments/sa/api", "cluster.local", "payments", "api"},
	{"spiffe://cluster.local/tenant/t1/ns/payments/sa/api", "cluster.local", "payments", "api"},
	{"spiffe://cluster.local/tenant/t1/env/prod/ns/payments/sa/api", "cluster.local", "payments", "api"},
	{"spiffe://td/ns/foo/k/v/sa/bar", "td", "foo", "bar"},
	{"spiffe://td/ns/foo/sa/bar/k/v", "td", "foo", "bar"},
	{"spiffe://td/a/1/ns/foo/b/2/sa/bar/c/3", "td", "foo", "bar"},
	{"spiffe://td/k/ns/ns/foo/sa/bar", "td", "foo", "bar"},                // value "ns"
	{"spiffe://td/k/sa/ns/foo/sa/bar", "td", "foo", "bar"},                // value "sa" before the ns pair
	{"spiffe://td/ns/sa/sa/ns", "td", "sa", "ns"},                         // values "sa" and "ns"
	{"spiffe://td/nsx/1/n/2/sax/3/s/4/ns/foo/sa/bar", "td", "foo", "bar"}, // keys like ns/sa
	{"spiffe://td/.k/..v/ns/foo/sa/bar", "td", "foo", "bar"},

	// No tuple: wrong pair order or count, or not strict SPIFFE syntax.
	{id: "spiffe://td/sa/bar/ns/foo"},
	{id: "spiffe://td/k/v/sa/bar/ns/foo"},
	{id: "spiffe://td/ns/a/sa/b/ns/c"},
	{id: "spiffe://td/ns/a/sa/b/sa/c"},
	{id: "spiffe://td/ns/a/k/v"},
	{id: "spiffe://td/x/ns/a/sa/b"},
	{id: "spiffe://td/k/ns/a/sa/b/v"},
	{id: "spiffe://td/nsx/a/sa/b"},
	{id: "spiffe://td/k//ns/a/sa/b"},
	{id: "spiffe://td/ns/a/sa/b/"},
	{id: "spiffe://td/./x/ns/a/sa/b"},
	{id: "spiffe://td/k/../ns/a/sa/b"},
	{id: "spiffe://TD/k/v/ns/a/sa/b"},
	{id: "spiffe://td:8080/k/v/ns/a/sa/b"},
	{id: "spiffe://td/k/v/ns/a/sa/b?x=y"},
	{id: "spiffe://td/k/v/ns/a/sa/b#f"},
	{id: "spiffe://td/k/v%20/ns/a/sa/b"},
	{id: "spiffe:///k/v/ns/a/sa/b"},
	{id: "https://td/k/v/ns/a/sa/b"},
}

func TestSANRegex(t *testing.T) {
	tuples := [][3]string{
		{"cluster.local", "payments", "api"},
		{"td", "foo", "bar"},
		{"td", "a", "b"},
		{"td", "sa", "ns"},
	}
	for _, c := range cases {
		td, ns, sa, ok := parseExtended(c.id)
		if ok != (c.ns != "") || td != c.td || ns != c.ns || sa != c.sa {
			t.Errorf("parseExtended(%q) = %q %q %q %v, want %q %q %q", c.id, td, ns, sa, ok, c.td, c.ns, c.sa)
		}
		for _, tp := range tuples {
			want := c.td == tp[0] && c.ns == tp[1] && c.sa == tp[2]
			if got := regexp.MustCompile(SANRegex(tp[0], tp[1], tp[2])).MatchString(c.id); got != want {
				t.Errorf("SANRegex%v on %q = %v, want %v", tp, c.id, got, want)
			}
		}
	}
}

// Compares SANRegex with parseExtended on every path of up to 6 segments from alphabet.
func TestSANRegexExhaustive(t *testing.T) {
	alphabet := []string{"ns", "sa", "a", "b", "n", "s", "nsx", "sax", ".", "..", ""}
	tuples := [][2]string{{"a", "b"}, {"b", "a"}, {"sa", "ns"}, {"ns", "a"}}
	res := make([]*regexp.Regexp, len(tuples))
	for i, tp := range tuples {
		res[i] = regexp.MustCompile(SANRegex("td", tp[0], tp[1]))
	}
	var walk func(path string, depth int)
	walk = func(path string, depth int) {
		id := "spiffe://td" + path
		_, ns, sa, ok := parseExtended(id)
		for i, tp := range tuples {
			if i > 0 && depth == 6 {
				break // only the first tuple at full depth, for run time
			}
			want := ok && ns == tp[0] && sa == tp[1]
			if got := res[i].MatchString(id); got != want {
				t.Errorf("%q %v: regex=%v parser=%v", id, tp, got, want)
			}
		}
		if depth == 6 {
			return
		}
		for _, seg := range alphabet {
			walk(path+"/"+seg, depth+1)
		}
	}
	walk("", 0)
}

func TestSANRegexQuotesValues(t *testing.T) {
	re := regexp.MustCompile(SANRegex("td.x", "a.b", "c"))
	if re.MatchString("spiffe://tdxx/ns/a.b/sa/c") || re.MatchString("spiffe://td.x/ns/aXb/sa/c") {
		t.Fatal("regex metacharacters in values were not escaped")
	}
	if !re.MatchString("spiffe://td.x/k/v/ns/a.b/sa/c") {
		t.Fatal("expected match")
	}
}

// Values that ParseIdentity accepts but the strict syntax does not get only an exact match.
func TestSANRegexFallsBackToExact(t *testing.T) {
	for _, tp := range [][3]string{{"TD", "a", "b"}, {"td", "..", "b"}, {"td", "a", "b*"}, {"", "a", "b"}} {
		canonical := "spiffe://" + tp[0] + "/ns/" + tp[1] + "/sa/" + tp[2]
		extended := "spiffe://" + tp[0] + "/k/v/ns/" + tp[1] + "/sa/" + tp[2]
		re := regexp.MustCompile(SANRegex(tp[0], tp[1], tp[2]))
		if !re.MatchString(canonical) || re.MatchString(extended) {
			t.Errorf("%v: want exact %q only, got %s", tp, canonical, re)
		}
	}
}
