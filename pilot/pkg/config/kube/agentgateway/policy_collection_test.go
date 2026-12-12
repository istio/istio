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
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/kube/krt/krttest"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
)

func TestBackendTLSPolicyRejectsMissingOrEmptyCACertificate(t *testing.T) {
	const (
		namespace   = "default"
		policyName  = "backend-tls"
		backendName = "backend"
		gatewayName = "gateway"
		generation  = int64(7)
	)
	testCases := []struct {
		name string
		data map[string]string
	}{
		{
			name: "missing ca.crt",
			data: map[string]string{},
		},
		{
			name: "empty ca.crt",
			data: map[string]string{"ca.crt": ""},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			opts := krttest.Options(t)
			policy := &gatewayv1.BackendTLSPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:       policyName,
					Namespace:  namespace,
					Generation: generation,
				},
				Spec: gatewayv1.BackendTLSPolicySpec{
					TargetRefs: []gatewayv1.LocalPolicyTargetReferenceWithSectionName{{
						LocalPolicyTargetReference: gatewayv1.LocalPolicyTargetReference{
							Group: "",
							Kind:  "Service",
							Name:  backendName,
						},
						SectionName: ptr.Of(gatewayv1.SectionName("https")),
					}},
					Validation: gatewayv1.BackendTLSPolicyValidation{
						CACertificateRefs: []gatewayv1.LocalObjectReference{{
							Group: "",
							Kind:  "ConfigMap",
							Name:  "backend-ca",
						}},
						Hostname: "backend.example.com",
					},
				},
			}
			ancestor := &AncestorBackend{
				Gateway: types.NamespacedName{Namespace: namespace, Name: gatewayName},
				Backend: types.NamespacedName{Namespace: namespace, Name: backendName},
				Source: TypedResource{
					Kind: gvk.HTTPRoute,
					Name: types.NamespacedName{Namespace: namespace, Name: "route"},
				},
			}

			statuses, _ := BackendTLSPolicyCollection(BackendTLSPolicyInputs{
				BackendTLSPolicies: krt.NewStaticCollection(nil, []*gatewayv1.BackendTLSPolicy{policy}, opts.WithName("Policies")...),
				ConfigMaps: krt.NewStaticCollection(nil, []*corev1.ConfigMap{{
					ObjectMeta: metav1.ObjectMeta{Name: "backend-ca", Namespace: namespace},
					Data:       tc.data,
				}}, opts.WithName("ConfigMaps")...),
				Secrets: krt.NewStaticCollection[*corev1.Secret](nil, nil, opts.WithName("Secrets")...),
				Services: krt.NewStaticCollection(nil, []*corev1.Service{{
					ObjectMeta: metav1.ObjectMeta{Name: backendName, Namespace: namespace},
					Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{
						Name: "https",
						Port: 443,
					}}},
				}}, opts.WithName("Services")...),
				Gateways:         krt.NewStaticCollection[*gatewayv1.Gateway](nil, nil, opts.WithName("Gateways")...),
				AncestorBackends: krt.NewStaticCollection(nil, []*AncestorBackend{ancestor}, opts.WithName("Ancestors")...),
				ControllerName:   "istio.io/agentgateway-controller",
				DomainSuffix:     "cluster.local",
			}, opts)
			statuses.WaitUntilSynced(test.NewStop(t))

			got := statuses.GetKey(namespace + "/" + policyName)
			if got == nil {
				t.Fatal("expected BackendTLSPolicy status")
			}
			if len(got.Status.Ancestors) != 1 {
				t.Fatalf("got %d ancestors, want 1", len(got.Status.Ancestors))
			}
			conditions := got.Status.Ancestors[0].Conditions
			assertPolicyCondition(t, conditions, string(gatewayv1.PolicyConditionAccepted), metav1.ConditionFalse,
				string(gatewayv1.BackendTLSPolicyReasonNoValidCACertificate), generation)
			assertPolicyCondition(t, conditions, string(gatewayv1.BackendTLSPolicyConditionResolvedRefs), metav1.ConditionFalse,
				string(gatewayv1.BackendTLSPolicyReasonInvalidCACertificateRef), generation)
		})
	}
}

func TestBackendTLSPolicyServiceSectionName(t *testing.T) {
	const namespace = "default"
	svcHost := "backend.default.svc.cluster.local"
	targetRef := func(sectionName string) gatewayv1.LocalPolicyTargetReferenceWithSectionName {
		ref := gatewayv1.LocalPolicyTargetReferenceWithSectionName{
			LocalPolicyTargetReference: gatewayv1.LocalPolicyTargetReference{Kind: "Service", Name: "backend"},
		}
		if sectionName != "" {
			ref.SectionName = ptr.Of(gatewayv1.SectionName(sectionName))
		}
		return ref
	}
	testCases := []struct {
		name       string
		targetRefs []gatewayv1.LocalPolicyTargetReferenceWithSectionName
		// policy key -> target port (nil for all ports); empty means the policy must not attach
		want map[string]*uint32
	}{
		{
			name:       "no sectionName targets all ports",
			targetRefs: []gatewayv1.LocalPolicyTargetReferenceWithSectionName{targetRef("")},
			want:       map[string]*uint32{"default/btls:backend-tls:default/" + svcHost: nil},
		},
		{
			name:       "port name resolves to its number",
			targetRefs: []gatewayv1.LocalPolicyTargetReferenceWithSectionName{targetRef("https")},
			want:       map[string]*uint32{"default/btls:backend-tls:default/" + svcHost + ":443": ptr.Of(uint32(443))},
		},
		{
			name: "distinct ports of one Service get distinct keys",
			targetRefs: []gatewayv1.LocalPolicyTargetReferenceWithSectionName{
				targetRef("https"), targetRef("admin"),
			},
			want: map[string]*uint32{
				"default/btls:backend-tls:default/" + svcHost + ":443":  ptr.Of(uint32(443)),
				"default/btls:backend-tls:default/" + svcHost + ":8443": ptr.Of(uint32(8443)),
			},
		},
		{
			name:       "unknown port name does not attach",
			targetRefs: []gatewayv1.LocalPolicyTargetReferenceWithSectionName{targetRef("missing")},
		},
		{
			// sectionName is a port name; Kubernetes port names cannot be all digits.
			name:       "port number does not attach",
			targetRefs: []gatewayv1.LocalPolicyTargetReferenceWithSectionName{targetRef("443")},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			opts := krttest.Options(t)
			policy := &gatewayv1.BackendTLSPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "btls", Namespace: namespace, Generation: 1},
				Spec: gatewayv1.BackendTLSPolicySpec{
					TargetRefs: tc.targetRefs,
					Validation: gatewayv1.BackendTLSPolicyValidation{
						WellKnownCACertificates: ptr.Of(gatewayv1.WellKnownCACertificatesSystem),
						Hostname:                "backend.example.com",
					},
				},
			}
			ancestor := &AncestorBackend{
				Gateway: types.NamespacedName{Namespace: namespace, Name: "gateway"},
				Backend: types.NamespacedName{Namespace: namespace, Name: "backend"},
				Source:  TypedResource{Kind: gvk.HTTPRoute, Name: types.NamespacedName{Namespace: namespace, Name: "route"}},
			}
			statuses, resources := BackendTLSPolicyCollection(BackendTLSPolicyInputs{
				BackendTLSPolicies: krt.NewStaticCollection(nil, []*gatewayv1.BackendTLSPolicy{policy}, opts.WithName("Policies")...),
				ConfigMaps:         krt.NewStaticCollection[*corev1.ConfigMap](nil, nil, opts.WithName("ConfigMaps")...),
				Secrets:            krt.NewStaticCollection[*corev1.Secret](nil, nil, opts.WithName("Secrets")...),
				Services: krt.NewStaticCollection(nil, []*corev1.Service{{
					ObjectMeta: metav1.ObjectMeta{Name: "backend", Namespace: namespace},
					Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{
						{Name: "https", Port: 443},
						{Name: "admin", Port: 8443},
					}},
				}}, opts.WithName("Services")...),
				Gateways:         krt.NewStaticCollection[*gatewayv1.Gateway](nil, nil, opts.WithName("Gateways")...),
				AncestorBackends: krt.NewStaticCollection(nil, []*AncestorBackend{ancestor}, opts.WithName("Ancestors")...),
				ControllerName:   "istio.io/agentgateway-controller",
				DomainSuffix:     "cluster.local",
			}, opts)
			stop := test.NewStop(t)
			statuses.WaitUntilSynced(stop)
			resources.WaitUntilSynced(stop)

			got := map[string]*uint32{}
			for _, r := range resources.List() {
				p := r.Resource.GetPolicy()
				got[p.GetKey()] = p.GetTarget().GetService().Port
			}
			if len(tc.want) == 0 {
				assert.Equal(t, len(got), 0)
			} else {
				assert.Equal(t, got, tc.want)
			}

			st := statuses.GetKey(namespace + "/btls")
			if st == nil || len(st.Status.Ancestors) != 1 {
				t.Fatalf("expected one ancestor status, got %v", st)
			}
			if len(tc.want) == 0 {
				assertPolicyCondition(t, st.Status.Ancestors[0].Conditions, string(gatewayv1.PolicyConditionAccepted),
					metav1.ConditionFalse, string(gatewayv1.PolicyReasonTargetNotFound), 1)
			} else {
				assertPolicyCondition(t, st.Status.Ancestors[0].Conditions, string(gatewayv1.PolicyConditionAccepted),
					metav1.ConditionTrue, string(gatewayv1.PolicyReasonAccepted), 1)
			}
		})
	}
}

func assertPolicyCondition(
	t *testing.T,
	conditions []metav1.Condition,
	conditionType string,
	status metav1.ConditionStatus,
	reason string,
	generation int64,
) {
	t.Helper()
	for _, condition := range conditions {
		if condition.Type != conditionType {
			continue
		}
		if condition.Status != status || condition.Reason != reason || condition.ObservedGeneration != generation {
			t.Fatalf("condition %q = %#v, want status=%q reason=%q observedGeneration=%d",
				conditionType, condition, status, reason, generation)
		}
		return
	}
	t.Fatalf("condition %q not found in %#v", conditionType, conditions)
}

func TestBackendTLSPolicyConditionTransitionTime(t *testing.T) {
	controller := gatewayv1.GatewayController("istio.io/agentgateway-controller")
	ref := gatewayv1.ParentReference{Name: "gateway"}
	originalTime := metav1.NewTime(time.Unix(100, 0))
	accepted := map[string]*Condition{"Accepted": {reason: "Accepted", message: "Configuration is valid"}}
	current := gatewayv1.PolicyAncestorStatus{
		AncestorRef: ref, ControllerName: controller,
		Conditions: []metav1.Condition{{
			Type: "Accepted", Status: metav1.ConditionTrue,
			Reason: "Accepted", Message: "Configuration is valid", ObservedGeneration: 1, LastTransitionTime: originalTime,
		}},
	}
	// Another controller can report the same ancestor; it must not supply our transition time.
	foreign := *current.DeepCopy()
	foreign.ControllerName = "example.com/other"
	foreign.Conditions[0].LastTransitionTime = metav1.NewTime(time.Unix(50, 0))
	status := &gatewayv1.PolicyStatus{Ancestors: []gatewayv1.PolicyAncestorStatus{foreign, current}}
	before := status.DeepCopy()
	assert.Equal(t, btlsSetAncestorStatus(ref, status, 1, accepted, controller), current)
	updated := btlsSetAncestorStatus(ref, status, 2, accepted, controller)
	assert.Equal(t, updated.Conditions[0].ObservedGeneration, int64(2))
	assert.Equal(t, updated.Conditions[0].LastTransitionTime, originalTime)
	rejected := btlsSetAncestorStatus(ref, status, 2, map[string]*Condition{
		"Accepted": {error: &ConfigError{Reason: "Invalid", Message: "Invalid policy"}},
	}, controller)
	assert.Equal(t, rejected.Conditions[0].Status, metav1.ConditionFalse)
	assert.Equal(t, rejected.Conditions[0].Reason, "Invalid")
	if !rejected.Conditions[0].LastTransitionTime.After(originalTime.Time) {
		t.Fatal("a condition status transition must update its timestamp")
	}
	assert.Equal(t, status, before)
}
