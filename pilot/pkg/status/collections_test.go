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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/revisions"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
)

func TestStatusReplayOnTagChange(t *testing.T) {
	stop := test.NewStop(t)
	tw := &replayTagWatcher{}
	collections := NewStatusCollections(tw, stop)

	type objectStatus = krt.ObjectWithStatus[*v1.ConfigMap, string]
	current := &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "matched"},
		Data:       map[string]string{"status": "current"},
	}
	stale := &v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "stale"}}
	statuses := krt.NewMutableCollection(nil, []objectStatus{
		{Obj: current, Status: "current"},
		{Obj: stale, Status: "desired"},
	}, krt.WithStop(stop))
	RegisterStatus(collections, statuses.AsCollection(), func(obj *v1.ConfigMap) string { return obj.Data["status"] })

	wait := func(syncers []krt.Syncer) {
		t.Helper()
		for _, syncer := range syncers {
			if !syncer.WaitUntilSynced(stop) {
				t.Fatal("status handler did not sync")
			}
		}
	}

	first := &replayStatusQueue{}
	syncers := collections.SetQueue(first)
	tw.notify(false)
	wait(syncers)
	assert.Equal(t, first.values(), nil)

	// An ownership change alone must refresh stale status but not rewrite matching status.
	tw.notify(true)
	assert.Equal(t, first.values(), []string{"desired"})
	tw.notify(false)
	assert.Equal(t, first.values(), []string{"desired"})

	// A tag notification while inactive cannot replay onto an old leader's queue.
	collections.UnsetQueue()
	tw.notify(true)
	assert.Equal(t, first.values(), []string{"desired"})

	// Registration for a new leader must immediately process current, owned status.
	second := &replayStatusQueue{}
	wait(collections.SetQueue(second))
	assert.Equal(t, second.values(), []string{"desired"})
	tw.notify(false)
	tw.notify(true)
	assert.Equal(t, second.values(), []string{"desired", "desired"})
	assert.Equal(t, first.values(), []string{"desired"})
}

// TestStatusWrittenOntoComputedObject is a regression test for status being dropped when the store, which is a separate
// cache from the status collection, has not observed the object yet.
func TestStatusWrittenOntoComputedObject(t *testing.T) {
	stop := test.NewStop(t)
	tw := &replayTagWatcher{}
	tw.owned.Store(true)
	collections := NewStatusCollections(tw, stop)

	written := make(chan config.Config, 1)
	mgr := &Manager{workers: NewWorkerPool(func(c *config.Config) {
		written <- *c
	}, func(Resource) *config.Config {
		return nil
	}, 10)}
	mgr.Start(stop)

	route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "route", ResourceVersion: "5", Generation: 2}}
	desired := gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{
		ParentRef:      gatewayv1.ParentReference{Name: "gateway"},
		ControllerName: "istio.io/test",
	}}}}
	type objectStatus = krt.ObjectWithStatus[*gatewayv1.HTTPRoute, gatewayv1.HTTPRouteStatus]
	statuses := krt.NewMutableCollection(nil, []objectStatus{{Obj: route, Status: desired}}, krt.WithStop(stop))
	RegisterStatus(collections, statuses.AsCollection(), func(r *gatewayv1.HTTPRoute) gatewayv1.HTTPRouteStatus { return r.Status })

	collections.SetQueue(mgr.CreateGenericController(func(s Manipulator, context any) {
		s.SetInner(context)
	}))
	tw.notify(true)

	var got config.Config
	select {
	case got = <-written:
	case <-time.After(10 * time.Second):
		t.Fatal("status was not written")
	}
	assert.Equal(t, got.ResourceVersion, "5")
	assert.Equal(t, got.Status, any(&desired))
	assert.Equal(t, route.Status, gatewayv1.HTTPRouteStatus{})
}

type replayTagWatcher struct {
	revisions.TagWatcher
	owned   atomic.Bool
	handler revisions.TagHandler
}

func (w *replayTagWatcher) AddHandler(handler revisions.TagHandler) { w.handler = handler }
func (w *replayTagWatcher) IsMine(metav1.ObjectMeta) bool           { return w.owned.Load() }

func (w *replayTagWatcher) notify(owned bool) {
	w.owned.Store(owned)
	w.handler(nil) // Ownership may change even if the watcher reports the same set of tag names.
}

type replayStatusQueue struct {
	mu     sync.Mutex
	writes []string
}

func (q *replayStatusQueue) EnqueueStatusUpdateResource(value any, _ Resource) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.writes = append(q.writes, *value.(*string))
}

func (q *replayStatusQueue) values() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]string(nil), q.writes...)
}
