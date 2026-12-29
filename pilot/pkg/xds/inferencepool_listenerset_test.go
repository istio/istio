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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/test/xds"
	"istio.io/istio/pilot/test/xdstest"
	"istio.io/istio/pkg/config/schema/gvr"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/kclient/clienttest"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/retry"
	"istio.io/istio/pkg/wellknown"
)

const inferencePoolGateway = `
apiVersion: v1
kind: Namespace
metadata:
  name: gateway-ns
---
apiVersion: v1
kind: Namespace
metadata:
  name: app-ns
---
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
  namespace: gateway-ns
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
  namespace: gateway-ns
  labels:
    gateway.networking.k8s.io/gateway-name: inference-gateway
spec: {}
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
  namespace: gateway-ns
spec:
  gatewayClassName: istio
  allowedListeners:
    namespaces:
      from: All
  listeners:
  - name: default
    port: 80
    protocol: HTTP
    allowedRoutes:
      namespaces:
        from: All
---
apiVersion: v1
kind: Service
metadata:
  name: picker
  namespace: app-ns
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
  namespace: app-ns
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
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: route
  namespace: app-ns
spec:
  parentRefs:
  - &parent
    %s
  hostnames: ["models.example.com"]
  rules:
  - backendRefs:
    - group: inference.networking.k8s.io
      kind: InferencePool
      name: pool
status:
  parents:
  - controllerName: istio.io/gateway-controller
    parentRef: *parent
    conditions:
    - type: Accepted
      status: "True"
      reason: Accepted
      message: ""
      lastTransitionTime: "2026-01-01T00:00:00Z"
`

func inferencePoolListenerSet() *gatewayv1.ListenerSet {
	return &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "team-listeners", Namespace: "app-ns"},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{
				Name:      "inference-gateway",
				Namespace: ptr.Of(gatewayv1.Namespace("gateway-ns")),
			},
			Listeners: []gatewayv1.ListenerEntry{{
				Name:     "models",
				Hostname: ptr.Of(gatewayv1.Hostname("models.example.com")),
				Port:     80,
				Protocol: gatewayv1.HTTPProtocolType,
			}},
		},
	}
}

// The endpoint picker only runs if the gateway's listener has the ext_proc filter, which depends on
// finding the Gateway a route belongs to, also when the route is attached through a ListenerSet.
func TestInferencePoolExtProcByRouteParent(t *testing.T) {
	test.SetForTest(t, &features.EnableGatewayAPIInferenceExtension, true)
	for _, tt := range []struct {
		name        string
		parent      string
		listenerSet bool
	}{
		{"gateway", `{group: gateway.networking.k8s.io, kind: Gateway, name: inference-gateway, namespace: gateway-ns}`, false},
		{"listenerset", `{group: gateway.networking.k8s.io, kind: ListenerSet, name: team-listeners}`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{
				KubernetesObjectString: fmt.Sprintf(inferencePoolGateway, tt.parent),
				// Added before the server starts, so that it waits for the ListenerSet watch to be ready.
				KubeClientModifier: func(c kube.Client) {
					for _, crd := range []schema.GroupVersionResource{gvr.ListenerSet, gvr.InferencePool} {
						clienttest.MakeCRD(t, c, crd)
					}
				},
			})
			hasExtProc := func() (bool, error) {
				proxy := s.SetupProxy(&model.Proxy{
					Type:            model.Router,
					IPAddresses:     []string{"3.0.0.1"},
					ConfigNamespace: "gateway-ns",
					Labels:          map[string]string{"gateway.networking.k8s.io/gateway-name": "inference-gateway"},
				})
				listeners := s.Listeners(proxy)
				listener := xdstest.ExtractListener("0.0.0.0_80", listeners)
				if listener == nil {
					return false, fmt.Errorf("no listener on port 80, got %v", xdstest.ExtractListenerNames(listeners))
				}
				_, httpFilters := xdstest.ExtractFilterNames(t, listener.GetFilterChains()[0])
				return slices.Contains(httpFilters, wellknown.HTTPExternalProcessing), nil
			}
			expectExtProc := func(want bool) {
				t.Helper()
				retry.UntilSuccessOrFail(t, func() error {
					got, err := hasExtProc()
					if err != nil {
						return err
					}
					if got != want {
						return fmt.Errorf("ext_proc filter on the listener: got %v, want %v", got, want)
					}
					return nil
				}, retry.Timeout(5*time.Second))
			}
			if !tt.listenerSet {
				expectExtProc(true)
				return
			}
			// Nothing else changes afterwards, so the pool has to react to the ListenerSet itself.
			expectExtProc(false)
			listenerSets := clienttest.NewWriter[*gatewayv1.ListenerSet](t, s.KubeClient())
			listenerSets.Create(inferencePoolListenerSet())
			expectExtProc(true)
			listenerSets.Delete("team-listeners", "app-ns")
			expectExtProc(false)
		})
	}
}
