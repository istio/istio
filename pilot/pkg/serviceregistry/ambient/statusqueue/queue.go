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

package statusqueue

import (
	"sync"

	"k8s.io/apimachinery/pkg/types"

	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pkg/activenotifier"
	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/kube/kclient"
	"istio.io/istio/pkg/kube/krt"
	istiolog "istio.io/istio/pkg/log"
)

var log = istiolog.RegisterScope("status", "status reporting")

type StatusQueue struct {
	queue controllers.Queue

	// reporters is a mapping of unique controller name -> status information.
	// Note: this is user facing in the fieldManager!
	reporters map[string]statusReporter

	// statusEnabled keeps track if we are currently statusEnabled status. This is set to 'true' when we are currently the leader.
	// This is awkward in order to plumb through the leader status from the top of the process down to this controller.
	// We want to meet these requirements:
	// * When we start leading, we MUST process all existing items (and then any updates of course)
	// * When we stop leading, we MUST not write status any longer
	// * When we stop leading, we SHOULD do as little work as possible
	// To do this, we keep track of an ActiveNotifier which stores the current state (leading or not) and notifies us on changes.
	statusEnabled *activenotifier.ActiveNotifier
}

// statusItem represents the objects stored on the queue
type statusItem struct {
	Key      string
	Reporter string
}

// NewQueue builds a new status queue. ActiveNotifier must be provided.
func NewQueue(statusEnabled *activenotifier.ActiveNotifier) *StatusQueue {
	sq := &StatusQueue{
		reporters:     make(map[string]statusReporter),
		statusEnabled: statusEnabled,
	}
	statusEnabled.AddHandler(func(active bool) {
		if active {
			// If we are set to active, tell all the reporters to re-list the current state
			// This ensures we process any existing objects when we become the leader.
			for _, r := range sq.reporters {
				r.relist()
			}
		}
	})
	sq.queue = controllers.NewQueue("ambient status",
		controllers.WithGenericReconciler(sq.reconcile),
		controllers.WithMaxAttempts(5))
	return sq
}

// Run starts the queue, which will process items until the channel is closed
func (q *StatusQueue) Run(stop <-chan struct{}) {
	for _, r := range q.reporters {
		r.start()
	}
	q.queue.Run(stop)
}

// reconcile processes a single queue item
func (q *StatusQueue) reconcile(raw any) error {
	key := raw.(statusItem)
	log := log.WithLabels("key", key.Key)
	log.Debugf("reconciling status")

	reporter, f := q.reporters[key.Reporter]
	if !f {
		log.Fatalf("impossible; an item was enqueued with an unknown reporter")
	}
	return reporter.reconcile(key.Key, log)
}

// StatusWriter is a type that can write status messages
type StatusWriter interface {
	// GetStatusTarget returns the metadata about the object we are writing to
	GetStatusTarget() model.TypedObject
	// GetConditions returns a set of conditions for the object
	GetConditions(map[string]model.Condition) model.ConditionSet
}

// statusReporter is a generics-erased object storing context on how to write status for a given type.
type statusReporter struct {
	reconcile func(key string, log *istiolog.Scope) error
	relist    func()
	start     func()
}

// writtenStatus remembers, per collection key, the entry whose status this reporter last wrote.
// A derived collection can drop an entry while the Kubernetes object it describes still exists, for
// example a Service converted to ExternalName. The collection key (such as namespace/hostname) does not
// identify that object, so the last written entry is kept to retract the status it wrote.
type writtenStatus[T StatusWriter] struct {
	mu sync.Mutex
	// byKey maps collection key -> last written entry.
	byKey map[string]T
	// byTarget maps status target -> collection keys whose last written entry targets it.
	byTarget map[model.TypedObject]map[string]struct{}
}

func newWrittenStatus[T StatusWriter]() *writtenStatus[T] {
	return &writtenStatus[T]{
		byKey:    map[string]T{},
		byTarget: map[model.TypedObject]map[string]struct{}{},
	}
}

func (w *writtenStatus[T]) keys() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	keys := make([]string, 0, len(w.byKey))
	for k := range w.byKey {
		keys = append(keys, k)
	}
	return keys
}

func (w *writtenStatus[T]) get(key string) (T, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	v, ok := w.byKey[key]
	return v, ok
}

func (w *writtenStatus[T]) forget(key string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.forgetLocked(key)
}

func (w *writtenStatus[T]) forgetLocked(key string) {
	prev, ok := w.byKey[key]
	if !ok {
		return
	}
	delete(w.byKey, key)
	target := prev.GetStatusTarget()
	if keys := w.byTarget[target]; keys != nil {
		delete(keys, key)
		if len(keys) == 0 {
			delete(w.byTarget, target)
		}
	}
}

func (w *writtenStatus[T]) record(key string, obj T) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.forgetLocked(key)
	w.byKey[key] = obj
	target := obj.GetStatusTarget()
	if w.byTarget[target] == nil {
		w.byTarget[target] = map[string]struct{}{}
	}
	w.byTarget[target][key] = struct{}{}
}

// targetedByOther reports whether some key other than except last wrote status to target and still
// has an entry in the collection. Several entries can describe one object, for example the per-host
// entries of a ServiceEntry, and the status must stay while any of them remains.
func (w *writtenStatus[T]) targetedByOther(target model.TypedObject, except string, exists func(string) bool) bool {
	w.mu.Lock()
	var keys []string
	for k := range w.byTarget[target] {
		if k != except {
			keys = append(keys, k)
		}
	}
	w.mu.Unlock()
	for _, k := range keys {
		if exists(k) {
			return true
		}
	}
	return false
}

// Register registers a collection to have status reconciled.
// The Collection is expected to produce objects that implement StatusWriter, which tells us what status to write.
// The name is user facing, and ends up as a fieldManager for server-side-apply. It must be unique.
func Register[T StatusWriter](q *StatusQueue, name string, col krt.Collection[T], getPatcher func(T) (kclient.Patcher, map[string]model.Condition)) {
	written := newWrittenStatus[T]()
	exists := func(key string) bool { return col.GetKey(key) != nil }

	// retract removes the conditions this reporter wrote to the target of prev, unless another
	// entry still reports status for that target.
	retract := func(key string, prev T, log *istiolog.Scope) error {
		target := prev.GetStatusTarget()
		if written.targetedByOther(target, key, exists) {
			return nil
		}
		patcher, currentConditions := getPatcher(prev)
		if patcher == nil {
			return nil
		}
		cleared := model.ConditionSet{}
		for t := range prev.GetConditions(currentConditions) {
			cleared[t] = nil
		}
		status := translateToPatch(target, cleared, currentConditions)
		if status == nil {
			log.Debugf("no status to retract from %v", target)
			return nil
		}
		log.Debugf("retracting status from %v with patch %v", target, string(status))
		return controllers.IgnoreNotFound(patcher.ApplyStatus(target.Name, target.Namespace, types.ApplyPatchType, status, name))
	}

	sr := statusReporter{
		reconcile: func(key string, log *istiolog.Scope) error {
			o := col.GetKey(key)
			prev, hadPrev := written.get(key)
			if o == nil {
				// The entry left the derived collection. That happens when the Kubernetes object is
				// deleted, but also when a live object stops being part of the collection, so retract
				// the status previously written for it if the object is still there.
				if !hadPrev {
					log.Infof("object is removed, no action needed")
					return nil
				}
				if err := retract(key, prev, log); err != nil {
					return err
				}
				written.forget(key)
				return nil
			}
			obj := *o
			// The same collection key can move to a different object, for example when a Service
			// becomes ExternalName and a ServiceEntry with the same hostname takes its place.
			if hadPrev && prev.GetStatusTarget() != obj.GetStatusTarget() {
				if err := retract(key, prev, log); err != nil {
					return err
				}
			}
			// Fetch the client to apply patches, and the set of current conditions
			patcher, currentConditions := getPatcher(obj)
			if patcher == nil {
				written.forget(key)
				return nil
			}
			// Turn the conditions into a patch. Using currentConditions, this will determine whether we can skip the patch entirely
			// or if we need to send an empty patch. With an empty patch, SSA will automatically prune out anything *we* (identified by the fieldManager) wrote.
			//
			// This gives us essentially the same behavior as always writing, but saves a lot of writes... with the caveat of one race condition:
			// the object can change between when we fetch the currentConditions and apply the patch.
			// * Condition was there, but is now removed: No problem, we will at worst do a patch that wasn't needed.
			// * Condition was not there, but now it was added: clearly some other controller is writing the same type as us, which is not really allowed.
			targetObject := obj.GetStatusTarget()
			status := translateToPatch(targetObject, obj.GetConditions(currentConditions), currentConditions)

			if status == nil {
				log.Debugf("no status to write")
				written.record(key, obj)
				return nil
			}
			log.Debugf("writing patch %v", string(status))
			// Pass name as the fieldManager. This ensures we have a unique value there.
			// This means we could have multiple unique writers for the same object, as long as they have a unique set of conditions.
			if err := controllers.IgnoreNotFound(patcher.ApplyStatus(targetObject.Name, targetObject.Namespace, types.ApplyPatchType, status, name)); err != nil {
				return err
			}
			written.record(key, obj)
			return nil
		},
		relist: func() {
			log.Debugf("processing snapshot")
			for _, obj := range col.List() {
				q.queue.Add(statusItem{
					Key:      krt.GetKey(obj),
					Reporter: name,
				})
			}
			// Entries that left the collection while this instance was not the leader were not enqueued,
			// so revisit every key whose status was written earlier and retract it if it is gone.
			for _, key := range written.keys() {
				q.queue.Add(statusItem{
					Key:      key,
					Reporter: name,
				})
			}
		},
		start: func() {
			col.RegisterBatch(func(events []krt.Event[T]) {
				if !q.statusEnabled.CurrentlyActive() {
					return
				}
				for _, o := range events {
					ol := o.Latest()
					key := krt.GetKey(ol)
					log.Debugf("registering key for processing: %s", key)
					q.queue.Add(statusItem{
						Key:      key,
						Reporter: name,
					})
				}
			}, true)
		},
	}
	q.reporters[name] = sr
}
