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

package model

import (
	"fmt"
	"testing"

	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model/credentials"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/protocol"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/spiffe"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/sets"
)

const (
	AllowedNamespace    = "allowed-ns"
	NotAllowedNamespace = "not-allowed-ns"
)

func TestGatewayBackendClientCredentialSelection(t *testing.T) {
	const client = "kubernetes-gateway://ns/client"
	gateway := func(parent, credential string) gatewayWithInstances {
		return gatewayWithInstances{
			gateway: config.Config{
				Meta: config.Meta{Namespace: "ns", Annotations: map[string]string{constants.InternalParentNames: parent}},
				Spec: &networking.Gateway{},
			},
			clientCertificateRef: credential,
		}
	}
	a := gateway("Gateway/edge/http.ns", client)
	b := gateway("Gateway/edge/https.ns", client)
	listenerSet := gateway("ListenerSet/listeners/http.tenant", client)
	listenerSet.gateway.Namespace = "tenant"
	listenerSet.gateway.Annotations[constants.InternalGatewayParent] = "ns/edge"
	listenerSet.gateway.Annotations[constants.InternalParentNamespace] = "ns"
	for _, tt := range []struct {
		name     string
		gateways []gatewayWithInstances
		want     string
	}{
		{"no Gateways", nil, ""},
		{"no credential requested", []gatewayWithInstances{gateway("Gateway/edge/http.ns", ""), gateway("", "")}, ""},
		{"one parent with multiple listeners and ListenerSet", []gatewayWithInstances{a, b, listenerSet}, client},
		{"different parents sharing a Secret", []gatewayWithInstances{a, gateway("Gateway/other/http.ns", client)}, credentials.InvalidSecretTypeURI},
		{"same parent name in another namespace", []gatewayWithInstances{a, gateway("Gateway/edge/http.other", client)}, credentials.InvalidSecretTypeURI},
		{"inconsistent credentials", []gatewayWithInstances{a, gateway("Gateway/edge/https.ns", "kubernetes-gateway://ns/other")}, credentials.InvalidSecretTypeURI},
		{"credential followed by none", []gatewayWithInstances{a, gateway("Gateway/edge/https.ns", "")}, credentials.InvalidSecretTypeURI},
		{"none followed by credential", []gatewayWithInstances{gateway("Gateway/edge/https.ns", ""), a}, credentials.InvalidSecretTypeURI},
		{"native Gateway mixed in", []gatewayWithInstances{a, gateway("", "")}, credentials.InvalidSecretTypeURI},
		{"invalid reference retained", []gatewayWithInstances{gateway("Gateway/edge/http.ns", credentials.InvalidSecretTypeURI)}, credentials.InvalidSecretTypeURI},
	} {
		t.Run(tt.name, func(t *testing.T) {
			merged := mergeGateways(tt.gateways, &Proxy{
				Type: Router, VerifiedIdentity: &spiffe.Identity{Namespace: "ns", ServiceAccount: "sa"},
			}, makePushContext())
			assert.Equal(t, merged.BackendClientCredential, tt.want)
			wantReferences := sets.New[string]()
			if tt.want == client {
				wantReferences.Insert(client)
			}
			assert.Equal(t, merged.VerifiedCertificateReferences, wantReferences)
		})
	}
}

type backendClientGrantController struct {
	FakeController
	secretAllowed func(config.GroupVersionKind, string, string) bool
}

func (c backendClientGrantController) SecretAllowed(kind config.GroupVersionKind, resource, namespace string) bool {
	return c.secretAllowed(kind, resource, namespace)
}

func TestGatewayBackendClientCredentialAuthorization(t *testing.T) {
	const (
		local  = "kubernetes-gateway://ns/client"
		remote = "kubernetes-gateway://certs/client"
	)
	identity := &spiffe.Identity{Namespace: "ns", ServiceAccount: "sa"}
	for _, tt := range []struct {
		name        string
		credential  string
		identity    *spiffe.Identity
		unmanaged   bool
		listenerSet bool
		parent      string
		grant       bool
		wantAllowed bool
		wantGrant   bool
	}{
		{name: "same namespace", credential: local, identity: identity, wantAllowed: true},
		{name: "unverified proxy", credential: local},
		{name: "wrong service account", credential: local, identity: &spiffe.Identity{Namespace: "ns", ServiceAccount: "other"}},
		{name: "wrong proxy namespace", credential: remote, identity: &spiffe.Identity{Namespace: "other", ServiceAccount: "sa"}, grant: true},
		{name: "unmanaged Gateway", credential: local, identity: &spiffe.Identity{Namespace: "ns", ServiceAccount: "other"}, unmanaged: true, wantAllowed: true},
		{name: "parent namespace differs from proxy", credential: remote, identity: identity, parent: "other/edge", grant: true},
		{name: "cross namespace allowed", credential: remote, identity: identity, grant: true, wantAllowed: true, wantGrant: true},
		{name: "cross namespace denied", credential: remote, identity: identity, wantGrant: true},
		{name: "ListenerSet uses parent namespace", credential: local, identity: identity, listenerSet: true, wantAllowed: true},
		{name: "ListenerSet grant uses Gateway parent", credential: remote, identity: identity, listenerSet: true, grant: true, wantAllowed: true, wantGrant: true},
		{name: "invalid reference", credential: credentials.InvalidSecretTypeURI, identity: identity},
		{name: "unsupported credential type", credential: "kubernetes://client", identity: identity},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gw := makeConfig("edge", "ns", "*", "http", "HTTP", 80, "gateway", "", networking.ServerTLSSettings_SIMPLE, nil, "sa")
			gw.Spec.(*networking.Gateway).Servers[0].Tls = nil
			gw.Annotations[constants.InternalParentNames] = "Gateway/edge/http.ns"
			if tt.unmanaged {
				gw.Annotations[constants.InternalServiceAccount] = ""
			}
			if tt.listenerSet {
				gw.Namespace = "tenant"
				gw.Annotations[constants.InternalParentNames] = "ListenerSet/listeners/http.tenant"
				gw.Annotations[constants.InternalParentNamespace] = "ns"
				gw.Annotations[constants.InternalGatewayParent] = "ns/edge"
			}
			if tt.parent != "" {
				gw.Annotations[constants.InternalGatewayParent] = tt.parent
			}
			grantChecked := false
			push := &PushContext{GatewayAPIController: backendClientGrantController{
				secretAllowed: func(kind config.GroupVersionKind, resource, namespace string) bool {
					grantChecked = true
					assert.Equal(t, kind, gvk.KubernetesGateway)
					assert.Equal(t, namespace, "ns")
					assert.Equal(t, resource, remote)
					return tt.grant
				},
			}}
			merged := mergeGateways([]gatewayWithInstances{{
				gateway: gw, legacyGatewaySelector: true, clientCertificateRef: tt.credential,
			}}, &Proxy{Type: Router, VerifiedIdentity: tt.identity}, push)
			want := sets.New[string]()
			if tt.wantAllowed {
				want.Insert(tt.credential)
			}
			assert.Equal(t, merged.VerifiedCertificateReferences, want)
			assert.Equal(t, grantChecked, tt.wantGrant)
		})
	}
}

// nolint lll
func TestMergeGateways(t *testing.T) {
	gwHTTPFoo := makeConfig("foo1", "not-default", "foo.bar.com", "name1", "http", 7, "ingressgateway", "", networking.ServerTLSSettings_SIMPLE, []string{}, "sa")
	gwHTTPbar := makeConfig("bar1", "not-default", "bar.foo.com", "bname1", "http", 7, "ingressgateway", "", networking.ServerTLSSettings_SIMPLE, []string{}, "sa")
	gwHTTPlocalbar := makeConfig("lcoalbar1", "not-default", "localbar.foo.com", "bname1", "http", 7, "ingressgateway", "127.0.0.1", networking.ServerTLSSettings_SIMPLE, []string{}, "sa")
	gwHTTP2Wildcard := makeConfig("foo5", "not-default", "*", "name5", "http2", 8, "ingressgateway", "", networking.ServerTLSSettings_SIMPLE, []string{}, "sa")
	gwHTTPWildcard := makeConfig("foo3", "not-default", "*", "name3", "http", 8, "ingressgateway", "", networking.ServerTLSSettings_SIMPLE, []string{}, "sa")
	gwTCPWildcard := makeConfig("foo4", "not-default-2", "*", "name4", "tcp", 8, "ingressgateway", "", networking.ServerTLSSettings_SIMPLE, []string{}, "sa")

	gwHTTPWildcardAlternate := makeConfig("foo2", "not-default", "*", "name2", "http", 7, "ingressgateway2", "", networking.ServerTLSSettings_SIMPLE, []string{}, "sa")

	gwSimple := makeConfig("foo-simple", "not-default-2", "*.example.com", "https", "HTTPS", 443, "ingressgateway", "", networking.ServerTLSSettings_SIMPLE, []string{}, "sa")
	gwPassthrough := makeConfig("foo-passthrough", "not-default-2", "foo.example.com", "tls-foo", "TLS", 443, "ingressgateway", "", networking.ServerTLSSettings_PASSTHROUGH, []string{}, "sa")

	gwSimpleCred := makeConfig("foo1", "ns", "foo.bar.com", "name1", "http", 7, "ingressgateway", "", networking.ServerTLSSettings_SIMPLE, []string{"kubernetes-gateway://ns/foo"}, "sa")
	gwSimpleMultipleCreds := makeConfig("foo1", "ns", "foo.bar.com", "name1", "http", 7, "ingressgateway", "", networking.ServerTLSSettings_SIMPLE, []string{"kubernetes-gateway://ns/foo", "kubernetes-gateway://ns/bar"}, "sa")
	gwMutualCred := makeConfig("foo1", "ns", "foo.bar.com", "name1", "http", 7, "ingressgateway", "", networking.ServerTLSSettings_MUTUAL, []string{"kubernetes-gateway://ns/foo"}, "sa")
	gwSimpleCredInAllowedNS := makeConfig("foo1", "ns", "foo.bar.com", "name1", "http", 7, "ingressgateway", "", networking.ServerTLSSettings_SIMPLE, []string{fmt.Sprintf("kubernetes-gateway://%s/foo", AllowedNamespace)}, "sa")
	// If no SA annotation, then the SA name shouldn't matter
	gwSimpleCredInAllowedNSNoSA := makeConfig("foo1", "ns", "foo.bar.com", "name1", "http", 7, "ingressgateway", "", networking.ServerTLSSettings_SIMPLE, []string{fmt.Sprintf("kubernetes-gateway://%s/foo", AllowedNamespace)}, "")
	gwSimpleCredInNotAllowedNS := makeConfig("foo1", "ns", "foo.bar.com", "name1", "http", 7, "ingressgateway", "", networking.ServerTLSSettings_SIMPLE, []string{fmt.Sprintf("kubernetes-gateway://%s/foo", NotAllowedNamespace)}, "sa")
	gwMutualCredInAllowedNS := makeConfig("foo1", "ns", "foo.bar.com", "name1", "http", 7, "ingressgateway", "", networking.ServerTLSSettings_MUTUAL, []string{fmt.Sprintf("kubernetes-gateway://%s/foo", AllowedNamespace)}, "sa")
	gwMutualCredInNotAllowedNS := makeConfig("foo1", "ns", "foo.bar.com", "name1", "http", 7, "ingressgateway", "", networking.ServerTLSSettings_MUTUAL, []string{fmt.Sprintf("kubernetes-gateway://%s/foo", NotAllowedNamespace)}, "sa")
	// Even if we allow any SA name, we still should do namespace checks
	gwMutualCredInNotAllowedNSNoSA := makeConfig("foo1", "ns", "foo.bar.com", "name1", "http", 7, "ingressgateway", "", networking.ServerTLSSettings_MUTUAL, []string{fmt.Sprintf("kubernetes-gateway://%s/foo", NotAllowedNamespace)}, "")
	// OPTIONAL_MUTUAL must authorize the -cacert resource just like MUTUAL, otherwise the validation context is never allowed via SDS.
	gwOptionalMutualCredInAllowedNS := makeConfig("foo1", "ns", "foo.bar.com", "name1", "http", 7, "ingressgateway", "", networking.ServerTLSSettings_OPTIONAL_MUTUAL, []string{fmt.Sprintf("kubernetes-gateway://%s/foo", AllowedNamespace)}, "sa")

	proxyNoInput := makeProxy(func() *spiffe.Identity { return nil })
	proxyIdentity := makeProxy(func() *spiffe.Identity {
		identity, _ := spiffe.ParseIdentity("spiffe://td/ns/ns/sa/sa")
		return &identity
	})
	otherProxyIdentity := makeProxy(func() *spiffe.Identity {
		identity, _ := spiffe.ParseIdentity("spiffe://td/ns/ns/sa/other-sa")
		return &identity
	})
	// ListenerSet-derived config with unmanaged parent Gateway: InternalServiceAccount is empty, any SA is accepted.
	makeListenerSetConfig := func(certName string) config.Config {
		return config.Config{
			Meta: config.Meta{
				Name:      "ls1",
				Namespace: "tenant",
				Annotations: map[string]string{
					constants.InternalServiceAccount:  "",
					constants.InternalParentNames:     "ListenerSet/ls1/https.tenant",
					constants.InternalParentNamespace: "ns",
				},
			},
			Spec: &networking.Gateway{
				Servers: []*networking.Server{{
					Hosts: []string{"foo.example.com"},
					Port:  &networking.Port{Name: "https", Number: 443, Protocol: "HTTPS"},
					Tls:   makeTLSSettings(networking.ServerTLSSettings_SIMPLE, []string{certName}),
				}},
			},
		}
	}
	gwListenerSetCredSameNS := makeListenerSetConfig("kubernetes-gateway://tenant/foo")
	gwListenerSetCredCrossNSAllowed := makeListenerSetConfig(fmt.Sprintf("kubernetes-gateway://%s/foo", AllowedNamespace))
	gwListenerSetCredCrossNSNotAllowed := makeListenerSetConfig(fmt.Sprintf("kubernetes-gateway://%s/foo", NotAllowedNamespace))

	// Configs with an explicit frontend mTLS CA credential (CaCertCredentialName already includes -cacert suffix).
	gwMutualWithCaCertCredSameNS := makeConfigWithCaCert("foo1", "ns", "foo.bar.com", "name1", "http", 7, "ingressgateway",
		networking.ServerTLSSettings_MUTUAL, "kubernetes-gateway://ns/server-cert", "kubernetes-gateway://ns/client-ca-cacert", "sa")
	gwMutualWithCaCertCredAllowedNS := makeConfigWithCaCert("foo1", "ns", "foo.bar.com", "name1", "http", 7, "ingressgateway",
		networking.ServerTLSSettings_MUTUAL,
		fmt.Sprintf("kubernetes-gateway://%s/server-cert", AllowedNamespace),
		fmt.Sprintf("kubernetes-gateway://%s/client-ca-cacert", AllowedNamespace), "sa")
	gwMutualWithCaCertCredNotAllowedNS := makeConfigWithCaCert("foo1", "ns", "foo.bar.com", "name1", "http", 7, "ingressgateway",
		networking.ServerTLSSettings_MUTUAL,
		fmt.Sprintf("kubernetes-gateway://%s/server-cert", NotAllowedNamespace),
		fmt.Sprintf("kubernetes-gateway://%s/client-ca-cacert", NotAllowedNamespace), "sa")

	// TODO(ramaraochavali): Add more test cases here.
	tests := []struct {
		name               string
		gwConfig           []config.Config
		proxy              *Proxy
		mergedServersNum   int
		serverNum          int
		serversForRouteNum map[string]int
		gatewaysNum        int
		verifiedCertNum    int
	}{
		{
			"single-server-config",
			[]config.Config{gwHTTPFoo},
			proxyNoInput,
			1,
			1,
			map[string]int{"http.7": 1},
			1,
			0,
		},
		{
			"two servers on the same port",
			[]config.Config{gwHTTPFoo, gwHTTPbar},
			proxyNoInput,
			1,
			2,
			map[string]int{"http.7": 2},
			2,
			0,
		},
		{
			"two servers on the same port with different bind",
			[]config.Config{gwHTTPbar, gwHTTPlocalbar},
			proxyNoInput,
			2,
			2,
			map[string]int{"http.7": 1, "http.7.127.0.0.1": 1},
			2,
			0,
		},
		{
			"same-server-config",
			[]config.Config{gwHTTPFoo, gwHTTPWildcardAlternate},
			proxyNoInput,
			1,
			2,
			map[string]int{"http.7": 2},
			2,
			0,
		},
		{
			"multi-server-config",
			[]config.Config{gwHTTPFoo, gwHTTPWildcardAlternate, gwHTTPWildcard},
			proxyNoInput,
			2,
			3,
			map[string]int{"http.7": 2, "http.8": 1},
			3,
			0,
		},
		{
			"http-tcp-wildcard-server-config",
			[]config.Config{gwHTTPFoo, gwTCPWildcard},
			proxyNoInput,
			2,
			2,
			map[string]int{"http.7": 1},
			2,
			0,
		},
		{
			"tcp-http-server-config",
			[]config.Config{gwTCPWildcard, gwHTTPWildcard},
			proxyNoInput,
			1,
			1,
			map[string]int{},
			2,
			0,
		},
		{
			"tcp-tcp-server-config",
			[]config.Config{gwHTTPWildcard, gwTCPWildcard}, // order matters
			proxyNoInput,
			1,
			1,
			map[string]int{"http.8": 1},
			2,
			0,
		},
		{
			"http-http2-server-config",
			[]config.Config{gwHTTPWildcard, gwHTTP2Wildcard},
			proxyNoInput,
			1,
			1,
			// http and http2 both present
			map[string]int{"http.8": 1},
			2,
			0,
		},
		{
			"simple-passthrough",
			[]config.Config{gwSimple, gwPassthrough},
			proxyNoInput,
			2,
			2,
			map[string]int{"https.443.https.foo-simple.not-default-2": 1},
			2,
			0,
		},
		{
			"simple-cred",
			[]config.Config{gwSimpleCred},
			proxyIdentity,
			1,
			1,
			map[string]int{"http.7": 1},
			1,
			1,
		},
		{
			"mutual-cred",
			[]config.Config{gwMutualCred},
			proxyIdentity,
			1,
			1,
			map[string]int{"http.7": 1},
			1,
			2,
		},
		{
			"simple-cred-in-allowed-ns",
			[]config.Config{gwSimpleCredInAllowedNS},
			proxyIdentity,
			1,
			1,
			map[string]int{"http.7": 1},
			1,
			1,
		},
		{
			"simple-cred-in-allowed-ns-no-sa",
			[]config.Config{gwSimpleCredInAllowedNSNoSA},
			proxyIdentity,
			1,
			1,
			map[string]int{"http.7": 1},
			1,
			1,
		},
		{
			"simple-cred-in-not-allowed-ns",
			[]config.Config{gwSimpleCredInNotAllowedNS},
			proxyIdentity,
			1,
			1,
			map[string]int{"http.7": 1},
			1,
			0,
		},
		{
			"mutual-cred-in-allowed-ns",
			[]config.Config{gwMutualCredInAllowedNS},
			proxyIdentity,
			1,
			1,
			map[string]int{"http.7": 1},
			1,
			2,
		},
		{
			"optional-mutual-cred-in-allowed-ns",
			[]config.Config{gwOptionalMutualCredInAllowedNS},
			proxyIdentity,
			1,
			1,
			map[string]int{"http.7": 1},
			1,
			2,
		},
		{
			"mutual-cred-in-not-allowed-ns",
			[]config.Config{gwMutualCredInNotAllowedNS},
			proxyIdentity,
			1,
			1,
			map[string]int{"http.7": 1},
			1,
			0,
		},
		{
			"mutual-cred-in-not-allowed-ns-no-sa",
			[]config.Config{gwMutualCredInNotAllowedNSNoSA},
			proxyIdentity,
			1,
			1,
			map[string]int{"http.7": 1},
			1,
			0,
		},
		{
			"invalid-request-same-ns-wrong-sa",
			[]config.Config{gwSimpleCredInAllowedNS},
			otherProxyIdentity,
			1,
			1,
			map[string]int{"http.7": 1},
			1,
			0,
		},
		{
			"multiple-creds",
			[]config.Config{gwSimpleMultipleCreds},
			proxyIdentity,
			1,
			1,
			map[string]int{"http.7": 1},
			1,
			2,
		},
		{
			"listenerset-cert-same-ns",
			[]config.Config{gwListenerSetCredSameNS},
			proxyIdentity,
			1,
			1,
			map[string]int{"https.443.https.ls1.tenant": 1},
			1,
			1,
		},
		{
			"listenerset-cert-cross-ns-allowed",
			[]config.Config{gwListenerSetCredCrossNSAllowed},
			proxyIdentity,
			1,
			1,
			map[string]int{"https.443.https.ls1.tenant": 1},
			1,
			1,
		},
		{
			"listenerset-cert-cross-ns-not-allowed",
			[]config.Config{gwListenerSetCredCrossNSNotAllowed},
			proxyIdentity,
			1,
			1,
			map[string]int{"https.443.https.ls1.tenant": 1},
			1,
			0,
		},
		{
			"mutual-with-explicit-ca-cert-cred-same-ns",
			[]config.Config{gwMutualWithCaCertCredSameNS},
			proxyIdentity,
			1,
			1,
			map[string]int{"http.7": 1},
			1,
			3,
		},
		{
			"mutual-with-explicit-ca-cert-cred-allowed-ns",
			[]config.Config{gwMutualWithCaCertCredAllowedNS},
			proxyIdentity,
			1,
			1,
			map[string]int{"http.7": 1},
			1,
			3,
		},
		{
			"mutual-with-explicit-ca-cert-cred-not-allowed-ns",
			[]config.Config{gwMutualWithCaCertCredNotAllowedNS},
			proxyIdentity,
			1,
			1,
			map[string]int{"http.7": 1},
			1,
			0,
		},
	}

	// Exact-set assertions for the CaCertCredentialName test cases only.
	caCertExpected := map[string]sets.Set[string]{
		"mutual-with-explicit-ca-cert-cred-same-ns": sets.New(
			"kubernetes-gateway://ns/server-cert",
			"kubernetes-gateway://ns/server-cert-cacert",
			"kubernetes-gateway://ns/client-ca-cacert",
		),
		"mutual-with-explicit-ca-cert-cred-allowed-ns": sets.New(
			"kubernetes-gateway://"+AllowedNamespace+"/server-cert",
			"kubernetes-gateway://"+AllowedNamespace+"/server-cert-cacert",
			"kubernetes-gateway://"+AllowedNamespace+"/client-ca-cacert",
		),
		"mutual-with-explicit-ca-cert-cred-not-allowed-ns": sets.New[string](),
	}

	for idx, tt := range tests {
		t.Run(fmt.Sprintf("[%d] %s", idx, tt.name), func(t *testing.T) {
			instances := []gatewayWithInstances{}
			for _, c := range tt.gwConfig {
				instances = append(instances, gatewayWithInstances{c, true, nil, ""})
			}
			mgw := mergeGateways(instances, tt.proxy, makePushContext())
			if len(mgw.MergedServers) != tt.mergedServersNum {
				t.Errorf("Incorrect number of merged servers. Expected: %v Got: %d", tt.mergedServersNum, len(mgw.MergedServers))
			}
			if len(mgw.ServersByRouteName) != len(tt.serversForRouteNum) {
				t.Errorf("Incorrect number of routes. Expected: %v Got: %d", len(tt.serversForRouteNum), len(mgw.ServersByRouteName))
			}
			for k, v := range mgw.ServersByRouteName {
				if tt.serversForRouteNum[k] != len(v) {
					t.Errorf("for route %v expected %v servers got %v", k, tt.serversForRouteNum[k], len(v))
				}
			}
			ns := 0
			for _, ms := range mgw.MergedServers {
				ns += len(ms.Servers)
			}
			if ns != tt.serverNum {
				t.Errorf("Incorrect number of total servers. Expected: %v Got: %d", tt.serverNum, ns)
			}
			if len(mgw.GatewayNameForServer) != tt.gatewaysNum {
				t.Errorf("Incorrect number of gateways. Expected: %v Got: %d", tt.gatewaysNum, len(mgw.GatewayNameForServer))
			}
			if mgw.VerifiedCertificateReferences.Len() != tt.verifiedCertNum {
				t.Errorf("Incorrect number of verified certs. Expected: %v Got: %d", tt.verifiedCertNum, mgw.VerifiedCertificateReferences.Len())
			}
			if expected, ok := caCertExpected[tt.name]; ok && !expected.Equals(mgw.VerifiedCertificateReferences) {
				t.Errorf("VerifiedCertificateReferences mismatch for %q: want %v, got %v",
					tt.name, expected, mgw.VerifiedCertificateReferences)
			}
		})
	}
}

func TestMergedGatewayNames(t *testing.T) {
	// Multiple servers from one gateway contribute only one name, and config order
	// must not affect the ordering of the names used for scope and CDS comparisons.
	a := makeConfig("z", "a", "*", "http", "HTTP", 80, "ingressgateway", "", networking.ServerTLSSettings_SIMPLE, nil, "")
	z := makeConfig("a", "z", "*", "http", "HTTP", 80, "ingressgateway", "", networking.ServerTLSSettings_SIMPLE, nil, "")
	a.Spec.(*networking.Gateway).Servers = append(a.Spec.(*networking.Gateway).Servers, &networking.Server{
		Hosts: []string{"*"}, Port: &networking.Port{Number: 81, Name: "http-81", Protocol: "HTTP"},
	})
	invalid := config.Config{
		Meta: config.Meta{Name: "invalid", Namespace: "a"},
		Spec: &networking.Gateway{Servers: []*networking.Server{{Hosts: []string{"*"}}}},
	}
	for _, configs := range [][]config.Config{{z, a, invalid}, {invalid, a, z}} {
		instances := make([]gatewayWithInstances, 0, len(configs))
		for _, cfg := range configs {
			instances = append(instances, gatewayWithInstances{cfg, true, nil, ""})
		}
		merged := mergeGateways(instances, &Proxy{}, makePushContext())
		assert.Equal(t, merged.GatewayNames, []string{"a/z", "z/a"})
		assert.Equal(t, merged.GatewayScopeKey, GatewayScopeKey{Gateways: "a/z,z/a"})
		assert.Equal(t, len(merged.GatewayNameForServer), 3)
	}
}

func TestGetAutoPassthroughSNIHosts(t *testing.T) {
	gateway := config.Config{
		Meta: config.Meta{
			Name:      "gateway",
			Namespace: "istio-system",
		},
		Spec: &networking.Gateway{
			Selector: map[string]string{"istio": "ingressgateway"},
			Servers: []*networking.Server{
				{
					Hosts: []string{"static.example.com"},
					Port:  &networking.Port{Name: "http", Number: 80, Protocol: "HTTP"},
				},
				{
					Hosts: []string{"www.example.com"},
					Port:  &networking.Port{Name: "https", Number: 443, Protocol: "HTTPS"},
					Tls:   &networking.ServerTLSSettings{Mode: networking.ServerTLSSettings_SIMPLE},
				},
				{
					Hosts: []string{"a.apps.svc.cluster.local", "b.apps.svc.cluster.local"},
					Port:  &networking.Port{Name: "tls", Number: 15443, Protocol: "TLS"},
					Tls:   &networking.ServerTLSSettings{Mode: networking.ServerTLSSettings_AUTO_PASSTHROUGH},
				},
			},
		},
	}
	svc := &Service{
		Attributes: ServiceAttributes{
			Labels: map[string]string{},
		},
	}
	gatewayServiceTargets := []ServiceTarget{
		{
			Service: svc,
			Port: ServiceInstancePort{
				ServicePort: &Port{Port: 80},
				TargetPort:  80,
			},
		},
		{
			Service: svc,
			Port: ServiceInstancePort{
				ServicePort: &Port{Port: 443},
				TargetPort:  443,
			},
		},
		{
			Service: svc,
			Port: ServiceInstancePort{
				ServicePort: &Port{Port: 15443},
				TargetPort:  15443,
			},
		},
	}
	instances := []gatewayWithInstances{{gateway: gateway, instances: gatewayServiceTargets}}
	mgw := mergeGateways(instances, &Proxy{}, nil)
	hosts := mgw.GetAutoPassthroughGatewaySNIHosts()
	expectedHosts := sets.Set[string]{}
	expectedHosts.InsertAll("a.apps.svc.cluster.local", "b.apps.svc.cluster.local")
	if !hosts.Equals(expectedHosts) {
		t.Errorf("expected to get: [a.apps.svc.cluster.local,b.apps.svc.cluster.local], got: %s", hosts.String())
	}
}

func TestContainsIstioMutualTLSGatewayServer(t *testing.T) {
	cases := []struct {
		name     string
		protocol string
		mode     networking.ServerTLSSettings_TLSmode
		want     bool
	}{
		{"TLS ISTIO_MUTUAL", "TLS", networking.ServerTLSSettings_ISTIO_MUTUAL, true},
		{"HTTPS ISTIO_MUTUAL", "HTTPS", networking.ServerTLSSettings_ISTIO_MUTUAL, false},
		{"TLS PASSTHROUGH", "TLS", networking.ServerTLSSettings_PASSTHROUGH, false},
		{"HTTPS SIMPLE", "HTTPS", networking.ServerTLSSettings_SIMPLE, false},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			gw := makeConfig("gateway", "istio-system", "*.example.com", "tls", tt.protocol, 443, "egressgateway", "", tt.mode, nil, "sa")
			mgw := mergeGateways([]gatewayWithInstances{{gateway: gw, legacyGatewaySelector: true}}, &Proxy{}, makePushContext())
			assert.Equal(t, mgw.ContainsIstioMutualTLSGatewayServer, tt.want)
		})
	}
}

// TestMergeGatewaysCrossNamespaceCredentialWhenGatewayAPIDisabled is a regression test: when
// PILOT_ENABLE_GATEWAY_API is disabled the GatewayAPIController is nil. A Gateway whose credentialName
// references a Secret in another namespace must not cause a nil pointer dereference in SecretAllowed,
// and the cross-namespace reference must not be treated as verified.
func TestMergeGatewaysCrossNamespaceCredentialWhenGatewayAPIDisabled(t *testing.T) {
	proxy := makeProxy(func() *spiffe.Identity {
		identity, _ := spiffe.ParseIdentity("spiffe://td/ns/ns/sa/sa")
		return &identity
	})
	for _, cred := range []string{
		"other-ns/foo",
		"kubernetes://other-ns/foo",
		fmt.Sprintf("kubernetes-gateway://%s/foo", AllowedNamespace),
	} {
		t.Run(cred, func(t *testing.T) {
			gw := makeConfig("foo1", "ns", "foo.bar.com", "name1", "https", 443, "ingressgateway", "",
				networking.ServerTLSSettings_MUTUAL, []string{cred}, "sa")
			// GatewayAPIController is intentionally left nil (as it is when Gateway API is disabled).
			mgw := mergeGateways([]gatewayWithInstances{{gateway: gw, legacyGatewaySelector: true, instances: nil}}, proxy, &PushContext{})
			if mgw.VerifiedCertificateReferences.Len() != 0 {
				t.Errorf("expected no verified certificate references, got %v", mgw.VerifiedCertificateReferences)
			}
		})
	}
}

// TestMergeGatewaysHttpsFirstBug tests the bug where creating HTTPS server first
// on a port prevents HTTP server from building correct routes on the same port but different bind.
// This follows the existing test naming conventions: foo-*, not-default namespace, example.com hosts, standard ports.
func TestMergeGatewaysHttpsFirstBug(t *testing.T) {
	// Create HTTPS server first (this was causing the bug)
	gwHTTPS := makeConfig("foo-https", "not-default", "*.example.com", "https-port", "HTTPS", 443, "ingressgateway", "10.0.0.1",
		networking.ServerTLSSettings_SIMPLE, []string{}, "sa")

	// Create HTTP server second (this was failing to create proper routes)
	gwHTTP := makeConfig("foo-http", "not-default", "*.example.com", "http-port", "HTTP", 443, "ingressgateway", "10.0.0.2",
		networking.ServerTLSSettings_SIMPLE, []string{}, "sa")

	// Test case 1: HTTPS first, then HTTP (reproduces the bug)
	t.Run("https-first-then-http", func(t *testing.T) {
		gwWithInstances := []gatewayWithInstances{
			{gateway: gwHTTPS, legacyGatewaySelector: true, instances: nil},
			{gateway: gwHTTP, legacyGatewaySelector: true, instances: nil},
		}

		mgw := mergeGateways(gwWithInstances, &Proxy{}, &PushContext{})
		if mgw == nil {
			t.Fatal("mergeGateways returned nil")
		}

		// Should have 2 merged servers (one per bind)
		if len(mgw.MergedServers) != 2 {
			t.Errorf("Expected 2 merged servers, got %d", len(mgw.MergedServers))
		}

		// Should have routes for both HTTPS and HTTP
		httpsRoute := "https.443.https-port.foo-https.not-default.10.0.0.1"
		httpRoute := "http.443.10.0.0.2"

		if _, exists := mgw.ServersByRouteName[httpsRoute]; !exists {
			t.Errorf("HTTPS route %s not found in ServersByRouteName", httpsRoute)
		}

		if _, exists := mgw.ServersByRouteName[httpRoute]; !exists {
			t.Errorf("HTTP route %s not found in ServersByRouteName", httpRoute)
		}

		// Verify that both servers are properly configured
		httpsServerPort := ServerPort{Number: 443, Protocol: "HTTPS", Bind: "10.0.0.1"}
		httpServerPort := ServerPort{Number: 443, Protocol: "HTTP", Bind: "10.0.0.2"}

		if _, exists := mgw.MergedServers[httpsServerPort]; !exists {
			t.Errorf("HTTPS server port not found in MergedServers")
		}

		if _, exists := mgw.MergedServers[httpServerPort]; !exists {
			t.Errorf("HTTP server port not found in MergedServers")
		}
	})

	// Test case 2: HTTP first, then HTTPS (should work without the fix too)
	t.Run("http-first-then-https", func(t *testing.T) {
		gwWithInstances := []gatewayWithInstances{
			{gateway: gwHTTP, legacyGatewaySelector: true, instances: nil},
			{gateway: gwHTTPS, legacyGatewaySelector: true, instances: nil},
		}

		mgw := mergeGateways(gwWithInstances, &Proxy{}, &PushContext{})
		if mgw == nil {
			t.Fatal("mergeGateways returned nil")
		}

		// Should have 2 merged servers
		if len(mgw.MergedServers) != 2 {
			t.Errorf("Expected 2 merged servers, got %d", len(mgw.MergedServers))
		}

		// Should have routes for both HTTP and HTTPS
		httpRoute := "http.443.10.0.0.2"
		httpsRoute := "https.443.https-port.foo-https.not-default.10.0.0.1"

		if _, exists := mgw.ServersByRouteName[httpRoute]; !exists {
			t.Errorf("HTTP route %s not found in ServersByRouteName", httpRoute)
		}

		if _, exists := mgw.ServersByRouteName[httpsRoute]; !exists {
			t.Errorf("HTTPS route %s not found in ServersByRouteName", httpsRoute)
		}
	})
}

func makeInternalConfig(name, namespace, host, sa string) config.Config {
	c := makeConfig(name, namespace, host, "http", "HTTP", 80, "ingressgateway", "",
		networking.ServerTLSSettings_SIMPLE, []string{}, sa)
	c.Meta.Annotations[constants.InternalGatewaySemantics] = constants.GatewaySemanticsGateway
	c.Meta.Synthesized = true
	return c
}

func TestFilterStrictGatewayMerging(t *testing.T) {
	noCreds := []string{}
	tlsSimple := networking.ServerTLSSettings_SIMPLE

	// Istio gateways (no InternalGatewaySemantics annotation)
	istioGwNsA := makeConfig("istio-gw1", "ns-a", "foo.example.com",
		"http", "HTTP", 80, "ingressgateway", "", tlsSimple, noCreds, "sa")
	istioGwNsB := makeConfig("istio-gw2", "ns-b", "bar.example.com",
		"http", "HTTP", 80, "ingressgateway", "", tlsSimple, noCreds, "sa")

	// Managed GatewayAPI gateway (has InternalGatewaySemantics + non-empty service account)
	managedGwapiNsA := makeInternalConfig("gwapi-gw1", "ns-a", "baz.example.com", "sa")

	// Unmanaged GatewayAPI gateway (has InternalGatewaySemantics but empty service account = manual deployment)
	unmanagedGwapiNsB := makeInternalConfig("gwapi-gw2", "ns-b", "qux.example.com", "")

	// Managed GatewayAPI gateway in ns-b
	managedGwapiNsB := makeInternalConfig("gwapi-gw3", "ns-b", "quux.example.com", "sa")

	// Forged: carries the internal annotations (as if persisted by a user in the CRD store) but was not synthesized
	// in-memory, so it must not be treated as a managed Gateway API gateway.
	forgedNsB := makeInternalConfig("forged", "ns-b", "evil.example.com", "sa")
	forgedNsB.Meta.Synthesized = false

	// Listener from a ListenerSet in ns-b attached to the managed GatewayAPI gateway in ns-a
	listenerSetNsB := makeConfig("ls-gw", "ns-b", "corge.example.com",
		"http", "HTTP", 80, "ingressgateway", "", tlsSimple, noCreds, "sa")
	listenerSetNsB.Meta.Annotations[constants.InternalGatewaySemantics] = constants.GatewaySemanticsGateway
	listenerSetNsB.Meta.Annotations[constants.InternalParentNamespace] = "ns-a"
	listenerSetNsB.Meta.Synthesized = true

	toInstances := func(configs ...config.Config) []gatewayWithInstances {
		var out []gatewayWithInstances
		for _, c := range configs {
			out = append(out, gatewayWithInstances{gateway: c, legacyGatewaySelector: true})
		}
		return out
	}

	names := func(instances []gatewayWithInstances) []string {
		var out []string
		for _, gwi := range instances {
			out = append(out, gwi.gateway.Namespace+"/"+gwi.gateway.Name)
		}
		return out
	}

	tests := []struct {
		name     string
		input    []gatewayWithInstances
		expected []string
	}{
		{
			name:     "forged annotations without provenance do not grant managed status",
			input:    toInstances(forgedNsB, istioGwNsA, istioGwNsB),
			expected: []string{"ns-b/forged", "ns-a/istio-gw1", "ns-b/istio-gw2"},
		},
		{
			name:     "forged annotations do not escape namespace filtering when a real managed gwapi exists",
			input:    toInstances(managedGwapiNsA, forgedNsB, istioGwNsA),
			expected: []string{"ns-a/gwapi-gw1", "ns-a/istio-gw1"},
		},
		{
			name:     "no gwapi gateways - no filtering",
			input:    toInstances(istioGwNsA, istioGwNsB),
			expected: []string{"ns-a/istio-gw1", "ns-b/istio-gw2"},
		},
		{
			name:     "only unmanaged gwapi - no filtering",
			input:    toInstances(istioGwNsA, istioGwNsB, unmanagedGwapiNsB),
			expected: []string{"ns-a/istio-gw1", "ns-b/istio-gw2", "ns-b/gwapi-gw2"},
		},
		{
			name:     "managed gwapi in ns-a - keep istio in ns-a, drop istio in ns-b",
			input:    toInstances(managedGwapiNsA, istioGwNsA, istioGwNsB),
			expected: []string{"ns-a/gwapi-gw1", "ns-a/istio-gw1"},
		},
		{
			name:     "managed gwapi in ns-a - keep all gwapi regardless of namespace",
			input:    toInstances(managedGwapiNsA, unmanagedGwapiNsB, istioGwNsA, istioGwNsB),
			expected: []string{"ns-a/gwapi-gw1", "ns-b/gwapi-gw2", "ns-a/istio-gw1"},
		},
		{
			name:     "managed gwapi in both namespaces - keep all",
			input:    toInstances(managedGwapiNsA, managedGwapiNsB, istioGwNsA, istioGwNsB),
			expected: []string{"ns-a/gwapi-gw1", "ns-b/gwapi-gw3", "ns-a/istio-gw1", "ns-b/istio-gw2"},
		},
		{
			name:     "only managed gwapi - keep all",
			input:    toInstances(managedGwapiNsA, managedGwapiNsB),
			expected: []string{"ns-a/gwapi-gw1", "ns-b/gwapi-gw3"},
		},
		{
			name:     "listenerset in ns-b counts as its parent's namespace - drop istio in ns-b",
			input:    toInstances(managedGwapiNsA, listenerSetNsB, istioGwNsA, istioGwNsB),
			expected: []string{"ns-a/gwapi-gw1", "ns-b/ls-gw", "ns-a/istio-gw1"},
		},
		{
			name:     "order does not matter",
			input:    toInstances(istioGwNsB, istioGwNsA, managedGwapiNsA),
			expected: []string{"ns-a/istio-gw1", "ns-a/gwapi-gw1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := filterStrictGatewayMerging(tt.input)
			got := names(result)
			if len(got) != len(tt.expected) {
				t.Fatalf("expected %v gateways, got %v: %v", len(tt.expected), len(got), got)
			}
			expectedSet := sets.New(tt.expected...)
			for _, name := range got {
				if !expectedSet.Contains(name) {
					t.Errorf("unexpected gateway in result: %s", name)
				}
			}
			for _, name := range tt.expected {
				found := false
				for _, g := range got {
					if g == name {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("expected gateway %s not found in result", name)
				}
			}
		})
	}
}

// sa controls which service account names are allowed to get secrets
func makeConfig(name, namespace, host, portName, portProtocol string, portNumber uint32, gw, bind string,
	mode networking.ServerTLSSettings_TLSmode, credNames []string, sa string,
) config.Config {
	c := config.Config{
		Meta: config.Meta{
			Name:      name,
			Namespace: namespace,
			Annotations: map[string]string{
				"internal.istio.io/service-account-name": sa,
			},
		},
		Spec: &networking.Gateway{
			Selector: map[string]string{"istio": gw},
			Servers: []*networking.Server{
				{
					Hosts: []string{host},
					Port:  &networking.Port{Name: portName, Number: portNumber, Protocol: portProtocol},
					Bind:  bind,
					Tls:   makeTLSSettings(mode, credNames),
				},
			},
		},
	}

	return c
}

func makeTLSSettings(mode networking.ServerTLSSettings_TLSmode, credNames []string) *networking.ServerTLSSettings {
	switch len(credNames) {
	case 0:
		return &networking.ServerTLSSettings{Mode: mode, CredentialName: ""}
	case 1:
		return &networking.ServerTLSSettings{Mode: mode, CredentialName: credNames[0]}
	}

	return &networking.ServerTLSSettings{Mode: mode, CredentialNames: credNames}
}

// makeConfigWithCaCert creates a gateway config with an explicit CaCertCredentialName, used to test
// GEP-91 implementation-specific support for caCertificateRefs kind:Secret.
func makeConfigWithCaCert(name, namespace, host, portName, portProtocol string, portNumber uint32, gw string,
	mode networking.ServerTLSSettings_TLSmode, serverCredName, caCertCredName, sa string,
) config.Config {
	return config.Config{
		Meta: config.Meta{
			Name:      name,
			Namespace: namespace,
			Annotations: map[string]string{
				"internal.istio.io/service-account-name": sa,
			},
		},
		Spec: &networking.Gateway{
			Selector: map[string]string{"istio": gw},
			Servers: []*networking.Server{
				{
					Hosts: []string{host},
					Port:  &networking.Port{Name: portName, Number: portNumber, Protocol: portProtocol},
					Tls: &networking.ServerTLSSettings{
						Mode:                 mode,
						CredentialName:       serverCredName,
						CaCertCredentialName: caCertCredName,
					},
				},
			},
		},
	}
}

func makeProxy(fn func() *spiffe.Identity) *Proxy {
	return &Proxy{
		VerifiedIdentity: fn(),
	}
}

func makePushContext() *PushContext {
	return &PushContext{
		GatewayAPIController: FakeController{},
	}
}

func BenchmarkParseGatewayRDSRouteName(b *testing.B) {
	for range b.N {
		ParseGatewayRDSRouteName("https.443.app1.gw1.ns1")
		ParseGatewayRDSRouteName("https.scooby.dooby.doo")
		ParseGatewayRDSRouteName("http.80")
	}
}

func TestParseGatewayRDSRouteName(t *testing.T) {
	type args struct {
		name string
	}
	tests := []struct {
		name           string
		args           args
		wantPortNumber int
		wantPortName   string
		wantGateway    string
	}{
		{
			name:           "invalid rds name",
			args:           args{"https.scooby.dooby.doo"},
			wantPortNumber: 0,
			wantPortName:   "",
			wantGateway:    "",
		},
		{
			name:           "gateway http rds name",
			args:           args{"http.80"},
			wantPortNumber: 80,
			wantPortName:   "",
			wantGateway:    "",
		},
		{
			name:           "https rds name",
			args:           args{"https.443.app1.gw1.ns1"},
			wantPortNumber: 443,
			wantPortName:   "app1",
			wantGateway:    "ns1/gw1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotPortNumber, gotPortName, gotGateway := ParseGatewayRDSRouteName(tt.args.name)
			if gotPortNumber != tt.wantPortNumber {
				t.Errorf("ParseGatewayRDSRouteName() gotPortNumber = %v, want %v", gotPortNumber, tt.wantPortNumber)
			}
			if gotPortName != tt.wantPortName {
				t.Errorf("ParseGatewayRDSRouteName() gotPortName = %v, want %v", gotPortName, tt.wantPortName)
			}
			if gotGateway != tt.wantGateway {
				t.Errorf("ParseGatewayRDSRouteName() gotGateway = %v, want %v", gotGateway, tt.wantGateway)
			}
		})
	}
}

// TestMergeGatewaysPlaintextAfterTLS verifies that a conflicting plaintext server
// does not prevent subsequent compatible TLS servers from being merged.
func TestMergeGatewaysPlaintextAfterTLS(t *testing.T) {
	for _, tlsProtocol := range []string{"HTTPS", "TLS"} {
		for _, translated := range []bool{false, true} {
			for _, differentBind := range []bool{false, true} {
				for _, bind := range []string{"", "10.0.0.1"} {
					t.Run(fmt.Sprintf("%s/translated=%t/differentBind=%t/bind=%q", tlsProtocol, translated, differentBind, bind), func(t *testing.T) {
						tlsPort := uint32(8443)
						var targets []ServiceTarget
						if translated {
							tlsPort = 443
							targets = []ServiceTarget{{
								Service: &Service{},
								Port:    ServiceInstancePort{ServicePort: &Port{Port: 443, Protocol: protocol.HTTPS}, TargetPort: 8443},
							}}
						}
						first := makeConfig("first", "test", "first.example.com", "tls-first", tlsProtocol, tlsPort,
							"egressgateway", bind, networking.ServerTLSSettings_PASSTHROUGH, nil, "")
						last := makeConfig("last", "test", "last.example.com", "tls-last", tlsProtocol, tlsPort,
							"egressgateway", bind, networking.ServerTLSSettings_PASSTHROUGH, nil, "")
						httpBind := bind
						if differentBind {
							httpBind = "10.0.0.2"
						}
						plaintext := makeConfig("plaintext", "test", "http.example.com", "http", "HTTP", 8443,
							"egressgateway", httpBind, networking.ServerTLSSettings_SIMPLE, nil, "")
						plaintext.Spec.(*networking.Gateway).Servers[0].Tls = nil
						gateways := []gatewayWithInstances{
							{gateway: first, legacyGatewaySelector: true, instances: targets},
							{gateway: plaintext, legacyGatewaySelector: true, instances: targets},
							{gateway: last, legacyGatewaySelector: true, instances: targets},
						}
						merged := mergeGateways(gateways, &Proxy{}, &PushContext{})
						tlsKey := ServerPort{Number: 8443, Protocol: tlsProtocol, Bind: bind}
						tlsServers := merged.MergedServers[tlsKey]
						if tlsServers == nil || len(tlsServers.Servers) != 2 {
							t.Fatalf("expected both TLS servers to survive plaintext server, got %v", tlsServers)
						}
						httpKey := ServerPort{Number: 8443, Protocol: "HTTP", Bind: httpBind}
						_, hasHTTP := merged.MergedServers[httpKey]
						if hasHTTP != differentBind {
							t.Errorf("plaintext server present = %t, want %t", hasHTTP, differentBind)
						}
					})
				}
			}
		}
	}
}

func TestMergeGatewaysListenerProtocolConflict(t *testing.T) {
	const port = 8443
	const a, b = "10.0.0.1", "10.0.0.2"
	server := func(name, proto, bind, host string) *networking.Server {
		s := &networking.Server{Port: &networking.Port{Name: name, Protocol: proto, Number: port}, Bind: bind, Hosts: []string{host}}
		if proto == "TLS" {
			s.Tls = &networking.ServerTLSSettings{Mode: networking.ServerTLSSettings_PASSTHROUGH}
		}
		return s
	}
	first := server("first", "TLS", a, "first.example.com")
	last := server("last", "TLS", a, "last.example.com")
	httpA := server("http-a", "HTTP", a, "http.example.com")
	httpB := server("http-b", "HTTP", b, "http.example.com")
	redirect := server("redirect", "HTTP", a, last.Hosts[0])
	redirect.Tls = &networking.ServerTLSSettings{HttpsRedirect: true}
	defaultTLS := server("default-tls", "TLS", "", "default.example.com")
	v4 := server("http4", "HTTP", "0.0.0.0", "http.example.com")
	v6 := server("http6", "HTTP", "::", "http.example.com")
	expandedV6 := server("http6-expanded", "HTTP", "0:0:0:0:0:0:0:0", "http.example.com")

	for _, tt := range []struct {
		name          string
		mode          IPMode
		dualStack     bool
		servers, want []*networking.Server
	}{
		{"interleaved binds", IPv4, false, []*networking.Server{first, httpB, httpA, last}, []*networking.Server{first, httpB, last}},
		{"redirect shares later SNI", IPv4, false, []*networking.Server{first, redirect, last}, []*networking.Server{first, last}},
		{"IPv4 wildcard", IPv4, false, []*networking.Server{defaultTLS, v4}, []*networking.Server{defaultTLS}},
		{"IPv4 wildcard HTTP first", IPv4, false, []*networking.Server{v4, defaultTLS}, []*networking.Server{v4}},
		{"IPv6 wildcard", IPv6, false, []*networking.Server{defaultTLS, v6}, []*networking.Server{defaultTLS}},
		{"expanded IPv6 wildcard", IPv6, false, []*networking.Server{defaultTLS, expandedV6}, []*networking.Server{defaultTLS}},
		{"dual stack secondary", Dual, true, []*networking.Server{defaultTLS, v6}, []*networking.Server{defaultTLS}},
		{"dual stack secondary HTTP first", Dual, true, []*networking.Server{v6, defaultTLS, v4}, []*networking.Server{v6, v4}},
		{"dual stack disabled", Dual, false, []*networking.Server{defaultTLS, v6}, []*networking.Server{defaultTLS, v6}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			test.SetForTest(t, &features.EnableDualStack, tt.dualStack)
			cfg := config.Config{Meta: config.Meta{Name: "gateway", Namespace: "test"}, Spec: &networking.Gateway{Servers: tt.servers}}
			merged := mergeGateways([]gatewayWithInstances{{gateway: cfg, legacyGatewaySelector: true}}, &Proxy{ipMode: tt.mode}, &PushContext{})
			want, got := sets.New[string](), sets.New[string]()
			for _, s := range tt.want {
				want.Insert(s.Port.Name)
			}
			for _, sp := range merged.ServerPorts {
				for _, s := range merged.MergedServers[sp].Servers {
					got.Insert(s.Port.Name)
				}
			}
			assert.Equal(t, sets.SortedList(got), sets.SortedList(want))
			for _, s := range tt.servers {
				_, hasTLSInfo := merged.TLSServerInfo[s]
				assert.Equal(t, hasTLSInfo, want.Contains(s.Port.Name) && s.Tls != nil)
				if s.Port.Protocol == "HTTP" {
					route := gatewayRDSRouteName(s, port, cfg)
					assert.Equal(t, slices.Contains(merged.ServersByRouteName[route], s), want.Contains(s.Port.Name))
				}
			}
		})
	}
}

func TestMergeGatewaysHTTPBindAliases(t *testing.T) {
	const port = 8443
	implicit := &networking.Server{
		Port: &networking.Port{Name: "http-implicit", Protocol: "HTTP", Number: port}, Hosts: []string{"implicit.example.com"},
	}
	explicit := &networking.Server{
		Port: &networking.Port{Name: "http-explicit", Protocol: "HTTP", Number: port},
		Bind: "0.0.0.0", Hosts: []string{"explicit.example.com"},
	}
	for _, tt := range []struct {
		name          string
		mode          IPMode
		dualStack     bool
		first, second *networking.Server
		wantBoth      bool
	}{
		{"implicit first", IPv4, false, implicit, explicit, true},
		{"explicit first", IPv4, false, explicit, implicit, true},
		{"partially overlapping addresses", Dual, true, implicit, explicit, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			test.SetForTest(t, &features.EnableDualStack, tt.dualStack)
			servers := []*networking.Server{tt.first, tt.second}
			cfg := config.Config{Meta: config.Meta{Name: "gateway", Namespace: "test"}, Spec: &networking.Gateway{Servers: servers}}
			merged := mergeGateways([]gatewayWithInstances{{gateway: cfg, legacyGatewaySelector: true}}, &Proxy{ipMode: tt.mode}, &PushContext{})
			want := servers
			if !tt.wantBoth {
				want = servers[:1]
			}
			key := ServerPort{port, "HTTP", tt.first.Bind}
			route := gatewayRDSRouteName(tt.first, port, cfg)
			assert.Equal(t, merged.ServerPorts, []ServerPort{key})
			assert.Equal(t, merged.MergedServers[key], &MergedServers{Servers: want, RouteName: route})
			assert.Equal(t, merged.ServersByRouteName, map[string][]*networking.Server{route: want})
		})
	}
}

func TestMergeGatewaysSNIByAddress(t *testing.T) {
	const port = 8443
	server := func(name, bind string, hosts ...string) *networking.Server {
		return &networking.Server{
			Port: &networking.Port{Name: name, Protocol: "HTTPS", Number: port},
			Bind: bind, Hosts: hosts, Tls: &networking.ServerTLSSettings{Mode: networking.ServerTLSSettings_SIMPLE},
		}
	}
	first := server("first", "10.0.0.1", "first.example.com")
	otherBind := server("other-bind", "10.0.0.2", "first.example.com")
	duplicate := server("duplicate", "10.0.0.1", "first.example.com", "last.example.com")
	last := server("last", "10.0.0.1", "last.example.com")
	cfg := config.Config{Meta: config.Meta{Name: "gateway", Namespace: "test"}, Spec: &networking.Gateway{
		Servers: []*networking.Server{first, otherBind, duplicate, last},
	}}
	merged := mergeGateways([]gatewayWithInstances{{gateway: cfg, legacyGatewaySelector: true}}, &Proxy{ipMode: IPv4}, &PushContext{})
	assert.Equal(t, merged.MergedServers[ServerPort{port, "HTTPS", first.Bind}].Servers, []*networking.Server{first, last})
	assert.Equal(t, merged.MergedServers[ServerPort{port, "HTTPS", otherBind.Bind}].Servers, []*networking.Server{otherBind})
	assert.Equal(t, len(merged.TLSServerInfo), 3)
	assert.Equal(t, len(merged.ServersByRouteName), 3)
}
