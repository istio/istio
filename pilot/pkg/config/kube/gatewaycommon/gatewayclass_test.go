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

package gatewaycommon

import (
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gateway "sigs.k8s.io/gateway-api/apis/v1"
	gwfeatures "sigs.k8s.io/gateway-api/pkg/features"

	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/kclient/clienttest"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
)

func TestClassController(t *testing.T) {
	client := kube.NewFakeClient()
	cc := NewClassController(client)
	classes := clienttest.Wrap(t, cc.classes)
	stop := test.NewStop(t)
	client.RunAndWait(stop)
	go cc.Run(stop)
	createClass := func(name, controller string) {
		gc := &gateway.GatewayClass{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
			},
			Spec: gateway.GatewayClassSpec{
				ControllerName: gateway.GatewayController(controller),
			},
		}
		classes.CreateOrUpdate(gc)
	}
	deleteClass := func(name string) {
		classes.Delete(name, "")
	}
	expectClass := func(name, controller string) {
		t.Helper()
		retry.UntilSuccessOrFail(t, func() error {
			gc := classes.Get(name, "")
			if controller == "" {
				if gc == nil { // Expect none, got none
					return nil
				}
				return fmt.Errorf("expected no class, got %v", gc.Spec.ControllerName)
			}
			if gc == nil {
				return fmt.Errorf("expected class %v, got none", controller)
			}
			if gateway.GatewayController(controller) != gc.Spec.ControllerName {
				return fmt.Errorf("expected class %v, got %v", controller, gc.Spec.ControllerName)
			}
			return nil
		}, retry.Timeout(time.Second*3))
	}

	// Class should be created initially
	expectClass(features.GatewayAPIDefaultGatewayClass, features.ManagedGatewayController)

	// Once we delete it, it should be added back
	deleteClass(features.GatewayAPIDefaultGatewayClass)
	expectClass(features.GatewayAPIDefaultGatewayClass, features.ManagedGatewayController)

	// Overwrite the class, controller should not reconcile it back
	createClass(features.GatewayAPIDefaultGatewayClass, "different-controller")
	expectClass(features.GatewayAPIDefaultGatewayClass, "different-controller")

	// Once we delete it, it should be added back
	deleteClass(features.GatewayAPIDefaultGatewayClass)
	expectClass(features.GatewayAPIDefaultGatewayClass, features.ManagedGatewayController)

	// Create an unrelated GatewayClass, we should not do anything to it
	createClass("something-else", "different-controller")
	expectClass("something-else", "different-controller")
	deleteClass("something-else")
	expectClass("something-else", "")
}

func TestGetClassStatus(t *testing.T) {
	status := GetClassStatus(nil, ClassInfo{}, 1)
	if status == nil {
		t.Fatal("GetClassStatus returned nil")
	}
	if len(status.Conditions) == 0 {
		t.Fatal("GetClassStatus returned no conditions")
	}

	// Check that the condition is set correctly
	found := false
	for _, c := range status.Conditions {
		if c.Type == string(gateway.GatewayClassConditionStatusAccepted) {
			found = true
			if c.Status != metav1.ConditionTrue {
				t.Errorf("expected condition status True, got %v", c.Status)
			}
			if c.ObservedGeneration != 1 {
				t.Errorf("expected observed generation 1, got %v", c.ObservedGeneration)
			}
		}
	}
	if !found {
		t.Error("Accepted condition not found")
	}
}

func TestClassSupportedFeatures(t *testing.T) {
	// init() in deploymentcontroller_test.go enables agentgateway
	for controller, wantMisdirected := range map[gateway.GatewayController]bool{
		gateway.GatewayController(features.ManagedGatewayController): false,
		constants.ManagedAgentgatewayController:                      true,
	} {
		t.Run(string(controller), func(t *testing.T) {
			got := slices.Map(ClassInfos[controller].SupportedFeatures, func(f gateway.SupportedFeature) gwfeatures.FeatureName {
				return gwfeatures.FeatureName(f.Name)
			})
			assert.Equal(t, len(got) <= 64, true) // MaxItems in the CRD
			assert.Equal(t, got, slices.Sort(slices.Clone(got)))
			assert.Equal(t, slices.Contains(got, gwfeatures.MeshFeature.Name), false)
			assert.Equal(t, slices.Contains(got, gwfeatures.GatewayHTTPSListenerDetectMisdirectedRequestsFeature.Name), wantMisdirected)
		})
	}

	t.Run("stale features are cleared", func(t *testing.T) {
		stale := &gateway.GatewayClassStatus{SupportedFeatures: []gateway.SupportedFeature{{Name: "Stale"}}}
		assert.Equal(t, len(GetClassStatus(stale, ClassInfo{}, 1).SupportedFeatures), 0)
	})
}
