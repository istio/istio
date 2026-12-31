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

package core

import (
	"strings"
	"testing"

	rbacpb "github.com/envoyproxy/go-control-plane/envoy/config/rbac/v3"
	rbachttp "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/rbac/v3"
	hcm "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"

	extensions "istio.io/api/extensions/v1alpha1"
	security "istio.io/api/security/v1beta1"
	selectorpb "istio.io/api/type/v1beta1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	authzbuilder "istio.io/istio/pilot/pkg/security/authz/builder"
	xdsfilters "istio.io/istio/pilot/pkg/xds/filters"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/wellknown"
)

func TestWaypointHTTPRouteAuthorizationFilterOrder(t *testing.T) {
	const (
		authn       = model.TrafficExtensionResourceNamePrefix + "foo.lua-authn"
		authz       = model.TrafficExtensionResourceNamePrefix + "foo.lua-authz"
		stats       = model.TrafficExtensionResourceNamePrefix + "foo.lua-stats"
		unspecified = model.TrafficExtensionResourceNamePrefix + "foo.lua-unspecified"
		allow       = authzbuilder.RBACFilterNameAllow
		deny        = authzbuilder.RBACFilterNameRouteDeny
		baseline    = wellknown.HTTPRoleBasedAccessControl
	)
	for _, tc := range []struct {
		name      string
		enabled   bool
		baseline  bool
		directPod bool
		want      []string
	}{
		{
			name: "empty anchors follow all extension phases", enabled: true,
			want: []string{authn, authz, stats, unspecified, deny, allow},
		},
		{
			name: "baseline deny stays early, overridable allow moves late", enabled: true, baseline: true,
			want: []string{authn, authz, baseline, stats, unspecified, allow, deny},
		},
		{
			name: "disabled preserves baseline names and ordering", baseline: true,
			want: []string{authn, authz, baseline, baseline, stats, unspecified},
		},
		{
			name: "direct pod retains empty anchors without service extensions", enabled: true, directPod: true,
			want: []string{deny, allow},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			test.SetForTest(t, &features.EnableGatewayAPIHTTPRouteAuth, tc.enabled)
			var configs []config.Config
			if tc.baseline {
				configs = append(configs,
					waypointAuthzPolicy("service-allow", gvk.Service, "service-a", security.AuthorizationPolicy_ALLOW),
					waypointAuthzPolicy("service-deny", gvk.Service, "service-a", security.AuthorizationPolicy_DENY))
			}
			for _, phase := range []extensions.TrafficExtension_ExecutionPhase{
				extensions.TrafficExtension_AUTHN, extensions.TrafficExtension_AUTHZ,
				extensions.TrafficExtension_STATS, extensions.TrafficExtension_UNSPECIFIED,
			} {
				configs = append(configs, config.Config{
					Meta: config.Meta{Name: "lua-" + strings.ToLower(phase.String()), Namespace: "foo", GroupVersionKind: gvk.TrafficExtension},
					Spec: &extensions.TrafficExtension{
						TargetRefs: []*selectorpb.PolicyTargetReference{{Group: gvk.Service.Group, Kind: gvk.Service.Kind, Name: "service-a"}},
						Phase:      phase,
						FilterConfig: &extensions.TrafficExtension_Lua{Lua: &extensions.LuaConfig{
							InlineCode: "function envoy_on_request(h) h:clearRouteCache() end",
						}},
					},
				})
			}
			lb, svc, cc := newWaypointAuthzTest(t, configs...)
			if tc.directPod {
				svc = nil
			}
			filters := lb.buildWaypointInboundHTTPFilters(svc, cc)
			http := &hcm.HttpConnectionManager{}
			assert.NoError(t, filters[0].GetTypedConfig().UnmarshalTo(http))
			assert.Equal(t, http.HttpFilters[len(http.HttpFilters)-1].Name, wellknown.Router)
			var ordering []string
			for _, filter := range http.HttpFilters {
				switch filter.Name {
				case authn, authz, stats, unspecified, allow, deny, baseline:
					ordering = append(ordering, filter.Name)
				}
				switch filter.Name {
				case baseline:
					rbac := &rbachttp.RBAC{}
					assert.NoError(t, filter.GetTypedConfig().UnmarshalTo(rbac))
					assert.Equal(t, len(rbac.GetRules().GetPolicies()), 1)
					if tc.enabled {
						assert.Equal(t, rbac.GetRules().GetAction(), rbacpb.RBAC_DENY)
						assert.Equal(t, rbac.GetRules().GetPolicies()["ns[foo]-policy[service-deny]-rule[0]"] != nil, true)
					}
				case deny, allow:
					rbac := &rbachttp.RBAC{}
					assert.NoError(t, filter.GetTypedConfig().UnmarshalTo(rbac))
					if filter.Name == deny || !tc.baseline {
						assert.Equal(t, rbac.GetRules() == nil, true, "empty anchors must not enforce baseline rules")
					} else {
						assert.Equal(t, rbac.GetRules().GetPolicies()["ns[foo]-policy[service-allow]-rule[0]"] != nil, true)
					}
				}
			}
			assert.Equal(t, ordering, tc.want)
		})
	}
}

func TestXFCCIncludeClientIdentityEnabled(t *testing.T) {
	cases := []struct {
		name     string
		node     *model.Proxy
		expected bool
	}{
		{
			name:     "nil proxy",
			node:     nil,
			expected: false,
		},
		{
			name:     "no metadata",
			node:     &model.Proxy{},
			expected: false,
		},
		{
			name: "no annotations",
			node: &model.Proxy{
				Metadata: &model.NodeMetadata{},
			},
			expected: false,
		},
		{
			name: "annotation unset",
			node: &model.Proxy{
				Metadata: &model.NodeMetadata{
					Annotations: map[string]string{"other": "value"},
				},
			},
			expected: false,
		},
		{
			name: "annotation false",
			node: &model.Proxy{
				Metadata: &model.NodeMetadata{
					Annotations: map[string]string{xfccClientIdentityAnnotation: "false"},
				},
			},
			expected: false,
		},
		{
			name: "annotation true",
			node: &model.Proxy{
				Metadata: &model.NodeMetadata{
					Annotations: map[string]string{xfccClientIdentityAnnotation: "true"},
				},
			},
			expected: true,
		},
		{
			name: "annotation TRUE (case-insensitive)",
			node: &model.Proxy{
				Metadata: &model.NodeMetadata{
					Annotations: map[string]string{xfccClientIdentityAnnotation: "TRUE"},
				},
			},
			expected: true,
		},
		{
			name: "annotation 1 is not accepted as true",
			node: &model.Proxy{
				Metadata: &model.NodeMetadata{
					Annotations: map[string]string{xfccClientIdentityAnnotation: "1"},
				},
			},
			expected: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := xfccIncludeClientIdentityEnabled(tc.node); got != tc.expected {
				t.Fatalf("xfccIncludeClientIdentityEnabled(%v) = %v, want %v", tc.node, got, tc.expected)
			}
		})
	}
}

func TestWaypointXFCCClientIdentityFilterConfig(t *testing.T) {
	f := xdsfilters.WaypointXFCCClientIdentityFilter
	if f == nil {
		t.Fatal("WaypointXFCCClientIdentityFilter is nil")
	}
	if f.Name != "istio.waypoint.xfcc_client_identity" {
		t.Fatalf("unexpected filter name: %q", f.Name)
	}
	if f.GetTypedConfig() == nil {
		t.Fatal("filter missing typed config")
	}
}

func TestBuildCommonConnectTLSContextSignatureAlgorithms(t *testing.T) {
	cases := []struct {
		name    string
		version *model.IstioVersion
		mldsa   bool
	}{
		{name: "1.31.2 proxy", version: &model.IstioVersion{Major: 1, Minor: 31, Patch: 2}, mldsa: true},
		{name: "1.31.1 proxy", version: &model.IstioVersion{Major: 1, Minor: 31, Patch: 1}, mldsa: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cg := NewConfigGenTest(t, TestOptions{})
			proxy := cg.SetupProxy(&model.Proxy{Type: model.Waypoint, IstioVersion: tc.version})
			ctx := buildCommonConnectTLSContext(proxy, cg.PushContext())
			algs := ctx.GetTlsParams().GetSignatureAlgorithms()
			if got := slices.Contains(algs, "mldsa65"); got != tc.mldsa {
				t.Errorf("mldsa65 in waypoint tunnel TLS = %v, want %v (%v)", got, tc.mldsa, algs)
			}
		})
	}
}
