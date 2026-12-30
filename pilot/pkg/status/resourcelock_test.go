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

package status

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/util/sets"
)

// TestLockLoop is a regression test for an issue that cause infinite loops in the worker handler
func TestLockLoop(t *testing.T) {
	mgr := NewManager(nil)
	g := make(chan struct{}, 10)
	fakefunc := func(status Manipulator, context any) {
	}
	allowWork := make(chan struct{})
	c1 := mgr.CreateIstioStatusController(fakefunc)
	wp := NewWorkerPool(func(c *config.Config) error {
		g <- struct{}{}
		<-allowWork
		return nil
	}, func(resource Resource) *config.Config {
		return &config.Config{
			Meta: config.Meta{Generation: 11},
		}
	}, 10)
	go wp.Run(test.NewContext(t))

	r1 := Resource{
		GroupVersionResource: schema.GroupVersionResource{
			Group:   "r1",
			Version: "r1",
		},
		Namespace:  "r1",
		Name:       "r1",
		Generation: "11",
	}
	r2 := Resource{
		GroupVersionResource: schema.GroupVersionResource{
			Group:   "r2",
			Version: "r2",
		},
		Namespace:  "r2",
		Name:       "r2",
		Generation: "12",
	}
	// Add a resource that takes a while
	wp.Push(r1, c1, nil)
	// Once it is in progress, and another resource
	<-g
	wp.Push(r2, c1, nil)
	// Now add the first resource again. This should be queued up
	wp.Push(r1, c1, nil)
	// In the issue we are regression testing, the time between now and closing AllowWork would infinite loop
	// Unfortunately, we don't really have a way to assert this is not infinite looping beyond looking at the logs manually..
	time.Sleep(time.Millisecond)
	// And should complete once we unblock the work
	close(allowWork)
	<-g
}

func TestResourceLock_Lock(t *testing.T) {
	g := NewGomegaWithT(t)
	r1 := Resource{
		GroupVersionResource: schema.GroupVersionResource{
			Group:   "r1",
			Version: "r1",
		},
		Namespace:  "r1",
		Name:       "r1",
		Generation: "11",
	}
	r1a := Resource{
		GroupVersionResource: schema.GroupVersionResource{
			Group:   "r1",
			Version: "r1",
		},
		Namespace:  "r1",
		Name:       "r1",
		Generation: "12",
	}
	var runCount int32
	x := make(chan struct{})
	y := make(chan struct{})
	mgr := NewManager(nil)
	fakefunc := func(status Manipulator, context any) {
		x <- struct{}{}
		atomic.AddInt32(&runCount, 1)
		y <- struct{}{}
	}
	c1 := mgr.CreateIstioStatusController(fakefunc)
	c2 := mgr.CreateIstioStatusController(fakefunc)
	workers := NewWorkerPool(func(_ *config.Config) error {
		return nil
	}, func(resource Resource) *config.Config {
		// The live object is at whatever generation was last observed and pushed.
		gen, _ := strconv.ParseInt(resource.Generation, 10, 64)
		return &config.Config{
			Meta: config.Meta{Generation: gen},
		}
	}, 10)
	ctx, cancel := context.WithCancel(context.Background())
	workers.Run(ctx)
	workers.Push(r1, c1, nil)
	workers.Push(r1, c2, nil)
	workers.Push(r1, c1, nil)
	<-x
	<-y
	<-x
	workers.Push(r1, c1, nil)
	workers.Push(r1a, c1, nil)
	<-y
	<-x
	select {
	case <-x:
		t.FailNow()
	default:
	}
	<-y
	result := atomic.LoadInt32(&runCount)
	g.Expect(result).To(Equal(int32(3)))
	cancel()
}

// TestWorkQueuePushUpdatesGeneration is a regression test for status updates being silently dropped.
// A second Push for an object that is still queued must carry the newer generation forward, otherwise
// the worker sees a generation mismatch against the live object and drops the write without retrying.
func TestWorkQueuePushUpdatesGeneration(t *testing.T) {
	g := NewWithT(t)
	wq := WorkQueue{cache: map[lockResource]cacheEntry{}}
	ctl := &Controller{}
	res := Resource{
		GroupVersionResource: schema.GroupVersionResource{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "backendtlspolicies"},
		Namespace:            "default",
		Name:                 "policy",
	}

	gen1 := res
	gen1.Generation = "1"
	wq.Push(gen1, ctl, "status for generation 1")

	// the object is updated before the worker gets to it
	gen2 := res
	gen2.Generation = "2"
	wq.Push(gen2, ctl, "status for generation 2")

	target, progress := wq.Pop(sets.New[lockResource]())
	g.Expect(target.Generation).To(Equal("2"))
	g.Expect(progress[ctl]).To(Equal("status for generation 2"))
}

// TestWorkerPoolSkipsStaleGeneration verifies the guard that stops a status computed for an old
// generation from being written over a newer object.
func TestWorkerPoolSkipsStaleGeneration(t *testing.T) {
	g := NewWithT(t)
	wrote := make(chan struct{}, 1)
	mgr := NewManager(nil)
	c := mgr.CreateIstioStatusController(func(status Manipulator, context any) {})
	workers := NewWorkerPool(func(_ *config.Config) error {
		wrote <- struct{}{}
		return nil
	}, func(_ Resource) *config.Config {
		// live object has moved on
		return &config.Config{Meta: config.Meta{Generation: 12}}
	}, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	workers.Run(ctx)

	stale := Resource{
		GroupVersionResource: schema.GroupVersionResource{Group: "r1", Version: "r1"},
		Namespace:            "r1",
		Name:                 "r1",
		Generation:           "11",
	}
	workers.Push(stale, c, nil)

	g.Consistently(wrote, 100*time.Millisecond).ShouldNot(Receive())
}

// fakeStatusStore is a minimal status store for worker tests. Writes can be made to conflict, and a hook
// can change the live status before the next read, as another controller would.
type fakeStatusStore struct {
	mu         sync.Mutex
	status     any
	conflicts  int
	writes     []any
	onConflict func(s *fakeStatusStore)
}

func (s *fakeStatusStore) get(_ Resource) *config.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &config.Config{Meta: config.Meta{Generation: 2, UID: "uid"}, Status: s.status}
}

func (s *fakeStatusStore) write(c *config.Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes = append(s.writes, c.Status)
	if s.conflicts > 0 {
		s.conflicts--
		if s.onConflict != nil {
			s.onConflict(s)
		}
		return kerrors.NewConflict(schema.GroupResource{Resource: "listenersets"}, "ls", nil)
	}
	s.status = c.Status
	return nil
}

func (s *fakeStatusStore) result() (any, []any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status, append([]any(nil), s.writes...)
}

var statusTestResource = Resource{
	GroupVersionResource: schema.GroupVersionResource{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "listenersets"},
	Namespace:            "default",
	Name:                 "ls",
	Generation:           "2",
}

func replaceStatus(s Manipulator, context any) {
	s.SetInner(context)
}

// runStatusBatch queues all work for statusTestResource before starting a worker, so it is processed
// in a single batch, and waits for the worker to finish.
func runStatusBatch(t *testing.T, store *fakeStatusStore, work map[*Controller]any) {
	t.Helper()
	wp := NewWorkerPool(store.write, store.get, 1).(*WorkerPool)
	for c, w := range work {
		wp.q.Push(statusTestResource, c, w)
	}
	wp.maybeAddWorker()
	g := NewWithT(t)
	g.Eventually(func() bool {
		wp.lock.Lock()
		defer wp.lock.Unlock()
		return wp.workerCount == 0
	}, 5*time.Second, time.Millisecond).Should(BeTrue())
}

// TestWorkerPoolAppliesClearBeforeUpdate covers a ListenerSet moving between two controllers that share a
// status manager. The old owner's clear and the new owner's status land in the same batch, and the new
// owner's status must win regardless of map iteration order.
func TestWorkerPoolAppliesClearBeforeUpdate(t *testing.T) {
	g := NewWithT(t)
	mgr := NewManager(nil)
	oldOwner := mgr.CreateGenericController(replaceStatus)
	newOwner := mgr.CreateGenericController(replaceStatus)
	// Map iteration order is random, so repeat to cover both orders.
	for range 50 {
		store := &fakeStatusStore{status: "old owner status"}
		runStatusBatch(t, store, map[*Controller]any{
			oldOwner: conditionalStatusClear{empty: "", previous: []any{"old owner status"}, uid: "uid"},
			newOwner: "new owner status",
		})
		status, writes := store.result()
		g.Expect(status).To(Equal("new owner status"))
		g.Expect(writes).To(HaveLen(1))
	}
}

func TestWorkerPoolRetriesConflictingClear(t *testing.T) {
	old := statusClearRetryBackoff
	statusClearRetryBackoff = time.Millisecond
	t.Cleanup(func() { statusClearRetryBackoff = old })
	mgr := NewManager(nil)
	oldOwner := mgr.CreateGenericController(replaceStatus)
	clearRequest := conditionalStatusClear{empty: "", previous: []any{"old owner status"}, uid: "uid"}

	t.Run("status unchanged after conflict", func(t *testing.T) {
		g := NewWithT(t)
		// A metadata-only update makes the first write conflict without changing status.
		store := &fakeStatusStore{status: "old owner status", conflicts: 1}
		runStatusBatch(t, store, map[*Controller]any{oldOwner: clearRequest})
		status, writes := store.result()
		g.Expect(status).To(Equal(""))
		g.Expect(writes).To(HaveLen(2))
	})

	t.Run("new owner writes after conflict", func(t *testing.T) {
		g := NewWithT(t)
		store := &fakeStatusStore{status: "old owner status", conflicts: 1, onConflict: func(s *fakeStatusStore) {
			s.status = "new owner status"
		}}
		runStatusBatch(t, store, map[*Controller]any{oldOwner: clearRequest})
		status, writes := store.result()
		g.Expect(status).To(Equal("new owner status"))
		g.Expect(writes).To(HaveLen(1))
	})

	t.Run("retries are bounded", func(t *testing.T) {
		g := NewWithT(t)
		store := &fakeStatusStore{status: "old owner status", conflicts: 100}
		runStatusBatch(t, store, map[*Controller]any{oldOwner: clearRequest})
		status, writes := store.result()
		g.Expect(status).To(Equal("old owner status"))
		g.Expect(writes).To(HaveLen(maxStatusClearConflictRetries + 1))
	})

	t.Run("ordinary updates are not retried", func(t *testing.T) {
		g := NewWithT(t)
		store := &fakeStatusStore{status: "old owner status", conflicts: 1}
		runStatusBatch(t, store, map[*Controller]any{oldOwner: "updated status"})
		status, writes := store.result()
		g.Expect(status).To(Equal("old owner status"))
		g.Expect(writes).To(HaveLen(1))
	})
}
