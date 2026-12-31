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

package nodeagent

import (
	"testing"
	"time"

	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
)

func TestKeyedMutex(t *testing.T) {
	var k keyedMutex
	unlockA := k.Lock("a")

	// another key does not wait for "a"
	unlockB := k.Lock("b")
	assert.Equal(t, k.len(), 2)
	unlockB()

	// a second holder of "a" waits until the first one unlocks
	locked := make(chan struct{})
	go func() {
		unlock := k.Lock("a")
		close(locked)
		unlock()
	}()
	retry.UntilOrFail(t, func() bool { return k.refs("a") == 2 }, retry.Timeout(5*time.Second))
	select {
	case <-locked:
		t.Fatal("second Lock returned while the key was held")
	default:
	}
	unlockA()
	<-locked

	retry.UntilOrFail(t, func() bool { return k.len() == 0 }, retry.Timeout(5*time.Second))
}
