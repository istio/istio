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

package ra

import (
	"context"
	"math"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	cert "k8s.io/api/certificates/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshconfig "istio.io/api/mesh/v1alpha1"
	pb "istio.io/api/security/v1alpha1"
	"istio.io/istio/pkg/config/mesh/meshwatcher"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/security"
	"istio.io/istio/pkg/test"
	caserver "istio.io/istio/security/pkg/server/ca"
)

// csrRecordingClient returns a fake kube client that signs every CSR, and a func
// that returns the Spec.ExpirationSeconds of each CSR created so far.
func csrRecordingClient(t *testing.T) (kube.CLIClient, func() []*int32) {
	client := kube.NewFakeClient()
	client.RunAndWait(test.NewStop(t))
	ctx := test.NewContext(t)
	w, err := client.Kube().CertificatesV1().CertificateSigningRequests().Watch(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	seen := map[string]bool{}
	var got []*int32
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case r, ok := <-w.ResultChan():
				if !ok || r.Object == nil {
					return
				}
				csr := r.Object.(*cert.CertificateSigningRequest).DeepCopy()
				if csr.Status.Certificate != nil {
					continue
				}
				mu.Lock()
				if !seen[csr.Name] {
					seen[csr.Name] = true
					var e *int32
					if csr.Spec.ExpirationSeconds != nil {
						v := *csr.Spec.ExpirationSeconds
						e = &v
					}
					got = append(got, e)
				}
				mu.Unlock()
				csr.Status.Certificate = []byte(TestCertificatePEM)
				_, _ = client.Kube().CertificatesV1().CertificateSigningRequests().UpdateStatus(ctx, csr, metav1.UpdateOptions{})
			}
		}
	}()
	return client, func() []*int32 {
		mu.Lock()
		defer mu.Unlock()
		return append([]*int32(nil), got...)
	}
}

// TestKubernetesRACSRLifetime sends requests through CreateCertificate into the
// Kubernetes RA and checks the expirationSeconds set on the resulting CSR.
func TestKubernetesRACSRLifetime(t *testing.T) {
	const (
		defaultTTL = 24 * time.Hour
		maxTTL     = 90 * 24 * time.Hour
		raCap      = 48 * time.Hour
		maxSeconds = math.MaxInt64 / int64(time.Second)
	)
	cases := []struct {
		name     string
		raCap    time.Duration
		validity int64
		wantCode codes.Code
		wantExp  time.Duration
	}{
		{name: "explicit 24h", raCap: raCap, validity: 24 * 3600, wantCode: codes.OK, wantExp: 24 * time.Hour},
		{name: "explicit 72h above cap", raCap: raCap, validity: 72 * 3600, wantCode: codes.InvalidArgument},
		{name: "zero uses default", raCap: raCap, validity: 0, wantCode: codes.OK, wantExp: defaultTTL},
		{name: "negative uses default", raCap: raCap, validity: -3600, wantCode: codes.OK, wantExp: defaultTTL},
		{name: "default bounded by cap", raCap: 12 * time.Hour, validity: 0, wantCode: codes.OK, wantExp: 12 * time.Hour},
		{name: "overflow to zero rejected", raCap: raCap, validity: 1 << 55, wantCode: codes.InvalidArgument},
		{name: "overflow to 1h rejected", raCap: raCap, validity: (1 << 55) + 3600, wantCode: codes.InvalidArgument},
		{name: "overflow to negative rejected", raCap: raCap, validity: maxSeconds + 1, wantCode: codes.InvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, created := csrRecordingClient(t)
			r, err := NewKubernetesRA(&IstioRAOptions{
				ExternalCAType:       ExtCAK8s,
				DefaultCertTTL:       defaultTTL,
				MaxCertTTL:           maxTTL,
				MaxRAWorkloadCertTTL: tc.raCap,
				CaSigner:             "kubernetes.io/kube-apiserver-client",
				CaCertFile:           TestCACertFile,
				VerifyAppendCA:       true,
				K8sClient:            client.Kube(),
			})
			if err != nil {
				t.Fatal(err)
			}
			srv, err := caserver.New(r, maxTTL, meshwatcher.NewTestWatcher(&meshconfig.MeshConfig{TrustDomain: "cluster.local"}),
				[]security.Authenticator{&fakeAuthenticator{identities: []string{testCsrHostName}}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx := peer.NewContext(context.Background(), &peer.Peer{Addr: &net.IPAddr{IP: net.IPv4(127, 0, 0, 1)}, AuthInfo: credentials.TLSInfo{}})
			_, err = srv.CreateCertificate(ctx, &pb.IstioCertificateRequest{Csr: string(createDefaultFakeCsr(t)), ValidityDuration: tc.validity})
			if got := status.Code(err); got != tc.wantCode {
				t.Fatalf("got code %v, want %v (err: %v)", got, tc.wantCode, err)
			}
			csrs := created()
			if tc.wantCode != codes.OK {
				if len(csrs) != 0 {
					t.Fatalf("rejected request created %d CSR(s)", len(csrs))
				}
				return
			}
			if len(csrs) != 1 {
				t.Fatalf("got %d CSRs, want 1", len(csrs))
			}
			if csrs[0] == nil {
				t.Fatalf("CSR has no expirationSeconds, want %v", tc.wantExp)
			}
			if got := time.Duration(*csrs[0]) * time.Second; got != tc.wantExp {
				t.Fatalf("CSR expirationSeconds is %v, want %v", got, tc.wantExp)
			}
		})
	}
}
