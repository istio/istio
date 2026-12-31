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
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
)

func TestApplyMeshSignatureAlgorithms(t *testing.T) {
	ctx := &tls.CommonTlsContext{}
	ApplyMeshSignatureAlgorithms(ctx)
	assert.Equal(t, ctx.GetTlsParams().GetSignatureAlgorithms(), MeshSignatureAlgorithms)

	// The applied list is a copy, so callers cannot mutate the shared default.
	ctx.TlsParams.SignatureAlgorithms[0] = "changed"
	assert.Equal(t, MeshSignatureAlgorithms[0], "mldsa44")

	existing := &tls.CommonTlsContext{TlsParams: &tls.TlsParameters{CipherSuites: []string{"c"}}}
	ApplyMeshSignatureAlgorithms(existing)
	assert.Equal(t, existing.GetTlsParams().GetCipherSuites(), []string{"c"})
	assert.Equal(t, slices.Contains(existing.GetTlsParams().GetSignatureAlgorithms(), "mldsa65"), true)
}

func TestEnforceComplianceSignatureAlgorithms(t *testing.T) {
	cases := []struct {
		policy string
		want   []string
	}{
		{policy: "", want: MeshSignatureAlgorithms},
		{policy: common_features.FIPS_140_2, want: nil},
		{policy: common_features.FIPS_140_3, want: nil},
		{policy: common_features.PQC, want: MeshSignatureAlgorithms},
	}

	for _, tc := range cases {
		t.Run("policy "+tc.policy, func(t *testing.T) {
			test.SetForTest(t, &common_features.CompliancePolicy, tc.policy)
			ctx := &tls.CommonTlsContext{}
			ApplyMeshSignatureAlgorithms(ctx)
			EnforceCompliance(ctx)
			assert.Equal(t, ctx.GetTlsParams().GetSignatureAlgorithms(), tc.want)
		})
	}
}

func TestApplyMeshSignatureAlgorithmsFIPS(t *testing.T) {
	for _, policy := range []string{common_features.FIPS_140_2, common_features.FIPS_140_3} {
		t.Run(policy, func(t *testing.T) {
			test.SetForTest(t, &common_features.CompliancePolicy, policy)
			ctx := &tls.CommonTlsContext{}
			ApplyMeshSignatureAlgorithms(ctx)
			assert.Equal(t, len(ctx.GetTlsParams().GetSignatureAlgorithms()), 0)
		})
	}
}
