//go:build integ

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

package cacustomroot

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	admin "github.com/envoyproxy/go-control-plane/envoy/admin/v3"
	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	listener "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	tls "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"

	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test/echo/common/scheme"
	"istio.io/istio/pkg/test/framework"
	"istio.io/istio/pkg/test/framework/components/echo"
	"istio.io/istio/pkg/test/framework/components/echo/check"
	"istio.io/istio/pkg/test/framework/components/echo/match"
)

func TestMeshMTLSParameters(t *testing.T) {
	framework.NewTest(t).Run(func(ctx framework.TestContext) {
		ns := apps.EchoNamespace.Namespace.Name()
		ctx.ConfigIstio().YAML(ns, fmt.Sprintf(`
apiVersion: security.istio.io/v1
kind: PeerAuthentication
metadata:
  name: mesh-mtls-parameters
spec:
  selector:
    matchLabels:
      app: server
  mtls:
    mode: STRICT
---
apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata:
  name: mesh-mtls-parameters
spec:
  host: %s
  trafficPolicy:
    connectionPool:
      http:
        maxRequestsPerConnection: 1
    tls:
      mode: ISTIO_MUTUAL
`, server.ClusterLocalFQDN())).ApplyOrFail(ctx)

		// The suite uses RSA workload keys. The naked client presents a certificate
		// from the trusted custom CA, allowing its key exchange group to be controlled.
		credentials := serverNakedFoo.Config().TLSSettings
		for _, tc := range []struct {
			name       string
			curves     []string
			signatures []string
			directOK   bool
			sidecarOK  bool
		}{
			{name: "defaults", directOK: true, sidecarOK: true},
			{
				name: "P256-and-RSA", curves: []string{"P-256"},
				signatures: []string{"rsa_pss_rsae_sha256"}, directOK: true, sidecarOK: true,
			},
			{
				name: "P384-rejects-P256-client", curves: []string{"P-384"},
				signatures: []string{"rsa_pss_rsae_sha256"}, sidecarOK: true,
			},
			{
				name: "ordered-preferences", curves: []string{"P-384", "P-256"},
				signatures: []string{"rsa_pss_rsae_sha512", "rsa_pss_rsae_sha256"}, directOK: true, sidecarOK: true,
			},
			{
				name: "ECDSA-rejects-RSA-workload-keys", curves: []string{"P-256"},
				signatures: []string{"ecdsa_secp256r1_sha256"},
			},
			{name: "reset-to-defaults", directOK: true, sidecarOK: true},
		} {
			ctx.NewSubTest(tc.name).Run(func(t framework.TestContext) {
				// Parent-scoped cleanup lets subsequent cases exercise live updates and removal.
				inst.PatchMeshConfigOrFail(ctx, fmt.Sprintf(`
meshMTLS:
  minProtocolVersion: TLSV1_3
  ecdhCurves: [%s]
  signatureAlgorithms: [%s]
`, strings.Join(tc.curves, ", "), strings.Join(tc.signatures, ", ")))
				waitForMeshTLSParameters(t, client, server, tc.curves, tc.signatures)

				sidecarCheck := check.OK()
				if !tc.sidecarOK {
					sidecarCheck = check.And(check.Status(http.StatusServiceUnavailable), check.BodyContains("upstream connect error"))
				}
				directCheck := check.OK()
				if !tc.directOK {
					directCheck = check.TLSHandshakeFailure()
				}
				for _, c := range t.Clusters() {
					sidecar := match.Cluster(c).FirstOrFail(t, client)
					naked := match.Cluster(c).FirstOrFail(t, apps.Naked)
					sidecar.CallOrFail(t, echo.CallOptions{
						To: server, Port: echo.Port{Name: httpMTLS},
						Count: 1, NewConnectionPerRequest: true, Check: sidecarCheck,
					})
					naked.CallOrFail(t, echo.CallOptions{
						To: server, Port: echo.Port{Name: httpMTLS}, Scheme: scheme.HTTPS,
						Count: 1, NewConnectionPerRequest: true, Check: directCheck,
						TLS: echo.TLS{
							Cert: credentials.ClientCert, Key: credentials.Key,
							InsecureSkipVerify: true,
							Alpn:               []string{"istio", "http/1.1"},
							MinVersion:         "1.3",
							CurvePreferences:   []string{"P-256"},
						},
					})
				}
			})
		}
	})
}

func waitForMeshTLSParameters(t framework.TestContext, from, to echo.Instances, curves, signatures []string) {
	t.Helper()
	// WaitForConfig treats (false, nil) as a permanent rejection, so mismatches are
	// reported as errors to keep retrying until the updated mesh config is applied.
	matches := func(ctx *tls.CommonTlsContext) error {
		params := ctx.GetTlsParams()
		if !slices.Equal(params.GetEcdhCurves(), curves) || !slices.Equal(params.GetSignatureAlgorithms(), signatures) {
			return fmt.Errorf("TLS parameters not yet applied: got curves %v, signatures %v; want curves %v, signatures %v",
				params.GetEcdhCurves(), params.GetSignatureAlgorithms(), curves, signatures)
		}
		return nil
	}
	clusterName := fmt.Sprintf("outbound|%d||%s", to.Config().Ports.MustForName(httpMTLS).ServicePort, to.Config().ClusterLocalFQDN())
	for _, w := range from.WorkloadsOrFail(t) {
		w.Sidecar().WaitForConfigOrFail(t, func(dump *admin.ConfigDump) (bool, error) {
			for _, config := range dump.Configs {
				if !config.MessageIs(&admin.ClustersConfigDump{}) {
					continue
				}
				clusters := &admin.ClustersConfigDump{}
				if err := config.UnmarshalTo(clusters); err != nil {
					return false, err
				}
				for _, dynamic := range clusters.DynamicActiveClusters {
					c := &cluster.Cluster{}
					if err := dynamic.Cluster.UnmarshalTo(c); err != nil {
						return false, err
					}
					if c.Name == clusterName {
						ctx := &tls.UpstreamTlsContext{}
						if err := c.GetTransportSocket().GetTypedConfig().UnmarshalTo(ctx); err != nil {
							return false, err
						}
						if err := matches(ctx.CommonTlsContext); err != nil {
							return false, fmt.Errorf("cluster %s: %v", clusterName, err)
						}
						return true, nil
					}
				}
			}
			return false, fmt.Errorf("cluster %s not found", clusterName)
		})
	}
	for _, w := range to.WorkloadsOrFail(t) {
		w.Sidecar().WaitForConfigOrFail(t, func(dump *admin.ConfigDump) (bool, error) {
			found := false
			for _, config := range dump.Configs {
				if !config.MessageIs(&admin.ListenersConfigDump{}) {
					continue
				}
				listeners := &admin.ListenersConfigDump{}
				if err := config.UnmarshalTo(listeners); err != nil {
					return false, err
				}
				for _, dynamic := range listeners.DynamicListeners {
					if dynamic.ActiveState == nil {
						continue
					}
					l := &listener.Listener{}
					if err := dynamic.ActiveState.Listener.UnmarshalTo(l); err != nil {
						return false, err
					}
					for _, chain := range l.FilterChains {
						if chain.GetFilterChainMatch().GetDestinationPort().GetValue() != uint32(to.Config().Ports.MustForName(httpMTLS).WorkloadPort) {
							continue
						}
						ctx := &tls.DownstreamTlsContext{}
						if err := chain.GetTransportSocket().GetTypedConfig().UnmarshalTo(ctx); err != nil {
							return false, err
						}
						if err := matches(ctx.CommonTlsContext); err != nil {
							return false, fmt.Errorf("listener %s: %v", l.Name, err)
						}
						found = true
					}
				}
			}
			if !found {
				return false, fmt.Errorf("no inbound filter chain found for port %d", to.Config().Ports.MustForName(httpMTLS).WorkloadPort)
			}
			return true, nil
		})
	}
}
