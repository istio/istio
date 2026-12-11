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

package inject

import "testing"

func TestUpdateImageTypeLeavesDigestUnchanged(t *testing.T) {
	const digest = "1.32.0@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	cases := []struct {
		tag       string
		imageType string
		want      string
	}{
		{digest, ImageTypeDistroless, digest},
		{digest, ImageTypeDebug, digest},
		{digest, ImageTypeDefault, digest},
		{digest, "", digest},
		{"1.32.0", ImageTypeDistroless, "1.32.0-distroless"},
		{"1.32.0-distroless", ImageTypeDebug, "1.32.0-debug"},
		{"1.32.0", ImageTypeDefault, "1.32.0"},
		{"1.32.0", "", "1.32.0"},
	}
	for _, tc := range cases {
		if got := updateImageTypeIfPresent(tc.tag, tc.imageType); got != tc.want {
			t.Errorf("updateImageTypeIfPresent(%q, %q) = %q, want %q", tc.tag, tc.imageType, got, tc.want)
		}
	}
}
