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
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"istio.io/istio/pilot/pkg/config/kube/gatewaycommon"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/test/util/assert"
)

func TestBuildHostnameMatch(t *testing.T) {
	namespaces := krt.NewStaticCollection(nil, []*corev1.Namespace{
		{ObjectMeta: metav1.ObjectMeta{Name: "default"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "allowed", Labels: map[string]string{"shared-gateway-access": "true"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "attacker"}},
	})
	cases := []struct {
		name     string
		listener gatewayv1.Listener
		want     []string
	}{
		{
			name:     "unset defaults to same namespace",
			listener: gatewayv1.Listener{Hostname: ptr.Of(gatewayv1.Hostname("example.com"))},
			want:     []string{"default/example.com"},
		},
		{
			name: "from all",
			listener: gatewayv1.Listener{
				Hostname: ptr.Of(gatewayv1.Hostname("example.com")),
				AllowedRoutes: &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{
					From: ptr.Of(gatewayv1.NamespacesFromAll),
				}},
			},
			want: []string{"*/example.com"},
		},
		{
			name: "from selector",
			listener: gatewayv1.Listener{
				Hostname: ptr.Of(gatewayv1.Hostname("example.com")),
				AllowedRoutes: &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{
					From: ptr.Of(gatewayv1.NamespacesFromSelector),
					Selector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"shared-gateway-access": "true"},
					},
				}},
			},
			want: []string{"allowed/example.com"},
		},
		{
			name: "from selector with an empty selector matches every namespace",
			listener: gatewayv1.Listener{
				Hostname: ptr.Of(gatewayv1.Hostname("example.com")),
				AllowedRoutes: &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{
					From:     ptr.Of(gatewayv1.NamespacesFromSelector),
					Selector: &metav1.LabelSelector{},
				}},
			},
			want: []string{"allowed/example.com", "attacker/example.com", "default/example.com"},
		},
		{
			name: "from selector with no selector matches no namespace",
			listener: gatewayv1.Listener{
				Hostname: ptr.Of(gatewayv1.Hostname("example.com")),
				AllowedRoutes: &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{
					From: ptr.Of(gatewayv1.NamespacesFromSelector),
				}},
			},
			want: []string{"~/example.com"},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got := buildHostnameMatch(krt.TestingDummyContext{}, "default", namespaces, tt.listener)
			assert.Equal(t, got, tt.want)
		})
	}
}

func TestBuildListenerMissingNamespaceSelector(t *testing.T) {
	namespaces := krt.NewStaticCollection(nil, []*corev1.Namespace{
		{ObjectMeta: metav1.ObjectMeta{Name: "default"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "allowed", Labels: map[string]string{"shared-gateway-access": "true"}}},
	})
	secrets := krt.NewStaticCollection[*corev1.Secret](nil, nil)
	configMaps := krt.NewStaticCollection[*corev1.ConfigMap](nil, nil)
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gateway", Namespace: "default", Generation: 2}}

	cases := []struct {
		name     string
		listener gatewayv1.Listener
		want     metav1.Condition
	}{
		{
			name: "no selector is invalid",
			listener: gatewayv1.Listener{
				Name:     "http",
				Port:     80,
				Protocol: gatewayv1.HTTPProtocolType,
				AllowedRoutes: &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{
					From: ptr.Of(gatewayv1.NamespacesFromSelector),
				}},
			},
			want: metav1.Condition{
				Status:  metav1.ConditionFalse,
				Reason:  string(gatewayv1.ListenerReasonInvalid),
				Message: gatewaycommon.MissingNamespaceSelectorMessage,
			},
		},
		{
			name: "selector is programmed",
			listener: gatewayv1.Listener{
				Name:     "http",
				Port:     80,
				Protocol: gatewayv1.HTTPProtocolType,
				AllowedRoutes: &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{
					From: ptr.Of(gatewayv1.NamespacesFromSelector),
					Selector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"shared-gateway-access": "true"},
					},
				}},
			},
			want: metav1.Condition{
				Status:  metav1.ConditionTrue,
				Reason:  string(gatewayv1.ListenerReasonProgrammed),
				Message: "No errors found",
			},
		},
		{
			// A bad TLS config is the more specific error, so it keeps the Programmed condition.
			name: "bad tls wins over no selector",
			listener: gatewayv1.Listener{
				Name:     "https",
				Port:     443,
				Protocol: gatewayv1.HTTPSProtocolType,
				TLS:      &gatewayv1.ListenerTLSConfig{Mode: ptr.Of(gatewayv1.TLSModeTerminate)},
				AllowedRoutes: &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{
					From: ptr.Of(gatewayv1.NamespacesFromSelector),
				}},
			},
			want: metav1.Condition{
				Status:  metav1.ConditionFalse,
				Reason:  string(gatewayv1.GatewayReasonInvalid),
				Message: "Bad TLS configuration",
			},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			server, _, status, _ := buildListener(
				krt.TestingDummyContext{},
				secrets,
				configMaps,
				gatewaycommon.ReferenceGrants{},
				namespaces,
				gw,
				nil,
				gatewayv1.GatewaySpec{},
				tt.listener,
				0,
				constants.ManagedAgentgatewayController,
				nil,
			)
			assert.Equal(t, len(status), 1)
			got := findCondition(t, status[0].Conditions, string(gatewayv1.ListenerConditionProgrammed))
			assert.Equal(t, got.Status, tt.want.Status)
			assert.Equal(t, got.Reason, tt.want.Reason)
			assert.Equal(t, got.Message, tt.want.Message)
			assert.Equal(t, got.ObservedGeneration, gw.Generation)
			// The server is still generated either way, so the Gateway is provisioned and status works.
			assert.Equal(t, server != nil, true)
		})
	}
}

func findCondition(t *testing.T, conditions []metav1.Condition, name string) metav1.Condition {
	t.Helper()
	for _, c := range conditions {
		if c.Type == name {
			return c
		}
	}
	t.Fatalf("condition %q not found in %v", name, conditions)
	return metav1.Condition{}
}
