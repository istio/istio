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
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
	"istio.io/istio/tests/util/leak"
)

func TestMain(m *testing.M) {
	leak.CheckMain(m)
}

func TestWatcher(t *testing.T) {
	dir := t.TempDir()
	w, err := CreateFileWatcher(dir)
	assert.NoError(t, err)
	t.Cleanup(w.Close)
	write := func(name string) {
		assert.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o644))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	write("waited")
	assert.NoError(t, w.Wait(ctx))

	// Close with an event nobody reads
	write("unread")
	w.Close()
	w.Close()
	// A queued event may still be delivered before the closed channel is seen
	retry.UntilOrFail(t, func() bool { return w.Wait(ctx) == errWatcherClosed }, retry.Timeout(5*time.Second))
}
