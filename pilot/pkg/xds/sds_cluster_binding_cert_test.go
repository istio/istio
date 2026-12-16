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
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"path/filepath"
	"testing"
	"time"

	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"google.golang.org/grpc"
	grpccreds "google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/peer"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	kubecreds "istio.io/istio/pilot/pkg/credentials/kube"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	xdspkg "istio.io/istio/pilot/pkg/xds"
	v3 "istio.io/istio/pilot/pkg/xds/v3"
	"istio.io/istio/pilot/test/xds"
	"istio.io/istio/pilot/test/xdstest"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/security"
	"istio.io/istio/pkg/test"
	"istio.io/istio/security/pkg/server/ca/authenticate"
)

// certCaller mimics ClientCertAuthenticator: SAN identity, no ClusterID.
type certCaller struct{}

func (certCaller) Authenticate(security.AuthContext) (*security.Caller, error) {
	return &security.Caller{
		AuthSource: security.AuthSourceClientCertificate,
		Identities: []string{"spiffe://cluster.local/ns/istio-system/sa/istio-ingressgateway"},
	}, nil
}

func (certCaller) AuthenticatorType() string { return authenticate.ClientCertAuthenticatorType }

// Sanity check that the real authenticator really doesn't set ClusterID.
func TestClientCertCallerHasNoCluster(t *testing.T) {
	block, _ := pem.Decode([]byte(readFile(filepath.Join(certDir, "default/cert-chain.pem"))))
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	ctx := peer.NewContext(context.Background(), &peer.Peer{
		Addr:     &net.TCPAddr{},
		AuthInfo: grpccreds.TLSInfo{State: tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{leaf}}}},
	})
	c, err := (&authenticate.ClientCertAuthenticator{}).Authenticate(security.AuthContext{GrpcContext: ctx})
	if err != nil {
		t.Fatal(err)
	}
	if c.ClusterID != "" {
		t.Fatalf("got ClusterID %q from cert auth, want empty", c.ClusterID)
	}
}

// TestXDSClusterBindingCertAuth checks that a proxy whose credential does not identify a cluster
// (certificate auth) cannot read another cluster's secrets by claiming its CLUSTER_ID.
func TestXDSClusterBindingCertAuth(t *testing.T) {
	const (
		clusterA = cluster.ID("cluster-a") // config cluster
		clusterB = cluster.ID("cluster-b")
	)
	aKey := readFile(filepath.Join(certDir, "default/key.pem"))
	aOnly := makeSecret("a-only-cert", map[string]string{
		kubecreds.GenericScrtCert: readFile(filepath.Join(certDir, "default/cert-chain.pem")),
		kubecreds.GenericScrtKey:  aKey,
	})
	bKey := readFile(filepath.Join(certDir, "dns/key.pem"))
	bOnly := makeSecret("b-only-cert", map[string]string{
		kubecreds.GenericScrtCert: readFile(filepath.Join(certDir, "dns/cert-chain.pem")),
		kubecreds.GenericScrtKey:  bKey,
	})
	// bufconn is plaintext; authenticate like the TLS port does
	test.SetForTest(t, &security.AuthPlaintext, true)

	clients := map[cluster.ID]kube.Client{}
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{
		DefaultClusterName: clusterA,
		KubernetesObjectsByCluster: map[cluster.ID][]runtime.Object{
			clusterA: {aOnly},
			clusterB: {bOnly},
		},
		KubeClientBuilder: func(objects ...runtime.Object) kube.Client {
			c := kube.NewFakeClient(objects...)
			id := clusterA
			for _, o := range objects {
				if sec, ok := o.(*corev1.Secret); ok && sec.Name == "b-only-cert" {
					id = clusterB
				}
			}
			clients[id] = c
			// the same gateway service account can read its namespace's secrets in both clusters
			xds.DisableAuthorizationForSecret(c.Kube().(*fake.Clientset))
			return c
		},
	})
	// the fake server starts remote clients before the credentials controller registers its informers
	clients[clusterB].RunAndWait(test.NewStop(t))
	s.Discovery.Authenticators = []security.Authenticator{certCaller{}}

	connect := func(claimed cluster.ID) *xdspkg.AdsTest {
		conn, err := grpc.NewClient("passthrough:///buffcon",
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return s.BufListener.Dial() }))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return xdspkg.NewAdsTest(t, conn).
			WithID("router~1.1.1.1~gw.istio-system~istio-system.svc.cluster.local").
			WithType(v3.SecretType).
			WithTimeout(10 * time.Second).
			WithMetadata(model.NodeMetadata{ClusterID: claimed, Namespace: "istio-system", ServiceAccount: "istio-ingressgateway"})
	}
	req := func(name string) *discovery.DiscoveryRequest {
		return &discovery.DiscoveryRequest{ResourceNames: []string{name}}
	}

	t.Run("cert proxy claiming another cluster gets nothing", func(t *testing.T) {
		a := connect(clusterB)
		a.Request(t, req("kubernetes://b-only-cert"))
		a.ExpectNoResponse(t)
	})
	t.Run("cert proxy claiming the config cluster is served", func(t *testing.T) {
		resp := connect(clusterA).RequestResponseAck(t, req("kubernetes://a-only-cert"))
		secrets := xdstest.ExtractTLSSecrets(t, resp.Resources)
		if len(secrets) != 1 || string(secrets["kubernetes://a-only-cert"].GetTlsCertificate().GetPrivateKey().GetInlineBytes()) != aKey {
			t.Fatalf("expected A secret, got %d secrets", len(secrets))
		}
	})
	t.Run("check disabled restores previous behavior", func(t *testing.T) {
		test.SetForTest(t, &features.EnableSDSClusterCheck, false)
		resp := connect(clusterB).RequestResponseAck(t, req("kubernetes://b-only-cert"))
		secrets := xdstest.ExtractTLSSecrets(t, resp.Resources)
		if len(secrets) != 1 || string(secrets["kubernetes://b-only-cert"].GetTlsCertificate().GetPrivateKey().GetInlineBytes()) != bKey {
			t.Fatalf("expected B secret, got %d secrets", len(secrets))
		}
	})
}
