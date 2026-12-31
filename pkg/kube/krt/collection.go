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
	"sync/atomic"

	"istio.io/istio/pkg/kube/controllers"
	istiolog "istio.io/istio/pkg/log"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/queue"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/util/sets"
)

type indexedDependencyType uint8

const (
	unknownIndexType indexedDependencyType = iota
	indexType        indexedDependencyType = iota
	getKeyType       indexedDependencyType = iota
	// doNotIndex signals we should not attempt to do an optimized index lookup
	// This can happen when we fetch the same collection with an index and without an index
	doNotIndex indexedDependencyType = iota
)

type dependencyState[I any] struct {
	// collectionDependencies specifies the set of collections we depend on from within the transformation functions (via Fetch).
	// These are keyed by the internal uid() function on collections.
	// Note this does not include `parent`, which is the *primary* dependency declared outside of transformation functions.
	collectionDependencies       sets.Set[collectionUID]
	collectionDependencyHandlers map[collectionUID]HandlerRegistration
	// Stores a map of I -> secondary dependencies (added via Fetch)
	objectDependencies  shrinkingMap[Key[I], inputDependencyState]
	indexedDependencies shrinkingMapOfSets[indexedDependency, Key[I]]
	// indexedDependenciesExtractor stores a map of [collection,fetch type,(optional)index id] => an extractor to get change keys.
	indexedDependenciesExtractor map[extractorKey]objectKeyExtractor
}

type inputDependencyState struct {
	dependencies []*dependency
	// lastRecompute is the stamp of the task that computed this input's current result.
	lastRecompute uint64
}

type extractorKey struct {
	uid       collectionUID
	filterUID collectionUID
	typ       indexedDependencyType
}

func (i *dependencyState[I]) update(key Key[I], deps []*dependency, recomputeSeq uint64) {
	// We will override the current dependencies with the new ones, so
	// we first remove the existing dependencies from the reverse index
	// (indexedDependencies). Otherwise, when "I" goes away, a delete
	// operation might leave some reverse index behind.
	i.delete(key)

	// Update the I -> Dependency mapping. Notice that we're overriding
	// all dependencies for the key. That means that as the delete call
	// above removes the key from objectDependencies, that doesn't matter
	// as we reassign the key here once again.
	i.objectDependencies.set(key, inputDependencyState{dependencies: deps, lastRecompute: recomputeSeq})
	for _, d := range deps {
		if depKeys, typ, extractor, filterID, ok := d.filter.reverseIndexKey(); ok {
			for _, depKey := range depKeys {
				k := indexedDependency{
					id:  d.id,
					key: depKey,
					typ: typ,
				}
				if typ == unknownIndexType && extractor == nil {
					// no need to make keys in the reverse index
					// if no extractor specified
					continue
				}

				i.indexedDependencies.insert(k, key)
				kk := extractorKey{
					filterUID: filterID,
					uid:       d.id,
					typ:       typ,
				}
				i.indexedDependenciesExtractor[kk] = extractor
			}
		} else {
			kk := extractorKey{
				uid: d.id,
				typ: doNotIndex,
			}
			i.indexedDependenciesExtractor[kk] = nil
		}
	}
}

func (i *dependencyState[I]) delete(key Key[I]) {
	old, f := i.objectDependencies.data[key]
	if !f {
		return
	}
	i.objectDependencies.delete(key)
	for _, d := range old.dependencies {
		if depKeys, typ, _, _, ok := d.filter.reverseIndexKey(); ok {
			for _, depKey := range depKeys {
				k := indexedDependency{
					id:  d.id,
					key: depKey,
					typ: typ,
				}
				i.indexedDependencies.delete(k, key)
			}
		}
	}
}

func (i dependencyState[I]) changedInputKeys(sourceCollection collectionUID, events []Event[any]) sets.Set[Key[I]] {
	changedInputKeys := sets.Set[Key[I]]{}

	// find all the reverse indexes related to the sourceCollection
	// N here is usually going to be small (the number of FilterKey/FilterIndex)
	extractorKeys := []extractorKey{}
	for k := range i.indexedDependenciesExtractor {
		if k.typ == doNotIndex && k.uid == sourceCollection {
			extractorKeys = nil
			break
		}
		if k.typ != unknownIndexType && k.uid == sourceCollection {
			extractorKeys = append(extractorKeys, k)
		}
	}

	// Check old and new
	for _, ev := range events {
		// We have a possibly dependent object changed. For each input object, see if it depends on the object.
		// Naively, we can look through every item in this collection and check if it matches the filter. However, this is
		// inefficient, especially when the dependency changes frequently and the collection is large.
		// Where possible, we utilize the reverse-indexing to get the precise list of potentially changed objects.
		foundAny := false

		for _, ekey := range extractorKeys {
			if extractor, f := i.indexedDependenciesExtractor[ekey]; f {
				foundAny = true
				// We have a reverse index
				for _, item := range ev.Items() {
					// Find all the reverse index keys for this object. For each key we will find impacted input objects.
					keys := extractor(item)
					for _, key := range keys {
						for iKey := range i.indexedDependencies.data[indexedDependency{id: sourceCollection, key: key, typ: ekey.typ}] {
							if changedInputKeys.Contains(iKey) {
								// We may have already found this item, skip it
								continue
							}
							dependencies := i.objectDependencies.data[iKey]
							if changed := objectChanged(dependencies.dependencies, sourceCollection, ev, true); changed {
								changedInputKeys.Insert(iKey)
							}
						}
					}
				}
			}
		}
		if !foundAny {
			for iKey, dependencies := range i.objectDependencies.data {
				if changed := objectChanged(dependencies.dependencies, sourceCollection, ev, false); changed {
					changedInputKeys.Insert(iKey)
				}
			}
		}
	}
	return changedInputKeys
}

func objectChanged(dependencies []*dependency, sourceCollection collectionUID, ev Event[any], preFiltered bool) bool {
	for _, dep := range dependencies {
		needsMatching := dep.filter.needsMatching(preFiltered)
		id := dep.id
		if id != sourceCollection {
			continue
		}
		if dep.filter.SuppressChange(ev) {
			continue
		}
		// For each input, we will check if it depends on this event.
		// We use Items() to check both the old and new object; we will recompute if either matched
		for _, item := range ev.Items() {
			if !needsMatching {
				return true
			}

			match := dep.filter.Matches(item, preFiltered)
			if match {
				// Its a match! Return now. We don't need to check all dependencies, since we just need to find if any of them changed
				return true
			}
		}
	}
	return false
}

// manyCollection builds a mapping from I->O.
// This can be built from transformation functions of I->*O or I->[]O; both are implemented by this same struct.
type manyCollection[I, O any] struct {
	// collectionName provides the collectionName for this collection.
	collectionName string
	id             collectionUID
	// parent is the input collection we are building off of.
	parent Collection[I]

	// log is a logger for the collection, with additional labels already added to identify it.
	log *istiolog.Scope
	// This can be acquired with blockNewEvents held, but only with strict ordering (mu inside blockNewEvents)
	// mu protects all items grouped below(collectionState, dependencyState, indexes).
	// This is acquired for reads and writes of data.
	mu              sync.RWMutex
	collectionState multiIndex[I, O]
	dependencyState dependencyState[I]
	// internal indexes
	indexes map[string]*collectionIndex[I, O]

	// eventHandlers is a list of event handlers registered for the collection. On any changes, each will be notified.
	eventHandlers *handlerSet[O]

	transformation TransformationMulti[I, O]

	// augmentation allows transforming an object into another for usage throughout the library. See WithObjectAugmentation.
	augmentation func(a any) any
	synced       chan struct{}
	stop         <-chan struct{}
	queue        queue.Instance
	metadata     Metadata

	// onPrimaryInputEventHandler is a specialized internal handler that runs synchronously when a primary input changes
	onPrimaryInputEventHandler func(o []Event[I])

	// seq orders queued events against recomputations. An event is stamped when it is enqueued, after its change is
	// visible to readers. A queued task is stamped before it reads any state, so it observes every change whose
	// event was stamped earlier.
	seq atomic.Uint64

	debugger *DebugHandler

	syncer Syncer
}

type collectionIndex[I, O any] struct {
	extract func(o O) []string
	index   shrinkingMapOfSets[string, Key[O]]
	parent  *manyCollection[I, O]
}

// LookupFiltered returns objects matching the key and filter. A nil filter returns all objects for the key.
//
// The filter may be evaluated while a collection's read lock is held. It must not access or modify the
// collection, its indexes, or its objects: attempting to acquire the read lock again can deadlock. Filters must be
// short-lived and non-blocking, since they can delay collection updates.
func (c *collectionIndex[I, O]) LookupFiltered(key string, filter func(O) bool) []O {
	c.parent.mu.RLock()
	defer c.parent.mu.RUnlock()
	keys := c.index.data[key]

	var res []O
	if filter == nil {
		res = make([]O, 0, len(keys))
	}
	for k := range keys {
		v, f := c.parent.collectionState.outputs.data[k]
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

func (c *collectionIndex[I, O]) delete(o O, oKey Key[O]) {
	oldIndexKeys := c.extract(o)
	for _, oldIndexKey := range oldIndexKeys {
		c.index.delete(oldIndexKey, oKey)
	}
}

func (c *collectionIndex[I, O]) update(ev Event[O], oKey Key[O]) {
	if ev.Old != nil {
		c.delete(*ev.Old, oKey)
	}
	if ev.New != nil {
		newIndexKeys := c.extract(*ev.New)
		for _, newIndexKey := range newIndexKeys {
			c.index.insert(newIndexKey, oKey)
		}
	}
}

var _ internalCollection[any] = &manyCollection[any, any]{}

type handlers[O any] struct {
	mu   sync.RWMutex
	h    []*singletonHandlerRegistration[O]
	init bool
}

type singletonHandlerRegistration[O any] struct {
	fn func(o []Event[O])
}

func (o *handlers[O]) MarkInitialized() []func(o []Event[O]) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.init = true
	return slices.Map(o.h, func(e *singletonHandlerRegistration[O]) func(o []Event[O]) {
		return e.fn
	})
}

func (o *handlers[O]) Insert(f func(o []Event[O])) *singletonHandlerRegistration[O] {
	o.mu.Lock()
	defer o.mu.Unlock()
	reg := &singletonHandlerRegistration[O]{fn: f}
	o.h = append(o.h, reg)
	return reg
}

func (o *handlers[O]) Delete(toRemove *singletonHandlerRegistration[O]) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.h = slices.FilterInPlace(o.h, func(s *singletonHandlerRegistration[O]) bool {
		return s != toRemove
	})
}

func (o *handlers[O]) Get() []func(o []Event[O]) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return slices.Map(o.h, func(e *singletonHandlerRegistration[O]) func(o []Event[O]) {
		return e.fn
	})
}

// outputKeys keeps the common zero-or-one output case inline.
type outputKeys[O any] struct {
	single  Key[O]
	present bool
	// Share the wrapper as well as its map when forUpdate copies outputKeys.
	many *shrinkingMap[Key[O], struct{}]
}

// forUpdate selects storage for the next result, sharing existing set storage
// when both results have multiple outputs. Removed keys are deleted by the caller.
func (k outputKeys[O]) forUpdate(size int) outputKeys[O] {
	if size <= 1 {
		return outputKeys[O]{}
	}
	if k.many == nil {
		m := newShrinkingMap(make(map[Key[O]]struct{}, size))
		k.many = &m
	}
	k.single, k.present = "", false
	return k
}

func (k *outputKeys[O]) insert(key Key[O]) {
	if k.many != nil {
		k.many.set(key, struct{}{})
	} else {
		k.single, k.present = key, true
	}
}

func (k *outputKeys[O]) remove(key Key[O]) {
	if k.many != nil {
		k.many.delete(key)
	} else if k.present && k.single == key {
		k.single, k.present = "", false
	}
}

func (k outputKeys[O]) len() int {
	if k.many != nil {
		return len(k.many.data)
	}
	if k.present {
		return 1
	}
	return 0
}

func (k outputKeys[O]) all(yield func(Key[O]) bool) {
	if k.many != nil {
		for key := range k.many.data {
			if !yield(key) {
				return
			}
		}
	} else if k.present {
		yield(k.single)
	}
}

// multiIndex stores input and output objects.
// Each input and output can be looked up by its key.
// Additionally, a mapping of input key -> output keys stores the transformation.
type multiIndex[I, O any] struct {
	outputs  shrinkingMap[Key[O], O]
	inputs   shrinkingMap[Key[I], I]
	mappings shrinkingMap[Key[I], outputKeys[O]]
}

func (h *manyCollection[I, O]) HasSynced() bool {
	return h.syncer.HasSynced()
}

func (h *manyCollection[I, O]) WaitUntilSynced(stop <-chan struct{}) bool {
	return h.syncer.WaitUntilSynced(stop)
}

// nolint: unused // (not true, its to implement an interface)
func (h *manyCollection[I, O]) dump() CollectionDump {
	h.mu.RLock()
	defer h.mu.RUnlock()

	inputs := make(map[string]InputDump, len(h.collectionState.inputs.data))
	for k, v := range h.collectionState.mappings.data {
		output := make([]string, 0, v.len())
		for vv := range v.all {
			output = append(output, string(vv))
		}
		slices.Sort(output)
		inputs[string(k)] = InputDump{
			Outputs:      output,
			Dependencies: nil, // filled later
		}
	}
	for k, deps := range h.dependencyState.objectDependencies.data {
		depss := make([]string, 0, len(deps.dependencies))
		for _, dep := range deps.dependencies {
			depss = append(depss, dep.collectionName)
		}
		slices.Sort(depss)
		cur := inputs[string(k)]
		cur.Dependencies = depss
		inputs[string(k)] = cur
	}

	return CollectionDump{
		Outputs:         eraseMap(h.collectionState.outputs.data),
		Inputs:          inputs,
		InputCollection: h.parent.name(),
		Synced:          h.HasSynced(),
	}
}

// nolint: unused // (not true, its to implement an interface)
func (h *manyCollection[I, O]) augment(a any) any {
	if h.augmentation != nil {
		return h.augmentation(a)
	}
	return a
}

// nolint: unused // (not true)
func (h *manyCollection[I, O]) index(name string, extract func(o O) []string) indexer[O] {
	h.mu.Lock()
	defer h.mu.Unlock()
	if idx, ok := h.indexes[name]; ok {
		return idx
	}

	idx := &collectionIndex[I, O]{
		extract: extract,
		parent:  h,
	}
	for k, v := range h.collectionState.outputs.data {
		idx.update(Event[O]{
			Old:   nil,
			New:   &v,
			Event: controllers.EventAdd,
		}, k)
	}
	h.indexes[name] = idx
	return idx
}

// onPrimaryInputEvent takes a list of I's that changed and reruns the handler over them.
// This is called either when I directly changes, or if a secondary dependency changed. In this case, we compute which I's depended
// on the secondary dependency, and call onPrimaryInputEvent with them
func (h *manyCollection[I, O]) onPrimaryInputEvent(items []Event[I], eventSeq uint64) {
	// Stamp this recomputation before reading the latest inputs below.
	recomputeSeq := h.seq.Add(1)
	// Between the events being enqueued and now, the input may have changed. Update with latest info.
	// Note we now have the `blockNewEvents` lock so this is safe; any futures calls will do the same so always have up-to-date information.
	for idx, ev := range items {
		iKey := GetKey(ev.Latest())
		iObj := h.parent.GetKey(iKey)
		if iObj == nil {
			ev.Event = controllers.EventDelete
			if ev.Old == nil {
				// This was an add, now its a Delete. Make sure we don't have Old and New nil, which we claim to be illegal
				ev.Old = ev.New
			}
			ev.New = nil
		} else {
			ev.New = iObj
		}
		items[idx] = ev
	}
	h.handleChangedPrimaryInputEvents(items, eventSeq, recomputeSeq)
}

// handleChangedPrimaryInputEvents takes a list of I's that changed and reruns the handler over them.
// eventSeq is the stamp of the queued event that produced items, and recomputeSeq the stamp of this recomputation.
func (h *manyCollection[I, O]) handleChangedPrimaryInputEvents(items []Event[I], eventSeq, recomputeSeq uint64) {
	var events []Event[O]
	emit := func(key Key[O], event Event[O]) {
		for _, index := range h.indexes {
			index.update(event, key)
		}
		if h.log.DebugEnabled() {
			h.log.WithLabels("res", key, "type", event.Event).Debugf("handled")
		}
		events = append(events, event)
	}
	recomputedResults := make([]map[Key[O]]O, len(items))

	pendingDepStateUpdates := make([]*collectionDependencyTracker[I, O], len(items))
	for idx, a := range items {
		if a.Event == controllers.EventDelete {
			// handled below, with full lock...
			continue
		}
		i := a.Latest()
		iKey := getTypedKey(i)
		if h.dependencyState.objectDependencies.data[iKey].lastRecompute > eventSeq {
			// The current result comes from a recomputation that started after this event was queued, so it already
			// observed the change.
			continue
		}

		ctx := &collectionDependencyTracker[I, O]{manyCollection: h, key: iKey}
		results := slices.GroupUnique(h.transformation(ctx, i), getTypedKey[O])
		recomputedResults[idx] = results
		// Store new dependency state, to insert in the next loop under the lock
		pendingDepStateUpdates[idx] = ctx
	}

	// Now acquire the full lock.
	h.mu.Lock()
	defer h.mu.Unlock()
	for idx, a := range items {
		i := a.Latest()
		iKey := getTypedKey(i)
		if a.Event == controllers.EventDelete {
			for oKey := range h.collectionState.mappings.data[iKey].all {
				oldRes, f := h.collectionState.outputs.data[oKey]
				if !f {
					h.log.WithLabels("oKey", oKey).Errorf("invalid event, deletion of non-existent object")
					continue
				}
				deleted := oldRes
				if updated, ok := carryDeletedInput(a.Latest(), oldRes); ok {
					deleted = updated
				}
				e := Event[O]{
					Event: controllers.EventDelete,
					Old:   &deleted,
				}
				events = append(events, e)
				h.collectionState.outputs.delete(oKey)
				for _, index := range h.indexes {
					index.delete(oldRes, oKey)
				}
				if h.log.DebugEnabled() {
					h.log.WithLabels("res", oKey).Debugf("handled delete")
				}
			}
			h.collectionState.mappings.delete(iKey)
			h.collectionState.inputs.delete(iKey)
			h.dependencyState.delete(iKey)
		} else {
			ctx := pendingDepStateUpdates[idx]
			if ctx == nil {
				// Skipped above, as the current result is already up to date.
				continue
			}
			results := recomputedResults[idx]
			if ctx.discardUpdate {
				// Called when the collection explicitly calls DiscardResult() on the context.
				// This is typically used when we want to retain the last-correct state.
				_, alreadyHasAResult := h.collectionState.mappings.data[iKey]
				nowHasAResult := len(results) > 0
				if alreadyHasAResult || !nowHasAResult {
					h.log.WithLabels("iKey", iKey).Debugf("discarding result")
					continue
				}
				h.log.WithLabels("iKey", iKey).Debugf("would discard result, but it is the first so including it")
			}
			h.dependencyState.update(iKey, ctx.d, recomputeSeq)
			oldKeys := h.collectionState.mappings.data[iKey]
			newKeys := oldKeys.forUpdate(len(results))
			for key := range oldKeys.all {
				if _, found := results[key]; found {
					continue
				}
				oldRes, found := h.collectionState.outputs.data[key]
				if !found && EnableAssertions {
					panic(fmt.Sprintf("missing output %v in %s(%T)", key, h.collectionName, h))
				}
				newKeys.remove(key)
				h.collectionState.outputs.delete(key)
				emit(key, Event[O]{Event: controllers.EventDelete, Old: ptr.Of(oldRes)})
			}
			for key, newRes := range results {
				newKeys.insert(key)
				oldRes, oldExists := h.collectionState.outputs.data[key]
				if oldExists && Equal(newRes, oldRes) {
					continue
				}
				event := Event[O]{Event: controllers.EventAdd, New: ptr.Of(newRes)}
				if oldExists {
					event.Event = controllers.EventUpdate
					event.Old = ptr.Of(oldRes)
				}
				h.collectionState.outputs.set(key, newRes)
				emit(key, event)
			}
			h.collectionState.mappings.set(iKey, newKeys)
			h.collectionState.inputs.set(iKey, i)
		}
	}

	if EnableAssertions {
		h.assertIndexConsistency()
	}
	// Short circuit if we have nothing to do
	if len(events) == 0 {
		return
	}
	if h.log.DebugEnabled() {
		h.log.WithLabels("events", len(events)).Debugf("calling handlers")
	}
	h.eventHandlers.Distribute(events, !h.HasSynced())
}

func (h *manyCollection[I, O]) Metadata() Metadata {
	return h.metadata
}

// NewCollection transforms a Collection[I] to a Collection[O] by applying the provided transformation function.
// This applies for zero-or-one relationships between I and O, storing O by value.
// For pointer outputs, use NewPointerCollection. For one-to-many, use NewManyCollection.
func NewCollection[I, O any](c Collection[I], hf TransformationSingle[I, O], opts ...CollectionOption) Collection[O] {
	// For implementation simplicity, represent TransformationSingle as a TransformationMulti so we can share an implementation.
	hm := func(ctx HandlerContext, i I) []O {
		res := hf(ctx, i)
		if res == nil {
			return nil
		}
		return []O{*res}
	}
	o := buildCollectionOptions(opts...)
	if o.name == "" {
		// NOTE: this will print Collection[nil, nil] if I or O are interfaces
		o.name = fmt.Sprintf("Collection[%v,%v]", ptr.TypeName[I](), ptr.TypeName[O]())
	}
	return newCollection(newManyCollection(c, hm, o, nil))
}

// NewPointerCollection applies a zero-or-one transformation and stores the exact
// non-nil pointer returned by the transformation. A nil result omits the output.
// As with other collections, an equal recomputation retains the previously published
// value. Published objects must not be mutated.
func NewPointerCollection[I, O any](c Collection[I], hf TransformationSingle[I, O], opts ...CollectionOption) Collection[*O] {
	hm := func(ctx HandlerContext, i I) []*O {
		res := hf(ctx, i)
		if res == nil {
			return nil
		}
		return []*O{res}
	}
	o := buildCollectionOptions(opts...)
	if o.name == "" {
		o.name = fmt.Sprintf("PointerCollection[%v,%v]", ptr.TypeName[I](), ptr.TypeName[O]())
	}
	return newCollection(newManyCollection(c, hm, o, nil))
}

// NewManyCollection transforms a Collection[I] to a Collection[O] by applying the provided transformation function.
// This applies for one-to-many relationships between I and O.
// For zero-to-one, use NewSingleton. For one-to-one, use NewCollection or NewPointerCollection.
func NewManyCollection[I, O any](c Collection[I], hf TransformationMulti[I, O], opts ...CollectionOption) Collection[O] {
	o := buildCollectionOptions(opts...)
	if o.name == "" {
		o.name = fmt.Sprintf("ManyCollection[%v,%v]", ptr.TypeName[I](), ptr.TypeName[O]())
	}
	return newCollection(newManyCollection[I, O](c, hf, o, nil))
}

func newManyCollection[I, O any](
	cc Collection[I],
	hf TransformationMulti[I, O],
	opts collectionOptions,
	onPrimaryInputEventHandler func([]Event[I]),
) internalCollection[O] {
	h := &manyCollection[I, O]{
		transformation: hf,
		collectionName: opts.name,
		id:             nextUID(),
		log:            log.WithLabels("owner", opts.name),
		parent:         cc,
		dependencyState: dependencyState[I]{
			collectionDependencies:       sets.New[collectionUID](),
			collectionDependencyHandlers: map[collectionUID]HandlerRegistration{},
			indexedDependenciesExtractor: map[extractorKey]func(o any) []string{},
		},
		indexes:                    make(map[string]*collectionIndex[I, O]),
		eventHandlers:              newHandlerSet[O](),
		augmentation:               opts.augmentation,
		synced:                     make(chan struct{}),
		stop:                       opts.stop,
		onPrimaryInputEventHandler: onPrimaryInputEventHandler,
		debugger:                   opts.debugger,
	}

	if opts.metadata != nil {
		h.metadata = opts.metadata
	}

	h.syncer = channelSyncer{
		name:   h.collectionName,
		synced: h.synced,
	}
	maybeRegisterCollectionForDebugging(h, h.debugger)

	// Create our queue. When it syncs (that is, all items that were present when Run() was called), we mark ourselves as synced.
	h.queue = queue.NewWithSync(func() {
		close(h.synced)
		h.log.Infof("%v synced (uid %v)", h.name(), h.uid())
	}, h.collectionName)

	// Finally, async wait for the primary to be synced. Once it has, we know it has enqueued the initial state.
	// After this, we can run our queue.
	// The queue will process the initial state and mark ourselves as synced (from the NewWithSync callback)
	go h.runQueue()

	return h
}

func (h *manyCollection[I, O]) runQueue() {
	defer maybeUnregisterCollectionFromDebugger(h, h.debugger)
	c := h.parent
	// Wait for primary dependency to be ready
	if !c.WaitUntilSynced(h.stop) {
		return
	}
	// Now register to our primary collection. On any event, we will enqueue the update.
	parentReg := c.RegisterBatch(func(o []Event[I]) {
		if h.onPrimaryInputEventHandler != nil {
			h.onPrimaryInputEventHandler(o)
		}
		seq := h.seq.Add(1)
		h.queue.Push(func() error {
			h.onPrimaryInputEvent(o, seq)
			return nil
		})
	}, true)
	// Wait for everything initial state to be enqueued
	if !parentReg.WaitUntilSynced(h.stop) {
		parentReg.UnregisterHandler()
		return
	}

	defer func() {
		// This collection has been stopped, ensure we cleanup all handler registrations we made on
		// other collections.
		parentReg.UnregisterHandler()
		h.mu.Lock()
		for _, reg := range h.dependencyState.collectionDependencyHandlers {
			reg.UnregisterHandler()
		}
		h.mu.Unlock()
	}()

	setProfilerLabels(h.collectionName)
	h.queue.Run(h.stop)
}

// Handler is called when a dependency changes. We will take as inputs the item that changed.
// Then we find all of our own values (I) that changed and onPrimaryInputEvent() them
func (h *manyCollection[I, O]) onSecondaryDependencyEvent(sourceCollection collectionUID, events []Event[any], eventSeq uint64) {
	// Stamp this recomputation before reading the latest inputs below.
	recomputeSeq := h.seq.Add(1)
	// A secondary dependency changed...
	// Got an event. Now we need to find out who depends on it..
	changedInputKeys := h.dependencyState.changedInputKeys(sourceCollection, events)
	h.log.Debugf("event size %v, impacts %v objects", len(events), changedInputKeys.UnsortedList())

	toRun := make([]Event[I], 0, len(changedInputKeys))
	// Now we have the set of input keys that changed. We need to recompute all of these.
	// While we could just do that manually, to re-use code, we will convert these into Event[I] and use the same logic as
	// we would if the input itself changed.
	for i := range changedInputKeys {
		iObj := h.parent.GetKey(string(i))
		if iObj == nil {
			// Object no longer found means it has been deleted.
			h.log.Debugf("parent deletion %v", i)
			for oKey := range h.collectionState.mappings.data[i].all {
				_, f := h.collectionState.outputs.data[oKey]
				if !f {
					// Typically happens when O has multiple parents
					log.WithLabels("iKey", i, "oKey", oKey).Errorf("BUG, inconsistent")
					continue
				}
				e := Event[I]{
					Event: controllers.EventDelete,
					Old:   ptr.Of(h.collectionState.inputs.data[i]),
				}
				toRun = append(toRun, e)
			}
		} else {
			// Typically an EventUpdate should have Old and New. We only have New here.
			// In practice, this is an internal surface only so we just make sure onPrimaryInputEvent handles this.
			toRun = append(toRun, Event[I]{
				Event: controllers.EventUpdate,
				New:   iObj,
			})
		}
	}
	h.handleChangedPrimaryInputEvents(toRun, eventSeq, recomputeSeq)
}

// nolint: unused // it is used to implement interface
func (h *manyCollection[I, O]) _internalHandler() {
}

func (h *manyCollection[I, O]) GetKey(k string) (res *O) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	rf, f := h.collectionState.outputs.data[Key[O](k)]
	if f {
		return &rf
	}
	return nil
}

// ListFiltered returns objects accepted by filter. A nil filter returns all objects.
//
// The filter may be evaluated while a collection's read lock is held. It must not access or modify the
// collection, its indexes, or its objects: attempting to acquire the read lock again can deadlock. Filters must be
// short-lived and non-blocking, since they can delay collection updates.
func (h *manyCollection[I, O]) ListFiltered(filter func(O) bool) (res []O) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if filter == nil {
		res = make([]O, 0, len(h.collectionState.outputs.data))
	}
	for _, v := range h.collectionState.outputs.data {
		if filter == nil || filter(v) {
			res = append(res, v)
		}
	}
	return res
}

func (h *manyCollection[I, O]) RegisterBatch(f func(o []Event[O]), runExistingState bool) HandlerRegistration {
	if !runExistingState {
		// If we don't to run the initial state this is simple, we just register the handler.
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.eventHandlers.Insert(f, h, nil, h.stop)
	}
	// We need to run the initial state, but we don't want to get duplicate events.
	// We should get "ADD initialObject1, ADD initialObjectN, UPDATE someLaterUpdate" without mixing the initial ADDs
	// To do this we block any new event processing
	// Get initial state
	h.mu.RLock()
	defer h.mu.RUnlock()

	events := make([]Event[O], 0, len(h.collectionState.outputs.data))
	for _, o := range h.collectionState.outputs.data {
		events = append(events, Event[O]{
			New:   &o,
			Event: controllers.EventAdd,
		})
	}

	// Send out all the initial objects to the handler. We will then unlock the new events so it gets the future updates.
	return h.eventHandlers.Insert(f, h, events, h.stop)
}

func (h *manyCollection[I, O]) name() string {
	return h.collectionName
}

// nolint: unused // (not true, its to implement an interface)
func (h *manyCollection[I, O]) uid() collectionUID {
	return h.id
}

func (h *manyCollection[I, O]) assertIndexConsistency() {
	oToI := map[Key[O]]Key[I]{}
	for i, os := range h.collectionState.mappings.data {
		if _, f := h.collectionState.inputs.data[i]; !f {
			panic(fmt.Sprintf("for mapping key %v in %s(%T), no input found", i, h.collectionName, h))
		}
		for o := range os.all {
			if ci, f := oToI[o]; f {
				panic(fmt.Sprintf("duplicate mapping %v in %s(%T): input %v and %v both map to it", o, h.collectionName, h, ci, i))
			}
			oToI[o] = i
			if _, f := h.collectionState.outputs.data[o]; !f {
				panic(fmt.Sprintf("for mapping key %v->%v in %s(%T), no output found", i, o, h.collectionName, h))
			}
		}
	}
}

// collectionDependencyTracker tracks, for a single transformation call, all dependencies registered.
// These are inserted on each call to Fetch().
// Once the transformation function is complete, the set of dependencies for the provided input will be replaced
// with the set accumulated here.
//
// Note: this is used instead of passing manyCollection to the transformation function directly because we want to build up some state
// for a given transformation call at once, then apply it in a single transaction to the manyCollection.
type collectionDependencyTracker[I, O any] struct {
	*manyCollection[I, O]
	d             []*dependency
	key           Key[I]
	discardUpdate bool
}

func (i *collectionDependencyTracker[I, O]) name() string {
	return fmt.Sprintf("%s{%s}", i.collectionName, i.key)
}

// registerDependency track a dependency. This is in the context of a specific input I type, as we create a collectionDependencyTracker
// per I.
func (i *collectionDependencyTracker[I, O]) registerDependency(
	d *dependency,
	syncer Syncer,
	register func(f erasedEventHandler) HandlerRegistration,
) {
	i.d = append(i.d, d)

	i.mu.Lock()
	existed := i.dependencyState.collectionDependencies.InsertContains(d.id)
	i.mu.Unlock()
	// For any new collections we depend on, start watching them if its the first time we have watched them.
	if !existed {
		i.log.WithLabels("collection", d.collectionName).Debugf("register new dependency")
		if !syncer.WaitUntilSynced(i.stop) {
			return
		}
		h := register(func(o []Event[any]) {
			seq := i.seq.Add(1)
			i.queue.Push(func() error {
				i.onSecondaryDependencyEvent(d.id, o, seq)
				return nil
			})
		})
		i.mu.Lock()
		if h.WaitUntilSynced(i.stop) {
			i.dependencyState.collectionDependencyHandlers[d.id] = h
		} else {
			h.UnregisterHandler()
		}
		i.mu.Unlock()
	}
}

func (i *collectionDependencyTracker[I, O]) _internalHandler() {
}

func (i *collectionDependencyTracker[I, O]) DiscardResult() {
	i.discardUpdate = true
}
