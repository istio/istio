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

package filebasedtlsorigination

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"path"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"istio.io/istio/pkg/test/env"
	"istio.io/istio/pkg/test/framework"
	"istio.io/istio/pkg/test/framework/components/echo"
	"istio.io/istio/pkg/test/framework/components/echo/check"
	"istio.io/istio/pkg/test/framework/components/namespace"
	"istio.io/istio/pkg/test/framework/resource"
	"istio.io/istio/pkg/test/util/file"
	"istio.io/istio/pkg/test/util/retry"
)

const (
	clientCRLSecretName = "test-destination-rule-crl"
	clientCRLDir        = "/etc/certs/crl"
	clientCRLKey        = "ca.crl"
	crlFixtureDir       = "tests/testdata/certs"
	emptyCRLFixture     = "empty.crl"
)

func createClientCRLSecret(ctx resource.Context, ns namespace.Instance) error {
	emptyCRL, err := file.AsBytes(path.Join(env.IstioSrc, crlFixtureDir, emptyCRLFixture))
	if err != nil {
		return err
	}
	_, err = ctx.Clusters().Default().Kube().CoreV1().Secrets(ns.Name()).Create(context.Background(), &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: clientCRLSecretName},
		Data:       map[string][]byte{clientCRLKey: emptyCRL},
	}, metav1.CreateOptions{})
	return err
}

func TestDestinationRuleCRLRotation(t *testing.T) {
	framework.NewTest(t).Run(func(t framework.TestContext) {
		emptyCRL := file.AsBytesOrFail(t, path.Join(env.IstioSrc, crlFixtureDir, emptyCRLFixture))
		// The revoked CRL lists the serial of the backend's dns/cert-chain.pem.
		revokedCRL := file.AsBytesOrFail(t, path.Join(env.IstioSrc, crlFixtureDir, "ca.crl"))

		workload := client[0].WorkloadsOrFail(t)[0]
		from := client[0].WithWorkloads(workload)
		cluster := workload.Cluster()
		ns := appNS.Name()
		port := server.PortForName("http")
		t.ConfigIstio().Eval(ns, map[string]any{
			"Host": server.ClusterLocalFQDN(),
			"Port": port.ServicePort,
			"CRL":  path.Join(clientCRLDir, clientCRLKey),
		}, `
apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata:
  name: file-crl
spec:
  exportTo: ["."]
  host: {{.Host}}
  workloadSelector:
    matchLabels:
      app: client
  trafficPolicy:
    portLevelSettings:
    - port:
        number: {{.Port}}
      connectionPool:
        http:
          maxRequestsPerConnection: 1
      tls:
        mode: SIMPLE
        sni: server.default.svc
        subjectAltNames: ["server.default.svc"]
        caCertificates: /etc/certs/custom/root-cert.pem
        caCrl: {{.CRL}}
---
apiVersion: networking.istio.io/v1alpha3
kind: EnvoyFilter
metadata:
  name: file-crl-disable-tls-resumption
spec:
  workloadSelector:
    labels:
      app: client
  configPatches:
  - applyTo: CLUSTER
    match:
      context: SIDECAR_OUTBOUND
      cluster:
        service: {{.Host}}
        portNumber: {{.Port}}
    patch:
      operation: MERGE
      value:
        transport_socket:
          name: envoy.transport_sockets.tls
          typed_config:
            "@type": type.googleapis.com/envoy.extensions.transport_sockets.tls.v3.UpstreamTlsContext
            max_session_keys: 0
`).ApplyOrFail(t)

		updateCRL := func(crl []byte) error {
			patch, err := json.Marshal(map[string]map[string][]byte{"data": {clientCRLKey: crl}})
			if err != nil {
				return err
			}
			_, err = cluster.Kube().CoreV1().Secrets(ns).Patch(context.Background(), clientCRLSecretName,
				types.MergePatchType, patch, metav1.PatchOptions{})
			return err
		}

		t.CleanupConditionally(func() {
			if err := updateCRL(emptyCRL); err != nil {
				t.Errorf("restore CRL Secret: %v", err)
			}
		})

		call := func(expected echo.Checker) error {
			_, err := from.Call(echo.CallOptions{
				To:                      server,
				Count:                   1,
				NewConnectionPerRequest: true,
				Port:                    port,
				Retry:                   echo.Retry{NoRetry: true},
				Check:                   expected,
			})
			return err
		}
		wait := func(f func() error) {
			t.Helper()
			retry.UntilSuccessOrFail(t, f, retry.Delay(time.Second), retry.Timeout(3*time.Minute))
		}
		waitForLog := func(since metav1.Time, message string) {
			t.Helper()
			wait(func() error {
				logs, err := cluster.PodLogsWithOptions(t.Context(), workload.PodName(), ns, &v1.PodLogOptions{
					Container: "istio-proxy",
					SinceTime: &since,
				})
				if err != nil {
					return err
				}
				if !strings.Contains(logs, message) {
					return fmt.Errorf("sidecar %s has not logged %q since %s", workload.PodName(), message, since)
				}
				return nil
			})
		}

		wait(func() error { return call(check.OK()) })

		revokedSince := metav1.Now()
		if err := updateCRL(revokedCRL); err != nil {
			t.Fatalf("rotate to revoked CRL: %v", err)
		}
		verifyFailure := check.Status(http.StatusServiceUnavailable)
		const revokedLog = "certificate revoked"
		wait(func() error { return call(verifyFailure) })
		waitForLog(revokedSince, revokedLog)

		// A valid PEM envelope with invalid DER must reach Envoy's CRL parser.
		malformedSince := metav1.Now()
		malformedCRL := pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: []byte{0x30, 0x00}})
		if err := updateCRL(malformedCRL); err != nil {
			t.Fatalf("rotate to malformed CRL: %v", err)
		}
		waitForLog(malformedSince, "Failed to reload certificates: Failed to load CRL")
		lastGoodSince := metav1.Now()
		if err := call(verifyFailure); err != nil {
			t.Fatalf("Envoy lost the last valid CRL after rejecting the malformed update: %v", err)
		}
		waitForLog(lastGoodSince, revokedLog)

		if err := updateCRL(emptyCRL); err != nil {
			t.Fatalf("rotate to empty CRL: %v", err)
		}
		wait(func() error { return call(check.OK()) })
	})
}
