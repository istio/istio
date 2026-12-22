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

package builder

import (
	"os"
	"testing"

	listener "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	rbacpb "github.com/envoyproxy/go-control-plane/envoy/config/rbac/v3"
	hcm "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	meshconfig "istio.io/api/mesh/v1alpha1"
	authpb "istio.io/api/security/v1beta1"
	"istio.io/istio/pilot/pkg/config/kube/crd"
	"istio.io/istio/pilot/pkg/config/memory"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/security/trustdomain"
	"istio.io/istio/pilot/test/util"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/schema/collections"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/util/protomarshal"
)

const (
	basePath = "testdata/"
)

var (
	httpbin = map[string]string{
		"app":     "httpbin",
		"version": "v1",
	}
	meshConfigGRPCNoNamespace = &meshconfig.MeshConfig{
		ExtensionProviders: []*meshconfig.MeshConfig_ExtensionProvider{
			{
				Name: "default",
				Provider: &meshconfig.MeshConfig_ExtensionProvider_EnvoyExtAuthzGrpc{
					EnvoyExtAuthzGrpc: &meshconfig.MeshConfig_ExtensionProvider_EnvoyExternalAuthorizationGrpcProvider{
						Service:       "my-custom-ext-authz.foo.svc.cluster.local",
						Port:          9000,
						FailOpen:      true,
						StatusOnError: "403",
					},
				},
			},
		},
	}
	meshConfigGRPC = &meshconfig.MeshConfig{
		ExtensionProviders: []*meshconfig.MeshConfig_ExtensionProvider{
			{
				Name: "default",
				Provider: &meshconfig.MeshConfig_ExtensionProvider_EnvoyExtAuthzGrpc{
					EnvoyExtAuthzGrpc: &meshconfig.MeshConfig_ExtensionProvider_EnvoyExternalAuthorizationGrpcProvider{
						Service:         "foo/my-custom-ext-authz.foo.svc.cluster.local",
						Port:            9000,
						Timeout:         &durationpb.Duration{Nanos: 2000 * 1000},
						FailOpen:        true,
						StatusOnError:   "403",
						ClearRouteCache: true,
						IncludeRequestBodyInCheck: &meshconfig.MeshConfig_ExtensionProvider_EnvoyExternalAuthorizationRequestBody{
							MaxRequestBytes:     4096,
							AllowPartialMessage: true,
						},
					},
				},
			},
		},
	}
	meshConfigHTTP = &meshconfig.MeshConfig{
		ExtensionProviders: []*meshconfig.MeshConfig_ExtensionProvider{
			{
				Name: "default",
				Provider: &meshconfig.MeshConfig_ExtensionProvider_EnvoyExtAuthzHttp{
					EnvoyExtAuthzHttp: &meshconfig.MeshConfig_ExtensionProvider_EnvoyExternalAuthorizationHttpProvider{
						Service:                      "foo/my-custom-ext-authz.foo.svc.cluster.local",
						Port:                         9000,
						Timeout:                      &durationpb.Duration{Seconds: 10},
						FailOpen:                     true,
						StatusOnError:                "403",
						PathPrefix:                   "/check",
						IncludeRequestHeadersInCheck: []string{"x-custom-id", "x-prefix-*", "*-suffix"},
						//nolint: staticcheck
						IncludeHeadersInCheck:           []string{"should-not-include-when-IncludeRequestHeadersInCheck-is-set"},
						IncludeAdditionalHeadersInCheck: map[string]string{"x-header-1": "value-1", "x-header-2": "value-2"},
						IncludeRequestBodyInCheck: &meshconfig.MeshConfig_ExtensionProvider_EnvoyExternalAuthorizationRequestBody{
							MaxRequestBytes:     2048,
							AllowPartialMessage: true,
							PackAsBytes:         true,
						},
						HeadersToUpstreamOnAllow:   []string{"Authorization", "x-prefix-*", "*-suffix"},
						HeadersToDownstreamOnDeny:  []string{"Set-cookie", "x-prefix-*", "*-suffix"},
						HeadersToDownstreamOnAllow: []string{"Set-cookie", "x-prefix-*", "*-suffix"},
						ClearRouteCache:            true,
					},
				},
			},
		},
	}
	meshConfigInvalid = &meshconfig.MeshConfig{
		ExtensionProviders: []*meshconfig.MeshConfig_ExtensionProvider{
			{
				Name: "default",
				Provider: &meshconfig.MeshConfig_ExtensionProvider_EnvoyExtAuthzHttp{
					EnvoyExtAuthzHttp: &meshconfig.MeshConfig_ExtensionProvider_EnvoyExternalAuthorizationHttpProvider{
						Service:       "foo/my-custom-ext-authz",
						Port:          999999,
						PathPrefix:    "check",
						StatusOnError: "999",
					},
				},
			},
		},
	}
)

func TestGenerator_GenerateHTTP(t *testing.T) {
	testCases := []struct {
		name       string
		tdBundle   trustdomain.Bundle
		meshConfig *meshconfig.MeshConfig
		version    *model.IstioVersion
		input      string
		want       []string
	}{
		{
			name:  "allow-empty-rule",
			input: "allow-empty-rule-in.yaml",
			want:  []string{"allow-empty-rule-out.yaml"},
		},
		{
			name:  "allow-full-rule",
			input: "allow-full-rule-in.yaml",
			want:  []string{"allow-full-rule-out.yaml"},
		},
		{
			name:  "allow-nil-rule",
			input: "allow-nil-rule-in.yaml",
			want:  []string{"allow-nil-rule-out.yaml"},
		},
		{
			name:  "allow-path",
			input: "allow-path-in.yaml",
			want:  []string{"allow-path-out.yaml"},
		},
		{
			name:  "audit-full-rule",
			input: "audit-full-rule-in.yaml",
			want:  []string{"audit-full-rule-out.yaml"},
		},
		{
			name:       "custom-grpc-provider-no-namespace",
			meshConfig: meshConfigGRPCNoNamespace,
			input:      "custom-simple-http-in.yaml",
			want:       []string{"custom-grpc-provider-no-namespace-out1.yaml", "custom-grpc-provider-no-namespace-out2.yaml"},
		},
		{
			name:       "custom-grpc-provider",
			meshConfig: meshConfigGRPC,
			input:      "custom-simple-http-in.yaml",
			want:       []string{"custom-grpc-provider-out1.yaml", "custom-grpc-provider-out2.yaml"},
		},
		{
			name:       "custom-http-provider",
			meshConfig: meshConfigHTTP,
			input:      "custom-simple-http-in.yaml",
			want:       []string{"custom-http-provider-out1.yaml", "custom-http-provider-out2.yaml"},
		},
		{
			name:       "custom-bad-multiple-providers",
			meshConfig: meshConfigHTTP,
			input:      "custom-bad-multiple-providers-in.yaml",
			want:       []string{"custom-bad-multiple-providers-out1.yaml", "custom-bad-multiple-providers-out2.yaml"},
		},
		{
			name:       "custom-bad-invalid-config",
			meshConfig: meshConfigInvalid,
			input:      "custom-simple-http-in.yaml",
			want:       []string{"custom-bad-out.yaml"},
		},
		{
			name:  "deny-and-allow",
			input: "deny-and-allow-in.yaml",
			want:  []string{"deny-and-allow-out1.yaml", "deny-and-allow-out2.yaml"},
		},
		{
			name:  "deny-empty-rule",
			input: "deny-empty-rule-in.yaml",
			want:  []string{"deny-empty-rule-out.yaml"},
		},
		{
			name:  "dry-run-allow-and-deny",
			input: "dry-run-allow-and-deny-in.yaml",
			want:  []string{"dry-run-allow-and-deny-out1.yaml", "dry-run-allow-and-deny-out2.yaml"},
		},
		{
			name:  "dry-run-allow",
			input: "dry-run-allow-in.yaml",
			want:  []string{"dry-run-allow-out.yaml"},
		},
		{
			name:  "dry-run-mix",
			input: "dry-run-mix-in.yaml",
			want:  []string{"dry-run-mix-out.yaml"},
		},
		{
			name:  "multiple-policies",
			input: "multiple-policies-in.yaml",
			want:  []string{"multiple-policies-out.yaml"},
		},
		{
			name:  "single-policy",
			input: "single-policy-in.yaml",
			want:  []string{"single-policy-out.yaml"},
		},
		{
			name:     "trust-domain-one-alias",
			tdBundle: trustdomain.NewBundle("td1", []string{"cluster.local"}),
			input:    "simple-policy-td-aliases-in.yaml",
			want:     []string{"simple-policy-td-aliases-out.yaml"},
		},
		{
			name:     "trust-domain-multiple-aliases",
			tdBundle: trustdomain.NewBundle("td1", []string{"cluster.local", "some-td"}),
			input:    "simple-policy-multiple-td-aliases-in.yaml",
			want:     []string{"simple-policy-multiple-td-aliases-out.yaml"},
		},
		{
			name:     "trust-domain-wildcard-in-principal",
			tdBundle: trustdomain.NewBundle("td1", []string{"foobar"}),
			input:    "simple-policy-principal-with-wildcard-in.yaml",
			want:     []string{"simple-policy-principal-with-wildcard-out.yaml"},
		},
		{
			name:     "trust-domain-aliases-in-source-principal",
			tdBundle: trustdomain.NewBundle("new-td", []string{"old-td", "some-trustdomain"}),
			input:    "td-aliases-source-principal-in.yaml",
			want:     []string{"td-aliases-source-principal-out.yaml"},
		},
		{
			name:  "trust-domains-field",
			input: "trust-domains-in.yaml",
			want:  []string{"trust-domains-out.yaml"},
		},
	}

	baseDir := "http/"
	for _, extended := range []bool{false, true} {
		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				option := Option{
					IsCustomBuilder: tc.meshConfig != nil,
				}
				push := push(t, baseDir+tc.input, tc.meshConfig)
				proxy := node(tc.version)
				selectionOpts := model.PolicyMatcherForProxy(proxy)
				policies := push.AuthzPolicies.ListAuthorizationPolicies(selectionOpts)
				g := New(tc.tdBundle, push, policies, option)
				if g == nil {
					t.Fatal("failed to create generator")
				}
				got := g.BuildHTTP()
				wants := tc.want
				if extended {
					for i := range wants {
						wants[i] = "extended-" + wants[i]
					}
				}
				verify(t, convertHTTP(got), baseDir, tc.want, false /* forTCP */)
			})
		}
	}
}

func TestGenerator_GenerateTCP(t *testing.T) {
	testCases := []struct {
		name       string
		tdBundle   trustdomain.Bundle
		meshConfig *meshconfig.MeshConfig
		input      string
		want       []string
	}{
		{
			name:  "allow-both-http-tcp",
			input: "allow-both-http-tcp-in.yaml",
			want:  []string{"allow-both-http-tcp-out.yaml"},
		},
		{
			name:  "allow-only-http",
			input: "allow-only-http-in.yaml",
			want:  []string{"allow-only-http-out.yaml"},
		},
		{
			name:  "audit-both-http-tcp",
			input: "audit-both-http-tcp-in.yaml",
			want:  []string{"audit-both-http-tcp-out.yaml"},
		},
		{
			name:       "custom-both-http-tcp",
			meshConfig: meshConfigGRPC,
			input:      "custom-both-http-tcp-in.yaml",
			want:       []string{"custom-both-http-tcp-out1.yaml", "custom-both-http-tcp-out2.yaml"},
		},
		{
			name:       "custom-only-http",
			meshConfig: meshConfigHTTP,
			input:      "custom-only-http-in.yaml",
			want:       []string{},
		},
		{
			name:  "deny-both-http-tcp",
			input: "deny-both-http-tcp-in.yaml",
			want:  []string{"deny-both-http-tcp-out.yaml"},
		},
		{
			name:  "dry-run-mix",
			input: "dry-run-mix-in.yaml",
			want:  []string{"dry-run-mix-out.yaml"},
		},
	}

	baseDir := "tcp/"
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			option := Option{
				IsCustomBuilder: tc.meshConfig != nil,
			}
			push := push(t, baseDir+tc.input, tc.meshConfig)
			proxy := node(nil)
			selectionOpts := model.PolicyMatcherForProxy(proxy)
			policies := push.AuthzPolicies.ListAuthorizationPolicies(selectionOpts)
			g := New(tc.tdBundle, push, policies, option)
			if g == nil {
				t.Fatal("failed to create generator")
			}
			got := g.BuildTCP()
			verify(t, convertTCP(got), baseDir, tc.want, true /* forTCP */)
		})
	}
}

func verify(t *testing.T, gots []proto.Message, baseDir string, wants []string, forTCP bool) {
	t.Helper()

	if len(gots) != len(wants) {
		t.Fatalf("got %d configs but want %d", len(gots), len(wants))
	}
	for i, got := range gots {
		gotYaml, err := protomarshal.ToYAML(got)
		if err != nil {
			t.Fatalf("failed to convert to YAML: %v", err)
		}

		wantFile := basePath + baseDir + wants[i]
		util.RefreshGoldenFile(t, []byte(gotYaml), wantFile)
		want := yamlConfig(t, wantFile, forTCP)
		wantYaml, err := protomarshal.ToYAML(want)
		if err != nil {
			t.Fatalf("failed to convert to YAML: %v", err)
		}

		if err := util.Compare([]byte(gotYaml), []byte(wantYaml)); err != nil {
			t.Error(err)
		}
	}
}

func yamlPolicy(t *testing.T, filename string) *model.AuthorizationPolicies {
	t.Helper()
	data, err := os.ReadFile(filename)
	if err != nil {
		t.Fatalf("failed to read input yaml file: %v", err)
	}
	c, _, err := crd.ParseInputs(string(data))
	if err != nil {
		t.Fatalf("failde to parse CRD: %v", err)
	}
	var configs []*config.Config
	for i := range c {
		configs = append(configs, &c[i])
	}

	return newAuthzPolicies(t, configs)
}

func yamlConfig(t *testing.T, filename string, forTCP bool) proto.Message {
	t.Helper()
	data, err := os.ReadFile(filename)
	if err != nil {
		t.Fatalf("failed to read file: %v", err)
	}
	if forTCP {
		out := &listener.Filter{}
		if err := protomarshal.ApplyYAML(string(data), out); err != nil {
			t.Fatalf("failed to parse YAML: %v", err)
		}
		return out
	}
	out := &hcm.HttpFilter{}
	if err := protomarshal.ApplyYAML(string(data), out); err != nil {
		t.Fatalf("failed to parse YAML: %v", err)
	}
	return out
}

func convertHTTP(in []*hcm.HttpFilter) []proto.Message {
	ret := make([]proto.Message, len(in))
	for i := range in {
		ret[i] = in[i]
	}
	return ret
}

func convertTCP(in []*listener.Filter) []proto.Message {
	ret := make([]proto.Message, len(in))
	for i := range in {
		ret[i] = in[i]
	}
	return ret
}

func newAuthzPolicies(t *testing.T, policies []*config.Config) *model.AuthorizationPolicies {
	store := memory.Make(collections.Pilot, false, test.NewStop(t))
	for _, p := range policies {
		if _, err := store.Create(*p); err != nil {
			t.Fatalf("newAuthzPolicies: %v", err)
		}
	}

	authzPolicies := model.GetAuthorizationPolicies(&model.Environment{
		ConfigStore: store,
	})
	return authzPolicies
}

func push(t *testing.T, input string, mc *meshconfig.MeshConfig) *model.PushContext {
	t.Helper()
	p := &model.PushContext{
		AuthzPolicies: yamlPolicy(t, basePath+input),
		Mesh:          mc,
	}
	p.ServiceIndex.HostnameAndNamespace = map[host.Name]map[string]*model.Service{
		"my-custom-ext-authz.foo.svc.cluster.local": {
			"foo": &model.Service{
				Hostname: "my-custom-ext-authz.foo.svc.cluster.local",
			},
		},
	}
	return p
}

func node(version *model.IstioVersion) *model.Proxy {
	return &model.Proxy{
		ID:              "test-node",
		ConfigNamespace: "foo",
		Labels:          httpbin,
		Metadata: &model.NodeMetadata{
			Labels:    httpbin,
			Namespace: "foo",
		},
		IstioVersion: version,
	}
}

func authzPolicy(name string, action authpb.AuthorizationPolicy_Action) model.AuthorizationPolicy {
	return model.AuthorizationPolicy{
		Name:      name,
		Namespace: "foo",
		Spec: &authpb.AuthorizationPolicy{
			Action: action,
			Rules: []*authpb.Rule{
				{
					From: []*authpb.Rule_From{
						{
							Source: &authpb.Source{
								Principals: []string{"cluster.local/ns/foo/sa/bar"},
							},
						},
					},
				},
			},
		},
	}
}

func TestBuildHTTPRBACForRoute(t *testing.T) {
	cases := []struct {
		name       string
		policies   model.AuthorizationPoliciesResult
		option     Option
		wantAction []rbacpb.RBAC_Action
	}{
		{
			name: "allow only",
			policies: model.AuthorizationPoliciesResult{
				Allow: []model.AuthorizationPolicy{authzPolicy("allow", authpb.AuthorizationPolicy_ALLOW)},
			},
			wantAction: []rbacpb.RBAC_Action{rbacpb.RBAC_ALLOW},
		},
		{
			name: "deny only",
			policies: model.AuthorizationPoliciesResult{
				Deny: []model.AuthorizationPolicy{authzPolicy("deny", authpb.AuthorizationPolicy_DENY)},
			},
			wantAction: []rbacpb.RBAC_Action{rbacpb.RBAC_DENY},
		},
		{
			name: "allow and deny produce independent configs",
			policies: model.AuthorizationPoliciesResult{
				Allow: []model.AuthorizationPolicy{authzPolicy("allow", authpb.AuthorizationPolicy_ALLOW)},
				Deny:  []model.AuthorizationPolicy{authzPolicy("deny", authpb.AuthorizationPolicy_DENY)},
			},
			wantAction: []rbacpb.RBAC_Action{rbacpb.RBAC_ALLOW, rbacpb.RBAC_DENY},
		},
		{
			// AUDIT is not valid for an HTTPRoute targetRef and must not produce a route override.
			name: "audit is not built for routes",
			policies: model.AuthorizationPoliciesResult{
				Audit: []model.AuthorizationPolicy{authzPolicy("audit", authpb.AuthorizationPolicy_AUDIT)},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := New(trustdomain.NewBundle("cluster.local", nil), nil, tc.policies, tc.option)
			if b == nil {
				if len(tc.wantAction) != 0 {
					t.Fatalf("New returned nil builder but expected actions %v", tc.wantAction)
				}
				return
			}

			got := b.BuildHTTPRBACForRoute()
			if len(got) != len(tc.wantAction) {
				t.Fatalf("got %d actions, want %d (%v)", len(got), len(tc.wantAction), tc.wantAction)
			}
			for _, action := range tc.wantAction {
				rbac, ok := got[action]
				if !ok {
					t.Fatalf("missing config for action %v", action)
				}
				if rbac.GetRules() == nil {
					t.Fatalf("action %v: expected enforced rules", action)
				}
				// The inner action must match the slot it is keyed by, otherwise a route override
				// would flip the effect of the policy.
				if rbac.GetRules().GetAction() != action {
					t.Errorf("action %v: inner RBAC action is %v", action, rbac.GetRules().GetAction())
				}
				if len(rbac.GetRules().GetPolicies()) == 0 {
					t.Errorf("action %v: expected generated policies", action)
				}
			}
		})
	}
}

// TestBuildHTTPRBACForRouteCustomBuilder verifies CUSTOM policies never yield a route override:
// only ALLOW and DENY are valid for an HTTPRoute targetRef. The Builder is constructed directly
// because New requires a PushContext for CUSTOM providers.
func TestBuildHTTPRBACForRouteCustomBuilder(t *testing.T) {
	b := Builder{
		option:         Option{IsCustomBuilder: true},
		customPolicies: []model.AuthorizationPolicy{authzPolicy("custom", authpb.AuthorizationPolicy_CUSTOM)},
	}
	if got := b.BuildHTTPRBACForRoute(); got != nil {
		t.Fatalf("expected nil for custom builder, got %v", got)
	}
}

func TestBuildEnforcedRBAC(t *testing.T) {
	dryRun := func(p model.AuthorizationPolicy) model.AuthorizationPolicy {
		p.Annotations = map[string]string{"istio.io/dry-run": "true"}
		return p
	}
	ruleless := func(p model.AuthorizationPolicy) model.AuthorizationPolicy {
		p.Spec = &authpb.AuthorizationPolicy{Action: p.Spec.Action}
		return p
	}
	cases := []struct {
		name     string
		policies model.AuthorizationPoliciesResult
		// Policy count per action. A missing action means no rules for it.
		want map[rbacpb.RBAC_Action]int
	}{
		{
			name: "allow and deny",
			policies: model.AuthorizationPoliciesResult{
				Allow: []model.AuthorizationPolicy{authzPolicy("allow", authpb.AuthorizationPolicy_ALLOW)},
				Deny:  []model.AuthorizationPolicy{authzPolicy("deny", authpb.AuthorizationPolicy_DENY)},
			},
			want: map[rbacpb.RBAC_Action]int{rbacpb.RBAC_ALLOW: 1, rbacpb.RBAC_DENY: 1},
		},
		{
			name: "rule-less allow keeps a match-never policy",
			policies: model.AuthorizationPoliciesResult{
				Allow: []model.AuthorizationPolicy{ruleless(authzPolicy("allow", authpb.AuthorizationPolicy_ALLOW))},
			},
			want: map[rbacpb.RBAC_Action]int{rbacpb.RBAC_ALLOW: 1},
		},
		{
			name: "audit is left out",
			policies: model.AuthorizationPoliciesResult{
				Audit: []model.AuthorizationPolicy{authzPolicy("audit", authpb.AuthorizationPolicy_AUDIT)},
			},
			want: map[rbacpb.RBAC_Action]int{},
		},
		{
			name: "dry-run only is left out",
			policies: model.AuthorizationPoliciesResult{
				Allow: []model.AuthorizationPolicy{dryRun(ruleless(authzPolicy("allow", authpb.AuthorizationPolicy_ALLOW)))},
				Deny:  []model.AuthorizationPolicy{dryRun(authzPolicy("deny", authpb.AuthorizationPolicy_DENY))},
			},
			want: map[rbacpb.RBAC_Action]int{},
		},
		{
			name: "dry-run next to enforced keeps only enforced",
			policies: model.AuthorizationPoliciesResult{
				Deny: []model.AuthorizationPolicy{
					authzPolicy("deny", authpb.AuthorizationPolicy_DENY),
					dryRun(authzPolicy("deny-dry-run", authpb.AuthorizationPolicy_DENY)),
				},
			},
			want: map[rbacpb.RBAC_Action]int{rbacpb.RBAC_DENY: 1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := New(trustdomain.NewBundle("cluster.local", nil), nil, tc.policies, Option{})
			if b == nil {
				t.Fatal("got nil builder")
			}
			got := b.BuildEnforcedRBAC()
			if len(got) != len(tc.want) {
				t.Fatalf("got actions %v, want %v", got, tc.want)
			}
			for action, n := range tc.want {
				r := got[action]
				if r.GetAction() != action {
					t.Errorf("action %v: inner action is %v", action, r.GetAction())
				}
				if len(r.GetPolicies()) != n {
					t.Errorf("action %v: got %d policies, want %d", action, len(r.GetPolicies()), n)
				}
			}
		})
	}

	custom := Builder{
		option:         Option{IsCustomBuilder: true},
		customPolicies: []model.AuthorizationPolicy{authzPolicy("custom", authpb.AuthorizationPolicy_CUSTOM)},
	}
	if got := custom.BuildEnforcedRBAC(); got != nil {
		t.Fatalf("expected nil for custom builder, got %v", got)
	}
}
