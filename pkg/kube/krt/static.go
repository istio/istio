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

package krt

import (
	"fmt"
	"sync"

	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/slices"
)

type StaticCollection[T any] struct {
	*staticList[T]
}

type staticList[T any] struct {
	mu             sync.RWMutex
	vals           shrinkingMap[string, T]
	eventHandlers  *handlerSet[T]
	id             collectionUID
	stop           <-chan struct{}
	collectionName string
	syncer         Syncer
	metadata       Metadata
	indexes        map[string]*staticListIndex[T]
	disabled       bool
}

func (s StaticCollection[T]) AsCollection() Collection[T] {
	return newCollection[T](s.staticList)
}

func (s StaticCollection[T]) List() []T {
	return s.ListFiltered(nil)
}

// NewStaticCollection creates a read-only collection initialized with the provided values.
// Callers that need to update the collection after creation should use NewMutableCollection.
func NewStaticCollection[T any](synced Syncer, vals []T, opts ...CollectionOption) Collection[T] {
	return NewMutableCollection(synced, vals, opts...).AsCollection()
}

// NewDisabledCollection creates a collection that is always empty. Fetching from it returns nil immediately
// without registering a dependency, so it costs nothing to pass where a collection is required but unused.
func NewDisabledCollection[T any](opts ...CollectionOption) Collection[T] {
	s := NewMutableCollection[T](nil, nil, opts...)
	s.disabled = true
	return s.AsCollection()
}

// NewMutableCollection creates a StaticCollection that callers can update directly.
func NewMutableCollection[T any](synced Syncer, vals []T, opts ...CollectionOption) StaticCollection[T] {
	o := buildCollectionOptions(opts...)
	if o.name == "" {
		o.name = fmt.Sprintf("Static[%v]", ptr.TypeName[T]())
	}

	res := make(map[string]T, len(vals))
	for _, v := range vals {
		k := GetKey(v)
		if _, dupe := res[k]; dupe && EnableAssertions {
			panic(fmt.Sprintf("duplicate key %q in %v; the collection would silently drop an entry", k, o.name))
		}
		res[k] = v
	}

	if synced == nil {
		synced = alwaysSynced{}
	}

	sl := &staticList[T]{
		eventHandlers:  newHandlerSet[T](),
		vals:           newShrinkingMap(res),
		id:             nextUID(),
		stop:           o.stop,
		collectionName: o.name,
		syncer:         synced,
		indexes:        make(map[string]*staticListIndex[T]),
	}

	if o.metadata != nil {
		sl.metadata = o.metadata
	}

	c := StaticCollection[T]{
		staticList: sl,
	}
	maybeRegisterCollectionForDebugging[T](c, o.debugger)
	if o.debugger != nil && o.stopProvided {
		go func() {
			<-o.stop
			maybeUnregisterCollectionFromDebugger(c, o.debugger)
		}()
	}
	return c
}

// DeleteObject deletes an object from the collection.
func (s *staticList[T]) DeleteObject(k string) {
	s.deleteObject(k, nil)
}

// deleteObject deletes an object from the collection. If reported is non-nil, the delete event
// carries *reported instead of the stored object, so callers can describe the deletion with a
// newer version of the object than the one that was stored.
func (s *staticList[T]) deleteObject(k string, reported *T) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, f := s.vals.data[k]
	if f {
		s.vals.delete(k)
		for _, index := range s.indexes {
			index.delete(old, k)
		}
		deleted := old
		if reported != nil {
			deleted = *reported
		}
		s.eventHandlers.Distribute([]Event[T]{{
			Old:   &deleted,
			Event: controllers.EventDelete,
		}}, !s.HasSynced())
	}
}

// DeleteObjects deletes all objects matching the provided filter
func (s StaticCollection[T]) DeleteObjects(filter func(obj T) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var removed []Event[T]
	for k, v := range s.vals.data {
		if filter(v) {
			s.vals.delete(k)
			for _, index := range s.indexes {
				index.delete(v, k)
			}
			removed = append(removed, Event[T]{
				Old:   &v,
				Event: controllers.EventDelete,
			})
		}
	}
	if len(removed) > 0 {
		s.eventHandlers.Distribute(removed, !s.HasSynced())
	}
}

func (s StaticCollection[T]) Reset(newState []T) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var updates []Event[T]
	nv := map[string]T{}
	for _, incoming := range newState {
		k := GetKey(incoming)
		nv[k] = incoming
		if old, f := s.vals.data[k]; f {
			if !Equal(old, incoming) {
				ev := Event[T]{
					Old:   &old,
					New:   &incoming,
					Event: controllers.EventUpdate,
				}
				for _, index := range s.indexes {
					index.update(ev, k)
				}
				updates = append(updates, ev)
			}
		} else {
			ev := Event[T]{
				New:   &incoming,
				Event: controllers.EventAdd,
			}
			for _, index := range s.indexes {
				index.update(ev, k)
			}
			updates = append(updates, ev)
		}
		s.vals.delete(k)
	}
	for k, remaining := range s.vals.data {
		for _, index := range s.indexes {
			index.delete(remaining, k)
		}
		updates = append(updates, Event[T]{
			Old:   &remaining,
			Event: controllers.EventDelete,
		})
	}
	s.vals = newShrinkingMap(nv)
	if len(updates) > 0 {
		s.eventHandlers.Distribute(updates, !s.HasSynced())
	}
}

// UpdateObject adds or updates an object into the collection.
func (s *staticList[T]) UpdateObject(obj T) {
	s.updateObject(obj, false)
}

// ConditionalUpdateObject adds or updates an object into the collection.
func (s *staticList[T]) ConditionalUpdateObject(obj T) {
	s.updateObject(obj, true)
}

func (s *staticList[T]) updateObject(obj T, conditional bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := GetKey(obj)
	old, f := s.vals.data[k]
	s.vals.set(k, obj)
	if f {
		if conditional && Equal(old, obj) {
			return
		}

		ev := Event[T]{
			Old:   &old,
			New:   &obj,
			Event: controllers.EventUpdate,
		}
		for _, index := range s.indexes {
			index.update(ev, k)
		}
		s.eventHandlers.Distribute([]Event[T]{ev}, !s.HasSynced())
	} else {
		ev := Event[T]{
			New:   &obj,
			Event: controllers.EventAdd,
		}
		for _, index := range s.indexes {
			index.update(ev, k)
		}
		s.eventHandlers.Distribute([]Event[T]{ev}, !s.HasSynced())
	}
}

func (s *staticList[T]) GetKey(k string) *T {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if o, f := s.vals.data[k]; f {
		return &o
	}
	return nil
}

func (s *staticList[T]) Metadata() Metadata {
	return s.metadata
}

func (s *staticList[T]) isDisabled() bool {
	return s.disabled
}

// nolint: unused // (not true, its to implement an interface)
func (s *staticList[T]) name() string {
	return s.collectionName
}

// nolint: unused // (not true, its to implement an interface)
func (s *staticList[T]) uid() collectionUID {
	return s.id
}

// nolint: unused // (not true, its to implement an interface)
func (s *staticList[T]) dump() CollectionDump {
	return CollectionDump{
		Outputs: eraseMap(slices.GroupUnique(s.ListFiltered(nil), getTypedKey)),
		Synced:  s.HasSynced(),
	}
}

// nolint: unused // (not true, its to implement an interface)
func (s *staticList[T]) augment(a any) any {
	return a
}

// nolint: unused // (not true)
type staticListIndex[T any] struct {
	extract func(o T) []string
	index   shrinkingMapOfSets[string, string]
	parent  *staticList[T]
}

// nolint: unused // (not true)
// LookupFiltered returns objects matching the key and filter. A nil filter returns all objects for the key.
//
// The filter may be evaluated while a collection's read lock is held. It must not access or modify the
// collection, its indexes, or its objects: attempting to acquire the read lock again can deadlock. Filters must be
// short-lived and non-blocking, since they can delay collection updates.
func (s *staticListIndex[T]) LookupFiltered(key string, filter func(T) bool) []T {
	s.parent.mu.RLock()
	defer s.parent.mu.RUnlock()
	keys := s.index.data[key]

	var res []T
	if filter == nil {
		res = make([]T, 0, len(keys))
	}
	for k := range keys {
		v, f := s.parent.vals.data[k]
		if !f {
			log.WithLabels("key", k).Errorf("invalid index state, object does not exist")
			continue
		}
		if filter == nil || filter(v) {
			res = append(res, v)
		}
	}
	return res
}

func (s *staticListIndex[T]) delete(o T, oKey string) {
	oldIndexKeys := s.extract(o)
	for _, oldIndexKey := range oldIndexKeys {
		s.index.delete(oldIndexKey, oKey)
	}
}

func (s *staticListIndex[T]) update(ev Event[T], oKey string) {
	if ev.Old != nil {
		s.delete(*ev.Old, oKey)
	}
	if ev.New != nil {
		newIndexKeys := s.extract(*ev.New)
		for _, newIndexKey := range newIndexKeys {
			s.index.insert(newIndexKey, oKey)
		}
	}
}

// nolint: unused // (not true, its to implement an interface)
func (s *staticList[T]) index(name string, extract func(o T) []string) indexer[T] {
	s.mu.Lock()
	defer s.mu.Unlock()
	if idx, ok := s.indexes[name]; ok {
		return idx
	}

	idx := &staticListIndex[T]{
		extract: extract,
		parent:  s,
	}

	for k, v := range s.vals.data {
		idx.update(Event[T]{
			Old:   nil,
			New:   &v,
			Event: controllers.EventAdd,
		}, k)
	}
	s.indexes[name] = idx

	return idx
}

// ListFiltered returns objects accepted by filter. A nil filter returns all objects.
//
// The filter may be evaluated while a collection's read lock is held. It must not access or modify the
// collection, its indexes, or its objects: attempting to acquire the read lock again can deadlock. Filters must be
// short-lived and non-blocking, since they can delay collection updates.
func (s *staticList[T]) ListFiltered(filter func(T) bool) []T {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var res []T
	if filter == nil {
		res = make([]T, 0, len(s.vals.data))
	}
	for _, v := range s.vals.data {
		if filter == nil || filter(v) {
			res = append(res, v)
		}
	}
	return res
}

func (s *staticList[T]) HasSynced() bool {
	return s.syncer.HasSynced()
}

func (s *staticList[T]) WaitUntilSynced(stop <-chan struct{}) bool {
	return s.syncer.WaitUntilSynced(stop)
}

func (s *staticList[T]) Synced() Syncer {
	return s.syncer
}

func (s *staticList[T]) RegisterBatch(f func(o []Event[T]), runExistingState bool) HandlerRegistration {
	s.mu.Lock()
	defer s.mu.Unlock()
	var objs []Event[T]
	if runExistingState {
		for _, v := range s.vals.data {
			objs = append(objs, Event[T]{
				New:   &v,
				Event: controllers.EventAdd,
			})
		}
	}
	return s.eventHandlers.Insert(f, s.Synced(), objs, s.stop)
}

var _ internalCollection[any] = &staticList[any]{}
