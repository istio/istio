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

package agentgateway

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	inferencev1 "sigs.k8s.io/gateway-api-inference-extension/api/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"istio.io/istio/pilot/pkg/config/kube/gatewaycommon"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/kube/krt/krttest"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/sets"
)

func TestInferencePoolStatusListenerSetParent(t *testing.T) {
	controller := gatewayv1.GatewayController(constants.ManagedAgentgatewayController)
	test.SetForTest(t, &gatewaycommon.AgentgatewayClasses, map[gatewayv1.ObjectName]gatewayv1.GatewayController{
		constants.AgentgatewayClassName: controller,
	})
	test.SetForTest(t, &supportedControllers, sets.New(controller))

	gateway := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gateway", Namespace: "infra"},
		Spec:       gatewayv1.GatewaySpec{GatewayClassName: constants.AgentgatewayClassName},
	}
	listenerSet := &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "team-listeners", Namespace: "app"},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{Name: "gateway", Namespace: ptr.Of(gatewayv1.Namespace("infra"))},
		},
	}
	parentRef := gatewayv1.ParentReference{
		Group: ptr.Of(gatewayv1.Group(gvk.ListenerSet.Group)),
		Kind:  ptr.Of(gatewayv1.Kind(gvk.ListenerSet.Kind)),
		Name:  "team-listeners",
	}
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "app"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{parentRef}},
			Rules: []gatewayv1.HTTPRouteRule{{
				BackendRefs: []gatewayv1.HTTPBackendRef{{BackendRef: gatewayv1.BackendRef{
					BackendObjectReference: gatewayv1.BackendObjectReference{
						Group: ptr.Of(gatewayv1.Group(gvk.InferencePool.Group)),
						Kind:  ptr.Of(gatewayv1.Kind(gvk.InferencePool.Kind)),
						Name:  "pool",
					},
				}}},
			}},
		},
		Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
			Parents: []gatewayv1.RouteParentStatus{{
				ParentRef:      parentRef,
				ControllerName: controller,
				Conditions: []metav1.Condition{{
					Type:   string(gatewayv1.RouteConditionAccepted),
					Status: metav1.ConditionTrue,
				}},
			}},
		}},
	}
	routeWithStatuses := func(parents ...gatewayv1.RouteParentStatus) *gatewayv1.HTTPRoute {
		r := route.DeepCopy()
		r.Status.Parents = parents
		return r
	}
	parentStatus := func(ref gatewayv1.ParentReference, accepted metav1.ConditionStatus) gatewayv1.RouteParentStatus {
		return gatewayv1.RouteParentStatus{
			ParentRef:      ref,
			ControllerName: controller,
			Conditions:     []metav1.Condition{{Type: string(gatewayv1.RouteConditionAccepted), Status: accepted}},
		}
	}
	gatewayRef := gatewayv1.ParentReference{Name: "gateway", Namespace: ptr.Of(gatewayv1.Namespace("infra"))}
	acceptedByGateway := parentStatus(gatewayRef, metav1.ConditionTrue)
	rejectedByListenerSet := parentStatus(parentRef, metav1.ConditionFalse)
	unknownByGateway := gatewayv1.RouteParentStatus{ParentRef: gatewayRef, ControllerName: controller}
	pool := &inferencev1.InferencePool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "app"}}

	testCases := []struct {
		name         string
		inputs       []any
		want         []string
		wantAccepted metav1.ConditionStatus
	}{
		{
			name:         "uses the parent gateway of the listenerset",
			inputs:       []any{pool, route, gateway, listenerSet},
			want:         []string{"Gateway/infra/gateway"},
			wantAccepted: metav1.ConditionTrue,
		},
		{
			name:         "is accepted if the listenerset rejects the route before the gateway accepts it",
			inputs:       []any{pool, routeWithStatuses(rejectedByListenerSet, acceptedByGateway), gateway, listenerSet},
			want:         []string{"Gateway/infra/gateway"},
			wantAccepted: metav1.ConditionTrue,
		},
		{
			name:         "is accepted if the gateway accepts the route before the listenerset rejects it",
			inputs:       []any{pool, routeWithStatuses(acceptedByGateway, rejectedByListenerSet), gateway, listenerSet},
			want:         []string{"Gateway/infra/gateway"},
			wantAccepted: metav1.ConditionTrue,
		},
		{
			name:         "is not accepted if the gateway status is unknown before the listenerset rejects the route",
			inputs:       []any{pool, routeWithStatuses(unknownByGateway, rejectedByListenerSet), gateway, listenerSet},
			want:         []string{"Gateway/infra/gateway"},
			wantAccepted: metav1.ConditionFalse,
		},
		{
			name:   "has no parent if the listenerset does not exist",
			inputs: []any{pool, route, gateway},
			want:   []string{},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			opts := krttest.Options(t)
			mock := krttest.NewMock(t, tc.inputs)
			routes := krttest.GetMockCollection[*gatewayv1.HTTPRoute](mock)
			statuses, _ := InferencePoolCollection(
				krttest.GetMockCollection[*inferencev1.InferencePool](mock),
				krttest.GetMockCollection[*corev1.Service](mock),
				routes,
				krttest.GetMockCollection[*gatewayv1.Gateway](mock),
				krttest.GetMockCollection[*gatewayv1.ListenerSet](mock),
				krt.NewIndex(routes, "inferencepool-route", indexHTTPRouteByInferencePool),
				opts,
			)
			statuses.WaitUntilSynced(test.NewStop(t))

			parents := []inferencev1.ParentStatus{}
			for _, s := range statuses.List() {
				parents = append(parents, s.Status.Parents...)
			}
			got := slices.Map(parents, func(p inferencev1.ParentStatus) string {
				return string(p.ParentRef.Kind) + "/" + string(p.ParentRef.Namespace) + "/" + string(p.ParentRef.Name)
			})
			assert.Equal(t, got, tc.want)
			for _, p := range parents {
				accepted := slices.FindFunc(p.Conditions, func(c metav1.Condition) bool {
					return c.Type == string(inferencev1.InferencePoolConditionAccepted)
				})
				assert.Equal(t, accepted != nil && accepted.Status == tc.wantAccepted, true)
			}
		})
	}
}
