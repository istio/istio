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

	"istio.io/istio/istioctl/pkg/util"
	"istio.io/istio/pkg/test/framework"
	"istio.io/istio/pkg/test/framework/components/echo"
	"istio.io/istio/pkg/test/framework/components/echo/check"
	"istio.io/istio/pkg/test/framework/components/echo/common/deployment"
	"istio.io/istio/pkg/test/framework/components/echo/common/ports"
	pqcutil "istio.io/istio/tests/integration/security/pqc/util"
)

const istiodStatsPort = 15014

var (
	// e.g. istio_requests_total{reporter="destination",...,connection_tls_group="X25519MLKEM768",...} 3
	hybridRequests = regexp.MustCompile(`istio_requests_total\{[^}]*reporter="destination"[^}]*connection_tls_group="X25519MLKEM768"`)
	// e.g. listener.0.0.0.0_8443.ssl.curves.X25519MLKEM768: 1
	hybridListenerCurves = regexp.MustCompile(`(?m)^listener\..*\.ssl\.curves\.X25519MLKEM768: [1-9]`)
	// e.g. pilot_tls_connections{resumed="false",tls_group="X25519MLKEM768",tls_version="TLSv1.3"} 4
	hybridIstiodConnections = regexp.MustCompile(`(?m)^pilot_tls_connections\{[^}]*tls_group="X25519MLKEM768"[^}]*\} [1-9]`)
)

// TestTLSGroupMetrics checks that sidecars and istiod report the negotiated TLS key exchange group
// on their metrics.
func TestTLSGroupMetrics(t *testing.T) {
	framework.NewTest(t).
		Run(func(t framework.TestContext) {
			// sidecar to sidecar mTLS
			a.CallOrFail(t, echo.CallOptions{
				To:    a,
				Port:  ports.HTTP,
				Count: 5,
				Check: check.OK(),
			})

			// istio-agent XDS and CA connections
			t.NewSubTest("istiod reports hybrid connections").Run(func(t framework.TestContext) {
				pqcutil.WaitForStats(t, i.Settings().SystemNamespace, "app=istiod", istiodStatsPort, "metrics", hybridIstiodConnections.Match)
			})

			t.NewSubTest("sidecar metrics carry connection_tls_group").Run(func(t framework.TestContext) {
				pqcutil.WaitForStats(t, internalNs.Name(), "app="+deployment.ASvc, util.DefaultProxyAdminPort, "stats/prometheus",
					hybridRequests.Match)
			})
		})
}
