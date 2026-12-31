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

	"istio.io/istio/pkg/test/util/assert"
)

func TestParseExtensionModuleURL(t *testing.T) {
	for _, tc := range []struct {
		url    string
		scheme string
		host   string
		want   string
	}{
		{url: "ghcr.io/istio/module:v1", scheme: "oci", host: "ghcr.io", want: "oci://ghcr.io/istio/module:v1"},
		{url: "localhost:5000/module:v1", scheme: "oci", host: "localhost:5000", want: "oci://localhost:5000/module:v1"},
		{url: "127.0.0.1:5000/module:v1", scheme: "oci", host: "127.0.0.1:5000", want: "oci://127.0.0.1:5000/module:v1"},
		{url: "oci://registry:5000/module:v1", scheme: "oci", host: "registry:5000", want: "oci://registry:5000/module:v1"},
		{url: "https://example.com/module.so", scheme: "https", host: "example.com", want: "https://example.com/module.so"},
		{url: "file:///opt/module.so", scheme: "file", host: "", want: "file:///opt/module.so"},
	} {
		t.Run(tc.url, func(t *testing.T) {
			u, err := ParseExtensionModuleURL(tc.url)
			assert.NoError(t, err)
			assert.Equal(t, u.Scheme, tc.scheme)
			assert.Equal(t, u.Host, tc.host)
			assert.Equal(t, u.String(), tc.want)
		})
	}
	// Each of these is rejected by the CEL isURL check in the CRD.
	for _, url := range []string{"http://foo\x7fbar", ":#0", "://example.com/module.so"} {
		if _, err := ParseExtensionModuleURL(url); err == nil {
			t.Fatalf("expected an error for %q", url)
		}
	}
}
