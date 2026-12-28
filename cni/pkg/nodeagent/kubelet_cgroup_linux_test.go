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
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
)

func cgroupFixture(t *testing.T, apply func() error) *kubeletCgroupReconciler {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "system.slice", "kubelet.service")
	assert.NoError(t, os.MkdirAll(path, 0o755))
	return &kubeletCgroupReconciler{root: root, path: path, apply: apply, interval: time.Second}
}

func replaceCgroup(t *testing.T, path string) {
	t.Helper()
	// Keep the old directory alive so this test cannot accidentally reuse its inode.
	assert.NoError(t, os.Rename(path, path+".old"))
	assert.NoError(t, os.Mkdir(path, 0o755))
}

func TestKubeletCgroupReconcile(t *testing.T) {
	calls := 0
	r := cgroupFixture(t, func() error { calls++; return nil })
	assert.NoError(t, r.Reconcile())
	assert.NoError(t, r.Reconcile())
	assert.Equal(t, calls, 1)
	replaceCgroup(t, r.path)
	assert.NoError(t, r.Reconcile())
	assert.Equal(t, calls, 2)
}

func TestKubeletCgroupRetriesFailedApply(t *testing.T) {
	calls := 0
	r := cgroupFixture(t, func() error {
		calls++
		if calls == 1 {
			return errors.New("iptables failed")
		}
		return nil
	})
	assert.Error(t, r.Reconcile())
	assert.NoError(t, r.Reconcile())
	assert.Equal(t, calls, 2)
}

func TestKubeletCgroupAbsentDoesNotApply(t *testing.T) {
	calls := 0
	r := cgroupFixture(t, func() error { calls++; return nil })
	assert.NoError(t, r.Reconcile())
	assert.NoError(t, os.Rename(r.path, r.path+".old"))
	assert.Error(t, r.Reconcile())
	assert.Equal(t, calls, 1)
	assert.NoError(t, os.Mkdir(r.path, 0o755))
	assert.NoError(t, r.Reconcile())
	assert.Equal(t, calls, 2)
}

func TestKubeletCgroupReplacementDuringApply(t *testing.T) {
	calls := 0
	var r *kubeletCgroupReconciler
	r = cgroupFixture(t, func() error {
		calls++
		if calls == 1 {
			replaceCgroup(t, r.path)
		}
		return nil
	})
	assert.Error(t, r.Reconcile())
	assert.NoError(t, r.Reconcile())
	assert.Equal(t, calls, 2)
}

func TestKubeletCgroupWatch(t *testing.T) {
	calls := atomic.Int32{}
	r := cgroupFixture(t, func() error { calls.Add(1); return nil })
	// A long interval proves filesystem events, rather than polling, repair it.
	r.interval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	waitFor := func(want int32) {
		t.Helper()
		retry.UntilSuccessOrFail(t, func() error {
			if calls.Load() < want {
				return errors.New("waiting for reconciliation")
			}
			return nil
		}, retry.Timeout(5*time.Second), retry.Delay(10*time.Millisecond))
	}
	waitFor(1)
	replaceCgroup(t, r.path)
	waitFor(2)
	// Replacing the parent invalidates its watch as well. The root watch must
	// discover the new parent and leaf and rebuild the watch hierarchy.
	parent := filepath.Dir(r.path)
	assert.NoError(t, os.Rename(parent, parent+".old"))
	assert.NoError(t, os.MkdirAll(r.path, 0o755))
	waitFor(3)
	// The new parent's watch must follow subsequent leaf replacements too.
	replaceCgroup(t, r.path)
	waitFor(4)
}

func TestKubeletCgroupIgnoresIrrelevantEvents(t *testing.T) {
	r := cgroupFixture(t, func() error { return nil })
	// A long interval means only filesystem events can start a pass.
	r.interval = time.Hour
	parent := filepath.Dir(r.path)
	// Stand-ins for cgroupfs interface files, created before Run so their
	// Create events are not part of the test.
	files := []string{filepath.Join(parent, "cgroup.events"), filepath.Join(parent, "memory.events")}
	for _, f := range files {
		assert.NoError(t, os.WriteFile(f, nil, 0o644))
	}
	scans := atomic.Int32{}
	r.scanned = func() { scans.Add(1) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	waitFor := func(want int32) {
		t.Helper()
		retry.UntilSuccessOrFail(t, func() error {
			if scans.Load() < want {
				return errors.New("waiting for scan")
			}
			return nil
		}, retry.Timeout(5*time.Second), retry.Delay(10*time.Millisecond))
	}
	// The first pass has finished, so the watches are in place.
	waitFor(1)
	modes := []os.FileMode{0o600, 0o644}
	for i := range 10 {
		for _, f := range files {
			assert.NoError(t, os.WriteFile(f, []byte{byte(i)}, 0o644))
			assert.NoError(t, os.Chmod(f, modes[i%2]))
		}
	}
	// inotify delivers events in order, so once this Create has woken the
	// loop, every Write and Chmod before it has been read and skipped.
	assert.NoError(t, os.Mkdir(filepath.Join(parent, "sentinel"), 0o755))
	waitFor(2)
	// Leave time for any extra passes a regression would start.
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, scans.Load(), int32(2))
}

func TestRelevantCgroupEvent(t *testing.T) {
	cases := []struct {
		op   fsnotify.Op
		want bool
	}{
		{fsnotify.Create, true},
		{fsnotify.Remove, true},
		{fsnotify.Rename, true},
		{fsnotify.Write, false},
		{fsnotify.Chmod, false},
		{fsnotify.Write | fsnotify.Chmod, false},
		// Coalesced events count if any part is relevant.
		{fsnotify.Write | fsnotify.Create, true},
		{fsnotify.Chmod | fsnotify.Remove, true},
	}
	for _, tt := range cases {
		t.Run(tt.op.String(), func(t *testing.T) {
			assert.Equal(t, relevantCgroupEvent(tt.op), tt.want)
		})
	}
}

func TestKubeletCgroupPeriodicRetry(t *testing.T) {
	calls := atomic.Int32{}
	r := cgroupFixture(t, func() error {
		if calls.Add(1) == 1 {
			return errors.New("transient failure")
		}
		return nil
	})
	r.interval = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	retry.UntilSuccessOrFail(t, func() error {
		if calls.Load() < 2 {
			return errors.New("waiting for retry")
		}
		return nil
	}, retry.Timeout(5*time.Second), retry.Delay(10*time.Millisecond))
}

func TestKubeletCgroupRequiresV2(t *testing.T) {
	_, err := newKubeletCgroupReconciler(t.TempDir(), "kubelet.service", func() error { return nil })
	assert.Error(t, err)
}
