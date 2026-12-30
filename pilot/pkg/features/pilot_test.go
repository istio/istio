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
	"os"
	"os/exec"
	"strings"
	"testing"

	"istio.io/istio/pkg/test/util/assert"
)

func TestParseSidecarMergeStrategy(t *testing.T) {
	for v, want := range map[string]string{
		"Disabled":                      "Disabled",
		"Inherit":                       "Inherit",
		"InheritAndMergeCatchAllEgress": "InheritAndMergeCatchAllEgress",
		"inherit":                       "Disabled",
		"Merge":                         "Disabled",
		"":                              "Disabled",
	} {
		assert.Equal(t, parseSidecarMergeStrategy(v), want)
	}
}

func TestBlockedCIDRsInTrafficExtensionFetchEnvironment(t *testing.T) {
	// The value is read at package initialization, so each scenario needs a fresh process.
	const (
		childCase = "ISTIO_TEST_BLOCKED_CIDRS_ENV_CASE"
		legacyEnv = "BLOCKED_CIDRS_IN_WASM_FETCH"
		modernEnv = "BLOCKED_CIDRS_IN_TRAFFIC_EXTENSION_FETCH"
	)
	empty := ""
	legacy, modern := "10.0.0.0/8", "192.168.0.0/16,172.16.0.0/12"
	for _, tc := range []struct {
		name           string
		legacy, modern *string
		want           []string
	}{
		{name: "defaults"},
		{name: "legacy fallback", legacy: &legacy, want: []string{"10.0.0.0/8"}},
		{name: "new variable", modern: &modern, want: []string{"192.168.0.0/16", "172.16.0.0/12"}},
		{name: "new overrides legacy", legacy: &legacy, modern: &modern, want: []string{"192.168.0.0/16", "172.16.0.0/12"}},
		{name: "explicit empty overrides legacy", legacy: &legacy, modern: &empty},
	} {
		if scenario := os.Getenv(childCase); scenario != "" {
			if scenario != tc.name {
				continue
			}
			var got []string
			for _, cidr := range BlockedCIDRsInTrafficExtensionFetch {
				got = append(got, cidr.String())
			}
			assert.Equal(t, got, tc.want)
			return
		}
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestBlockedCIDRsInTrafficExtensionFetchEnvironment$")
			for _, entry := range os.Environ() {
				name, _, _ := strings.Cut(entry, "=")
				if name != childCase && name != legacyEnv && name != modernEnv {
					cmd.Env = append(cmd.Env, entry)
				}
			}
			cmd.Env = append(cmd.Env, childCase+"="+tc.name)
			if tc.legacy != nil {
				cmd.Env = append(cmd.Env, legacyEnv+"="+*tc.legacy)
			}
			if tc.modern != nil {
				cmd.Env = append(cmd.Env, modernEnv+"="+*tc.modern)
			}
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, output)
			}
		})
	}
	if scenario := os.Getenv(childCase); scenario != "" {
		t.Fatalf("unknown scenario %q", scenario)
	}
}
