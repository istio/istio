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

package gateway

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	inferencev1 "sigs.k8s.io/gateway-api-inference-extension/api/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/status"
	"istio.io/istio/pkg/kube/kclient/clienttest"
	"istio.io/istio/pkg/test"
)

// resolvedRefs returns the ResolvedRefs condition of the InferencePool status queued for writing.
func resolvedRefs(sq *TestStatusQueue) (metav1.ConditionStatus, string) {
	for _, s := range sq.Statuses() {
		pool, ok := s.(*inferencev1.InferencePoolStatus)
		if !ok {
			continue
		}
		for _, p := range pool.Parents {
			for _, c := range p.Conditions {
				if c.Type == string(inferencev1.InferencePoolConditionResolvedRefs) {
					return c.Status, c.Reason
				}
			}
		}
	}
	return "", ""
}

func TestInferencePoolResolvedRefsTracksLatePickerService(t *testing.T) {
	test.SetForTest(t, &features.EnableGatewayAPIInferenceExtension, true)
	controller := setupController(t,
		NewGateway("main-gateway", InNamespace(DefaultTestNS), WithGatewayClass("istio")),
		NewHTTPRoute("test-route", InNamespace(DefaultTestNS),
			WithParentRefAndStatus("main-gateway", DefaultTestNS, IstioController),
			WithRouteParentCondition(string(gatewayv1.RouteConditionAccepted), metav1.ConditionTrue, "Accepted", "Accepted"),
			WithBackendRef("test-pool", DefaultTestNS)),
		NewInferencePool("test-pool", InNamespace(DefaultTestNS), WithExtensionRef("Service", "late-epp-svc")),
	)
	sq := &TestStatusQueue{state: map[status.Resource]any{}}
	controller.status.SetQueue(sq)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		st, reason := resolvedRefs(sq)
		assert.Equal(c, metav1.ConditionFalse, st)
		assert.Equal(c, string(inferencev1.InferencePoolReasonInvalidExtensionRef), reason)
	}, 5*time.Second, 50*time.Millisecond, "missing picker Service should be reported as InvalidExtensionRef")

	services := clienttest.NewWriter[*corev1.Service](t, controller.client)
	services.Create(NewService("late-epp-svc", InNamespace(DefaultTestNS)))

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		st, reason := resolvedRefs(sq)
		assert.Equal(c, metav1.ConditionTrue, st)
		assert.Equal(c, string(inferencev1.InferencePoolReasonResolvedRefs), reason)
	}, 5*time.Second, 50*time.Millisecond, "creating the picker Service should resolve the InferencePool reference")

	services.Delete("late-epp-svc", DefaultTestNS)
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		st, reason := resolvedRefs(sq)
		assert.Equal(c, metav1.ConditionFalse, st)
		assert.Equal(c, string(inferencev1.InferencePoolReasonInvalidExtensionRef), reason)
	}, 5*time.Second, 50*time.Millisecond, "deleting the picker Service should mark the InferencePool reference unresolved")
}
