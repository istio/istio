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

	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/tests/util/leak"
)

func TestMain(m *testing.M) {
	// The jwks resolver tests fetch from mock servers listening on 127.0.0.1, which the loopback
	// block would reject; TestJwksBlockedIP re-enables it to test the default.
	features.BlockLoopbackInJWKSURIs = false
	// CheckMain asserts that no goroutines are leaked after a test package exits.
	leak.CheckMain(m)
}
