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

package security

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"istio.io/istio/pkg/config/protocol"
	"istio.io/istio/pkg/http/headers"
	"istio.io/istio/pkg/test/framework"
	"istio.io/istio/pkg/test/framework/components/echo"
	"istio.io/istio/pkg/test/framework/components/echo/check"
	"istio.io/istio/pkg/test/util/retry"
	ingressutil "istio.io/istio/tests/integration/security/sds_ingress/util"
)

const sigAlgGatewayTmpl = `
apiVersion: networking.istio.io/v1
kind: Gateway
metadata:
  name: {{ .Name }}
spec:
  selector:
    istio: {{ .GatewayLabel | default "ingressgateway" }}
  servers:
  - port:
      number: 443
      name: https
      protocol: HTTPS
    tls:
      mode: MUTUAL
      credentialName: {{ .CredentialName }}
{{- if .Algs }}
      signatureAlgorithms:
{{- range .Algs }}
      - {{ . }}
{{- end }}
{{- end }}
    hosts:
    - "{{ .Host }}"
---
apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: {{ .Name }}
spec:
  hosts:
  - "{{ .Host }}"
  gateways:
  - {{ .Name }}
  http:
  - route:
    - destination:
        host: {{ .ServiceName }}
        port:
          number: 80
`

// TLS 1.3 binds an ECDSA signature to the curve of the key. A P-521 client key must sign
// with ecdsa_secp521r1_sha512, which is not in Envoy's default verify list.
const p521Unsupported = "peer doesn't support any of the certificate's signature algorithms"

// TestMTLSGateway_SignatureAlgorithms checks that a MUTUAL gateway accepts a P-521 client
// certificate over TLS 1.3 only when signatureAlgorithms includes ecdsa_secp521r1_sha512.
func TestMTLSGateway_SignatureAlgorithms(t *testing.T) {
	framework.NewTest(t).
		Run(func(t framework.TestContext) {
			ing := i.IngressFor(t.Clusters().Default())
			if ing == nil {
				t.Skip()
			}
			credName := "sigalg-credential"
			ingressutil.CreateIngressKubeSecret(t, credName, ingressutil.Mtls, ingressutil.IngressCredentialA, false)
			p521Cert, p521Key := newP521ClientCert(t)

			type gw struct {
				Name           string
				Host           string
				Algs           []string
				CredentialName string
				ServiceName    string
				GatewayLabel   string
			}
			newGW := func(name string, algs ...string) gw {
				return gw{
					Name:           name,
					Host:           name + ".example.com",
					Algs:           algs,
					CredentialName: credName,
					ServiceName:    apps.Ns1.A.Config().ClusterLocalFQDN(),
					GatewayLabel:   i.Settings().IngressGatewayIstioLabel,
				}
			}
			// The gateway's own certificate is RSA, so each list also needs rsa_pss_rsae_sha256.
			defaultGW := newGW("sigalg-default")
			withP521 := newGW("sigalg-p521", "ecdsa_secp256r1_sha256", "rsa_pss_rsae_sha256", "ecdsa_secp521r1_sha512")
			withoutP521 := newGW("sigalg-no-p521", "ecdsa_secp256r1_sha256", "rsa_pss_rsae_sha256")
			b := t.ConfigIstio().New()
			for _, g := range []gw{defaultGW, withP521, withoutP521} {
				b.Eval(echo1NS.Name(), g, sigAlgGatewayTmpl)
			}
			b.ApplyOrFail(t)

			call := func(t framework.TestContext, host, cert, key string, c echo.Checker) {
				ing.CallOrFail(t, echo.CallOptions{
					Port: echo.Port{Protocol: protocol.HTTPS},
					HTTP: echo.HTTP{Headers: headers.New().WithHost(host).Build()},
					TLS: echo.TLS{
						CaCert:     ingressutil.CaCertA,
						Cert:       cert,
						Key:        key,
						MinVersion: "1.3",
					},
					Timeout: time.Second,
					// Certs and listeners can take a while to reach the gateway.
					Retry: echo.Retry{Options: []retry.Option{retry.Timeout(2 * time.Minute)}},
					Check: c,
				})
			}

			t.NewSubTest("default list accepts an RSA client cert").Run(func(t framework.TestContext) {
				call(t, defaultGW.Host, ingressutil.TLSClientCertA, ingressutil.TLSClientKeyA, check.OK())
			})
			t.NewSubTest("default list rejects a P-521 client cert").Run(func(t framework.TestContext) {
				call(t, defaultGW.Host, p521Cert, p521Key, check.ErrorContains(p521Unsupported))
			})
			t.NewSubTest("list with ecdsa_secp521r1_sha512 accepts a P-521 client cert").Run(func(t framework.TestContext) {
				call(t, withP521.Host, p521Cert, p521Key, check.OK())
			})
			t.NewSubTest("list without ecdsa_secp521r1_sha512 rejects a P-521 client cert").Run(func(t framework.TestContext) {
				call(t, withoutP521.Host, p521Cert, p521Key, check.ErrorContains(p521Unsupported))
			})
		})
}

// newP521ClientCert returns a client cert and key on curve P-521, signed by CaCertA.
func newP521ClientCert(t framework.TestContext) (string, string) {
	caBlock, _ := pem.Decode([]byte(ingressutil.CaCertA))
	caKeyBlock, _ := pem.Decode([]byte(ingressutil.CaPrivateKeyA))
	if caBlock == nil || caKeyBlock == nil {
		t.Fatal("failed to decode CA cert or key")
	}
	ca, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	caKey, err := x509.ParsePKCS8PrivateKey(caKeyBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "sigalg-client.example.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	if _, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM)); err != nil {
		t.Fatal(err)
	}
	return certPEM, keyPEM
}
