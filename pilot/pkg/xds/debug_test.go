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
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	udpa "github.com/cncf/xds/go/udpa/type/v1"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	httpdynamic "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/dynamic_modules/v3"
	networkdynamic "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/dynamic_modules/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"google.golang.org/protobuf/types/known/anypb"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"

	extensions "istio.io/api/extensions/v1alpha1"
	"istio.io/istio/istioctl/pkg/util/configdump"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/util/protoconv"
	"istio.io/istio/pilot/pkg/xds"
	v3 "istio.io/istio/pilot/pkg/xds/v3"
	xdsfake "istio.io/istio/pilot/test/xds"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/security"
	"istio.io/istio/pkg/spiffe"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/sets"
)

func TestSyncz(t *testing.T) {
	t.Run("return the sent and ack status of adsClient connections", func(t *testing.T) {
		s := xdsfake.NewFakeDiscoveryServer(t, xdsfake.FakeOptions{})
		ads := s.ConnectADS()

		ads.RequestResponseAck(t, &discovery.DiscoveryRequest{TypeUrl: v3.ClusterType})
		ads.RequestResponseAck(t, &discovery.DiscoveryRequest{TypeUrl: v3.ListenerType})
		ads.RequestResponseAck(t, &discovery.DiscoveryRequest{
			TypeUrl:       v3.EndpointType,
			ResourceNames: []string{"outbound|9080||app2.default.svc.cluster.local"},
		})
		ads.RequestResponseAck(t, &discovery.DiscoveryRequest{
			TypeUrl:       v3.RouteType,
			ResourceNames: []string{"80", "8080"},
		})

		node, _ := model.ParseServiceNodeWithMetadata(ads.ID, &model.NodeMetadata{})
		verifySyncStatus(t, s.Discovery, node.ID, true, true)
	})
	t.Run("sync status not set when Nackd", func(t *testing.T) {
		s := xdsfake.NewFakeDiscoveryServer(t, xdsfake.FakeOptions{})
		ads := s.ConnectADS()

		ads.RequestResponseNack(t, &discovery.DiscoveryRequest{TypeUrl: v3.ClusterType})
		ads.RequestResponseNack(t, &discovery.DiscoveryRequest{TypeUrl: v3.ListenerType})
		ads.RequestResponseNack(t, &discovery.DiscoveryRequest{
			TypeUrl:       v3.EndpointType,
			ResourceNames: []string{"outbound|9080||app2.default.svc.cluster.local"},
		})
		ads.RequestResponseNack(t, &discovery.DiscoveryRequest{
			TypeUrl:       v3.RouteType,
			ResourceNames: []string{"80", "8080"},
		})
		node, _ := model.ParseServiceNodeWithMetadata(ads.ID, &model.NodeMetadata{})
		verifySyncStatus(t, s.Discovery, node.ID, true, false)
	})
	t.Run("sync ecds", func(t *testing.T) {
		s := xdsfake.NewFakeDiscoveryServer(t, xdsfake.FakeOptions{
			ConfigString: mustReadFile(t, "./testdata/ecds.yaml"),
		})
		ads := s.ConnectADS()

		ads.RequestResponseNack(t, &discovery.DiscoveryRequest{
			TypeUrl:       v3.ExtensionConfigurationType,
			ResourceNames: []string{"extension-config"},
		})
		node, _ := model.ParseServiceNodeWithMetadata(ads.ID, &model.NodeMetadata{})
		verifySyncStatus(t, s.Discovery, node.ID, true, true)
	})
}

func getSyncStatus(t *testing.T, server *xds.DiscoveryServer) []xds.SyncStatus {
	req, err := http.NewRequest(http.MethodGet, "/debug", nil)
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	syncz := http.HandlerFunc(server.Syncz)
	syncz.ServeHTTP(rr, req)
	got := []xds.SyncStatus{}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Error(err)
	}
	return got
}

func verifySyncStatus(t *testing.T, s *xds.DiscoveryServer, nodeID string, wantSent, wantAcked bool) {
	// This is a mostly horrible hack because the single pilot instance is shared across multiple tests
	// This makes this test contaminated by others and gives it horrible timing windows
	attempts := 5
	for i := 0; i < attempts; i++ {
		gotStatus := getSyncStatus(t, s)
		var errorHandler func(string, ...any)
		if i == attempts-1 {
			errorHandler = t.Errorf
		} else {
			errorHandler = t.Logf
		}
		for _, ss := range gotStatus {
			if ss.ProxyID == nodeID {
				if ss.ProxyVersion == "" {
					errorHandler("ProxyVersion should always be set for %v", nodeID)
				}
				if (ss.ClusterSent != "") != wantSent {
					errorHandler("wanted ClusterSent set %v got %v for %v", wantSent, ss.ClusterSent, nodeID)
				}
				if (ss.ClusterAcked != "") != wantAcked {
					errorHandler("wanted ClusterAcked set %v got %v for %v", wantAcked, ss.ClusterAcked, nodeID)
				}
				if (ss.ListenerSent != "") != wantSent {
					errorHandler("wanted ListenerSent set %v got %v for %v", wantSent, ss.ListenerSent, nodeID)
				}
				if (ss.ListenerAcked != "") != wantAcked {
					errorHandler("wanted ListenerAcked set %v got %v for %v", wantAcked, ss.ListenerAcked, nodeID)
				}
				if (ss.RouteSent != "") != wantSent {
					errorHandler("wanted RouteSent set %v got %v for %v", wantSent, ss.RouteSent, nodeID)
				}
				if (ss.RouteAcked != "") != wantAcked {
					errorHandler("wanted RouteAcked set %v got %v for %v", wantAcked, ss.RouteAcked, nodeID)
				}
				if (ss.EndpointSent != "") != wantSent {
					errorHandler("wanted EndpointSent set %v got %v for %v", wantSent, ss.EndpointSent, nodeID)
				}
				if (ss.EndpointAcked != "") != wantAcked {
					errorHandler("wanted EndpointAcked set %v got %v for %v", wantAcked, ss.EndpointAcked, nodeID)
				}
				if (ss.ExtensionConfigSent != "") != wantSent {
					errorHandler("wanted ExtesionConfigSent set %v got %v for %v", wantSent, ss.ExtensionConfigSent, nodeID)
				}
				if (ss.ExtensionConfigAcked != "") != wantAcked {
					errorHandler("wanted ExtensionConfigAcked set %v got %v for %v", wantAcked, ss.ExtensionConfigAcked, nodeID)
				}
				return
			}
		}
		errorHandler("node id %v not found", nodeID)
	}
}

func TestConfigDump(t *testing.T) {
	tests := []struct {
		name     string
		wantCode int
		proxyID  string
	}{
		{
			name:     "dumps most recent proxy with 200",
			proxyID:  "test.default",
			wantCode: 200,
		},
		{
			name:     "returns 404 if proxy not found",
			proxyID:  "not-found",
			wantCode: 404,
		},
		{
			name:     "returns 400 if no proxyID",
			proxyID:  "",
			wantCode: 400,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := xdsfake.NewFakeDiscoveryServer(t, xdsfake.FakeOptions{})
			ads := s.ConnectADS()
			ads.RequestResponseAck(t, &discovery.DiscoveryRequest{TypeUrl: v3.ClusterType})
			ads.RequestResponseAck(t, &discovery.DiscoveryRequest{TypeUrl: v3.ListenerType})
			ads.RequestResponseAck(t, &discovery.DiscoveryRequest{
				TypeUrl:       v3.RouteType,
				ResourceNames: []string{"80", "8080"},
			})

			wrapper := getConfigDump(t, s.Discovery, tt.proxyID, tt.wantCode)
			if wrapper != nil {
				if rs, err := wrapper.GetDynamicRouteDump(false); err != nil || len(rs.DynamicRouteConfigs) == 0 {
					t.Errorf("routes were present, must have received an older connection's dump, err: %v", err)
				}
			} else if tt.wantCode < 400 {
				t.Error("expected a non-nil wrapper with successful status code")
			}
		})
	}
}

func getConfigDump(t *testing.T, s *xds.DiscoveryServer, proxyID string, wantCode int) *configdump.Wrapper {
	path := "/config_dump"
	if proxyID != "" {
		path += fmt.Sprintf("?proxyID=%v", proxyID)
	}
	req, err := http.NewRequest(http.MethodGet, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	syncz := http.HandlerFunc(s.ConfigDump)
	syncz.ServeHTTP(rr, req)
	if rr.Code != wantCode {
		t.Errorf("wanted response code %v, got %v", wantCode, rr.Code)
	}
	if wantCode > 399 {
		return nil
	}
	got := &configdump.Wrapper{}
	if err := got.UnmarshalJSON(rr.Body.Bytes()); err != nil {
		t.Fatal(err.Error())
	}
	return got
}

// fixedIdentityAuthenticator authenticates every XDS client with the given identity.
type fixedIdentityAuthenticator string

func (a fixedIdentityAuthenticator) AuthenticatorType() string { return "fixed" }

func (a fixedIdentityAuthenticator) Authenticate(security.AuthContext) (*security.Caller, error) {
	return &security.Caller{Identities: []string{string(a)}}, nil
}

// dynamicModulePullSecret returns the image pull secret that a DynamicModule ECDS resource carries for the agent.
func dynamicModulePullSecret(t *testing.T, resource *anypb.Any) string {
	t.Helper()
	tce, err := protoconv.UnmarshalAny[core.TypedExtensionConfig](resource)
	assert.NoError(t, err)
	filter, err := tce.GetTypedConfig().UnmarshalNew()
	assert.NoError(t, err)
	var config *anypb.Any
	switch f := filter.(type) {
	case *httpdynamic.DynamicModuleFilter:
		config = f.FilterConfig
	case *networkdynamic.DynamicModuleNetworkFilter:
		config = f.FilterConfig
	default:
		t.Fatalf("unexpected DynamicModule filter type %T", filter)
	}
	envelope, err := protoconv.UnmarshalAny[udpa.TypedStruct](config)
	assert.NoError(t, err)
	return envelope.GetValue().GetFields()["pullSecret"].GetStringValue()
}

// The image pull secret istiod sends to the agent with a DynamicModule filter must not be served by the config dump.
func TestConfigDumpRedactsDynamicModulePullSecret(t *testing.T) {
	// Pull secrets are only sent to authenticated proxies, and the test server is not served over TLS.
	test.SetForTest(t, &security.AuthPlaintext, true)
	pullSecret := defaultPullSecret.Data[corev1.DockerConfigJsonKey]
	// The agent receives the secret base64 encoded.
	encodedPullSecret := base64.StdEncoding.EncodeToString(pullSecret)
	for name, pluginType := range map[string]extensions.PluginType{"http": extensions.PluginType_HTTP, "network": extensions.PluginType_NETWORK} {
		t.Run(name, func(t *testing.T) {
			s := xdsfake.NewFakeDiscoveryServer(t, xdsfake.FakeOptions{
				KubernetesObjects: []runtime.Object{defaultPullSecret},
				Configs: []config.Config{{
					Meta: config.Meta{Name: "native", Namespace: "default", GroupVersionKind: gvk.TrafficExtension},
					Spec: &extensions.TrafficExtension{FilterConfig: &extensions.TrafficExtension_DynamicModule{DynamicModule: &extensions.DynamicModuleConfig{
						Url: "oci://example.com/module:v1", ImagePullSecret: defaultPullSecret.Name, PluginName: "plugin", Type: pluginType,
					}}},
				}},
			})
			s.Discovery.Authenticators = []security.Authenticator{
				fixedIdentityAuthenticator(spiffe.Identity{TrustDomain: "cluster.local", Namespace: "default", ServiceAccount: "default"}.String()),
			}
			// DynamicModule extensions are only sent to proxies that opted in and have a known, supported version.
			ads := s.ConnectADS().WithType(v3.ExtensionConfigurationType).WithMetadata(model.NodeMetadata{
				ClusterID: constants.DefaultClusterName, IstioVersion: "1.33.0", EnableDynamicModules: true,
			})
			sent := ads.RequestResponseAck(t, &discovery.DiscoveryRequest{
				ResourceNames: []string{"extensions.istio.io/trafficextension/default.native"},
			})
			// The agent must receive the secret, otherwise the checks on the dump prove nothing.
			assert.Equal(t, len(sent.Resources), 1)
			assert.Equal(t, dynamicModulePullSecret(t, sent.Resources[0]), encodedPullSecret)

			dump, err := getConfigDump(t, s.Discovery, "test.default", 200).GetEcdsConfigDump()
			assert.NoError(t, err)
			assert.Equal(t, len(dump.EcdsFilters), 1)
			dumped := dump.EcdsFilters[0].EcdsFilter
			assert.Equal(t, dynamicModulePullSecret(t, dumped), "<Redacted>")
			for _, secret := range [][]byte{pullSecret, []byte(encodedPullSecret)} {
				if bytes.Contains(dumped.Value, secret) {
					t.Fatal("config dump contains the pull secret")
				}
			}
		})
	}
}

func TestDebugHandlers(t *testing.T) {
	s := xdsfake.NewFakeDiscoveryServer(t, xdsfake.FakeOptions{})
	req, err := http.NewRequest(http.MethodGet, "/debug", nil)
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	debug := http.HandlerFunc(s.Discovery.Debug)
	debug.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Errorf("Error in generatating debug endpoint list")
	}
}

func TestAdszWatches(t *testing.T) {
	s := xdsfake.NewFakeDiscoveryServer(t, xdsfake.FakeOptions{
		KubernetesObjects: []runtime.Object{mkPod("pod", "sa", "127.0.0.1", "node")},
	})

	// Wildcard WDS subscription: the watch is tracked but resource names are intentionally elided.
	wildcard := s.ConnectDeltaADS().WithType(v3.WorkloadType).
		WithID("sidecar~1.1.1.1~wildcard.default~default.svc.cluster.local")
	wildcard.Request(&discovery.DeltaDiscoveryRequest{})
	wildcard.ExpectResponse()

	// On-demand WDS subscription: subscribed and resolved names are tracked.
	ondemand := s.ConnectDeltaADS().WithType(v3.AddressType).
		WithID("ztunnel~2.2.2.2~ondemand.default~default.svc.cluster.local")
	ondemand.Request(&discovery.DeltaDiscoveryRequest{
		ResourceNamesSubscribe:   []string{"*"},
		ResourceNamesUnsubscribe: []string{"*"},
	})
	ondemand.ExpectEmptyResponse()
	ondemand.RequestResponseAck(&discovery.DeltaDiscoveryRequest{
		ResourceNamesSubscribe: []string{"/127.0.0.1"},
	})

	adsz := func(path string) xds.AdsClients {
		t.Helper()
		rr := httptest.NewRecorder()
		s.DiscoveryDebug.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("%v returned %v", path, rr.Code)
		}
		got := xds.AdsClients{}
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	full := adsz("/debug/adsz")
	assert.Equal(t, full.Total, 2)
	for _, c := range full.Connected {
		switch {
		case strings.HasPrefix(c.ConnectionID, "wildcard.default"):
			assert.Equal(t, c.WatchesSummary[v3.WorkloadType], xds.WatchSummary{Count: 0, Wildcard: true})
			assert.Equal(t, len(c.Watches[v3.WorkloadType]), 0)
		case strings.HasPrefix(c.ConnectionID, "ondemand.default"):
			assert.Equal(t, c.WatchesSummary[v3.AddressType], xds.WatchSummary{Count: 2, Wildcard: false})
			assert.Equal(t, sets.New(c.Watches[v3.AddressType]...), sets.New("/127.0.0.1", "Kubernetes//Pod/default/pod"))
		default:
			t.Fatalf("unexpected connection %v", c.ConnectionID)
		}
	}

	brief := adsz("/debug/adsz?brief")
	assert.Equal(t, brief.Total, 2)
	for _, c := range brief.Connected {
		assert.Equal(t, len(c.Watches), 0)
		if len(c.WatchesSummary) == 0 {
			t.Fatalf("connection %v missing watches summary", c.ConnectionID)
		}
	}
}

func TestDebugAuthorization(t *testing.T) {
	tests := []struct {
		name       string
		identities []string
		path       string
		wantAllow  bool
	}{
		{
			name:       "istio-system namespace allowed all endpoints",
			identities: []string{"spiffe://cluster.local/ns/istio-system/sa/istiod"},
			path:       "/debug/configz",
			wantAllow:  true,
		},
		{
			name:       "istio-system namespace allowed sidecarz",
			identities: []string{"spiffe://cluster.local/ns/istio-system/sa/istiod"},
			path:       "/debug/sidecarz",
			wantAllow:  true,
		},
		{
			name:       "non-istio-system namespace denied configz",
			identities: []string{"spiffe://cluster.local/ns/production/sa/payment"},
			path:       "/debug/configz",
			wantAllow:  false,
		},
		{
			name:       "non-istio-system namespace denied sidecarz",
			identities: []string{"spiffe://cluster.local/ns/production/sa/payment"},
			path:       "/debug/sidecarz",
			wantAllow:  false,
		},
		{
			name:       "non-istio-system namespace denied adsz",
			identities: []string{"spiffe://cluster.local/ns/malicious/sa/attacker"},
			path:       "/debug/adsz",
			wantAllow:  false,
		},
		{
			name:       "non-istio-system namespace allowed config_dump",
			identities: []string{"spiffe://cluster.local/ns/production/sa/payment"},
			path:       "/debug/config_dump",
			wantAllow:  true,
		},
		{
			name:       "non-istio-system namespace allowed ndsz",
			identities: []string{"spiffe://cluster.local/ns/production/sa/payment"},
			path:       "/debug/ndsz",
			wantAllow:  true,
		},
		{
			name:       "non-istio-system namespace allowed edsz",
			identities: []string{"spiffe://cluster.local/ns/production/sa/payment"},
			path:       "/debug/edsz",
			wantAllow:  true,
		},
		{
			name:       "allowed namespace via DEBUG_ENDPOINT_AUTH_ALLOWED_NAMESPACES",
			identities: []string{"spiffe://cluster.local/ns/non-system-ns/sa/some"},
			path:       "/debug/configz",
			wantAllow:  true,
		},
		{
			name:       "invalid identity denied",
			identities: []string{"not-a-spiffe-id"},
			path:       "/debug/configz",
			wantAllow:  false,
		},
		{
			name:       "empty identities denied",
			identities: []string{},
			path:       "/debug/configz",
			wantAllow:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := xdsfake.NewFakeDiscoveryServer(t, xdsfake.FakeOptions{})
			req, err := http.NewRequest(http.MethodGet, tt.path, nil)
			if err != nil {
				t.Fatal(err)
			}

			test.SetForTest(t, &features.DebugEndpointAuthAllowedNamespaces, sets.New("non-system-ns"))

			got := s.Discovery.AuthorizeDebugRequest(tt.identities, req)
			if got != tt.wantAllow {
				t.Errorf("AuthorizeDebugRequest() = %v, want %v", got, tt.wantAllow)
			}
		})
	}
}

// TestDebugProxyNamespaceRestriction verifies that non-system namespaces can only access
// debug info for proxies in their own namespace. This test would FAIL before the fix.
func TestDebugProxyNamespaceRestriction(t *testing.T) {
	test.SetForTest(t, &features.EnableDebugEndpointAuth, true)
	s := xdsfake.NewFakeDiscoveryServer(t, xdsfake.FakeOptions{})

	// Create a proxy in production namespace
	ads := s.ConnectADS().WithID("sidecar~10.0.0.1~test.production~production.svc.cluster.local")
	ads.RequestResponseAck(t, &discovery.DiscoveryRequest{TypeUrl: v3.ClusterType})

	tests := []struct {
		name       string
		callerNS   string
		proxyID    string
		wantStatus int
	}{
		{
			name:       "system namespace accesses any proxy",
			callerNS:   "istio-system",
			proxyID:    "test.production",
			wantStatus: 200,
		},
		{
			name:       "same namespace allowed",
			callerNS:   "production",
			proxyID:    "test.production",
			wantStatus: 200,
		},
		{
			name:       "cross-namespace denied",
			callerNS:   "staging",
			proxyID:    "test.production",
			wantStatus: 404, // Returns 404 when proxy not accessible
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, "/debug/config_dump?proxyID="+tt.proxyID, nil)

			// Inject caller namespace into context (simulating auth middleware)
			ctx := context.WithValue(req.Context(), xds.CallerNamespaceKey{}, tt.callerNS)
			req = req.WithContext(ctx)

			rr := httptest.NewRecorder()
			handler := http.HandlerFunc(s.Discovery.ConfigDump)
			handler.ServeHTTP(rr, req)

			assert.Equal(t, rr.Code, tt.wantStatus,
				"namespace=%s accessing proxyID=%s", tt.callerNS, tt.proxyID)
		})
	}
}

func TestDebugProxyNamespaceRestrictionAllowlist(t *testing.T) {
	test.SetForTest(t, &features.EnableDebugEndpointAuth, true)
	test.SetForTest(t, &features.DebugEndpointAuthAllowedNamespaces, sets.New("allowed-ns"))
	s := xdsfake.NewFakeDiscoveryServer(t, xdsfake.FakeOptions{})
	ads := s.ConnectADS().WithID("sidecar~10.0.0.1~test.production~production.svc.cluster.local")
	ads.RequestResponseAck(t, &discovery.DiscoveryRequest{TypeUrl: v3.ClusterType})

	for callerNS, want := range map[string]int{"allowed-ns": 200, "staging": 404} {
		req, _ := http.NewRequest(http.MethodGet, "/debug/config_dump?proxyID=test.production", nil)
		req = req.WithContext(context.WithValue(req.Context(), xds.CallerNamespaceKey{}, callerNS))
		rr := httptest.NewRecorder()
		http.HandlerFunc(s.Discovery.ConfigDump).ServeHTTP(rr, req)
		assert.Equal(t, rr.Code, want, "caller namespace "+callerNS)
	}
}

func TestConfigDumpExactProxyID(t *testing.T) {
	s := xdsfake.NewFakeDiscoveryServer(t, xdsfake.FakeOptions{})
	s.ConnectADS().WithID("sidecar~10.0.0.1~bar-7d9f8b-x2k9q.default~default.svc.cluster.local").
		RequestResponseAck(t, &discovery.DiscoveryRequest{TypeUrl: v3.ClusterType})
	s.ConnectADS().WithID("sidecar~10.0.0.2~foo-5c6d7e-abcde.default~default.svc.cluster.local").
		RequestResponseAck(t, &discovery.DiscoveryRequest{TypeUrl: v3.ClusterType})

	var barConID string
	for _, c := range s.Discovery.Clients() {
		if c.Proxy().ID == "bar-7d9f8b-x2k9q.default" {
			barConID = c.ID()
		}
	}
	if barConID == "" {
		t.Fatal("bar connection not found")
	}

	tests := []struct {
		proxyID  string
		wantCode int
	}{
		{proxyID: "bar-7d9f8b-x2k9q.default", wantCode: 200},
		{proxyID: barConID, wantCode: 200},
		{proxyID: "bar", wantCode: 404},
		{proxyID: "bar-7d9f8b", wantCode: 404},
		{proxyID: "bar-7d9f8b-x2k9q", wantCode: 404},
		{proxyID: "default", wantCode: 404},
		{proxyID: "-", wantCode: 404},
	}
	for _, tt := range tests {
		t.Run(tt.proxyID, func(t *testing.T) {
			getConfigDump(t, s.Discovery, tt.proxyID, tt.wantCode)
		})
	}
}

// TestStatusGenRequiresAuth verifies that StatusGen (XDS debug/syncz and config_dump)
// requires authentication. This prevents unauthenticated access on plaintext port 15010.
func TestStatusGenRequiresAuth(t *testing.T) {
	t.Run("auth enabled - unauthenticated rejected", func(t *testing.T) {
		test.SetForTest(t, &features.EnableDebugEndpointAuth, true)
		s := xdsfake.NewFakeDiscoveryServer(t, xdsfake.FakeOptions{})
		gen := xds.NewStatusGen(s.Discovery)
		proxy := &model.Proxy{
			ID:               "test.default",
			VerifiedIdentity: nil, // no auth - simulates plaintext connection
		}
		_, _, err := gen.Generate(proxy, &model.WatchedResource{TypeUrl: xds.TypeDebugSyncronization}, nil)
		if err == nil {
			t.Fatal("expected error for unauthenticated request")
		}
		assert.Equal(t, "rpc error: code = Unauthenticated desc = authentication required", err.Error())
	})

	t.Run("auth enabled - authenticated allowed", func(t *testing.T) {
		test.SetForTest(t, &features.EnableDebugEndpointAuth, true)
		s := xdsfake.NewFakeDiscoveryServer(t, xdsfake.FakeOptions{})
		gen := xds.NewStatusGen(s.Discovery)
		proxy := &model.Proxy{
			ID:               "test.istio-system",
			VerifiedIdentity: &spiffe.Identity{Namespace: "istio-system"},
		}
		_, _, err := gen.Generate(proxy, &model.WatchedResource{TypeUrl: xds.TypeDebugSyncronization}, nil)
		if err != nil {
			t.Fatalf("expected no error for authenticated request, got %v", err)
		}
	})

	t.Run("auth disabled - unauthenticated allowed", func(t *testing.T) {
		test.SetForTest(t, &features.EnableDebugEndpointAuth, false)
		s := xdsfake.NewFakeDiscoveryServer(t, xdsfake.FakeOptions{})
		gen := xds.NewStatusGen(s.Discovery)
		proxy := &model.Proxy{
			ID:               "test.default",
			VerifiedIdentity: nil, // no auth
		}
		_, _, err := gen.Generate(proxy, &model.WatchedResource{TypeUrl: xds.TypeDebugSyncronization}, nil)
		if err != nil {
			t.Fatalf("expected no error when auth disabled, got %v", err)
		}
	})
}

// TestStatusGenNamespaceRestriction verifies that StatusGen (XDS istio.io/debug/syncz
// and istio.io/debug/config_dump) enforces same-namespace restriction for non-system
// callers. Without this, an authenticated workload in any namespace can enumerate and
// dump config for proxies in other namespaces.
func TestStatusGenNamespaceRestriction(t *testing.T) {
	t.Run("syncz filters to caller namespace", func(t *testing.T) {
		test.SetForTest(t, &features.EnableDebugEndpointAuth, true)
		s := xdsfake.NewFakeDiscoveryServer(t, xdsfake.FakeOptions{})

		victim := s.ConnectADS().
			WithID("sidecar~10.0.0.1~victim.production~production.svc.cluster.local").
			WithMetadata(model.NodeMetadata{
				Namespace:   "production",
				ProxyConfig: &model.NodeMetaProxyConfig{},
			})
		victim.RequestResponseAck(t, &discovery.DiscoveryRequest{TypeUrl: v3.ClusterType})

		gen := xds.NewStatusGen(s.Discovery)

		cases := []struct {
			name         string
			callerNS     string
			wantVictimID bool
		}{
			{"system namespace sees all", "istio-system", true},
			{"same namespace sees victim", "production", true},
			{"cross namespace denied", "attacker", false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				caller := &model.Proxy{
					ID:               "caller." + tc.callerNS,
					VerifiedIdentity: &spiffe.Identity{Namespace: tc.callerNS},
				}
				res, _, err := gen.Generate(caller, &model.WatchedResource{TypeUrl: xds.TypeDebugSyncronization}, nil)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				saw := false
				for _, r := range res {
					if strings.Contains(r.Name, "victim.production") {
						saw = true
					}
				}
				assert.Equal(t, saw, tc.wantVictimID,
					fmt.Sprintf("caller ns=%s should see victim=%v", tc.callerNS, tc.wantVictimID))
			})
		}
	})

	t.Run("config_dump denies cross-namespace", func(t *testing.T) {
		test.SetForTest(t, &features.EnableDebugEndpointAuth, true)
		s := xdsfake.NewFakeDiscoveryServer(t, xdsfake.FakeOptions{})

		victim := s.ConnectADS().WithID("sidecar~10.0.0.1~victim.production~production.svc.cluster.local")
		victim.RequestResponseAck(t, &discovery.DiscoveryRequest{TypeUrl: v3.ClusterType})

		gen := xds.NewStatusGen(s.Discovery)

		cases := []struct {
			name     string
			callerNS string
			wantData bool
		}{
			{"system namespace allowed", "istio-system", true},
			{"same namespace allowed", "production", true},
			{"cross namespace denied", "attacker", false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				caller := &model.Proxy{
					ID:               "caller." + tc.callerNS,
					VerifiedIdentity: &spiffe.Identity{Namespace: tc.callerNS},
				}
				wr := &model.WatchedResource{
					TypeUrl:       xds.TypeDebugConfigDump,
					ResourceNames: sets.New("victim.production"),
				}
				res, _, err := gen.Generate(caller, wr, nil)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if tc.wantData {
					assert.Equal(t, len(res) > 0, true,
						fmt.Sprintf("caller ns=%s should get config_dump but got empty", tc.callerNS))
				} else {
					assert.Equal(t, len(res), 0,
						fmt.Sprintf("caller ns=%s must not receive config_dump for cross-namespace proxy", tc.callerNS))
				}
			})
		}
	})
}

// TestDebugGenPassesNamespaceContext verifies that DebugGen passes the caller namespace
// to the internal HTTP handler via CallerNamespaceKey context.
// This test FAILS without the fix (CallerNamespaceKey empty) and PASSES with the fix.
func TestDebugGenPassesNamespaceContext(t *testing.T) {
	var capturedNS string
	var handlerCalled bool
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/", func(w http.ResponseWriter, r *http.Request) {
		handlerCalled = true
		capturedNS, _ = r.Context().Value(xds.CallerNamespaceKey{}).(string)
		// Simulate what getDebugConnection does: if CallerNamespaceKey is empty,
		// the namespace check is skipped (security bug we're fixing)
		if capturedNS == "" {
			t.Fatal("CallerNamespaceKey not set in context - cross-namespace access would be allowed")
		}
		w.WriteHeader(http.StatusOK)
	})

	s := xdsfake.NewFakeDiscoveryServer(t, xdsfake.FakeOptions{})
	gen := xds.NewDebugGen(s.Discovery, "istio-system", mux)

	proxy := &model.Proxy{
		ID:               "test.production",
		VerifiedIdentity: &spiffe.Identity{Namespace: "production"},
	}
	watchedRes := &model.WatchedResource{
		TypeUrl:       v3.DebugType,
		ResourceNames: sets.New("config_dump"),
	}

	_, _, err := gen.Generate(proxy, watchedRes, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !handlerCalled {
		t.Fatal("handler was not called")
	}
	assert.Equal(t, "production", capturedNS, "caller namespace should be passed to handler")
}
