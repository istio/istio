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
	"fmt"
	"reflect"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"istio.io/istio/pkg/config/schema/kubeclient"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/kube/kubetypes"
)

// MergeFunc combines the desired status with the status currently on the object right before it is written.
// Both arguments, and the result, are pointers to the status type.
type MergeFunc func(live, desired any) any

// writeStatus writes desired onto obj, using obj's resourceVersion as a precondition, so a write onto an outdated
// object results in a conflict.
// Unlike conditions written by statusqueue, this does not use server-side apply: Gateway API status lists, such as
// route parents and policy ancestors, are atomic and shared between controllers, so applying ours would overwrite
// the entries of other controllers.
func writeStatus[I controllers.Object, IS any](c kube.Client, obj I, desired *IS, getStatus func(I) IS, merge MergeFunc) error {
	live := getStatus(obj)
	wanted := desired
	if merge != nil {
		if m, ok := merge(&live, desired).(*IS); ok && m != nil {
			wanted = m
		}
	}
	if krt.Equal(live, *wanted) {
		return nil
	}
	updated, ok := obj.DeepCopyObject().(I)
	if !ok {
		return fmt.Errorf("unexpected type %T", obj)
	}
	if err := setStatus(updated, *wanted); err != nil {
		return err
	}
	api, ok := kubeclient.GetWriteClient[I](c, obj.GetNamespace()).(kubetypes.WriteStatusAPI[I])
	if !ok {
		return fmt.Errorf("%T does not support UpdateStatus", obj)
	}
	_, err := api.UpdateStatus(context.Background(), updated, metav1.UpdateOptions{})
	return controllers.IgnoreNotFound(err)
}

// getLatest reads an object directly from the API server.
func getLatest[I controllers.Object](c kube.Client, namespace, name string) (I, error) {
	api, ok := kubeclient.GetWriteClient[I](c, namespace).(interface {
		Get(ctx context.Context, name string, opts metav1.GetOptions) (I, error)
	})
	if !ok {
		var empty I
		return empty, fmt.Errorf("%T does not support Get", empty)
	}
	return api.Get(context.Background(), name, metav1.GetOptions{})
}

func setStatus[I controllers.Object, IS any](obj I, status IS) error {
	v := reflect.ValueOf(obj)
	if v.Kind() != reflect.Pointer || v.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("%T is not a pointer to a struct", obj)
	}
	f := v.Elem().FieldByName("Status")
	if !f.IsValid() || !f.CanSet() || f.Type() != reflect.TypeFor[IS]() {
		return fmt.Errorf("%T has no Status field of type %v", obj, reflect.TypeFor[IS]())
	}
	f.Set(reflect.ValueOf(status))
	return nil
}
