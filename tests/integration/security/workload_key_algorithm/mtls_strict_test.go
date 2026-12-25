//go:build integ

//  Copyright Istio Authors
//
//  Licensed under the Apache License, Version 2.0 (the "License");
//  you may not use this file except in compliance with the License.
//  You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
//  Unless required by applicable law or agreed to in writing, software
//  distributed under the License is distributed on an "AS IS" BASIS,
//  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
//  See the License for the specific language governing permissions and
//  limitations under the License.

package workloadkeyalgorithm

import (
	"crypto/ecdsa"
	"crypto/mldsa"
	"crypto/x509"
	"encoding/pem"
	"strings"
	"testing"

	"istio.io/istio/pkg/test/framework"
	"istio.io/istio/pkg/test/framework/components/echo"
	"istio.io/istio/pkg/test/framework/components/echo/check"
	"istio.io/istio/pkg/test/framework/components/echo/common/ports"
	"istio.io/istio/pkg/test/framework/components/echo/deployment"
	"istio.io/istio/pkg/test/framework/resource/config/apply"
	"istio.io/istio/tests/integration/security/util/cert"
)

const (
	peerAuthenticationConfig = `
apiVersion: security.istio.io/v1
kind: PeerAuthentication
metadata:
  name: default
  namespace: {{.AppNamespace}}
spec:
  mtls:
    mode: STRICT
`

	// The explicit ECDSA_P256 value overrides the mesh default. An empty proxyMetadata map
	// would be merged with the mesh default and keep ML_DSA_65.
	ecdsaProxyConfig = `{"proxyMetadata":{"WORKLOAD_KEY_ALGORITHM":"ECDSA_P256"}}`
)

// serverCert returns the leaf certificate that server presents to client over mTLS.
func serverCert(t framework.TestContext, client echo.Instance, server echo.Target) *x509.Certificate {
	t.Helper()
	certPEMs := cert.DumpCertFromSidecar(t, client, server, "http")
	block, _ := pem.Decode([]byte(strings.Join(certPEMs, "\n")))
	if block == nil {
		t.Fatal("failed to parse certificate PEM")
	}

	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("failed to parse certificate: %v", err)
	}

	return certificate
}

func requireMLDSA65(t framework.TestContext, certificate *x509.Certificate) {
	t.Helper()
	if certificate.PublicKeyAlgorithm != x509.MLDSA {
		t.Fatalf("public key used in cert is not ML-DSA: %v", certificate.PublicKeyAlgorithm)
	}

	pub, ok := certificate.PublicKey.(*mldsa.PublicKey)
	if !ok {
		t.Fatalf("unexpected public key type %T", certificate.PublicKey)
	}

	if pub.Parameters() != mldsa.MLDSA65() {
		t.Fatalf("ML-DSA parameter set is %v, want ML-DSA-65", pub.Parameters())
	}
}

func TestStrictMTLS(t *testing.T) {
	framework.
		NewTest(t).
		Run(func(t framework.TestContext) {
			ns := apps.EchoNamespace.Namespace.Name()
			args := map[string]string{"AppNamespace": ns}
			t.ConfigIstio().Eval(ns, args, peerAuthenticationConfig).ApplyOrFail(t, apply.Wait)

			client := apps.EchoNamespace.A[0]
			server := apps.EchoNamespace.B[0]
			client.CallOrFail(t, echo.CallOptions{
				To:    server,
				Port:  echo.Port{Name: "http"},
				Count: 1,
				Check: check.OK(),
			})

			requireMLDSA65(t, serverCert(t, client, server))
		})
}

// TestMixedKeyAlgorithms checks an ML-DSA workload and an ECDSA workload under STRICT mTLS.
func TestMixedKeyAlgorithms(t *testing.T) {
	framework.
		NewTest(t).
		Run(func(t framework.TestContext) {
			ns := apps.EchoNamespace.Namespace
			args := map[string]string{"AppNamespace": ns.Name()}
			t.ConfigIstio().Eval(ns.Name(), args, peerAuthenticationConfig).ApplyOrFail(t, apply.Wait)

			ecdsaApp := deployment.New(t).
				WithConfig(echo.Config{
					Service:        "ecdsa",
					Namespace:      ns,
					ServiceAccount: true,
					Ports:          ports.All(),
					Subsets: []echo.SubsetConfig{{
						Annotations: map[string]string{
							"proxy.istio.io/config": ecdsaProxyConfig,
						},
					}},
				}).
				BuildOrFail(t)[0]
			mldsaApp := apps.EchoNamespace.A[0]

			// Check each side's key type before sending application traffic.
			requireMLDSA65(t, serverCert(t, ecdsaApp, mldsaApp))

			ecdsaCert := serverCert(t, mldsaApp, ecdsaApp)
			ecdsaPub, ok := ecdsaCert.PublicKey.(*ecdsa.PublicKey)
			if !ok {
				t.Fatalf("public key used in cert is not ECDSA: %T", ecdsaCert.PublicKey)
			}

			if ecdsaPub.Curve.Params().Name != "P-256" {
				t.Fatalf("ECDSA curve is %s, want P-256", ecdsaPub.Curve.Params().Name)
			}

			for _, pair := range []struct{ from, to echo.Instance }{
				{mldsaApp, ecdsaApp},
				{ecdsaApp, mldsaApp},
			} {
				pair.from.CallOrFail(t, echo.CallOptions{
					To:    pair.to,
					Port:  echo.Port{Name: "http"},
					Count: 1,
					Check: check.OK(),
				})
			}
		})
}
