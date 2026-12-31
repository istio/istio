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
	"strings"
	"testing"
)

// ztunnelMetrics uses the OpenMetrics names that ztunnel serves on :15020/metrics.
// nolint: lll
const ztunnelMetrics = `# HELP istio_tcp_connections_opened The total number of TCP connections opened.
# TYPE istio_tcp_connections_opened counter
istio_tcp_connections_opened_total{reporter="destination",source_canonical_service="captured",source_workload_namespace="echo",destination_service_name="server",destination_service_namespace="echo",destination_version="v1",connection_security_policy="mutual_tls"} 3
istio_tcp_connections_opened_total{reporter="destination",source_canonical_service="captured",source_workload_namespace="echo",destination_service_name="server",destination_service_namespace="echo",destination_version="v2",connection_security_policy="mutual_tls"} 2
istio_tcp_connections_opened_total{reporter="destination",source_canonical_service="captured",source_workload_namespace="echo",destination_service_name="server",destination_service_namespace="echo",destination_version="v1",connection_security_policy="unknown"} 1
istio_tcp_connections_opened_total{reporter="source",source_canonical_service="captured",source_workload_namespace="echo",destination_service_name="server",destination_service_namespace="echo",destination_version="v1",connection_security_policy="mutual_tls"} 7
istio_tcp_connections_opened_total{reporter="destination",source_canonical_service="other",source_workload_namespace="echo",destination_service_name="server",destination_service_namespace="echo",destination_version="v1",connection_security_policy="mutual_tls"} 9
# EOF
`

// waypointMetrics uses the Prometheus names that a waypoint serves on :15020/stats/prometheus.
// nolint: lll
const waypointMetrics = `# TYPE istio_requests_total counter
istio_requests_total{reporter="waypoint",source_canonical_service="captured",source_workload_namespace="echo",destination_service_name="server",destination_service_namespace="echo",connection_security_policy="mutual_tls"} 4
istio_requests_total{reporter="waypoint",source_canonical_service="uncaptured",source_workload_namespace="echo",destination_service_name="server",destination_service_namespace="echo",connection_security_policy="unknown"} 6
`

func TestSecurityCounterCount(t *testing.T) {
	pair := func(reporter, source string) map[string]string {
		return map[string]string{
			"reporter":                      reporter,
			"source_canonical_service":      source,
			"source_workload_namespace":     "echo",
			"destination_service_name":      "server",
			"destination_service_namespace": "echo",
		}
	}
	cases := []struct {
		name    string
		metrics string
		counter securityCounter
		want    securityCounts
	}{
		{
			name:    "ztunnel sums all versions and counts other policies",
			metrics: ztunnelMetrics,
			counter: securityCounter{
				metric: "istio_tcp_connections_opened_total", policy: "mutual_tls",
				labels: pair("destination", "captured"),
			},
			want: securityCounts{policy: 5, any: 6},
		},
		{
			name:    "ztunnel plaintext",
			metrics: ztunnelMetrics,
			counter: securityCounter{
				metric: "istio_tcp_connections_opened_total", policy: "unknown",
				labels: pair("destination", "captured"),
			},
			want: securityCounts{policy: 1, any: 6},
		},
		{
			name:    "waypoint requests",
			metrics: waypointMetrics,
			counter: securityCounter{
				metric: "istio_requests_total", policy: "mutual_tls",
				labels: pair("waypoint", "captured"),
			},
			want: securityCounts{policy: 4, any: 4},
		},
		{
			name:    "no matching series",
			metrics: waypointMetrics,
			counter: securityCounter{
				metric: "istio_tcp_connections_opened_total", policy: "mutual_tls",
				labels: pair("waypoint", "captured"),
			},
			want: securityCounts{},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.counter.count(strings.NewReader(tt.metrics))
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}
