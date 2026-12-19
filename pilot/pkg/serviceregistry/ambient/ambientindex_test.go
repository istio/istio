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

package ambient

import (
	"fmt"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	k8sv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"

	"istio.io/api/annotation"
	"istio.io/api/label"
	"istio.io/api/mesh/v1alpha1"
	"istio.io/api/networking/v1alpha3"
	auth "istio.io/api/security/v1beta1"
	"istio.io/api/type/v1beta1"
	apiv1alpha3 "istio.io/client-go/pkg/apis/networking/v1"
	clientsecurityv1beta1 "istio.io/client-go/pkg/apis/security/v1"
	"istio.io/istio/pilot/pkg/config/kube/crd"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/security/trustdomain"
	"istio.io/istio/pilot/pkg/serviceregistry/util/xdsfake"
	"istio.io/istio/pilot/test/util"
	"istio.io/istio/pkg/activenotifier"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/mesh"
	"istio.io/istio/pkg/config/mesh/meshwatcher"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/schema/gvr"
	"istio.io/istio/pkg/config/schema/kind"
	kubeclient "istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/kube/kclient/clienttest"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/kube/multicluster"
	"istio.io/istio/pkg/network"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/file"
	"istio.io/istio/pkg/test/util/retry"
	"istio.io/istio/pkg/util/protomarshal"
	"istio.io/istio/pkg/util/sets"
	"istio.io/istio/pkg/workloadapi"
	"istio.io/istio/pkg/workloadapi/security"
)

const (
	testNS   = "ns1"
	systemNS = "istio-system"
	testNW   = "testnetwork"
	testC    = "cluster0"
)

func init() {
	features.EnableAmbientWaypoints = true
	features.EnableAmbient = true
	features.EnableIngressWaypointRouting = true
}

var validTrafficTypes = sets.New(constants.ServiceTraffic, constants.WorkloadTraffic, constants.AllTraffic, constants.NoTraffic)

func TestAmbientIndex_WaypointForWorkloadTraffic(t *testing.T) {
	cases := []struct {
		name         string
		trafficType  string
		podAssertion func(s *ambientTestServer)
		svcAssertion func(s *ambientTestServer)
		multicluster bool
	}{
		{
			name:        "service traffic",
			trafficType: constants.ServiceTraffic,
			podAssertion: func(s *ambientTestServer) {
				s.t.Helper()
				s.assertNoEvent(s.t)
			},
			svcAssertion: func(s *ambientTestServer) {
				s.t.Helper()
				s.assertEvent(s.t, s.svcXdsName("svc1"))
			},
		},
		{
			name:        "all traffic",
			trafficType: constants.AllTraffic,
			podAssertion: func(s *ambientTestServer) {
				s.t.Helper()
				s.assertEvent(s.t, s.podXdsName("pod1"))
			},
			svcAssertion: func(s *ambientTestServer) {
				s.t.Helper()
				s.assertEvent(s.t, s.svcXdsName("svc1"))
			},
		},
		{
			name:        "workload traffic",
			trafficType: constants.WorkloadTraffic,
			podAssertion: func(s *ambientTestServer) {
				s.t.Helper()
				s.assertEvent(s.t, s.podXdsName("pod1"))
			},
			svcAssertion: func(s *ambientTestServer) {
				s.t.Helper()
				s.assertNoEvent(s.t)
			},
		},
		{
			name:        "no traffic",
			trafficType: constants.NoTraffic,
			podAssertion: func(s *ambientTestServer) {
				s.t.Helper()
				s.assertNoEvent(s.t)
			},
			svcAssertion: func(s *ambientTestServer) {
				s.t.Helper()
				s.assertNoEvent(s.t)
			},
		},
		{
			name:        "service traffic (multicluster enabled but unused)",
			trafficType: constants.ServiceTraffic,
			podAssertion: func(s *ambientTestServer) {
				s.t.Helper()
				s.assertNoEvent(s.t)
			},
			svcAssertion: func(s *ambientTestServer) {
				s.t.Helper()
				s.assertEvent(s.t, s.svcXdsName("svc1"))
			},
			multicluster: true,
		},
		{
			name:        "all traffic (multicluster enabled but unused)",
			trafficType: constants.AllTraffic,
			podAssertion: func(s *ambientTestServer) {
				s.t.Helper()
				s.assertEvent(s.t, s.podXdsName("pod1"))
			},
			svcAssertion: func(s *ambientTestServer) {
				s.t.Helper()
				s.assertEvent(s.t, s.svcXdsName("svc1"))
			},
			multicluster: true,
		},
		{
			name:        "workload traffic (multicluster enabled but unused)",
			trafficType: constants.WorkloadTraffic,
			podAssertion: func(s *ambientTestServer) {
				s.t.Helper()
				s.assertEvent(s.t, s.podXdsName("pod1"))
			},
			svcAssertion: func(s *ambientTestServer) {
				s.t.Helper()
				s.assertNoEvent(s.t)
			},
			multicluster: true,
		},
		{
			name:        "no traffic (multicluster enabled but unused)",
			trafficType: constants.NoTraffic,
			podAssertion: func(s *ambientTestServer) {
				s.t.Helper()
				s.assertNoEvent(s.t)
			},
			svcAssertion: func(s *ambientTestServer) {
				s.t.Helper()
				s.assertNoEvent(s.t)
			},
			multicluster: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.multicluster {
				test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
			}
			s := newAmbientTestServer(t, testC, testNW, "")
			// These steps happen for every test regardless of traffic type.
			// It involves creating a waypoint for the specified traffic type
			// then creating a workload and a service with no annotations set
			// on these objects yet.
			s.addWaypoint(t, "10.0.0.10", "test-wp", c.trafficType, true)
			s.addPods(t, "127.0.0.1", "pod1", "sa1",
				map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod1"))
			s.addService(t, "svc1",
				map[string]string{},
				map[string]string{},
				[]int32{80}, map[string]string{"app": "a"}, "10.0.0.1")
			s.assertEvent(t, s.svcXdsName("svc1"), s.podXdsName("pod1"))

			// Label the pod and check that the correct event is produced.
			s.labelPod(t, "pod1", testNS,
				map[string]string{"app": "a", label.IoIstioUseWaypoint.Name: "test-wp"})
			c.podAssertion(s)

			// Label the service and check that the correct event is produced.
			s.labelService(t, "svc1", testNS,
				map[string]string{label.IoIstioUseWaypoint.Name: "test-wp"})
			c.svcAssertion(s)

			// clean up resources
			s.deleteService(t, "svc1")
			s.assertEvent(t, s.podXdsName("pod1"), s.svcXdsName("svc1"))
			s.deletePod(t, "pod1")
			s.assertEvent(t, s.podXdsName("pod1"))
			s.deleteWaypoint(t, "test-wp")
			s.clearEvents()
		})
	}
}

func TestAmbientIndex_NetworkAndClusterIDs(t *testing.T) {
	cases := []struct {
		name         string
		cluster      cluster.ID
		network      network.ID
		multicluster bool
	}{
		{
			name:    "values unset",
			cluster: "",
			network: "",
		},

		{
			name:    "values set",
			cluster: testC,
			network: testNW,
		},
		{
			name:         "values unset (multicluster enabled but unused)",
			cluster:      "",
			network:      "",
			multicluster: true,
		},

		{
			name:         "values set (multicluster enabled but unused)",
			cluster:      testC,
			network:      testNW,
			multicluster: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.multicluster {
				test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
			}
			s := newAmbientTestServer(t, c.cluster, c.network, "")
			s.addPods(t, "127.0.0.1", "pod1", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod1"))
			s.assertAddresses(t, s.addrXdsName("127.0.0.1"), "pod1")
		})
	}
}

func TestAmbientIndex_WorkloadNotFound(t *testing.T) {
	cases := []struct {
		name         string
		multicluster bool
	}{
		{
			name: "base",
		},
		{
			name:         "multicluster (enabled but unused)",
			multicluster: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.multicluster {
				test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
			}
			s := newAmbientTestServer(t, testC, testNW, "")
			// Add a pod.
			s.addPods(t, "127.0.0.1", "pod1", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)

			// Lookup a different address and verify nothing is returned.
			s.assertAddresses(t, s.addrXdsName("10.0.0.1"))
		})
	}
}

func TestAmbientIndex_LookupWorkloads(t *testing.T) {
	cases := []struct {
		name         string
		multicluster bool
	}{
		{
			name: "base",
		},
		{
			name:         "multicluster (enabled but unused)",
			multicluster: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.multicluster {
				test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
			}
			s := newAmbientTestServer(t, testC, testNW, "")
			s.addPods(t, "127.0.0.1", "pod1", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
			s.assertAddresses(t, "", "pod1")
			s.assertEvent(t, s.podXdsName("pod1"))

			s.addPods(t, "127.0.0.2", "pod2", "sa1", map[string]string{"app": "a", "other": "label"}, nil, true, corev1.PodRunning)
			s.addPods(t, "127.0.0.3", "pod3", "sa1", map[string]string{"app": "other"}, nil, true, corev1.PodRunning)
			s.assertAddresses(t, "", "pod1", "pod2", "pod3")
			s.assertAddresses(t, s.addrXdsName("127.0.0.1"), "pod1")
			s.assertAddresses(t, s.addrXdsName("127.0.0.2"), "pod2")

			for _, key := range []string{s.podXdsName("pod3"), s.addrXdsName("127.0.0.3")} {
				assert.Equal(t, s.lookup(key), []model.AddressInfo{
					{
						Address: &workloadapi.Address{
							Type: &workloadapi.Address_Workload{
								Workload: &workloadapi.Workload{
									Name:              "pod3",
									Namespace:         testNS,
									Addresses:         [][]byte{netip.MustParseAddr("127.0.0.3").AsSlice()},
									Network:           testNW,
									ServiceAccount:    "sa1",
									Uid:               s.podXdsName("pod3"),
									Node:              "node1",
									CanonicalName:     "other",
									CanonicalRevision: "latest",
									WorkloadType:      workloadapi.WorkloadType_POD,
									WorkloadName:      "pod3",
									ClusterId:         testC,
									Status:            workloadapi.WorkloadStatus_HEALTHY,
								},
							},
						},
					},
				})
			}
			s.assertEvent(t, s.podXdsName("pod2"))
			s.assertEvent(t, s.podXdsName("pod3"))
		})
	}
}

func TestAmbientIndex_ServiceOverlap(t *testing.T) {
	addServiceEntry := func(s *ambientTestServer, i int, host string, namespace string) {
		s.addServiceEntry(
			t,
			host,
			[]string{fmt.Sprintf("10.255.0.%d", i)},
			fmt.Sprintf("se-%d", i),
			namespace,
			map[string]string{},
			[]string{fmt.Sprintf("10.10.0.%d", i)},
		)
	}
	addService := func(s *ambientTestServer, i int, name string) {
		s.addService(
			t,
			name,
			map[string]string{},
			map[string]string{},
			[]int32{80},
			map[string]string{},
			fmt.Sprintf("10.255.255.%d", i),
		)
	}
	deleteServiceEntry := func(s *ambientTestServer, i int) {
		s.deleteServiceEntry(t, fmt.Sprintf("se-%d", i))
	}

	t.Run("serviceentry overlap", func(t *testing.T) {
		s := newAmbientTestServer(t, testC, testNW, "")

		// initial foo.com created in namespace original, this one should be canonical until deleted
		// for now we'll just number it "11"
		addServiceEntry(s, 11, "foo.com", "original")
		s.assertUnorderedEvent(
			t, s.xdsNamespacedHostname("foo.com", "original"),
			s.seIPXdsNameForCluster("se-11", "10.10.0.11", s.ClusterID, "original"),
		)
		s.assertAddresses(t, testNW+"/10.255.0.11", "se-11")
		s.assertCanonicalService(t, "foo.com", "se-11")
		s.assertNoEvent(t)

		// first SE in testNS
		addServiceEntry(s, 1, "foo.com", testNS)
		s.assertUnorderedEvent(
			t, s.xdsNamespacedHostname("foo.com"),
			s.seIPXdsName("se-1", "10.10.0.1"),
		)
		s.assertAddresses(t, testNW+"/10.255.0.1", "se-1")
		s.assertNoEvent(t)

		// overlapping SE - the old one takes precedence, new one is not in indexes
		addServiceEntry(s, 2, "foo.com", testNS)
		s.assertNoEvent(t)
		s.assertAddresses(t, testNW+"/10.255.0.1", "se-1")
		s.assertAddresses(t, testNW+"/10.255.0.2")
		s.assertNoEvent(t)

		// remove the existing canonical from "original" namespace
		s.deleteServiceEntry(t, "se-11", "original")
		// expecting 2 delete events and also an event for marking se-1 canonical
		s.assertUnorderedEvent(
			t, s.xdsNamespacedHostname("foo.com", "original"),
			s.seIPXdsNameForCluster("se-11", "10.10.0.11", s.ClusterID, "original"),
			s.xdsNamespacedHostname("foo.com", testNS),
		)
		s.assertNoEvent(t)
		// assert that se-1 became canonical
		s.assertCanonicalService(t, "foo.com", "se-1")

		// the original in testNS goes away, the new one takes over
		deleteServiceEntry(s, 1)
		s.assertUnorderedEvent(t, s.xdsNamespacedHostname("foo.com"),
			s.seIPXdsName("se-2", "10.10.0.2"),
			s.seIPXdsName("se-1", "10.10.0.1"))
		s.assertAddresses(t, testNW+"/10.255.0.1")
		s.assertAddresses(t, testNW+"/10.255.0.2", "se-2")
		s.assertCanonicalService(t, "foo.com", "se-2")
	})
	t.Run("wildcard serviceentry overlap", func(t *testing.T) {
		s := newAmbientTestServer(t, testC, testNW, "")

		// initial *.foo.com created in namespace original, this one should be canonical until deleted
		// for now we'll just number it "11"
		addServiceEntry(s, 11, "*.foo.com", "original")
		s.assertUnorderedEvent(
			t, s.xdsNamespacedHostname("*.foo.com", "original"),
			s.seIPXdsNameForCluster("se-11", "10.10.0.11", s.ClusterID, "original"),
		)
		s.assertAddresses(t, testNW+"/10.255.0.11", "se-11")
		s.assertCanonicalService(t, "*.foo.com", "se-11")
		s.assertNoEvent(t)

		// first SE in testNS
		addServiceEntry(s, 1, "*.foo.com", testNS)
		s.assertUnorderedEvent(
			t, s.xdsNamespacedHostname("*.foo.com"),
			s.seIPXdsName("se-1", "10.10.0.1"),
		)
		s.assertAddresses(t, testNW+"/10.255.0.1", "se-1")
		s.assertNoEvent(t)

		// overlapping SE - the old one takes precedence, new one is not in indexes
		addServiceEntry(s, 2, "*.foo.com", testNS)
		s.assertNoEvent(t)
		s.assertAddresses(t, testNW+"/10.255.0.1", "se-1")
		s.assertAddresses(t, testNW+"/10.255.0.2")
		s.assertNoEvent(t)

		// remove the existing canonical from "original" namespace
		s.deleteServiceEntry(t, "se-11", "original")
		// expecting 2 delete events and also an event for marking se-1 canonical
		s.assertUnorderedEvent(
			t, s.xdsNamespacedHostname("*.foo.com", "original"),
			s.seIPXdsNameForCluster("se-11", "10.10.0.11", s.ClusterID, "original"),
			s.xdsNamespacedHostname("*.foo.com", testNS),
		)
		s.assertNoEvent(t)
		// assert that se-1 became canonical
		s.assertCanonicalService(t, "*.foo.com", "se-1")

		// the original in testNS goes away, the new one takes over
		deleteServiceEntry(s, 1)
		s.assertUnorderedEvent(t, s.xdsNamespacedHostname("*.foo.com"),
			s.seIPXdsName("se-2", "10.10.0.2"),
			s.seIPXdsName("se-1", "10.10.0.1"))
		s.assertAddresses(t, testNW+"/10.255.0.1")
		s.assertAddresses(t, testNW+"/10.255.0.2", "se-2")
		s.assertCanonicalService(t, "*.foo.com", "se-2")
	})

	t.Run("serviceentry and service overlap", func(t *testing.T) {
		s := newAmbientTestServer(t, testC, testNW, "")

		// initial svc
		addService(s, 1, "svc1")
		s.assertEvent(t, s.svcXdsName("svc1"))
		s.assertAddresses(t, testNW+"/10.255.255.1", "svc1")
		s.assertCanonicalService(t, "svc1.ns1.svc.company.com", "svc1")
		s.assertNoEvent(t)

		// overlapping SE - the old one takes precedence, new one is not in indexes
		addServiceEntry(s, 2, "svc1.ns1.svc.company.com", testNS)
		s.assertNoEvent(t) // this should be totally filtered as duplicate with a Kubernetes Service
		s.assertAddresses(t, testNW+"/10.255.255.1", "svc1")
		s.assertAddresses(t, testNW+"/10.255.0.2")
		// the kube service should still be canonical
		s.assertCanonicalService(t, "svc1.ns1.svc.company.com", "svc1")

		// the original one goes away, the new one takes over
		s.deleteService(t, "svc1")
		s.assertUnorderedEvent(t, s.svcXdsName("svc1"), s.seIPXdsName("se-2", "10.10.0.2"))
		s.assertAddresses(t, testNW+"/10.255.255.1")
		s.assertAddresses(t, testNW+"/10.255.0.2", "se-2")
		// with the kubernetes service deleted, se-2 should be canonical
		s.assertCanonicalService(t, "svc1.ns1.svc.company.com", "se-2")
		s.assertNoEvent(t)
	})

	t.Run("namespace-scoped serviceentry is not canonical", func(t *testing.T) {
		s := newAmbientTestServer(t, testC, testNW, "")
		// Scope every ServiceEntry to its own namespace. Set() (rather than in-place mutation)
		// so the derived ServiceEntryVisibility collection is notified and recomputes.
		mc := s.meshConfig.Mesh()
		mc.ServiceEntryVisibility = &v1alpha1.ServiceEntryVisibility{
			DefaultVisibility: v1alpha1.ServiceEntryVisibility_NAMESPACE,
		}
		s.meshConfig.(meshwatcher.TestWatcher).Set(mc)

		// The SE is still published (present in the registry)...
		addServiceEntry(s, 1, "foo.com", testNS)
		s.assertAddresses(t, testNW+"/10.255.0.1", "se-1")
		// ...but a NAMESPACE-scoped service must never be promoted to the canonical
		// cross-namespace service for its hostname (eventually, no service is canonical).
		assert.EventuallyEqual(t, func() string {
			for _, si := range s.services.List() {
				if si.Service.Hostname == "foo.com" && si.Service.Canonical {
					return si.Service.Name
				}
			}
			return ""
		}, "")
	})
}

func TestAmbientIndex_ServiceAttachedWaypoints(t *testing.T) {
	cases := []struct {
		name         string
		multicluster bool
	}{
		{
			name: "base",
		},
		{
			name:         "multicluster (enabled but unused)",
			multicluster: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.multicluster {
				test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
			}
			s := newAmbientTestServer(t, testC, testNW, "")
			s.addWaypoint(t, "10.0.0.10", "test-wp", "default", true)

			s.addPods(t, "127.0.0.1", "pod1", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod1"))

			// Now add a service that will select pods with label "a".
			s.addService(t, "svc1",
				map[string]string{},
				map[string]string{},
				[]int32{80}, map[string]string{"app": "a"}, "10.0.0.1")
			s.assertEvent(t, s.podXdsName("pod1"), s.svcXdsName("svc1"))

			s.labelService(t, "svc1", testNS, map[string]string{label.IoIstioUseWaypoint.Name: "test-wp"})
			s.assertEvent(t, s.svcXdsName("svc1"))
			s.assertNoEvent(t)

			// We should now see the waypoint service IP when we look up the annotated svc
			assert.Equal(t,
				s.lookup(s.addrXdsName("10.0.0.1"))[0].Address.GetService().Waypoint.GetHostname().GetHostname(),
				"test-wp.ns1.svc.company.com")
		})
	}
}

func TestAmbientIndex_ServiceSelectsCorrectWorkloads(t *testing.T) {
	cases := []struct {
		name         string
		multicluster bool
	}{
		{
			name: "base",
		},
		{
			name:         "multicluster (enabled but unused)",
			multicluster: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.multicluster {
				test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
			}
			s := newAmbientTestServer(t, testC, testNW, "")
			// Add 2 pods with the "a" label, and one without.
			// We should get an event for the new Service and the two *Pod* IPs impacted
			s.addPods(t, "127.0.0.1", "pod1", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod1"))
			s.addPods(t, "127.0.0.2", "pod2", "sa1", map[string]string{"app": "a", "other": "label"}, nil, true, corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod2"))
			s.addPods(t, "127.0.0.3", "pod3", "sa1", map[string]string{"app": "other"}, nil, true, corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod3"))
			s.clearEvents()

			// Now add a service that will select pods with label "a".
			s.addService(t, "svc1",
				map[string]string{},
				map[string]string{},
				[]int32{80}, map[string]string{"app": "a"}, "10.0.0.1")
			s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("pod2"), s.svcXdsName("svc1"))

			// Services should appear with workloads when we get all resources.
			s.assertAddresses(t, "", "pod1", "pod2", "pod3", "svc1")

			// Look up the resources by VIP.
			s.assertAddresses(t, s.addrXdsName("10.0.0.1"), "pod1", "pod2", "svc1")

			s.clearEvents()

			// Add a new pod to the service, we should see it
			s.addPods(t, "127.0.0.4", "pod4", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
			s.assertAddresses(t, "", "pod1", "pod2", "pod3", "pod4", "svc1")
			s.assertAddresses(t, s.addrXdsName("10.0.0.1"), "pod1", "pod2", "pod4", "svc1")
			s.assertEvent(t, s.podXdsName("pod4"))
			s.clearEvents()

			// Delete it, should remove from the Service as well
			s.deletePod(t, "pod4")
			s.assertAddresses(t, "", "pod1", "pod2", "pod3", "svc1")
			s.assertAddresses(t, s.addrXdsName("10.0.0.1"), "pod1", "pod2", "svc1")
			s.assertAddresses(t, s.addrXdsName("127.0.0.4")) // Should not be accessible anymore
			s.assertAddresses(t, s.podXdsName("pod4"))
			s.assertEvent(t, s.podXdsName("pod4"))
			s.clearEvents()

			// Update Service to have a more restrictive label selector
			s.addService(t, "svc1",
				map[string]string{},
				map[string]string{},
				[]int32{80}, map[string]string{"app": "a", "other": "label"}, "10.0.0.1")
			s.assertAddresses(t, "", "pod1", "pod2", "pod3", "svc1")
			s.assertAddresses(t, s.addrXdsName("10.0.0.1"), "pod2", "svc1")
			s.assertEvent(t, s.podXdsName("pod1"))
			s.clearEvents()

			// Update a pod to add it to the service
			s.addPods(t, "127.0.0.3", "pod3", "sa1", map[string]string{"app": "a", "other": "label"}, nil, true, corev1.PodRunning)
			s.assertAddresses(t, "", "pod1", "pod2", "pod3", "svc1")
			s.assertAddresses(t, s.addrXdsName("10.0.0.1"), "pod2", "pod3", "svc1")
			s.assertEvent(t, s.podXdsName("pod3"))
			s.clearEvents()

			// And remove it again
			s.addPods(t, "127.0.0.3", "pod3", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
			s.assertAddresses(t, "", "pod1", "pod2", "pod3", "svc1")
			s.assertAddresses(t, s.addrXdsName("10.0.0.1"), "pod2", "svc1")
			s.assertEvent(t, s.podXdsName("pod3"))
			s.clearEvents()

			// Delete the service entirely
			s.deleteService(t, "svc1")
			s.assertAddresses(t, "", "pod1", "pod2", "pod3")
			s.assertAddresses(t, s.addrXdsName("10.0.0.1"))
			s.assertEvent(t, s.podXdsName("pod2"), s.svcXdsName("svc1"))
		})
	}
}

func TestAmbientIndex_ServiceMembershipFollowsEndpointSlices(t *testing.T) {
	s := newAmbientTestServer(t, testC, testNW, "")

	s.addPods(t, "127.0.0.1", "pod1", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
	s.assertEvent(t, s.podXdsName("pod1"))
	s.addPods(t, "127.0.0.2", "pod2", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
	s.assertEvent(t, s.podXdsName("pod2"))
	s.clearEvents()

	// Write the EndpointSlices for this Service ourselves, rather than deriving them from the selector.
	s.addService(t, "svc1",
		map[string]string{},
		map[string]string{clienttest.ManualEndpointSlicesAnnotation: "true"},
		[]int32{80}, map[string]string{"app": "a"}, "10.0.0.1")
	s.assertEvent(t, s.svcXdsName("svc1"))
	// The selector matches both pods, but there is no EndpointSlice yet, so the Service has no backends.
	s.assertAddresses(t, s.addrXdsName("10.0.0.1"), "svc1")

	s.setEndpointSlice(t, "svc1", "pod1", "pod2")
	s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("pod2"))
	s.assertAddresses(t, s.addrXdsName("10.0.0.1"), "pod1", "pod2", "svc1")

	// Remove pod2 from the EndpointSlice without changing the pod; it still matches the selector and is Ready.
	s.setEndpointSlice(t, "svc1", "pod1")
	s.assertEvent(t, s.podXdsName("pod2"))
	s.assertAddresses(t, s.addrXdsName("10.0.0.1"), "pod1", "svc1")
	// pod2 is still a healthy workload; only its Service membership changed.
	s.assertWorkloads(t, s.addrXdsName("127.0.0.2"), workloadapi.WorkloadStatus_HEALTHY, "pod2")

	// Add pod2 back to the EndpointSlice.
	s.setEndpointSlice(t, "svc1", "pod1", "pod2")
	s.assertEvent(t, s.podXdsName("pod2"))
	s.assertAddresses(t, s.addrXdsName("10.0.0.1"), "pod1", "pod2", "svc1")
}

func TestAmbientIndex_WaypointConfiguredOnlyWhenReady(t *testing.T) {
	cases := []struct {
		name         string
		multicluster bool
	}{
		{
			name: "base",
		},
		{
			name:         "multicluster (enabled but unused)",
			multicluster: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.multicluster {
				test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
			}
			s := newAmbientTestServer(t, testC, testNW, "")
			s.addPods(t,
				"127.0.0.1",
				"pod1",
				"sa1",
				map[string]string{"app": "a", label.IoIstioUseWaypoint.Name: "waypoint-sa1"},
				map[string]string{},
				true,
				corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod1"))
			s.addPods(t,
				"127.0.0.2",
				"pod2",
				"sa2",
				map[string]string{"app": "b", label.IoIstioUseWaypoint.Name: "waypoint-sa2"},
				map[string]string{},
				true,
				corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod2"))

			s.addWaypoint(t, "10.0.0.1", "waypoint-sa1", "", false)
			s.addWaypoint(t, "10.0.0.2", "waypoint-sa2", constants.WorkloadTraffic, true)
			s.assertEvent(t, s.podXdsName("pod2"))

			// make waypoint-sa1 ready
			s.addWaypoint(t, "10.0.0.1", "waypoint-sa1", constants.WorkloadTraffic, true)
			// if waypoint-sa1 was configured when not ready "pod2" assertions should skip the "pod1" xds event and this should fail
			s.assertEvent(t, s.podXdsName("pod1"))
		})
	}
}

func TestAmbientIndex_WaypointAddressAddedToWorkloads(t *testing.T) {
	s := newAmbientTestServer(t, testC, testNW, "")

	s.ns.Update(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: testNS,
			Labels: map[string]string{
				label.IoIstioUseWaypoint.Name: "waypoint-ns",
			},
		},
	})

	// Add pods for app "a".
	s.addPods(t, "127.0.0.1", "pod1", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
	s.assertEvent(t, s.podXdsName("pod1"))
	s.addPods(t, "127.0.0.2", "pod2", "sa1", map[string]string{"app": "a", "other": "label"}, nil, true, corev1.PodRunning)
	s.assertEvent(t, s.podXdsName("pod2"))
	s.addPods(t, "127.0.0.3", "pod3", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
	s.assertEvent(t, s.podXdsName("pod3"))
	// Add pods for app "b".
	s.addPods(t,
		"127.0.0.4",
		"pod4",
		"sa2",
		map[string]string{"app": "b", label.IoIstioUseWaypoint.Name: "waypoint-sa2"},
		map[string]string{},
		true,
		corev1.PodRunning)
	s.assertEvent(t, s.podXdsName("pod4"))

	s.addWaypoint(t, "10.0.0.2", "waypoint-ns", constants.AllTraffic, true)
	// All these workloads updated, so push them
	s.assertEvent(
		t, s.podXdsName("pod1"),
		s.podXdsName("pod2"),
		s.podXdsName("pod3"),
	)

	// Add a waypoint proxy pod for namespace
	s.addPods(t, "127.0.0.200", "waypoint-ns-pod", "namespace-wide",
		map[string]string{
			label.GatewayManaged.Name:                    constants.ManagedGatewayMeshControllerLabel,
			label.IoK8sNetworkingGatewayGatewayName.Name: "waypoint-ns",
		}, nil, true, corev1.PodRunning)
	s.assertEvent(t, s.podXdsName("waypoint-ns-pod"))
	// create the waypoint service
	s.addService(t, "waypoint-ns",
		map[string]string{label.GatewayManaged.Name: constants.ManagedGatewayMeshControllerLabel},
		map[string]string{},
		[]int32{80}, map[string]string{label.IoK8sNetworkingGatewayGatewayName.Name: "waypoint-ns"}, "10.0.0.2")
	s.assertEvent(
		t,
		s.podXdsName("waypoint-ns-pod"),
		s.svcXdsName("waypoint-ns"),
	)
	s.assertAddresses(t, "", "pod1", "pod2", "pod3", "pod4", "waypoint-ns", "waypoint-ns-pod")

	s.addWaypoint(t, "10.0.0.3", "waypoint-sa2", constants.AllTraffic, true)
	s.assertEvent(t, s.podXdsName("pod4"))
	// Add a waypoint proxy pod for sa2
	s.addPods(t, "127.0.0.250", "waypoint-sa2-pod", "service-account",
		map[string]string{
			label.GatewayManaged.Name:                    constants.ManagedGatewayMeshControllerLabel,
			label.IoK8sNetworkingGatewayGatewayName.Name: "waypoint-sa2",
		}, nil, true, corev1.PodRunning)
	s.assertEvent(t, s.podXdsName("waypoint-sa2-pod"))
	// create the waypoint service
	s.addService(t, "waypoint-sa2",
		map[string]string{label.GatewayManaged.Name: constants.ManagedGatewayMeshControllerLabel},
		map[string]string{},
		[]int32{80}, map[string]string{label.IoK8sNetworkingGatewayGatewayName.Name: "waypoint-sa2"}, "10.0.0.3")
	s.assertEvent(
		t,
		s.podXdsName("waypoint-sa2-pod"),
		s.svcXdsName("waypoint-sa2"),
	)
	s.assertAddresses(t, "", "pod1", "pod2", "pod3", "pod4", "waypoint-ns", "waypoint-ns-pod", "waypoint-sa2-pod", "waypoint-sa2")

	// We should now see the waypoint service IP
	assert.Equal(t,
		s.lookup(s.addrXdsName("127.0.0.3"))[0].Address.GetWorkload().Waypoint.GetHostname().GetHostname(),
		"waypoint-ns.ns1.svc.company.com")

	assert.Equal(t,
		s.lookup(s.addrXdsName("127.0.0.4"))[0].Address.GetWorkload().Waypoint.GetHostname().GetHostname(),
		"waypoint-sa2.ns1.svc.company.com")

	// Lookup for service VIP should return Workload and Service AddressInfo objects
	assert.Equal(t,
		len(s.lookup(s.addrXdsName("10.0.0.2"))),
		2)
	for _, k := range s.lookup(s.addrXdsName("10.0.0.2")) {
		switch k.Type.(type) {
		case *workloadapi.Address_Workload:
			assert.Equal(t, k.Address.GetWorkload().Name, "waypoint-ns-pod")
			assert.Equal(t, k.Address.GetWorkload().Waypoint, nil)
		case *workloadapi.Address_Service:
			assert.Equal(t, k.Address.GetService().Name, "waypoint-ns")
		}
	}

	// Lookup for service via namespace/hostname returns Service and Workload AddressInfo
	assert.Equal(t,
		len(s.lookup(s.svcXdsName("waypoint-ns"))), 2)
	for _, k := range s.lookup(s.svcXdsName("waypoint-ns")) {
		switch k.Type.(type) {
		case *workloadapi.Address_Workload:
			assert.Equal(t, k.Address.GetWorkload().Name, "waypoint-ns-pod")
			assert.Equal(t, k.Address.GetWorkload().Waypoint, nil)
		case *workloadapi.Address_Service:
			assert.Equal(t, k.Address.GetService().Hostname, s.hostnameForService("waypoint-ns"))
		}
	}

	// Add another waypoint pod, expect no updates for other pods since waypoint address refers to service VIP
	s.addPods(t, "127.0.0.201", "waypoint2-ns-pod", "namespace-wide",
		map[string]string{
			label.GatewayManaged.Name:                    constants.ManagedGatewayMeshControllerLabel,
			label.IoK8sNetworkingGatewayGatewayName.Name: "namespace-wide",
		}, nil, true, corev1.PodRunning)
	s.assertEvent(t, s.podXdsName("waypoint2-ns-pod"))
	assert.Equal(t,
		s.lookup(s.addrXdsName("127.0.0.3"))[0].Address.GetWorkload().Waypoint.GetHostname().GetHostname(),
		"waypoint-ns.ns1.svc.company.com")
	// Waypoints do not have waypoints
	assert.Equal(t,
		s.lookup(s.addrXdsName("127.0.0.200"))[0].Address.GetWorkload().Waypoint,
		nil)

	s.addService(t, "svc1",
		map[string]string{},
		map[string]string{},
		[]int32{80}, map[string]string{"app": "a"}, "10.0.0.1")
	s.assertAddresses(t, s.addrXdsName("10.0.0.1"), "pod1", "pod2", "pod3", "svc1")
	// Send update for the workloads as well...
	s.assertEvent(
		t, s.podXdsName("pod1"),
		s.podXdsName("pod2"),
		s.podXdsName("pod3"),
		s.svcXdsName("svc1"),
	)
	// Make sure Service sees waypoints as well
	assert.Equal(t,
		s.lookup(s.addrXdsName("10.0.0.1"))[1].Address.GetWorkload().Waypoint.GetHostname().GetHostname(),
		"waypoint-ns.ns1.svc.company.com")

	// Delete a waypoint
	s.deletePod(t, "waypoint2-ns-pod")
	s.assertEvent(t, s.podXdsName("waypoint2-ns-pod"))

	// Workload should not be updated since service has not changed
	assert.Equal(t,
		s.lookup(s.addrXdsName("127.0.0.3"))[0].Address.GetWorkload().Waypoint.GetHostname().GetHostname(),
		"waypoint-ns.ns1.svc.company.com")

	// As should workload via Service
	assert.Equal(t,
		s.lookup(s.addrXdsName("10.0.0.1"))[1].Address.GetWorkload().Waypoint.GetHostname().GetHostname(),
		"waypoint-ns.ns1.svc.company.com")

	s.addPods(t, "127.0.0.201", "waypoint2-sa", "waypoint-sa",
		map[string]string{label.GatewayManaged.Name: constants.ManagedGatewayMeshControllerLabel},
		map[string]string{}, true, corev1.PodRunning)
	s.assertEvent(t, s.podXdsName("waypoint2-sa"))
	// Unrelated SA should not change anything
	assert.Equal(t,
		s.lookup(s.addrXdsName("127.0.0.3"))[0].Address.GetWorkload().Waypoint.GetHostname().GetHostname(),
		"waypoint-ns.ns1.svc.company.com")

	// Adding a new pod should also see the waypoint
	s.addPods(t, "127.0.0.6", "pod6", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
	s.assertEvent(t, s.podXdsName("pod6"))
	assert.Equal(t,
		s.lookup(s.addrXdsName("127.0.0.6"))[0].Address.GetWorkload().Waypoint.GetHostname().GetHostname(),
		"waypoint-ns.ns1.svc.company.com")

	s.deletePod(t, "pod6")
	s.assertEvent(t, s.podXdsName("pod6"))

	s.deletePod(t, "pod3")
	s.assertEvent(t, s.podXdsName("pod3"))
	s.deletePod(t, "pod2")
	s.assertEvent(t, s.podXdsName("pod2"))

	s.deleteWaypoint(t, "waypoint-ns")
	s.assertEvent(t, s.podXdsName("pod1"))
	s.deleteService(t, "waypoint-ns")
	s.assertEvent(t,
		s.podXdsName("waypoint-ns-pod"),
		s.svcXdsName("waypoint-ns"))

	s.deleteWaypoint(t, "waypoint-sa2")
	s.assertEvent(t, s.podXdsName("pod4"))
	s.deleteService(t, "waypoint-sa2")
	s.assertEvent(t,
		s.podXdsName("waypoint-sa2-pod"),
		s.svcXdsName("waypoint-sa2"))
	assert.Equal(t,
		s.lookup(s.addrXdsName("10.0.0.1"))[1].Address.GetWorkload().Waypoint,
		nil)
}

func TestAmbientIndex_WaypointInboundBinding(t *testing.T) {
	s := newAmbientTestServer(t, testC, testNW, "")
	s.gwcls.Update(&k8sv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: constants.WaypointGatewayClassName,
			Annotations: map[string]string{
				annotation.AmbientWaypointInboundBinding.Name: "PROXY/15088",
			},
		},
	})
	s.addWaypoint(t, "1.2.3.4", "proxy-sandwich", constants.AllTraffic, true)
	assert.EventuallyEqual(t, func() int { return len(s.waypoints.List()) }, 1)

	s.addPods(t, "10.0.0.1", "proxy-sandwich-instance", "",
		map[string]string{label.IoK8sNetworkingGatewayGatewayName.Name: "proxy-sandwich"}, nil, true, corev1.PodRunning)
	s.assertEvent(t, s.podXdsName("proxy-sandwich-instance"))
	// We may get 1 or 2 events, depending on ordering, so wait.
	assert.EventuallyEqual(t, func() *workloadapi.ApplicationTunnel {
		return s.lookup(s.podXdsName("proxy-sandwich-instance"))[0].GetWorkload().GetApplicationTunnel()
	}, &workloadapi.ApplicationTunnel{
		Protocol: workloadapi.ApplicationTunnel_PROXY,
		Port:     15088,
	})
}

func TestAmbientIndex_ServicesForWaypoint(t *testing.T) {
	wpKey := model.WaypointKey{
		Namespace: testNS,
		Hostnames: []string{fmt.Sprintf("%s.%s.svc.company.com", "wp", testNS)},
		Addresses: []string{"10.0.0.1"},
		Network:   testNW,
	}
	t.Run("hostname", func(t *testing.T) {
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
		if got := s.ServicesForWaypoint(wpKey); len(got) != 1 || got[0] != svc1Host[0] {
			t.Fatal("ServicesForWaypoint must return the stored ServiceInfo pointer")
		}
	})
	t.Run("ip", func(t *testing.T) {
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
	t.Run("mixed", func(t *testing.T) {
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

// define constants for the different types of XDS events which occur during policy unit tests
const (
	xdsConvertedPeerAuthSelector       = "converted_peer_authentication_selector"
	xdsConvertedPeerAuthSelectorStrict = "converted_peer_authentication_selector-strict"
	xdsConvertedStaticStrict           = "istio_converted_static_strict"
	xdsGlobal                          = "global"
	xdsGlobalSelector                  = "global-selector"
	xdsNamespace                       = "namespace"
	xdsSelector                        = "selector"
)

// app a has one pod
// the waypoint has two pods with different service accounts
// the waypoint is namespace attached
func setupPolicyTest(t *testing.T, s *ambientTestServer) {
	s.addPods(t, "127.0.0.1", "pod1", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
	s.assertEvent(t, s.podXdsName("pod1"))
	s.addPods(t, "127.0.0.200", "waypoint-ns-pod", "namespace-wide",
		map[string]string{
			label.GatewayManaged.Name:                    constants.ManagedGatewayMeshControllerLabel,
			label.IoK8sNetworkingGatewayGatewayName.Name: "waypoint-ns",
		}, nil, true, corev1.PodRunning)
	s.assertEvent(t, s.podXdsName("waypoint-ns-pod"))
	s.addPods(t, "127.0.0.201", "waypoint2-sa", "waypoint-sa",
		map[string]string{
			label.GatewayManaged.Name:                    constants.ManagedGatewayMeshControllerLabel,
			label.IoK8sNetworkingGatewayGatewayName.Name: "waypoint-ns",
		},
		map[string]string{}, true, corev1.PodRunning)
	s.assertEvent(t, s.podXdsName("waypoint2-sa"))
	s.addWaypoint(t, "10.0.0.2", "waypoint-ns", constants.AllTraffic, true)
	s.ns.Update(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: testNS,
			Labels: map[string]string{
				label.IoIstioUseWaypoint.Name: "waypoint-ns",
			},
		},
	})
	s.assertEvent(t, s.podXdsName("pod1"))
	s.addService(t, "waypoint-ns",
		map[string]string{label.GatewayManaged.Name: constants.ManagedGatewayMeshControllerLabel},
		map[string]string{},
		[]int32{80}, map[string]string{label.IoK8sNetworkingGatewayGatewayName.Name: "waypoint-ns"}, "10.0.0.2")
	s.assertUnorderedEvent(t, s.podXdsName("waypoint-ns-pod"), s.svcXdsName("waypoint-ns"))
}

func TestAuthorizationPolicyRevisionFiltering(t *testing.T) {
	s := newAmbientTestServer(t, testC, testNW, "some-rev")
	policyName := "test-authz"

	t.Run("no revision label: policy is present", func(t *testing.T) {
		s.addPolicy(t, policyName, testNS, nil, gvk.AuthorizationPolicy, nil)
		s.assertEvent(t, policyName)

		// Should be present in s.authorizationPolicies
		pol := s.authorizationPolicies.GetKey(testNS + "/" + policyName)
		if pol == nil {
			t.Errorf("AuthorizationPolicy without revision label should be present, but was not")
		}
	})

	t.Run("with non-matching revision label: policy is ignored", func(t *testing.T) {
		s.addPolicy(t, policyName+"-rev", testNS, nil, gvk.AuthorizationPolicy, func(obj controllers.Object) {
			p := obj.(*clientsecurityv1beta1.AuthorizationPolicy)
			if p.Labels == nil {
				p.Labels = map[string]string{}
			}
			p.Labels[label.IoIstioRev.Name] = "non-matching-rev"
		})
		s.assertNoEvent(t)
	})

	t.Run("with matching revision label: policy is present", func(t *testing.T) {
		s.addPolicy(t, policyName+"-rev", testNS, nil, gvk.AuthorizationPolicy, func(obj controllers.Object) {
			p := obj.(*clientsecurityv1beta1.AuthorizationPolicy)
			if p.Labels == nil {
				p.Labels = map[string]string{}
			}
			p.Labels[label.IoIstioRev.Name] = "some-rev"
		})
		s.assertEvent(t, policyName+"-rev")

		// Should be present in s.authorizationPolicies
		pol := s.authorizationPolicies.GetKey(testNS + "/" + policyName + "-rev")
		if pol == nil {
			t.Errorf("AuthorizationPolicy without revision label should be present, but was not")
		}
	})
}

// TODO(nmittler): Consider splitting this into multiple, smaller tests.
func TestAmbientIndex_Policy(t *testing.T) {
	cases := []struct {
		name         string
		multicluster bool
	}{
		{
			name: "base",
		},
		{
			name:         "multicluster (enabled but unused)",
			multicluster: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.multicluster {
				test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
			}
			s := newAmbientTestServer(t, testC, testNW, "")
			setupPolicyTest(t, s)
			selectorPolicyName := "selector"

			// Test that PeerAuthentications are added to the ambient index
			s.addPolicy(t, "global", systemNS, nil, gvk.PeerAuthentication, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.PeerAuthentication)
				pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{
					Mode: auth.PeerAuthentication_MutualTLS_PERMISSIVE,
				}
			})
			s.assertEvent(t, xdsConvertedStaticStrict)

			s.addPolicy(t, "namespace", testNS, nil, gvk.PeerAuthentication, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.PeerAuthentication)
				pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{
					Mode: auth.PeerAuthentication_MutualTLS_STRICT,
				}
			})
			// Should add the static policy to all pods in the ns1 namespace since the effective mode is STRICT
			s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("waypoint-ns-pod"), s.podXdsName("waypoint2-sa"))
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{fmt.Sprintf("istio-system/%s", staticStrictPolicyName)})

			s.addPolicy(t, selectorPolicyName, testNS, map[string]string{"app": "a"}, gvk.PeerAuthentication, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.PeerAuthentication)
				pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{
					Mode: auth.PeerAuthentication_MutualTLS_STRICT,
				}
			})
			// Expect no event since the effective policy doesn't change
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{fmt.Sprintf("istio-system/%s", staticStrictPolicyName)})

			// Change the workload policy to be permissive
			s.addPolicy(t, selectorPolicyName, testNS, map[string]string{"app": "a"}, gvk.PeerAuthentication, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.PeerAuthentication)
				pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{
					Mode: auth.PeerAuthentication_MutualTLS_PERMISSIVE,
				}
			})
			s.assertEvent(t, s.podXdsName("pod1")) // Static policy should be removed since it isn't STRICT
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				nil)

			// Add a port-level STRICT exception to the workload policy
			s.addPolicy(t, selectorPolicyName, testNS, map[string]string{"app": "a"}, gvk.PeerAuthentication, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.PeerAuthentication)
				pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{
					Mode: auth.PeerAuthentication_MutualTLS_PERMISSIVE,
				}
				pol.Spec.PortLevelMtls = map[uint32]*auth.PeerAuthentication_MutualTLS{
					9090: {
						Mode: auth.PeerAuthentication_MutualTLS_STRICT,
					},
				}
			})
			s.assertEvent(t, s.podXdsName("pod1"), xdsConvertedPeerAuthSelector) // Selector policy should be added back since there is now a STRICT exception
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{fmt.Sprintf("ns1/%s", model.GetAmbientPolicyConfigName(model.ConfigKey{
					Kind:      kind.PeerAuthentication,
					Name:      selectorPolicyName,
					Namespace: "ns1",
				}))})

			// Pod not in selector policy, but namespace policy should take effect (hence static policy)
			s.addPods(t, "127.0.0.2", "pod2", "sa1", map[string]string{"app": "not-a"}, nil, true, corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod2"))
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.2"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{fmt.Sprintf("istio-system/%s", staticStrictPolicyName)})

			// Add it to the policy by updating its selector
			s.addPods(t, "127.0.0.2", "pod2", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod2"))
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.2"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{fmt.Sprintf("ns1/%s", model.GetAmbientPolicyConfigName(model.ConfigKey{
					Kind:      kind.PeerAuthentication,
					Name:      selectorPolicyName,
					Namespace: "ns1",
				}))})

			// Add global selector policy; nothing should happen since PeerAuthentication doesn't support global mesh wide selectors
			s.addPolicy(t, "global-selector", systemNS, map[string]string{"app": "a"}, gvk.PeerAuthentication, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.PeerAuthentication)
				pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{
					Mode: auth.PeerAuthentication_MutualTLS_STRICT,
				}
			})
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{fmt.Sprintf("ns1/%s", model.GetAmbientPolicyConfigName(model.ConfigKey{
					Kind:      kind.PeerAuthentication,
					Name:      selectorPolicyName,
					Namespace: "ns1",
				}))})

			// Delete global selector policy
			s.pa.Delete("global-selector", systemNS)

			// Update workload policy to be PERMISSIVE
			s.addPolicy(t, selectorPolicyName, testNS, map[string]string{"app": "a"}, gvk.PeerAuthentication, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.PeerAuthentication)
				pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{
					Mode: auth.PeerAuthentication_MutualTLS_PERMISSIVE,
				}
				pol.Spec.PortLevelMtls = map[uint32]*auth.PeerAuthentication_MutualTLS{
					9090: {
						Mode: auth.PeerAuthentication_MutualTLS_PERMISSIVE,
					},
				}
			})
			// There should be an event since effective policy moves to PERMISSIVE
			s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("pod2"), xdsConvertedPeerAuthSelector)
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				nil)

			// Change namespace policy to be PERMISSIVE
			s.addPolicy(t, "namespace", testNS, nil, gvk.PeerAuthentication, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.PeerAuthentication)
				pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{
					Mode: auth.PeerAuthentication_MutualTLS_PERMISSIVE,
				}
			})

			// All pods have an event (since we're only testing one namespace) but still no policies attached
			s.assertEvent(t, s.podXdsName("waypoint-ns-pod"), s.podXdsName("waypoint2-sa"))
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				nil)

			// Change workload policy to be STRICT and remove port-level overrides
			s.addPolicy(t, selectorPolicyName, testNS, map[string]string{"app": "a"}, gvk.PeerAuthentication, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.PeerAuthentication)
				pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{
					Mode: auth.PeerAuthentication_MutualTLS_STRICT,
				}
				pol.Spec.PortLevelMtls = nil
			})

			// Selected pods receive an event
			s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("pod2"))
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{fmt.Sprintf("istio-system/%s", staticStrictPolicyName)}) // Effective mode is STRICT so set policy

			// Add a permissive port-level override
			s.addPolicy(t, selectorPolicyName, testNS, map[string]string{"app": "a"}, gvk.PeerAuthentication, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.PeerAuthentication)
				pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{
					Mode: auth.PeerAuthentication_MutualTLS_STRICT,
				}
				pol.Spec.PortLevelMtls = map[uint32]*auth.PeerAuthentication_MutualTLS{
					9090: {
						Mode: auth.PeerAuthentication_MutualTLS_PERMISSIVE,
					},
				}
			})
			s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("pod2"), xdsConvertedPeerAuthSelector) // Matching pods receive an event
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{fmt.Sprintf("ns1/%s", model.GetAmbientPolicyConfigName(model.ConfigKey{
					Kind:      kind.PeerAuthentication,
					Name:      selectorPolicyName,
					Namespace: "ns1",
				}))})

			// Set workload policy to be UNSET with a STRICT port-level override
			s.addPolicy(t, selectorPolicyName, testNS, map[string]string{"app": "a"}, gvk.PeerAuthentication, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.PeerAuthentication)
				pol.Spec.Mtls = nil // equivalent to UNSET
				pol.Spec.PortLevelMtls = map[uint32]*auth.PeerAuthentication_MutualTLS{
					9090: {
						Mode: auth.PeerAuthentication_MutualTLS_STRICT,
					},
				}
			})
			// The policy should still be added since the effective policy is PERMISSIVE
			s.assertEvent(t, xdsConvertedPeerAuthSelector)
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{fmt.Sprintf("ns1/%s", model.GetAmbientPolicyConfigName(model.ConfigKey{
					Kind:      kind.PeerAuthentication,
					Name:      selectorPolicyName,
					Namespace: "ns1",
				}))})

			// Change namespace policy back to STRICT
			s.addPolicy(t, "namespace", testNS, nil, gvk.PeerAuthentication, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.PeerAuthentication)
				pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{
					Mode: auth.PeerAuthentication_MutualTLS_STRICT,
				}
			})
			// All pods have an event (since we're only testing one namespace)
			s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("pod2"), s.podXdsName("waypoint-ns-pod"), s.podXdsName("waypoint2-sa"), xdsConvertedPeerAuthSelector)
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{fmt.Sprintf("istio-system/%s", staticStrictPolicyName)}) // Effective mode is STRICT so set static policy

			// Set workload policy to be UNSET with a PERMISSIVE port-level override
			s.addPolicy(t, selectorPolicyName, testNS, map[string]string{"app": "a"}, gvk.PeerAuthentication, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.PeerAuthentication)
				pol.Spec.Mtls = nil // equivalent to UNSET
				pol.Spec.PortLevelMtls = map[uint32]*auth.PeerAuthentication_MutualTLS{
					9090: {
						Mode: auth.PeerAuthentication_MutualTLS_PERMISSIVE,
					},
				}
			})
			s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("pod2"), xdsConvertedPeerAuthSelector) // Matching pods receive an event
			// There should be no static strict policy because the permissive override should have the strict part in-line
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{fmt.Sprintf("ns1/%s", model.GetAmbientPolicyConfigName(model.ConfigKey{
					Kind:      kind.PeerAuthentication,
					Name:      selectorPolicyName,
					Namespace: "ns1",
				}))})

			// Clear PeerAuthentication from workload
			s.pa.Delete("selector", testNS)
			s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("pod2"), xdsConvertedPeerAuthSelector)
			// Effective policy is still STRICT so the static policy should still be set
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{fmt.Sprintf("istio-system/%s", staticStrictPolicyName)})

			// Now remove the namespace and global policies along with the pods
			s.pa.Delete("namespace", testNS)
			s.pa.Delete("global", systemNS)
			s.deletePod(t, "pod2")
			s.assertEvent(t, s.podXdsName("pod2"), s.podXdsName("pod1"), xdsConvertedStaticStrict, s.podXdsName("waypoint-ns-pod"), s.podXdsName("waypoint2-sa"))

			// Test AuthorizationPolicies
			s.addPolicy(t, "global", systemNS, nil, gvk.AuthorizationPolicy, nil)
			s.addPolicy(t, "namespace", testNS, nil, gvk.AuthorizationPolicy, nil)
			s.assertEvent(t, xdsGlobal, xdsNamespace)
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				nil)

			s.addPolicy(t, selectorPolicyName, testNS, map[string]string{"app": "a"}, gvk.AuthorizationPolicy, nil)
			s.assertEvent(t, s.podXdsName("pod1"), xdsSelector)
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{"ns1/selector"})

			// Pod with no labels
			s.addPods(t, "127.0.0.2", "pod3", "sa1", nil, nil, true, corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod3"))
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.2"))[0].Address.GetWorkload().AuthorizationPolicies,
				nil)

			// Pod not in policy
			s.addPods(t, "127.0.0.2", "pod3", "sa1", map[string]string{"app": "not-a"}, nil, true, corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod3"))
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.2"))[0].Address.GetWorkload().AuthorizationPolicies,
				nil)

			// Add it to the policy by updating its selector
			s.addPods(t, "127.0.0.2", "pod3", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod3"))
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.2"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{"ns1/selector"})

			s.addPolicy(t, "global-selector", systemNS, map[string]string{"app": "a"}, gvk.AuthorizationPolicy, nil)
			s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("pod3"), xdsGlobalSelector)

			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{"istio-system/global-selector", "ns1/selector"})

			// Update selector to not select
			s.addPolicy(t, "global-selector", systemNS, map[string]string{"app": "not-a"}, gvk.AuthorizationPolicy, nil)
			s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("pod3"), xdsGlobalSelector)

			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{"ns1/selector"})

			// Add STRICT global PeerAuthentication
			s.addPolicy(t, "strict", systemNS, nil, gvk.PeerAuthentication, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.PeerAuthentication)
				pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{
					Mode: auth.PeerAuthentication_MutualTLS_STRICT,
				}
			})
			// Every workload should receive an event
			s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("pod3"), s.podXdsName("waypoint-ns-pod"), s.podXdsName("waypoint2-sa"), xdsConvertedStaticStrict)
			// Static STRICT policy should be sent
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{"ns1/selector", fmt.Sprintf("istio-system/%s", staticStrictPolicyName)})

			// Now add a STRICT workload PeerAuthentication
			s.addPolicy(t, "selector-strict", testNS, map[string]string{"app": "a"}, gvk.PeerAuthentication, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.PeerAuthentication)
				pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{
					Mode: auth.PeerAuthentication_MutualTLS_STRICT,
				}
			})
			// Effective policy is still STRICT so only static policy should be referenced
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{"ns1/selector", fmt.Sprintf("istio-system/%s", staticStrictPolicyName)})

			// Change the workload policy to PERMISSIVE
			s.addPolicy(t, "selector-strict", testNS, map[string]string{"app": "a"}, gvk.PeerAuthentication, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.PeerAuthentication)
				pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{
					Mode: auth.PeerAuthentication_MutualTLS_PERMISSIVE,
				}
			})
			s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("pod3")) // Matching workloads should receive an event
			// Static STRICT policy should disappear
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{"ns1/selector"})

			// Change the workload policy to DISABLE
			s.addPolicy(t, "selector-strict", testNS, map[string]string{"app": "a"}, gvk.PeerAuthentication, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.PeerAuthentication)
				pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{
					Mode: auth.PeerAuthentication_MutualTLS_DISABLE,
				}
			})

			// Static STRICT policy should disappear
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{"ns1/selector"})

			// Now make the workload policy STRICT but have a PERMISSIVE port-level override
			s.addPolicy(t, "selector-strict", testNS, map[string]string{"app": "a"}, gvk.PeerAuthentication, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.PeerAuthentication)
				pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{
					Mode: auth.PeerAuthentication_MutualTLS_STRICT,
				}
				pol.Spec.PortLevelMtls = map[uint32]*auth.PeerAuthentication_MutualTLS{
					9090: {
						Mode: auth.PeerAuthentication_MutualTLS_PERMISSIVE,
					},
				}
			})
			s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("pod3"), xdsConvertedPeerAuthSelectorStrict) // Matching workloads should receive an event
			// Workload policy should be added since there's a port level exclusion
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{"ns1/selector", fmt.Sprintf("ns1/%s", model.GetAmbientPolicyConfigName(model.ConfigKey{
					Kind:      kind.PeerAuthentication,
					Name:      "selector-strict",
					Namespace: "ns1",
				}))})

			// Now add a rule allowing a specific source principal to the workload AuthorizationPolicy
			s.addPolicy(t, selectorPolicyName, testNS, map[string]string{"app": "a"}, gvk.AuthorizationPolicy, func(c controllers.Object) {
				pol := c.(*clientsecurityv1beta1.AuthorizationPolicy)
				pol.Spec.Rules = []*auth.Rule{
					{
						From: []*auth.Rule_From{{Source: &auth.Source{Principals: []string{"cluster.local/ns/ns1/sa/sa1"}}}},
					},
				}
			})
			// No event since workload policy should still be there (both workloads' policy references remain the same).
			// Since PeerAuthentications are translated into DENY policies we can safely apply them
			// alongside ALLOW authorization policies
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{"ns1/selector", fmt.Sprintf("ns1/%s", model.GetAmbientPolicyConfigName(model.ConfigKey{
					Kind:      kind.PeerAuthentication,
					Name:      "selector-strict",
					Namespace: "ns1",
				}))})
			s.assertEvent(t, xdsSelector)

			s.authz.Delete("selector", testNS)
			s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("pod3"), xdsSelector)
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{fmt.Sprintf("ns1/%s", model.GetAmbientPolicyConfigName(model.ConfigKey{
					Kind:      kind.PeerAuthentication,
					Name:      "selector-strict",
					Namespace: "ns1",
				}))})

			// Delete selector policy
			s.pa.Delete("selector-strict", testNS)
			s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("pod3"), xdsConvertedPeerAuthSelectorStrict) // Matching workloads should receive an event
			// Static STRICT policy should now be sent because of the global policy
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				[]string{fmt.Sprintf("istio-system/%s", staticStrictPolicyName)})

			// Delete global policy
			s.pa.Delete("strict", systemNS)
			// Every workload should receive an event
			s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("pod3"), s.podXdsName("waypoint-ns-pod"), s.podXdsName("waypoint2-sa"), xdsConvertedStaticStrict)
			// Now no policies are in effect
			assert.Equal(t,
				s.lookup(s.addrXdsName("127.0.0.1"))[0].Address.GetWorkload().AuthorizationPolicies,
				nil)

			s.addPolicy(t, "gateway-targeted", testNS, nil, gvk.AuthorizationPolicy, func(o controllers.Object) {
				p := o.(*clientsecurityv1beta1.AuthorizationPolicy)
				p.Spec.TargetRef = &v1beta1.PolicyTargetReference{
					Group: gvk.KubernetesGateway.Group,
					Kind:  gvk.KubernetesGateway.Kind,
					Name:  "dummy-waypoint",
				}
			})
			// there should be no event for creation of a gateway-targeted policy because we should not configure WDS with a policy
			// when expressed user intent is specifically to have that policy enforced by a gateway
			s.assertNoEvent(t)
		})
	}
}

func TestAmbientIndex_PeerAuthenticationNamespacePolicyChange(t *testing.T) {
	s := newAmbientTestServer(t, testC, testNW, "")
	setupPolicyTest(t, s)

	workloadPolicies := func() []string {
		addrs := s.lookup(s.addrXdsName("127.0.0.1"))
		if len(addrs) == 0 {
			return nil
		}
		return addrs[0].Address.GetWorkload().AuthorizationPolicies
	}
	convertedSelector := fmt.Sprintf("%s/%s", testNS, model.GetAmbientPolicyConfigName(model.ConfigKey{
		Kind:      kind.PeerAuthentication,
		Name:      "selector",
		Namespace: testNS,
	}))
	// The name the workload lists and the policy itself are computed separately, so check both.
	convertedPolicyExists := func() bool {
		return s.authorizationPolicies.GetKey(convertedSelector) != nil
	}

	// A workload policy with an unset mode and one permissive port needs an explicit exemption
	// from the namespace's strictness, so it converts to a policy of its own.
	s.addPolicy(t, "namespace", testNS, nil, gvk.PeerAuthentication, func(c controllers.Object) {
		pol := c.(*clientsecurityv1beta1.PeerAuthentication)
		pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{Mode: auth.PeerAuthentication_MutualTLS_STRICT}
	})
	s.addPolicy(t, "selector", testNS, map[string]string{"app": "a"}, gvk.PeerAuthentication, func(c controllers.Object) {
		pol := c.(*clientsecurityv1beta1.PeerAuthentication)
		pol.Spec.PortLevelMtls = map[uint32]*auth.PeerAuthentication_MutualTLS{
			9090: {Mode: auth.PeerAuthentication_MutualTLS_PERMISSIVE},
		}
	})
	assert.EventuallyEqual(t, workloadPolicies, []string{convertedSelector})
	assert.EventuallyEqual(t, convertedPolicyExists, true)

	// Relax the namespace policy. There is nothing left to exempt the port from, so the
	// conversion produces nothing and the policy goes away.
	s.addPolicy(t, "namespace", testNS, nil, gvk.PeerAuthentication, func(c controllers.Object) {
		pol := c.(*clientsecurityv1beta1.PeerAuthentication)
		pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{Mode: auth.PeerAuthentication_MutualTLS_PERMISSIVE}
	})
	assert.EventuallyEqual(t, workloadPolicies, []string(nil))
	assert.EventuallyEqual(t, convertedPolicyExists, false)
}

func TestAmbientIndex_PeerAuthenticationInheritedStrict(t *testing.T) {
	s := newAmbientTestServer(t, testC, testNW, "")
	setupPolicyTest(t, s)

	workloadPolicies := func() []string {
		addrs := s.lookup(s.addrXdsName("127.0.0.1"))
		if len(addrs) == 0 {
			return nil
		}
		return addrs[0].Address.GetWorkload().AuthorizationPolicies
	}
	convertedSelector := fmt.Sprintf("%s/%s", testNS, model.GetAmbientPolicyConfigName(model.ConfigKey{
		Kind:      kind.PeerAuthentication,
		Name:      "selector",
		Namespace: testNS,
	}))
	staticStrict := fmt.Sprintf("%s/%s", systemNS, staticStrictPolicyName)
	convertedPolicyExists := func() bool {
		return s.authorizationPolicies.GetKey(convertedSelector) != nil
	}

	// A mesh-wide STRICT policy with an explicit empty selector is still mesh-wide
	s.addPolicy(t, "default", systemNS, map[string]string{}, gvk.PeerAuthentication, func(c controllers.Object) {
		pol := c.(*clientsecurityv1beta1.PeerAuthentication)
		pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{Mode: auth.PeerAuthentication_MutualTLS_STRICT}
	})
	assert.EventuallyEqual(t, workloadPolicies, []string{staticStrict})

	// A present-but-UNSET namespace policy inherits the mesh-wide STRICT mode
	s.addPolicy(t, "namespace", testNS, nil, gvk.PeerAuthentication, func(c controllers.Object) {
		pol := c.(*clientsecurityv1beta1.PeerAuthentication)
		pol.Spec.Mtls = &auth.PeerAuthentication_MutualTLS{Mode: auth.PeerAuthentication_MutualTLS_UNSET}
	})
	assert.EventuallyEqual(t, workloadPolicies, []string{staticStrict})

	// A workload policy exempting one port converts to a merged policy carrying the inherited
	// strictness, and the policy the workload references must actually be generated
	s.addPolicy(t, "selector", testNS, map[string]string{"app": "a"}, gvk.PeerAuthentication, func(c controllers.Object) {
		pol := c.(*clientsecurityv1beta1.PeerAuthentication)
		pol.Spec.PortLevelMtls = map[uint32]*auth.PeerAuthentication_MutualTLS{
			9090: {Mode: auth.PeerAuthentication_MutualTLS_PERMISSIVE},
		}
	})
	assert.EventuallyEqual(t, workloadPolicies, []string{convertedSelector})
	assert.EventuallyEqual(t, convertedPolicyExists, true)

	// Same for a DISABLE port exemption
	s.addPolicy(t, "selector", testNS, map[string]string{"app": "a"}, gvk.PeerAuthentication, func(c controllers.Object) {
		pol := c.(*clientsecurityv1beta1.PeerAuthentication)
		pol.Spec.PortLevelMtls = map[uint32]*auth.PeerAuthentication_MutualTLS{
			9090: {Mode: auth.PeerAuthentication_MutualTLS_DISABLE},
		}
	})
	assert.EventuallyEqual(t, workloadPolicies, []string{convertedSelector})
	assert.EventuallyEqual(t, convertedPolicyExists, true)

	// Still holds with the empty-selector mesh policy alone
	s.pa.Delete("namespace", testNS)
	assert.EventuallyEqual(t, workloadPolicies, []string{convertedSelector})
	assert.EventuallyEqual(t, convertedPolicyExists, true)
}

func TestDefaultAllowWaypointPolicy(t *testing.T) {
	// while the Waypoint is in testNS, the policies live in the Pods' namespaces
	policyName := "ns1/istio_allow_waypoint_" + testNS + "_" + "waypoint-ns"

	cases := []struct {
		name         string
		multicluster bool
	}{
		{
			name: "base",
		},
		{
			name:         "multicluster (enabled but unused)",
			multicluster: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.multicluster {
				test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
			}
			s := newAmbientTestServerWithFlags(t, testC, testNW, FeatureFlags{
				DefaultAllowFromWaypoint:              true,
				EnableK8SServiceSelectWorkloadEntries: features.EnableK8SServiceSelectWorkloadEntries,
			}, "", true)
			setupPolicyTest(t, s)

			t.Run("policy with service accounts", func(t *testing.T) {
				assert.EventuallyEqual(t, func() []string {
					waypointPolicy := s.authorizationPolicies.GetKey(policyName)
					if waypointPolicy == nil {
						return nil
					}
					match := waypointPolicy.Authorization.GetGroups()[0].GetRules()[0].GetMatches()[0]
					return slices.Map(match.Principals, func(sm *security.StringMatch) string {
						return sm.GetExact()
					})
				}, []string{
					"cluster.local/ns/ns1/sa/namespace-wide",
					"cluster.local/ns/ns1/sa/waypoint-sa",
				})
			})

			t.Run("attach policy to workload", func(t *testing.T) {
				assert.EventuallyEqual(
					t,
					func() []string {
						return s.lookup(s.addrXdsName("127.0.0.1"))[0].GetWorkload().GetAuthorizationPolicies()
					},
					[]string{policyName},
				)
			})
		})
	}
}

func TestPodLifecycleWorkloadGates(t *testing.T) {
	cases := []struct {
		name         string
		multicluster bool
	}{
		{
			name: "base",
		},
		{
			name:         "multicluster (enabled but unused)",
			multicluster: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.multicluster {
				test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
			}
			s := newAmbientTestServer(t, "", "", "")

			s.addPods(t, "127.0.0.1", "pod1", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
			s.assertEvent(t, "//Pod/ns1/pod1")
			s.assertWorkloads(t, "", workloadapi.WorkloadStatus_HEALTHY, "pod1")

			s.addPods(t, "127.0.0.2", "pod2", "sa1", map[string]string{"app": "a", "other": "label"}, nil, false, corev1.PodRunning)
			s.addPods(t, "127.0.0.3", "pod3", "sa1", map[string]string{"app": "other"}, nil, false, corev1.PodPending)
			s.addPods(t, "", "pod4", "sa1", map[string]string{"app": "another"}, nil, false, corev1.PodPending)
			s.assertEvent(t, "//Pod/ns1/pod2")
			// Still healthy
			s.assertWorkloads(t, "", workloadapi.WorkloadStatus_HEALTHY, "pod1")
			// Unhealthy
			s.assertWorkloads(t, "", workloadapi.WorkloadStatus_UNHEALTHY, "pod2", "pod3")
			// pod3 is pending but have be assigned IP
			// pod4 is pending and not have IP
		})
	}
}

func TestAddressInformation(t *testing.T) {
	cases := []struct {
		name         string
		multicluster bool
	}{
		{
			name: "base",
		},
		{
			name:         "multicluster (enabled but unused)",
			multicluster: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.multicluster {
				test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
			}
			s := newAmbientTestServer(t, testC, testNW, "")
			// Add 2 pods with the "a" label, and one without.
			// We should get an event for the new Service and the two *Pod* IPs impacted
			s.addPods(t, "127.0.0.1", "pod1", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod1"))
			s.addPods(t, "127.0.0.2", "pod2", "sa1", map[string]string{"app": "a", "other": "label"}, nil, true, corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod2"))
			s.addPods(t, "127.0.0.3", "pod3", "sa1", map[string]string{"app": "other"}, nil, true, corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod3"))
			s.clearEvents()

			// Now add a service that will select pods with label "a".
			s.addService(t, "svc1",
				map[string]string{},
				map[string]string{},
				[]int32{80}, map[string]string{"app": "a"}, "10.0.0.1")
			s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("pod2"), s.svcXdsName("svc1"))

			addrs, _ := s.AddressInformation(sets.New[string](s.svcXdsName("svc1"), s.podXdsName("pod2")))
			got := sets.New[string]()
			for _, addr := range addrs {
				if got.Contains(addr.ResourceName()) {
					t.Fatalf("got duplicate address %v", addr.ResourceName())
				}
				got.Insert(addr.ResourceName())
			}
		})
	}
}

func TestRBACConvert(t *testing.T) {
	files := file.ReadDirOrFail(t, "testdata")
	if len(files) == 0 {
		// Just in case
		t.Fatal("expected test cases")
	}
	cases := []struct {
		name         string
		multicluster bool
	}{
		{
			name: "base",
		},
		{
			name:         "multicluster (enabled but unused)",
			multicluster: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.multicluster {
				test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
			}
			for _, f := range files {
				name := filepath.Base(f)
				if !strings.Contains(name, "-in.yaml") {
					continue
				}
				t.Run(name, func(t *testing.T) {
					pol, _, err := crd.ParseInputs(file.AsStringOrFail(t, f))
					assert.NoError(t, err)
					var o *security.Authorization
					switch pol[0].GroupVersionKind {
					case gvk.AuthorizationPolicy:
						o, _ = convertAuthorizationPolicy(systemNS, trustdomain.NewBundle(constants.DefaultClusterLocalDomain, nil), &clientsecurityv1beta1.AuthorizationPolicy{
							TypeMeta: metav1.TypeMeta{},
							ObjectMeta: metav1.ObjectMeta{
								Name:      pol[0].Name,
								Namespace: pol[0].Namespace,
							},
							Spec: *pol[0].Spec.(*auth.AuthorizationPolicy), //nolint: govet
						})
					case gvk.PeerAuthentication: // we assume all crds in the same file are of the same type
						var rootCfg, nsCfg, workloadCfg *config.Config
						if len(pol) > 1 {
							for _, p := range pol {
								switch p.Namespace {
								case systemNS:
									if p.Spec.(*auth.PeerAuthentication).GetSelector() != nil {
										t.Fatalf("unexpected selector in mesh-level policy %v", p)
									}
									if rootCfg == nil || p.GetCreationTimestamp().Before(rootCfg.GetCreationTimestamp()) {
										rootCfg = ptr.Of(p)
									}
								default:
									spec := p.Spec.(*auth.PeerAuthentication)
									if spec.GetSelector() != nil && workloadCfg != nil && workloadCfg.Spec.(*auth.PeerAuthentication).GetSelector() != nil {
										t.Fatalf("multiple workload-level policies %v and %v", p, workloadCfg)
									}

									if spec.GetSelector() != nil {
										// Workload policy
										workloadCfg = ptr.Of(p)
									} else if nsCfg == nil || p.GetCreationTimestamp().Before(nsCfg.GetCreationTimestamp()) {
										// Namespace policy
										nsCfg = ptr.Of(p)
									}
								}
							}
						}

						// Simple case
						if len(pol) == 1 {
							o = convertPeerAuthentication(systemNS, &clientsecurityv1beta1.PeerAuthentication{
								TypeMeta: metav1.TypeMeta{},
								ObjectMeta: metav1.ObjectMeta{
									Name:      pol[0].Name,
									Namespace: pol[0].Namespace,
								},
								Spec: *pol[0].Spec.(*auth.PeerAuthentication), //nolint: govet
							}, nil, nil)
						} else {
							var workloadPA, nsPA, rootPA *clientsecurityv1beta1.PeerAuthentication
							if workloadCfg != nil {
								workloadPA = &clientsecurityv1beta1.PeerAuthentication{
									TypeMeta: metav1.TypeMeta{},
									ObjectMeta: metav1.ObjectMeta{
										Name:      workloadCfg.Name,
										Namespace: workloadCfg.Namespace,
									},
									Spec: *workloadCfg.Spec.(*auth.PeerAuthentication), //nolint: govet
								}
							}
							if nsCfg != nil {
								nsPA = &clientsecurityv1beta1.PeerAuthentication{
									TypeMeta: metav1.TypeMeta{},
									ObjectMeta: metav1.ObjectMeta{
										Name:      nsCfg.Name,
										Namespace: nsCfg.Namespace,
									},
									Spec: *nsCfg.Spec.(*auth.PeerAuthentication), //nolint: govet
								}
							}

							if rootCfg != nil {
								rootPA = &clientsecurityv1beta1.PeerAuthentication{
									TypeMeta: metav1.TypeMeta{},
									ObjectMeta: metav1.ObjectMeta{
										Name:      rootCfg.Name,
										Namespace: rootCfg.Namespace,
									},
									Spec: *rootCfg.Spec.(*auth.PeerAuthentication), //nolint: govet
								}
							}

							if workloadPA == nil {
								// We have a namespace policy and a root policy; send the NS policy as the workload policy
								// It won't get far anyway since this convert function returns nil for non-workload policies
								workloadPA = nsPA
								nsPA = nil
							}

							o = convertPeerAuthentication(systemNS, workloadPA, nsPA, rootPA)
						}
					default:
						t.Fatalf("unknown kind %v", pol[0].GroupVersionKind)
					}
					msg := ""
					if o != nil {
						msg, err = protomarshal.ToYAML(o)
						assert.NoError(t, err)
					}
					golden := filepath.Join("testdata", strings.ReplaceAll(name, "-in", ""))
					util.CompareContent(t, []byte(msg), golden)
				})
			}
		})
	}
}

func TestEmptyVIPsExcluded(t *testing.T) {
	testSVC := corev1.Service{
		Spec: corev1.ServiceSpec{
			ClusterIP: "",
		},
		Status: corev1.ServiceStatus{
			LoadBalancer: corev1.LoadBalancerStatus{
				Ingress: []corev1.LoadBalancerIngress{
					{
						IP: "",
					},
				},
			},
		},
	}
	vips := getVIPs(&testSVC)
	assert.Equal(t, 0, len(vips), "optional IP fields should be ignored if empty")
}

// assertWaypointAddressForPod takes a pod name for key and the expected waypoint IP Address
// if the IP is empty we assume you're asserting that the pod's waypoint address is nil
// will assert that the GW address for the pod's waypoint is the expected address
// nolint: unparam
func (s *ambientTestServer) assertWaypointAddressForPod(t *testing.T, key, expectedHostname string) {
	t.Helper()
	var expectedAddress *workloadapi.GatewayAddress
	if expectedHostname != "" { // "" is assumed to mean a nil address
		expectedAddress = &workloadapi.GatewayAddress{
			Destination: &workloadapi.GatewayAddress_Hostname{
				Hostname: &workloadapi.NamespacedHostname{
					Namespace: testNS,
					Hostname:  expectedHostname,
				},
			},
			HboneMtlsPort: 15008,
		}
	}
	workloads := s.lookup(s.podXdsName(key))
	if len(workloads) < 1 {
		t.Log("no workloads provided, assertion must fail")
		t.Fail()
	}
	for _, workload := range workloads {
		assert.Equal(t, expectedAddress.String(), workload.GetWorkload().GetWaypoint().String())
	}
}

func TestUpdateWaypointForWorkload(t *testing.T) {
	cases := []struct {
		name         string
		multicluster bool
	}{
		{
			name: "base",
		},
		{
			name:         "multicluster (enabled but unused)",
			multicluster: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.multicluster {
				test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
			}
			s := newAmbientTestServer(t, "", "", "")

			// add our waypoints but they won't be used until annotations are added
			// add a new waypoint
			s.addWaypoint(t, "10.0.0.2", "waypoint-sa1", constants.WorkloadTraffic, true)
			// Add a namespace waypoint to the pod
			s.addWaypoint(t, "10.0.0.1", "waypoint-ns", constants.WorkloadTraffic, true)

			s.addPods(t, "127.0.0.1", "pod1", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
			s.assertAddresses(t, "", "pod1")
			s.assertEvent(t, s.podXdsName("pod1"))
			// assert that no waypoint is being used
			s.assertWaypointAddressForPod(t, "pod1", "")

			// let use a waypoint by namespace annotation
			s.ns.Update(&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: testNS,
					Labels: map[string]string{
						label.IoIstioUseWaypoint.Name: "waypoint-ns",
					},
				},
			})
			s.assertEvent(t, s.podXdsName("pod1"))
			s.assertWaypointAddressForPod(t, "pod1", "waypoint-ns.ns1.svc.company.com")

			// label pod1 to use a different waypoint than the namespace specifies
			s.labelPod(t, "pod1", testNS, map[string]string{label.IoIstioUseWaypoint.Name: "waypoint-sa1"})
			s.assertEvent(t, s.podXdsName("pod1"))
			// assert that we're using the correct waypoint for pod1
			s.assertWaypointAddressForPod(t, "pod1", "waypoint-sa1.ns1.svc.company.com")

			// remove the use-waypoint clabel from pod1
			s.labelPod(t, "pod1", testNS, map[string]string{})
			s.assertEvent(t, s.podXdsName("pod1"))
			// assert that pod1 is using the waypoint specified on the namespace
			s.assertWaypointAddressForPod(t, "pod1", "waypoint-ns.ns1.svc.company.com")

			// unannotate the namespace too
			s.ns.Update(&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name:        testNS,
					Annotations: map[string]string{},
				},
			})
			s.assertEvent(t, s.podXdsName("pod1"))
			// assert that we're once again using no waypoint
			s.assertWaypointAddressForPod(t, "pod1", "")

			// annotate pod2 to use a waypoint
			s.labelPod(t, "pod1", testNS, map[string]string{label.IoIstioUseWaypoint.Name: "waypoint-sa1"})
			s.assertEvent(t, s.podXdsName("pod1"))
			// assert that the correct waypoint was configured
			s.assertWaypointAddressForPod(t, "pod1", "waypoint-sa1.ns1.svc.company.com")

			// add a namespace annotation to use the namespace-scope waypoint
			s.ns.Update(&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: testNS,
					Labels: map[string]string{
						label.IoIstioUseWaypoint.Name: "waypoint-ns",
					},
				},
			})
			// pod2 should not experience any xds event
			s.assertNoEvent(t)
			// assert that pod2 is still using the waypoint specified in it's annotation
			s.assertWaypointAddressForPod(t, "pod1", "waypoint-sa1.ns1.svc.company.com")

			// assert local waypoint opt-out works as expected
			s.labelPod(t, "pod1", testNS, map[string]string{label.IoIstioUseWaypoint.Name: "none"})
			s.assertEvent(t, s.podXdsName("pod1"))
			// assert that we're using no waypoint
			s.assertWaypointAddressForPod(t, "pod1", "")
			// check that the other opt out also works
			s.labelPod(t, "pod1", testNS, map[string]string{label.IoIstioUseWaypoint.Name: "~"})
			s.assertNoEvent(t)
			s.assertWaypointAddressForPod(t, "pod1", "")
		})
	}
}

func TestWorkloadsForWaypoint(t *testing.T) {
	cases := []struct {
		name         string
		multicluster bool
	}{
		{
			name: "base",
		},
		{
			name:         "multicluster (enabled but unused)",
			multicluster: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.multicluster {
				test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
			}
			s := newAmbientTestServer(t, "", testNW, "")

			assertWaypoint := func(t *testing.T, waypointHostname string, expected ...string) {
				t.Helper()
				workloads := s.WorkloadsForWaypoint(model.WaypointKey{
					Namespace: testNS,
					Hostnames: []string{waypointHostname},
				})
				for _, workload := range workloads {
					if stored := ptr.Flatten(s.workloads.GetKey(workload.ResourceName())); stored != workload {
						t.Fatal("WorkloadsForWaypoint must return the stored WorkloadInfo pointer")
					}
				}
				wl := sets.New(slices.Map(workloads, func(e *model.WorkloadInfo) string {
					return e.ResourceName()
				})...)
				assert.Equal(t, wl, sets.New(expected...))
			}
			// Add a namespace waypoint to the pod
			s.addWaypoint(t, "10.0.0.1", "waypoint-ns", constants.WorkloadTraffic, true)
			s.addWaypoint(t, "10.0.0.2", "waypoint-sa1", constants.WorkloadTraffic, true)
			// Wait until waypoints are available
			assert.EventuallyEqual(t, func() int { return len(s.waypoints.List()) }, 2)

			s.addPods(t, "127.0.0.1", "pod1", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod1"))
			s.addPods(t, "127.0.0.2", "pod2", "sa2", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod2"))

			s.ns.Update(&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: testNS,
					Labels: map[string]string{
						label.IoIstioUseWaypoint.Name: "waypoint-ns",
					},
				},
			})

			s.assertEvent(t, s.podXdsName("pod1"), s.podXdsName("pod2"))
			assertWaypoint(t, "waypoint-ns.ns1.svc.company.com", s.podXdsName("pod1"), s.podXdsName("pod2"))
			// TODO: should this be returned? Or should it be filtered because such a waypoint does not exist

			// Add a service account waypoint to the pod
			s.labelPod(t, "pod1", testNS, map[string]string{label.IoIstioUseWaypoint.Name: "waypoint-sa1"})
			s.assertEvent(t, s.podXdsName("pod1"))

			assertWaypoint(t, "waypoint-sa1.ns1.svc.company.com", s.podXdsName("pod1"))
			assertWaypoint(t, "waypoint-ns.ns1.svc.company.com", s.podXdsName("pod2"))

			// Revert back
			s.labelPod(t, "pod1", testNS, map[string]string{})
			s.assertEvent(t, s.podXdsName("pod1"))

			assertWaypoint(t, "waypoint-ns.ns1.svc.company.com", s.podXdsName("pod1"), s.podXdsName("pod2"))
		})
	}
}

func TestWorkloadsForWaypointOrder(t *testing.T) {
	cases := []struct {
		name         string
		multicluster bool
	}{
		{
			name: "base",
		},
		{
			name:         "multicluster (enabled but unused)",
			multicluster: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.multicluster {
				test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
			}
			s := newAmbientTestServer(t, "", testNW, "")

			assertOrderedWaypoint := func(t *testing.T, hostname string, expected ...string) {
				t.Helper()
				wls := s.WorkloadsForWaypoint(model.WaypointKey{
					Namespace: testNS,
					Hostnames: []string{hostname},
				})
				wl := make([]string, len(wls))
				for i, e := range wls {
					wl[i] = e.ResourceName()
				}
				assert.Equal(t, wl, expected)
			}
			s.addWaypoint(t, "10.0.0.1", "waypoint", constants.WorkloadTraffic, true)
			// Wait until waypoint is available
			assert.EventuallyEqual(t, func() int { return len(s.waypoints.List()) }, 1)

			// expected order is pod3, pod1, pod2, which is the order of creation
			s.addPods(t,
				"127.0.0.3",
				"pod3",
				"sa3",
				map[string]string{"app": "a", label.IoIstioUseWaypoint.Name: "waypoint"},
				map[string]string{},
				true,
				corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod3"))
			s.addPods(t,
				"127.0.0.1",
				"pod1",
				"sa1",
				map[string]string{"app": "a", label.IoIstioUseWaypoint.Name: "waypoint"},
				map[string]string{},
				true,
				corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod1"))
			s.addPods(t,
				"127.0.0.2",
				"pod2",
				"sa2",
				map[string]string{"app": "a", label.IoIstioUseWaypoint.Name: "waypoint"},
				map[string]string{},
				true,
				corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod2"))
			assertOrderedWaypoint(t, "waypoint.ns1.svc.company.com",
				s.podXdsName("pod3"), s.podXdsName("pod1"), s.podXdsName("pod2"))
		})
	}
}

// This is a regression test for a case where policies added after pods were not applied when
// querying by service
func TestPolicyAfterPod(t *testing.T) {
	cases := []struct {
		name         string
		multicluster bool
	}{
		{
			name: "base",
		},
		{
			name:         "multicluster (enabled but unused)",
			multicluster: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.multicluster {
				test.SetForTest(t, &features.EnableAmbientMultiNetwork, true)
			}
			s := newAmbientTestServer(t, testC, testNW, "")

			s.addService(t, "svc1",
				map[string]string{},
				map[string]string{},
				[]int32{80}, map[string]string{"app": "a"}, "10.0.0.1")
			s.assertEvent(t, s.svcXdsName("svc1"))
			s.addPods(t, "127.0.0.1", "pod1", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
			s.assertEvent(t, s.podXdsName("pod1"))
			// Wait for pod1 to join svc1, which happens once its EndpointSlice is written.
			s.assertAddresses(t, s.addrXdsName("10.0.0.1"), "pod1", "svc1")
			s.clearEvents()
			s.addPolicy(t, "selector", testNS, map[string]string{"app": "a"}, gvk.AuthorizationPolicy, nil)
			s.assertEvent(t, s.podXdsName("pod1"))
			assert.Equal(t, s.lookup(s.svcXdsName("svc1"))[1].GetWorkload().GetAuthorizationPolicies(), []string{"ns1/selector"})
		})
	}
}

func TestAmbientSystemNamespaceNetworkChange(t *testing.T) {
	s := newAmbientTestServer(t, testC, "", "")

	s.addPods(t, "127.0.0.1", "pod1", "sa1", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
	s.assertEvent(t, s.podXdsName("pod1"))

	s.addPods(t, "127.0.0.2", "pod2", "sa2", map[string]string{"app": "a"}, nil, true, corev1.PodRunning)
	s.assertEvent(t, s.podXdsName("pod2"))

	s.addService(t, "svc1",
		map[string]string{},
		map[string]string{},
		[]int32{80}, map[string]string{"app": "a"}, "10.0.0.1")
	s.assertEvent(t, s.svcXdsName("svc1"), s.podXdsName("pod1"), s.podXdsName("pod2"))

	s.clearEvents()

	expectNetwork := func(t *testing.T, network string) {
		t.Helper()
		retry.UntilSuccessOrFail(t, func() error {
			t.Helper()
			podNames := sets.New[string]("pod1", "pod2")
			svcNames := sets.New[string]("svc1")
			addresses := s.All()
			for _, addr := range addresses {
				wl := addr.GetWorkload()
				if wl != nil {
					if !podNames.Contains(wl.Name) {
						continue
					}
					if wl.Network != network {
						return fmt.Errorf("workload %s has network %q, expected %q", wl.Name, wl.Network, network)
					}
				}
				svc := addr.GetService()
				if svc != nil {
					if !svcNames.Contains(svc.Name) {
						continue
					}
					for _, saddr := range svc.GetAddresses() {
						if saddr.GetNetwork() != network {
							return fmt.Errorf("service %s has network %q, expected %q", svc.Name, saddr.GetNetwork(), network)
						}
					}
				}
			}
			return nil
		}, retry.Timeout(time.Second*5))
	}

	t.Run("change namespace network to nw1", func(t *testing.T) {
		s.ns.CreateOrUpdate(&corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:   systemNS,
				Labels: map[string]string{label.TopologyNetwork.Name: "nw1"},
			},
		})
		expectNetwork(t, "nw1")
	})

	t.Run("change namespace network to nw2", func(t *testing.T) {
		s.ns.CreateOrUpdate(&corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:   systemNS,
				Labels: map[string]string{label.TopologyNetwork.Name: "nw2"},
			},
		})
		expectNetwork(t, "nw2")
	})
}

func TestAmbientSync(t *testing.T) {
	s := newAmbientTestServer(t, testC, testNW, "")

	go s.Run(test.NewStop(t))
	assert.EventuallyEqual(t, s.HasSynced, true)

	gateway := &k8sv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "remote-beta",
			Namespace: "default",
			Annotations: map[string]string{
				annotation.GatewayServiceAccount.Name: "eastwest-istio-eastwest",
			},
			Labels: map[string]string{
				label.TopologyNetwork.Name: "beta",
			},
		},
		Spec: k8sv1.GatewaySpec{
			GatewayClassName: "istio-remote",
			Addresses: []k8sv1.GatewaySpecAddress{
				{
					Type:  ptr.Of(k8sv1.IPAddressType),
					Value: "172.18.1.45",
				},
			},
			Listeners: []k8sv1.Listener{
				{
					Name:     "cross-network",
					Port:     15008,
					Protocol: k8sv1.ProtocolType("HBONE"),
					TLS: &k8sv1.ListenerTLSConfig{
						Mode: ptr.Of(k8sv1.TLSModeType("Passthrough")),
						Options: map[k8sv1.AnnotationKey]k8sv1.AnnotationValue{
							"gateway.istio.io/listener-protocol": "auto-passthrough",
						},
					},
				},
			},
		},
		Status: k8sv1.GatewayStatus{
			Addresses: []k8sv1.GatewayStatusAddress{
				{
					Type:  ptr.Of(k8sv1.IPAddressType),
					Value: "172.18.1.45",
				},
			},
		},
	}
	s.grc.Create(gateway)
	assert.EventuallyEqual(t, func() int {
		return len(s.All())
	}, 1)
}

type ambientTestServer struct {
	*index
	*ambientclients
	clusterID cluster.ID
	network   network.ID
	fx        *xdsfake.Updater
	t         *testing.T
}

func newAmbientTestServer(t *testing.T, clusterID cluster.ID, networkID network.ID, revision string) *ambientTestServer {
	return newAmbientTestServerWithFlags(t, clusterID, networkID, FeatureFlags{
		DefaultAllowFromWaypoint:              features.DefaultAllowFromWaypoint,
		EnableK8SServiceSelectWorkloadEntries: features.EnableK8SServiceSelectWorkloadEntries,
	}, revision, true)
}

func newAmbientTestServerFromOptions(t *testing.T, networkID network.ID, options Options, runClient bool) *ambientTestServer {
	cl := options.MultiClusterController.ConfigCluster().Client()
	for _, crd := range []schema.GroupVersionResource{
		gvr.AuthorizationPolicy,
		gvr.PeerAuthentication,
		gvr.KubernetesGateway,
		gvr.GatewayClass,
		gvr.WorkloadEntry,
		gvr.ServiceEntry,
	} {
		clienttest.MakeCRD(t, cl, crd)
	}

	// Don't auto-create feature flags here because we can't distinguish between
	// the zero-value and some user set flags
	if options.XDSUpdater == nil {
		up := xdsfake.NewFakeXDS()
		up.SplitEvents = true
		options.XDSUpdater = up
	}
	if options.MeshConfig == nil {
		options.MeshConfig = meshwatcher.NewTestWatcher(nil)
	}
	if options.StatusNotifier == nil {
		options.StatusNotifier = activenotifier.New(true)
	}
	if options.Debugger == nil {
		options.Debugger = krt.GlobalDebugHandler
	}
	if options.SystemNamespace == "" {
		options.SystemNamespace = systemNS
	}
	if options.DomainSuffix == "" {
		options.DomainSuffix = "company.com"
	}

	idx := New(options)

	dumpOnFailure(t, options.Debugger)
	a := &ambientTestServer{
		t:         t,
		clusterID: options.ClusterID,
		network:   networkID,
		index:     idx.(*index),
		fx:        options.XDSUpdater.(*xdsfake.Updater),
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
			es:    clienttest.NewWriter[*discovery.EndpointSlice](t, cl),
		},
	}

	// assume this is installed with istio
	a.gwcls.Create(&k8sv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: constants.WaypointGatewayClassName,
		},
		Spec: k8sv1.GatewayClassSpec{
			ControllerName: constants.ManagedGatewayMeshController,
		},
	})
	a.gwcls.Create(&k8sv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: constants.EastWestGatewayClassName,
		},
		Spec: k8sv1.GatewayClassSpec{
			ControllerName: constants.ManagedGatewayMeshController,
		},
	})

	// ns is more important now that we want to be able to annotate ns for svc, wl waypoint selection
	// always create the testNS enabled for ambient
	a.ns.Create(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   testNS,
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: "ambient"},
		},
	})
	a.ns.Create(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   systemNS,
			Labels: map[string]string{label.TopologyNetwork.Name: string(networkID)},
		},
	})

	if runClient {
		// We can run this cleanup safely because the stop will be closed before we wait for informers
		t.Cleanup(cl.Shutdown)
		// ambient uses EndpointSlices to find a Service's pods, which fake clients do not create.
		clienttest.RunEndpointSliceController(t, cl)
		cl.RunAndWait(test.NewStop(t))
	}

	return a
}

func newAmbientTestServerWithFlags(
	t *testing.T,
	clusterID cluster.ID,
	networkID network.ID,
	flags FeatureFlags,
	revision string,
	runClient bool,
) *ambientTestServer {
	up := xdsfake.NewFakeXDS()
	up.SplitEvents = true
	cl := kubeclient.NewFakeClient()
	t.Cleanup(cl.Shutdown)
	debugger := krt.GlobalDebugHandler
	config := mesh.DefaultMeshConfig()
	if features.EnableAmbientMultiNetwork {
		config.ServiceScopeConfigs = []*v1alpha1.MeshConfig_ServiceScopeConfigs{
			{
				ServicesSelector: &v1alpha1.LabelSelector{
					MatchExpressions: []*v1alpha1.LabelSelectorRequirement{
						{
							Key:      "istio.io/global",
							Operator: "Exists",
						},
					},
				},
				Scope: v1alpha1.MeshConfig_ServiceScopeConfigs_GLOBAL,
			},
			{
				NamespaceSelector: &v1alpha1.LabelSelector{
					MatchExpressions: []*v1alpha1.LabelSelectorRequirement{
						{
							Key:      "istio.io/global",
							Operator: "Exists",
						},
					},
				},
				Scope: v1alpha1.MeshConfig_ServiceScopeConfigs_GLOBAL,
			},
		}
	}

	meshConfig := meshwatcher.NewTestWatcher(config)

	stop := test.NewStop(t)
	mcOpts := multicluster.ControllerOptions{
		Client:          cl,
		ClusterID:       clusterID,
		SystemNamespace: systemNS,
		MeshConfig:      meshConfig,
		ClientBuilder:   testingBuildClientsFromConfig(t),
		Debugger:        debugger,
	}

	o := Options{
		Revision:               revision,
		SystemNamespace:        systemNS,
		DomainSuffix:           "company.com",
		ClusterID:              clusterID,
		XDSUpdater:             up,
		StatusNotifier:         activenotifier.New(true),
		Debugger:               debugger,
		Flags:                  flags,
		MeshConfig:             meshConfig,
		MultiClusterController: multicluster.NewController(mcOpts),
	}

	if err := o.MultiClusterController.Run(stop); err != nil {
		t.Fatalf("failed to run multicluster controller: %v", err)
	}

	return newAmbientTestServerFromOptions(t, networkID, o, runClient)
}

func dumpOnFailure(t *testing.T, debugger *krt.DebugHandler) {
	t.Cleanup(func() {
		if t.Failed() {
			b, err := yaml.Marshal(debugger)
			// See if we have an error and print it so that Marshal problems are not silent
			if err != nil {
				t.Log(err.Error())
			}
			t.Log(string(b))
		}
	})
}

const secretNamespace string = "istio-system"

type clusterCredential struct {
	clusterID  string
	kubeconfig []byte
}

func makeSecret(ns string, secret string, clusterConfigs ...clusterCredential) *corev1.Secret {
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secret,
			Namespace: ns,
			Labels: map[string]string{
				multicluster.MultiClusterSecretLabel: "true",
			},
		},
		Data: map[string][]byte{},
	}

	for _, config := range clusterConfigs {
		s.Data[config.clusterID] = config.kubeconfig
	}
	return s
}

var kubeconfig = 0

func testingBuildClientsFromConfig(t test.Failer) func([]byte, cluster.ID, ...func(*rest.Config)) (kubeclient.Client, error) {
	return func(kubeConfig []byte, c cluster.ID, configOverrides ...func(*rest.Config)) (kubeclient.Client, error) {
		client := kubeclient.NewFakeClient()
		for _, crd := range []schema.GroupVersionResource{
			gvr.AuthorizationPolicy,
			gvr.PeerAuthentication,
			gvr.KubernetesGateway,
			gvr.GatewayClass,
			gvr.WorkloadEntry,
			gvr.ServiceEntry,
		} {
			clienttest.MakeCRD(t, client, crd)
		}
		return client, nil
	}
}

func (s *ambientTestServer) deleteNetworkGatewayForClient(t *testing.T, name string, grc clienttest.TestWriter[*k8sv1.Gateway]) {
	t.Helper()
	grc.Delete(name, testNS)
}

func (s *ambientTestServer) addNetworkGatewayForClient(t *testing.T, ip, network string, grc clienttest.TestWriter[*k8sv1.Gateway]) {
	s.addNetworkGatewaySpecificAddressForClient(t, ip, "", "east-west", network, true, grc)
}

func (s *ambientTestServer) addNetworkGatewaySpecificAddressForClient(
	t *testing.T,
	ip, hostname, name, network string,
	ready bool,
	grc clienttest.TestWriter[*k8sv1.Gateway],
) {
	t.Helper()
	gatewaySpec := k8sv1.GatewaySpec{
		GatewayClassName: constants.EastWestGatewayClassName,
		Listeners: []k8sv1.Listener{
			{
				Name:     "mesh",
				Port:     15008,
				Protocol: "HBONE",
				TLS: &k8sv1.ListenerTLSConfig{
					Mode: ptr.Of(k8sv1.TLSModeTerminate),
					Options: map[k8sv1.AnnotationKey]k8sv1.AnnotationValue{
						"gateway.istio.io/tls-terminate-mode": "ISTIO_MUTUAL",
					},
				},
			},
		},
	}

	gateway := k8sv1.Gateway{
		TypeMeta: metav1.TypeMeta{
			Kind:       gvk.KubernetesGateway.Kind,
			APIVersion: gvk.KubernetesGateway.GroupVersion(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testNS,
			Labels: map[string]string{
				"topology.istio.io/network": network,
			},
		},
		Spec:   gatewaySpec,
		Status: k8sv1.GatewayStatus{},
	}

	if ready {
		addr := []k8sv1.GatewayStatusAddress{}
		if ip != "" {
			addr = append(addr, k8sv1.GatewayStatusAddress{Type: ptr.Of(k8sv1.IPAddressType), Value: ip})
		}
		if hostname != "" {
			addr = append(addr, k8sv1.GatewayStatusAddress{Type: ptr.Of(k8sv1.HostnameAddressType), Value: hostname})
		}
		gateway.Status = k8sv1.GatewayStatus{
			Addresses: addr,
		}
	}

	grc.CreateOrUpdate(&gateway)
}

func (s *ambientTestServer) addWaypoint(t *testing.T, ip, name, trafficType string, ready bool) {
	s.addWaypointForClient(t, ip, name, trafficType, ready, s.grc)
}

func (s *ambientTestServer) addWaypointForClient(t *testing.T, ip, name, trafficType string, ready bool, grc clienttest.TestWriter[*k8sv1.Gateway]) {
	s.addWaypointSpecificAddressForClient(t, ip, fmt.Sprintf("%s.%s.svc.%s", name, testNS, s.DomainSuffix), name, trafficType, ready, grc)
}

func (s *ambientTestServer) addWaypointSpecificAddressForClient(
	t *testing.T,
	ip, hostname, name, trafficType string,
	ready bool,
	grc clienttest.TestWriter[*k8sv1.Gateway],
) {
	t.Helper()
	fromSame := k8sv1.NamespacesFromSame
	gatewaySpec := k8sv1.GatewaySpec{
		GatewayClassName: constants.WaypointGatewayClassName,
		Listeners: []k8sv1.Listener{
			{
				Name:     "mesh",
				Port:     15008,
				Protocol: "HBONE",
				AllowedRoutes: &k8sv1.AllowedRoutes{
					Namespaces: &k8sv1.RouteNamespaces{
						From: &fromSame,
					},
				},
			},
		},
	}

	gateway := k8sv1.Gateway{
		TypeMeta: metav1.TypeMeta{
			Kind:       gvk.KubernetesGateway.Kind,
			APIVersion: gvk.KubernetesGateway.GroupVersion(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testNS,
		},
		Spec:   gatewaySpec,
		Status: k8sv1.GatewayStatus{},
	}
	labels := make(map[string]string, 2)
	if trafficType != "" && validTrafficTypes.Contains(trafficType) {
		labels[label.IoIstioWaypointFor.Name] = trafficType
	} else {
		labels[label.IoIstioWaypointFor.Name] = constants.ServiceTraffic
	}
	gateway.Labels = labels

	if ready {
		addr := []k8sv1.GatewayStatusAddress{}
		if ip != "" {
			addr = append(addr, k8sv1.GatewayStatusAddress{Type: ptr.Of(k8sv1.IPAddressType), Value: ip})
		}
		if hostname != "" {
			addr = append(addr, k8sv1.GatewayStatusAddress{Type: ptr.Of(k8sv1.HostnameAddressType), Value: hostname})
		}
		gateway.Status = k8sv1.GatewayStatus{
			Addresses: addr,
		}
	}

	grc.CreateOrUpdate(&gateway)
}

// nolint: unparam // (trafficType isn't used today due to refactors, but not worth confusion of unparaming)
func (s *ambientTestServer) addWaypointSpecificAddress(t *testing.T, ip, hostname, name, trafficType string, ready bool) {
	s.addWaypointSpecificAddressForClient(t, ip, hostname, name, trafficType, ready, s.grc)
}

func (s *ambientTestServer) deleteWaypoint(t *testing.T, name string) {
	s.deleteWaypointForClient(t, name, s.grc)
}

func (s *ambientTestServer) deleteWaypointForClient(t *testing.T, name string, grc clienttest.TestWriter[*k8sv1.Gateway]) {
	t.Helper()
	grc.Delete(name, testNS)
}

func (s *ambientTestServer) addPodsForClient(t *testing.T, ip string, name, sa string, labels map[string]string,
	annotations map[string]string, markReady bool, phase corev1.PodPhase, pc clienttest.TestClient[*corev1.Pod],
) {
	t.Helper()
	pod := generatePod(ip, name, testNS, sa, "node1", labels, annotations)

	p := pc.Get(name, pod.Namespace)
	if p == nil {
		// Apiserver doesn't allow Create to modify the pod status; in real world it's a 2 part process
		pod.Status = corev1.PodStatus{}
		newPod := pc.Create(pod)
		if markReady {
			setPodReady(newPod)
		}
		newPod.Status.PodIP = ip
		newPod.Status.Phase = phase
		newPod.Status.PodIPs = []corev1.PodIP{
			{
				IP: ip,
			},
		}
		pc.UpdateStatus(newPod)
	} else {
		pc.Update(pod)
	}
}

func (s *ambientTestServer) addPods(t *testing.T, ip string, name, sa string, labels map[string]string,
	annotations map[string]string, markReady bool, phase corev1.PodPhase,
) {
	s.addPodsForClient(t, ip, name, sa, labels, annotations, markReady, phase, s.pc)
}

// just overwrites the labels
// nolint: unparam
func (s *ambientTestServer) labelPod(t *testing.T, name, ns string, labels map[string]string) {
	s.labelPodForClient(t, name, ns, labels, s.pc)
}

// just overwrites the labels
// nolint: unparam
func (s *ambientTestServer) labelPodForClient(t *testing.T, name, ns string, labels map[string]string, pc clienttest.TestClient[*corev1.Pod]) {
	t.Helper()

	p := pc.Get(name, ns)
	if p == nil {
		return
	}
	p.ObjectMeta.Labels = labels
	pc.Update(p)
}

// just overwrites the labels
// nolint: unparam
func (s *ambientTestServer) labelService(t *testing.T, name, ns string, labels map[string]string) {
	s.labelServiceForClient(t, name, ns, labels, s.sc)
}

// just overwrites the labels
// nolint: unparam
func (s *ambientTestServer) labelServiceForClient(t *testing.T, name, ns string, labels map[string]string, sc clienttest.TestClient[*corev1.Service]) {
	t.Helper()

	svc := sc.Get(name, testNS)
	if svc == nil {
		return
	}
	svc.ObjectMeta.Labels = labels
	sc.Update(svc)
}

func (s *ambientTestServer) addWorkloadEntries(t *testing.T, ip string, name, sa string, labels map[string]string) {
	s.addWorkloadEntriesForClient(t, ip, name, sa, labels, s.we)
}

func (s *ambientTestServer) addWorkloadEntriesForClient(
	t *testing.T,
	ip string,
	name,
	sa string,
	labels map[string]string,
	we clienttest.TestWriter[*apiv1alpha3.WorkloadEntry],
) {
	t.Helper()
	we.CreateOrUpdate(generateWorkloadEntry(ip, name, "ns1", sa, labels, nil))
}

func generateWorkloadEntry(ip, name, namespace, saName string, labels map[string]string, annotations map[string]string) *apiv1alpha3.WorkloadEntry {
	return &apiv1alpha3.WorkloadEntry{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Labels:      labels,
			Annotations: annotations,
			Namespace:   namespace,
		},
		Spec: v1alpha3.WorkloadEntry{
			Address:        ip,
			ServiceAccount: saName,
			Labels:         labels,
		},
	}
}

func (s *ambientTestServer) deleteWorkloadEntry(t *testing.T, name string) {
	s.deleteWorkloadEntryForClient(t, name, s.we)
}

func (s *ambientTestServer) deleteWorkloadEntryForClient(t *testing.T, name string, we clienttest.TestWriter[*apiv1alpha3.WorkloadEntry]) {
	t.Helper()
	we.Delete(name, "ns1")
}

func (s *ambientTestServer) addServiceEntry(t *testing.T,
	hostStr string,
	addresses []string,
	name,
	ns string,
	labels map[string]string,
	epAddresses []string,
) {
	s.addServiceEntryForClient(t, hostStr, addresses, name, ns, labels, epAddresses, s.se)
}

func (s *ambientTestServer) addServiceEntryForClient(t *testing.T,
	hostStr string,
	addresses []string,
	name,
	ns string,
	labels map[string]string,
	epAddresses []string,
	se clienttest.TestWriter[*apiv1alpha3.ServiceEntry],
) {
	t.Helper()

	se.CreateOrUpdate(&apiv1alpha3.ServiceEntry{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			Labels:    labels,
			CreationTimestamp: metav1.Time{
				Time: time.Now(),
			},
		},
		Spec:   *generateServiceEntry(hostStr, addresses, labels, epAddresses),
		Status: v1alpha3.ServiceEntryStatus{},
	})
}

func generateServiceEntry(host string, addresses []string, labels map[string]string, epAddresses []string) *v1alpha3.ServiceEntry {
	var endpoints []*v1alpha3.WorkloadEntry
	var workloadSelector *v1alpha3.WorkloadSelector

	if epAddresses == nil {
		workloadSelector = &v1alpha3.WorkloadSelector{
			Labels: labels,
		}
	} else {
		endpoints = []*v1alpha3.WorkloadEntry{}
		for _, addr := range epAddresses {
			endpoints = append(endpoints, &v1alpha3.WorkloadEntry{
				Address: addr,
				Labels:  labels,
				Ports: map[string]uint32{
					"http": 8081, // we will override the SE http port
				},
			})
		}
	}

	return &v1alpha3.ServiceEntry{
		Hosts:     []string{host},
		Addresses: addresses,
		Ports: []*v1alpha3.ServicePort{
			{
				Name:       "http",
				Number:     80,
				TargetPort: 8080,
			},
		},
		WorkloadSelector: workloadSelector,
		Endpoints:        endpoints,
	}
}

func (s *ambientTestServer) deleteServiceEntry(t *testing.T, name string, rest ...string) {
	l := len(rest)
	if l > 1 {
		t.Fatalf("deleteServiceEntry failed, too many args: %d", l)
	}
	ns := testNS
	if l == 1 {
		ns = rest[0]
	}
	s.deleteServiceEntryForClient(t, name, ns, s.se)
}

func (s *ambientTestServer) deleteServiceEntryForClient(t *testing.T, name, ns string, se clienttest.TestWriter[*apiv1alpha3.ServiceEntry]) {
	t.Helper()
	se.Delete(name, ns)
}

// assert that the one, and only one, canonical service for a given hostname is the desired service (by name of the resource)
func (s *ambientTestServer) assertCanonicalService(t *testing.T, key, want string) {
	t.Helper()
	var have, found string
	all := s.services.List()
	for _, si := range all {
		found = ""
		if si.Service.Hostname != key {
			// not the hostname we are looking for
			continue
		}
		if si.Service.Canonical {
			found = si.Service.Name
		}
		if have != "" && found != "" {
			t.Fatalf("found more that one canonical service for the same key(%s)", key)
		}
		if have == "" && found != "" {
			have = found
		}
	}
	assert.Equal(t, have, want)
}

func (s *ambientTestServer) assertAddresses(t *testing.T, lookup string, names ...string) {
	t.Helper()
	want := sets.New(names...)
	assert.EventuallyEqual(t, func() sets.String {
		addresses := s.lookup(lookup)
		have := sets.New[string]()
		for _, address := range addresses {
			// Validate we pre-marshal everything
			assert.Equal(t, address.Marshaled != nil, true)
			if address.GetWorkload() != nil {
				assert.Equal(t, address.MarshaledWorkload != nil, true)
			}
			switch addr := address.Address.Type.(type) {
			case *workloadapi.Address_Workload:
				have.Insert(addr.Workload.Name)
			case *workloadapi.Address_Service:
				have.Insert(addr.Service.Name)
			}
		}
		return have
	}, want, retry.Timeout(time.Second*3))
}

func (s *ambientTestServer) assertWorkloads(t *testing.T, lookup string, state workloadapi.WorkloadStatus, names ...string) {
	t.Helper()
	want := sets.New(names...)
	assert.EventuallyEqual(t, func() sets.String {
		workloads := s.lookup(lookup)
		have := sets.New[string]()
		for _, wl := range workloads {
			switch addr := wl.Address.Type.(type) {
			case *workloadapi.Address_Workload:
				if addr.Workload.Status == state {
					have.Insert(addr.Workload.Name)
				}
			}
		}
		return have
	}, want, retry.Timeout(time.Second*3))
}

// Make sure there are no two workloads in the index with similar UIDs
func (s *ambientTestServer) assertUniqueWorkloads(t *testing.T) {
	t.Helper()
	uids := sets.New[string]()
	workloads := s.lookup("")
	for _, wl := range workloads {
		if wl.GetWorkload() != nil && uids.InsertContains(wl.GetWorkload().GetUid()) {
			t.Fatalf("Index has workloads with the same UID: %s", wl.GetWorkload().GetUid())
		}
	}
}

func (s *ambientTestServer) deletePolicy(name, ns string, kind config.GroupVersionKind,
) {
	s.deletePolicyForClient(name, ns, kind, s.authz, s.pa)
}

func (s *ambientTestServer) deletePolicyForClient(name, ns string, kind config.GroupVersionKind,
	authz clienttest.TestWriter[*clientsecurityv1beta1.AuthorizationPolicy],
	pa clienttest.TestWriter[*clientsecurityv1beta1.PeerAuthentication],
) {
	switch kind {
	case gvk.AuthorizationPolicy:
		authz.Delete(name, ns)
	case gvk.PeerAuthentication:
		pa.Delete(name, ns)
	}
}

func (s *ambientTestServer) addPolicy(t *testing.T, name, ns string, selector map[string]string,
	kind config.GroupVersionKind, modify func(controllers.Object),
) {
	s.addPolicyForClient(t, name, ns, selector, kind, modify, s.authz, s.pa)
}

func (s *ambientTestServer) addPolicyForClient(t *testing.T, name, ns string, selector map[string]string,
	kind config.GroupVersionKind, modify func(controllers.Object),
	authz clienttest.TestWriter[*clientsecurityv1beta1.AuthorizationPolicy],
	pa clienttest.TestWriter[*clientsecurityv1beta1.PeerAuthentication],
) {
	t.Helper()
	var sel *v1beta1.WorkloadSelector
	if selector != nil {
		sel = &v1beta1.WorkloadSelector{
			MatchLabels: selector,
		}
	}
	switch kind {
	case gvk.AuthorizationPolicy:
		pol := &clientsecurityv1beta1.AuthorizationPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: ns,
			},
			Spec: auth.AuthorizationPolicy{
				Selector: sel,
			},
		}
		if modify != nil {
			modify(pol)
		}
		authz.CreateOrUpdate(pol)
	case gvk.PeerAuthentication:
		pol := &clientsecurityv1beta1.PeerAuthentication{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: ns,
			},
			Spec: auth.PeerAuthentication{
				Selector: sel,
			},
		}
		if modify != nil {
			modify(pol)
		}
		pa.CreateOrUpdate(pol)
	}
}

func (s *ambientTestServer) deletePod(t *testing.T, name string) {
	s.deletePodForClient(t, name, s.pc)
}

func (s *ambientTestServer) deletePodForClient(t *testing.T, name string, pc clienttest.TestClient[*corev1.Pod]) {
	t.Helper()
	pc.Delete(name, testNS)
}

func (s *ambientTestServer) assertEvent(t *testing.T, ip ...string) {
	t.Helper()
	s.assertUnorderedEvent(t, ip...)
}

func (s *ambientTestServer) assertUnorderedEvent(t *testing.T, ip ...string) {
	t.Helper()
	ev := []xdsfake.Event{}
	for _, i := range ip {
		ev = append(ev, xdsfake.Event{Type: "xds", ID: i})
	}
	s.fx.MatchOrFail(t, ev...)
}

func (s *ambientTestServer) assertNoMatchingEvent(t *testing.T, ip string) {
	t.Helper()
	s.fx.AssertNoMatch(t, time.Millisecond*10, xdsfake.EventMatcher{Type: "xds", IDPrefix: ip})
}

func (s *ambientTestServer) assertNoEvent(t *testing.T) {
	t.Helper()
	s.fx.AssertEmpty(t, time.Millisecond*10)
}

func (s *ambientTestServer) deleteService(t *testing.T, name string) {
	s.deleteServiceForClient(t, name, s.sc)
}

func (s *ambientTestServer) deleteServiceForClient(t *testing.T, name string, sc clienttest.TestClient[*corev1.Service]) {
	t.Helper()
	sc.Delete(name, testNS)
}

func (s *ambientTestServer) addService(t *testing.T, name string, labels, annotations map[string]string,
	ports []int32, selector map[string]string, ip string,
) {
	s.addServiceForClient(t, name, labels, annotations, ports, selector, ip, s.sc)
}

func (s *ambientTestServer) addServiceForClient(t *testing.T, name string, labels, annotations map[string]string,
	ports []int32, selector map[string]string, ip string, sc clienttest.TestClient[*corev1.Service],
) {
	t.Helper()
	service := generateService(name, testNS, labels, annotations, ports, selector, ip)
	sc.CreateOrUpdate(service)
}

// setEndpointSlice writes the EndpointSlice for a Service created with clienttest.ManualEndpointSlicesAnnotation,
// listing the given pods.
// nolint: unparam
func (s *ambientTestServer) setEndpointSlice(t *testing.T, service string, pods ...string) {
	t.Helper()
	endpoints := make([]discovery.Endpoint, 0, len(pods))
	for _, name := range pods {
		p := s.pc.Get(name, testNS)
		endpoints = append(endpoints, discovery.Endpoint{
			Addresses: []string{p.Status.PodIP},
			Conditions: discovery.EndpointConditions{
				Ready: ptr.Of(true),
			},
			TargetRef: &corev1.ObjectReference{
				Kind:      gvk.Pod.Kind,
				Name:      p.Name,
				Namespace: p.Namespace,
				UID:       p.UID,
			},
		})
	}
	s.es.CreateOrUpdate(&discovery.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      service + "-manual",
			Namespace: testNS,
			Labels: map[string]string{
				discovery.LabelServiceName: service,
			},
		},
		AddressType: discovery.AddressTypeIPv4,
		Endpoints:   endpoints,
		Ports: []discovery.EndpointPort{
			{
				Name:     ptr.Of("tcp-port"),
				Protocol: ptr.Of(corev1.ProtocolTCP),
				Port:     ptr.Of(int32(80)),
			},
		},
	})
}

func (s *ambientTestServer) lookup(key string) []model.AddressInfo {
	if key == "" {
		return s.All()
	}
	return s.Lookup(key)
}

func (s *ambientTestServer) clearEvents() {
	s.fx.Clear()
}

// Returns the XDS resource name for the given pod.
func (s *ambientTestServer) podXdsName(name string) string {
	return s.podXdsNameForCluster(name, s.clusterID)
}

func (s *ambientTestServer) podXdsNameForCluster(name string, clusterID cluster.ID) string {
	return fmt.Sprintf("%s//Pod/%s/%s",
		clusterID, testNS, name)
}

// Returns the XDS resource name for the given address.
func (s *ambientTestServer) addrXdsName(addr string) string {
	return string(s.network) + "/" + addr
}

// Returns the XDS resource name for the given service.
func (s *ambientTestServer) svcXdsName(serviceName string) string {
	return fmt.Sprintf("%s/%s", testNS, s.hostnameForService(serviceName))
}

// Returns the hostname for the given service.
func (s *ambientTestServer) hostnameForService(serviceName string) string {
	return fmt.Sprintf("%s.%s.svc.company.com", serviceName, testNS)
}

func (s *ambientTestServer) xdsNamespacedHostname(hostname string, rest ...string) string {
	ns := testNS
	if len(rest) >= 1 {
		ns = rest[0]
	}
	return fmt.Sprintf("%s/%s", ns, hostname)
}

// Returns the XDS resource name for the given WorkloadEntry.
func (s *ambientTestServer) wleXdsName(wleName string) string {
	return s.wleXdsNameForCluster(wleName, s.clusterID)
}

func (s *ambientTestServer) wleXdsNameForCluster(wleName string, clusterID cluster.ID) string {
	return fmt.Sprintf("%s/networking.istio.io/WorkloadEntry/%s/%s",
		clusterID, testNS, wleName)
}

// Returns the XDS resource name for the given ServiceEntry IP address.
func (s *ambientTestServer) seIPXdsName(name string, ip string) string {
	return s.seIPXdsNameForCluster(name, ip, s.clusterID)
}

func (s *ambientTestServer) seIPXdsNameForCluster(name string, ip string, clusterID cluster.ID, rest ...string) string {
	ns := testNS
	if len(rest) >= 1 {
		ns = rest[0]
	}
	return fmt.Sprintf("%s/networking.istio.io/ServiceEntry/%s/%s/%s",
		clusterID, ns, name, ip)
}

func generatePod(ip, name, namespace, saName, node string, labels map[string]string, annotations map[string]string) *corev1.Pod {
	automount := false
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Labels:      labels,
			Annotations: annotations,
			Namespace:   namespace,
			CreationTimestamp: metav1.Time{
				Time: time.Now(),
			},
		},
		Spec: corev1.PodSpec{
			ServiceAccountName:           saName,
			NodeName:                     node,
			AutomountServiceAccountToken: &automount,
			// Validation requires this
			Containers: []corev1.Container{
				{
					Name:  "test",
					Image: "ununtu",
				},
			},
		},
		// The cache controller uses this as key, required by our impl.
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{
				{
					Type:               corev1.PodReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: metav1.Now(),
				},
			},
			PodIP:  ip,
			HostIP: ip,
			PodIPs: []corev1.PodIP{
				{
					IP: ip,
				},
			},
			Phase: corev1.PodRunning,
		},
	}
}

func setPodReady(pod *corev1.Pod) {
	pod.Status.Conditions = []corev1.PodCondition{
		{
			Type:               corev1.PodReady,
			Status:             corev1.ConditionTrue,
			LastTransitionTime: metav1.Now(),
		},
	}
}

func generateService(name, namespace string, labels, annotations map[string]string,
	ports []int32, selector map[string]string, ip string,
) *corev1.Service {
	svcPorts := make([]corev1.ServicePort, 0)
	for _, p := range ports {
		svcPorts = append(svcPorts, corev1.ServicePort{
			Name:     "tcp-port",
			Port:     p,
			Protocol: "http",
		})
	}

	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Annotations: annotations,
			Labels:      labels,
		},
		Spec: corev1.ServiceSpec{
			ClusterIP: ip,
			Ports:     svcPorts,
			Selector:  selector,
			Type:      corev1.ServiceTypeClusterIP,
		},
	}
}

// pushRequestRecorder captures the PushRequest produced by event handlers under test.
type pushRequestRecorder struct {
	req *model.PushRequest
}

func (p *pushRequestRecorder) EDSUpdate(model.ShardKey, string, string, []*model.IstioEndpoint)  {}
func (p *pushRequestRecorder) EDSReplace(model.ShardKey, string, string, []*model.IstioEndpoint) {}
func (p *pushRequestRecorder) EDSCacheUpdate(model.ShardKey, string, string, []*model.IstioEndpoint) {
}
func (p *pushRequestRecorder) SvcUpdate(model.ShardKey, string, string, model.Event) {}
func (p *pushRequestRecorder) ConfigUpdate(req *model.PushRequest)                   { p.req = req }
func (p *pushRequestRecorder) ProxyUpdate(cluster.ID, string)                        {}
func (p *pushRequestRecorder) RemoveShard(model.ShardKey)                            {}
func (p *pushRequestRecorder) PruneShard(model.ShardKey, map[string]sets.String)     {}

func TestPushXdsAddressWaypointRefs(t *testing.T) {
	waypoint := &workloadapi.GatewayAddress{
		Destination: &workloadapi.GatewayAddress_Hostname{
			Hostname: &workloadapi.NamespacedHostname{Namespace: "default", Hostname: "waypoint.default.svc.cluster.local"},
		},
	}
	waypointRef := model.WaypointReference{Namespace: "default", Hostname: "waypoint.default.svc.cluster.local"}
	attached := &model.WorkloadInfo{Workload: &workloadapi.Workload{Uid: "cluster0//Pod/default/a", Waypoint: waypoint}}
	unattached := &model.WorkloadInfo{Workload: &workloadapi.Workload{Uid: "cluster0//Pod/default/a"}}

	cases := []struct {
		name  string
		event krt.Event[*model.WorkloadInfo]
		want  sets.Set[model.WaypointReference]
	}{
		{
			name:  "workload without waypoint",
			event: krt.Event[*model.WorkloadInfo]{New: &unattached, Event: controllers.EventAdd},
			want:  sets.New[model.WaypointReference](),
		},
		{
			name:  "workload attached to waypoint",
			event: krt.Event[*model.WorkloadInfo]{New: &attached, Event: controllers.EventAdd},
			want:  sets.New(waypointRef),
		},
		{
			// The waypoint a workload detaches from must still see the change to drop its config
			name:  "workload detached from waypoint",
			event: krt.Event[*model.WorkloadInfo]{Old: &attached, New: &unattached, Event: controllers.EventUpdate},
			want:  sets.New(waypointRef),
		},
		{
			name:  "attached workload deleted",
			event: krt.Event[*model.WorkloadInfo]{Old: &attached, Event: controllers.EventDelete},
			want:  sets.New(waypointRef),
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			rec := &pushRequestRecorder{}
			PushXdsAddress(rec, (*model.WorkloadInfo).ResourceName, (*model.WorkloadInfo).WaypointRef)([]krt.Event[*model.WorkloadInfo]{tt.event})
			assert.Equal(t, rec.req.WaypointsUpdated, tt.want)
			assert.Equal(t, rec.req.AddressesUpdated, sets.New("cluster0//Pod/default/a"))
		})
	}
}

func TestPushXdsAddressServiceWaypointRefs(t *testing.T) {
	waypoint := &workloadapi.GatewayAddress{
		Destination: &workloadapi.GatewayAddress_Hostname{
			Hostname: &workloadapi.NamespacedHostname{Namespace: "default", Hostname: "waypoint.default.svc.cluster.local"},
		},
	}
	waypointRef := model.WaypointReference{Namespace: "default", Hostname: "waypoint.default.svc.cluster.local"}
	svc := func(wp *workloadapi.GatewayAddress) *model.ServiceInfo {
		return &model.ServiceInfo{Service: &workloadapi.Service{Namespace: "default", Hostname: "a.default.svc.cluster.local", Waypoint: wp}}
	}
	attached, unattached := svc(waypoint), svc(nil)

	cases := []struct {
		name  string
		event krt.Event[*model.ServiceInfo]
		want  sets.Set[model.WaypointReference]
	}{
		{"service attached", krt.Event[*model.ServiceInfo]{New: &attached, Event: controllers.EventAdd}, sets.New(waypointRef)},
		{
			// The waypoint a service detaches from must still see the change to drop it from its scope
			"service detached",
			krt.Event[*model.ServiceInfo]{Old: &attached, New: &unattached, Event: controllers.EventUpdate},
			sets.New(waypointRef),
		},
		{"attached service deleted", krt.Event[*model.ServiceInfo]{Old: &attached, Event: controllers.EventDelete}, sets.New(waypointRef)},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			rec := &pushRequestRecorder{}
			PushXdsAddress(rec, (*model.ServiceInfo).ResourceName, (*model.ServiceInfo).WaypointRef)([]krt.Event[*model.ServiceInfo]{tt.event})
			assert.Equal(t, rec.req.WaypointsUpdated, tt.want)
		})
	}
}
