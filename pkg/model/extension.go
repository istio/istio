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
	"net/url"
	"strings"
)

// ParseExtensionModuleURL parses the URL of a Wasm or dynamic module binary. A URL without
// a "://" scheme separator is an OCI reference, such as "ghcr.io/org/module:v1" or
// "localhost:5000/module:v1". It gets the oci scheme before parsing, so a registry
// host with a port is not mistaken for a URL scheme.
//
// Validation and xDS generation must both use this function, so that they agree on how a URL is read.
// It accepts the same URLs as the CEL isURL check in the CRD: url.ParseRequestURI must succeed,
// and url.Parse then builds the result, because ParseRequestURI does not split off a fragment.
func ParseExtensionModuleURL(moduleURL string) (*url.URL, error) {
	if !strings.Contains(moduleURL, "://") {
		moduleURL = "oci://" + moduleURL
	}
	if _, err := url.ParseRequestURI(moduleURL); err != nil {
		return nil, err
	}
	return url.Parse(moduleURL)
}
