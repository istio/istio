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

package xds_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"google.golang.org/protobuf/types/known/durationpb"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	meshconfig "istio.io/api/mesh/v1alpha1"
	credentials "istio.io/istio/pilot/pkg/credentials/kube"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	pilotxds "istio.io/istio/pilot/pkg/xds"
	v3 "istio.io/istio/pilot/pkg/xds/v3"
	"istio.io/istio/pilot/test/xds"
	"istio.io/istio/pilot/test/xdstest"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/maps"
	"istio.io/istio/pkg/monitoring/monitortest"
	"istio.io/istio/pkg/security"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/spiffe"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/env"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/sets"
	xdsserver "istio.io/istio/pkg/xds"
)

func makeSecret(name string, data map[string]string) *corev1.Secret {
	bdata := map[string][]byte{}
	for k, v := range data {
		bdata[k] = []byte(v)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "istio-system",
		},
		Data: bdata,
	}
}

var (
	certDir      = filepath.Join(env.IstioSrc, "./tests/testdata/certs")
	simpleCaCert = makeSecret("ca-only", map[string]string{
		credentials.GenericScrtCaCert: readFile(filepath.Join(certDir, "dns/root-cert.pem")),
	})
	// A secret with -cacert in the suffix, referenced directly in the credential
	trickyCaCert = makeSecret("tricky-cacert", map[string]string{
		credentials.GenericScrtCert:   readFile(filepath.Join(certDir, "dns/cert-chain.pem")),
		credentials.GenericScrtKey:    readFile(filepath.Join(certDir, "dns/key.pem")),
		credentials.GenericScrtCaCert: readFile(filepath.Join(certDir, "dns/root-cert.pem")),
	})
	genericCert = makeSecret("generic", map[string]string{
		credentials.GenericScrtCert: readFile(filepath.Join(certDir, "default/cert-chain.pem")),
		credentials.GenericScrtKey:  readFile(filepath.Join(certDir, "default/key.pem")),
	})
	genericMtlsCert = makeSecret("generic-mtls", map[string]string{
		credentials.GenericScrtCert:   readFile(filepath.Join(certDir, "dns/cert-chain.pem")),
		credentials.GenericScrtKey:    readFile(filepath.Join(certDir, "dns/key.pem")),
		credentials.GenericScrtCaCert: readFile(filepath.Join(certDir, "dns/root-cert.pem")),
	})
	genericMtlsCertCrl = makeSecret("generic-mtls-crl", map[string]string{
		credentials.GenericScrtCert:   readFile(filepath.Join(certDir, "dns/cert-chain.pem")),
		credentials.GenericScrtKey:    readFile(filepath.Join(certDir, "dns/key.pem")),
		credentials.GenericScrtCaCert: readFile(filepath.Join(certDir, "dns/root-cert.pem")),
		credentials.GenericScrtCRL:    readFile(filepath.Join(certDir, "dns/cert-chain.pem")),
	})
	genericMtlsCertSplit = makeSecret("generic-mtls-split", map[string]string{
		credentials.GenericScrtCert: readFile(filepath.Join(certDir, "mountedcerts-client/cert-chain.pem")),
		credentials.GenericScrtKey:  readFile(filepath.Join(certDir, "mountedcerts-client/key.pem")),
	})
	genericMtlsCertSplitCa = makeSecret("generic-mtls-split-cacert", map[string]string{
		credentials.GenericScrtCaCert: readFile(filepath.Join(certDir, "mountedcerts-client/root-cert.pem")),
	})
	// Test secret for bug #58146 - same secret referenced with and without namespace
	bookinfoCert = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "bookinfo-certs",
			Namespace: "bookinfo",
		},
		Data: map[string][]byte{
			credentials.GenericScrtCert: []byte(readFile(filepath.Join(certDir, "default/cert-chain.pem"))),
			credentials.GenericScrtKey:  []byte(readFile(filepath.Join(certDir, "default/key.pem"))),
		},
	}
)

func readFile(name string) string {
	cacert, _ := os.ReadFile(name)
	return string(cacert)
}

func TestGenerateSDS(t *testing.T) {
	type Expected struct {
		Key    string
		Cert   string
		CaCert string
		CaCrl  string
	}
	allResources := []string{
		"kubernetes://generic", "kubernetes://generic-mtls", "kubernetes://generic-mtls-cacert", "kubernetes://ca-only-cacert",
		"kubernetes://generic-mtls-split", "kubernetes://generic-mtls-split-cacert", "kubernetes://generic-mtls-crl",
		"kubernetes://generic-mtls-crl-cacert",
	}
	cases := []struct {
		name                 string
		proxy                *model.Proxy
		resources            []string
		request              *model.PushRequest
		expect               map[string]Expected
		accessReviewResponse func(action k8stesting.Action) (bool, runtime.Object, error)
		objects              []runtime.Object
	}{
		{
			name:      "simple",
			proxy:     &model.Proxy{VerifiedIdentity: &spiffe.Identity{Namespace: "istio-system"}, Type: model.Router},
			resources: []string{"kubernetes://generic"},
			request:   &model.PushRequest{Forced: true},
			expect: map[string]Expected{
				"kubernetes://generic": {
					Key:  string(genericCert.Data[credentials.GenericScrtKey]),
					Cert: string(genericCert.Data[credentials.GenericScrtCert]),
				},
			},
		},
		{
			name:      "sidecar",
			proxy:     &model.Proxy{VerifiedIdentity: &spiffe.Identity{Namespace: "istio-system"}},
			resources: []string{"kubernetes://generic"},
			request:   &model.PushRequest{Forced: true},
			expect: map[string]Expected{
				"kubernetes://generic": {
					Key:  string(genericCert.Data[credentials.GenericScrtKey]),
					Cert: string(genericCert.Data[credentials.GenericScrtCert]),
				},
			},
		},
		{
			name:      "unauthenticated",
			proxy:     &model.Proxy{Type: model.Router},
			resources: []string{"kubernetes://generic"},
			request:   &model.PushRequest{Forced: true},
			expect:    map[string]Expected{},
		},
		{
			name:      "multiple",
			proxy:     &model.Proxy{VerifiedIdentity: &spiffe.Identity{Namespace: "istio-system"}, Type: model.Router},
			resources: allResources,
			request:   &model.PushRequest{Forced: true},
			expect: map[string]Expected{
				"kubernetes://generic": {
					Key:  string(genericCert.Data[credentials.GenericScrtKey]),
					Cert: string(genericCert.Data[credentials.GenericScrtCert]),
				},
				"kubernetes://generic-mtls": {
					Key:  string(genericMtlsCert.Data[credentials.GenericScrtKey]),
					Cert: string(genericMtlsCert.Data[credentials.GenericScrtCert]),
				},
				"kubernetes://ca-only-cacert": {
					CaCert: string(simpleCaCert.Data[credentials.GenericScrtCaCert]),
				},
				"kubernetes://generic-mtls-cacert": {
					CaCert: string(genericMtlsCert.Data[credentials.GenericScrtCaCert]),
				},
				"kubernetes://generic-mtls-split": {
					Key:  string(genericMtlsCertSplit.Data[credentials.GenericScrtKey]),
					Cert: string(genericMtlsCertSplit.Data[credentials.GenericScrtCert]),
				},
				"kubernetes://generic-mtls-split-cacert": {
					CaCert: string(genericMtlsCertSplitCa.Data[credentials.GenericScrtCaCert]),
				},
				"kubernetes://generic-mtls-crl": {
					Key:  string(genericMtlsCertCrl.Data[credentials.GenericScrtKey]),
					Cert: string(genericMtlsCertCrl.Data[credentials.GenericScrtCert]),
				},
				"kubernetes://generic-mtls-crl-cacert": {
					CaCert: string(genericMtlsCertCrl.Data[credentials.GenericScrtCaCert]),
					CaCrl:  string(genericMtlsCertCrl.Data[credentials.GenericScrtCRL]),
				},
			},
		},
		{
			name:      "push with secret updates",
			proxy:     &model.Proxy{VerifiedIdentity: &spiffe.Identity{Namespace: "istio-system"}, Type: model.Router},
			resources: []string{"kubernetes://generic", "kubernetes://generic-mtls", "kubernetes://generic-mtls-cacert"},
			request: &model.PushRequest{ConfigsUpdated: sets.New(model.ConfigKey{
				Kind:      kind.Secret,
				Name:      "generic-mtls",
				Namespace: "istio-system",
			})},
			expect: map[string]Expected{
				"kubernetes://generic-mtls": {
					Key:  string(genericMtlsCert.Data[credentials.GenericScrtKey]),
					Cert: string(genericMtlsCert.Data[credentials.GenericScrtCert]),
				},
				"kubernetes://generic-mtls-cacert": {
					CaCert: string(genericMtlsCert.Data[credentials.GenericScrtCaCert]),
				},
			},
		},
		{
			name:      "incremental push with updates",
			proxy:     &model.Proxy{VerifiedIdentity: &spiffe.Identity{Namespace: "istio-system"}, Type: model.Router},
			resources: allResources,
			request:   &model.PushRequest{ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Secret, Name: "generic", Namespace: "istio-system"})},
			expect: map[string]Expected{
				"kubernetes://generic": {
					Key:  string(genericCert.Data[credentials.GenericScrtKey]),
					Cert: string(genericCert.Data[credentials.GenericScrtCert]),
				},
			},
		},
		{
			name:      "incremental push with updates - mtls",
			proxy:     &model.Proxy{VerifiedIdentity: &spiffe.Identity{Namespace: "istio-system"}, Type: model.Router},
			resources: allResources,
			request: &model.PushRequest{
				ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Secret, Name: "generic-mtls", Namespace: "istio-system"}),
			},
			expect: map[string]Expected{
				"kubernetes://generic-mtls": {
					Key:  string(genericMtlsCert.Data[credentials.GenericScrtKey]),
					Cert: string(genericMtlsCert.Data[credentials.GenericScrtCert]),
				},
				"kubernetes://generic-mtls-cacert": {
					CaCert: string(genericMtlsCert.Data[credentials.GenericScrtCaCert]),
				},
			},
		},
		{
			name:      "incremental push with updates - mtls with crl",
			proxy:     &model.Proxy{VerifiedIdentity: &spiffe.Identity{Namespace: "istio-system"}, Type: model.Router},
			resources: allResources,
			request: &model.PushRequest{
				ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Secret, Name: "generic-mtls-crl", Namespace: "istio-system"}),
			},
			expect: map[string]Expected{
				"kubernetes://generic-mtls-crl": {
					Key:  string(genericMtlsCertCrl.Data[credentials.GenericScrtKey]),
					Cert: string(genericMtlsCertCrl.Data[credentials.GenericScrtCert]),
				},
				"kubernetes://generic-mtls-crl-cacert": {
					CaCert: string(genericMtlsCertCrl.Data[credentials.GenericScrtCaCert]),
					CaCrl:  string(genericMtlsCertCrl.Data[credentials.GenericScrtCRL]),
				},
			},
		},
		{
			name:      "incremental push with updates - mtls split",
			proxy:     &model.Proxy{VerifiedIdentity: &spiffe.Identity{Namespace: "istio-system"}, Type: model.Router},
			resources: allResources,
			request: &model.PushRequest{
				ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Secret, Name: "generic-mtls-split", Namespace: "istio-system"}),
			},
			expect: map[string]Expected{
				"kubernetes://generic-mtls-split": {
					Key:  string(genericMtlsCertSplit.Data[credentials.GenericScrtKey]),
					Cert: string(genericMtlsCertSplit.Data[credentials.GenericScrtCert]),
				},
				"kubernetes://generic-mtls-split-cacert": {
					CaCert: string(genericMtlsCertSplitCa.Data[credentials.GenericScrtCaCert]),
				},
			},
		},
		{
			name:      "incremental push with updates - mtls split ca update",
			proxy:     &model.Proxy{VerifiedIdentity: &spiffe.Identity{Namespace: "istio-system"}, Type: model.Router},
			resources: allResources,
			request: &model.PushRequest{
				ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Secret, Name: "generic-mtls-split-cacert", Namespace: "istio-system"}),
			},
			expect: map[string]Expected{
				"kubernetes://generic-mtls-split": {
					Key:  string(genericMtlsCertSplit.Data[credentials.GenericScrtKey]),
					Cert: string(genericMtlsCertSplit.Data[credentials.GenericScrtCert]),
				},
				"kubernetes://generic-mtls-split-cacert": {
					CaCert: string(genericMtlsCertSplitCa.Data[credentials.GenericScrtCaCert]),
				},
			},
		},
		{
			// If an unknown resource is request, we return all the ones we do know about
			name:      "unknown",
			proxy:     &model.Proxy{VerifiedIdentity: &spiffe.Identity{Namespace: "istio-system"}, Type: model.Router},
			resources: []string{"kubernetes://generic", "foo://invalid", "kubernetes://not-found", "default", "builtin://"},
			request:   &model.PushRequest{Forced: true},
			expect: map[string]Expected{
				"kubernetes://generic": {
					Key:  string(genericCert.Data[credentials.GenericScrtKey]),
					Cert: string(genericCert.Data[credentials.GenericScrtCert]),
				},
			},
		},
		{
			// proxy without authorization
			name:      "unauthorized",
			proxy:     &model.Proxy{VerifiedIdentity: &spiffe.Identity{Namespace: "istio-system"}, Type: model.Router},
			resources: []string{"kubernetes://generic"},
			request:   &model.PushRequest{Forced: true},
			// Should get a response, but it will be empty
			expect: map[string]Expected{},
			accessReviewResponse: func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("not authorized")
			},
		},
		{
			// proxy without authorization -- can get CA certs only
			name:      "partially unauthorized",
			proxy:     &model.Proxy{VerifiedIdentity: &spiffe.Identity{Namespace: "istio-system"}, Type: model.Router},
			resources: allResources,
			request:   &model.PushRequest{Forced: true},
			// Should get a response, but it will be empty
			expect: map[string]Expected{
				"kubernetes://ca-only-cacert": {
					CaCert: string(simpleCaCert.Data[credentials.GenericScrtCaCert]),
				},
				// Note: below are a little strange, since we split a mTLS secret (with 3 parts) into 2 resources
				// We allow only the public part.
				// Ultimately it doesn't matter that we allow this; the client will need both parts to do anything
				"kubernetes://generic-mtls-split-cacert": {
					CaCert: string(genericMtlsCertSplitCa.Data[credentials.GenericScrtCaCert]),
				},
				"kubernetes://generic-mtls-crl-cacert": {
					CaCert: string(genericMtlsCertCrl.Data[credentials.GenericScrtCaCert]),
					CaCrl:  string(genericMtlsCertCrl.Data[credentials.GenericScrtCRL]),
				},
				"kubernetes://generic-mtls-cacert": {
					CaCert: string(genericMtlsCert.Data[credentials.GenericScrtCaCert]),
				},
			},
			accessReviewResponse: func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("not authorized")
			},
		},
		{
			// proxy without authorization -- can get CA certs only.
			// If a credential name is poorly named with a -cacert suffix, we shouldn't let that be accesses
			name:      "tricky cacert name",
			proxy:     &model.Proxy{VerifiedIdentity: &spiffe.Identity{Namespace: "istio-system"}, Type: model.Router},
			resources: []string{"kubernetes://tricky-cacert", "kubernetes://tricky-cacert-cacert"},
			request:   &model.PushRequest{Forced: true},
			expect: map[string]Expected{
				// They should NOT be able to get the private key material
				"kubernetes://tricky-cacert": {
					CaCert: string(trickyCaCert.Data[credentials.GenericScrtCaCert]),
				},
				"kubernetes://tricky-cacert-cacert": {
					CaCert: string(trickyCaCert.Data[credentials.GenericScrtCaCert]),
				},
			},
			objects: []runtime.Object{trickyCaCert},
			accessReviewResponse: func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("not authorized")
			},
		},
		{
			// Regression test for https://github.com/istio/istio/issues/58146
			// Verifies that the same k8s Secret referenced as both `secret-name` and `namespace/secret-name`
			// returns secrets with different resource names, preventing cache key collisions.
			name:      "same secret with and without namespace in resource name",
			proxy:     &model.Proxy{VerifiedIdentity: &spiffe.Identity{Namespace: "bookinfo"}, Type: model.Router},
			resources: []string{"kubernetes://bookinfo-certs", "kubernetes://bookinfo/bookinfo-certs"},
			request:   &model.PushRequest{Forced: true},
			expect: map[string]Expected{
				"kubernetes://bookinfo-certs": {
					Key:  string(bookinfoCert.Data[credentials.GenericScrtKey]),
					Cert: string(bookinfoCert.Data[credentials.GenericScrtCert]),
				},
				"kubernetes://bookinfo/bookinfo-certs": {
					Key:  string(bookinfoCert.Data[credentials.GenericScrtKey]),
					Cert: string(bookinfoCert.Data[credentials.GenericScrtCert]),
				},
			},
			objects: []runtime.Object{bookinfoCert},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if tt.proxy.Metadata == nil {
				tt.proxy.Metadata = &model.NodeMetadata{}
			}
			obj := tt.objects
			if obj == nil {
				// Default set
				obj = []runtime.Object{
					genericCert,
					genericMtlsCert,
					simpleCaCert,
					genericMtlsCertCrl,
					genericMtlsCertSplit,
					genericMtlsCertSplitCa,
				}
			}
			tt.proxy.Metadata.ClusterID = constants.DefaultClusterName
			s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{
				KubernetesObjects: obj,
			})
			cc := s.KubeClient().Kube().(*fake.Clientset)

			cc.Fake.Lock()
			if tt.accessReviewResponse != nil {
				cc.Fake.PrependReactor("create", "subjectaccessreviews", tt.accessReviewResponse)
			} else {
				xds.DisableAuthorizationForSecret(cc)
			}
			cc.Fake.Unlock()

			gen := s.Discovery.Generators[v3.SecretType]
			tt.request.Start = time.Now()
			secrets, _, _ := gen.Generate(s.SetupProxy(tt.proxy), &model.WatchedResource{ResourceNames: sets.New(tt.resources...)}, tt.request)
			raw := xdstest.ExtractTLSSecrets(t, xdsserver.ResourcesToAny(secrets))

			got := map[string]Expected{}
			for _, scrt := range raw {
				got[scrt.Name] = Expected{
					Key:    string(scrt.GetTlsCertificate().GetPrivateKey().GetInlineBytes()),
					Cert:   string(scrt.GetTlsCertificate().GetCertificateChain().GetInlineBytes()),
					CaCert: string(scrt.GetValidationContext().GetTrustedCa().GetInlineBytes()),
					CaCrl:  string(scrt.GetValidationContext().GetCrl().GetInlineBytes()),
				}
			}
			assert.Equal(t, got, tt.expect)
		})
	}
}

// TestCaching ensures we don't have cross-proxy cache generation issues. This is split from TestGenerate
// since it is order dependent.
// Regression test for https://github.com/istio/istio/issues/33368
func TestCaching(t *testing.T) {
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{
		KubernetesObjects: []runtime.Object{genericCert},
		KubeClientModifier: func(c kube.Client) {
			cc := c.Kube().(*fake.Clientset)
			xds.DisableAuthorizationForSecret(cc)
		},
	})
	gen := s.Discovery.Generators[v3.SecretType]

	fullPush := &model.PushRequest{Start: time.Now(), Forced: true}
	istiosystem := &model.Proxy{
		Metadata:         &model.NodeMetadata{ClusterID: constants.DefaultClusterName},
		VerifiedIdentity: &spiffe.Identity{Namespace: "istio-system"},
		Type:             model.Router,
		ConfigNamespace:  "istio-system",
	}
	otherNamespace := &model.Proxy{
		Metadata:         &model.NodeMetadata{ClusterID: constants.DefaultClusterName},
		VerifiedIdentity: &spiffe.Identity{Namespace: "other-namespace"},
		Type:             model.Router,
		ConfigNamespace:  "other-namespace",
	}

	secrets, _, _ := gen.Generate(s.SetupProxy(istiosystem), &model.WatchedResource{ResourceNames: sets.New("kubernetes://generic")}, fullPush)
	raw := xdstest.ExtractTLSSecrets(t, xdsserver.ResourcesToAny(secrets))
	if len(raw) != 1 {
		t.Fatalf("failed to get expected secrets for authorized proxy: %v", raw)
	}

	// We should not get secret returned, even though we are asking for the same one
	secrets, _, _ = gen.Generate(s.SetupProxy(otherNamespace), &model.WatchedResource{ResourceNames: sets.New("kubernetes://generic")}, fullPush)
	raw = xdstest.ExtractTLSSecrets(t, xdsserver.ResourcesToAny(secrets))
	if len(raw) != 0 {
		t.Fatalf("failed to get expected secrets for unauthorized proxy: %v", raw)
	}
}

func TestPrivateKeyProviderProxyConfig(t *testing.T) {
	pkpProxy := &model.Proxy{
		VerifiedIdentity: &spiffe.Identity{Namespace: "istio-system"},
		Type:             model.Router,
		Metadata: &model.NodeMetadata{
			ClusterID: constants.DefaultClusterName,
			ProxyConfig: &model.NodeMetaProxyConfig{
				PrivateKeyProvider: &meshconfig.PrivateKeyProvider{
					Provider: &meshconfig.PrivateKeyProvider_Cryptomb{
						Cryptomb: &meshconfig.PrivateKeyProvider_CryptoMb{
							PollDelay: &durationpb.Duration{
								Seconds: 0,
								Nanos:   10000,
							},
						},
					},
				},
			},
		},
	}
	rawProxy := &model.Proxy{
		VerifiedIdentity: &spiffe.Identity{Namespace: "istio-system"},
		Type:             model.Router,
		Metadata:         &model.NodeMetadata{ClusterID: constants.DefaultClusterName},
	}
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{
		KubernetesObjects: []runtime.Object{genericCert},
		KubeClientModifier: func(c kube.Client) {
			cc := c.Kube().(*fake.Clientset)
			xds.DisableAuthorizationForSecret(cc)
		},
	})
	gen := s.Discovery.Generators[v3.SecretType]
	fullPush := &model.PushRequest{Start: time.Now(), Forced: true}
	secrets, _, _ := gen.Generate(s.SetupProxy(rawProxy), &model.WatchedResource{ResourceNames: sets.New("kubernetes://generic")}, fullPush)
	raw := xdstest.ExtractTLSSecrets(t, xdsserver.ResourcesToAny(secrets))
	for _, scrt := range raw {
		if scrt.GetTlsCertificate().GetPrivateKeyProvider() != nil {
			t.Fatal("expect no private key provider in secret")
		}
	}

	// add private key provider in proxy-config
	secrets, _, _ = gen.Generate(s.SetupProxy(pkpProxy), &model.WatchedResource{ResourceNames: sets.New("kubernetes://generic")}, fullPush)
	raw = xdstest.ExtractTLSSecrets(t, xdsserver.ResourcesToAny(secrets))
	for _, scrt := range raw {
		privateKeyProvider := scrt.GetTlsCertificate().GetPrivateKeyProvider()
		if privateKeyProvider == nil {
			t.Fatal("expect private key provider in secret")
		}
		if privateKeyProvider.GetFallback() {
			t.Fatal("expect fallback for private key provider in secret as false")
		}
	}

	// erase private key provider in proxy-config
	secrets, _, _ = gen.Generate(s.SetupProxy(rawProxy), &model.WatchedResource{ResourceNames: sets.New("kubernetes://generic")}, fullPush)
	raw = xdstest.ExtractTLSSecrets(t, xdsserver.ResourcesToAny(secrets))
	for _, scrt := range raw {
		if scrt.GetTlsCertificate().GetPrivateKeyProvider() != nil {
			t.Fatal("expect no private key provider in secret")
		}
	}
}

func TestScopedCredentialUpdateSkipsAndClearsCache(t *testing.T) {
	test.SetForTest(t, &features.ScopedCredentialPushes, true)
	const ns = "istio-system"
	oldCert := readFile(filepath.Join(certDir, "dns/root-cert.pem"))
	newCert := readFile(filepath.Join(certDir, "mountedcerts-client/root-cert.pem"))

	type Case struct {
		name         string
		configKind   kind.Kind
		makeObject   func(name, cert string) runtime.Object
		resourceName func(name string) string
		update       func(cc *fake.Clientset, obj runtime.Object) error
	}

	cases := []Case{
		{
			name:       "secret",
			configKind: kind.Secret,
			makeObject: func(name, cert string) runtime.Object {
				return makeSecret(name, map[string]string{credentials.GenericScrtCaCert: cert})
			},
			resourceName: func(name string) string { return "kubernetes://" + name + "-cacert" },
			update: func(cc *fake.Clientset, obj runtime.Object) error {
				_, err := cc.CoreV1().Secrets(ns).Update(context.Background(), obj.(*corev1.Secret), metav1.UpdateOptions{})
				return err
			},
		},
		{
			name:       "configmap",
			configKind: kind.ConfigMap,
			makeObject: func(name, cert string) runtime.Object {
				return &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
					Data:       map[string]string{credentials.GenericScrtCaCert: cert},
				}
			},
			resourceName: func(name string) string { return "configmap://" + ns + "/" + name },
			update: func(cc *fake.Clientset, obj runtime.Object) error {
				_, err := cc.CoreV1().ConfigMaps(ns).Update(context.Background(), obj.(*corev1.ConfigMap), metav1.UpdateOptions{})
				return err
			},
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			const (
				rotatedName = "rotated"
				otherName   = "other"
			)
			rotatedObj := tt.makeObject(rotatedName, oldCert)
			otherObj := tt.makeObject(otherName, oldCert)

			s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{
				KubernetesObjects:          []runtime.Object{rotatedObj, otherObj},
				DisableSecretAuthorization: true,
			})

			makeProxy := func(sdsResource string, watchECDS bool) *model.Proxy {
				p := &model.Proxy{
					Type:             model.SidecarProxy,
					ConfigNamespace:  ns,
					VerifiedIdentity: &spiffe.Identity{Namespace: ns},
					Metadata:         &model.NodeMetadata{ClusterID: constants.DefaultClusterName, Namespace: ns},
					WatchedResources: map[string]*model.WatchedResource{},
				}
				p.NewWatchedResource(v3.SecretType, []string{sdsResource})
				if watchECDS {
					p.NewWatchedResource(v3.ExtensionConfigurationType, nil)
				}
				return p
			}
			proxyRotated := makeProxy(tt.resourceName(rotatedName), false)
			proxyOther := makeProxy(tt.resourceName(otherName), false)
			proxyWasm := makeProxy(tt.resourceName(otherName), true)

			gen := s.Discovery.Generators[v3.SecretType]
			getCaCert := func(p *model.Proxy, name string) string {
				t.Helper()
				wr := p.GetWatchedResource(v3.SecretType)
				res, _, err := gen.Generate(p, wr, &model.PushRequest{Forced: true, Start: time.Now(), Push: s.PushContext()})
				assert.NoError(t, err)
				raw := xdstest.ExtractTLSSecrets(t, xdsserver.ResourcesToAny(res))
				scrt, ok := raw[tt.resourceName(name)]
				if !ok {
					t.Fatalf("expected resource %v in response, got %v", tt.resourceName(name), raw)
				}
				return string(scrt.GetValidationContext().GetTrustedCa().GetInlineBytes())
			}

			assert.Equal(t, getCaCert(proxyRotated, rotatedName), oldCert)

			// None of the proxies is connected, so the push for the update is dropped and its cache entries cleared.
			cc := s.KubeClient().Kube().(*fake.Clientset)
			mt := monitortest.New(t)
			assert.NoError(t, tt.update(cc, tt.makeObject(rotatedName, newCert)))
			mt.Assert("pilot_credential_pushes_skipped_total", nil, monitortest.Exactly(1))
			assert.Equal(t, getCaCert(proxyRotated, rotatedName), newCert)

			changeKey := model.ConfigKey{Kind: tt.configKind, Name: rotatedName, Namespace: ns}
			req := &model.PushRequest{ConfigsUpdated: sets.New(changeKey), Push: s.PushContext()}
			_, needsPush := pilotxds.DefaultProxyNeedsPush(proxyRotated, req)
			assert.Equal(t, needsPush, true)
			_, needsPush = pilotxds.DefaultProxyNeedsPush(proxyOther, req)
			assert.Equal(t, needsPush, false)
			_, needsPush = pilotxds.DefaultProxyNeedsPush(proxyWasm, req)
			assert.Equal(t, needsPush, false)

			assert.Equal(t, getCaCert(proxyRotated, rotatedName), newCert)
			assert.Equal(t, getCaCert(proxyOther, otherName), oldCert)
		})
	}
}

func TestScopedSecretPushMatchesSDS(t *testing.T) {
	test.SetForTest(t, &features.ScopedCredentialPushes, true)
	const (
		proxyNS = "istio-system"
		otherNS = "other"
	)
	cert := readFile(filepath.Join(certDir, "dns/cert-chain.pem"))
	key := readFile(filepath.Join(certDir, "dns/key.pem"))
	ca := readFile(filepath.Join(certDir, "dns/root-cert.pem"))

	var objects []runtime.Object
	for _, ns := range []string{proxyNS, otherNS} {
		secret := func(name string, data map[string]string) *corev1.Secret {
			s := makeSecret(name, data)
			s.Namespace = ns
			return s
		}
		objects = append(objects,
			secret("compound", map[string]string{credentials.GenericScrtCert: cert, credentials.GenericScrtKey: key, credentials.GenericScrtCaCert: ca}),
			secret("split", map[string]string{credentials.GenericScrtCert: cert, credentials.GenericScrtKey: key}),
			secret("split-cacert", map[string]string{credentials.GenericScrtCaCert: ca}),
			&corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: ns},
				Data:       map[string]string{credentials.GenericScrtCaCert: ca},
			},
		)
	}
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{
		KubernetesObjects:          objects,
		DisableSecretAuthorization: true,
	})
	gen := s.Discovery.Generators[v3.SecretType]

	names := []string{"compound", "compound-cacert", "split", "split-cacert", "cm", "cm-cacert"}
	var subscriptions []string
	for _, n := range names {
		subscriptions = append(subscriptions, "kubernetes://"+n)
		for _, ns := range []string{proxyNS, otherNS} {
			subscriptions = append(subscriptions,
				"kubernetes://"+ns+"/"+n,
				"kubernetes-gateway://"+ns+"/"+n,
				"configmap://"+ns+"/"+n,
			)
		}
	}
	subscriptions = append(subscriptions, "default", "ROOTCA", "file-cert:/a.pem~/b.pem", "builtin://", "invalid://")

	var updates []model.ConfigKey
	for _, k := range []kind.Kind{kind.Secret, kind.ConfigMap} {
		for _, ns := range []string{proxyNS, otherNS} {
			for _, n := range append(names, "unrelated") {
				updates = append(updates, model.ConfigKey{Kind: k, Name: n, Namespace: ns})
			}
		}
	}

	makeProxy := func(proxyType model.NodeType, sub string) *model.Proxy {
		p := &model.Proxy{
			Type:             proxyType,
			ConfigNamespace:  proxyNS,
			VerifiedIdentity: &spiffe.Identity{Namespace: proxyNS, ServiceAccount: "sa"},
			Metadata:         &model.NodeMetadata{ClusterID: constants.DefaultClusterName, Namespace: proxyNS},
			WatchedResources: map[string]*model.WatchedResource{},
		}
		if proxyType == model.Router {
			p.MergedGateway = &model.MergedGateway{VerifiedCertificateReferences: sets.New(sub)}
		}
		p.NewWatchedResource(v3.SecretType, []string{sub})
		return p
	}
	generate := func(p *model.Proxy, req *model.PushRequest) []string {
		t.Helper()
		res, _, err := gen.Generate(p, p.GetWatchedResource(v3.SecretType), req)
		assert.NoError(t, err)
		return slices.Sort(maps.Keys(xdstest.ExtractTLSSecrets(t, xdsserver.ResourcesToAny(res))))
	}

	generated := 0
	for _, proxyType := range []model.NodeType{model.SidecarProxy, model.Router} {
		for _, sub := range subscriptions {
			proxy := makeProxy(proxyType, sub)
			for _, update := range updates {
				req := &model.PushRequest{ConfigsUpdated: sets.New(update), Push: s.PushContext(), Start: time.Now()}
				want := generate(proxy, req)
				filtered, needsPush := s.Discovery.ProxyNeedsPush(proxy, req)
				if update.Name == "unrelated" && needsPush {
					t.Errorf("%v %q: unexpected push for unrelated update %v", proxyType, sub, update)
				}
				if len(want) == 0 {
					continue
				}
				generated++
				if !needsPush {
					t.Errorf("%v %q: push skipped for %v, but SDS would generate %v", proxyType, sub, update, want)
					continue
				}
				assert.Equal(t, generate(proxy, filtered), want)
			}
		}
	}
	// Guard against the test passing vacuously.
	if generated == 0 {
		t.Fatal("SDS never generated any resource; test setup is broken")
	}
}

type fixedIdentityAuthenticator struct{ identity string }

func (a fixedIdentityAuthenticator) Authenticate(security.AuthContext) (*security.Caller, error) {
	return &security.Caller{AuthSource: security.AuthSourceIDToken, Identities: []string{a.identity}}, nil
}

func (fixedIdentityAuthenticator) AuthenticatorType() string { return "fixed" }

func TestScopedCredentialUpdateConnected(t *testing.T) {
	test.SetForTest(t, &features.ScopedCredentialPushes, true)
	test.SetForTest(t, &security.AuthPlaintext, true)
	const (
		ns          = "istio-system"
		subscribers = 20
	)
	objects := []runtime.Object{genericCert}
	for i := range subscribers {
		objects = append(objects, makeSecret(fmt.Sprintf("s%d", i), map[string]string{
			credentials.GenericScrtCert: string(genericCert.Data[credentials.GenericScrtCert]),
			credentials.GenericScrtKey:  string(genericCert.Data[credentials.GenericScrtKey]),
		}))
	}
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{
		KubernetesObjects:          objects,
		DisableSecretAuthorization: true,
	})
	s.Discovery.Authenticators = []security.Authenticator{
		fixedIdentityAuthenticator{identity: "spiffe://cluster.local/ns/" + ns + "/sa/istio-ingressgateway"},
	}
	ads := s.ConnectADS().
		WithID("router~1.1.1.1~gw." + ns + "~" + ns + ".svc.cluster.local").
		WithType(v3.SecretType).
		WithTimeout(10 * time.Second).
		WithMetadata(model.NodeMetadata{ClusterID: constants.DefaultClusterName, Namespace: ns, ServiceAccount: "istio-ingressgateway"})

	req := &discovery.DiscoveryRequest{ResourceNames: []string{"kubernetes://generic"}}
	resp := ads.RequestResponseAck(t, req)
	assert.Equal(t, len(resp.Resources), 1)

	for i := range subscribers {
		req.ResourceNames = []string{"kubernetes://generic", fmt.Sprintf("kubernetes://s%d", i)}
		ads.Request(t, req)
		resp = ads.ExpectResponse(t)
		req.ResponseNonce, req.VersionInfo = resp.Nonce, resp.VersionInfo
	}

	// Updates no connected proxy references are dropped before any proxy is visited.
	mt := monitortest.New(t)
	_, err := s.KubeClient().Kube().CoreV1().Secrets(ns).Create(context.Background(),
		makeSecret("unrelated", map[string]string{"foo": "bar"}), metav1.CreateOptions{})
	assert.NoError(t, err)
	mt.Assert("pilot_credential_pushes_skipped_total", nil, monitortest.Exactly(1))
	ads.ExpectNoResponse(t)

	// Requests that also update other configs are never dropped.
	s.Discovery.Push(&model.PushRequest{
		ConfigsUpdated: sets.New(
			model.ConfigKey{Kind: kind.Secret, Name: "unrelated", Namespace: ns},
			model.ConfigKey{Kind: kind.ServiceEntry, Name: "se", Namespace: ns},
		),
		Reason: model.NewReasonStats(model.ConfigUpdate),
	}, true)
	mt.Assert("pilot_credential_pushes_skipped_total", nil, monitortest.Exactly(1))

	// Neither are requests that also carry address or waypoint updates.
	s.Discovery.Push(&model.PushRequest{
		ConfigsUpdated:   sets.New(model.ConfigKey{Kind: kind.Secret, Name: "unrelated", Namespace: ns}),
		AddressesUpdated: sets.New("10.0.0.1"),
		Reason:           model.NewReasonStats(model.AmbientUpdate),
	}, true)
	s.Discovery.Push(&model.PushRequest{
		ConfigsUpdated:   sets.New(model.ConfigKey{Kind: kind.Secret, Name: "unrelated", Namespace: ns}),
		WaypointsUpdated: sets.New(model.WaypointReference{Namespace: ns, Hostname: "waypoint." + ns + ".svc.cluster.local"}),
		Reason:           model.NewReasonStats(model.AmbientUpdate),
	}, true)
	mt.Assert("pilot_credential_pushes_skipped_total", nil, monitortest.Exactly(1))

	updated := genericCert.DeepCopy()
	updated.Data[credentials.GenericScrtCaCert] = []byte(readFile(filepath.Join(certDir, "dns/root-cert.pem")))
	_, err = s.KubeClient().Kube().CoreV1().Secrets(ns).Update(context.Background(), updated, metav1.UpdateOptions{})
	assert.NoError(t, err)
	resp = ads.ExpectResponse(t)
	assert.Equal(t, slices.Sort(maps.Keys(xdstest.ExtractTLSSecrets(t, resp.Resources))), []string{"kubernetes://generic"})
}
