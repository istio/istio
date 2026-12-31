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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	k8s "sigs.k8s.io/gateway-api/apis/v1"

	networking "istio.io/api/networking/v1alpha3"
	networkingclient "istio.io/client-go/pkg/apis/networking/v1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	core "istio.io/istio/pilot/pkg/networking/core"
	"istio.io/istio/pilot/pkg/serviceregistry/kube/controller"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/kclient/clienttest"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
)

func TestBackendPolicyEqualsIncludesTargetAndHost(t *testing.T) {
	source := TypedNamespacedName{
		NamespacedName: types.NamespacedName{Namespace: "ns", Name: "policy"},
		Kind:           kind.BackendTLSPolicy,
	}
	target := TypedNamespacedName{
		NamespacedName: types.NamespacedName{Namespace: "ns", Name: "se-v1"},
		Kind:           kind.ServiceEntry,
	}
	base := BackendPolicy{
		Source:       source,
		TargetIndex:  0,
		Target:       target,
		Host:         "api.example.com",
		SectionName:  ptr.Of("https"),
		TLS:          &networking.ClientTLSSettings{Mode: networking.ClientTLSSettings_SIMPLE, Sni: "api.example.com"},
		CreationTime: time.Unix(1, 0),
	}
	same := base
	if !base.Equals(same) {
		t.Fatal("a BackendPolicy must equal itself")
	}

	targetChanged := base
	targetChanged.Target = TypedNamespacedName{
		NamespacedName: types.NamespacedName{Namespace: "ns", Name: "se-v2"},
		Kind:           kind.ServiceEntry,
	}
	assert.Equal(t, base.Equals(targetChanged), false, "changing targetRef to another ServiceEntry must be a change")

	hostChanged := base
	hostChanged.Host = "other.example.com"
	assert.Equal(t, base.Equals(hostChanged), false)

	creationChanged := base
	creationChanged.CreationTime = time.Unix(2, 0)
	assert.Equal(t, base.Equals(creationChanged), false)
}

func TestBackendTLSPolicyTargetRefUpdateUpdatesDestinationRulePort(t *testing.T) {
	test.SetForTest(t, &model.NetworkGatewayTestDNSServers, []string{"127.0.0.1:53"})
	const (
		namespace = "review-tls-target"
		host      = "api.example.com"
	)
	serviceEntry := func(name string, port uint32) *networkingclient.ServiceEntry {
		return &networkingclient.ServiceEntry{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: networking.ServiceEntry{
				Hosts: []string{host},
				Ports: []*networking.ServicePort{{
					Name:     "https",
					Number:   port,
					Protocol: "HTTPS",
				}},
				Resolution: networking.ServiceEntry_DNS,
			},
		}
	}
	policy := &k8s.BackendTLSPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "api-tls", Namespace: namespace},
		Spec: k8s.BackendTLSPolicySpec{
			TargetRefs: []k8s.LocalPolicyTargetReferenceWithSectionName{{
				LocalPolicyTargetReference: k8s.LocalPolicyTargetReference{
					Group: "networking.istio.io",
					Kind:  "ServiceEntry",
					Name:  "se-v1",
				},
				SectionName: ptr.Of(k8s.SectionName("https")),
			}},
			Validation: k8s.BackendTLSPolicyValidation{
				WellKnownCACertificates: ptr.Of(k8s.WellKnownCACertificatesSystem),
				Hostname:                host,
			},
		},
	}

	kc := kube.NewFakeClient(serviceEntry("se-v1", 8443), serviceEntry("se-v2", 9443), policy)
	setupClientCRDs(t, kc)
	stop := test.NewStop(t)
	ctrl := NewController(kc, AlwaysReady, controller.Options{DomainSuffix: "domain.suffix", KrtDebugger: krt.GlobalDebugHandler}, nil)
	go ctrl.Run(stop)
	kc.RunAndWait(stop)
	ctrl.Reconcile(core.NewConfigGenTest(t, core.TestOptions{}).PushContext())
	kube.WaitForCacheSync("test", stop, ctrl.HasSynced)

	destinationRulePorts := func() []uint32 {
		var ports []uint32
		for _, dr := range ctrl.List(gvk.DestinationRule, namespace) {
			spec, ok := dr.Spec.(*networking.DestinationRule)
			if !ok || spec.TrafficPolicy == nil {
				continue
			}
			for _, port := range spec.TrafficPolicy.PortLevelSettings {
				if port.Port != nil {
					ports = append(ports, port.Port.Number)
				}
			}
		}
		slices.Sort(ports)
		return ports
	}

	assert.EventuallyEqual(t, destinationRulePorts, []uint32{8443})

	updated := policy.DeepCopy()
	updated.Spec.TargetRefs[0].Name = "se-v2"
	clienttest.NewWriter[*k8s.BackendTLSPolicy](t, kc).Update(updated)

	assert.EventuallyEqual(t, destinationRulePorts, []uint32{9443})
}

func TestBackendTLSSubjectAltNames(t *testing.T) {
	test.SetForTest(t, &features.EnableGatewayAPITLSHostnameValidation, true)
	cases := []struct {
		name       string
		validation k8s.BackendTLSPolicyValidation
		want       []string
	}{
		{
			name:       "hostname authenticates the backend",
			validation: k8s.BackendTLSPolicyValidation{Hostname: "auth.example.com"},
			want:       []string{"auth.example.com"},
		},
		{
			name: "explicit names replace the hostname",
			validation: k8s.BackendTLSPolicyValidation{
				Hostname: "auth.example.com",
				SubjectAltNames: []k8s.SubjectAltName{
					{Type: k8s.HostnameSubjectAltNameType, Hostname: "other.example.com"},
					{Type: k8s.URISubjectAltNameType, URI: "spiffe://example.com/backend"},
				},
			},
			want: []string{"other.example.com", "spiffe://example.com/backend"},
		},
		{
			// XBackend may omit the hostname.
			name:       "no hostname",
			validation: k8s.BackendTLSPolicyValidation{},
			want:       nil,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, backendTLSSubjectAltNames(tt.validation), tt.want)
		})
	}
}

func TestBackendTLSSubjectAltNamesHostnameValidationDisabled(t *testing.T) {
	test.SetForTest(t, &features.EnableGatewayAPITLSHostnameValidation, false)
	validation := k8s.BackendTLSPolicyValidation{Hostname: "auth.example.com"}
	assert.Equal(t, backendTLSSubjectAltNames(validation), []string(nil))

	validation.SubjectAltNames = []k8s.SubjectAltName{
		{Type: k8s.HostnameSubjectAltNameType, Hostname: "other.example.com"},
		{Type: k8s.URISubjectAltNameType, URI: "spiffe://example.com/backend"},
	}
	assert.Equal(t, backendTLSSubjectAltNames(validation), []string{"other.example.com", "spiffe://example.com/backend"})
	assert.Equal(t, backendTLSSubjectAltNames(k8s.BackendTLSPolicyValidation{}), []string(nil))
}
