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
	"reflect"

	apiequality "k8s.io/apimachinery/pkg/api/equality"

	"istio.io/istio/pkg/config"
)

// conditionalClearQueue supports clearing status only if no other controller has changed it.
type conditionalClearQueue interface {
	enqueueConditionalStatusClear(clearRequest conditionalStatusClear, target Resource)
}

type conditionalStatusClear struct {
	empty    any
	previous []any
	uid      string
}

func (c *Controller) enqueueConditionalStatusClear(clearRequest conditionalStatusClear, target Resource) {
	c.workers.Push(target, c, clearRequest)
}

func (c conditionalStatusClear) unchanged(cfg *config.Config) bool {
	if c.uid != "" && cfg.UID != "" && c.uid != cfg.UID {
		return false
	}
	live := statusValue(cfg.Status)
	for _, previous := range c.previous {
		if apiequality.Semantic.DeepEqual(live, statusValue(previous)) {
			return true
		}
	}
	return false
}

// statusValue normalizes the pointer and value representations used by the config store and
// status collections.
func statusValue(v any) any {
	if v == nil {
		return nil
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Pointer && !rv.IsNil() {
		return rv.Elem().Interface()
	}
	return v
}

func copyStatus[T any](s T) any {
	switch c := any(&s).(type) {
	case interface{ DeepCopy() *T }:
		if copied := c.DeepCopy(); copied != nil {
			return *copied
		}
	case interface{ DeepCopy() T }:
		return c.DeepCopy()
	}
	return s
}
