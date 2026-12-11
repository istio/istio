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
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayfake "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned/fake"

	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/kclient/clienttest"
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

func TestStatusWriter(t *testing.T) {
	stop := test.NewStop(t)
	tw := &replayTagWatcher{}
	tw.owned.Store(true)
	collections := NewStatusCollections(tw, stop)

	c := kube.NewFakeClient()
	routes := clienttest.NewWriter[*gatewayv1.HTTPRoute](t, c)
	// The fake clientset does not enforce optimistic concurrency. Like CRDs, also reject unconditional updates.
	gw := c.GatewayAPI().(*gatewayfake.Clientset)
	gw.PrependReactor("update", "httproutes", func(action clienttesting.Action) (bool, runtime.Object, error) {
		obj := action.(clienttesting.UpdateAction).GetObject().(*gatewayv1.HTTPRoute).DeepCopy()
		cur, err := gw.Tracker().Get(action.GetResource(), obj.Namespace, obj.Name)
		if err != nil {
			return true, nil, err
		}
		curRV, _ := strconv.Atoi(cur.(*gatewayv1.HTTPRoute).ResourceVersion)
		if obj.ResourceVersion == "" {
			return true, nil, kerrors.NewBadRequest("resourceVersion must be specified for an update")
		}
		if obj.ResourceVersion != strconv.Itoa(curRV) {
			return true, nil, kerrors.NewConflict(action.GetResource().GroupResource(), obj.Name, nil)
		}
		obj.ResourceVersion = strconv.Itoa(curRV + 1)
		return true, obj, gw.Tracker().Update(action.GetResource(), obj, obj.Namespace)
	})
	route := routes.Create(&gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "route", ResourceVersion: "1"}})

	parents := func(names ...string) gatewayv1.HTTPRouteStatus {
		s := gatewayv1.HTTPRouteStatus{}
		for _, n := range names {
			s.Parents = append(s.Parents, gatewayv1.RouteParentStatus{
				ParentRef:      gatewayv1.ParentReference{Name: gatewayv1.ObjectName(n)},
				ControllerName: "istio.io/test",
			})
		}
		return s
	}
	type objectStatus = krt.ObjectWithStatus[*gatewayv1.HTTPRoute, gatewayv1.HTTPRouteStatus]
	statuses := krt.NewMutableCollection(nil, []objectStatus{{Obj: route, Status: parents("a")}}, krt.WithStop(stop))
	RegisterStatus(collections, statuses.AsCollection(), func(r *gatewayv1.HTTPRoute) gatewayv1.HTTPRouteStatus { return r.Status })

	collections.SetWriter(c, nil)
	tw.notify(true)
	get := func() *gatewayv1.HTTPRoute {
		r, err := gw.GatewayV1().HTTPRoutes("test").Get(t.Context(), "route", metav1.GetOptions{})
		assert.NoError(t, err)
		return r
	}
	currentParents := func() []gatewayv1.RouteParentStatus {
		return get().Status.Parents
	}
	// The status is written onto the object it was computed from; no other store needs to know about the object.
	assert.EventuallyEqual(t, currentParents, parents("a").Parents)

	// Our snapshot of the object is now stale, so this write conflicts rather than overwriting newer state.
	statuses.UpdateObject(objectStatus{Obj: route, Status: parents("b")})
	assert.Consistently(t, currentParents, parents("a").Parents, 200*time.Millisecond)
	// Once the collection observes the latest object, the desired status is written.
	latest := get()
	statuses.UpdateObject(objectStatus{Obj: latest, Status: parents("b")})
	assert.EventuallyEqual(t, currentParents, parents("b").Parents)

	// Once we no longer compute status for the object, its status is cleared, even though our snapshot is outdated.
	statuses.DeleteObject(krt.GetKey(objectStatus{Obj: route}))
	assert.EventuallyEqual(t, currentParents, nil)

	// After deactivation, nothing is written.
	collections.UnsetQueue()
	latest = get()
	statuses.UpdateObject(objectStatus{Obj: latest, Status: parents("c")})
	assert.Consistently(t, currentParents, nil)
}
