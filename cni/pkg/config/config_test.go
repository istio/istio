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

package config

import (
	"testing"

	"istio.io/istio/pkg/test/util/assert"
)

func TestNormalizeKubeletCgroupPath(t *testing.T) {
	for _, value := range []string{"", "system.slice/kubelet.service", "/system.slice/kubelet.service/"} {
		actual, err := NormalizeKubeletCgroupPath(value)
		assert.NoError(t, err)
		expected := "system.slice/kubelet.service"
		if value == "" {
			expected = ""
		}
		assert.Equal(t, actual, expected)
	}
	for _, value := range []string{"/", ".", "//", "../kubelet", "system.slice/../kubelet", "a b", "a\nb", `a"b`, `a\b`} {
		t.Run(value, func(t *testing.T) {
			_, err := NormalizeKubeletCgroupPath(value)
			assert.Error(t, err)
		})
	}
}
