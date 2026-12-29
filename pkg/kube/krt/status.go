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

	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/ptr"
)

// NewStatusManyCollection builds a ManyCollection that outputs an additional *status* message about the original input.
// For example: with a Service input and []Endpoint output, I might report (ServiceStatus, []Endpoint) where ServiceStatus counts
// the number of attached endpoints.
// Two collections will be output: the status collection and the original output collection.
func NewStatusManyCollection[I controllers.Object, IStatus, O any](
	c Collection[I],
	hf TransformationMultiStatus[I, IStatus, O],
	opts ...CollectionOption,
) (Collection[ObjectWithStatus[I, IStatus]], Collection[O]) {
	o := buildCollectionOptions(opts...)
	if o.name == "" {
		o.name = fmt.Sprintf("NewStatusManyCollection[%v,%v,%v]", ptr.TypeName[I](), ptr.TypeName[IStatus](), ptr.TypeName[O]())
	}
	statusOpts := append(opts, WithName(o.name+"/status"))
	statusCh := make(chan struct{})
	statusSynced := channelSyncer{
		name:   o.name + " status",
		synced: statusCh,
	}
	status := NewMutableCollection[ObjectWithStatus[I, IStatus]](statusSynced, nil, statusOpts...)
	// When input is deleted, the transformation function wouldn't run.
	// So we need to handle that explicitly
	cleanupOnRemoval := func(i []Event[I]) {
		for _, e := range i {
			if e.Event == controllers.EventDelete {
				status.DeleteObject(GetKey(e.Latest()))
			}
		}
	}
	primary := newManyCollection[I, O](c, func(ctx HandlerContext, i I) []O {
		st, objs := hf(ctx, i)
		// Create/delete our status objects
		if st == nil {
			// The input still exists but no longer has a status from this collection, for example a
			// ListenerSet that was repointed at a Gateway this controller does not manage. The stored
			// entry holds the previous version of the input, so report the current input on the delete
			// event. Otherwise consumers see a stale generation and may discard the resulting status write.
			reported := ObjectWithStatus[I, IStatus]{Obj: i}
			if prev := status.GetKey(GetKey(i)); prev != nil {
				reported.Status = prev.Status
				previous := prev.Obj
				reported.previousObj = &previous
			}
			status.deleteObject(GetKey(i), &reported)
		} else {
			cs := ObjectWithStatus[I, IStatus]{
				Obj:    i,
				Status: *st,
			}
			status.ConditionalUpdateObject(cs)
		}
		return objs
	}, o, cleanupOnRemoval)
	go func() {
		// Status collection is not synced until the parent is synced.
		// We could almost just pass the primary.Syncer(), but that is circular so doesn't really work.
		if primary.WaitUntilSynced(o.stop) {
			close(statusCh)
		}
	}()

	return newCollection[ObjectWithStatus[I, IStatus]](status), newCollection[O](primary)
}

func NewStatusCollection[I controllers.Object, IStatus, O any](
	c Collection[I],
	hf TransformationSingleStatus[I, IStatus, O],
	opts ...CollectionOption,
) (Collection[ObjectWithStatus[I, IStatus]], Collection[O]) {
	hm := func(ctx HandlerContext, i I) (*IStatus, []O) {
		status, res := hf(ctx, i)
		if res == nil {
			return status, nil
		}
		return status, []O{*res}
	}
	return NewStatusManyCollection(c, hm, opts...)
}

type StatusCollection[I controllers.Object, IStatus any] = Collection[ObjectWithStatus[I, IStatus]]

type ObjectWithStatus[I controllers.Object, IStatus any] struct {
	Obj    I
	Status IStatus

	// previousObj is set only on delete events that replace the previously stored input with a
	// newer one. It preserves the object, and its status, from before this controller stopped
	// managing it.
	previousObj *I
}

// PreviousObject returns the object that carried this entry's status while the controller still
// managed it. Delete events normally carry that object in Obj, except when the input still exists
// and Obj was replaced with the current input.
func (c ObjectWithStatus[I, IStatus]) PreviousObject() I {
	if c.previousObj != nil {
		return *c.previousObj
	}
	return c.Obj
}

func (c ObjectWithStatus[I, IStatus]) ResourceName() string {
	return GetKey(c.Obj)
}

func (c ObjectWithStatus[I, IStatus]) Equals(o ObjectWithStatus[I, IStatus]) bool {
	// Check the resource is identical.
	// Typically, this will generate more events than needed.
	// The object may change for reasons we don't care about, such as things not impacting generation (labels, annotations),
	// or other writes to status.
	// Downstream of the collection, a user should suppress events where the status in the cluster (o.Obj) and the desired status (o.Status)
	// are not equal.
	// In theory, we could do this here but there is not a good way to get the o.Obj.Status since there is no common interface
	// for GetStatus()
	return Equal(c.Obj, o.Obj) && Equal(c.Status, o.Status)
}

// statusInputCarrier is implemented by ObjectWithStatus values and pointers.
type statusInputCarrier interface {
	statusInputObject() any
}

// statusInputReplacer is implemented by ObjectWithStatus values and pointers.
type statusInputReplacer interface {
	withStatusInputObject(obj any) (any, bool)
}

func (c ObjectWithStatus[I, IStatus]) statusInputObject() any {
	return c.Obj
}

// withStatusInputObject returns a copy of c with Obj replaced by obj. The result is always a
// pointer; carryDeletedInput converts it back to a value when the collection stores values.
func (c ObjectWithStatus[I, IStatus]) withStatusInputObject(obj any) (any, bool) {
	typed, ok := obj.(I)
	if !ok {
		return nil, false
	}
	previous := c.PreviousObject()
	c.previousObj = &previous
	c.Obj = typed
	return &c, true
}

// carryDeletedInput returns oldOut with its input object replaced by the input object reported in
// the delete event for in, when both are status entries (values or pointers) for the same kind of
// object. A status entry can be deleted while its input still exists, for example a ListenerSet
// repointed at a Gateway this controller does not manage, and the delete event then reports the
// current input rather than the previously stored one. Derived status collections would otherwise
// report their own previously stored copy, which can carry a stale generation
// (see https://github.com/istio/istio/issues/63611).
func carryDeletedInput[I, O any](in I, oldOut O) (O, bool) {
	var zero O
	src, ok := any(in).(statusInputCarrier)
	if !ok || src.statusInputObject() == nil {
		return zero, false
	}
	out, ok := any(oldOut).(statusInputReplacer)
	if !ok {
		return zero, false
	}
	updated, ok := out.withStatusInputObject(src.statusInputObject())
	if !ok {
		return zero, false
	}
	if typed, ok := updated.(O); ok {
		return typed, true
	}
	if p, ok := updated.(interface{ elem() any }); ok {
		if typed, ok := p.elem().(O); ok {
			return typed, true
		}
	}
	return zero, false
}

func (c *ObjectWithStatus[I, IStatus]) elem() any {
	return *c
}
