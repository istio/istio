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

package grpcgen_test

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strconv"
	"testing"
	"time"

	listener "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	rbacpb "github.com/envoyproxy/go-control-plane/envoy/config/rbac/v3"
	rbachttp "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/rbac/v3"
	hcm "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	xdscreds "google.golang.org/grpc/credentials/xds"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	xdsgrpc "google.golang.org/grpc/xds"
	"google.golang.org/protobuf/testing/protocmp"

	"istio.io/api/annotation"
	meshconfig "istio.io/api/mesh/v1alpha1"
	security "istio.io/api/security/v1beta1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/networking/grpcgen"
	"istio.io/istio/pilot/pkg/security/authz/builder"
	"istio.io/istio/pilot/pkg/security/trustdomain"
	v3 "istio.io/istio/pilot/pkg/xds/v3"
	"istio.io/istio/pilot/test/xds"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/mesh"
	"istio.io/istio/pkg/config/protocol"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/istio-agent/grpcxds"
	"istio.io/istio/pkg/log"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/echo/common"
	echoproto "istio.io/istio/pkg/test/echo/proto"
	"istio.io/istio/pkg/test/echo/server/endpoint"
	"istio.io/istio/pkg/util/sets"
)

const authzNS = "test"

func authzPolicy(name, ns string, action security.AuthorizationPolicy_Action, dryRun bool, rules ...*security.Rule) config.Config {
	c := config.Config{
		Meta: config.Meta{GroupVersionKind: gvk.AuthorizationPolicy, Name: name, Namespace: ns},
		Spec: &security.AuthorizationPolicy{Action: action, Rules: rules},
	}
	if action == security.AuthorizationPolicy_CUSTOM {
		c.Spec.(*security.AuthorizationPolicy).ActionDetail = &security.AuthorizationPolicy_Provider{
			Provider: &security.AuthorizationPolicy_ExtensionProvider{Name: "ext"},
		}
	}
	if dryRun {
		c.Annotations = map[string]string{annotation.IoIstioDryRun.Name: "true"}
	}
	return c
}

func headerRule(v string) *security.Rule {
	return &security.Rule{When: []*security.Condition{{Key: "request.headers[echo]", Values: []string{v}}}}
}

func principalRule(p string) *security.Rule {
	return &security.Rule{From: []*security.Rule_From{{Source: &security.Source{Principals: []string{p}}}}}
}

var (
	allowNothing = authzPolicy("allow-nothing", "istio-system", security.AuthorizationPolicy_ALLOW, false)
	allowHeader  = authzPolicy("allow-header", authzNS, security.AuthorizationPolicy_ALLOW, false, headerRule("allow"))
	denyHeader   = authzPolicy("deny-header", authzNS, security.AuthorizationPolicy_DENY, false, headerRule("block"))
	denyNothing  = authzPolicy("deny-nothing", authzNS, security.AuthorizationPolicy_DENY, false)
	auditHeader  = authzPolicy("audit-header", authzNS, security.AuthorizationPolicy_AUDIT, false, headerRule("block"))
	customHeader = authzPolicy("custom-header", authzNS, security.AuthorizationPolicy_CUSTOM, false, headerRule("ext"))
)

func addAuthzService(sd interface {
	AddService(*model.Service)
	SetEndpoints(string, string, []*model.IstioEndpoint)
}, svc string, port int,
) {
	hn := svc + "." + authzNS + ".svc.cluster.local"
	sd.AddService(&model.Service{
		Attributes:     model.ServiceAttributes{Name: svc, Namespace: authzNS},
		Hostname:       host.Name(hn),
		DefaultAddress: "127.0.5.1",
		Ports:          model.PortList{{Name: "grpc-main", Port: port, Protocol: protocol.GRPC}},
	})
	sd.SetEndpoints(hn, authzNS, []*model.IstioEndpoint{{
		Addresses: []string{"127.0.1.1"}, EndpointPort: uint32(port), ServicePortName: "grpc-main",
	}})
}

// inboundRBAC returns the RBAC rules, keyed by filter name, that the gRPC generator sends to a
// proxyless server. It also returns the rules a sidecar enforces for the same workload, keyed by
// action, built by the sidecar's BuildHTTP path.
func inboundRBAC(t *testing.T, m *meshconfig.MeshConfig, cfgs []config.Config) (map[string]*rbacpb.RBAC, map[rbacpb.RBAC_Action]*rbacpb.RBAC) {
	t.Helper()
	const port = 7070
	ds := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{Configs: cfgs, MeshConfig: m})
	addAuthzService(ds.MemRegistry, "echo", port)
	ds.Discovery.ConfigUpdate(&model.PushRequest{Forced: true})
	var proxy *model.Proxy
	for range 50 {
		proxy = ds.SetupProxy(&model.Proxy{
			ID:              "echo-1.test",
			IPAddresses:     []string{"127.0.1.1"},
			ConfigNamespace: authzNS,
			Metadata:        &model.NodeMetadata{Generator: "grpc", Namespace: authzNS},
		})
		if len(proxy.ServiceTargets) > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(proxy.ServiceTargets) == 0 {
		t.Fatal("proxy has no service targets")
	}
	push := ds.PushContext()
	name := fmt.Sprintf(grpcxds.ServerListenerNameTemplate, "0.0.0.0:"+strconv.Itoa(port))
	res, _, err := (&grpcgen.GrpcConfigGenerator{}).Generate(proxy,
		&model.WatchedResource{TypeUrl: v3.ListenerType, ResourceNames: sets.New(name)},
		&model.PushRequest{Forced: true, Push: push})
	if err != nil || len(res) != 1 {
		t.Fatalf("LDS: err=%v, got %d resources", err, len(res))
	}
	l := &listener.Listener{}
	if err := res[0].Resource.UnmarshalTo(l); err != nil {
		t.Fatal(err)
	}
	h := &hcm.HttpConnectionManager{}
	if err := l.FilterChains[0].Filters[0].GetTypedConfig().UnmarshalTo(h); err != nil {
		t.Fatal(err)
	}
	got := map[string]*rbacpb.RBAC{}
	for _, f := range h.HttpFilters {
		if f.Name != grpcgen.RBACHTTPFilterName && f.Name != grpcgen.RBACHTTPFilterNameDeny {
			continue
		}
		r := &rbachttp.RBAC{}
		if err := f.GetTypedConfig().UnmarshalTo(r); err != nil {
			t.Fatal(err)
		}
		if r.GetShadowRules() != nil {
			t.Errorf("filter %s has shadow rules, gRPC ignores them", f.Name)
		}
		got[f.Name] = r.GetRules()
	}

	sidecar := map[rbacpb.RBAC_Action]*rbacpb.RBAC{}
	policies := push.AuthzPolicies.ListAuthorizationPolicies(model.PolicyMatcherForProxy(proxy))
	td := trustdomain.NewBundle(push.Mesh.GetTrustDomain(), push.Mesh.GetTrustDomainAliases())
	if b := builder.New(td, push, policies, builder.Option{}); b != nil {
		for _, f := range b.BuildHTTP() {
			r := &rbachttp.RBAC{}
			if err := f.GetTypedConfig().UnmarshalTo(r); err != nil {
				t.Fatal(err)
			}
			if r.GetRules() != nil {
				sidecar[r.GetRules().GetAction()] = r.GetRules()
			}
		}
	}
	return got, sidecar
}

func policyNames(r *rbacpb.RBAC) []string {
	if r == nil {
		return nil
	}
	out := make([]string, 0, len(r.Policies))
	for k := range r.Policies {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func isMatchNever(p *rbacpb.Policy) bool {
	return len(p.GetPermissions()) == 1 && p.GetPermissions()[0].GetNotRule().GetAny() &&
		len(p.GetPrincipals()) == 1 && p.GetPrincipals()[0].GetNotId().GetAny()
}

func principalsOf(r *rbacpb.RBAC) []string {
	var out []string
	var walk func(p *rbacpb.Principal)
	walk = func(p *rbacpb.Principal) {
		if p == nil {
			return
		}
		if a := p.GetAuthenticated(); a != nil {
			out = append(out, a.GetPrincipalName().GetExact())
		}
		for _, id := range p.GetOrIds().GetIds() {
			walk(id)
		}
		for _, id := range p.GetAndIds().GetIds() {
			walk(id)
		}
		walk(p.GetNotId())
	}
	for _, p := range r.GetPolicies() {
		for _, id := range p.GetPrincipals() {
			walk(id)
		}
	}
	sort.Strings(out)
	return out
}

func policyKey(ns, name string) string {
	return fmt.Sprintf("ns[%s]-policy[%s]-rule[0]", ns, name)
}

func TestRBACFilters(t *testing.T) {
	tdMesh := func(td string, aliases ...string) *meshconfig.MeshConfig {
		m := mesh.DefaultMeshConfig()
		m.TrustDomain = td
		m.TrustDomainAliases = aliases
		return m
	}
	cases := []struct {
		name string
		mesh *meshconfig.MeshConfig
		cfgs []config.Config
		// Policy names in the DENY and ALLOW filters. nil means no filter.
		wantDeny  []string
		wantAllow []string
		// Policies that must be the match-never policy.
		wantMatchNever []string
		// Principals that must appear in the DENY filter.
		wantDenyPrincipals []string
		// The sidecar enforces the same rules. False for CUSTOM, which a sidecar sends to ext_authz.
		parity bool
		// Sets PILOT_PROXYLESS_GRPC_IGNORE_CUSTOM_AUTHZ.
		ignoreCustom bool
	}{
		{
			name:   "no policies",
			parity: true,
		},
		{
			name:           "allow with no rules matches nothing",
			cfgs:           []config.Config{allowNothing},
			wantAllow:      []string{policyKey("istio-system", "allow-nothing")},
			wantMatchNever: []string{policyKey("istio-system", "allow-nothing")},
			parity:         true,
		},
		{
			name:      "allow with rules",
			cfgs:      []config.Config{allowNothing, allowHeader},
			wantAllow: []string{policyKey("istio-system", "allow-nothing"), policyKey(authzNS, "allow-header")},
			parity:    true,
		},
		{
			name:           "deny with no rules matches nothing",
			cfgs:           []config.Config{denyNothing},
			wantDeny:       []string{policyKey(authzNS, "deny-nothing")},
			wantMatchNever: []string{policyKey(authzNS, "deny-nothing")},
			parity:         true,
		},
		{
			name:     "deny with rules",
			cfgs:     []config.Config{denyHeader},
			wantDeny: []string{policyKey(authzNS, "deny-header")},
			parity:   true,
		},
		{
			name:   "audit is not enforced",
			cfgs:   []config.Config{auditHeader},
			parity: true,
		},
		{
			name:   "dry-run allow with no rules is not enforced",
			cfgs:   []config.Config{authzPolicy("allow-nothing", "istio-system", security.AuthorizationPolicy_ALLOW, true)},
			parity: true,
		},
		{
			name: "dry-run deny is not enforced",
			cfgs: []config.Config{
				denyHeader,
				authzPolicy("deny-dry-run", authzNS, security.AuthorizationPolicy_DENY, true, headerRule("other")),
			},
			wantDeny: []string{policyKey(authzNS, "deny-header")},
			parity:   true,
		},
		{
			name: "dry-run allow next to an enforced allow",
			cfgs: []config.Config{
				allowHeader,
				authzPolicy("allow-dry-run", authzNS, security.AuthorizationPolicy_ALLOW, true, headerRule("other")),
			},
			wantAllow: []string{policyKey(authzNS, "allow-header")},
			parity:    true,
		},
		{
			name:     "custom is enforced as deny",
			cfgs:     []config.Config{customHeader, denyHeader},
			wantDeny: []string{policyKey(authzNS, "custom-header"), policyKey(authzNS, "deny-header")},
		},
		{
			name:     "custom with no rules matches nothing",
			cfgs:     []config.Config{authzPolicy("custom-nothing", authzNS, security.AuthorizationPolicy_CUSTOM, false)},
			wantDeny: []string{policyKey(authzNS, "custom-nothing")},
			wantMatchNever: []string{
				policyKey(authzNS, "custom-nothing"),
			},
		},
		{
			// Validation rejects dry-run on CUSTOM. If it gets through, it is skipped like dry-run
			// ALLOW and DENY.
			name: "dry-run custom is not enforced",
			cfgs: []config.Config{
				denyHeader,
				authzPolicy("custom-dry-run", authzNS, security.AuthorizationPolicy_CUSTOM, true, headerRule("ext")),
			},
			wantDeny: []string{policyKey(authzNS, "deny-header")},
		},
		{
			name:         "custom is ignored with the opt-out",
			cfgs:         []config.Config{customHeader, denyHeader},
			wantDeny:     []string{policyKey(authzNS, "deny-header")},
			ignoreCustom: true,
		},
		{
			name: "dry-run custom is not enforced with the opt-out",
			cfgs: []config.Config{
				denyHeader,
				authzPolicy("custom-dry-run", authzNS, security.AuthorizationPolicy_CUSTOM, true, headerRule("ext")),
			},
			wantDeny:     []string{policyKey(authzNS, "deny-header")},
			ignoreCustom: true,
		},
		{
			name:               "principal in the default trust domain uses the mesh trust domain",
			mesh:               tdMesh("example.com"),
			cfgs:               []config.Config{authzPolicy("deny-sa", authzNS, security.AuthorizationPolicy_DENY, false, principalRule("cluster.local/ns/x/sa/y"))},
			wantDeny:           []string{policyKey(authzNS, "deny-sa")},
			wantDenyPrincipals: []string{"spiffe://example.com/ns/x/sa/y"},
			parity:             true,
		},
		{
			name:     "principal is expanded to trust domain aliases",
			mesh:     tdMesh("new.td", "old.td"),
			cfgs:     []config.Config{authzPolicy("deny-sa", authzNS, security.AuthorizationPolicy_DENY, false, principalRule("new.td/ns/x/sa/y"))},
			wantDeny: []string{policyKey(authzNS, "deny-sa")},
			wantDenyPrincipals: []string{
				"spiffe://new.td/ns/x/sa/y",
				"spiffe://old.td/ns/x/sa/y",
			},
			parity: true,
		},
		{
			name:               "principal with no trust domain change stays as is",
			cfgs:               []config.Config{authzPolicy("deny-sa", authzNS, security.AuthorizationPolicy_DENY, false, principalRule("cluster.local/ns/x/sa/y"))},
			wantDeny:           []string{policyKey(authzNS, "deny-sa")},
			wantDenyPrincipals: []string{"spiffe://cluster.local/ns/x/sa/y"},
			parity:             true,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			test.SetForTest(t, &features.ProxylessGRPCIgnoreCustomAuthz, tt.ignoreCustom)
			got, sidecar := inboundRBAC(t, tt.mesh, tt.cfgs)
			deny, allow := got[grpcgen.RBACHTTPFilterNameDeny], got[grpcgen.RBACHTTPFilterName]
			if deny != nil && deny.Action != rbacpb.RBAC_DENY {
				t.Errorf("DENY filter has action %v", deny.Action)
			}
			if allow != nil && allow.Action != rbacpb.RBAC_ALLOW {
				t.Errorf("ALLOW filter has action %v", allow.Action)
			}
			if diff := cmp.Diff(tt.wantDeny, policyNames(deny)); diff != "" {
				t.Errorf("DENY policies (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.wantAllow, policyNames(allow)); diff != "" {
				t.Errorf("ALLOW policies (-want +got):\n%s", diff)
			}
			for _, name := range tt.wantMatchNever {
				p := deny.GetPolicies()[name]
				if p == nil {
					p = allow.GetPolicies()[name]
				}
				if !isMatchNever(p) {
					t.Errorf("policy %s is not match-never: %v", name, p)
				}
			}
			if tt.wantDenyPrincipals != nil {
				if diff := cmp.Diff(tt.wantDenyPrincipals, principalsOf(deny)); diff != "" {
					t.Errorf("DENY principals (-want +got):\n%s", diff)
				}
			}
			if tt.parity {
				if diff := cmp.Diff(sidecar[rbacpb.RBAC_DENY], deny, protocmp.Transform()); diff != "" {
					t.Errorf("DENY differs from sidecar (-sidecar +grpc):\n%s", diff)
				}
				if diff := cmp.Diff(sidecar[rbacpb.RBAC_ALLOW], allow, protocmp.Transform()); diff != "" {
					t.Errorf("ALLOW differs from sidecar (-sidecar +grpc):\n%s", diff)
				}
			}
		})
	}
}

// callWithAuthz starts an in-process istiod with cfgs, a grpc-go xDS server and a grpc-go xDS
// client, and makes one plaintext Echo call with the given "echo" header.
func callWithAuthz(t *testing.T, svc string, cfgs []config.Config, hdr string) error {
	t.Helper()
	ds := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{
		Configs:         cfgs,
		ListenerBuilder: func() (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") },
	})
	lis, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	_, ports, _ := net.SplitHostPort(lis.Addr().String())
	port, _ := strconv.Atoi(ports)
	addAuthzService(ds.MemRegistry, svc, port)
	_, xdsPorts, _ := net.SplitHostPort(ds.Listener.Addr().String())
	xdsPort, _ := strconv.Atoi(xdsPorts)
	addIstiod(ds.MemRegistry, xdsPort)
	ds.Discovery.ConfigUpdate(&model.PushRequest{Forced: true})

	screds, err := xdscreds.NewServerCredentials(xdscreds.ServerOptions{FallbackCreds: insecure.NewCredentials()})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := xdsgrpc.NewGRPCServer(grpc.Creds(screds),
		xdsgrpc.BootstrapContentsForTesting(GRPCBootstrap(svc, authzNS, "127.0.1.1", xdsPort)))
	if err != nil {
		t.Fatal(err)
	}
	echoproto.RegisterEchoTestServiceServer(srv, &endpoint.EchoGrpcHandler{
		Config: endpoint.Config{Port: &common.Port{Port: port}, ReportRequest: func() {}},
	})
	go func() {
		if err := srv.Serve(lis); err != nil {
			log.Error(err)
		}
	}()
	t.Cleanup(srv.Stop)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ccreds, _ := xdscreds.NewClientCredentials(xdscreds.ClientOptions{FallbackCreds: insecure.NewCredentials()})
	conn, err := grpc.DialContext(ctx, fmt.Sprintf("xds:///%s.%s.svc.cluster.local:%d", svc, authzNS, port),
		grpc.WithTransportCredentials(ccreds), grpc.WithBlock(), grpc.WithResolvers(resolverForTest(t, xdsPort, "clientns")))
	if err != nil {
		t.Fatal("dial: ", err)
	}
	defer conn.Close()
	out := context.Background()
	if hdr != "" {
		out = metadata.NewOutgoingContext(out, metadata.New(map[string]string{"echo": hdr}))
	}
	rctx, rcancel := context.WithTimeout(out, 10*time.Second)
	defer rcancel()
	_, err = echoproto.NewEchoTestServiceClient(conn).Echo(rctx, &echoproto.EchoRequest{Message: "hello"})
	return err
}

func TestRBACEnforcement(t *testing.T) {
	cases := []struct {
		name string
		cfgs []config.Config
		hdr  string
		want codes.Code
		// Sets PILOT_PROXYLESS_GRPC_IGNORE_CUSTOM_AUTHZ.
		ignoreCustom bool
	}{
		{name: "allow with no rules denies", cfgs: []config.Config{allowNothing}, want: codes.PermissionDenied},
		{name: "allow rule match is allowed", cfgs: []config.Config{allowNothing, allowHeader}, hdr: "allow", want: codes.OK},
		{name: "allow rule no match is denied", cfgs: []config.Config{allowNothing, allowHeader}, hdr: "other", want: codes.PermissionDenied},
		{
			name: "dry-run allow with no rules is allowed",
			cfgs: []config.Config{authzPolicy("allow-nothing", "istio-system", security.AuthorizationPolicy_ALLOW, true)},
			want: codes.OK,
		},
		{name: "deny with no rules is allowed", cfgs: []config.Config{denyNothing}, want: codes.OK},
		{name: "deny rule match is denied", cfgs: []config.Config{denyHeader}, hdr: "block", want: codes.PermissionDenied},
		{
			name: "dry-run deny rule match is allowed",
			cfgs: []config.Config{authzPolicy("deny-header", authzNS, security.AuthorizationPolicy_DENY, true, headerRule("block"))},
			hdr:  "block",
			want: codes.OK,
		},
		{name: "audit rule match is allowed", cfgs: []config.Config{auditHeader}, hdr: "block", want: codes.OK},
		{name: "custom rule match is denied", cfgs: []config.Config{customHeader}, hdr: "ext", want: codes.PermissionDenied},
		{name: "custom rule no match is allowed", cfgs: []config.Config{customHeader}, hdr: "other", want: codes.OK},
		{
			name: "dry-run custom rule match is allowed",
			cfgs: []config.Config{authzPolicy("custom-header", authzNS, security.AuthorizationPolicy_CUSTOM, true, headerRule("ext"))},
			hdr:  "ext",
			want: codes.OK,
		},
		{
			name:         "custom rule match is allowed with the opt-out",
			cfgs:         []config.Config{customHeader},
			hdr:          "ext",
			want:         codes.OK,
			ignoreCustom: true,
		},
		{
			name:         "deny rule match is still denied with the opt-out",
			cfgs:         []config.Config{customHeader, denyHeader},
			hdr:          "block",
			want:         codes.PermissionDenied,
			ignoreCustom: true,
		},
		{
			name:         "dry-run custom rule match is allowed with the opt-out",
			cfgs:         []config.Config{authzPolicy("custom-header", authzNS, security.AuthorizationPolicy_CUSTOM, true, headerRule("ext"))},
			hdr:          "ext",
			want:         codes.OK,
			ignoreCustom: true,
		},
	}
	for i, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			test.SetForTest(t, &features.ProxylessGRPCIgnoreCustomAuthz, tt.ignoreCustom)
			err := callWithAuthz(t, fmt.Sprintf("echo-authz-%d", i), tt.cfgs, tt.hdr)
			if got := status.Code(err); got != tt.want {
				t.Errorf("got %v (%v), want %v", got, err, tt.want)
			}
		})
	}
}
