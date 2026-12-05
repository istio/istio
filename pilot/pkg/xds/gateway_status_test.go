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
	"context"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayfake "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned/fake"

	"istio.io/api/label"
	"istio.io/istio/pilot/pkg/config/kube/crdclient"
	"istio.io/istio/pilot/pkg/config/kube/gateway"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/status"
	xdsfake "istio.io/istio/pilot/test/xds"
	"istio.io/istio/pkg/config/schema/collection"
	"istio.io/istio/pkg/config/schema/collections"
	"istio.io/istio/pkg/config/schema/gvr"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
)

func TestGatewayProgrammedAfterEndpointUpdate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		debounce bool
	}{
		{name: "debounced", debounce: true},
		{name: "immediate", debounce: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			test.SetForTest(t, &features.EnableEDSDebounce, tc.debounce)
			test.SetForTest(t, &features.EnableGatewayAPIStatus, true)
			const (
				ns       = "default"
				gwName   = "ingress"
				svcName  = "ingress-istio"
				hostname = svcName + "." + ns + ".svc.cluster.local"
			)
			s := xdsfake.NewFakeDiscoveryServer(t, xdsfake.FakeOptions{
				KubernetesObjectString: `
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: istio
spec:
  controllerName: istio.io/gateway-controller
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: ingress
  namespace: default
spec:
  gatewayClassName: istio
  listeners:
  - name: http
    port: 80
    protocol: HTTP
---
apiVersion: v1
kind: Service
metadata:
  name: ingress-istio
  namespace: default
  labels:
    ` + label.GatewayManaged.Name + `: istio.io-gateway-controller
spec:
  clusterIP: 10.0.0.10
  ports:
  - name: http
    port: 80
    targetPort: 8080
`,
				KubeClientModifier: preserveGatewaySpecOnStatusUpdate,
			})
			client := s.KubeClient()
			store := crdclient.NewForSchemas(client, crdclient.Option{}, collection.SchemasFor(collections.KubernetesGateway, collections.GatewayClass))
			stop := test.NewStop(t)
			go store.Run(stop)
			kube.WaitForCacheSync("gateway status store", stop, store.HasSynced)
			manager := status.NewManager(store)
			manager.Start(stop)
			controller := s.Env().GatewayAPIController.(*gateway.Controller)
			controller.SetStatusWrite(true, manager)
			t.Cleanup(func() { controller.SetStatusWrite(false, nil) })

			gateways := client.GatewayAPI().GatewayV1().Gateways(ns)
			ctx := context.Background()
			programmed := func() metav1.Condition {
				gw, err := gateways.Get(ctx, gwName, metav1.GetOptions{})
				assert.NoError(t, err)
				c := meta.FindStatusCondition(gw.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed))
				if c == nil {
					return metav1.Condition{}
				}
				return metav1.Condition{Status: c.Status, Reason: c.Reason, Message: c.Message}
			}
			noEndpoints := metav1.Condition{
				Status:  metav1.ConditionFalse,
				Reason:  string(gatewayv1.GatewayReasonAddressNotAssigned),
				Message: fmt.Sprintf("Failed to assign to any requested addresses: no instances found for hostname %q", hostname),
			}
			assert.EventuallyEqual(t, programmed, noEndpoints)

			endpointSlices := client.Kube().DiscoveryV1().EndpointSlices(ns)
			ep, err := endpointSlices.Create(ctx, &discoveryv1.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      svcName + "-slice",
					Namespace: ns,
					Labels:    map[string]string{discoveryv1.LabelServiceName: svcName},
				},
				AddressType: discoveryv1.AddressTypeIPv4,
				Ports:       []discoveryv1.EndpointPort{{Name: ptr.Of("http"), Port: ptr.Of[int32](8080), Protocol: ptr.Of(corev1.ProtocolTCP)}},
				Endpoints: []discoveryv1.Endpoint{{
					Addresses:  []string{"10.0.0.20"},
					Conditions: discoveryv1.EndpointConditions{Ready: ptr.Of(true)},
				}},
			}, metav1.CreateOptions{})
			assert.NoError(t, err)
			waitForEndpoint := func(address string) {
				t.Helper()
				assert.EventuallyEqual(t, func() string {
					shards, found := s.Env().EndpointIndex.ShardsForService(hostname, ns)
					if !found {
						return ""
					}
					shards.RLock()
					defer shards.RUnlock()
					for _, endpoints := range shards.Shards {
						if len(endpoints) > 0 {
							return endpoints[0].Addresses[0]
						}
					}
					return ""
				}, address)
				s.EnsureSynced(t)
			}
			waitForEndpoint("10.0.0.20")
			wantProgrammed := metav1.Condition{
				Status:  metav1.ConditionTrue,
				Reason:  string(gatewayv1.GatewayReasonProgrammed),
				Message: "Resource programmed, assigned to service(s) " + hostname + ":80",
			}
			assert.EventuallyEqual(t, programmed, wantProgrammed)

			ep.Endpoints[0].Addresses = []string{"10.0.0.21"}
			_, err = endpointSlices.Update(ctx, ep, metav1.UpdateOptions{})
			assert.NoError(t, err)
			waitForEndpoint("10.0.0.21")
			assert.Equal(t, programmed(), wantProgrammed)

			assert.NoError(t, endpointSlices.Delete(ctx, ep.Name, metav1.DeleteOptions{}))
			assert.EventuallyEqual(t, programmed, noEndpoints)
		})
	}
}

func preserveGatewaySpecOnStatusUpdate(client kube.Client) {
	fakeClient := client.GatewayAPI().(*gatewayfake.Clientset)
	// Match the API server's status subresource semantics. The fake's default
	// UpdateStatus replaces the whole Gateway, including its spec.
	fakeClient.PrependReactor("update", "gateways", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "status" {
			return false, nil, nil
		}
		request := action.(ktesting.UpdateAction).GetObject().(*gatewayv1.Gateway)
		current, err := fakeClient.Tracker().Get(gvr.KubernetesGateway, request.Namespace, request.Name)
		if err != nil {
			return true, nil, err
		}
		gw := current.(*gatewayv1.Gateway).DeepCopy()
		gw.Status = request.Status
		return true, gw, fakeClient.Tracker().Update(gvr.KubernetesGateway, gw, gw.Namespace)
	})
}
