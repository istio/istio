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

// Package ingress provides a read-only view of Kubernetes ingress resources
// as an ingress rule configuration type store

package status

import (
	"fmt"
	"strconv"
	"sync"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	"istio.io/istio/pilot/pkg/serviceregistry/ambient/statusqueue"
	"istio.io/istio/pkg/activenotifier"
	schematypes "istio.io/istio/pkg/config/schema/kubetypes"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/log"
	"istio.io/istio/pkg/revisions"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/util/sets"
)

type statusRegistration struct {
	subscribe func(*activeStatusQueue) krt.HandlerRegistration
	replay    func(Queue)
}

// Use a separate identity for each activation so an in-flight handler from a previous
// activation cannot enqueue on either the old or the current queue.
type activeStatusQueue struct{ Queue }

// StatusCollections stores a variety of collections that can write status.
// These can be fed into a queue which can be dynamically changed (to handle leader election)
type StatusCollections struct {
	mu            sync.Mutex
	registrations []statusRegistration
	active        []krt.HandlerRegistration
	queue         *activeStatusQueue
	tagWatcher    revisions.TagWatcher
	tagsReady     chan struct{}
	stop          <-chan struct{}

	// writeQueue writes status to the cluster while writeEnabled is set; see SetWriter.
	writeQueue   *statusqueue.StatusQueue
	writeEnabled *activenotifier.ActiveNotifier
	startWriter  sync.Once
	client       kube.Client
	merge        MergeFunc
}

// NewStatusCollections registers one replay callback before the tag watcher starts.
func NewStatusCollections(tagWatcher revisions.TagWatcher, stop <-chan struct{}) *StatusCollections {
	s := &StatusCollections{
		tagWatcher:   tagWatcher,
		tagsReady:    make(chan struct{}),
		stop:         stop,
		writeEnabled: activenotifier.New(false),
	}
	s.writeQueue = statusqueue.NewQueue(s.writeEnabled)
	go func() {
		<-stop
		// A queue that never ran must be shut down explicitly.
		s.startWriter.Do(s.writeQueue.ShutDownEarly)
	}()
	tagWatcher.AddHandler(func(sets.String) {
		s.mu.Lock()
		defer s.mu.Unlock()

		// TagWatcher also calls us when it has loaded the initial tags. An empty
		// tag list alone does not mean the ownership decision is unchanged.
		select {
		case <-s.tagsReady:
		default:
			close(s.tagsReady)
		}
		if s.queue != nil {
			for _, reg := range s.registrations {
				reg.replay(s.queue.Queue)
			}
		}
		s.writeQueue.Resync()
	})
	return s
}

func (s *StatusCollections) UnsetQueue() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unsetQueue()
}

func (s *StatusCollections) unsetQueue() {
	s.writeEnabled.StoreAndNotify(false)
	s.queue = nil
	for _, act := range s.active {
		act.UnregisterHandler()
	}
	s.active = nil
}

// SetWriter starts writing status to the cluster, until UnsetQueue is called.
// Status is always written onto the latest object the status collection computed status from, with its
// resourceVersion, so a write cannot be lost to a lagging cache. Once the status collection no longer computes status
// for an object, its status is cleared. merge, if set, is applied to the live and desired status right before writing.
func (s *StatusCollections) SetWriter(client kube.Client, merge MergeFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unsetQueue()
	s.client, s.merge = client, merge
	s.startWriter.Do(func() {
		go s.writeQueue.Run(s.stop)
	})
	s.writeEnabled.StoreAndNotify(true)
}

// SetQueue sends desired status to queue instead of writing it. It is intended for tests.
func (s *StatusCollections) SetQueue(queue Queue) []krt.Syncer {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unsetQueue()
	s.queue = &activeStatusQueue{queue}
	s.active = slices.Map(s.registrations, func(reg statusRegistration) krt.HandlerRegistration {
		return reg.subscribe(s.queue)
	})
	return slices.Map(s.active, func(e krt.HandlerRegistration) krt.Syncer {
		return e
	})
}

// RegisterStatus takes a status collection and registers it to be managed by the status queue.
// krt.ObjectWithStatus, in theory, can contain anything in the "object" field. This function requires it to contain
// the current live *status*, and a passed in getStatus to extract it from the object.
// It will then compare the live status to the desired status to determine whether to write or not.
// A tag change also replays the status collection, because gaining ownership alone does not change its objects.
func RegisterStatus[I controllers.Object, IS any](
	s *StatusCollections,
	statusCol krt.StatusCollection[I, IS],
	getStatus func(I) IS,
) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Registrations happen while building the controller, before SetWriter starts the queue.
	statusqueue.RegisterReconciler(s.writeQueue, fmt.Sprintf("status-%d", len(s.registrations)), statusCol, func(key string) error {
		return writeLatestStatus(s, statusCol, getStatus, key)
	})
	s.registrations = append(s.registrations, statusRegistration{
		subscribe: func(queue *activeStatusQueue) krt.HandlerRegistration {
			return statusCol.Register(func(o krt.Event[krt.ObjectWithStatus[I, IS]]) {
				select {
				case <-s.tagsReady:
				case <-s.stop:
					return
				}

				s.mu.Lock()
				defer s.mu.Unlock()
				if s.queue != queue {
					return
				}

				// Replay and ordinary events share this lock. Read the current status
				// so an older event cannot overwrite a newer value replayed from List.
				latest := o.Latest()
				if current := statusCol.GetKey(latest.ResourceName()); current != nil {
					reconcileStatus(queue.Queue, *current, controllers.EventUpdate, getStatus, s.tagWatcher)
				} else if o.Event == controllers.EventDelete {
					reconcileStatus(queue.Queue, latest, o.Event, getStatus, s.tagWatcher)
				}
			})
		},
		replay: func(queue Queue) {
			for _, desired := range statusCol.List() {
				reconcileStatus(queue, desired, controllers.EventUpdate, getStatus, s.tagWatcher)
			}
		},
	})
}

// writeLatestStatus writes the latest desired status for key.
func writeLatestStatus[I controllers.Object, IS any](
	s *StatusCollections,
	statusCol krt.StatusCollection[I, IS],
	getStatus func(I) IS,
	key string,
) error {
	select {
	case <-s.tagsReady:
	case <-s.stop:
		return nil
	}
	s.mu.Lock()
	client, merge := s.client, s.merge
	s.mu.Unlock()
	if !s.writeEnabled.CurrentlyActive() {
		return nil
	}
	current := statusCol.GetKey(key)
	if current == nil {
		return clearStatus(s, client, merge, getStatus, key)
	}
	if !ownsStatus(s.tagWatcher, current.Obj) {
		return nil
	}
	err := writeStatus(client, current.Obj, &current.Status, getStatus, merge)
	if kerrors.IsConflict(err) {
		// The object changed since the status collection computed status for it. Once the collection observes the
		// newer object, the key is enqueued again, so there is no need to retry with the outdated one.
		log.Debugf("conflict writing status for %v, waiting for the newer object: %v", key, err)
		return nil
	}
	return err
}

// clearStatus clears the status of an object we no longer compute status for, for example because it no longer
// belongs to our class. Nothing will enqueue the key again, so this reads the current object from the API server,
// and returns an error to retry on conflicts.
func clearStatus[I controllers.Object, IS any](s *StatusCollections, client kube.Client, merge MergeFunc, getStatus func(I) IS, key string) error {
	namespace, name, _ := cache.SplitMetaNamespaceKey(key)
	obj, err := getLatest[I](client, namespace, name)
	if err != nil {
		// Not found means the object was deleted, so there is no status to clear.
		return controllers.IgnoreNotFound(err)
	}
	if !ownsStatus(s.tagWatcher, obj) {
		return nil
	}
	var empty IS
	return writeStatus(client, obj, &empty, getStatus, merge)
}

func reconcileStatus[I controllers.Object, IS any](
	statusWriter Queue,
	desired krt.ObjectWithStatus[I, IS],
	event controllers.EventType,
	getStatus func(I) IS,
	tagWatcher revisions.TagWatcher,
) {
	if krt.Equal(getStatus(desired.Obj), desired.Status) {
		// We want the same status we already have! No need for a write so skip this.
		// Note: the Equals() function on ObjectWithStatus does not compare these. It only compares "old live + desired" == "new live + desired".
		// So if either the live OR the desired status changes, this callback will trigger.
		// Here, we do smarter filtering and can just check whether we meet the desired state.
		log.Debugf("suppress change for %v %v", desired.ResourceName(), desired.Obj.GetResourceVersion())
		return
	}
	if !ownsStatus(tagWatcher, desired.Obj) {
		log.Debugf("suppress change for %v %v because it does not belong to my revision", desired.ResourceName(), desired.Obj.GetResourceVersion())
		return
	}
	wanted := &desired.Status
	if event == controllers.EventDelete {
		// if the object is being deleted, we should not reset status
		var empty IS
		wanted = &empty
	}
	enqueueStatus(statusWriter, desired.Obj, wanted)
	log.Debugf("Enqueued status update for %v %v: %v", desired.ResourceName(), desired.Obj.GetResourceVersion(), wanted)
}

func ownsStatus(watcher revisions.TagWatcher, obj controllers.Object) bool {
	return watcher.IsMine(metav1.ObjectMeta{Namespace: obj.GetNamespace(), Name: obj.GetName(), Labels: obj.GetLabels()})
}

func enqueueStatus[T any](sw Queue, obj controllers.Object, ws T) {
	// TODO: this is a bit awkward since the status controller is reading from crdstore. I suppose it works -- it just means
	// we cannot remove Gateway API types from there.
	res := Resource{
		GroupVersionResource: schematypes.GvrFromObject(obj),
		Namespace:            obj.GetNamespace(),
		Name:                 obj.GetName(),
		Generation:           strconv.FormatInt(obj.GetGeneration(), 10),
	}
	sw.EnqueueStatusUpdateResource(ws, res)
}
