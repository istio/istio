//go:build integ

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

package pqc

import (
	"regexp"
	"testing"

	"istio.io/istio/pkg/test/framework"
	"istio.io/istio/pkg/test/framework/components/echo"
	"istio.io/istio/pkg/test/framework/components/echo/check"
	"istio.io/istio/pkg/test/framework/components/echo/common/ports"
	pqcutil "istio.io/istio/tests/integration/security/pqc/util"
)

const ztunnelStatsPort = 15020

var (
	// e.g. istio_tcp_connections_opened_total{...,connection_tls_group="X25519MLKEM768",...} 3
	hybridConnections = regexp.MustCompile(`istio_tcp_connections_opened_total\{[^}]*connection_tls_group="X25519MLKEM768"`)
	// e.g. istio_requests_total{reporter="waypoint",...,connection_tls_group="X25519MLKEM768",upstream_tls_group="X25519",...} 3
	waypointRequests = regexp.MustCompile(
		`istio_requests_total\{[^}]*reporter="waypoint"[^}]*connection_tls_group="X25519MLKEM768",upstream_tls_group="(X25519MLKEM768|X25519|P-256|P-384)"`)
)

// TestTLSGroupMetrics checks that ztunnel reports the negotiated TLS key exchange group on its metrics.
func TestTLSGroupMetrics(t *testing.T) {
	framework.NewTest(t).
		Run(func(t framework.TestContext) {
			// HBONE through ztunnel between two ambient workloads
			a.CallOrFail(t, echo.CallOptions{
				To:    a,
				Port:  ports.HTTP,
				Count: 5,
				Check: check.OK(),
			})

			pqcutil.WaitForStats(t, i.Settings().SystemNamespace, "app=ztunnel", ztunnelStatsPort, "metrics", hybridConnections.Match)
		})
}
