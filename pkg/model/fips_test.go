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

package model

import (
	"testing"

	tls "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"

	common_features "istio.io/istio/pkg/features"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
)

func TestEnforceComplianceSignatureAlgorithms(t *testing.T) {
	cases := []struct {
		name     string
		policy   string
		in       []string
		expected []string
	}{
		{
			name:     "no policy keeps the list",
			policy:   "",
			in:       []string{"ecdsa_secp521r1_sha512", "ed25519"},
			expected: []string{"ecdsa_secp521r1_sha512", "ed25519"},
		},
		{
			name:     "fips-140-2 keeps only FIPS algorithms",
			policy:   common_features.FIPS_140_2,
			in:       []string{"ecdsa_secp521r1_sha512", "ecdsa_secp384r1_sha384", "ed25519", "rsa_pss_rsae_sha256"},
			expected: []string{"ecdsa_secp384r1_sha384", "rsa_pss_rsae_sha256"},
		},
		{
			name:     "fips-140-2 with no FIPS algorithms falls back to the default",
			policy:   common_features.FIPS_140_2,
			in:       []string{"ecdsa_secp521r1_sha512", "ed25519"},
			expected: nil,
		},
		{
			name:     "fips-140-3 clears the list",
			policy:   common_features.FIPS_140_3,
			in:       []string{"ecdsa_secp256r1_sha256"},
			expected: nil,
		},
		{
			name:     "pqc keeps the list",
			policy:   common_features.PQC,
			in:       []string{"ecdsa_secp521r1_sha512"},
			expected: []string{"ecdsa_secp521r1_sha512"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			test.SetForTest(t, &common_features.CompliancePolicy, tc.policy)
			ctx := &tls.CommonTlsContext{TlsParams: &tls.TlsParameters{SignatureAlgorithms: tc.in}}
			EnforceCompliance(ctx)
			assert.Equal(t, ctx.TlsParams.SignatureAlgorithms, tc.expected)
		})
	}
}
