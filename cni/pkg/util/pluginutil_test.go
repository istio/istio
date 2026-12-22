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
	"testing"
	"time"

	"istio.io/istio/tests/util/leak"
)

func TestMain(m *testing.M) {
	leak.CheckMain(m)
}

func TestWatcherCloseReleasesGoroutine(t *testing.T) {
	dir := t.TempDir()
	w, err := CreateFileWatcher(dir)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("read")
	select {
	case <-w.Events:
	case <-time.After(5 * time.Second):
		t.Fatal("no event delivered")
	}
	// Nobody reads any further, so the watcher goroutine blocks sending the next event.
	write("unread")
	time.Sleep(100 * time.Millisecond)
	w.Close()
	w.Close()
}
