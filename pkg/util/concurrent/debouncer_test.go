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

package concurrent

import (
	"testing"
	"time"

	"istio.io/istio/pkg/util/sets"
)

func TestDebouncerClosedInput(t *testing.T) {
	events := make(chan string)
	close(events)
	stop := make(chan struct{})
	defer close(stop)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var debouncer Debouncer[string]
		debouncer.Run(events, stop, time.Millisecond, time.Millisecond, func(events sets.Set[string]) {
			t.Errorf("closed input produced synthetic events: %v", events)
		})
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("debouncer kept running after input closed")
	}
}
