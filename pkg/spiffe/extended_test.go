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
	iNs, iSa := -1, -1
	for i, s := range segs {
		if !validPathSegment(s) {
			return "", "", "", false
		}
		switch s {
		case NamespaceSegment:
			if iNs >= 0 {
				return "", "", "", false
			}
			iNs = i
		case ServiceAccountSegment:
			if iSa >= 0 {
				return "", "", "", false
			}
			iSa = i
		}
	}
	// Each needs a value, and the ns value cannot be the "sa" segment.
	if iNs < 0 || iSa <= iNs+1 || iSa+1 >= len(segs) {
		return "", "", "", false
	}
	return td, segs[iNs+1], segs[iSa+1], true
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
	{"spiffe://td/tenant-1/ns/a/sa/b", "td", "a", "b"}, // unpaired segments
	{"spiffe://td/ns/a/x/sa/b/y", "td", "a", "b"},
	{"spiffe://td/x/ns/a/sa/b", "td", "a", "b"},
	{"spiffe://td/k/ns/a/sa/b/v", "td", "a", "b"},
	{"spiffe://td/nsx/n/sax/s/ns/foo/sa/bar", "td", "foo", "bar"}, // segments like ns/sa
	{"spiffe://td/.k/..v/ns/foo/sa/bar", "td", "foo", "bar"},

	// No tuple: ns or sa missing, repeated or out of order, or not strict SPIFFE syntax.
	{id: "spiffe://td/sa/bar/ns/foo"},
	{id: "spiffe://td/k/v/sa/bar/ns/foo"},
	{id: "spiffe://td/ns/a/sa/b/ns/c"},
	{id: "spiffe://td/ns/a/sa/b/sa/c"},
	{id: "spiffe://td/team/ns/ns/foo/sa/bar"}, // ns twice
	{id: "spiffe://td/k/sa/ns/foo/sa/bar"},    // sa twice
	{id: "spiffe://td/ns/sa/sa/b"},
	{id: "spiffe://td/ns/sa/b"}, // ns value is the sa segment
	{id: "spiffe://td/ns/a/sa/ns"},
	{id: "spiffe://td/ns/a/k/v"},
	{id: "spiffe://td/tenant/t1/ns/a"},
	{id: "spiffe://td/ns/a/sa"},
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
			want := ok && ns == tp[0] && sa == tp[1] || id == "spiffe://td/ns/"+tp[0]+"/sa/"+tp[1]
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

func TestSANRegexTrustDomainLength(t *testing.T) {
	td := strings.Repeat("t", 255)
	re := regexp.MustCompile(SANRegex(td, "a", "b"))
	if !re.MatchString("spiffe://" + td + "/k/ns/a/sa/b") {
		t.Errorf("255-byte trust domain: want extended match, got %s", re)
	}
}

// Values that ParseIdentity accepts but the strict syntax does not, and ns or sa values "ns" or
// "sa", get only an exact match.
func TestSANRegexFallsBackToExact(t *testing.T) {
	for _, tp := range [][3]string{
		{"TD", "a", "b"},
		{"td", "..", "b"},
		{"td", "a", "b*"},
		{"", "a", "b"},
		{"td", "sa", "ns"},
		{"td", "ns", "b"},
		{"td", "a", "sa"},
		{strings.Repeat("t", 256), "a", "b"},
	} {
		canonical := "spiffe://" + tp[0] + "/ns/" + tp[1] + "/sa/" + tp[2]
		extended := "spiffe://" + tp[0] + "/k/v/ns/" + tp[1] + "/sa/" + tp[2]
		re := regexp.MustCompile(SANRegex(tp[0], tp[1], tp[2]))
		if !re.MatchString(canonical) || re.MatchString(extended) {
			t.Errorf("%v: want exact %q only, got %s", tp, canonical, re)
		}
	}
}
