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
package ambient

import (
	"cmp"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sv1 "sigs.k8s.io/gateway-api/apis/v1"

	"istio.io/api/label"
	apiv1alpha3 "istio.io/client-go/pkg/apis/networking/v1"
	clientsecurityv1beta1 "istio.io/client-go/pkg/apis/security/v1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/kube/kclient/clienttest"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/kube/multicluster"
	"istio.io/istio/pkg/maps"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
	"istio.io/istio/pkg/workloadapi"
	"istio.io/istio/tests/util/leak"
)

type ambientclients struct {
	pc    clienttest.TestClient[*corev1.Pod]
	sc    clienttest.TestClient[*corev1.Service]
	sec   clienttest.TestWriter[*corev1.Secret]
	ns    clienttest.TestWriter[*corev1.Namespace]
	grc   clienttest.TestWriter[*k8sv1.Gateway]
	gwcls clienttest.TestWriter[*k8sv1.GatewayClass]
	se    clienttest.TestWriter[*apiv1alpha3.ServiceEntry]
	we    clienttest.TestWriter[*apiv1alpha3.WorkloadEntry]
	pa    clienttest.TestWriter[*clientsecurityv1beta1.PeerAuthentication]
	authz clienttest.TestWriter[*clientsecurityv1beta1.AuthorizationPolicy]
}

type remoteAmbientClients struct {
	clusterID cluster.ID
	// generation is the key of the cluster generation these clients were built for.
	generation multicluster.ClusterGeneration
	*ambientclients
}

func (r *remoteAmbientClients) ResourceName() string {
	return string(r.clusterID)
}

// clusterGeneration identifies one generation of a remote cluster: its ID, plus the stop channel that
// is closed when that generation is torn down. A credential rotation replaces the generation, which a
// nested collection surfaces by rebuilding the cluster's contribution with the new stop channel.
type clusterGeneration struct {
	id   cluster.ID
	stop <-chan struct{}
}

func (c clusterGeneration) ResourceName() string {
	return string(c.id)
}

// clusterClients holds the ambient test clients for every cluster the multicluster controller knows
// about.
//
// They are built through the multicluster nested collection API, which is the only way to reach a
// cluster from outside the multicluster package: tests never hold a raw *Cluster. The local cluster's
// clients are the "local" collection and each remote cluster contributes a single-element collection
// built inside its own lifecycle, so a cluster's clients appear when it syncs and go away with it.
type clusterClients struct {
	// local is the config cluster's clients, which the ambient test server already owns.
	local *remoteAmbientClients
	// localID identifies local within the flattened collection.
	localID     cluster.ID
	collections krt.Collection[krt.Collection[*remoteAmbientClients]]
}

func (s *ambientTestServer) newClusterClients(t *testing.T, stop <-chan struct{}) *clusterClients {
	t.Helper()
	local := &remoteAmbientClients{
		clusterID:  s.clusterID,
		generation: s.mcController.ConfigCluster().Key(),
		ambientclients: &ambientclients{
			pc:    s.pc,
			sc:    s.sc,
			ns:    s.ns,
			grc:   s.grc,
			gwcls: s.gwcls,
			se:    s.se,
			we:    s.we,
			pa:    s.pa,
			authz: s.authz,
			sec:   s.sec,
		},
	}
	localCollection := krt.NewStaticCollection(nil, []*remoteAmbientClients{local},
		krt.WithName("LocalAmbientClients"), krt.WithStop(stop), krt.WithMetadata(s.mcController.ConfigCluster().Metadata()))

	return &clusterClients{
		local:   local,
		localID: s.clusterID,
		collections: multicluster.NestedCollectionFromLocalAndRemote(
			s.mcController,
			localCollection,
			func(ctx krt.HandlerContext, c multicluster.ClusterCollections) *krt.Collection[*remoteAmbientClients] {
				cl := c.Client()
				// krt.NewStaticCollection returns a concrete StaticCollection, so the interface value
				// has to be named to take its address.
				col := krt.NewStaticCollection(nil, []*remoteAmbientClients{{
					clusterID:  c.ID(),
					generation: c.Key(),
					ambientclients: &ambientclients{
						pc:    clienttest.NewDirectClient[*corev1.Pod, corev1.Pod, *corev1.PodList](t, cl),
						sc:    clienttest.NewDirectClient[*corev1.Service, corev1.Service, *corev1.ServiceList](t, cl),
						ns:    clienttest.NewWriter[*corev1.Namespace](t, cl),
						grc:   clienttest.NewWriter[*k8sv1.Gateway](t, cl),
						gwcls: clienttest.NewWriter[*k8sv1.GatewayClass](t, cl),
						se:    clienttest.NewWriter[*apiv1alpha3.ServiceEntry](t, cl),
						we:    clienttest.NewWriter[*apiv1alpha3.WorkloadEntry](t, cl),
						pa:    clienttest.NewWriter[*clientsecurityv1beta1.PeerAuthentication](t, cl),
						authz: clienttest.NewWriter[*clientsecurityv1beta1.AuthorizationPolicy](t, cl),
						sec:   clienttest.NewWriter[*corev1.Secret](t, cl),
					},
				}}, krt.WithName(fmt.Sprintf("AmbientClients[%s]", c.ID())), krt.WithStop(c.GetStop()), krt.WithMetadata(c.Metadata()))
				return &col
			},
			"GlobalAmbientClients",
			krt.NewOptionsBuilder(stop, "TestClients", nil),
		),
	}
}

// remotes returns the remote clusters' clients, sorted by cluster ID so that the order in which
// clusters happen to appear in the collection cannot change what a test does.
func (c *clusterClients) remotes() []*remoteAmbientClients {
	var out []*remoteAmbientClients
	for _, col := range c.collections.List() {
		for _, client := range col.List() {
			if client.clusterID != c.localID {
				out = append(out, client)
			}
		}
	}
	slices.SortFunc(out, func(a, b *remoteAmbientClients) int {
		return cmp.Compare(a.clusterID, b.clusterID)
	})
	return out
}

// all returns the local cluster's clients followed by remotes().
func (c *clusterClients) all() []*remoteAmbientClients {
	return append([]*remoteAmbientClients{c.local}, c.remotes()...)
}

// waitForRemotes blocks until exactly n remote clusters have contributed their clients, and returns
// them. A cluster only reaches the collection once it has completed its initial sync.
func (c *clusterClients) waitForRemotes(t *testing.T, n int) []*remoteAmbientClients {
	t.Helper()
	assert.EventuallyEqual(t, func() int { return len(c.remotes()) }, n)
	return c.remotes()
}

func TestAmbientMulticlusterIndex_WaypointForWorkloadTraffic(t *testing.T) {
	test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
	cases := []struct {
		name         string
		trafficType  string
		podAssertion func(s *ambientTestServer, c cluster.ID)
		svcAssertion func(s *ambientTestServer, svcKey string)
	}{
		{
			name:        "service traffic",
			trafficType: constants.ServiceTraffic,
			podAssertion: func(s *ambientTestServer, c cluster.ID) {
				s.t.Helper()
				// Test that there's no events for workloads in our cluster
				// as a result of our actions (we can't control pushes for
				// workloads from other clusters)
				s.assertNoMatchingEvent(s.t, c.String())
			},
			svcAssertion: func(s *ambientTestServer, _ string) {
				s.t.Helper()
				s.assertEvent(s.t, s.svcXdsName("svc2"))
			},
		},
		{
			name:        "all traffic",
			trafficType: constants.AllTraffic,
			podAssertion: func(s *ambientTestServer, _ cluster.ID) {
				s.t.Helper()
				s.assertEvent(s.t, s.podXdsName("pod1"))
			},
			svcAssertion: func(s *ambientTestServer, _ string) {
				s.t.Helper()
				s.assertEvent(s.t, s.svcXdsName("svc2"))
			},
		},
		{
			name:        "workload traffic",
			trafficType: constants.WorkloadTraffic,
			podAssertion: func(s *ambientTestServer, c cluster.ID) {
				s.t.Helper()
				s.assertEvent(s.t, s.podXdsName("pod1"))
			},
			svcAssertion: func(s *ambientTestServer, svcKey string) {
				s.t.Helper()
				s.assertNoMatchingEvent(s.t, svcKey)
			},
		},
		{
			name:        "no traffic",
			trafficType: constants.NoTraffic,
			podAssertion: func(s *ambientTestServer, c cluster.ID) {
				s.t.Helper()
				s.assertNoMatchingEvent(s.t, c.String())
			},
			svcAssertion: func(s *ambientTestServer, svcKey string) {
				s.t.Helper()
				s.assertNoMatchingEvent(s.t, svcKey)
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newAmbientTestServer(t, testC, testNW, "")
			s.AddSecret("s1", "c1") // overlapping ips
			s.AddSecret("s2", "c2") // Non-overlapping ips
			stop := test.NewStop(t)

			cc := s.newClusterClients(t, stop)
			remoteClients := cc.waitForRemotes(t, 2)
			clients := cc.all()

			// The per-cluster namespace collections already carry the cluster metadata, so they can be
			// nested and indexed as-is. Nothing is derived from them here (we only read them), so no
			// per-cluster stop channel is needed.
			namespaceCollections := multicluster.NestedCollectionFromLocalAndRemote(
				s.mcController,
				s.mcController.ConfigCluster().Namespaces(),
				func(ctx krt.HandlerContext, i multicluster.ClusterCollections) *krt.Collection[*corev1.Namespace] {
					return ptr.Of(i.Namespaces())
				},
				"GlobalNamespacesTest",
				krt.NewOptionsBuilder(stop, "TestNamespaces", nil),
			)
			namespacesByCluster := multicluster.NestedCollectionIndexByCluster(namespaceCollections)

			differentCIDRIPs := map[string]string{
				"waypoint": "10.1.0.10",
				"pod1":     "127.0.0.6",
				"svc2":     "10.1.0.1",
			}
			duplicateCIDRIPs := map[string]string{
				"waypoint": "10.0.0.10",
				"pod1":     "127.0.0.1",
				"svc2":     "10.0.0.1",
			}
			clusterToIPs := map[cluster.ID]map[string]string{
				"cluster0": duplicateCIDRIPs,
				"c1":       duplicateCIDRIPs,
				"c2":       differentCIDRIPs,
			}
			clusterToNetwork := map[cluster.ID]string{
				"cluster0": testNW,
				"c1":       "testnetwork-2", // overlapping ips
				"c2":       testNW,          // different ips
			}
			networkGatewayIps := map[cluster.ID]string{ // these have to be global
				"cluster0": "77.1.2.4",
				"c1":       "77.1.2.49",
				"c2":       "", // c2 and cluster0 share the same network, so no gw
			}
			for _, client := range clients {
				// Test ambient index already creates istio-system namespace
				if client.clusterID != s.clusterID {
					client.ns.Create(&corev1.Namespace{
						ObjectMeta: metav1.ObjectMeta{
							Name:   systemNS,
							Labels: map[string]string{label.TopologyNetwork.Name: clusterToNetwork[client.clusterID]},
						},
					})
					client.ns.Create(&corev1.Namespace{
						ObjectMeta: metav1.ObjectMeta{
							Name:   testNS,
							Labels: map[string]string{label.TopologyNetwork.Name: clusterToNetwork[client.clusterID]},
						},
					})
					client.gwcls.Create(&k8sv1.GatewayClass{
						ObjectMeta: metav1.ObjectMeta{
							Name: constants.EastWestGatewayClassName,
						},
						Spec: k8sv1.GatewayClassSpec{
							ControllerName: constants.ManagedGatewayMeshController,
						},
					})

					// A cluster's network is read from the topology label on its own system namespace, so wait
					// for that namespace to reach the cluster's informer before making other assertions.
					assert.EventuallyEqual(t, func() string {
						collections := namespacesByCluster.Lookup(client.generation)
						if len(collections) == 0 {
							return ""
						}
						ns := collections[0].GetKey(systemNS)
						if ns == nil {
							return ""
						}
						return (*ns).Labels[label.TopologyNetwork.Name]
					}, clusterToNetwork[client.clusterID])
				}
				if networkGatewayIps[client.clusterID] != "" {
					s.addNetworkGatewayForClient(t, networkGatewayIps[client.clusterID], clusterToNetwork[client.clusterID], client.grc)
				}
				if networkGatewayIps[client.clusterID] != "" {
					s.addNetworkGatewayForClient(t, networkGatewayIps[client.clusterID], clusterToNetwork[client.clusterID], client.grc)
				}
			}

			// Need the namespaces to exist before creating services
			assert.EventuallyEqual(t, func() int {
				ns := s.namespaces.List()
				return len(ns)
			}, 2)

			for _, client := range clients {
				ips := clusterToIPs[client.clusterID]
				// These steps happen for every test regardless of traffic type.
				// It involves creating a waypoint for the specified traffic type
				// then creating a workload and a service with no annotations set
				// on these objects yet.
				s.addWaypointForClient(t, ips["waypoint"], "test-wp", c.trafficType, true, client.grc)

				s.addServiceForClient(t, "svc2",
					map[string]string{
						"istio.io/global": "true",
					},
					map[string]string{},
					[]int32{80}, map[string]string{"app": "a"}, ips["svc2"], client.sc)
				s.assertEvent(t, s.svcXdsName("svc2"))
			}

			// Service configuration needs to be uniform, so we add services to all clusters first,
			// then check for events
			events := make([]string, 0, len(clients))
			for _, client := range clients {
				ips := clusterToIPs[client.clusterID]
				s.addPodsForClient(t, ips["pod1"], "pod1", "sa1",
					map[string]string{"app": "a"}, nil, true, corev1.PodRunning, client.pc)
				if clusterToNetwork[client.clusterID] == clusterToNetwork[s.clusterID] {
					events = append(events, s.podXdsNameForCluster("pod1", client.clusterID))
				} else if networkGatewayIps[client.clusterID] != "" {
					events = append(events, fmt.Sprintf(
						"%s/SplitHorizonWorkload/ns1/east-west/%s/%s",
						clusterToNetwork[client.clusterID],
						networkGatewayIps[client.clusterID],
						s.svcXdsName("svc2"),
					))
				}
			}
			// the service sans get updated.
			events = append(events, s.svcXdsName("svc2"))
			s.assertEvent(t, events...)

			// Label the pod and check that the correct event is produced.
			s.labelPod(t, "pod1", testNS,
				map[string]string{"app": "a", label.IoIstioUseWaypoint.Name: "test-wp"})
			c.podAssertion(s, testC)

			// Label the service and check that the correct event is produced.
			s.labelService(t, "svc2", testNS,
				map[string]string{
					label.IoIstioUseWaypoint.Name: "test-wp",
					"istio.io/global":             "true",
				})
			c.svcAssertion(s, s.svcXdsName("svc2"))

			// clean up resources
			s.deleteService(t, "svc2")
			s.assertEvent(t, s.podXdsName("pod1"), s.svcXdsName("svc2"))
			s.deletePod(t, "pod1")
			s.assertEvent(t, s.podXdsName("pod1"))
			s.deleteWaypoint(t, "test-wp")

			for _, rc := range remoteClients {
				// Removing the service changes the WDS workload in that cluster due to service attachments.
				// Note that we should NOT get an event changing the service attachment in our local cluster.
				// We also get a service event because we lost an IP
				if clusterToNetwork[rc.clusterID] == clusterToNetwork[s.clusterID] {
					s.deleteServiceForClient(t, "svc2", rc.sc)
					s.assertEvent(t, s.podXdsNameForCluster("pod1", rc.clusterID), s.svcXdsName("svc2"))
					s.deletePodForClient(t, "pod1", rc.pc)
					s.assertEvent(t, s.podXdsNameForCluster("pod1", rc.clusterID))
				} else {
					s.deleteServiceForClient(t, "svc2", rc.sc)
					s.assertEvent(t, fmt.Sprintf(
						"%s/SplitHorizonWorkload/ns1/east-west/%s/%s",
						clusterToNetwork[rc.clusterID],
						networkGatewayIps[rc.clusterID],
						s.svcXdsName("svc2"),
					), s.svcXdsName("svc2"))
					s.deletePodForClient(t, "pod1", rc.pc)
				}
				s.deleteWaypointForClient(t, "test-wp", rc.grc)
			}
			s.clearEvents()
		})
	}
}

func TestMulticlusterAmbientIndex_ServicesForWaypoint(t *testing.T) {
	test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
	wpKey := model.WaypointKey{
		Namespace: testNS,
		Hostnames: []string{fmt.Sprintf("%s.%s.svc.company.com", "wp", testNS)},
		Addresses: []string{"10.0.0.1"},
		Network:   testNW,
	}
	t.Run("waypoint eds", func(t *testing.T) {
		s := newAmbientTestServer(t, testC, testNW, "")
		s.addService(t, "svc1",
			map[string]string{
				label.IoIstioUseWaypoint.Name: "wp",
				"istio.io/global":             "true",
			},
			map[string]string{},
			[]int32{80}, map[string]string{"app": "app1"}, "11.0.0.1")
		s.assertEvent(s.t, s.svcXdsName("svc1"))

		s.addWaypointSpecificAddress(t, "", s.hostnameForService("wp"), "wp", constants.AllTraffic, true)
		s.addService(t, "wp",
			map[string]string{},
			map[string]string{},
			[]int32{80}, map[string]string{"app": "waypoint"}, "10.0.0.1")
		s.assertEvent(s.t, s.svcXdsName("svc1"))

		s.addPodsForClient(t, "10.0.1.5", "wp-pod", "sa1",
			map[string]string{"app": "waypoint"}, nil, true, corev1.PodRunning, s.pc)
		// Event IDs do not have the namespace prefix for EDS
		s.assertEvent(s.t, "svc1.ns1.svc.company.com")
	})

	t.Run("hostname (multicluster but unused)", func(t *testing.T) {
		s := newAmbientTestServer(t, testC, testNW, "")
		s.addService(t, "svc1",
			map[string]string{label.IoIstioUseWaypoint.Name: "wp"},
			map[string]string{},
			[]int32{80}, map[string]string{"app": "app1"}, "11.0.0.1")
		s.assertEvent(s.t, s.svcXdsName("svc1"))

		s.addWaypointSpecificAddress(t, "", s.hostnameForService("wp"), "wp", constants.AllTraffic, true)
		s.addService(t, "wp",
			map[string]string{},
			map[string]string{},
			[]int32{80}, map[string]string{"app": "waypoint"}, "10.0.0.2")
		s.assertEvent(s.t, s.svcXdsName("svc1"))

		svc1Host := []*model.ServiceInfo{ptr.Flatten(s.services.GetKey(fmt.Sprintf("%s/%s", testNS, s.hostnameForService("svc1"))))}
		assert.Equal(t, len(svc1Host), 1)
		assert.EventuallyEqual(t, func() []*model.ServiceInfo {
			return s.ServicesForWaypoint(wpKey)
		}, svc1Host)
	})
	t.Run("ip (multicluster but unused)", func(t *testing.T) {
		s := newAmbientTestServer(t, testC, testNW, "")
		s.addService(t, "svc1",
			map[string]string{label.IoIstioUseWaypoint.Name: "wp"},
			map[string]string{},
			[]int32{80}, map[string]string{"app": "app1"}, "11.0.0.1")
		s.assertEvent(s.t, s.svcXdsName("svc1"))

		s.addWaypointSpecificAddress(t, "10.0.0.1", "", "wp", constants.AllTraffic, true)
		s.addService(t, "wp",
			map[string]string{},
			map[string]string{},
			[]int32{80}, map[string]string{"app": "waypoint"}, "10.0.0.1")
		s.assertEvent(s.t, s.svcXdsName("svc1"))

		svc1Host := []*model.ServiceInfo{ptr.Flatten(s.services.GetKey(fmt.Sprintf("%s/%s", testNS, s.hostnameForService("svc1"))))}
		assert.Equal(t, len(svc1Host), 1)
		assert.EventuallyEqual(t, func() []*model.ServiceInfo {
			return s.ServicesForWaypoint(wpKey)
		}, svc1Host)
	})
	t.Run("mixed (multicluster but unused)", func(t *testing.T) {
		s := newAmbientTestServer(t, testC, testNW, "")
		s.addService(t, "svc1",
			map[string]string{label.IoIstioUseWaypoint.Name: "wp"},
			map[string]string{},
			[]int32{80}, map[string]string{"app": "app1"}, "11.0.0.1")
		s.assertEvent(s.t, s.svcXdsName("svc1"))

		s.addWaypointSpecificAddress(t, "10.0.0.1", s.hostnameForService("wp"), "wp", constants.AllTraffic, true)
		s.addService(t, "wp",
			map[string]string{},
			map[string]string{},
			[]int32{80}, map[string]string{"app": "waypoint"}, "10.0.0.1")
		s.assertEvent(s.t, s.svcXdsName("svc1"))

		svc1Host := []*model.ServiceInfo{ptr.Flatten(s.services.GetKey(fmt.Sprintf("%s/%s", testNS, s.hostnameForService("svc1"))))}
		assert.Equal(t, len(svc1Host), 1)
		assert.EventuallyEqual(t, func() []*model.ServiceInfo {
			return s.ServicesForWaypoint(wpKey)
		}, svc1Host)
	})
}

func TestMulticlusterAmbientIndex_TestServiceMerging(t *testing.T) {
	test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
	s := newAmbientTestServer(t, testC, testNW, "")
	s.AddSecret("s1", "remote-cluster") // overlapping ips
	cc := s.newClusterClients(t, test.NewStop(t))

	const remoteNetwork = "remote-network"
	remoteClient := cc.waitForRemotes(t, 1)[0]
	localClient := cc.local
	remoteClient.ns.Create(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   systemNS,
			Labels: map[string]string{label.TopologyNetwork.Name: remoteNetwork},
		},
	})
	remoteClient.ns.Create(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: testNS,
		},
	})
	s.addServiceForClient(
		t, "svc2",

		map[string]string{},
		map[string]string{},
		[]int32{80}, map[string]string{"app": "a"}, "10.0.0.1", localClient.sc,
	)
	s.addServiceForClient(
		t, "svc2",
		map[string]string{},
		map[string]string{},
		[]int32{80}, map[string]string{"app": "a"}, "127.1.0.1", remoteClient.sc,
	)
	retry.UntilSuccessOrFail(t, func() error {
		svc := s.lookupService("ns1/svc2.ns1.svc.company.com")
		if svc == nil {
			return fmt.Errorf("service not found")
		}
		if svc.Scope == model.Global {
			return fmt.Errorf("expected service scope to be Local, got %s", svc.Scope)
		}
		if len(svc.Service.Addresses) != 1 {
			return fmt.Errorf("expected service to have 1 address, got %d", len(svc.Service.Addresses))
		}
		return nil
	})
	s.deleteService(t, "svc2")
	retry.UntilSuccessOrFail(t, func() error {
		svc := s.lookupService("ns1/svc2.ns1.svc.company.com")
		if svc != nil {
			return fmt.Errorf("expected service to be deleted, but it still exists")
		}
		return nil
	})
	s.labelServiceForClient(
		t, "svc2", testNS,
		map[string]string{"istio.io/global": "true"},
		remoteClient.sc,
	)
	retry.UntilSuccessOrFail(t, func() error {
		svc := s.lookupService("ns1/svc2.ns1.svc.company.com")
		if svc == nil {
			return fmt.Errorf("service not found")
		}
		if svc.Scope != model.Global {
			return fmt.Errorf("expected service scope to be Global, got %s", svc.Scope)
		}
		if len(svc.Service.Addresses) != 1 {
			return fmt.Errorf("expected service to have 1 addresses, got %d", len(svc.Service.Addresses))
		}
		return nil
	})
	// Add a service to local cluster
	s.addService(
		t, "svc2",
		map[string]string{"istio.io/global": "true"},
		map[string]string{},
		[]int32{80}, map[string]string{"app": "a"}, "10.0.0.1",
	)
	retry.UntilSuccessOrFail(t, func() error {
		svc := s.lookupService("ns1/svc2.ns1.svc.company.com")
		if svc == nil {
			return fmt.Errorf("service not found")
		}
		if svc.Scope != model.Global {
			return fmt.Errorf("expected service scope to be Global, got %s", svc.Scope)
		}
		if len(svc.Service.Addresses) != 2 {
			return fmt.Errorf("expected service to have 2 addresses, got %d", len(svc.Service.Addresses))
		}
		return nil
	})
}

func TestMulticlusterAmbientIndex_SplitHorizon(t *testing.T) {
	test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
	s := newAmbientTestServer(t, testC, testNW, "")
	// Test that we're propagating the trust domain correctly
	s.meshConfig.Mesh().TrustDomain = s.DomainSuffix
	s.AddSecret("s1", "remote-cluster") // overlapping ips
	cc := s.newClusterClients(t, test.NewStop(t))

	const remoteNetwork = "remote-network"
	remoteClient := cc.waitForRemotes(t, 1)[0]
	localClient := cc.local
	remoteClient.ns.Create(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   systemNS,
			Labels: map[string]string{label.TopologyNetwork.Name: remoteNetwork},
		},
	})
	remoteClient.ns.Create(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: testNS,
		},
	})
	networkGatewayIP := "172.0.1.2"
	s.addNetworkGatewayForClient(t, networkGatewayIP, remoteNetwork, remoteClient.grc)
	s.addServiceForClient(
		t, "svc2",
		map[string]string{
			"istio.io/global": "true",
		},
		map[string]string{},
		[]int32{80}, map[string]string{"app": "a"}, "10.0.0.1", localClient.sc,
	)
	s.addServiceForClient(
		t, "svc2",
		map[string]string{
			"istio.io/global": "true",
		},
		map[string]string{},
		[]int32{80}, map[string]string{"app": "a"}, "127.1.0.1", remoteClient.sc,
	)
	retry.UntilSuccessOrFail(t, func() error {
		svc := s.lookupService("ns1/svc2.ns1.svc.company.com")
		if svc == nil {
			return fmt.Errorf("service not found")
		}
		if svc.Scope != model.Global {
			return fmt.Errorf("expected service scope to be Global, got %s", svc.Scope)
		}
		gwwl := ptr.Flatten(s.workloads.GetKey("NetworkGateway/remote-network/172.0.1.2/0"))
		if gwwl == nil {
			return fmt.Errorf("expected network gateway workload to exist, but it does not")
		}
		if len(gwwl.Workload.Addresses) != 1 {
			return fmt.Errorf("expected network gateway workload to have addresses, got %v", gwwl.Workload.Addresses)
		}
		if gwwl.Workload.TrustDomain != s.DomainSuffix {
			return fmt.Errorf(
				"expected network gateway workload to have trust domain %s, got %s",
				s.DomainSuffix,
				gwwl.Workload.TrustDomain,
			)
		}
		expectedAddress := []uint8{172, 0, 1, 2}
		if !reflect.DeepEqual(gwwl.Workload.Addresses[0], expectedAddress) {
			return fmt.Errorf(
				"expected network gateway workload to have address %s, got %s",
				networkGatewayIP,
				gwwl.Workload.Addresses[0],
			)
		}
		return nil
	})

	s.addPodsForClient(t, "10.0.1.1", "pod1", "sa1",
		map[string]string{"app": "a"}, nil, true, corev1.PodRunning, localClient.pc)
	s.addPodsForClient(t, "127.0.0.1", "pod1-abc", "sa1",
		map[string]string{"app": "a"}, nil, true, corev1.PodRunning, remoteClient.pc)

	splitHorizonName := fmt.Sprintf("%s/SplitHorizonWorkload/ns1/east-west/%s/%s",
		remoteNetwork, networkGatewayIP, s.svcXdsName("svc2"))
	retry.UntilSuccessOrFail(t, func() error {
		ais := s.Lookup("ns1/svc2.ns1.svc.company.com")
		if len(ais) != 3 {
			return fmt.Errorf("expected 3 pods, got %d", len(ais))
		}
		shwl := ptr.Flatten(s.workloads.GetKey(splitHorizonName))
		if shwl == nil {
			return fmt.Errorf("expected split horizon workload to exist, but it does not")
		}
		if len(shwl.Workload.Addresses) != 0 {
			return fmt.Errorf("expected no addresses in split horizon workload, got %v", shwl.Workload.Addresses)
		}
		if !reflect.DeepEqual(
			shwl.Workload.NetworkGateway.Destination.(*workloadapi.GatewayAddress_Address).Address.Address,
			[]byte{172, 0, 1, 2},
		) {
			return fmt.Errorf(
				"expected split horizon workload to have network gateway address %s, got %s",
				networkGatewayIP,
				shwl.Workload.NetworkGateway.Destination.(*workloadapi.GatewayAddress_Address).Address.Address,
			)
		}
		if shwl.Workload.NetworkGateway.Destination.(*workloadapi.GatewayAddress_Address).Address.Network != remoteNetwork {
			return fmt.Errorf(
				"expected split horizon workload to have network %s, got %s",
				remoteNetwork,
				shwl.Workload.NetworkGateway.Destination.(*workloadapi.GatewayAddress_Address).Address.Network,
			)
		}
		if shwl.Workload.Capacity.GetValue() != 1 {
			return fmt.Errorf(
				"expected split horizon workload to have capacity 1, got %d",
				shwl.Workload.Capacity.GetValue(),
			)
		}
		if len(shwl.Workload.Addresses) != 0 {
			return fmt.Errorf(
				"expected no addresses in split horizon workload, got %v",
				shwl.Workload.Addresses,
			)
		}
		return nil
	})

	s.addPodsForClient(t, "127.0.0.2", "pod2", "sa1",
		map[string]string{"app": "a"}, nil, true, corev1.PodRunning, remoteClient.pc)
	s.assertEvent(t, s.podXdsName("pod1"), splitHorizonName, s.svcXdsName("svc2"))

	retry.UntilSuccessOrFail(t, func() error {
		ais := s.Lookup("ns1/svc2.ns1.svc.company.com")
		if len(ais) != 3 {
			return fmt.Errorf("expected 3 pods, got %d", len(ais))
		}
		shwl := ptr.Flatten(s.workloads.GetKey(splitHorizonName))
		if shwl == nil {
			return fmt.Errorf("expected split horizon workload to exist, but it does not")
		}
		if shwl.Workload.Capacity.GetValue() != 2 {
			return fmt.Errorf("expected split horizon workload to have capacity 2, got %d", shwl.Workload.Capacity.GetValue())
		}
		return nil
	})

	// Remove network gateway: Split horizon workload should be removed
	s.deleteNetworkGatewayForClient(t, "east-west", remoteClient.grc)
	assert.EventuallyEqual(t, func() int {
		return len(s.Lookup("ns1/svc2.ns1.svc.company.com"))
	}, 2) // 2 pods, no split horizon workload
	retry.UntilSuccessOrFail(t, func() error {
		if s.workloads.GetKey(splitHorizonName) != nil {
			return fmt.Errorf("expected split horizon workload to be removed, but it still exists")
		}
		return nil
	})

	// Add the network gateway back: Split horizon workload should be recreated
	s.addNetworkGatewayForClient(t, networkGatewayIP, remoteNetwork, remoteClient.grc)
	retry.UntilSuccessOrFail(t, func() error {
		ais := s.Lookup("ns1/svc2.ns1.svc.company.com")
		if len(ais) != 3 {
			return fmt.Errorf("expected 3 pods, got %d", len(ais))
		}
		shwl := ptr.Flatten(s.workloads.GetKey(splitHorizonName))
		if shwl == nil {
			return fmt.Errorf("expected split horizon workload to exist, but it does not")
		}
		if shwl.Workload.Capacity.GetValue() != 2 {
			return fmt.Errorf("expected split horizon workload to have capacity 2, got %d", shwl.Workload.Capacity.GetValue())
		}
		return nil
	})
	// make the service local local
	s.labelServiceForClient(t, "svc2", testNS, map[string]string{}, localClient.sc)
	s.labelServiceForClient(t, "svc2", testNS, map[string]string{}, remoteClient.sc)
	assert.EventuallyEqual(t, func() int {
		ais := s.Lookup("ns1/svc2.ns1.svc.company.com")
		return len(ais)
	}, 2)
	retry.UntilSuccessOrFail(t, func() error {
		if s.workloads.GetKey(splitHorizonName) != nil {
			return fmt.Errorf("expected split horizon workload to be removed, but it still exists")
		}
		return nil
	})

	// label remote cluster to have same network local and mark the service as global
	remoteClient.ns.Update(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   systemNS,
			Labels: map[string]string{label.TopologyNetwork.Name: testNW},
		},
	})

	s.labelServiceForClient(t, "svc2", testNS,
		map[string]string{"istio.io/global": "true"}, localClient.sc)
	s.labelServiceForClient(t, "svc2", testNS,
		map[string]string{"istio.io/global": "true"}, remoteClient.sc)
	s.assertEvent(
		t, s.podXdsNameForCluster("pod2", remoteClient.clusterID),
		s.podXdsNameForCluster("pod1-abc", remoteClient.clusterID),
	)
	assert.EventuallyEqual(t, func() int {
		ais := s.Lookup("ns1/svc2.ns1.svc.company.com")
		return len(ais)
	}, 4)

	// Finally, change the network back
	remoteClient.ns.Update(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   systemNS,
			Labels: map[string]string{label.TopologyNetwork.Name: remoteNetwork},
		},
	})

	assert.EventuallyEqual(t, func() int {
		ais := s.Lookup("ns1/svc2.ns1.svc.company.com")
		return len(ais)
	}, 3)
	s.assertEvent(
		t, s.podXdsNameForCluster("pod2", remoteClient.clusterID),
		s.podXdsNameForCluster("pod1-abc", remoteClient.clusterID),
		splitHorizonName,
	)
}

func TestMulticlusterAmbientIndex_SplitHorizonPreservesWaypoint(t *testing.T) {
	test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
	s := newAmbientTestServer(t, testC, testNW, "")
	s.meshConfig.Mesh().TrustDomain = s.DomainSuffix
	s.AddSecret("s1", "remote-cluster")
	cc := s.newClusterClients(t, test.NewStop(t))

	const remoteNetwork = "remote-network"
	remoteClient := cc.waitForRemotes(t, 1)[0]
	localClient := cc.local
	remoteClient.ns.Create(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   systemNS,
			Labels: map[string]string{label.TopologyNetwork.Name: remoteNetwork},
		},
	})
	remoteClient.ns.Create(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: testNS,
		},
	})
	networkGatewayIP := "172.0.1.2"
	s.addNetworkGatewayForClient(t, networkGatewayIP, remoteNetwork, remoteClient.grc)

	// Create a waypoint for the service
	s.addWaypointSpecificAddress(t, "10.0.0.10", "", "wp-svc", constants.AllTraffic, true)
	s.addService(t, "wp-svc",
		map[string]string{},
		map[string]string{},
		[]int32{80}, map[string]string{"app": "waypoint"}, "10.0.0.10")

	// Create a global service with ingress-use-waypoint on both clusters
	s.addServiceForClient(
		t, "svc1",
		map[string]string{
			"istio.io/global":               "true",
			label.IoIstioUseWaypoint.Name:   "wp-svc",
			"istio.io/ingress-use-waypoint": "true",
		},
		map[string]string{},
		[]int32{80}, map[string]string{"app": "a"}, "10.0.0.1", localClient.sc,
	)
	s.addServiceForClient(
		t, "svc1",
		map[string]string{
			"istio.io/global":               "true",
			label.IoIstioUseWaypoint.Name:   "wp-svc",
			"istio.io/ingress-use-waypoint": "true",
		},
		map[string]string{},
		[]int32{80}, map[string]string{"app": "a"}, "127.1.0.1", remoteClient.sc,
	)
	s.clearEvents()

	// Add local and remote workloads to trigger the SAN merge in SplitHorizonServices.
	// The remote pod must be on a different network so its SAN gets merged, which is
	// the code path where fields were being dropped.
	s.addPodsForClient(t, "10.0.1.1", "pod1", "sa1",
		map[string]string{"app": "a"}, nil, true, corev1.PodRunning, localClient.pc)
	s.addPodsForClient(t, "127.0.0.1", "pod1-remote", "sa-remote",
		map[string]string{"app": "a"}, nil, true, corev1.PodRunning, remoteClient.pc)

	// Wait for the SAN merge to happen — the service should have SANs from the remote workload.
	// This proves the SplitHorizonServices code path that creates a new ServiceInfo was hit.
	svcKey := s.svcXdsName("svc1")
	retry.UntilSuccessOrFail(t, func() error {
		svc := s.lookupService(fmt.Sprintf("%s/%s", testNS, s.hostnameForService("svc1")))
		if svc == nil {
			return fmt.Errorf("service not found")
		}
		if svc.Scope != model.Global {
			return fmt.Errorf("expected service scope to be Global, got %s", svc.Scope)
		}
		hasRemoteSAN := false
		for _, san := range svc.Service.SubjectAltNames {
			if strings.Contains(san, "sa-remote") {
				hasRemoteSAN = true
				break
			}
		}
		if !hasRemoteSAN {
			return fmt.Errorf("expected SANs to include remote workload SAN (sa-remote), got %v",
				svc.Service.SubjectAltNames)
		}
		// Now verify the fields that were previously dropped during SAN merge
		if !svc.Waypoint.IngressLabelPresent {
			return fmt.Errorf("expected Waypoint.IngressLabelPresent to be true, got false")
		}
		if !svc.Waypoint.IngressUseWaypoint {
			return fmt.Errorf("expected Waypoint.IngressUseWaypoint to be true, got false")
		}
		if svc.Source.Kind == 0 {
			return fmt.Errorf("expected Source.Kind to be preserved, got zero")
		}
		if len(svc.PortNames) == 0 {
			return fmt.Errorf("expected PortNames to be preserved, got empty")
		}
		return nil
	})

	// Verify ServicesWithWaypoint also returns the correct IngressUseWaypoint
	retry.UntilSuccessOrFail(t, func() error {
		svcs := s.ServicesWithWaypoint(svcKey)
		if len(svcs) == 0 {
			return fmt.Errorf("ServicesWithWaypoint returned 0 results")
		}
		if !svcs[0].IngressUseWaypoint {
			return fmt.Errorf("expected ServicesWithWaypoint to return IngressUseWaypoint=true, got false")
		}
		if svcs[0].WaypointHostname == "" {
			return fmt.Errorf("expected WaypointHostname to be set, got empty")
		}
		return nil
	})
}

func (s *ambientTestServer) DeleteSecret(secretName string) {
	s.t.Helper()
	s.sec.Delete(secretName, secretNamespace)
}

func (s *ambientTestServer) AddSecret(secretName, clusterID string) {
	kubeconfig++
	s.sec.CreateOrUpdate(makeSecret(secretNamespace, secretName, clusterCredential{clusterID, fmt.Appendf(nil, "kubeconfig-%d", kubeconfig)}))
}

// TestMulticlusterAmbientIndex_ClusterLifecycleNoLeak verifies that adding and then removing a
// remote cluster does not leak any goroutines backing that cluster's derived krt collections
// (e.g. the per-cluster node locality collection) or the informer handlers they register.
//
// The ambient index (and its top-level stop channel) lives on the parent test, while the
// add/remove cycles run in a subtest wrapped in leak.Check.
func TestMulticlusterAmbientIndex_ClusterLifecycleNoLeak(t *testing.T) {
	test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
	// Build the index WITHOUT starting the config cluster client. This lets us create the warmup
	// remote-cluster secret up front and have it processed as part of the very first sync, so that
	// waiting on HasSynced deterministically means "all global collections are wired up".
	s := newAmbientTestServerWithFlags(t, testC, testNW, FeatureFlags{
		DefaultAllowFromWaypoint:              features.DefaultAllowFromWaypoint,
		EnableK8SServiceSelectWorkloadEntries: features.EnableK8SServiceSelectWorkloadEntries,
	}, "", false /* runClient */)
	cl := s.mcController.ConfigCluster().Client()
	stop := test.NewStop(t)

	// Track the clusters through the nested collection API rather than a raw *Cluster collection. Each
	// remote cluster contributes one clusterGeneration carrying the stop channel of the generation that
	// produced it, which is what lets this test observe a credential rotation and the teardown of the
	// generation it replaced.
	generations := multicluster.NestedCollectionFromLocalAndRemote(
		s.mcController,
		krt.NewStaticCollection[clusterGeneration](nil, nil,
			krt.WithName("LocalGenerations"), krt.WithStop(stop), krt.WithMetadata(s.mcController.ConfigCluster().Metadata())),
		func(ctx krt.HandlerContext, c multicluster.ClusterCollections) *krt.Collection[clusterGeneration] {
			col := krt.NewStaticCollection(nil,
				[]clusterGeneration{{id: c.ID(), stop: c.GetStop()}},
				krt.WithName(fmt.Sprintf("Generation[%s]", c.ID())), krt.WithStop(c.GetStop()), krt.WithMetadata(c.Metadata()))
			return &col
		},
		"GlobalClusterGenerations",
		krt.NewOptionsBuilder(stop, "TestGenerations", nil),
	)
	remoteGenerations := func() []clusterGeneration {
		var out []clusterGeneration
		for _, col := range generations.List() {
			out = append(out, col.List()...)
		}
		return out
	}
	generationStop := func(id cluster.ID) <-chan struct{} {
		for _, g := range remoteGenerations() {
			if g.id == id {
				return g.stop
			}
		}
		return nil
	}

	waitRemoteClusters := func(t *testing.T, n int) {
		t.Helper()
		assert.EventuallyEqual(t, func() int { return len(remoteGenerations()) }, n)
	}

	// Warm-up: create a remote cluster BEFORE running the client. Global collections lazily wire up
	// per-cluster dependency handlers the first time they see a remote cluster; doing this as part of
	// the initial sync (gated by HasSynced) guarantees they are all created before leak.Check snapshots
	// its baseline. We intentionally do NOT remove this cluster: teardown is async, and leaving the
	// cluster in place keeps us in a stable, fully-initialized steady state. The subtests exercise
	// add/remove of a *second* cluster and must return to this baseline.
	s.AddSecret("s1", "remote-cluster-1")
	t.Cleanup(cl.Shutdown)
	cl.RunAndWait(test.NewStop(t))
	assert.EventuallyEqual(t, s.HasSynced, true)
	waitRemoteClusters(t, 1)

	t.Run("add-remove-cluster", func(t *testing.T) {
		leak.Check(t)

		s.AddSecret("s2", "remote-cluster-2")
		waitRemoteClusters(t, 2)

		s.DeleteSecret("s2")
		waitRemoteClusters(t, 1)
	})

	t.Run("update-then-remove-cluster", func(t *testing.T) {
		leak.Check(t)

		s.AddSecret("s2", "remote-cluster-2")
		waitRemoteClusters(t, 2)

		// Update the cluster: re-adding the secret with a fresh kubeconfig swaps in a new Cluster (new
		// stop + collections), tearing down the old one. This is the teardown path we verify doesn't
		// leak. The cluster count stays at 2 across the update, so waitRemoteClusters would return
		// immediately without the swap having propagated into the collection. The rotation is a new
		// generation, so it rebuilds the cluster's contribution: wait for remote-cluster-2 to be
		// reported with a stop channel other than the one it had.
		oldStop := generationStop("remote-cluster-2")
		if oldStop == nil {
			t.Fatal("remote-cluster-2 is not in the generations collection")
		}
		s.AddSecret("s2", "remote-cluster-2")
		assert.EventuallyEqual(t, func() bool {
			current := generationStop("remote-cluster-2")
			return current != nil && current != oldStop
		}, true, retry.Timeout(30*time.Second))
		<-oldStop

		// Remove so the subtest ends back at the single warm-up cluster, matching the leak.Check baseline.
		s.DeleteSecret("s2")
		waitRemoteClusters(t, 1)
	})
}

// TestMulticlusterAmbientIndex_CredentialRotationNetworkGateways verifies that a remote cluster's
// network gateways keep following the cluster after the cluster's credentials are rotated.
//
// A rotation replaces the cluster with a new generation (new client, informers and stop channel) and then
// stops the previous one. The network gateways are built from the cluster's gateways, so if they were built
// on the previous generation's collection, they would be frozen at the time of the rotation, or empty once
// that generation is stopped.
func TestMulticlusterAmbientIndex_CredentialRotationNetworkGateways(t *testing.T) {
	test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
	s := newAmbientTestServer(t, testC, testNW, "")
	s.meshConfig.Mesh().TrustDomain = s.DomainSuffix
	s.AddSecret("s1", "remote-cluster")
	stop := test.NewStop(t)
	cc := s.newClusterClients(t, stop)

	generationStop := s.remoteGenerationStop(stop, "remote-cluster")

	const remoteNetwork = "remote-network"
	const svcName = "ns1/svc2.ns1.svc.company.com"
	networkGatewayIP := "172.0.1.2"
	splitHorizonName := fmt.Sprintf("%s/SplitHorizonWorkload/ns1/east-west/%s/%s",
		remoteNetwork, networkGatewayIP, s.svcXdsName("svc2"))

	// populate creates what the remote cluster holds in the given generation's client: its network, a global
	// service, a network gateway and a pod.
	populate := func(remote *remoteAmbientClients) {
		remote.ns.Create(&corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:   systemNS,
				Labels: map[string]string{label.TopologyNetwork.Name: remoteNetwork},
			},
		})
		remote.ns.Create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNS}})
		s.addNetworkGatewayForClient(t, networkGatewayIP, remoteNetwork, remote.grc)
		s.addServiceForClient(t, "svc2", map[string]string{"istio.io/global": "true"}, map[string]string{},
			[]int32{80}, map[string]string{"app": "a"}, "127.1.0.1", remote.sc)
		s.addPodsForClient(t, "127.0.0.1", "pod1-abc", "sa1",
			map[string]string{"app": "a"}, nil, true, corev1.PodRunning, remote.pc)
	}
	assertSplitHorizon := func() {
		t.Helper()
		retry.UntilSuccessOrFail(t, func() error {
			if s.lookupService(svcName) == nil {
				return fmt.Errorf("service not found")
			}
			if ptr.Flatten(s.workloads.GetKey(splitHorizonName)) == nil {
				return fmt.Errorf("expected split horizon workload to exist, but it does not")
			}
			return nil
		}, retry.Timeout(10*time.Second))
	}

	s.addServiceForClient(t, "svc2", map[string]string{"istio.io/global": "true"}, map[string]string{},
		[]int32{80}, map[string]string{"app": "a"}, "10.0.0.1", cc.local.sc)
	remote := cc.waitForRemotes(t, 1)[0]
	populate(remote)
	assertSplitHorizon()

	// The rotation races with the building of the new generation's collections, so rotate a few times.
	for i := 0; i < 5; i++ {
		remote = s.rotateRemoteCluster(t, cc, remote, generationStop)
		populate(remote)
		assertSplitHorizon()

		// The new generation must follow changes in its own cluster. If its network gateways were built on the
		// previous generation's frozen collection, the deleted gateway would still be served.
		s.deleteNetworkGatewayForClient(t, "east-west", remote.grc)
		retry.UntilSuccessOrFail(t, func() error {
			if s.workloads.GetKey(splitHorizonName) != nil {
				return fmt.Errorf("expected split horizon workload to be removed, but it still exists")
			}
			return nil
		}, retry.Timeout(10*time.Second))
	}
}

// TestMulticlusterAmbientIndex_CredentialRotationWorkloads verifies that the workloads of a remote cluster
// keep following the cluster's services and waypoints after the cluster's credentials are rotated. The
// workloads are built from the cluster's services and waypoints, so if they were built on the previous
// generation's collections, a service or waypoint created after the rotation would never be attached.
func TestMulticlusterAmbientIndex_CredentialRotationWorkloads(t *testing.T) {
	test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
	s := newAmbientTestServer(t, testC, testNW, "")
	s.AddSecret("s1", "remote-cluster")
	stop := test.NewStop(t)
	cc := s.newClusterClients(t, stop)
	generationStop := s.remoteGenerationStop(stop, "remote-cluster")

	podName := s.podXdsNameForCluster("pod1", "remote-cluster")
	assertWorkload := func(svcName string, wantWaypoint bool) {
		t.Helper()
		retry.UntilSuccessOrFail(t, func() error {
			w := ptr.Flatten(s.workloads.GetKey(podName))
			if w == nil {
				return fmt.Errorf("workload %s not found", podName)
			}
			if _, ok := w.Workload.Services[s.svcXdsName(svcName)]; !ok {
				return fmt.Errorf("workload %s has services %v, expected %s", podName, maps.Keys(w.Workload.Services), svcName)
			}
			if got := w.Workload.Waypoint != nil; got != wantWaypoint {
				return fmt.Errorf("workload %s has waypoint %v, expected one: %v", podName, w.Workload.Waypoint, wantWaypoint)
			}
			return nil
		}, retry.Timeout(10*time.Second))
	}
	// populate creates what the remote cluster holds in the given generation's client: a namespace on the
	// local network, a global service and a pod that uses the waypoint "wp", which does not exist yet.
	populate := func(remote *remoteAmbientClients) {
		remote.ns.Create(&corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: systemNS, Labels: map[string]string{label.TopologyNetwork.Name: testNW}},
		})
		remote.ns.Create(&corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: testNS, Labels: map[string]string{label.TopologyNetwork.Name: testNW}},
		})
		s.addServiceForClient(t, "svc2", map[string]string{"istio.io/global": "true"}, map[string]string{},
			[]int32{80}, map[string]string{"app": "a"}, "10.0.0.2", remote.sc)
		s.addPodsForClient(t, "127.0.0.1", "pod1", "sa1",
			map[string]string{"app": "a", label.IoIstioUseWaypoint.Name: "wp"}, nil, true, corev1.PodRunning, remote.pc)
	}

	remote := cc.waitForRemotes(t, 1)[0]
	populate(remote)
	assertWorkload("svc2", false)

	// The rotation races with the building of the new generation's collections, so rotate a few times.
	for i := 0; i < 5; i++ {
		remote = s.rotateRemoteCluster(t, cc, remote, generationStop)
		populate(remote)
		assertWorkload("svc2", false)

		svcName := fmt.Sprintf("svc-after-rotation-%d", i)
		s.addServiceForClient(t, svcName, map[string]string{"istio.io/global": "true"}, map[string]string{},
			[]int32{80}, map[string]string{"app": "a"}, fmt.Sprintf("10.0.1.%d", i+1), remote.sc)
		s.addWaypointForClient(t, "10.0.2.1", "wp", constants.WorkloadTraffic, true, remote.grc)
		assertWorkload(svcName, true)
	}
}

// remoteGenerationStop returns a function that reports the stop channel of the current generation of the
// remote cluster, or nil if the cluster is not served.
func (s *ambientTestServer) remoteGenerationStop(stop <-chan struct{}, clusterID cluster.ID) func() <-chan struct{} {
	generations := multicluster.NestedCollectionFromLocalAndRemote(
		s.mcController,
		krt.NewStaticCollection[clusterGeneration](nil, nil,
			krt.WithName("LocalGenerations"), krt.WithStop(stop), krt.WithMetadata(s.mcController.ConfigCluster().Metadata())),
		func(ctx krt.HandlerContext, c multicluster.ClusterCollections) *krt.Collection[clusterGeneration] {
			col := krt.NewStaticCollection(nil,
				[]clusterGeneration{{id: c.ID(), stop: c.GetStop()}},
				krt.WithName(fmt.Sprintf("Generation[%s]", c.ID())), krt.WithStop(c.GetStop()), krt.WithMetadata(c.Metadata()))
			return &col
		},
		"GlobalClusterGenerations",
		krt.NewOptionsBuilder(stop, "TestGenerations", nil),
	)
	return func() <-chan struct{} {
		for _, col := range generations.List() {
			for _, g := range col.List() {
				if g.id == clusterID {
					return g.stop
				}
			}
		}
		return nil
	}
}

// rotateRemoteCluster rotates the credentials of the only remote cluster, waits for the previous generation
// to be stopped, and returns the clients of the new generation. Each generation has its own fake client, so
// the caller recreates the cluster's objects.
func (s *ambientTestServer) rotateRemoteCluster(
	t *testing.T, cc *clusterClients, prev *remoteAmbientClients, generationStop func() <-chan struct{},
) *remoteAmbientClients {
	t.Helper()
	oldStop := generationStop()
	if oldStop == nil {
		t.Fatal("the remote cluster is not served")
	}
	s.AddSecret("s1", string(prev.clusterID))
	assert.EventuallyEqual(t, func() bool {
		current := cc.remotes()
		return len(current) == 1 && current[0] != prev
	}, true)
	// The previous generation is stopped once the new one has synced.
	<-oldStop
	return cc.remotes()[0]
}

func TestMulticlusterAmbientIndex_NoDuplicateCanonicalServices(t *testing.T) {
	test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
	s := newAmbientTestServer(t, testC, testNW, "")
	s.AddSecret("s1", "remote-cluster")
	cc := s.newClusterClients(t, test.NewStop(t))

	const (
		remoteNetwork = "remote-network"
		squatterNS    = "squatter"
		genuineNS     = "genuine"
		svcName       = "app"
	)
	hostname := fmt.Sprintf("%s.%s.svc.%s", svcName, genuineNS, s.DomainSuffix)
	squatterKey := fmt.Sprintf("%s/%s", squatterNS, hostname)
	genuineKey := fmt.Sprintf("%s/%s", genuineNS, hostname)

	remoteClient := cc.waitForRemotes(t, 1)[0]
	localClient := cc.local

	localClient.ns.Create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: squatterNS}})
	remoteClient.ns.Create(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   systemNS,
			Labels: map[string]string{label.TopologyNetwork.Name: remoteNetwork},
		},
	})
	remoteClient.ns.Create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: genuineNS}})

	assertCanonicalState := func(wantSquatterCanonical bool, wantGenuineExists bool) {
		t.Helper()
		retry.UntilSuccessOrFail(t, func() error {
			sq := s.lookupService(squatterKey)
			if sq == nil {
				return fmt.Errorf("squatter service %s not found", squatterKey)
			}
			if sq.Service.Canonical != wantSquatterCanonical {
				return fmt.Errorf("squatter Service.Canonical = %v, want %v", sq.Service.Canonical, wantSquatterCanonical)
			}
			if got := sq.AsAddress.Address.GetService().GetCanonical(); got != wantSquatterCanonical {
				return fmt.Errorf("squatter precomputed AsAddress Canonical = %v, want %v", got, wantSquatterCanonical)
			}

			gen := s.lookupService(genuineKey)
			if wantGenuineExists {
				if gen == nil {
					return fmt.Errorf("genuine service %s not found", genuineKey)
				}
				if !gen.Service.Canonical {
					return fmt.Errorf("genuine Service.Canonical = false, want true")
				}
				if got := gen.AsAddress.Address.GetService().GetCanonical(); !got {
					return fmt.Errorf("genuine precomputed AsAddress Canonical = false, want true")
				}
			} else if gen != nil {
				return fmt.Errorf("expected genuine service %s to be deleted", genuineKey)
			}

			// Verify at most one canonical service exists for this hostname in the full index.
			canonicalNames := []string{}
			for _, addr := range s.All() {
				svc := addr.Address.GetService()
				if svc != nil && svc.Hostname == hostname && svc.Canonical {
					canonicalNames = append(canonicalNames, fmt.Sprintf("%s/%s", svc.Namespace, svc.Hostname))
				}
			}
			wantCanonical := squatterKey
			if wantGenuineExists {
				wantCanonical = genuineKey
			}
			if len(canonicalNames) != 1 || canonicalNames[0] != wantCanonical {
				return fmt.Errorf("canonical services for %s = %v, want [%s]", hostname, canonicalNames, wantCanonical)
			}
			return nil
		}, retry.Timeout(5*time.Second))
	}

	// Step 1: Local cluster has a ServiceEntry in "squatter" claiming app.genuine.svc.<domain>.
	// With no remote K8s Service yet, the ServiceEntry is canonical.
	s.addServiceEntryForClient(t, hostname, []string{"240.240.0.1"}, svcName, squatterNS, nil, []string{"10.0.0.50"}, localClient.se)
	assertCanonicalState(true, false)

	// Step 2: Remote cluster adds a global K8s Service in "genuine" with the same hostname.
	// Only the genuine K8s Service must be canonical; the local squatter ServiceEntry must lose canonical status.
	remoteClient.sc.CreateOrUpdate(generateService(
		svcName,
		genuineNS,
		map[string]string{"istio.io/global": "true"},
		map[string]string{},
		[]int32{80},
		map[string]string{"app": "genuine"},
		"127.1.0.10",
	))
	assertCanonicalState(false, true)

	// Step 3: Deleting the remote K8s Service restores canonical status to the local ServiceEntry.
	remoteClient.sc.Delete(svcName, genuineNS)
	assertCanonicalState(true, false)

	// Step 4: Re-adding the remote K8s Service demotes the local ServiceEntry again.
	remoteClient.sc.CreateOrUpdate(generateService(
		svcName,
		genuineNS,
		map[string]string{"istio.io/global": "true"},
		map[string]string{},
		[]int32{80},
		map[string]string{"app": "genuine"},
		"127.1.0.10",
	))
	assertCanonicalState(false, true)
}
