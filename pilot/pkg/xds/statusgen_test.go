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

package xds

import (
	"testing"

	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pkg/spiffe"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/sets"
)

func TestStatusGenCallerNamespaceFilter(t *testing.T) {
	test.SetForTest(t, &features.DebugEndpointAuthAllowedNamespaces, sets.New("allowed-ns"))
	sg := &StatusGen{Server: &DiscoveryServer{}}

	cases := []struct {
		name string
		auth bool
		id   *spiffe.Identity
		want string
	}{
		{"auth disabled", false, &spiffe.Identity{Namespace: "other"}, ""},
		{"no identity", true, nil, ""},
		{"system namespace", true, &spiffe.Identity{Namespace: "istio-system"}, ""},
		{"allowlisted namespace", true, &spiffe.Identity{Namespace: "allowed-ns"}, ""},
		{"other namespace", true, &spiffe.Identity{Namespace: "other"}, "other"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			test.SetForTest(t, &features.EnableDebugEndpointAuth, tt.auth)
			assert.Equal(t, sg.callerNamespaceFilter(&model.Proxy{VerifiedIdentity: tt.id}), tt.want)
		})
	}
}
