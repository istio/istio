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

package xds_test

import (
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"istio.io/istio/pilot/pkg/config/kube/gateway"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	v3 "istio.io/istio/pilot/pkg/xds/v3"
	"istio.io/istio/pilot/test/xds"
	"istio.io/istio/pilot/test/xdstest"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/schema/gvr"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/kclient/clienttest"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
	"istio.io/istio/pkg/wellknown"
)

const inferencePoolPushConfig = `
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: istio
spec:
  controllerName: istio.io/gateway-controller
---
apiVersion: v1
kind: Service
metadata:
  name: inference-gateway-istio
  namespace: default
  labels:
    gateway.networking.k8s.io/gateway-name: inference-gateway
spec:
  clusterIP: 1.2.3.4
  selector:
    gateway.networking.k8s.io/gateway-name: inference-gateway
  ports:
  - name: http
    port: 80
    targetPort: 80
---
apiVersion: v1
kind: Pod
metadata:
  name: inference-gateway-istio
  namespace: default
  labels:
    gateway.networking.k8s.io/gateway-name: inference-gateway
status:
  phase: Running
  conditions:
  - type: Ready
    status: "True"
  podIP: 3.0.0.1
  podIPs:
  - ip: 3.0.0.1
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: inference-gateway
  namespace: default
spec:
  gatewayClassName: istio
  listeners:
  - name: default
    port: 80
    protocol: HTTP
---
apiVersion: v1
kind: Service
metadata:
  name: picker
  namespace: default
spec:
  clusterIP: 1.2.3.5
  ports:
  - name: grpc
    port: 9002
---
apiVersion: inference.networking.k8s.io/v1
kind: InferencePool
metadata:
  name: pool
  namespace: default
spec:
  targetPorts:
  - number: 8000
  selector:
    matchLabels:
      app: model
  endpointPickerRef:
    name: picker
    port:
      number: 9002
---
apiVersion: v1
kind: Service
metadata:
  name: %s
  namespace: default
  labels:
    istio.io/inferencepool-name: pool
    istio.io/inferencepool-extension-service: picker
    istio.io/inferencepool-extension-port: "9002"
    istio.io/inferencepool-extension-failure-mode: FailClose
    %s: %s
spec:
  clusterIP: None
  selector:
    app: model
  ports:
  - name: http-0
    port: 54321
    targetPort: 8000
`

// The listener only gets the ext_proc filter once the InferencePool has the Gateway as a parent. That is read from
// the status of the HTTPRoute, which istiod writes after it has already pushed the route. Without a push of its own,
// the gateway keeps routing to the pool without asking the endpoint picker.
func TestInferencePoolParentPush(t *testing.T) {
	test.SetForTest(t, &features.EnableGatewayAPIInferenceExtension, true)
	shadowService, err := gateway.InferencePoolServiceName("pool")
	assert.NoError(t, err)
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{
		KubernetesObjectString: fmt.Sprintf(inferencePoolPushConfig,
			shadowService, constants.InternalServiceSemantics, constants.ServiceSemanticsInferencePool),
		KubeClientModifier: func(c kube.Client) {
			clienttest.MakeCRD(t, c, gvr.InferencePool)
			// The shadow Service already is what istiod wants. A real API server sends no event for such an apply,
			// but the fake one does, and that would push the listener.
			c.Kube().(*fake.Clientset).PrependReactor("patch", "services", func(ktesting.Action) (bool, runtime.Object, error) {
				return true, &corev1.Service{}, nil
			})
		},
	})
	ads := s.Connect(&model.Proxy{
		Type:            model.Router,
		IPAddresses:     []string{"3.0.0.1"},
		ConfigNamespace: "default",
		Labels:          map[string]string{"gateway.networking.k8s.io/gateway-name": "inference-gateway"},
		Metadata: &model.NodeMetadata{
			Namespace: "default",
			Labels:    map[string]string{"gateway.networking.k8s.io/gateway-name": "inference-gateway"},
		},
	}, []string{v3.ListenerType}, []string{v3.ListenerType})

	hasExtProc := func() bool {
		listener := ads.GetHTTPListeners()["0.0.0.0_80"]
		if listener == nil {
			return false
		}
		_, httpFilters := xdstest.ExtractFilterNames(t, listener.GetFilterChains()[0])
		return slices.Contains(httpFilters, wellknown.HTTPExternalProcessing)
	}

	parent := gatewayv1.ParentReference{Name: "inference-gateway"}
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "default"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{parent}},
			Rules: []gatewayv1.HTTPRouteRule{{
				BackendRefs: []gatewayv1.HTTPBackendRef{{BackendRef: gatewayv1.BackendRef{
					BackendObjectReference: gatewayv1.BackendObjectReference{
						Group: ptr.Of(gatewayv1.Group("inference.networking.k8s.io")),
						Kind:  ptr.Of(gatewayv1.Kind("InferencePool")),
						Name:  "pool",
					},
				}}},
			}},
		},
	}
	routes := clienttest.NewWriter[*gatewayv1.HTTPRoute](t, s.KubeClient())

	// Creating the route pushes the listener. The route has no status yet, so there is no filter.
	ads.WaitClear()
	routes.Create(route)
	_, err = ads.Wait(5*time.Second, v3.ListenerType)
	assert.NoError(t, err)
	assert.Equal(t, hasExtProc(), false)

	// The status is the only change from here on.
	route.Status.Parents = []gatewayv1.RouteParentStatus{{
		ParentRef:      parent,
		ControllerName: gatewayv1.GatewayController(features.ManagedGatewayController),
		Conditions: []metav1.Condition{{
			Type:   string(gatewayv1.RouteConditionAccepted),
			Status: metav1.ConditionTrue,
			Reason: string(gatewayv1.RouteReasonAccepted),
		}},
	}}
	routes.UpdateStatus(route)
	retry.UntilOrFail(t, hasExtProc, retry.Timeout(5*time.Second), retry.Message("the listener never got the ext_proc filter"))
}
