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
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	listener "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"

	networking "istio.io/api/networking/v1alpha3"

	"istio.io/istio/pilot/pkg/config/kube/crd"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	v3 "istio.io/istio/pilot/pkg/xds/v3"
	"istio.io/istio/pilot/test/xds"
	"istio.io/istio/pilot/test/xdstest"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/protocol"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/maps"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
	"istio.io/istio/pkg/util/sets"
	"istio.io/istio/pkg/workloadapi"
	xdsserver "istio.io/istio/pkg/xds"
)

func TestDeltaAds(t *testing.T) {
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{})
	ads := s.ConnectDeltaADS().WithType(v3.ClusterType)
	ads.RequestResponseAck(nil)
}

func TestDeltaAdsClusterUpdate(t *testing.T) {
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{})
	ads := s.ConnectDeltaADS().WithType(v3.EndpointType)
	nonce := ""
	sendEDSReqAndVerify := func(add, remove, expect []string) {
		t.Helper()
		res := ads.RequestResponseAck(&discovery.DeltaDiscoveryRequest{
			ResponseNonce:            nonce,
			ResourceNamesSubscribe:   add,
			ResourceNamesUnsubscribe: remove,
		})
		nonce = res.Nonce
		got := xdstest.MapKeys(xdstest.ExtractLoadAssignments(xdstest.UnmarshalClusterLoadAssignment(t, xdsserver.ResourcesToAny(res.Resources))))
		if !reflect.DeepEqual(expect, got) {
			t.Fatalf("expected clusters %v got %v", expect, got)
		}
	}

	sendEDSReqAndVerify([]string{"outbound|80||local.default.svc.cluster.local"}, nil, []string{"outbound|80||local.default.svc.cluster.local"})
	// Only send the one that is requested
	sendEDSReqAndVerify([]string{"outbound|81||local.default.svc.cluster.local"}, nil, []string{"outbound|81||local.default.svc.cluster.local"})
	ads.Request(&discovery.DeltaDiscoveryRequest{
		ResponseNonce:            nonce,
		ResourceNamesUnsubscribe: []string{"outbound|81||local.default.svc.cluster.local"},
	})
	ads.ExpectNoResponse()
}

func TestDeltaCDS(t *testing.T) {
	base := sets.New("BlackHoleCluster", "PassthroughCluster", "InboundPassthroughCluster")
	assertResources := func(resp *discovery.DeltaDiscoveryResponse, names ...string) {
		t.Helper()
		got := slices.Map(resp.Resources, (*discovery.Resource).GetName)

		assert.Equal(t, sets.New(got...), sets.New(names...).Merge(base))
	}
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{})
	spamDebugEndpointsToDetectRace(t, s)
	addTestClientEndpoints(s.MemRegistry)
	s.MemRegistry.AddHTTPService(edsIncSvc, edsIncVip, 8080)
	s.MemRegistry.SetEndpoints(edsIncSvc, "",
		newEndpointWithAccount("127.0.0.1", "hello-sa", "v1"))
	// Wait until the above debounce, to ensure we can precisely check XDS responses without spurious pushes
	s.EnsureSynced(t)

	ads := s.ConnectDeltaADS().WithID("sidecar~127.0.0.1~test.default~default.svc.cluster.local")

	// Initially we get everything
	ads.Request(&discovery.DeltaDiscoveryRequest{
		ResourceNamesSubscribe: []string{},
	})
	resp := ads.ExpectResponse()
	assertResources(resp, "outbound|80||test-1.default", "outbound|8080||eds.test.svc.cluster.local", "inbound|80||")
	assert.Equal(t, resp.RemovedResources, nil)

	// On remove, just get the removal
	s.MemRegistry.RemoveService("test-1.default")
	resp = ads.ExpectResponse()
	assertResources(resp, "inbound|80||") // currently we always send the inbound stuff. Not ideal, but acceptable
	assert.Equal(t, resp.RemovedResources, []string{"outbound|80||test-1.default"})

	// Another removal should behave the same
	s.MemRegistry.RemoveService("eds.test.svc.cluster.local")
	resp = ads.ExpectResponse()
	assertResources(resp)
	assert.Equal(t, resp.RemovedResources, []string{"inbound|80||", "outbound|8080||eds.test.svc.cluster.local"})
}

// TestDeltaNackUnsubscribedType is a regression test: a NACK (ErrorDetail set) for a type the
// stream never subscribed to must not dereference a nil WatchedResource. Before the fix this
// panicked in the stream handler goroutine and crashed istiod mesh-wide.
func TestDeltaNackUnsubscribedType(t *testing.T) {
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{})
	s.EnsureSynced(t)

	ads := s.ConnectDeltaADS().WithID("sidecar~127.0.0.1~test.default~default.svc.cluster.local")

	// First request on the stream is a NACK for CDS, which was never subscribed.
	ads.Request(&discovery.DeltaDiscoveryRequest{
		TypeUrl:     v3.ClusterType,
		ErrorDetail: &spb.Status{Code: int32(codes.InvalidArgument), Message: "nack for unsubscribed type"},
	})
	// A NACK is not responded to, and istiod must stay alive rather than panic.
	ads.ExpectNoResponse()

	// Prove the control plane is still serving by completing a normal subscription.
	if resp := ads.RequestResponseAck(&discovery.DeltaDiscoveryRequest{TypeUrl: v3.ClusterType}); resp == nil {
		t.Fatal("expected a CDS response after NACK of an unsubscribed type, got nil")
	}
}

func TestDeltaCDSReconnect(t *testing.T) {
	base := sets.New("BlackHoleCluster", "PassthroughCluster", "InboundPassthroughCluster")
	assertResources := func(resp *discovery.DeltaDiscoveryResponse, names ...string) {
		t.Helper()
		got := slices.Map(resp.Resources, (*discovery.Resource).GetName)

		assert.Equal(t, sets.New(got...), sets.New(names...).Merge(base))
	}
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{})
	addTestClientEndpoints(s.MemRegistry)
	s.MemRegistry.AddHTTPService(edsIncSvc, edsIncVip, 8080)
	s.MemRegistry.SetEndpoints(edsIncSvc, "",
		newEndpointWithAccount("127.0.0.1", "hello-sa", "v1"))
	// Wait until the above debounce, to ensure we can precisely check XDS responses without spurious pushes
	s.EnsureSynced(t)

	ads := s.ConnectDeltaADS()

	// Initially we get everything
	resp := ads.RequestResponseAck(&discovery.DeltaDiscoveryRequest{})
	assertResources(resp, "outbound|80||test-1.default", "outbound|8080||eds.test.svc.cluster.local")
	assert.Equal(t, resp.RemovedResources, nil)

	// Disconnect and remove a service
	ads.Cleanup()
	s.MemRegistry.RemoveService("test-1.default")
	s.MemRegistry.AddHTTPService("eds2.test.svc.cluster.local", "10.10.1.3", 8080)
	s.EnsureSynced(t)
	ads = s.ConnectDeltaADS()
	resp = ads.RequestResponseAck(&discovery.DeltaDiscoveryRequest{
		InitialResourceVersions: map[string]string{
			"outbound|80||test-1.default":               "",
			"outbound|8080||eds.test.svc.cluster.local": "",
		},
	})
	assertResources(resp, "outbound|8080||eds.test.svc.cluster.local", "outbound|8080||eds2.test.svc.cluster.local")
	assert.Equal(t, resp.RemovedResources, []string{"outbound|80||test-1.default"})

	// Another removal should behave the same
	s.MemRegistry.RemoveService("eds.test.svc.cluster.local")
	resp = ads.ExpectResponse()
	// ACK
	ads.Request(&discovery.DeltaDiscoveryRequest{
		TypeUrl:       resp.TypeUrl,
		ResponseNonce: resp.Nonce,
	})
	assertResources(resp)
	assert.Equal(t, resp.RemovedResources, []string{"outbound|8080||eds.test.svc.cluster.local"})

	// Another removal should behave the same
	s.MemRegistry.RemoveService("eds2.test.svc.cluster.local")
	resp = ads.ExpectResponse()
	assertResources(resp)
	assert.Equal(t, resp.RemovedResources, []string{"outbound|8080||eds2.test.svc.cluster.local"})
}

func TestDeltaEDS(t *testing.T) {
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{
		ConfigString: mustReadFile(t, "tests/testdata/config/destination-rule-locality.yaml"),
	})
	addTestClientEndpoints(s.MemRegistry)
	s.MemRegistry.AddHTTPService(edsIncSvc, edsIncVip, 8080)
	s.MemRegistry.SetEndpoints(edsIncSvc, "",
		newEndpointWithAccount("127.0.0.1", "hello-sa", "v1"))

	// Wait until the above debounce, to ensure we can precisely check XDS responses without spurious pushes
	s.EnsureSynced(t)

	ads := s.ConnectDeltaADS().WithType(v3.EndpointType)
	ads.Request(&discovery.DeltaDiscoveryRequest{
		ResourceNamesSubscribe: []string{"outbound|80||test-1.default"},
	})
	resp := ads.ExpectResponse()
	if len(resp.Resources) != 1 || resp.Resources[0].Name != "outbound|80||test-1.default" {
		t.Fatalf("received unexpected eds resource %v", resp.Resources)
	}
	if len(resp.RemovedResources) != 0 {
		t.Fatalf("received unexpected removed eds resource %v", resp.RemovedResources)
	}

	ads.Request(&discovery.DeltaDiscoveryRequest{
		ResourceNamesSubscribe: []string{"outbound|8080||" + edsIncSvc},
	})
	resp = ads.ExpectResponse()
	if len(resp.Resources) != 1 || resp.Resources[0].Name != "outbound|8080||"+edsIncSvc {
		t.Fatalf("received unexpected eds resource %v", resp.Resources)
	}
	if len(resp.RemovedResources) != 0 {
		t.Fatalf("received unexpected removed eds resource %v", resp.RemovedResources)
	}

	// update endpoint
	s.MemRegistry.SetEndpoints(edsIncSvc, "",
		newEndpointWithAccount("127.0.0.2", "hello-sa", "v1"))
	resp = ads.ExpectResponse()
	if len(resp.Resources) != 1 || resp.Resources[0].Name != "outbound|8080||"+edsIncSvc {
		t.Fatalf("received unexpected eds resource %v", resp.Resources)
	}
	if len(resp.RemovedResources) != 0 {
		t.Fatalf("received unexpected removed eds resource %v", resp.RemovedResources)
	}

	t.Logf("update svc")
	// update svc, only send the eds for this service
	s.MemRegistry.AddHTTPService(edsIncSvc, "10.10.1.3", 8080)

	resp = ads.ExpectResponse()
	if len(resp.Resources) != 1 || resp.Resources[0].Name != "outbound|8080||"+edsIncSvc {
		t.Fatalf("received unexpected eds resource %v", resp.Resources)
	}
	if len(resp.RemovedResources) != 0 {
		t.Fatalf("received unexpected removed eds resource %v", resp.RemovedResources)
	}

	// delete svc, only send eds for this service
	s.MemRegistry.RemoveService(edsIncSvc)

	// service deletion pushes and EDS update for the service with empty endpoints
	resp = ads.ExpectResponse()
	if len(resp.Resources) != 1 || resp.Resources[0].Name != "outbound|8080||"+edsIncSvc {
		t.Fatalf("received unexpected eds resource %v", resp.Resources)
	}
	cla := &endpoint.ClusterLoadAssignment{}
	if err := resp.Resources[0].Resource.UnmarshalTo(cla); err != nil {
		t.Fatalf("invalid eds push: %s", err)
	}
	if len(cla.Endpoints) > 0 {
		t.Fatalf("received non-empty endpoints for service: %v", cla)
	}
	if len(resp.RemovedResources) != 0 {
		t.Fatalf("received unexpected removed eds resource %v", resp.RemovedResources)
	}
}

func TestDeltaEDSIgnoresSkippedConfigs(t *testing.T) {
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{})
	for i, vip := range []string{"10.0.0.1", "10.0.0.2"} {
		name := fmt.Sprintf("eds-%d.default.svc.cluster.local", i+1)
		s.MemRegistry.AddService(&model.Service{
			Hostname:       host.Name(name),
			DefaultAddress: vip,
			Attributes:     model.ServiceAttributes{Name: fmt.Sprintf("eds-%d", i+1), Namespace: "default"},
			Ports:          model.PortList{{Name: "http-main", Port: 80, Protocol: protocol.HTTP}},
		})
	}
	s.EnsureSynced(t)

	ads := s.ConnectDeltaADS().WithType(v3.EndpointType).WithNodeType(model.Waypoint)
	clusters := []string{
		"outbound|80||eds-1.default.svc.cluster.local",
		"outbound|80||eds-2.default.svc.cluster.local",
	}
	ads.RequestResponseAck(&discovery.DeltaDiscoveryRequest{ResourceNamesSubscribe: clusters})

	s.Discovery.Push(&model.PushRequest{
		ConfigsUpdated: sets.New(
			model.ConfigKey{Kind: kind.Endpoints, Name: "eds-1.default.svc.cluster.local", Namespace: "default"},
			model.ConfigKey{Kind: kind.VirtualService, Name: "unrelated", Namespace: "default"},
		),
	}, true)

	resp := ads.ExpectResponse()
	assert.Equal(t, slices.Map(resp.Resources, func(r *discovery.Resource) string { return r.Name }), clusters[:1])
}

func TestDeltaCredentialUpdatesSkipCDSAndLDS(t *testing.T) {
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{})
	s.MemRegistry.AddHTTPService("cred.default.svc.cluster.local", "10.0.0.1", 80)
	s.EnsureSynced(t)

	cds := s.ConnectDeltaADS().WithType(v3.ClusterType)
	cds.RequestResponseAck(nil)
	lds := s.ConnectDeltaADS().WithType(v3.ListenerType)
	lds.RequestResponseAck(nil)

	for _, cfg := range []model.ConfigKey{
		{Kind: kind.Secret, Name: "my-secret", Namespace: "default"},
		{Kind: kind.ConfigMap, Name: "kube-root-ca.crt", Namespace: "default"},
	} {
		s.Discovery.Push(&model.PushRequest{
			ConfigsUpdated: sets.New(cfg),
			Reason:         model.NewReasonStats(model.SecretTrigger),
		}, true)
		cds.ExpectNoResponse()
		lds.ExpectNoResponse()
	}

	s.MemRegistry.AddHTTPService("cred-2.default.svc.cluster.local", "10.0.0.2", 80)
	cds.ExpectResponse()
	lds.ExpectResponse()
}

func TestDeltaWorkloadAddressOnlyUpdate(t *testing.T) {
	test.SetForTest(t, &features.ScopedAddressPushes, true)
	store := newTestAmbientStore()
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{AmbientIndex: store})
	s.MemRegistry.AddHTTPService(edsIncSvc, edsIncVip, 8080)
	s.EnsureSynced(t)

	ads := s.ConnectDeltaADS().WithType(v3.EndpointType).WithNodeType(model.Router)
	ads.RequestResponseAck(&discovery.DeltaDiscoveryRequest{
		ResourceNamesSubscribe: []string{"outbound|8080||" + edsIncSvc},
	})
	ads.Request(&discovery.DeltaDiscoveryRequest{
		TypeUrl:                v3.WorkloadType,
		ResourceNamesSubscribe: []string{"*"},
	})
	resp := ads.ExpectEmptyResponse()
	assert.Equal(t, resp.TypeUrl, v3.WorkloadType)
	ads.Request(&discovery.DeltaDiscoveryRequest{TypeUrl: resp.TypeUrl, ResponseNonce: resp.Nonce})

	wl := &model.WorkloadInfo{Workload: &workloadapi.Workload{
		Uid:       "Kubernetes//Pod/default/x",
		Namespace: "default",
		Name:      "x",
	}}
	store.AddWorkloadInfo(wl)
	s.Discovery.ConfigUpdate(&model.PushRequest{
		AddressesUpdated: sets.New(wl.ResourceName()),
		ConfigsUpdated:   sets.New(model.ConfigKey{Kind: kind.Address, Name: wl.ResourceName()}),
	})
	resp = ads.ExpectResponse()
	assert.Equal(t, resp.TypeUrl, v3.WorkloadType)
	assert.Equal(t, len(resp.Resources), 1)
	assert.Equal(t, resp.Resources[0].Name, wl.ResourceName())
	got := &workloadapi.Workload{}
	assert.NoError(t, resp.Resources[0].Resource.UnmarshalTo(got))
	assert.Equal(t, got, wl.Workload)
	assert.Equal(t, len(resp.RemovedResources), 0)
	ads.Request(&discovery.DeltaDiscoveryRequest{TypeUrl: resp.TypeUrl, ResponseNonce: resp.Nonce})
	// Address-only pushes must not produce an EDS response on the same connection.
	ads.ExpectNoResponse()

	store.RemoveWorkloadInfo(wl)
	s.Discovery.ConfigUpdate(&model.PushRequest{
		AddressesUpdated: sets.New(wl.ResourceName()),
		ConfigsUpdated:   sets.New(model.ConfigKey{Kind: kind.Address, Name: wl.ResourceName()}),
	})
	resp = ads.ExpectResponse()
	assert.Equal(t, resp.TypeUrl, v3.WorkloadType)
	assert.Equal(t, len(resp.Resources), 0)
	assert.Equal(t, resp.RemovedResources, []string{wl.ResourceName()})
	ads.Request(&discovery.DeltaDiscoveryRequest{TypeUrl: resp.TypeUrl, ResponseNonce: resp.Nonce})
	ads.ExpectNoResponse()
}

func TestDeltaReconnectRequests(t *testing.T) {
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{
		Services: []*model.Service{
			{
				Hostname:       "adsupdate.example.com",
				DefaultAddress: "10.11.0.1",
				Ports: []*model.Port{
					{
						Name:     "http-main",
						Port:     2080,
						Protocol: protocol.HTTP,
					},
				},
				Attributes: model.ServiceAttributes{
					Name:      "adsupdate",
					Namespace: "default",
				},
			},
			{
				Hostname:       "adsstatic.example.com",
				DefaultAddress: "10.11.0.2",
				Ports: []*model.Port{
					{
						Name:     "http-main",
						Port:     2080,
						Protocol: protocol.HTTP,
					},
				},
				Attributes: model.ServiceAttributes{
					Name:      "adsstatic",
					Namespace: "default",
				},
			},
		},
	})

	const updateCluster = "outbound|2080||adsupdate.example.com"
	const staticCluster = "outbound|2080||adsstatic.example.com"
	ads := s.ConnectDeltaADS()
	// Send initial request
	res := ads.RequestResponseAck(&discovery.DeltaDiscoveryRequest{TypeUrl: v3.ClusterType})
	// we must get the cluster back
	if resn := xdstest.ExtractResource(res.Resources); !resn.Contains(updateCluster) || !resn.Contains(staticCluster) {
		t.Fatalf("unexpected resources: %v", resn)
	}

	// A push should get a response
	s.Discovery.ConfigUpdate(&model.PushRequest{Forced: true})
	ads.ExpectResponse()

	// Close the connection
	ads.Cleanup()

	// Service is removed while connection is closed
	s.MemRegistry.RemoveService("adsupdate.example.com")
	s.Discovery.ConfigUpdate(&model.PushRequest{
		ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: "adsupdate.example.com", Namespace: "default"}),
	})
	s.EnsureSynced(t)

	ads = s.ConnectDeltaADS()
	// Sometimes we get an EDS request first before CDS
	ads.RequestResponseAck(&discovery.DeltaDiscoveryRequest{
		TypeUrl:                v3.EndpointType,
		ResponseNonce:          "",
		ResourceNamesSubscribe: []string{"outbound|80||local.default.svc.cluster.local"},
	})

	// Now send initial CDS request
	res = ads.RequestResponseAck(&discovery.DeltaDiscoveryRequest{
		TypeUrl: v3.ClusterType,
		InitialResourceVersions: map[string]string{
			// This time we include the version map, since it is a reconnect
			staticCluster: "",
			updateCluster: "",
		},
	})

	// Expect that we send an EDS response even though there was no request
	resp := ads.ExpectResponse()
	if resp.TypeUrl != v3.EndpointType {
		t.Fatalf("unexpected response type %v. Expected dependent EDS response", resp.TypeUrl)
	}
	// we must NOT get the cluster back
	if resn := xdstest.ExtractResource(res.Resources); resn.Contains(updateCluster) || !resn.Contains(staticCluster) {
		t.Fatalf("unexpected resources: %v", resn)
	}
	// It should be removed
	if resn := sets.New(res.RemovedResources...); !resn.Contains(updateCluster) {
		t.Fatalf("unexpected remove resources: %v", resn)
	}
}

func init() {
	features.EnableAmbient = true
}

// testAmbientStore is a simple in-memory AmbientIndexes for testing.
type testAmbientStore struct {
	model.NoopAmbientIndexes
	mu        sync.Mutex
	addresses map[string]model.AddressInfo
}

func newTestAmbientStore() *testAmbientStore {
	return &testAmbientStore{
		addresses: map[string]model.AddressInfo{},
	}
}

func (s *testAmbientStore) AddressInformation(requests sets.String) ([]model.AddressInfo, sets.String) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(requests) == 0 {
		return maps.Values(s.addresses), nil
	}
	var infos []model.AddressInfo
	removed := sets.String{}
	for req := range requests {
		if _, found := s.addresses[req]; !found {
			removed.Insert(req)
		} else {
			infos = append(infos, s.addresses[req])
		}
	}
	return infos, removed
}

func (s *testAmbientStore) AddWorkloadInfo(infos ...*model.WorkloadInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, info := range infos {
		s.addresses[info.ResourceName()] = model.AddressInfo{
			Address: &workloadapi.Address{
				Type: &workloadapi.Address_Workload{
					Workload: info.Workload,
				},
			},
		}
	}
}

func (s *testAmbientStore) RemoveWorkloadInfo(info *model.WorkloadInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.addresses, info.ResourceName())
}

func (s *testAmbientStore) AddServiceInfo(infos ...*model.ServiceInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, info := range infos {
		s.addresses[info.ResourceName()] = model.AddressInfo{
			Address: &workloadapi.Address{
				Type: &workloadapi.Address_Service{
					Service: info.Service,
				},
			},
		}
	}
}

func (s *testAmbientStore) RemoveServiceInfo(info *model.ServiceInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.addresses, info.ResourceName())
}

func TestDeltaWDS(t *testing.T) {
	store := newTestAmbientStore()
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{
		AmbientIndex: store,
	})

	wlA := &model.WorkloadInfo{
		Workload: &workloadapi.Workload{
			Uid:       fmt.Sprintf("Kubernetes//Pod/%s/%s", "test", "a"),
			Namespace: "test",
			Name:      "a",
		},
	}
	wlB := &model.WorkloadInfo{
		Workload: &workloadapi.Workload{
			Uid:       fmt.Sprintf("Kubernetes//Pod/%s/%s", "test", "b"),
			Namespace: "test",
			Name:      "n",
		},
	}
	wlC := &model.WorkloadInfo{
		Workload: &workloadapi.Workload{
			Uid:       fmt.Sprintf("Kubernetes//Pod/%s/%s", "test", "c"),
			Namespace: "test",
			Name:      "c",
		},
	}
	svcA := &model.ServiceInfo{
		Service: &workloadapi.Service{
			Name:      "a",
			Namespace: "default",
			Hostname:  "a.default.svc.cluster.local",
		},
	}
	svcB := &model.ServiceInfo{
		Service: &workloadapi.Service{
			Name:      "b",
			Namespace: "default",
			Hostname:  "b.default.svc.cluster.local",
		},
	}
	svcC := &model.ServiceInfo{
		Service: &workloadapi.Service{
			Name:      "c",
			Namespace: "default",
			Hostname:  "c.default.svc.cluster.local",
		},
	}
	store.AddWorkloadInfo(wlA, wlB, wlC)
	store.AddServiceInfo(svcA, svcB, svcC)

	// Wait until the above debounce, to ensure we can precisely check XDS responses without spurious pushes
	s.EnsureSynced(t)

	ads := s.ConnectDeltaADS().WithType(v3.AddressType).WithID("ztunnel~1.1.1.1~test.default~default.svc.cluster.local")
	ads.Request(&discovery.DeltaDiscoveryRequest{
		ResourceNamesSubscribe: []string{"*"},
	})
	resp := ads.ExpectResponse()
	if len(resp.Resources) != 6 {
		t.Fatalf("received unexpected eds resource %v", resp.Resources)
	}
	if len(resp.RemovedResources) != 0 {
		t.Fatalf("received unexpected removed eds resource %v", resp.RemovedResources)
	}

	// simulate a svc update
	s.XdsUpdater.ConfigUpdate(&model.PushRequest{
		AddressesUpdated: sets.New(svcA.ResourceName()),
	})

	resp = ads.ExpectResponse()
	if len(resp.Resources) != 1 || resp.Resources[0].Name != svcA.ResourceName() {
		t.Fatalf("received unexpected address resource %v", resp.Resources)
	}
	if len(resp.RemovedResources) != 0 {
		t.Fatalf("received unexpected removed eds resource %v", resp.RemovedResources)
	}

	// simulate a svc delete
	store.RemoveServiceInfo(svcA)
	s.XdsUpdater.ConfigUpdate(&model.PushRequest{
		AddressesUpdated: sets.New(svcA.ResourceName()),
	})

	resp = ads.ExpectResponse()
	if len(resp.Resources) != 0 {
		t.Fatalf("received unexpected address resource %v", resp.Resources)
	}
	if len(resp.RemovedResources) != 1 || resp.RemovedResources[0] != svcA.ResourceName() {
		t.Fatalf("received unexpected removed eds resource %v", resp.RemovedResources)
	}

	// delete workload
	store.RemoveWorkloadInfo(wlA)
	// a pod delete event
	s.XdsUpdater.ConfigUpdate(&model.PushRequest{
		AddressesUpdated: sets.New(wlA.ResourceName()),
	})

	resp = ads.ExpectResponse()
	if len(resp.RemovedResources) != 1 || resp.RemovedResources[0] != wlA.ResourceName() {
		t.Fatalf("received unexpected removed wds resource %v", resp.RemovedResources)
	}
	if len(resp.Resources) != 0 {
		t.Fatalf("received unexpected wds resource %v", resp.Resources)
	}
}

func TestDeltaUnsub(t *testing.T) {
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{})

	ads := s.ConnectDeltaADS().WithID("sidecar~127.0.0.1~test.default~default.svc.cluster.local")

	runAssert := func(nonce string) {
		t.Helper()
		retry.UntilSuccessOrFail(t, func() error {
			sync := getSyncStatus(t, s.Discovery)
			if len(sync) != 1 {
				return fmt.Errorf("got %v sync status", len(sync))
			}
			if sync[0].ClusterSent != nonce {
				return fmt.Errorf("want %q, got %q for send", nonce, sync[0].ClusterSent)
			}
			if sync[0].ClusterAcked != nonce {
				return fmt.Errorf("want %q, got %q for ack", nonce, sync[0].ClusterAcked)
			}
			return nil
		})
	}
	// Initially we get everything
	resp := ads.RequestResponseAck(&discovery.DeltaDiscoveryRequest{
		ResourceNamesSubscribe: []string{},
	})
	runAssert(resp.Nonce)
	ads.Request(&discovery.DeltaDiscoveryRequest{
		ResourceNamesUnsubscribe: []string{"something"},
	})
	runAssert(resp.Nonce)
}

// TestDeltaGatewayWildcardTLSCleanup checks that ISTIO_MUTUAL gateway servers routing to wildcard DYNAMIC_DNS
// ServiceEntries share one internal cluster, which never changes with the routes, and that incremental pushes remove
// the internal listener once no server uses it, and the internal cluster once the gateway has no ISTIO_MUTUAL server.
func TestDeltaGatewayWildcardTLSCleanup(t *testing.T) {
	const (
		internalName = "wildcard_tls_internal"
		perTarget    = "outbound-wildcard-tls|"
		dfpCluster   = "outbound|443||*.shared.com"
		otherChain   = "outbound-wildcard-tls|443||*.other.com"
	)
	serviceEntry := func(name, host string) string {
		return fmt.Sprintf(`apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata: {name: %s, namespace: istio-system}
spec:
  hosts: [%q]
  ports: [{number: 443, name: tls, protocol: TLS}]
  location: MESH_EXTERNAL
  resolution: DYNAMIC_DNS
`, name, host)
	}
	gatewayRoute := func(name, ns, host string) string {
		return fmt.Sprintf(`apiVersion: networking.istio.io/v1
kind: VirtualService
metadata: {name: %s, namespace: %s}
spec:
  hosts: [%q]
  gateways: ["istio-system/egressgateway"]
  tcp:
  - match: [{port: 443, gateways: ["istio-system/egressgateway"]}]
    route: [{destination: {host: %q, port: {number: 443}}}]
`, name, ns, host, host)
	}
	gateway := `apiVersion: networking.istio.io/v1
kind: Gateway
metadata:
  name: egressgateway
  namespace: istio-system
spec:
  selector: {istio: egressgateway}
  servers:
  - port: {number: 443, name: tls-shared, protocol: TLS}
    hosts: ["*/*.shared.com"]
    tls: {mode: ISTIO_MUTUAL}
  - port: {number: 443, name: tls-other, protocol: TLS}
    hosts: ["*/*.other.com"]
    tls: {mode: ISTIO_MUTUAL}
`
	join := func(docs ...string) string { return strings.Join(docs, "---\n") }

	cases := []struct {
		name   string
		filter bool
		// teamBRoute adds a second VirtualService, in team-b, to *.shared.com.
		teamBRoute bool
		// change changes the config while the internal listener is in use.
		change func(s *xds.FakeDiscoveryServer)
		// listenerKept is whether the internal listener is still in use after the change.
		listenerKept bool
		// otherRouted is whether *.other.com has an internal chain after the change.
		otherRouted bool
		// clusterRemoved is whether the internal cluster is removed after the change.
		clusterRemoved bool
	}{
		{
			name:   "last VirtualService deleted",
			change: deleteShared(gvk.VirtualService, "team-a"),
		},
		{
			name:   "last VirtualService deleted, gateway cluster filtering",
			filter: true,
			change: deleteShared(gvk.VirtualService, "team-a"),
		},
		{
			name:         "VirtualService deleted, another one left",
			teamBRoute:   true,
			change:       deleteShared(gvk.VirtualService, "team-a"),
			listenerKept: true,
		},
		{
			name:   "ServiceEntry deleted",
			change: deleteShared(gvk.ServiceEntry, "istio-system"),
		},
		{
			name:         "unrelated ServiceEntry updated",
			listenerKept: true,
			change: func(s *xds.FakeDiscoveryServer) {
				if _, err := s.Store().Create(parseConfig(t, serviceEntry("unrelated", "*.unrelated.com"))); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:           "ISTIO_MUTUAL servers removed",
			clusterRemoved: true,
			change: func(s *xds.FakeDiscoveryServer) {
				if _, err := s.Store().Update(parseConfig(t, strings.ReplaceAll(gateway, "ISTIO_MUTUAL", "PASSTHROUGH"))); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:         "second destination routed",
			listenerKept: true,
			otherRouted:  true,
			change: func(s *xds.FakeDiscoveryServer) {
				if _, err := s.Store().Create(parseConfig(t, gatewayRoute("other", "team-a", "*.other.com"))); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	// The flags are set once per filter value, not per case: a push of a case's server can still run when the case
	// ends, and a flag write races with it.
	for _, filter := range []bool{false, true} {
		t.Run(fmt.Sprintf("filter=%v", filter), func(t *testing.T) {
			test.SetForTest(t, &features.EnableWildcardHostServiceEntriesForTLS, true)
			test.SetForTest(t, &features.FilterGatewayClusterConfig, filter)
			for _, tt := range cases {
				if tt.filter != filter {
					continue
				}
				t.Run(tt.name, func(t *testing.T) {
					configs := join(serviceEntry("shared", "*.shared.com"), serviceEntry("other", "*.other.com"), gateway,
						gatewayRoute("shared", "team-a", "*.shared.com"))
					if tt.teamBRoute {
						configs = join(configs, gatewayRoute("shared", "team-b", "*.shared.com"))
					}
					s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{ConfigString: configs})
					s.EnsureSynced(t)

					const id = "router~10.0.0.1~egressgateway.istio-system~istio-system.svc.cluster.local"
					meta := model.NodeMetadata{Labels: map[string]string{"istio": "egressgateway"}, Namespace: "istio-system"}
					// sent returns the resources of a type that the gateway has, as tracked by the server.
					sent := func(typeURL string) sets.String {
						for _, c := range s.Discovery.AllClients() {
							// The server updates the watched resources while it pushes, so read them under the proxy lock.
							p := c.Proxy()
							p.RLock()
							w, ok := p.DeepCloneWatchedResourcesLocked()[typeURL]
							names := w.ResourceNames.Copy()
							p.RUnlock()
							if ok {
								return names
							}
						}
						return nil
					}
					// internalChains returns the chain names of the internal listener as currently generated.
					internalChains := func() []string {
						l := xdstest.ExtractListener(internalName, s.Listeners(s.SetupProxy(&model.Proxy{
							Type: model.Router, IPAddresses: []string{"10.0.0.1"}, ConfigNamespace: "istio-system", Labels: meta.Labels, Metadata: &meta,
						})))
						return slices.Map(l.GetFilterChains(), func(fc *listener.FilterChain) string { return fc.Name })
					}
					noPerTargetClusters := func() error {
						for c := range sent(v3.ClusterType) {
							if strings.HasPrefix(c, perTarget) {
								return fmt.Errorf("per-target cluster %s sent", c)
							}
						}
						return nil
					}
					lds := s.ConnectDeltaADS().WithID(id).WithMetadata(meta).WithType(v3.ListenerType)
					cds := s.ConnectDeltaADS().WithID(id).WithMetadata(meta).WithType(v3.ClusterType)
					lds.Request(&discovery.DeltaDiscoveryRequest{})
					cds.Request(&discovery.DeltaDiscoveryRequest{})
					lds.ExpectResponse()
					cds.ExpectResponse()
					go lds.DrainResponses()
					go cds.DrainResponses()
					stopPushesOnCleanup(t, s, lds.Cleanup, cds.Cleanup)
					// The server records the sent resources after it sends the response, so wait for them.
					retry.UntilSuccessOrFail(t, func() error {
						if !sent(v3.ListenerType).Contains(internalName) {
							return fmt.Errorf("internal listener not sent")
						}
						for _, c := range []string{internalName, dfpCluster} {
							if !sent(v3.ClusterType).Contains(c) {
								return fmt.Errorf("cluster %s not sent", c)
							}
						}
						return nil
					}, retry.Timeout(5*time.Second))
					assert.NoError(t, noPerTargetClusters())
					// ownClusters leaves out the clusters of the unrelated ServiceEntry that a case creates.
					ownClusters := func() sets.String {
						return sets.New(slices.Filter(sets.SortedList(sent(v3.ClusterType)), func(c string) bool {
							return !strings.Contains(c, "unrelated")
						})...)
					}
					clustersBefore := ownClusters()

					tt.change(s)
					retry.UntilSuccessOrFail(t, func() error {
						if got := sent(v3.ListenerType).Contains(internalName); got != tt.listenerKept {
							return fmt.Errorf("internal listener sent: %v, want %v", got, tt.listenerKept)
						}
						if got := slices.Contains(internalChains(), otherChain); got != tt.otherRouted {
							return fmt.Errorf("internal chain %s: %v, want %v", otherChain, got, tt.otherRouted)
						}
						if got := sent(v3.ClusterType).Contains(internalName); got == tt.clusterRemoved {
							return fmt.Errorf("internal cluster sent: %v, want %v", got, !tt.clusterRemoved)
						}
						if tt.filter && sent(v3.ClusterType).Contains(dfpCluster) {
							return fmt.Errorf("cluster %s not removed", dfpCluster)
						}
						return nil
					}, retry.Timeout(5*time.Second))
					s.EnsureSynced(t)
					assert.Equal(t, sent(v3.ListenerType).Contains(internalName), tt.listenerKept)
					// The internal cluster does not depend on the routes, so it is neither removed nor rebuilt per destination.
					assert.Equal(t, sent(v3.ClusterType).Contains(internalName), !tt.clusterRemoved)
					assert.NoError(t, noPerTargetClusters())
					if tt.listenerKept {
						assert.Equal(t, ownClusters(), clustersBefore)
					}
				})
			}
		})
	}
}

// TestDeltaGatewayWildcardTLSSubsets checks that incremental pushes add and remove the dynamic forward proxy cluster of
// a DestinationRule subset of a wildcard DYNAMIC_DNS ServiceEntry on a gateway.
func TestDeltaGatewayWildcardTLSSubsets(t *testing.T) {
	test.SetForTest(t, &features.EnableWildcardHostServiceEntriesForTLS, true)
	const (
		v1 = "outbound|443|v1|*.shared.com"
		v2 = "outbound|443|v2|*.shared.com"
	)
	destinationRule := func(subsets ...string) string {
		dr := `apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata: {name: shared, namespace: istio-system}
spec:
  host: "*.shared.com"
  subsets:
`
		for _, subset := range subsets {
			dr += fmt.Sprintf("  - name: %s\n", subset)
		}
		return dr
	}
	configs := strings.Join([]string{`apiVersion: networking.istio.io/v1
kind: ServiceEntry
metadata: {name: shared, namespace: istio-system}
spec:
  hosts: ["*.shared.com"]
  ports: [{number: 443, name: tls, protocol: TLS}]
  location: MESH_EXTERNAL
  resolution: DYNAMIC_DNS
`, `apiVersion: networking.istio.io/v1
kind: Gateway
metadata: {name: egressgateway, namespace: istio-system}
spec:
  selector: {istio: egressgateway}
  servers:
  - port: {number: 443, name: tls, protocol: TLS}
    hosts: ["*/*.shared.com"]
    tls: {mode: ISTIO_MUTUAL}
`, `apiVersion: networking.istio.io/v1
kind: VirtualService
metadata: {name: shared, namespace: istio-system}
spec:
  hosts: ["*.shared.com"]
  gateways: ["istio-system/egressgateway"]
  tcp:
  - match: [{port: 443}]
    route: [{destination: {host: "*.shared.com", subset: v1, port: {number: 443}}}]
`, destinationRule("v1", "v2")}, "---\n")
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{ConfigString: configs})
	s.EnsureSynced(t)

	const id = "router~10.0.0.1~egressgateway.istio-system~istio-system.svc.cluster.local"
	meta := model.NodeMetadata{Labels: map[string]string{"istio": "egressgateway"}, Namespace: "istio-system"}
	sent := func() sets.String {
		for _, c := range s.Discovery.AllClients() {
			p := c.Proxy()
			p.RLock()
			w, ok := p.DeepCloneWatchedResourcesLocked()[v3.ClusterType]
			names := w.ResourceNames.Copy()
			p.RUnlock()
			if ok {
				return names
			}
		}
		return nil
	}
	cds := s.ConnectDeltaADS().WithID(id).WithMetadata(meta).WithType(v3.ClusterType)
	cds.Request(&discovery.DeltaDiscoveryRequest{})
	cds.ExpectResponse()
	go cds.DrainResponses()
	stopPushesOnCleanup(t, s, cds.Cleanup)
	// The server records the sent resources after it sends the response, so wait for them.
	retry.UntilSuccessOrFail(t, func() error {
		for _, c := range []string{v1, v2} {
			if !sent().Contains(c) {
				return fmt.Errorf("cluster %s not sent", c)
			}
		}
		return nil
	}, retry.Timeout(5*time.Second))

	if _, err := s.Store().Update(parseConfig(t, destinationRule("v1"))); err != nil {
		t.Fatal(err)
	}
	retry.UntilSuccessOrFail(t, func() error {
		if sent().Contains(v2) {
			return fmt.Errorf("cluster %s not removed", v2)
		}
		return nil
	}, retry.Timeout(5*time.Second))
	s.EnsureSynced(t)
	assert.Equal(t, sent().Contains(v1), true)
}

// stopPushesOnCleanup makes the test cleanup, before the flags set for the test are restored, wait for the push of the
// last config change, close the streams and wait until the server drops them. A push of the server can still run after
// the test ends, and a flag write then races with it.
func stopPushesOnCleanup(t *testing.T, s *xds.FakeDiscoveryServer, closeStreams ...func()) {
	t.Cleanup(func() {
		s.EnsureSynced(t)
		for _, closeStream := range closeStreams {
			closeStream()
		}
		retry.UntilSuccessOrFail(t, func() error {
			if n := len(s.Discovery.AllClients()); n != 0 {
				return fmt.Errorf("%d clients still connected", n)
			}
			return nil
		}, retry.Timeout(5*time.Second))
	})
}

// deleteShared deletes the config named "shared".
func deleteShared(kind config.GroupVersionKind, ns string) func(s *xds.FakeDiscoveryServer) {
	return func(s *xds.FakeDiscoveryServer) {
		s.Store().Delete(kind, "shared", ns, nil)
	}
}

func parseConfig(t *testing.T, yaml string) config.Config {
	t.Helper()
	configs, _, err := crd.ParseInputs(yaml)
	if err != nil || len(configs) != 1 {
		t.Fatalf("parse %q: %v", yaml, err)
	}
	return configs[0]
}

// TestDeltaCDSSidecarEgressPortChange verifies that updating the egress ports of a Sidecar resource
// for a multi-port service pushes the outbound clusters for newly allowed ports, and removes the clusters
// for ports that are no longer allowed, over Delta CDS.
// Regression test for https://github.com/istio/istio/issues/63513.
func TestDeltaCDSSidecarEgressPortChange(t *testing.T) {
	const svcHost = "ledger.default.svc.cluster.local"
	type egress struct {
		port uint32
		name string
	}
	p80 := egress{80, "http"}
	p8080 := egress{8080, "http-alt"}
	cases := []struct {
		name    string
		before  []egress
		after   []egress
		added   []string
		removed []string
	}{
		{
			name:    "swap port 80 for port 8080",
			before:  []egress{p80},
			after:   []egress{p8080},
			added:   []string{"outbound|8080||" + svcHost},
			removed: []string{"outbound|80||" + svcHost},
		},
		{
			name:   "add port 8080",
			before: []egress{p80},
			after:  []egress{p80, p8080},
			added:  []string{"outbound|8080||" + svcHost},
		},
		{
			name:    "remove port 8080",
			before:  []egress{p80, p8080},
			after:   []egress{p80},
			removed: []string{"outbound|8080||" + svcHost},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{})
			s.MemRegistry.AddService(&model.Service{
				Hostname:       svcHost,
				Attributes:     model.ServiceAttributes{Namespace: "default"},
				DefaultAddress: "10.10.0.10",
				Ports: model.PortList{
					{Name: "http", Port: 80, Protocol: protocol.HTTP},
					{Name: "http-alt", Port: 8080, Protocol: protocol.HTTP},
				},
			})
			sidecar := func(egressPorts []egress) config.Config {
				sc := &networking.Sidecar{}
				for _, e := range egressPorts {
					sc.Egress = append(sc.Egress, &networking.IstioEgressListener{
						Hosts: []string{"default/" + svcHost},
						Port:  &networking.SidecarPort{Number: e.port, Protocol: "HTTP", Name: e.name},
					})
				}
				return config.Config{
					Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Name: "web-egress", Namespace: "default"},
					Spec: sc,
				}
			}
			_, err := s.Store().Create(sidecar(tc.before))
			assert.NoError(t, err)
			s.EnsureSynced(t)

			id := "sidecar~127.0.0.1~web.default~default.svc.cluster.local"
			cds := s.ConnectDeltaADS().WithID(id).WithType(v3.ClusterType).WithTimeout(5 * time.Second)
			cdsResp := cds.RequestResponseAck(&discovery.DeltaDiscoveryRequest{})
			initial := sets.New(slices.Map(cdsResp.Resources, (*discovery.Resource).GetName)...)
			for _, e := range tc.before {
				assert.Equal(t, initial.Contains(fmt.Sprintf("outbound|%d||%s", e.port, svcHost)), true)
			}

			_, err = s.Store().Update(sidecar(tc.after))
			assert.NoError(t, err)

			cdsResp = cds.ResponseWithin(5 * time.Second)
			if cdsResp == nil {
				t.Fatalf("no Delta CDS response after Sidecar egress port update")
			}
			names := slices.Map(cdsResp.Resources, (*discovery.Resource).GetName)
			t.Logf("CDS after update: %v removed %v", names, cdsResp.RemovedResources)
			for _, c := range tc.added {
				assert.Equal(t, slices.Contains(names, c), true, "expected cluster %s to be pushed", c)
			}
			for _, c := range tc.removed {
				assert.Equal(t, slices.Contains(cdsResp.RemovedResources, c), true, "expected cluster %s to be removed", c)
			}
		})
	}
}
