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

package ambient

import (
	"fmt"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gtwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	// TODO: should likely update to v1 but this is the type currently recognized byt kclient
	"istio.io/api/label"
	"istio.io/api/networking/v1alpha3"
	"istio.io/api/security/v1beta1"
	apiv1beta1 "istio.io/api/type/v1beta1"
	networkingclient "istio.io/client-go/pkg/apis/networking/v1"
	securityclient "istio.io/client-go/pkg/apis/security/v1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/security/trustdomain"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/mesh"
	"istio.io/istio/pkg/config/mesh/meshwatcher"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/kclient"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/kube/krt/krttest"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
	"istio.io/istio/pkg/workloadapi"
	"istio.io/istio/pkg/workloadapi/security"
)

const (
	rootns string = "test-system"
)

func TestConvertAuthorizationPolicyStatus(t *testing.T) {
	testCases := []struct {
		name                string
		inputAuthzPol       *securityclient.AuthorizationPolicy
		expectStatusMessage *model.StatusMessage
	}{
		{
			name: "no status - targetRef is not for ztunnel",
			inputAuthzPol: &securityclient.AuthorizationPolicy{
				Spec: v1beta1.AuthorizationPolicy{
					TargetRef: &apiv1beta1.PolicyTargetReference{
						Kind: "Service",
						Name: "test-svc",
					},
					Rules: []*v1beta1.Rule{},
				},
			},
			expectStatusMessage: nil,
		},
		{
			name: "no status - policy is fine",
			inputAuthzPol: &securityclient.AuthorizationPolicy{
				Spec: v1beta1.AuthorizationPolicy{
					Rules: []*v1beta1.Rule{
						{
							From: []*v1beta1.Rule_From{
								{
									Source: &v1beta1.Source{
										Principals: []string{
											"trust/ns/echo-1234/",
										},
									},
								},
							},
							To: []*v1beta1.Rule_To{
								{
									Operation: &v1beta1.Operation{
										Ports: []string{
											"http",
										},
									},
								},
							},
						},
					},
				},
			},
			expectStatusMessage: nil,
		},
		{
			name: "unsupported AUDIT action",
			inputAuthzPol: &securityclient.AuthorizationPolicy{
				Spec: v1beta1.AuthorizationPolicy{
					Action: v1beta1.AuthorizationPolicy_AUDIT,
					Rules: []*v1beta1.Rule{
						{
							From: []*v1beta1.Rule_From{
								{
									Source: &v1beta1.Source{
										Principals: []string{
											"trust/ns/echo-1234/",
										},
									},
								},
							},
							To: []*v1beta1.Rule_To{
								{
									Operation: &v1beta1.Operation{
										Ports: []string{
											"http",
										},
									},
								},
							},
						},
					},
				},
			},
			expectStatusMessage: &model.StatusMessage{
				Reason:  "UnsupportedValue",
				Message: "ztunnel does not support the AUDIT action",
			},
		},
		{
			name: "unsupported CUSTOM action",
			inputAuthzPol: &securityclient.AuthorizationPolicy{
				Spec: v1beta1.AuthorizationPolicy{
					Action: v1beta1.AuthorizationPolicy_CUSTOM,
					Rules: []*v1beta1.Rule{
						{
							From: []*v1beta1.Rule_From{
								{
									Source: &v1beta1.Source{
										Principals: []string{
											"trust/ns/echo-1234/",
										},
									},
								},
							},
							To: []*v1beta1.Rule_To{
								{
									Operation: &v1beta1.Operation{
										Ports: []string{
											"http",
										},
									},
								},
							},
						},
					},
				},
			},
			expectStatusMessage: &model.StatusMessage{
				Reason:  "UnsupportedValue",
				Message: "ztunnel does not support the CUSTOM action",
			},
		},
		{
			name: "unsupported HTTP methods",
			inputAuthzPol: &securityclient.AuthorizationPolicy{
				Spec: v1beta1.AuthorizationPolicy{
					Rules: []*v1beta1.Rule{
						{
							From: []*v1beta1.Rule_From{
								{
									Source: &v1beta1.Source{
										RequestPrincipals: []string{
											"example.com/sub-1",
										},
									},
								},
							},
							To: []*v1beta1.Rule_To{
								{
									Operation: &v1beta1.Operation{
										Methods: []string{
											"GET",
										},
									},
								},
							},
							When: []*v1beta1.Condition{
								{
									Key:    "request.auth.presenter",
									Values: []string{"presenter.example.com"},
								},
							},
						},
					},
				},
			},
			expectStatusMessage: &model.StatusMessage{
				Reason: "UnsupportedValue",
				Message: "ztunnel does not support HTTP attributes (found: methods, request.auth.presenter, requestPrincipals). " +
					"In ambient mode you must use a waypoint proxy to enforce HTTP rules. " +
					"Within an ALLOW policy, rules matching HTTP attributes are omitted. " +
					"This will be more restrictive than requested.",
			},
		},
		{
			name: "DENY policy with only L4 attributes - no status warning",
			inputAuthzPol: &securityclient.AuthorizationPolicy{
				Spec: v1beta1.AuthorizationPolicy{
					Action: v1beta1.AuthorizationPolicy_DENY,
					Rules: []*v1beta1.Rule{
						{
							From: []*v1beta1.Rule_From{
								{
									Source: &v1beta1.Source{
										Principals: []string{
											"cluster.local/ns/foo/sa/bar",
										},
									},
								},
							},
						},
					},
				},
			},
			expectStatusMessage: nil,
		},
		{
			name: "DENY policy with only L7 attributes denies all traffic in scope",
			inputAuthzPol: &securityclient.AuthorizationPolicy{
				Spec: v1beta1.AuthorizationPolicy{
					Action: v1beta1.AuthorizationPolicy_DENY,
					Rules: []*v1beta1.Rule{
						{
							From: []*v1beta1.Rule_From{
								{
									Source: &v1beta1.Source{
										NotRequestPrincipals: []string{
											"example.com/sub-1",
										},
									},
								},
							},
						},
					},
				},
			},
			expectStatusMessage: &model.StatusMessage{
				Reason: "UnsupportedValue",
				Message: "ztunnel does not support HTTP attributes (found: notRequestPrincipals). " +
					"In ambient mode you must use a waypoint proxy to enforce HTTP rules. " +
					"Within a DENY policy, HTTP attributes are treated as matching all traffic, so rules are " +
					"enforced on their remaining attributes only, and a rule with only HTTP attributes denies all traffic in scope. " +
					"This will be more restrictive than requested.",
			},
		},
		{
			name: "DENY policy with mixed L4 and L7 attributes is enforced without HTTP rules",
			inputAuthzPol: &securityclient.AuthorizationPolicy{
				Spec: v1beta1.AuthorizationPolicy{
					Action: v1beta1.AuthorizationPolicy_DENY,
					Rules: []*v1beta1.Rule{
						{
							From: []*v1beta1.Rule_From{
								{
									Source: &v1beta1.Source{
										Principals: []string{
											"cluster.local/ns/foo/sa/bar",
										},
										NotRequestPrincipals: []string{
											"example.com/sub-1",
										},
									},
								},
							},
						},
					},
				},
			},
			expectStatusMessage: &model.StatusMessage{
				Reason: "UnsupportedValue",
				Message: "ztunnel does not support HTTP attributes (found: notRequestPrincipals). " +
					"In ambient mode you must use a waypoint proxy to enforce HTTP rules. " +
					"Within a DENY policy, HTTP attributes are treated as matching all traffic, so rules are " +
					"enforced on their remaining attributes only, and a rule with only HTTP attributes denies all traffic in scope. " +
					"This will be more restrictive than requested.",
			},
		},
		{
			name: "DENY policy with L7-only and separate L4 rule is still enforced",
			inputAuthzPol: &securityclient.AuthorizationPolicy{
				Spec: v1beta1.AuthorizationPolicy{
					Action: v1beta1.AuthorizationPolicy_DENY,
					Rules: []*v1beta1.Rule{
						{
							From: []*v1beta1.Rule_From{
								{
									Source: &v1beta1.Source{
										NotRequestPrincipals: []string{
											"example.com/sub-1",
										},
									},
								},
							},
						},
						{
							From: []*v1beta1.Rule_From{
								{
									Source: &v1beta1.Source{
										Principals: []string{
											"cluster.local/ns/foo/sa/bar",
										},
									},
								},
							},
						},
					},
				},
			},
			expectStatusMessage: &model.StatusMessage{
				Reason: "UnsupportedValue",
				Message: "ztunnel does not support HTTP attributes (found: notRequestPrincipals). " +
					"In ambient mode you must use a waypoint proxy to enforce HTTP rules. " +
					"Within a DENY policy, HTTP attributes are treated as matching all traffic, so rules are " +
					"enforced on their remaining attributes only, and a rule with only HTTP attributes denies all traffic in scope. " +
					"This will be more restrictive than requested.",
			},
		},
		{
			name: "DENY policy with empty catch-all rule and L7-only rule is still enforced",
			inputAuthzPol: &securityclient.AuthorizationPolicy{
				Spec: v1beta1.AuthorizationPolicy{
					Action: v1beta1.AuthorizationPolicy_DENY,
					Rules: []*v1beta1.Rule{
						{},
						{
							From: []*v1beta1.Rule_From{
								{
									Source: &v1beta1.Source{
										NotRequestPrincipals: []string{
											"example.com/sub-1",
										},
									},
								},
							},
						},
					},
				},
			},
			expectStatusMessage: &model.StatusMessage{
				Reason: "UnsupportedValue",
				Message: "ztunnel does not support HTTP attributes (found: notRequestPrincipals). " +
					"In ambient mode you must use a waypoint proxy to enforce HTTP rules. " +
					"Within a DENY policy, HTTP attributes are treated as matching all traffic, so rules are " +
					"enforced on their remaining attributes only, and a rule with only HTTP attributes denies all traffic in scope. " +
					"This will be more restrictive than requested.",
			},
		},
		{
			name: "DENY policy with L4 From and L7 When is enforced on the L4 From",
			inputAuthzPol: &securityclient.AuthorizationPolicy{
				Spec: v1beta1.AuthorizationPolicy{
					Action: v1beta1.AuthorizationPolicy_DENY,
					Rules: []*v1beta1.Rule{
						{
							From: []*v1beta1.Rule_From{
								{
									Source: &v1beta1.Source{
										Principals: []string{
											"cluster.local/ns/foo/sa/bar",
										},
									},
								},
							},
							When: []*v1beta1.Condition{
								{
									Key:    "request.headers[x-token]",
									Values: []string{"secret"},
								},
							},
						},
					},
				},
			},
			expectStatusMessage: &model.StatusMessage{
				Reason: "UnsupportedValue",
				Message: "ztunnel does not support HTTP attributes (found: request.headers[x-token]). " +
					"In ambient mode you must use a waypoint proxy to enforce HTTP rules. " +
					"Within a DENY policy, HTTP attributes are treated as matching all traffic, so rules are " +
					"enforced on their remaining attributes only, and a rule with only HTTP attributes denies all traffic in scope. " +
					"This will be more restrictive than requested.",
			},
		},
		{
			name: "DENY policy with L4 From and L7-only To methods is enforced on the L4 From",
			inputAuthzPol: &securityclient.AuthorizationPolicy{
				Spec: v1beta1.AuthorizationPolicy{
					Action: v1beta1.AuthorizationPolicy_DENY,
					Rules: []*v1beta1.Rule{
						{
							From: []*v1beta1.Rule_From{
								{
									Source: &v1beta1.Source{
										Principals: []string{
											"cluster.local/ns/foo/sa/bar",
										},
									},
								},
							},
							To: []*v1beta1.Rule_To{
								{
									Operation: &v1beta1.Operation{
										Methods: []string{"GET"},
									},
								},
							},
						},
					},
				},
			},
			expectStatusMessage: &model.StatusMessage{
				Reason: "UnsupportedValue",
				Message: "ztunnel does not support HTTP attributes (found: methods). " +
					"In ambient mode you must use a waypoint proxy to enforce HTTP rules. " +
					"Within a DENY policy, HTTP attributes are treated as matching all traffic, so rules are " +
					"enforced on their remaining attributes only, and a rule with only HTTP attributes denies all traffic in scope. " +
					"This will be more restrictive than requested.",
			},
		},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			_, outStatusMessage := convertAuthorizationPolicy(rootns, trustdomain.NewBundle(constants.DefaultClusterLocalDomain, nil), tt.inputAuthzPol)
			assert.Equal(t, tt.expectStatusMessage, outStatusMessage)
		})
	}
}

func TestWaypointPolicyStatusCollection(t *testing.T) {
	stop := test.NewStop(t)
	opts := krt.NewOptionsBuilder(stop, "", krt.GlobalDebugHandler)
	c := kube.NewFakeClient()
	ctx := t.Context()

	clientAuthzPol := kclient.New[*securityclient.AuthorizationPolicy](c)
	authzPolCol := krt.WrapClient(clientAuthzPol, opts.WithName("authzPolCol")...)

	clientSvc := kclient.New[*v1.Service](c)
	svcCol := krt.WrapClient(clientSvc, opts.WithName("svcCol")...)

	clientSe := kclient.New[*networkingclient.ServiceEntry](c)
	seCol := krt.WrapClient(clientSe, opts.WithName("seCol")...)

	clientGwClass := kclient.New[*gtwapiv1.GatewayClass](c)
	gwClassCol := krt.WrapClient(clientGwClass, opts.WithName("gwClassCol")...)

	clientRoute := kclient.New[*gtwapiv1.HTTPRoute](c)
	routeCol := krt.WrapClient(clientRoute, opts.WithName("routeCol")...)

	meshConfigMock := krttest.NewMock(t, []any{
		meshwatcher.MeshConfigResource{
			MeshConfig: mesh.DefaultMeshConfig(),
		},
	})
	meshConfigCol := GetMeshConfig(meshConfigMock)
	serviceEntryVisibility := model.ServiceEntryVisibilityCollection(meshConfigCol.AsCollection(), opts)

	clientNs := kclient.New[*v1.Namespace](c)
	nsCol := krt.WrapClient(clientNs, opts.WithName("nsCol")...)

	clientGtw := kclient.New[*gtwapiv1.Gateway](c)
	gtwCol := krt.WrapClient(clientGtw, opts.WithName("gtwCol")...)
	waypointCol := krt.NewCollection(gtwCol, func(ctx krt.HandlerContext, i *gtwapiv1.Gateway) *Waypoint {
		if i == nil {
			return nil
		}
		if len(i.Status.Addresses) == 0 {
			return nil
		}
		// make a very, very simple waypoint
		return &Waypoint{
			Named: krt.Named{
				Name:      "waypoint",
				Namespace: testNS,
			},
			Address: &workloadapi.GatewayAddress{
				Destination: &workloadapi.GatewayAddress_Hostname{
					Hostname: &workloadapi.NamespacedHostname{
						Namespace: i.Namespace,
						Hostname:  i.Status.Addresses[0].Value,
					},
				},
			},
			TrafficType: constants.ServiceTraffic,
		}
	}, opts.WithName("waypoint")...)

	wpsCollection := WaypointPolicyStatusCollection(
		authzPolCol, waypointCol, svcCol, seCol, routeCol, gwClassCol, meshConfigCol, serviceEntryVisibility, nsCol, opts,
	)
	c.RunAndWait(ctx.Done())

	_, err := clientNs.Create(&v1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   testNS,
			Labels: map[string]string{label.IoIstioUseWaypoint.Name: "waypoint"},
		},
	})
	assert.NoError(t, err)

	addrType := gtwapiv1.HostnameAddressType
	_, err = clientGtw.Create(&gtwapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "waypoint",
			Namespace: testNS,
		},
		Spec: gtwapiv1.GatewaySpec{},
		Status: gtwapiv1.GatewayStatus{
			Addresses: []gtwapiv1.GatewayStatusAddress{
				{
					Type:  &addrType,
					Value: "waypoint.default.cluster.local",
				},
			},
		},
	})
	assert.NoError(t, err)

	testCases := []TestWaypointPolicyStatusCollectionTestCase{
		{
			testName: "single-bind-success-serviceentry",
			serviceEntries: []networkingclient.ServiceEntry{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "working-se",
						Namespace:  testNS,
						Generation: 1,
					},
					Spec: v1alpha3.ServiceEntry{},
				},
			},
			policy: securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "working-se-pol",
					Namespace:  testNS,
					Generation: 1,
				},
				Spec: v1beta1.AuthorizationPolicy{
					TargetRefs: []*apiv1beta1.PolicyTargetReference{
						{
							Group: gvk.ServiceEntry.Group,
							Kind:  gvk.ServiceEntry.Kind,
							Name:  "working-se",
						},
					},
					Rules:  []*v1beta1.Rule{},
					Action: 0,
				},
			},
			expect: []model.PolicyBindingStatus{
				{
					Ancestor: "ServiceEntry.networking.istio.io:ns1/working-se",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonAccepted,
						Message: "bound to " + testNS + "/waypoint",
					},
					Bound:              true,
					ObservedGeneration: 1,
				},
			},
		},
		{
			testName: "single-bind-success-serviceentry-targetRef",
			serviceEntries: []networkingclient.ServiceEntry{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "working-se-tr",
						Namespace:  testNS,
						Generation: 1,
					},
					Spec: v1alpha3.ServiceEntry{},
				},
			},
			policy: securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "working-se-pol-tr",
					Namespace:  testNS,
					Generation: 1,
				},
				Spec: v1beta1.AuthorizationPolicy{
					TargetRef: &apiv1beta1.PolicyTargetReference{
						Group: gvk.ServiceEntry.Group,
						Kind:  gvk.ServiceEntry.Kind,
						Name:  "working-se-tr",
					},
					Rules:  []*v1beta1.Rule{},
					Action: 0,
				},
			},
			expect: []model.PolicyBindingStatus{
				{
					Ancestor: "ServiceEntry.networking.istio.io:ns1/working-se-tr",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonAccepted,
						Message: "bound to " + testNS + "/waypoint",
					},
					Bound:              true,
					ObservedGeneration: 1,
				},
			},
		},
		{
			testName: "single-bind-no-waypoint-serviceentry",
			serviceEntries: []networkingclient.ServiceEntry{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "no-waypoint-se",
						Namespace: testNS,
						Labels: map[string]string{
							label.IoIstioUseWaypoint.Name: "none",
						},
						Generation: 1,
					},
					Spec: v1alpha3.ServiceEntry{},
				},
			},
			policy: securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "no-waypoint-se-pol",
					Namespace:  testNS,
					Generation: 1,
				},
				Spec: v1beta1.AuthorizationPolicy{
					TargetRefs: []*apiv1beta1.PolicyTargetReference{
						{
							Group: gvk.ServiceEntry.Group,
							Kind:  gvk.ServiceEntry.Kind,
							Name:  "no-waypoint-se",
						},
					},
					Rules:  []*v1beta1.Rule{},
					Action: 0,
				},
			},
			expect: []model.PolicyBindingStatus{
				{
					Ancestor: "ServiceEntry.networking.istio.io:ns1/no-waypoint-se",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonAncestorNotBound,
						Message: gvk.ServiceEntry.Kind + " " + testNS + "/no-waypoint-se is not bound to a waypoint",
					},
					Bound:              false,
					ObservedGeneration: 1,
				},
			},
		},
		{
			testName:       "single-bind-missing-ref-serviceentry",
			serviceEntries: []networkingclient.ServiceEntry{},
			policy: securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "missing-se-pol",
					Namespace:  testNS,
					Generation: 1,
				},
				Spec: v1beta1.AuthorizationPolicy{
					TargetRefs: []*apiv1beta1.PolicyTargetReference{
						{
							Group: gvk.ServiceEntry.Group,
							Kind:  gvk.ServiceEntry.Kind,
							Name:  "missing-se",
						},
					},
					Rules:  []*v1beta1.Rule{},
					Action: 0,
				},
			},
			expect: []model.PolicyBindingStatus{
				{
					Ancestor: "ServiceEntry.networking.istio.io:ns1/missing-se",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonTargetNotFound,
						Message: gvk.ServiceEntry.Kind + " " + testNS + "/missing-se was not found",
					},
					Bound:              false,
					ObservedGeneration: 1,
				},
			},
		},
		{
			testName: "multi-bind-success-serviceentry",
			serviceEntries: []networkingclient.ServiceEntry{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "multi-working-se-1",
						Namespace:  testNS,
						Generation: 1,
					},
					Spec: v1alpha3.ServiceEntry{},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "multi-working-se-2",
						Namespace:  testNS,
						Generation: 1,
					},
					Spec: v1alpha3.ServiceEntry{},
				},
			},
			policy: securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "multi-working-se-pol",
					Namespace:  testNS,
					Generation: 1,
				},
				Spec: v1beta1.AuthorizationPolicy{
					TargetRefs: []*apiv1beta1.PolicyTargetReference{
						{
							Group: gvk.ServiceEntry.Group,
							Kind:  gvk.ServiceEntry.Kind,
							Name:  "multi-working-se-1",
						},
						{
							Group: gvk.ServiceEntry.Group,
							Kind:  gvk.ServiceEntry.Kind,
							Name:  "multi-working-se-2",
						},
					},
					Rules:  []*v1beta1.Rule{},
					Action: 0,
				},
			},
			expect: []model.PolicyBindingStatus{
				{
					Ancestor: "ServiceEntry.networking.istio.io:ns1/multi-working-se-1",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonAccepted,
						Message: "bound to " + testNS + "/waypoint",
					},
					Bound:              true,
					ObservedGeneration: 1,
				},
				{
					Ancestor: "ServiceEntry.networking.istio.io:ns1/multi-working-se-2",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonAccepted,
						Message: "bound to " + testNS + "/waypoint",
					},
					Bound:              true,
					ObservedGeneration: 1,
				},
			},
		},
		{
			testName: "multi-partial-bind-serviceentry",
			serviceEntries: []networkingclient.ServiceEntry{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "multi-partial-no-waypoint-se-1",
						Namespace: testNS,
						Labels: map[string]string{
							label.IoIstioUseWaypoint.Name: "none",
						},
						Generation: 1,
					},
					Spec: v1alpha3.ServiceEntry{},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "multi-partial-bound-se-1",
						Namespace:  testNS,
						Generation: 1,
					},
					Spec: v1alpha3.ServiceEntry{},
				},
			},
			policy: securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "multi-partial-se-pol",
					Namespace:  testNS,
					Generation: 1,
				},
				Spec: v1beta1.AuthorizationPolicy{
					TargetRefs: []*apiv1beta1.PolicyTargetReference{
						{
							Group: gvk.ServiceEntry.Group,
							Kind:  gvk.ServiceEntry.Kind,
							Name:  "multi-partial-no-waypoint-se-1",
						},
						{
							Group: gvk.ServiceEntry.Group,
							Kind:  gvk.ServiceEntry.Kind,
							Name:  "multi-partial-bound-se-1",
						},
						{
							Group: gvk.ServiceEntry.Group,
							Kind:  gvk.ServiceEntry.Kind,
							Name:  "multi-partial-missing-se-1",
						},
					},
					Rules:  []*v1beta1.Rule{},
					Action: 0,
				},
			},
			expect: []model.PolicyBindingStatus{
				{
					Ancestor: "ServiceEntry.networking.istio.io:ns1/multi-partial-no-waypoint-se-1",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonAncestorNotBound,
						Message: gvk.ServiceEntry.Kind + " " + testNS + "/multi-partial-no-waypoint-se-1 is not bound to a waypoint",
					},
					Bound:              false,
					ObservedGeneration: 1,
				},
				{
					Ancestor: "ServiceEntry.networking.istio.io:ns1/multi-partial-bound-se-1",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonAccepted,
						Message: "bound to " + testNS + "/waypoint",
					},
					Bound:              true,
					ObservedGeneration: 1,
				},
				{
					Ancestor: "ServiceEntry.networking.istio.io:ns1/multi-partial-missing-se-1",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonTargetNotFound,
						Message: gvk.ServiceEntry.Kind + " " + testNS + "/multi-partial-missing-se-1 was not found",
					},
					Bound:              false,
					ObservedGeneration: 1,
				},
			},
		},
		{
			testName: "single-bind-success-service",
			services: []v1.Service{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "working-service",
						Namespace:  testNS,
						Generation: 1,
					},
					Spec: v1.ServiceSpec{},
				},
			},
			policy: securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "working-service-pol",
					Namespace:  testNS,
					Generation: 1,
				},
				Spec: v1beta1.AuthorizationPolicy{
					TargetRefs: []*apiv1beta1.PolicyTargetReference{
						{
							Group: gvk.Service.Group,
							Kind:  gvk.Service.Kind,
							Name:  "working-service",
						},
					},
					Rules:  []*v1beta1.Rule{},
					Action: 0,
				},
			},
			expect: []model.PolicyBindingStatus{
				{
					Ancestor: "Service.core:ns1/working-service",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonAccepted,
						Message: "bound to " + testNS + "/waypoint",
					},
					Bound:              true,
					ObservedGeneration: 1,
				},
			},
		},
		{
			testName: "single-bind-success-service-targetRef",
			services: []v1.Service{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "working-service-tr",
						Namespace:  testNS,
						Generation: 1,
					},
					Spec: v1.ServiceSpec{},
				},
			},
			policy: securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "working-service-pol-tr",
					Namespace:  testNS,
					Generation: 1,
				},
				Spec: v1beta1.AuthorizationPolicy{
					TargetRef: &apiv1beta1.PolicyTargetReference{
						Group: gvk.Service.Group,
						Kind:  gvk.Service.Kind,
						Name:  "working-service-tr",
					},
					Rules:  []*v1beta1.Rule{},
					Action: 0,
				},
			},
			expect: []model.PolicyBindingStatus{
				{
					Ancestor: "Service.core:ns1/working-service-tr",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonAccepted,
						Message: "bound to " + testNS + "/waypoint",
					},
					Bound:              true,
					ObservedGeneration: 1,
				},
			},
		},
		{
			testName: "single-bind-no-waypoint-service",
			services: []v1.Service{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "no-waypoint-service",
						Namespace: testNS,
						Labels: map[string]string{
							label.IoIstioUseWaypoint.Name: "none",
						},
						Generation: 1,
					},
					Spec: v1.ServiceSpec{},
				},
			},
			policy: securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "no-waypoint-service-pol",
					Namespace:  testNS,
					Generation: 1,
				},
				Spec: v1beta1.AuthorizationPolicy{
					TargetRefs: []*apiv1beta1.PolicyTargetReference{
						{
							Group: gvk.Service.Group,
							Kind:  gvk.Service.Kind,
							Name:  "no-waypoint-service",
						},
					},
					Rules:  []*v1beta1.Rule{},
					Action: 0,
				},
			},
			expect: []model.PolicyBindingStatus{
				{
					Ancestor: "Service.core:ns1/no-waypoint-service",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonAncestorNotBound,
						Message: "Service " + testNS + "/no-waypoint-service is not bound to a waypoint",
					},
					Bound:              false,
					ObservedGeneration: 1,
				},
			},
		},
		{
			testName: "single-bind-no-service",
			policy: securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "no-service-pol",
					Namespace:  testNS,
					Generation: 1,
				},
				Spec: v1beta1.AuthorizationPolicy{
					TargetRefs: []*apiv1beta1.PolicyTargetReference{
						{
							Group: gvk.Service.Group,
							Kind:  gvk.Service.Kind,
							Name:  "no-service",
						},
					},
					Rules:  []*v1beta1.Rule{},
					Action: 0,
				},
			},
			expect: []model.PolicyBindingStatus{
				{
					Ancestor: "Service.core:ns1/no-service",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonTargetNotFound,
						Message: "Service " + testNS + "/no-service was not found",
					},
					Bound:              false,
					ObservedGeneration: 1,
				},
			},
		},
		{
			testName: "single-bind-success-gateway",
			policy: securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "single-gateway-pol",
					Namespace:  testNS,
					Generation: 1,
				},
				Spec: v1beta1.AuthorizationPolicy{
					TargetRefs: []*apiv1beta1.PolicyTargetReference{
						{
							Group: gvk.KubernetesGateway.Group,
							Kind:  gvk.KubernetesGateway.Kind,
							Name:  "waypoint",
						},
					},
					Rules:  []*v1beta1.Rule{},
					Action: 0,
				},
			},
			expect: []model.PolicyBindingStatus{
				{
					Ancestor: "Gateway.gateway.networking.k8s.io:ns1/waypoint",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonAccepted,
						Message: "bound to " + testNS + "/waypoint",
					},
					Bound:              true,
					ObservedGeneration: 1,
				},
			},
		},
		{
			testName: "single-bind-success-gateway-targetRef",
			policy: securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "single-gateway-pol-tr",
					Namespace:  testNS,
					Generation: 1,
				},
				Spec: v1beta1.AuthorizationPolicy{
					TargetRefs: []*apiv1beta1.PolicyTargetReference{
						{
							Group: gvk.KubernetesGateway.Group,
							Kind:  gvk.KubernetesGateway.Kind,
							Name:  "waypoint",
						},
					},
					Rules:  []*v1beta1.Rule{},
					Action: 0,
				},
			},
			expect: []model.PolicyBindingStatus{
				{
					Ancestor: "Gateway.gateway.networking.k8s.io:ns1/waypoint",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonAccepted,
						Message: "bound to " + testNS + "/waypoint",
					},
					Bound:              true,
					ObservedGeneration: 1,
				},
			},
		},
		{
			testName: "single-bind-no-gateway",
			policy: securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "single-no-gateway-pol",
					Namespace:  testNS,
					Generation: 1,
				},
				Spec: v1beta1.AuthorizationPolicy{
					TargetRefs: []*apiv1beta1.PolicyTargetReference{
						{
							Group: gvk.KubernetesGateway.Group,
							Kind:  gvk.KubernetesGateway.Kind,
							Name:  "not-a-waypoint",
						},
					},
					Rules:  []*v1beta1.Rule{},
					Action: 0,
				},
			},
			expect: []model.PolicyBindingStatus{
				{
					Ancestor: "Gateway.gateway.networking.k8s.io:ns1/not-a-waypoint",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonTargetNotFound,
						Message: "not bound",
					},
					Bound:              false,
					ObservedGeneration: 1,
				},
			},
		},
		{
			testName: "multi-bind-partial-all-resources",
			policy: securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "multi-partial-all-pol",
					Namespace:  testNS,
					Generation: 1,
				},
				Spec: v1beta1.AuthorizationPolicy{
					TargetRefs: []*apiv1beta1.PolicyTargetReference{
						{
							Group: gvk.ServiceEntry.Group,
							Kind:  gvk.ServiceEntry.Kind,
							Name:  "working-se",
						},
						{
							Group: gvk.ServiceEntry.Group,
							Kind:  gvk.ServiceEntry.Kind,
							Name:  "no-waypoint-se",
						},
						{
							Group: gvk.ServiceEntry.Group,
							Kind:  gvk.ServiceEntry.Kind,
							Name:  "missing-se",
						},
						{
							Group: gvk.Service.Group,
							Kind:  gvk.Service.Kind,
							Name:  "working-service",
						},
						{
							Group: gvk.Service.Group,
							Kind:  gvk.Service.Kind,
							Name:  "no-waypoint-service",
						},
						{
							Group: gvk.Service.Group,
							Kind:  gvk.Service.Kind,
							Name:  "no-service",
						},
						{
							Group: gvk.KubernetesGateway.Group,
							Kind:  gvk.KubernetesGateway.Kind,
							Name:  "waypoint",
						},
						{
							Group: gvk.KubernetesGateway.Group,
							Kind:  gvk.KubernetesGateway.Kind,
							Name:  "not-a-waypoint",
						},
					},
					Rules:  []*v1beta1.Rule{},
					Action: 0,
				},
			},
			expect: []model.PolicyBindingStatus{
				{
					Ancestor: "ServiceEntry.networking.istio.io:ns1/working-se",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonAccepted,
						Message: "bound to " + testNS + "/waypoint",
					},
					Bound:              true,
					ObservedGeneration: 1,
				},
				{
					Ancestor: "ServiceEntry.networking.istio.io:ns1/no-waypoint-se",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonAncestorNotBound,
						Message: gvk.ServiceEntry.Kind + " " + testNS + "/no-waypoint-se is not bound to a waypoint",
					},
					Bound:              false,
					ObservedGeneration: 1,
				},
				{
					Ancestor: "ServiceEntry.networking.istio.io:ns1/missing-se",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonTargetNotFound,
						Message: gvk.ServiceEntry.Kind + " " + testNS + "/missing-se was not found",
					},
					Bound:              false,
					ObservedGeneration: 1,
				},
				{
					Ancestor: "Service.core:ns1/working-service",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonAccepted,
						Message: "bound to " + testNS + "/waypoint",
					},
					Bound:              true,
					ObservedGeneration: 1,
				},
				{
					Ancestor: "Service.core:ns1/no-waypoint-service",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonAncestorNotBound,
						Message: "Service " + testNS + "/no-waypoint-service is not bound to a waypoint",
					},
					Bound:              false,
					ObservedGeneration: 1,
				},
				{
					Ancestor: "Service.core:ns1/no-service",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonTargetNotFound,
						Message: "Service " + testNS + "/no-service was not found",
					},
					Bound:              false,
					ObservedGeneration: 1,
				},
				{
					Ancestor: "Gateway.gateway.networking.k8s.io:ns1/waypoint",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonAccepted,
						Message: "bound to " + testNS + "/waypoint",
					},
					Bound:              true,
					ObservedGeneration: 1,
				},
				{
					Ancestor: "Gateway.gateway.networking.k8s.io:ns1/not-a-waypoint",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonTargetNotFound,
						Message: "not bound",
					},
					Bound:              false,
					ObservedGeneration: 1,
				},
			},
		},
		{
			testName: "single-bind-gateway-class",
			gatewayClasses: []gtwapiv1.GatewayClass{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "istio-waypoint",
					},
					Spec: gtwapiv1.GatewayClassSpec{
						ControllerName: constants.ManagedGatewayMeshController,
					},
				},
			},
			policy: securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "single-gateway-class-pol",
					Namespace:  "istio-system",
					Generation: 1,
				},
				Spec: v1beta1.AuthorizationPolicy{
					TargetRefs: []*apiv1beta1.PolicyTargetReference{
						{
							Group: gvk.GatewayClass.Group,
							Kind:  gvk.GatewayClass.Kind,
							Name:  "istio-waypoint",
						},
					},
					Rules:  []*v1beta1.Rule{},
					Action: 0,
				},
			},
			expect: []model.PolicyBindingStatus{
				{
					Ancestor: "GatewayClass.gateway.networking.k8s.io:istio-system/istio-waypoint",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonAccepted,
						Message: "bound to istio-waypoint",
					},
					Bound:              true,
					ObservedGeneration: 1,
				},
			},
		},
		{
			testName:       "nonexistent-gateway-class",
			gatewayClasses: []gtwapiv1.GatewayClass{},
			policy: securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "single-no-gateway-class-pol",
					Namespace:  "istio-system",
					Generation: 1,
				},
				Spec: v1beta1.AuthorizationPolicy{
					TargetRefs: []*apiv1beta1.PolicyTargetReference{
						{
							Group: gvk.GatewayClass.Group,
							Kind:  gvk.GatewayClass.Kind,
							Name:  "nonexistent-gateway-class",
						},
					},
					Rules:  []*v1beta1.Rule{},
					Action: 0,
				},
			},
			expect: []model.PolicyBindingStatus{
				{
					Ancestor: "GatewayClass.gateway.networking.k8s.io:istio-system/nonexistent-gateway-class",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonTargetNotFound,
						Message: "not bound",
					},
					Bound:              false,
					ObservedGeneration: 1,
				},
			},
		},
		{
			testName: "non-waypoint-gateway-class",
			gatewayClasses: []gtwapiv1.GatewayClass{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "not-for-waypoint",
					},
					Spec: gtwapiv1.GatewayClassSpec{
						ControllerName: "random-controller",
					},
				},
			},
			policy: securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "non-waypoint-gateway-class-pol",
					Namespace:  "istio-system",
					Generation: 1,
				},
				Spec: v1beta1.AuthorizationPolicy{
					TargetRefs: []*apiv1beta1.PolicyTargetReference{
						{
							Group: gvk.GatewayClass.Group,
							Kind:  gvk.GatewayClass.Kind,
							Name:  "not-for-waypoint",
						},
					},
					Rules:  []*v1beta1.Rule{},
					Action: 0,
				},
			},
			expect: []model.PolicyBindingStatus{
				{
					Ancestor: "GatewayClass.gateway.networking.k8s.io:istio-system/not-for-waypoint",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonInvalid,
						Message: fmt.Sprintf("GatewayClass must use controller name `%s` for waypoints", constants.ManagedGatewayMeshController),
					},
					Bound:              false,
					ObservedGeneration: 1,
				},
			},
		},
		{
			testName: "gateway-class-ap-not-in-root-ns",
			gatewayClasses: []gtwapiv1.GatewayClass{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "waypoint",
					},
					Spec: gtwapiv1.GatewayClassSpec{
						ControllerName: constants.ManagedGatewayMeshController,
					},
				},
			},
			policy: securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "gateway-class-ap-not-in-root-ns-pol",
					Namespace:  "other-ns",
					Generation: 1,
				},
				Spec: v1beta1.AuthorizationPolicy{
					TargetRefs: []*apiv1beta1.PolicyTargetReference{
						{
							Group: gvk.GatewayClass.Group,
							Kind:  gvk.GatewayClass.Kind,
							Name:  "waypoint",
						},
					},
					Rules:  []*v1beta1.Rule{},
					Action: 0,
				},
			},
			expect: []model.PolicyBindingStatus{
				{
					Ancestor: "GatewayClass.gateway.networking.k8s.io:other-ns/waypoint",
					Status: &model.StatusMessage{
						Reason:  model.WaypointPolicyReasonInvalid,
						Message: "AuthorizationPolicy must be in the root namespace `istio-system` when referencing a GatewayClass",
					},
					Bound:              false,
					ObservedGeneration: 1,
				},
			},
		},
	}

	// these nolint are to suppress findings regarding copying the mutex contained within our service entry proto fields

	// nolint: govet
	for _, tc := range testCases {
		t.Run(tc.testName, func(t *testing.T) {
			// nolint: govet
			for _, se := range tc.serviceEntries {
				_, err := clientSe.Create(&se)
				assert.NoError(t, err)
			}

			for _, s := range tc.services {
				_, err := clientSvc.Create(&s)
				assert.NoError(t, err)
			}

			for _, gwClass := range tc.gatewayClasses {
				_, err := clientGwClass.Create(&gwClass)
				assert.NoError(t, err)
			}

			_, err := clientAuthzPol.Create(&tc.policy)
			assert.NoError(t, err)

			assert.EventuallyEqual(t, func() []model.PolicyBindingStatus {
				s := getStatus(wpsCollection, tc.policy.Name, tc.policy.Namespace)
				if s == nil {
					return nil
				}
				return s.Conditions
			}, tc.expect, retry.Timeout(2*time.Second))
		})
	}

	t.Run("HTTPRoute and parent updates are reflected in existing statuses", func(t *testing.T) {
		test.SetForTest(t, &features.EnableGatewayAPIHTTPRouteAuth, true)
		policy := &securityclient.AuthorizationPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "route-policy", Namespace: testNS},
			Spec: v1beta1.AuthorizationPolicy{TargetRefs: []*apiv1beta1.PolicyTargetReference{{
				Group: gvk.HTTPRoute.Group, Kind: "HTTPRoute", Name: "route",
			}}},
		}
		_, err := clientAuthzPol.Create(policy)
		assert.NoError(t, err)
		assertReason := func(reason string) {
			t.Helper()
			assert.EventuallyEqual(t, func() string {
				s := getStatus(wpsCollection, policy.Name, policy.Namespace)
				if s == nil || len(s.Conditions) != 1 {
					return ""
				}
				return s.Conditions[0].Status.Reason
			}, reason)
		}
		assertReason(model.WaypointPolicyReasonTargetNotFound)

		route, err := clientRoute.Create(&gtwapiv1.HTTPRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: testNS, Generation: 1},
			Spec: gtwapiv1.HTTPRouteSpec{CommonRouteSpec: gtwapiv1.CommonRouteSpec{
				ParentRefs: []gtwapiv1.ParentReference{{Group: ptr.Of(gtwapiv1.Group("")), Kind: ptr.Of(gtwapiv1.Kind("Service")), Name: "route-svc"}},
			}},
		})
		assert.NoError(t, err)
		assertReason(model.WaypointPolicyReasonAncestorNotBound)
		route.Status.Parents = []gtwapiv1.RouteParentStatus{{
			ParentRef:      route.Spec.ParentRefs[0],
			ControllerName: gtwapiv1.GatewayController(features.ManagedGatewayController),
			Conditions: []metav1.Condition{{
				Type: string(gtwapiv1.RouteConditionAccepted), Status: metav1.ConditionTrue, ObservedGeneration: 1,
			}},
		}}
		route, err = clientRoute.UpdateStatus(route)
		assert.NoError(t, err)
		svc, err := clientSvc.Create(&v1.Service{ObjectMeta: metav1.ObjectMeta{Name: "route-svc", Namespace: testNS}})
		assert.NoError(t, err)
		assertReason(model.WaypointPolicyReasonAccepted)

		svc.Labels = map[string]string{label.IoIstioUseWaypoint.Name: "none"}
		svc, err = clientSvc.Update(svc)
		assert.NoError(t, err)
		assertReason(model.WaypointPolicyReasonAncestorNotBound)
		svc.Labels = nil
		_, err = clientSvc.Update(svc)
		assert.NoError(t, err)
		assertReason(model.WaypointPolicyReasonAccepted)

		route.Status.Parents[0].Conditions[0].Status = metav1.ConditionFalse
		route, err = clientRoute.UpdateStatus(route)
		assert.NoError(t, err)
		assertReason(model.WaypointPolicyReasonAncestorNotBound)
		route.Status.Parents[0].Conditions[0].Status = metav1.ConditionTrue
		_, err = clientRoute.UpdateStatus(route)
		assert.NoError(t, err)
		assertReason(model.WaypointPolicyReasonAccepted)

		assert.NoError(t, clientRoute.Delete(route.Name, route.Namespace))
		assertReason(model.WaypointPolicyReasonTargetNotFound)
	})

	t.Run("root namespace change is reflected in existing statuses", func(t *testing.T) {
		updated := mesh.DefaultMeshConfig()
		updated.RootNamespace = "new-root"
		meshConfigCol.Set(&MeshConfig{MeshConfig: updated})

		assert.EventuallyEqual(t, func() *model.StatusMessage {
			s := getStatus(wpsCollection, "gateway-class-ap-not-in-root-ns-pol", "other-ns")
			if s == nil || len(s.Conditions) != 1 {
				return nil
			}
			return s.Conditions[0].Status
		}, &model.StatusMessage{
			Reason:  model.WaypointPolicyReasonInvalid,
			Message: "AuthorizationPolicy must be in the root namespace `new-root` when referencing a GatewayClass",
		}, retry.Timeout(2*time.Second))
	})
}

type TestWaypointPolicyStatusCollectionTestCase struct {
	testName       string
	serviceEntries []networkingclient.ServiceEntry
	services       []v1.Service
	gatewayClasses []gtwapiv1.GatewayClass
	policy         securityclient.AuthorizationPolicy
	expect         []model.PolicyBindingStatus
}

func TestWaypointPolicyStatusCollectionHTTPRoute(t *testing.T) {
	parent := func(group, kind, name string) gtwapiv1.RouteParentStatus {
		return gtwapiv1.RouteParentStatus{
			ParentRef: gtwapiv1.ParentReference{
				Group: ptr.Of(gtwapiv1.Group(group)),
				Kind:  ptr.Of(gtwapiv1.Kind(kind)),
				Name:  gtwapiv1.ObjectName(name),
			},
			ControllerName: gtwapiv1.GatewayController(features.ManagedGatewayController),
			Conditions: []metav1.Condition{{
				Type:               string(gtwapiv1.RouteConditionAccepted),
				Status:             metav1.ConditionTrue,
				ObservedGeneration: 1,
			}},
		}
	}
	serviceParent := parent("", "Service", "svc")
	serviceEntryParent := parent(gvk.ServiceEntry.Group, "ServiceEntry", "se")
	rejectedParent := *serviceParent.DeepCopy()
	rejectedParent.Conditions[0].Status = metav1.ConditionFalse
	staleParent := *serviceParent.DeepCopy()
	staleParent.Conditions[0].ObservedGeneration = 0
	foreignParent := *serviceParent.DeepCopy()
	foreignParent.ControllerName = "example.com/other-controller"
	crossNamespaceParent := *serviceParent.DeepCopy()
	crossNamespaceParent.ParentRef.Namespace = ptr.Of(gtwapiv1.Namespace("other"))

	cases := []struct {
		name            string
		parents         []gtwapiv1.RouteParentStatus
		featureDisabled bool
		wantReason      string
		wantBound       bool
	}{
		{
			name: "service entry parent", parents: []gtwapiv1.RouteParentStatus{serviceEntryParent},
			wantReason: model.WaypointPolicyReasonAccepted, wantBound: true,
		},
		{
			name: "multiple parents deduplicate waypoint", parents: []gtwapiv1.RouteParentStatus{serviceParent, serviceEntryParent},
			wantReason: model.WaypointPolicyReasonAccepted, wantBound: true,
		},
		{
			name: "one accepted parent suffices", parents: []gtwapiv1.RouteParentStatus{rejectedParent, serviceEntryParent},
			wantReason: model.WaypointPolicyReasonAccepted, wantBound: true,
		},
		{
			name:       "no attachment status",
			wantReason: model.WaypointPolicyReasonAncestorNotBound,
		},
		{
			name: "stale attachment", parents: []gtwapiv1.RouteParentStatus{staleParent},
			wantReason: model.WaypointPolicyReasonAncestorNotBound,
		},
		{
			name: "another controller", parents: []gtwapiv1.RouteParentStatus{foreignParent},
			wantReason: model.WaypointPolicyReasonAncestorNotBound,
		},
		{
			name: "gateway parent", parents: []gtwapiv1.RouteParentStatus{parent(gvk.KubernetesGateway.Group, "Gateway", "waypoint")},
			wantReason: model.WaypointPolicyReasonAncestorNotBound,
		},
		{
			name: "parent namespace is honored", parents: []gtwapiv1.RouteParentStatus{crossNamespaceParent},
			wantReason: model.WaypointPolicyReasonAncestorNotBound,
		},
		{
			name: "feature disabled", parents: []gtwapiv1.RouteParentStatus{serviceParent}, featureDisabled: true,
			wantReason: model.WaypointPolicyReasonInvalid,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			test.SetForTest(t, &features.EnableGatewayAPIHTTPRouteAuth, !tt.featureDisabled)
			opts := krttest.Options(t)
			route := &gtwapiv1.HTTPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "ns", Generation: 1},
				Status:     gtwapiv1.HTTPRouteStatus{RouteStatus: gtwapiv1.RouteStatus{Parents: tt.parents}},
			}
			for _, p := range tt.parents {
				route.Spec.ParentRefs = append(route.Spec.ParentRefs, p.ParentRef)
			}
			if len(route.Spec.ParentRefs) == 0 {
				route.Spec.ParentRefs = []gtwapiv1.ParentReference{serviceParent.ParentRef}
			}
			mock := krttest.NewMock(t, []any{
				route,
				&securityclient.AuthorizationPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "policy", Namespace: "ns"},
					Spec: v1beta1.AuthorizationPolicy{TargetRefs: []*apiv1beta1.PolicyTargetReference{{
						Group: gvk.HTTPRoute.Group, Kind: "HTTPRoute", Name: "route",
					}}},
				},
				Waypoint{Named: krt.Named{Name: "waypoint", Namespace: "ns"}, TrafficType: constants.ServiceTraffic},
				&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{label.IoIstioUseWaypoint.Name: "waypoint"}}},
				&v1.Service{ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns"}},
				&networkingclient.ServiceEntry{ObjectMeta: metav1.ObjectMeta{Name: "se", Namespace: "ns"}},
				MeshConfig{MeshConfig: mesh.DefaultMeshConfig()},
			})
			meshConfig := krttest.GetMockSingleton[MeshConfig](mock)
			statuses := WaypointPolicyStatusCollection(
				krttest.GetMockCollection[*securityclient.AuthorizationPolicy](mock),
				krttest.GetMockCollection[Waypoint](mock),
				krttest.GetMockCollection[*v1.Service](mock),
				krttest.GetMockCollection[*networkingclient.ServiceEntry](mock),
				krttest.GetMockCollection[*gtwapiv1.HTTPRoute](mock),
				krttest.GetMockCollection[*gtwapiv1.GatewayClass](mock),
				meshConfig, model.ServiceEntryVisibilityCollection(meshConfig.AsCollection(), opts),
				krttest.GetMockCollection[*v1.Namespace](mock), opts,
			)
			assert.EventuallyEqual(t, func() string {
				s := statuses.GetKey("ns/policy")
				if s == nil || len(s.Conditions) != 1 {
					return ""
				}
				return s.Conditions[0].Status.Reason
			}, tt.wantReason)
			binding := statuses.GetKey("ns/policy").Conditions[0]
			assert.Equal(t, binding.Bound, tt.wantBound)
			if tt.wantBound {
				assert.Equal(t, binding.Status.Message, "bound to ns/waypoint")
			}
		})
	}
}

func getStatus[T any](col krt.Collection[T], name, namespace string) *T {
	return col.GetKey(namespace + "/" + name)
}

func TestConvertAuthorizationPolicyNilEntries(t *testing.T) {
	policy := func(rules ...*v1beta1.Rule) *securityclient.AuthorizationPolicy {
		return &securityclient.AuthorizationPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"},
			Spec: v1beta1.AuthorizationPolicy{
				Action: v1beta1.AuthorizationPolicy_DENY,
				Rules:  rules,
			},
		}
	}
	testCases := []struct {
		name  string
		rules []*v1beta1.Rule
		want  []*v1beta1.Rule
	}{
		{
			name:  "nil operation",
			rules: []*v1beta1.Rule{{To: []*v1beta1.Rule_To{{}}}},
			want:  []*v1beta1.Rule{{To: []*v1beta1.Rule_To{{Operation: &v1beta1.Operation{}}}}},
		},
		{
			name:  "nil source",
			rules: []*v1beta1.Rule{{From: []*v1beta1.Rule_From{{}}}},
			want:  []*v1beta1.Rule{{From: []*v1beta1.Rule_From{{Source: &v1beta1.Source{}}}}},
		},
		{
			name:  "nil to",
			rules: []*v1beta1.Rule{{To: []*v1beta1.Rule_To{nil}}},
			want:  []*v1beta1.Rule{{To: []*v1beta1.Rule_To{{Operation: &v1beta1.Operation{}}}}},
		},
		{
			name:  "nil from",
			rules: []*v1beta1.Rule{{From: []*v1beta1.Rule_From{nil}}},
			want:  []*v1beta1.Rule{{From: []*v1beta1.Rule_From{{Source: &v1beta1.Source{}}}}},
		},
		{
			name:  "nil condition",
			rules: []*v1beta1.Rule{{When: []*v1beta1.Condition{nil, {Key: "source.ip", Values: []string{"1.2.3.4"}}}}},
			want:  []*v1beta1.Rule{{When: []*v1beta1.Condition{{Key: "source.ip", Values: []string{"1.2.3.4"}}}}},
		},
		{
			name:  "nil rule",
			rules: []*v1beta1.Rule{nil, {From: []*v1beta1.Rule_From{{Source: &v1beta1.Source{Namespaces: []string{"foo"}}}}}},
			want:  []*v1beta1.Rule{{From: []*v1beta1.Rule_From{{Source: &v1beta1.Source{Namespaces: []string{"foo"}}}}}},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, gotStatus := convertAuthorizationPolicy(rootns, trustdomain.NewBundle(constants.DefaultClusterLocalDomain, nil), policy(tc.rules...))
			want, wantStatus := convertAuthorizationPolicy(rootns, trustdomain.NewBundle(constants.DefaultClusterLocalDomain, nil), policy(tc.want...))
			assert.Equal(t, got, want)
			assert.Equal(t, gotStatus, wantStatus)
		})
	}
}

func TestConvertAuthorizationPolicyScope(t *testing.T) {
	testCases := []struct {
		name      string
		namespace string
		selector  *apiv1beta1.WorkloadSelector
		want      security.Scope
	}{
		{
			name:      "nil selector",
			namespace: "ns",
			selector:  nil,
			want:      security.Scope_NAMESPACE,
		},
		{
			name:      "empty selector",
			namespace: "ns",
			selector:  &apiv1beta1.WorkloadSelector{},
			want:      security.Scope_NAMESPACE,
		},
		{
			name:      "empty match labels",
			namespace: "ns",
			selector:  &apiv1beta1.WorkloadSelector{MatchLabels: map[string]string{}},
			want:      security.Scope_NAMESPACE,
		},
		{
			name:      "empty selector in root namespace",
			namespace: rootns,
			selector:  &apiv1beta1.WorkloadSelector{},
			want:      security.Scope_GLOBAL,
		},
		{
			name:      "match labels",
			namespace: "ns",
			selector:  &apiv1beta1.WorkloadSelector{MatchLabels: map[string]string{"app": "a"}},
			want:      security.Scope_WORKLOAD_SELECTOR,
		},
		{
			name:      "match labels in root namespace",
			namespace: rootns,
			selector:  &apiv1beta1.WorkloadSelector{MatchLabels: map[string]string{"app": "a"}},
			want:      security.Scope_WORKLOAD_SELECTOR,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, gotStatus := convertAuthorizationPolicy(rootns, trustdomain.NewBundle(constants.DefaultClusterLocalDomain, nil), &securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: tc.namespace},
				Spec: v1beta1.AuthorizationPolicy{
					Selector: tc.selector,
					Action:   v1beta1.AuthorizationPolicy_DENY,
				},
			})
			assert.Equal(t, gotStatus, nil)
			assert.Equal(t, got.Scope, tc.want)
		})
	}
}

func TestConvertAuthorizationPolicyTrustDomains(t *testing.T) {
	prefix := func(v string) *security.StringMatch {
		return &security.StringMatch{MatchType: &security.StringMatch_Prefix{Prefix: v}}
	}
	exact := func(v string) *security.StringMatch {
		return &security.StringMatch{MatchType: &security.StringMatch_Exact{Exact: v}}
	}
	presence := &security.StringMatch{MatchType: &security.StringMatch_Presence{}}
	// group builds a group with one clause per match.
	group := func(m ...*security.Match) *security.Group {
		g := &security.Group{}
		for _, match := range m {
			g.Rules = append(g.Rules, &security.Rules{Matches: []*security.Match{match}})
		}
		return g
	}
	source := func(s ...*v1beta1.Source) *v1beta1.Rule {
		r := &v1beta1.Rule{}
		for _, src := range s {
			r.From = append(r.From, &v1beta1.Rule_From{Source: src})
		}
		return r
	}
	when := func(values, notValues []string) *v1beta1.Rule {
		return &v1beta1.Rule{When: []*v1beta1.Condition{{Key: "source.trustDomain", Values: values, NotValues: notValues}}}
	}
	status := func(fields string, boilerplate ...string) *model.StatusMessage {
		return &model.StatusMessage{
			Reason:  "UnsupportedValue",
			Message: fmt.Sprintf(trustDomainFmt, fields, strings.Join(boilerplate, " ")),
		}
	}
	allow, deny := v1beta1.AuthorizationPolicy_ALLOW, v1beta1.AuthorizationPolicy_DENY
	bundle := trustdomain.NewBundle("cluster.local", nil)
	aliases := trustdomain.NewBundle("new.td", []string{"old.td"})
	aliasMatches := []*security.StringMatch{prefix("new.td/"), prefix("old.td/")}

	testCases := []struct {
		name       string
		action     v1beta1.AuthorizationPolicy_Action
		bundle     trustdomain.Bundle
		rule       *v1beta1.Rule
		want       []*security.Group
		wantStatus *model.StatusMessage
	}{
		{
			name:   "deny trustDomains",
			action: deny,
			rule:   source(&v1beta1.Source{TrustDomains: []string{"td"}}),
			want:   []*security.Group{group(&security.Match{Principals: []*security.StringMatch{prefix("td/")}})},
		},
		{
			name:   "deny notTrustDomains",
			action: deny,
			rule:   source(&v1beta1.Source{NotTrustDomains: []string{"td"}}),
			want:   []*security.Group{group(&security.Match{NotPrincipals: []*security.StringMatch{prefix("td/")}})},
		},
		{
			name:   "deny namespaces and trustDomains",
			action: deny,
			rule:   source(&v1beta1.Source{Namespaces: []string{"a"}, TrustDomains: []string{"td"}}),
			want:   []*security.Group{group(&security.Match{Namespaces: []*security.StringMatch{exact("a")}, Principals: []*security.StringMatch{prefix("td/")}})},
		},
		{
			name:   "allow namespaces and notTrustDomains",
			action: allow,
			rule:   source(&v1beta1.Source{Namespaces: []string{"a"}, NotTrustDomains: []string{"td"}}),
			want:   []*security.Group{group(&security.Match{Namespaces: []*security.StringMatch{exact("a")}, NotPrincipals: []*security.StringMatch{prefix("td/")}})},
		},
		{
			name:   "allow notPrincipals and notTrustDomains",
			action: allow,
			rule:   source(&v1beta1.Source{NotPrincipals: []string{"x/ns/a/sa/b"}, NotTrustDomains: []string{"td"}}),
			want:   []*security.Group{group(&security.Match{NotPrincipals: []*security.StringMatch{exact("x/ns/a/sa/b"), prefix("td/")}})},
		},
		{
			name:   "allow wildcards",
			action: allow,
			rule:   source(&v1beta1.Source{TrustDomains: []string{"*", "prod-*"}}),
			want:   []*security.Group{group(&security.Match{Principals: []*security.StringMatch{presence, prefix("prod-")}})},
		},
		{
			name:   "deny when",
			action: deny,
			rule:   when([]string{"td"}, []string{"other"}),
			want: []*security.Group{group(&security.Match{
				Principals:    []*security.StringMatch{prefix("td/")},
				NotPrincipals: []*security.StringMatch{prefix("other/")},
			})},
		},
		{
			name:   "aliases in sources",
			action: deny,
			bundle: aliases,
			rule:   source(&v1beta1.Source{TrustDomains: []string{"old.td"}}, &v1beta1.Source{NotTrustDomains: []string{"new.td"}}),
			want: []*security.Group{{Rules: []*security.Rules{{Matches: []*security.Match{
				{Principals: []*security.StringMatch{prefix("new.td/"), prefix("old.td/")}},
				{NotPrincipals: aliasMatches},
			}}}}},
		},
		{
			name:   "aliases in when",
			action: allow,
			bundle: aliases,
			rule:   when([]string{"new.td"}, []string{"old.td"}),
			want:   []*security.Group{group(&security.Match{Principals: aliasMatches, NotPrincipals: aliasMatches})},
		},
		{
			name:   "aliases in source.principal when",
			action: deny,
			bundle: aliases,
			rule: &v1beta1.Rule{When: []*v1beta1.Condition{{
				Key: "source.principal", Values: []string{"new.td/ns/b/sa/c"}, NotValues: []string{"new.td/ns/b/sa/d"},
			}}},
			want: []*security.Group{group(&security.Match{
				Principals:    []*security.StringMatch{exact("new.td/ns/b/sa/c"), exact("old.td/ns/b/sa/c")},
				NotPrincipals: []*security.StringMatch{exact("new.td/ns/b/sa/d"), exact("old.td/ns/b/sa/d")},
			})},
		},
		{
			name:   "principals and trustDomains keep principals in the trust domains",
			action: allow,
			rule: source(&v1beta1.Source{
				Principals:   []string{"td/ns/b/sa/c", "other/ns/b/sa/c", "td2/ns/b/sa/c"},
				TrustDomains: []string{"td", "td2*"},
			}),
			want: []*security.Group{group(&security.Match{Principals: []*security.StringMatch{exact("td/ns/b/sa/c"), exact("td2/ns/b/sa/c")}})},
		},
		{
			name:   "principals and trustDomains match aliases",
			action: allow,
			bundle: aliases,
			rule:   source(&v1beta1.Source{Principals: []string{"old.td/ns/b/sa/c", "x/ns/b/sa/c"}, TrustDomains: []string{"new.td"}}),
			want:   []*security.Group{group(&security.Match{Principals: []*security.StringMatch{exact("new.td/ns/b/sa/c"), exact("old.td/ns/b/sa/c")}})},
		},
		{
			name:   "principals and notPrincipals expand aliases",
			action: deny,
			bundle: aliases,
			rule:   source(&v1beta1.Source{Principals: []string{"new.td/ns/b/sa/c"}, NotPrincipals: []string{"new.td/ns/b/sa/d"}}),
			want: []*security.Group{group(&security.Match{
				Principals:    []*security.StringMatch{exact("new.td/ns/b/sa/c"), exact("old.td/ns/b/sa/c")},
				NotPrincipals: []*security.StringMatch{exact("new.td/ns/b/sa/d"), exact("old.td/ns/b/sa/d")},
			})},
		},
		{
			name:       "wildcard principals and trustDomains omits the rule",
			action:     allow,
			rule:       source(&v1beta1.Source{Principals: []string{"td/ns/b/sa/*"}, TrustDomains: []string{"td"}}),
			wantStatus: status("trustDomains", trustDomainAllowBoilerplate),
		},
		{
			name:       "allow principals and trustDomains omits the rule",
			action:     allow,
			rule:       source(&v1beta1.Source{Principals: []string{"a/ns/b/sa/c"}, TrustDomains: []string{"td"}}, &v1beta1.Source{Namespaces: []string{"a"}}),
			wantStatus: status("trustDomains", trustDomainAllowBoilerplate),
		},
		{
			name:       "deny principals and trustDomains keeps principals",
			action:     deny,
			rule:       source(&v1beta1.Source{Principals: []string{"a/ns/b/sa/c"}, TrustDomains: []string{"td"}}),
			want:       []*security.Group{group(&security.Match{Principals: []*security.StringMatch{exact("a/ns/b/sa/c")}})},
			wantStatus: status("trustDomains", trustDomainDenyBoilerplate),
		},
		{
			name:       "allow inexpressible trustDomains",
			action:     allow,
			rule:       source(&v1beta1.Source{TrustDomains: []string{"td", "*.example.com"}}),
			wantStatus: status("trustDomains", trustDomainAllowBoilerplate),
		},
		{
			name:       "deny inexpressible trustDomains requires identity and keeps other constraints",
			action:     deny,
			rule:       source(&v1beta1.Source{Namespaces: []string{"a"}, TrustDomains: []string{"td", "*.example.com"}}),
			want:       []*security.Group{group(&security.Match{Namespaces: []*security.StringMatch{exact("a")}, Principals: []*security.StringMatch{presence}})},
			wantStatus: status("trustDomains", trustDomainDenyBoilerplate),
		},
		{
			name:   "deny HTTP attributes and inexpressible trustDomains requires identity",
			action: deny,
			rule:   source(&v1beta1.Source{RequestPrincipals: []string{"r"}, TrustDomains: []string{"*.example.com"}}),
			want:   []*security.Group{group(&security.Match{Principals: []*security.StringMatch{presence}})},
			wantStatus: &model.StatusMessage{
				Reason: "UnsupportedValue",
				Message: fmt.Sprintf(httpRuleFmt, "requestPrincipals", httpDenyRuleBoilerplate) + " " +
					fmt.Sprintf(trustDomainFmt, "trustDomains", trustDomainDenyBoilerplate),
			},
		},
		{
			name:       "deny unconstrained source removes the source restriction",
			action:     deny,
			rule:       source(&v1beta1.Source{Namespaces: []string{"a"}}, &v1beta1.Source{NotTrustDomains: []string{"*.example.com"}}),
			want:       []*security.Group{{}},
			wantStatus: status("notTrustDomains", trustDomainDenyBoilerplate, trustDomainDenyAllBoilerplate),
		},
		{
			name:   "deny unconstrained source keeps other clauses",
			action: deny,
			rule: &v1beta1.Rule{
				From: []*v1beta1.Rule_From{{Source: &v1beta1.Source{NotTrustDomains: []string{"*.example.com"}}}},
				To:   []*v1beta1.Rule_To{{Operation: &v1beta1.Operation{Ports: []string{"80"}}}},
			},
			want:       []*security.Group{group(&security.Match{DestinationPorts: []uint32{80}})},
			wantStatus: status("notTrustDomains", trustDomainDenyBoilerplate),
		},
		{
			name:       "deny mixed when values requires identity",
			action:     deny,
			rule:       when([]string{"td", "*.example.com"}, nil),
			want:       []*security.Group{group(&security.Match{Principals: []*security.StringMatch{presence}})},
			wantStatus: status("source.trustDomain", trustDomainDenyBoilerplate),
		},
		{
			name:       "deny inexpressible when values keeps expressible notValues",
			action:     deny,
			rule:       when([]string{"*.example.com"}, []string{"a*b", "td"}),
			want:       []*security.Group{group(&security.Match{Principals: []*security.StringMatch{presence}, NotPrincipals: []*security.StringMatch{prefix("td/")}})},
			wantStatus: status("source.trustDomain", trustDomainDenyBoilerplate),
		},
		{
			name:       "allow slash-bearing trailing wildcard in when values is unsupported",
			action:     allow,
			rule:       when([]string{"cluster.local/ns/foo/sa/admin*"}, nil),
			wantStatus: status("source.trustDomain", trustDomainAllowBoilerplate),
		},
		{
			name:       "deny slash-bearing trailing wildcard in when notValues matches all",
			action:     deny,
			rule:       when(nil, []string{"cluster.local/ns/foo/sa/admin*"}),
			want:       []*security.Group{{}},
			wantStatus: status("source.trustDomain", trustDomainDenyBoilerplate, trustDomainDenyAllBoilerplate),
		},
		{
			name:       "deny only inexpressible when notValues matches all",
			action:     deny,
			rule:       when(nil, []string{"*.example.com"}),
			want:       []*security.Group{{}},
			wantStatus: status("source.trustDomain", trustDomainDenyBoilerplate, trustDomainDenyAllBoilerplate),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tdBundle := bundle
			if len(tc.bundle.TrustDomains) > 0 {
				tdBundle = tc.bundle
			}
			got, gotStatus := convertAuthorizationPolicy(rootns, tdBundle, &securityclient.AuthorizationPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"},
				Spec:       v1beta1.AuthorizationPolicy{Action: tc.action, Rules: []*v1beta1.Rule{tc.rule}},
			})
			wantAction := security.Action_ALLOW
			if tc.action == deny {
				wantAction = security.Action_DENY
			}
			assert.Equal(t, got, &security.Authorization{
				Name:      "p",
				Namespace: "ns",
				Scope:     security.Scope_NAMESPACE,
				Action:    wantAction,
				Groups:    tc.want,
			})
			assert.Equal(t, gotStatus, tc.wantStatus)
		})
	}
}

// Source principals match across the trust domain, its aliases and "cluster.local", as they do for sidecars and
// waypoints, so a policy written for one keeps matching peers ztunnel accepts from the others.
func TestConvertAuthorizationPolicyTrustDomainAliases(t *testing.T) {
	tdBundle := trustdomain.NewBundle("new.local", []string{"old.local"})
	pol := &securityclient.AuthorizationPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"},
		Spec: v1beta1.AuthorizationPolicy{
			Action: v1beta1.AuthorizationPolicy_ALLOW,
			Rules: []*v1beta1.Rule{{
				From: []*v1beta1.Rule_From{{Source: &v1beta1.Source{
					Principals: []string{
						"cluster.local/ns/a/sa/a", // pointer to the local trust domain and its aliases
						"old.local/ns/b/sa/b",     // an alias
						"unrelated.local/ns/c/sa/c",
						"*/ns/d/sa/d",
						"*",
					},
					NotPrincipals: []string{"new.local/ns/e/sa/e"},
				}}},
				When: []*v1beta1.Condition{{
					Key:       "source.principal",
					Values:    []string{"new.local/ns/f/sa/f"},
					NotValues: []string{"old.local/ns/g/sa/g"},
				}},
			}},
		},
	}
	out, status := convertAuthorizationPolicy("istio-system", tdBundle, pol)
	assert.Equal(t, status, nil)

	var principals, notPrincipals []string
	for _, g := range out.GetGroups() {
		for _, r := range g.GetRules() {
			for _, m := range r.GetMatches() {
				for _, p := range m.GetPrincipals() {
					principals = append(principals, matchString(p))
				}
				for _, p := range m.GetNotPrincipals() {
					notPrincipals = append(notPrincipals, matchString(p))
				}
			}
		}
	}
	assert.Equal(t, principals, []string{
		"new.local/ns/a/sa/a", "old.local/ns/a/sa/a",
		"new.local/ns/b/sa/b", "old.local/ns/b/sa/b",
		"unrelated.local/ns/c/sa/c",
		"suffix:/ns/d/sa/d",
		"presence",
		"new.local/ns/f/sa/f", "old.local/ns/f/sa/f",
	})
	assert.Equal(t, notPrincipals, []string{
		"new.local/ns/e/sa/e", "old.local/ns/e/sa/e",
		"new.local/ns/g/sa/g", "old.local/ns/g/sa/g",
	})
}

func matchString(m *security.StringMatch) string {
	switch v := m.GetMatchType().(type) {
	case *security.StringMatch_Exact:
		return v.Exact
	case *security.StringMatch_Prefix:
		return "prefix:" + v.Prefix
	case *security.StringMatch_Suffix:
		return "suffix:" + v.Suffix
	case *security.StringMatch_Presence:
		return "presence"
	}
	return fmt.Sprintf("unknown %v", m)
}
