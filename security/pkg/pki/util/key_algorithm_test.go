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

package util

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"reflect"
	"strings"
	"testing"
	"time"
)

type keyAlgorithmCase struct {
	algorithm KeyAlgorithm
	pubAlg    x509.PublicKeyAlgorithm
	rsaBits   int
	curve     elliptic.Curve
	mldsa     mldsa.Parameters
}

func keyAlgorithmCases() []keyAlgorithmCase {
	return []keyAlgorithmCase{
		{algorithm: KeyAlgorithmRSA2048, pubAlg: x509.RSA, rsaBits: 2048},
		{algorithm: KeyAlgorithmRSA3072, pubAlg: x509.RSA, rsaBits: 3072},
		{algorithm: KeyAlgorithmRSA4096, pubAlg: x509.RSA, rsaBits: 4096},
		{algorithm: KeyAlgorithmECDSAP256, pubAlg: x509.ECDSA, curve: elliptic.P256()},
		{algorithm: KeyAlgorithmECDSAP384, pubAlg: x509.ECDSA, curve: elliptic.P384()},
		{algorithm: KeyAlgorithmMLDSA44, pubAlg: x509.MLDSA, mldsa: mldsa.MLDSA44()},
		{algorithm: KeyAlgorithmMLDSA65, pubAlg: x509.MLDSA, mldsa: mldsa.MLDSA65()},
		{algorithm: KeyAlgorithmMLDSA87, pubAlg: x509.MLDSA, mldsa: mldsa.MLDSA87()},
	}
}

func parseCSRPem(t *testing.T, csrPem []byte) *x509.CertificateRequest {
	t.Helper()
	block, _ := pem.Decode(csrPem)
	if block == nil {
		t.Fatal("failed to decode CSR PEM")
	}

	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Fatalf("failed to parse CSR: %v", err)
	}

	if err := csr.CheckSignature(); err != nil {
		t.Fatalf("CSR signature invalid: %v", err)
	}

	return csr
}

func TestGenCSRKeyAlgorithms(t *testing.T) {
	for _, tc := range keyAlgorithmCases() {
		t.Run(string(tc.algorithm), func(t *testing.T) {
			csrPem, keyPem, err := GenCSR(CertOptions{Host: "test_ca.com", Org: "MyOrg", KeyAlgorithm: tc.algorithm})
			if err != nil {
				t.Fatalf("GenCSR: %v", err)
			}

			csr := parseCSRPem(t, csrPem)
			if csr.PublicKeyAlgorithm != tc.pubAlg {
				t.Fatalf("public key algorithm = %v, want %v", csr.PublicKeyAlgorithm, tc.pubAlg)
			}

			switch pub := csr.PublicKey.(type) {
			case *rsa.PublicKey:
				if pub.N.BitLen() != tc.rsaBits {
					t.Errorf("RSA bits = %d, want %d", pub.N.BitLen(), tc.rsaBits)
				}
			case *ecdsa.PublicKey:
				if pub.Curve != tc.curve {
					t.Errorf("curve = %v, want %v", pub.Curve.Params().Name, tc.curve.Params().Name)
				}
			case *mldsa.PublicKey:
				if pub.Parameters() != tc.mldsa {
					t.Errorf("parameter set = %v, want %v", pub.Parameters(), tc.mldsa)
				}
			default:
				t.Fatalf("unexpected public key type %T", pub)
			}

			// The returned private key must be parseable and match the CSR.
			key, err := ParsePemEncodedKey(keyPem)
			if err != nil {
				t.Fatalf("ParsePemEncodedKey: %v", err)
			}

			if got := publicKey(key); !reflect.DeepEqual(got, csr.PublicKey) {
				t.Errorf("private key does not match CSR public key")
			}
		})
	}
}

func TestGenCSRKeyAlgorithmOverridesLegacyOptions(t *testing.T) {
	csrPem, _, err := GenCSR(CertOptions{
		Host: "test_ca.com", KeyAlgorithm: KeyAlgorithmMLDSA65,
		ECSigAlg: EcdsaSigAlg, ECCCurve: P384Curve, RSAKeySize: 4096,
	})
	if err != nil {
		t.Fatalf("GenCSR: %v", err)
	}

	if got := parseCSRPem(t, csrPem).PublicKeyAlgorithm; got != x509.MLDSA {
		t.Errorf("public key algorithm = %v, want ML-DSA", got)
	}
}

func TestGenCSRLegacyOptions(t *testing.T) {
	cases := map[string]struct {
		options CertOptions
		pubAlg  x509.PublicKeyAlgorithm
		rsaBits int
		curve   elliptic.Curve
	}{
		"default RSA":      {options: CertOptions{RSAKeySize: 2048}, pubAlg: x509.RSA, rsaBits: 2048},
		"unusual RSA size": {options: CertOptions{RSAKeySize: 2560}, pubAlg: x509.RSA, rsaBits: 2560},
		"ECDSA no curve":   {options: CertOptions{ECSigAlg: EcdsaSigAlg}, pubAlg: x509.ECDSA, curve: elliptic.P256()},
		"ECDSA P256": {
			options: CertOptions{ECSigAlg: EcdsaSigAlg, ECCCurve: P256Curve},
			pubAlg:  x509.ECDSA,
			curve:   elliptic.P256(),
		},
		"ECDSA P384": {
			options: CertOptions{ECSigAlg: EcdsaSigAlg, ECCCurve: P384Curve},
			pubAlg:  x509.ECDSA,
			curve:   elliptic.P384(),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.options.Host = "test_ca.com"
			csrPem, _, err := GenCSR(tc.options)
			if err != nil {
				t.Fatalf("GenCSR: %v", err)
			}

			csr := parseCSRPem(t, csrPem)
			if csr.PublicKeyAlgorithm != tc.pubAlg {
				t.Fatalf("public key algorithm = %v, want %v", csr.PublicKeyAlgorithm, tc.pubAlg)
			}

			if pub, ok := csr.PublicKey.(*rsa.PublicKey); ok && pub.N.BitLen() != tc.rsaBits {
				t.Errorf("RSA bits = %d, want %d", pub.N.BitLen(), tc.rsaBits)
			}

			if pub, ok := csr.PublicKey.(*ecdsa.PublicKey); ok && pub.Curve != tc.curve {
				t.Errorf("curve = %v, want %v", pub.Curve.Params().Name, tc.curve.Params().Name)
			}
		})
	}

	if _, _, err := GenCSR(CertOptions{Host: "test_ca.com", RSAKeySize: 1024}); err == nil {
		t.Error("expected error for RSA key size below the minimum")
	}

	if _, _, err := GenCSR(CertOptions{Host: "test_ca.com", ECSigAlg: "ED25519"}); err == nil {
		t.Error("expected error for unsupported EC signature algorithm")
	}
}

func TestMLDSAPemRoundTrip(t *testing.T) {
	for _, alg := range []KeyAlgorithm{KeyAlgorithmMLDSA44, KeyAlgorithmMLDSA65, KeyAlgorithmMLDSA87} {
		for _, pkcs8 := range []bool{true, false} {
			// ML-DSA has no PKCS#1 or SEC1 form, so it is PKCS#8 whether or not requested.
			_, keyPem, err := GenCSR(CertOptions{Host: "test_ca.com", KeyAlgorithm: alg, PKCS8Key: pkcs8})
			if err != nil {
				t.Fatalf("%s pkcs8=%v: GenCSR: %v", alg, pkcs8, err)
			}

			block, _ := pem.Decode(keyPem)
			if block == nil || block.Type != blockTypePKCS8PrivateKey {
				t.Fatalf("%s pkcs8=%v: expected PKCS#8 PEM block, got %v", alg, pkcs8, block)
			}

			key, err := ParsePemEncodedKey(keyPem)
			if err != nil {
				t.Fatalf("%s: ParsePemEncodedKey: %v", alg, err)
			}

			priv, ok := key.(*mldsa.PrivateKey)
			if !ok {
				t.Fatalf("%s: parsed key is %T, want *mldsa.PrivateKey", alg, key)
			}

			want, _ := alg.GenerateKey()
			if priv.PublicKey().Parameters() != want.Public().(*mldsa.PublicKey).Parameters() {
				t.Errorf("%s: parameter set changed across round trip", alg)
			}
		}
	}
}

func TestEncodePemRejectsUnsupportedKeyWithoutPKCS8(t *testing.T) {
	type unsupportedKey struct{}
	if _, _, err := encodePem(true, []byte("csr"), unsupportedKey{}, false); err == nil {
		t.Error("expected error for a key type that has no non-PKCS#8 encoding")
	}
}

// TestSignMLDSACSR checks that RSA and ECDSA CAs issue a signature-only certificate for an ML-DSA CSR.
func TestSignMLDSACSR(t *testing.T) {
	cas := map[string]KeyAlgorithm{"RSA CA": KeyAlgorithmRSA2048, "ECDSA CA": KeyAlgorithmECDSAP256}
	for name, caAlg := range cas {
		t.Run(name, func(t *testing.T) {
			caCertPem, caKeyPem, err := GenCertKeyFromOptions(CertOptions{
				Host: "ca.example", Org: "CA", IsCA: true, IsSelfSigned: true,
				TTL: time.Hour, KeyAlgorithm: caAlg, PKCS8Key: true,
			})
			if err != nil {
				t.Fatalf("generate CA: %v", err)
			}

			caCert, err := ParsePemEncodedCertificate(caCertPem)
			if err != nil {
				t.Fatal(err)
			}

			caKey, err := ParsePemEncodedKey(caKeyPem)
			if err != nil {
				t.Fatal(err)
			}

			const host = "spiffe://cluster.local/ns/default/sa/foo"
			csrPem, _, err := GenCSR(CertOptions{Host: host, KeyAlgorithm: KeyAlgorithmMLDSA65})
			if err != nil {
				t.Fatal(err)
			}

			csr := parseCSRPem(t, csrPem)
			certDER, err := GenCertFromCSR(csr, caCert, csr.PublicKey, caKey, []string{host}, time.Hour, false)
			if err != nil {
				t.Fatalf("GenCertFromCSR: %v", err)
			}

			leaf, err := x509.ParseCertificate(certDER)
			if err != nil {
				t.Fatal(err)
			}

			if _, ok := leaf.PublicKey.(*mldsa.PublicKey); !ok {
				t.Errorf("leaf public key is %T, want *mldsa.PublicKey", leaf.PublicKey)
			}

			if leaf.KeyUsage != x509.KeyUsageDigitalSignature {
				t.Errorf("leaf key usage = %v, want digital signature only", leaf.KeyUsage)
			}

			pool := x509.NewCertPool()
			pool.AddCert(caCert)
			opts := x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}

			if _, err := leaf.Verify(opts); err != nil {
				t.Errorf("leaf does not verify against the CA: %v", err)
			}
		})
	}
}

func TestLeafKeyUsage(t *testing.T) {
	mldsaKey, _ := KeyAlgorithmMLDSA44.GenerateKey()
	ecKey, _ := KeyAlgorithmECDSAP256.GenerateKey()
	rsaKey, _ := KeyAlgorithmRSA2048.GenerateKey()
	both := x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment
	for name, tc := range map[string]struct {
		pub  any
		want x509.KeyUsage
	}{
		"ML-DSA": {mldsaKey.Public(), x509.KeyUsageDigitalSignature},
		"ECDSA":  {ecKey.Public(), both},
		"RSA":    {rsaKey.Public(), both},
	} {
		// Both template paths must agree.
		csr := &x509.CertificateRequest{PublicKey: tc.pub, Subject: pkix.Name{}}
		fromCSR, err := genCertTemplateFromCSR(csr, []string{"spiffe://cluster.local/ns/a/sa/b"}, time.Hour, false, nil)
		if err != nil {
			t.Fatal(err)
		}

		fromOpts, err := genCertTemplateFromOptions(CertOptions{TTL: time.Hour}, tc.pub)
		if err != nil {
			t.Fatal(err)
		}

		if fromCSR.KeyUsage != tc.want || fromOpts.KeyUsage != tc.want {
			t.Errorf("%s: key usage from CSR %v, from options %v, want %v",
				name, fromCSR.KeyUsage, fromOpts.KeyUsage, tc.want)
		}
	}
}

func TestGenCertKeyFromOptionsKeyAlgorithm(t *testing.T) {
	certPem, keyPem, err := GenCertKeyFromOptions(CertOptions{
		Host: "test.example", Org: "o", TTL: time.Hour, IsSelfSigned: true, IsCA: true,
		KeyAlgorithm: KeyAlgorithmMLDSA87,
	})
	if err != nil {
		t.Fatalf("GenCertKeyFromOptions: %v", err)
	}

	cert, err := ParsePemEncodedCertificate(certPem)
	if err != nil {
		t.Fatal(err)
	}

	if cert.PublicKeyAlgorithm != x509.MLDSA {
		t.Errorf("public key algorithm = %v, want ML-DSA", cert.PublicKeyAlgorithm)
	}

	if _, err := ParsePemEncodedKey(keyPem); err != nil {
		t.Errorf("key PEM does not parse: %v", err)
	}
}

func TestParseKeyAlgorithm(t *testing.T) {
	for _, tc := range keyAlgorithmCases() {
		got, err := ParseKeyAlgorithm(string(tc.algorithm))
		if err != nil || got != tc.algorithm {
			t.Errorf("ParseKeyAlgorithm(%q) = %q, %v", tc.algorithm, got, err)
		}
	}

	for _, bad := range []string{"RSA", "rsa_2048", "ML_DSA_99", " ECDSA_P256"} {
		_, err := ParseKeyAlgorithm(bad)
		if err == nil {
			t.Errorf("ParseKeyAlgorithm(%q) succeeded, want error", bad)
			continue
		}

		for _, tc := range keyAlgorithmCases() {
			if !strings.Contains(err.Error(), string(tc.algorithm)) {
				t.Errorf("error %q does not list %s", err, tc.algorithm)
			}
		}
	}
}

func TestGenerateKeyUnknownAlgorithm(t *testing.T) {
	if _, err := KeyAlgorithm("bogus").GenerateKey(); err == nil {
		t.Error("expected error for unknown algorithm")
	}
}
