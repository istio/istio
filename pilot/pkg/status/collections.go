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
	"strconv"
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	schematypes "istio.io/istio/pkg/config/schema/kubetypes"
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
}

// NewStatusCollections registers one replay callback before the tag watcher starts.
func NewStatusCollections(tagWatcher revisions.TagWatcher, stop <-chan struct{}) *StatusCollections {
	s := &StatusCollections{
		tagWatcher: tagWatcher,
		tagsReady:  make(chan struct{}),
		stop:       stop,
	}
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
	})
	return s
}

func (s *StatusCollections) UnsetQueue() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unsetQueue()
}

func (s *StatusCollections) unsetQueue() {
	s.queue = nil
	for _, act := range s.active {
		act.UnregisterHandler()
	}
	s.active = nil
}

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

func reconcileStatus[I controllers.Object, IS any](
	statusWriter Queue,
	desired krt.ObjectWithStatus[I, IS],
	event controllers.EventType,
	getStatus func(I) IS,
	tagWatcher revisions.TagWatcher,
) {
	// A delete means the object left the status collection, for example because it is no longer
	// managed by this controller. The status written for a delete is empty, not desired.Status, so
	// the live status matching the previous desired status does not mean there is nothing to write.
	if event != controllers.EventDelete && krt.Equal(getStatus(desired.Obj), desired.Status) {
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
		if q, ok := statusWriter.(conditionalClearQueue); ok {
			// Another controller may take over the object before the worker runs. Only clear
			// status that this controller previously observed or computed.
			previous := desired.PreviousObject()
			q.enqueueConditionalStatusClear(conditionalStatusClear{
				empty:    wanted,
				previous: []any{copyStatus(getStatus(previous)), copyStatus(desired.Status)},
				uid:      string(desired.Obj.GetUID()),
			}, statusResource(desired.Obj))
			log.Debugf("Enqueued status clear for %v %v", desired.ResourceName(), desired.Obj.GetResourceVersion())
			return
		}
	}
	enqueueStatus(statusWriter, desired.Obj, wanted)
	log.Debugf("Enqueued status update for %v %v: %v", desired.ResourceName(), desired.Obj.GetResourceVersion(), wanted)
}

func ownsStatus(watcher revisions.TagWatcher, obj controllers.Object) bool {
	return watcher.IsMine(metav1.ObjectMeta{Namespace: obj.GetNamespace(), Name: obj.GetName(), Labels: obj.GetLabels()})
}

func enqueueStatus[T any](sw Queue, obj controllers.Object, ws T) {
	sw.EnqueueStatusUpdateResource(ws, statusResource(obj))
}

func statusResource(obj controllers.Object) Resource {
	// TODO: this is a bit awkward since the status controller is reading from crdstore. I suppose it works -- it just means
	// we cannot remove Gateway API types from there.
	return Resource{
		GroupVersionResource: schematypes.GvrFromObject(obj),
		Namespace:            obj.GetNamespace(),
		Name:                 obj.GetName(),
		Generation:           strconv.FormatInt(obj.GetGeneration(), 10),
	}
}
