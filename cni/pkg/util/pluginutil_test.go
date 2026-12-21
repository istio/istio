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

package util

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"istio.io/istio/pkg/test/util/retry"
)

func TestWatcherCloseReleasesGoroutine(t *testing.T) {
	dir := t.TempDir()
	before := runtime.NumGoroutine()

	w, err := CreateFileWatcher(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Nobody reads Events, so the watcher goroutine blocks sending the first event.
	for _, name := range []string{"a", "b", "c"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	w.Close()
	w.Close()

	retry.UntilOrFail(t, func() bool { return runtime.NumGoroutine() <= before },
		retry.Timeout(5*time.Second), retry.Message("watcher goroutine leaked"))
}
