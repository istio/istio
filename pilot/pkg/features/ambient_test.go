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

package features

import (
	"strings"
	"testing"

	"istio.io/istio/pkg/env"
)

func TestAmbientDescription(t *testing.T) {
	cases := []struct {
		name string
		got  string
		want string
	}{
		{
			name: "bool defaults differ",
			got:  ambientDescription(true, false, "If true, X."),
			want: "If true, X. Defaults to true when PILOT_ENABLE_AMBIENT=true.",
		},
		{
			name: "bool defaults equal",
			got:  ambientDescription(false, false, "If true, X."),
			want: "If true, X.",
		},
		{
			name: "uint32 defaults equal",
			got:  ambientDescription(uint32(0), uint32(0), "Window size."),
			want: "Window size.",
		},
		{
			name: "string defaults differ",
			got:  ambientDescription("a", "b", "Mode."),
			want: "Mode. Defaults to a when PILOT_ENABLE_AMBIENT=true.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Fatalf("got %q, want %q", tc.got, tc.want)
			}
		})
	}
}

// The generated environment variable reference is built from env.VarDescriptions() without
// PILOT_ENABLE_AMBIENT, so variables whose default changes with ambient must say so in their description.
func TestAmbientDefaultsDocumented(t *testing.T) {
	descriptions := map[string]string{}
	for _, v := range env.VarDescriptions() {
		descriptions[v.Name] = v.Description
	}
	const note = "Defaults to true when PILOT_ENABLE_AMBIENT=true."
	for _, name := range []string{
		"PILOT_ENABLE_AMBIENT_WAYPOINTS",
		"PILOT_ENABLE_SENDING_HBONE",
		"PILOT_ENABLE_SIDECAR_LISTENING_HBONE",
		"AMBIENT_ENABLE_STATUS",
		"ENABLE_INGRESS_WAYPOINT_ROUTING",
		"AMBIENT_ENABLE_MULTI_NETWORK_WAYPOINT",
	} {
		d, ok := descriptions[name]
		if !ok {
			t.Fatalf("%s is not registered", name)
		}
		if !strings.HasSuffix(d, note) {
			t.Errorf("%s description %q does not document its ambient default", name, d)
		}
	}
	// Variables with the same default either way are left unchanged.
	if d := descriptions["PILOT_PREFER_SENDING_HBONE"]; strings.Contains(d, "PILOT_ENABLE_AMBIENT=true") {
		t.Errorf("PILOT_PREFER_SENDING_HBONE description should not mention the ambient default: %q", d)
	}
}
