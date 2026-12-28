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
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/sys/unix"
)

// kubeletCgroupReconciler tracks the object resolved by the configured path,
// rather than rule text, which stays identical when a service is recreated.
// Reconcile and Run are serialized by the dataplane lifecycle.
type kubeletCgroupReconciler struct {
	root     string
	path     string
	apply    func() error
	applied  os.FileInfo
	interval time.Duration
	// scanned, if set, is called at the end of each Run pass, once watches are
	// in place and just before waiting for the next event. Tests only.
	scanned func()
}

func newKubeletCgroupReconciler(root, path string, apply func() error) (*kubeletCgroupReconciler, error) {
	var fs unix.Statfs_t
	if err := unix.Statfs(root, &fs); err != nil {
		return nil, fmt.Errorf("inspect host cgroup mount: %w", err)
	}
	if fs.Type != unix.CGROUP2_SUPER_MAGIC {
		return nil, fmt.Errorf("kubelet cgroup matching requires a cgroup v2 mount at %s", root)
	}
	return &kubeletCgroupReconciler{
		root: root, path: filepath.Join(root, path), apply: apply, interval: time.Second,
	}, nil
}

func (r *kubeletCgroupReconciler) Reconcile() error {
	current, err := os.Stat(r.path)
	if err != nil {
		r.applied = nil
		return fmt.Errorf("resolve kubelet cgroup: %w", err)
	}
	if !current.IsDir() {
		return fmt.Errorf("kubelet cgroup is not a directory: %s", r.path)
	}
	if r.applied != nil && os.SameFile(current, r.applied) {
		return nil
	}
	// Never advance the applied identity on failure, including a replacement
	// racing with programming. The next event or periodic check retries it.
	r.applied = nil
	if err := r.apply(); err != nil {
		return fmt.Errorf("refresh kubelet cgroup probe rules: %w", err)
	}
	after, err := os.Stat(r.path)
	if err != nil {
		return err
	}
	if !os.SameFile(current, after) {
		return fmt.Errorf("kubelet cgroup changed while programming probe rules")
	}
	r.applied = after
	log.Infof("refreshed health probe rules for kubelet cgroup %s", r.path)
	return nil
}

func (r *kubeletCgroupReconciler) Run(ctx context.Context) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		log.Warnf("cannot watch kubelet cgroup; using periodic reconciliation: %v", err)
	}
	if watcher != nil {
		defer watcher.Close()
	}
	var events <-chan fsnotify.Event
	var watchErrors <-chan error
	if watcher != nil {
		events, watchErrors = watcher.Events, watcher.Errors
	}
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	var lastError string
	watched := make(map[string]os.FileInfo)
	for {
		if ctx.Err() != nil {
			return
		}
		if watcher != nil {
			// Watch ancestors before inspecting the object. Watching only the
			// leaf loses the watch on deletion and misses its replacement.
			r.updateWatches(watcher, watched)
		}
		if err := r.Reconcile(); err != nil {
			if err.Error() != lastError {
				log.Warnf("kubelet cgroup reconciliation failed; retaining restricted probe rules: %v", err)
				lastError = err.Error()
			}
		} else {
			lastError = ""
		}
		if r.scanned != nil {
			r.scanned()
		}
		// Block until something could have changed the kubelet cgroup: a
		// relevant event, the ticker, a watcher error or a closed channel.
	wait:
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			case event, ok := <-events:
				if !ok {
					events = nil
				} else if !relevantCgroupEvent(event.Op) {
					// Keep waiting without rescanning.
					continue wait
				}
			case err, ok := <-watchErrors:
				if !ok {
					watchErrors = nil
				} else {
					// Includes queue overflow. A fresh scan recovers missed events.
					log.Warnf("kubelet cgroup watcher: %v", err)
				}
			}
			break wait
		}
	}
}

// relevantCgroupEvent reports whether a watched-directory event can change
// which cgroup the kubelet path resolves to. cgroupfs also emits Write and
// Chmod events for interface files such as cgroup.events and memory.events in
// watched directories; those cannot, and on a busy node they are frequent.
func relevantCgroupEvent(op fsnotify.Op) bool {
	return op&(fsnotify.Create|fsnotify.Remove|fsnotify.Rename) != 0
}

func (r *kubeletCgroupReconciler) updateWatches(w *fsnotify.Watcher, watched map[string]os.FileInfo) {
	existing := make(map[string]bool)
	for _, path := range w.WatchList() {
		existing[path] = true
	}
	for path := filepath.Dir(r.path); ; path = filepath.Dir(path) {
		current, err := os.Stat(path)
		old := watched[path]
		if err != nil || old == nil || !os.SameFile(current, old) || !existing[path] {
			// A renamed directory can retain its watch. Remove that old inode's
			// watch explicitly before attaching to the replacement at this path.
			if existing[path] {
				_ = w.Remove(path)
			}
			delete(watched, path)
			if err == nil {
				err = w.Add(path)
				if err == nil {
					watched[path] = current
				}
			}
			if err != nil && !os.IsNotExist(err) {
				log.Debugf("cannot watch cgroup directory %s: %v", path, err)
			}
		}
		if path == r.root || path == filepath.Dir(path) {
			break
		}
	}
}
