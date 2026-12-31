// Copyright Istio Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package sds

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"

	cryptomb "github.com/envoyproxy/go-control-plane/contrib/envoy/extensions/private_key_providers/cryptomb/v3alpha"
	qat "github.com/envoyproxy/go-control-plane/contrib/envoy/extensions/private_key_providers/qat/v3alpha"
	tlsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/durationpb"
	wrappers "google.golang.org/protobuf/types/known/wrapperspb"

	meshconfig "istio.io/api/mesh/v1alpha1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/xds"
	"istio.io/istio/pilot/test/xdstest"
	"istio.io/istio/pkg/log"
	ca2 "istio.io/istio/pkg/security"
	"istio.io/istio/pkg/test"
)

var (
	fakeRootCert         = []byte{0o0}
	fakeCertificateChain = []byte{0o1}
	fakePrivateKey       = []byte{0o2}

	fakePushCertificateChain = []byte{0o3}
	fakePushPrivateKey       = []byte{0o4}
	pushSecret               = &ca2.SecretItem{
		CertificateChain: fakePushCertificateChain,
		PrivateKey:       fakePushPrivateKey,
		ResourceName:     testResourceName,
	}
	testResourceName           = "default"
	rootResourceName           = "ROOTCA"
	fakePrivateKeyProviderConf = &meshconfig.PrivateKeyProvider{
		Provider: &meshconfig.PrivateKeyProvider_Cryptomb{
			Cryptomb: &meshconfig.PrivateKeyProvider_CryptoMb{
				PollDelay: &durationpb.Duration{
					Seconds: 0,
					Nanos:   10000,
				},
				Fallback: &wrappers.BoolValue{
					Value: true,
				},
			},
		},
	}
	usefakePrivateKeyProviderConf = false
)

type TestServer struct {
	t       *testing.T
	server  *Server
	udsPath string
	store   *ca2.DirectSecretManager
}

func (s *TestServer) Connect() *xds.AdsTest {
	conn, err := setupConnection(s.udsPath)
	if err != nil {
		s.t.Fatal(err)
	}
	return xds.NewSdsTest(s.t, conn)
}

func (s *TestServer) UpdateSecret(name string, secret *ca2.SecretItem) {
	s.t.Helper()
	s.store.Set(name, secret)
	s.server.OnSecretUpdate(name)
}

type Expectation struct {
	ResourceName string
	CertChain    []byte
	Key          []byte
	RootCert     []byte
}

func (s *TestServer) extractPrivateKeyProvider(provider *tlsv3.PrivateKeyProvider) []byte {
	var cmb cryptomb.CryptoMbPrivateKeyMethodConfig
	provider.GetTypedConfig().UnmarshalTo(&cmb)
	return cmb.GetPrivateKey().GetInlineBytes()
}

func (s *TestServer) Verify(resp *discovery.DiscoveryResponse, expectations ...Expectation) *discovery.DiscoveryResponse {
	s.t.Helper()
	if len(resp.Resources) != len(expectations) {
		s.t.Fatalf("expected %d resources, got %d", len(expectations), len(resp.Resources))
	}
	got := xdstest.ExtractTLSSecrets(s.t, resp.Resources)
	for _, e := range expectations {
		scrt := got[e.ResourceName]
		var expectationKey []byte
		if provider := scrt.GetTlsCertificate().GetPrivateKeyProvider(); provider != nil {
			expectationKey = s.extractPrivateKeyProvider(provider)
		} else {
			expectationKey = scrt.GetTlsCertificate().GetPrivateKey().GetInlineBytes()
		}
		r := Expectation{
			ResourceName: e.ResourceName,
			Key:          expectationKey,
			CertChain:    scrt.GetTlsCertificate().GetCertificateChain().GetInlineBytes(),
			RootCert:     scrt.GetValidationContext().GetTrustedCa().GetInlineBytes(),
		}
		if diff := cmp.Diff(e, r); diff != "" {
			s.t.Fatalf("got diff: %v", diff)
		}
	}
	return resp
}

func setupSDS(t *testing.T) *TestServer {
	var server *Server
	st := ca2.NewDirectSecretManager()
	st.Set(testResourceName, &ca2.SecretItem{
		CertificateChain: fakeCertificateChain,
		PrivateKey:       fakePrivateKey,
		ResourceName:     testResourceName,
	})
	st.Set(ca2.RootCertReqResourceName, &ca2.SecretItem{
		RootCert:     fakeRootCert,
		ResourceName: ca2.RootCertReqResourceName,
	})

	opts := &ca2.Options{}

	// SDS uses a hardcoded UDS path relative to current dir, so switch to a new one for the test.
	os.Chdir(t.TempDir())
	if usefakePrivateKeyProviderConf {
		server = NewServer(opts, st, fakePrivateKeyProviderConf)
	} else {
		server = NewServer(opts, st, nil)
	}
	t.Cleanup(func() {
		server.Stop()
	})
	return &TestServer{
		t:       t,
		server:  server,
		store:   st,
		udsPath: ca2.GetIstioSDSServerSocketPath(),
	}
}

func TestSDS(t *testing.T) {
	expectCert := Expectation{
		ResourceName: testResourceName,
		CertChain:    fakeCertificateChain,
		Key:          fakePrivateKey,
	}
	expectRoot := Expectation{
		ResourceName: rootResourceName,
		RootCert:     fakeRootCert,
	}
	log.FindScope("ads").SetOutputLevel(log.DebugLevel)
	t.Run("multiplexed", func(t *testing.T) {
		// In reality Envoy doesn't do this, but it *could* per XDS spec
		s := setupSDS(t)
		c := s.Connect()
		resp := s.Verify(c.RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{testResourceName}}), expectCert)
		c.ExpectNoResponse(t)
		s.Verify(c.RequestResponseAck(t, &discovery.DiscoveryRequest{
			ResourceNames: []string{testResourceName, rootResourceName},
			ResponseNonce: resp.Nonce,
		}), expectRoot)
		c.ExpectNoResponse(t)
	})
	t.Run("multiplexed root first", func(t *testing.T) {
		s := setupSDS(t)
		c := s.Connect()
		s.Verify(c.RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{rootResourceName}}), expectRoot)
		c.ExpectNoResponse(t)
		s.Verify(c.RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{testResourceName}}), expectCert)
		c.ExpectNoResponse(t)
	})
	t.Run("multiplexed multiple single", func(t *testing.T) {
		s := setupSDS(t)
		c := s.Connect()
		s.Verify(c.RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{rootResourceName}}), expectRoot)
		s.Verify(c.RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{rootResourceName}}), expectRoot)
		c.ExpectNoResponse(t)
	})
	t.Run("parallel", func(t *testing.T) {
		s := setupSDS(t)
		cert := s.Connect()
		root := s.Connect()

		s.Verify(cert.RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{testResourceName}}), expectCert)
		s.Verify(root.RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{rootResourceName}}), expectRoot)
		cert.ExpectNoResponse(t)
		root.ExpectNoResponse(t)
	})
	t.Run("unknown", func(t *testing.T) {
		s := setupSDS(t)
		s.UpdateSecret(testResourceName, nil)
		cert := s.Connect()

		// When we connect, we get get an error
		cert.Request(t, &discovery.DiscoveryRequest{ResourceNames: []string{testResourceName}})
		if err := cert.ExpectError(t); !strings.Contains(fmt.Sprint(err), "failed to generate secret") {
			t.Fatalf("didn't get expected error; got %v", err)
		}
		cert.Cleanup()

		s.UpdateSecret(testResourceName, pushSecret)
		// If the secret is added later, new connections will succeed
		cert = s.Connect()
		s.Verify(cert.RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{testResourceName}}), Expectation{
			ResourceName: testResourceName,
			CertChain:    fakePushCertificateChain,
			Key:          fakePushPrivateKey,
		})
	})
	t.Run("update empty", func(t *testing.T) {
		s := setupSDS(t)
		cert := s.Connect()

		s.Verify(cert.RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{testResourceName}}), expectCert)

		// Remove secret and trigger push. This simulates CA outage. We should get an error, which
		// would force the client to retry
		s.UpdateSecret(testResourceName, nil)
		if err := cert.ExpectError(t); !strings.Contains(fmt.Sprint(err), "failed to generate secret") {
			t.Fatalf("didn't get expected error; got %v", err)
		}
	})
	t.Run("serial", func(t *testing.T) {
		s := setupSDS(t)
		cert := s.Connect()
		s.Verify(cert.RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{testResourceName}}), expectCert)
		cert.ExpectNoResponse(t)

		root := s.Connect()
		s.Verify(root.RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{rootResourceName}}), expectRoot)
		root.ExpectNoResponse(t)
		cert.ExpectNoResponse(t)
	})
	t.Run("push cert", func(t *testing.T) {
		s := setupSDS(t)
		cert := s.Connect()
		root := s.Connect()
		s.Verify(cert.RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{testResourceName}}), expectCert)
		s.Verify(root.RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{rootResourceName}}), expectRoot)
		cert.ExpectNoResponse(t)
		root.ExpectNoResponse(t)

		s.UpdateSecret(testResourceName, pushSecret)
		s.Verify(cert.ExpectResponse(t), Expectation{
			ResourceName: testResourceName,
			CertChain:    fakePushCertificateChain,
			Key:          fakePushPrivateKey,
		})
		// No need to push a new root if just the cert changes
		root.ExpectNoResponse(t)
	})
	t.Run("reconnect", func(t *testing.T) {
		s := setupSDS(t)
		c := s.Connect()
		res := s.Verify(c.RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{testResourceName}}), expectCert)
		// Close out the connection
		c.Cleanup()

		// Reconnect with the same resources
		c = s.Connect()
		s.Verify(c.RequestResponseAck(t, &discovery.DiscoveryRequest{
			ResourceNames: []string{testResourceName},
			ResponseNonce: res.Nonce,
			VersionInfo:   res.VersionInfo,
		}), expectCert)
	})
	t.Run("concurrent reconnect", func(t *testing.T) {
		s := setupSDS(t)
		c := s.Connect()
		res := s.Verify(c.RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{testResourceName}}), expectCert)
		// Reconnect with the same resources, without closing the original connection
		c = s.Connect()
		s.Verify(c.RequestResponseAck(t, &discovery.DiscoveryRequest{
			ResourceNames: []string{testResourceName},
			ResponseNonce: res.Nonce,
			VersionInfo:   res.VersionInfo,
		}), expectCert)
	})
	t.Run("concurrent connections", func(t *testing.T) {
		s := setupSDS(t)
		s.Verify(s.Connect().RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{testResourceName}}), expectCert)
		s.Verify(s.Connect().RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{testResourceName}}), expectCert)
	})
	t.Run("unsubscribe", func(t *testing.T) {
		s := setupSDS(t)
		c := s.Connect()
		res := c.RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{testResourceName}})
		s.Verify(res, expectCert)
		c.Request(t, &discovery.DiscoveryRequest{
			ResourceNames: nil,
			ResponseNonce: res.Nonce,
			VersionInfo:   res.VersionInfo,
		})
		c.ExpectNoResponse(t)
	})
	t.Run("nack", func(t *testing.T) {
		s := setupSDS(t)
		c := s.Connect()
		c.RequestResponseNack(t, &discovery.DiscoveryRequest{ResourceNames: []string{testResourceName}})
		c.ExpectNoResponse(t)
	})
	t.Run("connect_with_cryptomb", func(t *testing.T) {
		usefakePrivateKeyProviderConf = true
		s := setupSDS(t)
		c := s.Connect()
		s.Verify(c.RequestResponseAck(t, &discovery.DiscoveryRequest{ResourceNames: []string{testResourceName}}), expectCert)
		// Close out the connection
		c.Cleanup()
		usefakePrivateKeyProviderConf = false
	})
}

func setupConnection(socket string) (*grpc.ClientConn, error) {
	var opts []grpc.DialOption

	opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}))

	conn, err := grpc.Dial(socket, opts...)
	if err != nil {
		return nil, err
	}

	return conn, nil
}

func TestMountedCRLFilenameSecret(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("EnableCACRL=%t", enabled), func(t *testing.T) {
			test.SetForTest(t, &features.EnableCACRL, enabled)
			cfg := ca2.SdsCertificateConfig{CaCertificatePath: "/mounted/ca.pem", CRLPath: "/mounted/crl~bundle.pem"}
			item := &ca2.SecretItem{ResourceName: cfg.GetRootResourceName(), RootCert: []byte("ca bytes")}
			secret := toEnvoySecret(item, "", nil)
			ctx := secret.GetValidationContext()
			if string(ctx.GetTrustedCa().GetInlineBytes()) != "ca bytes" || ctx.GetCrl().GetFilename() != cfg.CRLPath {
				t.Fatalf("missing inline CA bytes or CRL filename: %v", secret)
			}
			if len(ctx.GetCrl().GetInlineBytes()) != 0 {
				t.Fatal("mounted CRL must be an Envoy file reference")
			}
		})
	}
}

func TestRootSecretWithoutMountedCRL(t *testing.T) {
	test.SetForTest(t, &features.EnableCACRL, false)
	for _, name := range []string{rootResourceName, ca2.SdsCertificateConfig{CaCertificatePath: "/mounted/ca.pem"}.GetRootResourceName()} {
		t.Run(name, func(t *testing.T) {
			secret := toEnvoySecret(&ca2.SecretItem{ResourceName: name, RootCert: []byte("ca bytes")}, "", nil)
			ctx := secret.GetValidationContext()
			if string(ctx.GetTrustedCa().GetInlineBytes()) != "ca bytes" || ctx.GetCrl() != nil {
				t.Fatalf("unexpected CA validation context: %v", ctx)
			}
		})
	}
}

func TestToEnvoySecretPrivateKeyProviderPollDelay(t *testing.T) {
	cases := []struct {
		name             string
		pkp              *meshconfig.PrivateKeyProvider
		wantProviderName string
		wantPollDelay    *durationpb.Duration
	}{
		{
			name: "qat with nil poll delay",
			pkp: &meshconfig.PrivateKeyProvider{
				Provider: &meshconfig.PrivateKeyProvider_Qat{
					Qat: &meshconfig.PrivateKeyProvider_QAT{},
				},
			},
			wantProviderName: "qat",
			wantPollDelay:    nil,
		},
		{
			name: "qat with nil config",
			pkp: &meshconfig.PrivateKeyProvider{
				Provider: &meshconfig.PrivateKeyProvider_Qat{},
			},
			wantProviderName: "qat",
			wantPollDelay:    nil,
		},
		{
			name: "qat with seconds and nanos poll delay",
			pkp: &meshconfig.PrivateKeyProvider{
				Provider: &meshconfig.PrivateKeyProvider_Qat{
					Qat: &meshconfig.PrivateKeyProvider_QAT{
						PollDelay: &durationpb.Duration{Seconds: 1, Nanos: 5000000},
					},
				},
			},
			wantProviderName: "qat",
			wantPollDelay:    &durationpb.Duration{Seconds: 1, Nanos: 5000000},
		},
		{
			name: "cryptomb with nil poll delay",
			pkp: &meshconfig.PrivateKeyProvider{
				Provider: &meshconfig.PrivateKeyProvider_Cryptomb{
					Cryptomb: &meshconfig.PrivateKeyProvider_CryptoMb{},
				},
			},
			wantProviderName: "cryptomb",
			wantPollDelay:    nil,
		},
		{
			name: "cryptomb with nil config",
			pkp: &meshconfig.PrivateKeyProvider{
				Provider: &meshconfig.PrivateKeyProvider_Cryptomb{},
			},
			wantProviderName: "cryptomb",
			wantPollDelay:    nil,
		},
		{
			name: "cryptomb with seconds and nanos poll delay",
			pkp: &meshconfig.PrivateKeyProvider{
				Provider: &meshconfig.PrivateKeyProvider_Cryptomb{
					Cryptomb: &meshconfig.PrivateKeyProvider_CryptoMb{
						PollDelay: &durationpb.Duration{Seconds: 2, Nanos: 1000000},
					},
				},
			},
			wantProviderName: "cryptomb",
			wantPollDelay:    &durationpb.Duration{Seconds: 2, Nanos: 1000000},
		},
	}

	item := &ca2.SecretItem{
		ResourceName:     testResourceName,
		CertificateChain: fakeCertificateChain,
		PrivateKey:       fakePrivateKey,
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			secret := toEnvoySecret(item, "", tc.pkp)
			pkp := secret.GetTlsCertificate().GetPrivateKeyProvider()
			if pkp == nil {
				t.Fatal("expect private key provider in secret")
			}
			if pkp.GetProviderName() != tc.wantProviderName {
				t.Fatalf("got provider %q, want %q", pkp.GetProviderName(), tc.wantProviderName)
			}
			var gotPollDelay *durationpb.Duration
			switch tc.wantProviderName {
			case "qat":
				var cfg qat.QatPrivateKeyMethodConfig
				if err := pkp.GetTypedConfig().UnmarshalTo(&cfg); err != nil {
					t.Fatalf("failed to unmarshal qat config: %v", err)
				}
				gotPollDelay = cfg.GetPollDelay()
			case "cryptomb":
				var cfg cryptomb.CryptoMbPrivateKeyMethodConfig
				if err := pkp.GetTypedConfig().UnmarshalTo(&cfg); err != nil {
					t.Fatalf("failed to unmarshal cryptomb config: %v", err)
				}
				gotPollDelay = cfg.GetPollDelay()
			}
			if (gotPollDelay == nil) != (tc.wantPollDelay == nil) ||
				(gotPollDelay != nil && (gotPollDelay.GetSeconds() != tc.wantPollDelay.GetSeconds() || gotPollDelay.GetNanos() != tc.wantPollDelay.GetNanos())) {
				t.Fatalf("got poll delay %v, want %v", gotPollDelay, tc.wantPollDelay)
			}
		})
	}
}
