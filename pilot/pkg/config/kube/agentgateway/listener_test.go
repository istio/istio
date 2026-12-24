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
