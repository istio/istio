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

package check

import (
	"net/http"
	"testing"

	echoClient "istio.io/istio/pkg/test/echo"
)

func TestParseZtunnelConnectionSecurityMetric(t *testing.T) {
	sample := "# HELP istio_tcp_connections_opened_total The total number of TCP connections opened.\n" +
		"# TYPE istio_tcp_connections_opened_total counter\n" +
		`istio_tcp_connections_opened_total{reporter="destination",connection_security_policy="mutual_tls",` +
		`source_canonical_service="captured",source_workload_namespace="echo-1",` +
		`destination_canonical_service="server",destination_workload_namespace="echo-1"} 3` + "\n" +
		`istio_tcp_connections_opened_total{reporter="source",connection_security_policy="mutual_tls",` +
		`source_canonical_service="captured",source_workload_namespace="echo-1",` +
		`destination_canonical_service="server",destination_workload_namespace="echo-1"} 2` + "\n" +
		`istio_tcp_connections_opened_total{reporter="destination",connection_security_policy="none",` +
		`source_canonical_service="naked",source_workload_namespace="echo-1",` +
		`destination_canonical_service="server",destination_workload_namespace="echo-1"} 4` + "\n" +
		`istio_tcp_connections_opened_total{reporter="destination",connection_security_policy="mutual_tls",` +
		`source_canonical_service="other",source_workload_namespace="echo-2",` +
		`destination_canonical_service="server",destination_workload_namespace="echo-1"} 10` + "\n" +
		`istio_tcp_connections_closed_total{reporter="destination",connection_security_policy="mutual_tls",` +
		`source_canonical_service="captured",source_workload_namespace="echo-1",` +
		`destination_canonical_service="server",destination_workload_namespace="echo-1"} 5` + "\n"

	cases := []struct {
		name      string
		srcSvc    string
		srcNS     string
		dstSvc    string
		dstNS     string
		policy    string
		wantSum   float64
		wantFound bool
	}{
		{
			name:      "matches and sums mutual_tls series",
			srcSvc:    "captured",
			srcNS:     "echo-1",
			dstSvc:    "server",
			dstNS:     "echo-1",
			policy:    "mutual_tls",
			wantSum:   5,
			wantFound: true,
		},
		{
			name:      "matches plaintext none series",
			srcSvc:    "naked",
			srcNS:     "echo-1",
			dstSvc:    "server",
			dstNS:     "echo-1",
			policy:    "none",
			wantSum:   4,
			wantFound: true,
		},
		{
			name:      "no match when policy differs",
			srcSvc:    "captured",
			srcNS:     "echo-1",
			dstSvc:    "server",
			dstNS:     "echo-1",
			policy:    "none",
			wantSum:   0,
			wantFound: false,
		},
		{
			name:      "no match when namespace differs",
			srcSvc:    "captured",
			srcNS:     "echo-2",
			dstSvc:    "server",
			dstNS:     "echo-1",
			policy:    "mutual_tls",
			wantSum:   0,
			wantFound: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotSum, gotFound := parseZtunnelConnectionSecurityMetric(sample, tc.srcSvc, tc.srcNS, tc.dstSvc, tc.dstNS, tc.policy)
			if gotFound != tc.wantFound || gotSum != tc.wantSum {
				t.Fatalf("got (%v, %v), want (%v, %v)", gotSum, gotFound, tc.wantSum, tc.wantFound)
			}
		})
	}
}

func TestAllHTTPResponsesHaveMTLSHeader(t *testing.T) {
	withXFCC := echoClient.Response{
		RequestURL:     "http://server/test",
		RequestHeaders: http.Header{"X-Forwarded-Client-Cert": []string{"By=spiffe://cluster.local/..."}},
	}
	withoutXFCC := echoClient.Response{
		RequestURL:     "http://server/test",
		RequestHeaders: http.Header{},
	}
	tcpResp := echoClient.Response{
		RequestURL: "",
	}

	if allHTTPResponsesHaveMTLSHeader(nil) {
		t.Fatal("expected false for empty responses")
	}
	if allHTTPResponsesHaveMTLSHeader(echoClient.Responses{tcpResp}) {
		t.Fatal("expected false for non-HTTP-only responses")
	}
	if !allHTTPResponsesHaveMTLSHeader(echoClient.Responses{withXFCC}) {
		t.Fatal("expected true when all HTTP responses have XFCC")
	}
	if allHTTPResponsesHaveMTLSHeader(echoClient.Responses{withXFCC, withoutXFCC}) {
		t.Fatal("expected false when any HTTP response lacks XFCC")
	}
}
