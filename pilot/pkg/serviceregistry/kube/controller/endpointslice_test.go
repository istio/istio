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

package controller

import (
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	mcs "sigs.k8s.io/mcs-api/pkg/apis/v1alpha1"

	"istio.io/api/label"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/serviceregistry/kube"
	"istio.io/istio/pilot/pkg/serviceregistry/util/xdsfake"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/kube/kclient/clienttest"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
)

func TestEndpointSliceFromMCSShouldBeIgnored(t *testing.T) {
	const (
		ns      = "nsa"
		svcName = "svc1"
		appName = "prod-app"
	)

	controller, fx := NewFakeControllerWithOptions(t, FakeControllerOptions{})

	node := generateNode("node1", map[string]string{
		NodeZoneLabel:              "zone1",
		NodeRegionLabel:            "region1",
		label.TopologySubzone.Name: "subzone1",
	})
	addNodes(t, controller, node)

	pod := generatePod([]string{"128.0.0.1"}, "pod1", ns, "svcaccount", "node1",
		map[string]string{"app": appName}, map[string]string{})
	pods := []*corev1.Pod{pod}
	addPods(t, controller, fx, pods...)

	createServiceWait(controller, svcName, ns, []string{"10.0.0.1"}, nil, nil,
		[]int32{8080}, map[string]string{"app": appName}, t)

	// Ensure that the service is available.
	hostname := kube.ServiceHostname(svcName, ns, controller.opts.DomainSuffix)
	svc := controller.GetService(hostname)
	if svc == nil {
		t.Fatal("failed to get service")
	}

	// Create an endpoint that indicates it's an MCS endpoint for the service.
	svc1Ips := []string{"128.0.0.1"}
	portNames := []string{"tcp-port"}
	createEndpoints(t, controller, svcName, ns, portNames, svc1Ips, nil, map[string]string{
		mcs.LabelServiceName: svcName,
	})
	fx.AssertEmpty(t, time.Millisecond*50)

	// Ensure that no endpoint is create
	endpoints := GetEndpoints(svc, controller.Endpoints)
	assert.Equal(t, len(endpoints), 0)
}

func TestEndpointSliceCache(t *testing.T) {
	cache := newEndpointSliceCache()
	hostname := host.Name("foo")

	// add a endpoint
	ep1 := &model.IstioEndpoint{
		Addresses:       []string{"1.2.3.4"},
		ServicePortName: "http",
	}

	// add a endpoint with multiple addresses
	epMulAddrs := &model.IstioEndpoint{
		Addresses:       []string{"1.1.1.1", "2001:1::1"},
		ServicePortName: "http",
	}
	cache.Update(hostname, "slice1", []*model.IstioEndpoint{ep1, epMulAddrs})
	if !testEndpointsEqual(cache.Get(hostname), []*model.IstioEndpoint{ep1, epMulAddrs}) {
		t.Fatal("unexpected endpoints")
	}
	if !cache.Has(hostname) {
		t.Fatal("expect to find the host name")
	}
	// add a new endpoint
	ep2 := &model.IstioEndpoint{
		Addresses:       []string{"2.3.4.5"},
		ServicePortName: "http",
	}
	cache.Update(hostname, "slice1", []*model.IstioEndpoint{ep1, epMulAddrs, ep2})
	if !testEndpointsEqual(cache.Get(hostname), []*model.IstioEndpoint{ep1, epMulAddrs, ep2}) {
		t.Fatal("unexpected endpoints")
	}

	// change service port name
	ep1 = &model.IstioEndpoint{
		Addresses:       []string{"1.2.3.4"},
		ServicePortName: "http2",
	}
	epMulAddrs = &model.IstioEndpoint{
		Addresses:       []string{"1.1.1.1", "2001:1::1"},
		ServicePortName: "http2",
	}
	ep2 = &model.IstioEndpoint{
		Addresses:       []string{"2.3.4.5"},
		ServicePortName: "http2",
	}
	cache.Update(hostname, "slice1", []*model.IstioEndpoint{ep1, epMulAddrs, ep2})
	if !testEndpointsEqual(cache.Get(hostname), []*model.IstioEndpoint{ep1, epMulAddrs, ep2}) {
		t.Fatal("unexpected endpoints")
	}

	// add a new slice
	ep3 := &model.IstioEndpoint{
		Addresses:       []string{"3.4.5.6"},
		ServicePortName: "http2",
	}
	cache.Update(hostname, "slice2", []*model.IstioEndpoint{ep3})
	if !testEndpointsEqual(cache.Get(hostname), []*model.IstioEndpoint{ep1, epMulAddrs, ep2, ep3}) {
		t.Fatal("unexpected endpoints")
	}

	// dedup when transitioning
	cache.Update(hostname, "slice2", []*model.IstioEndpoint{ep2, ep3})
	if !testEndpointsEqual(cache.Get(hostname), []*model.IstioEndpoint{ep1, epMulAddrs, ep2, ep3}) {
		t.Fatal("unexpected endpoints")
	}

	cache.Delete(hostname, "slice1")
	if !testEndpointsEqual(cache.Get(hostname), []*model.IstioEndpoint{ep2, ep3}) {
		t.Fatal("unexpected endpoints")
	}

	cache.Delete(hostname, "slice2")
	if cache.Get(hostname) != nil {
		t.Fatal("unexpected endpoints")
	}
}

func testEndpointsEqual(a, b []*model.IstioEndpoint) bool {
	if len(a) != len(b) {
		return false
	}
	m1 := make(map[endpointKey]int)
	m2 := make(map[endpointKey]int)
	for _, i := range a {
		m1[endpointKey{i.FirstAddressOrNil(), i.ServicePortName}]++
	}
	for _, i := range b {
		m2[endpointKey{i.FirstAddressOrNil(), i.ServicePortName}]++
	}
	return apiequality.Semantic.DeepEqual(m1, m2)
}

func TestUpdateEndpointCacheForSlice(t *testing.T) {
	const (
		ns      = "nsa"
		svcName = "svc1"
		podName = "pod1"
		appName = "prod-app"
	)

	portName := "tcp-port"
	portNum := int32(8080)

	controller, fx := NewFakeControllerWithOptions(t, FakeControllerOptions{})

	node := generateNode("node1", map[string]string{
		NodeZoneLabel:              "zone1",
		NodeRegionLabel:            "region1",
		label.TopologySubzone.Name: "subzone1",
	})
	addNodes(t, controller, node)

	pod := generatePod([]string{"128.0.0.1"}, podName, ns, "svcaccount", "node1",
		map[string]string{"app": appName}, map[string]string{})

	addPods(t, controller, fx, pod)

	createServiceWait(controller, svcName, ns, []string{"10.0.0.1"}, nil, nil,
		[]int32{portNum}, map[string]string{"app": appName}, t)

	// Ensure that the service is available.
	hostname := kube.ServiceHostname(svcName, ns, controller.opts.DomainSuffix)
	svc := controller.GetService(hostname)
	if svc == nil {
		t.Fatal("failed to get service")
	}

	ref := &corev1.ObjectReference{
		Kind:      "Pod",
		Namespace: ns,
		Name:      podName,
	}
	// Add the reference to the service. Used by EndpointSlice logic only.
	labels := make(map[string]string)
	labels[discovery.LabelServiceName] = svcName
	eas := make([]corev1.EndpointAddress, 0)
	eas = append(eas, corev1.EndpointAddress{IP: "128.0.0.1", TargetRef: ref})

	eps := make([]corev1.EndpointPort, 0)
	eps = append(eps, corev1.EndpointPort{Name: portName, Port: portNum})

	// Endpoints is deprecated in k8s >=1.33, but we should still support it.
	// nolint: staticcheck
	endpoint := &corev1.Endpoints{
		ObjectMeta: metav1.ObjectMeta{
			Name:      svcName,
			Namespace: ns,
			Labels:    labels,
		},
		Subsets: []corev1.EndpointSubset{{
			Addresses: eas,
			Ports:     eps,
		}},
	}

	// Endpoints is deprecated in k8s >=1.33, but we should still support it.
	// nolint: staticcheck
	clienttest.NewWriter[*corev1.Endpoints](t, controller.client).CreateOrUpdate(endpoint)

	esps := make([]discovery.EndpointPort, 0)
	esps = append(esps, discovery.EndpointPort{Name: &portName, Port: &portNum})

	sliceEndpoint := make([]discovery.Endpoint, 0, 2)
	// Add IPv4 slice endpoint for the istioEndpoint
	sliceEndpoint = append(sliceEndpoint, discovery.Endpoint{
		Addresses: []string{"128.0.0.1"},
		TargetRef: ref,
	})

	// Add slice endpoint for a istioEndpoint
	endpointSlice := &discovery.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      svcName,
			Namespace: ns,
			Labels:    labels,
		},
		Endpoints: sliceEndpoint,
		Ports:     esps,
	}

	expectedIstioEP := &model.IstioEndpoint{
		Addresses:       []string{"128.0.0.1"},
		ServicePortName: "tcp-port",
	}
	controller.endpoints.updateEndpointCacheForSlice(hostname, endpointSlice)
	istioEPs := controller.endpoints.endpointCache.Get(hostname)

	if len(istioEPs) == 0 {
		t.Errorf("Failed: no istioEndpoint instance can be found based on host name [%v]", hostname)
	}
	if len(istioEPs) != 1 {
		t.Errorf("Failed: the number of istioEndpoint instance is incorrect, expected %v, but got %v", 1, len(istioEPs))
	}
	if len(istioEPs[0].Addresses) != len(expectedIstioEP.Addresses) {
		t.Errorf("Failed: the istioEndpoint has different Addresses, expected %v, but got %v", len(expectedIstioEP.Addresses), len(istioEPs[0].Addresses))
	}

	// Check the IP address of the istioEndpoint
	var containIPaddr bool
	for _, addr := range istioEPs[0].Addresses {
		containIPaddr = false
		for _, expectedAddr := range expectedIstioEP.Addresses {
			if addr == expectedAddr {
				containIPaddr = true
			}
		}
		if !containIPaddr {
			t.Errorf("The istioEndpoint IP address [%v] is unexpected", addr)
		}
	}
}

func TestUpdateEndpointCacheForSliceWithMultiAddrs(t *testing.T) {
	const (
		ns      = "nsa"
		svcName = "svc1"
		podName = "pod1"
		appName = "prod-app"
	)

	portName := "tcp-port"
	portNum := int32(8080)

	// Enable the Dual Stack features for testing UpdateEndpointCacheForSlice
	test.SetForTest(t, &features.EnableDualStack, true)

	dualStackPod := generatePod([]string{"128.0.0.1", "2001:1::1"}, podName, ns, "svcaccount", "node1",
		map[string]string{"app": appName}, map[string]string{})

	basicService := generateService(svcName, ns, nil, nil, []int32{portNum}, map[string]string{"app": appName}, []string{"10.0.0.1", "2001:1::255"})
	serviceWithoutSelector := basicService.DeepCopy()
	serviceWithoutSelector.Spec.Selector = nil
	hostname := kube.ServiceHostname(svcName, ns, defaultFakeDomainSuffix)

	podReference := &corev1.ObjectReference{
		Kind:      "Pod",
		Namespace: ns,
		Name:      podName,
	}
	// Add the reference to the service. Used by EndpointSlice logic only.
	sliceLabels := map[string]string{
		discovery.LabelServiceName: svcName,
	}
	managedsliceLabels := map[string]string{
		discovery.LabelServiceName: svcName,
		discovery.LabelManagedBy:   "endpointslice-controller.k8s.io",
	}

	cases := []struct {
		name      string
		pod       *corev1.Pod
		service   *corev1.Service
		slices    []*discovery.EndpointSlice
		assertion [][]string
	}{
		{
			name:    "simple dual stack",
			pod:     dualStackPod,
			service: basicService,
			slices: []*discovery.EndpointSlice{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "v4",
						Namespace: ns,
						Labels:    managedsliceLabels,
					},
					AddressType: discovery.AddressTypeIPv4,
					Endpoints: []discovery.Endpoint{
						{
							Addresses: []string{"128.0.0.1"},
							TargetRef: podReference,
						},
					},
					Ports: []discovery.EndpointPort{{
						Name: &portName, Port: &portNum,
					}},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "v6",
						Namespace: ns,
						Labels:    managedsliceLabels,
					},
					AddressType: discovery.AddressTypeIPv6,
					Endpoints: []discovery.Endpoint{
						{
							Addresses: []string{"2001:1::1"},
							TargetRef: podReference,
						},
					},
					Ports: []discovery.EndpointPort{{
						Name: &portName, Port: &portNum,
					}},
				},
			},
			assertion: [][]string{{"128.0.0.1", "2001:1::1"}},
		},
		{
			name:    "dual stack but only one endpointslice",
			pod:     dualStackPod,
			service: basicService,
			slices: []*discovery.EndpointSlice{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "v4",
						Namespace: ns,
						Labels:    managedsliceLabels,
					},
					AddressType: discovery.AddressTypeIPv4,
					Endpoints: []discovery.Endpoint{
						{
							Addresses: []string{"128.0.0.1"},
							TargetRef: podReference,
						},
					},
					Ports: []discovery.EndpointPort{{
						Name: &portName, Port: &portNum,
					}},
				},
			},
			// TODO: should be only 128.0.0.1 probably
			assertion: [][]string{{"128.0.0.1", "2001:1::1"}},
		},
		{
			name:    "manual endpoints without targetRef",
			pod:     dualStackPod,
			service: serviceWithoutSelector,
			slices: []*discovery.EndpointSlice{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "manual-v4",
						Namespace: ns,
						Labels:    sliceLabels,
					},
					AddressType: discovery.AddressTypeIPv4,
					Endpoints: []discovery.Endpoint{
						// No targetRef! But happens to match a pod IP
						{Addresses: []string{"128.0.0.1"}},
						// Completely random IP
						{Addresses: []string{"129.0.0.1"}},
					},
					Ports: []discovery.EndpointPort{{
						Name: &portName, Port: &portNum,
					}},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "manual-v6",
						Namespace: ns,
						Labels:    sliceLabels,
					},
					AddressType: discovery.AddressTypeIPv6,
					Endpoints: []discovery.Endpoint{
						// No targetRef! But happens to match a pod IP
						{Addresses: []string{"2001:1::1"}},
						// Completely random IP
						{Addresses: []string{"2001:1::42"}},
					},
					Ports: []discovery.EndpointPort{{
						Name: &portName, Port: &portNum,
					}},
				},
			},
			assertion: [][]string{{"128.0.0.1"}, {"129.0.0.1"}, {"2001:1::1"}, {"2001:1::42"}},
		},
		{
			name:    "manual endpoints with targetRef",
			pod:     dualStackPod,
			service: serviceWithoutSelector,
			slices: []*discovery.EndpointSlice{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "manual-v4",
						Namespace: ns,
						Labels:    sliceLabels,
					},
					AddressType: discovery.AddressTypeIPv4,
					Endpoints: []discovery.Endpoint{
						{Addresses: []string{"128.0.0.1"}, TargetRef: podReference},
						// Completely random IP
						{Addresses: []string{"129.0.0.1"}},
					},
					Ports: []discovery.EndpointPort{{
						Name: &portName, Port: &portNum,
					}},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "manual-v6",
						Namespace: ns,
						Labels:    sliceLabels,
					},
					AddressType: discovery.AddressTypeIPv6,
					Endpoints: []discovery.Endpoint{
						{Addresses: []string{"2001:1::1"}, TargetRef: podReference},
						// Completely random IP
						{Addresses: []string{"2001:1::42"}},
					},
					Ports: []discovery.EndpointPort{{
						Name: &portName, Port: &portNum,
					}},
				},
			},
			assertion: [][]string{{"128.0.0.1", "2001:1::1"}, {"129.0.0.1"}, {"2001:1::42"}},
		},
		{
			name:    "mixed manual and selector",
			pod:     dualStackPod,
			service: basicService,
			slices: []*discovery.EndpointSlice{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "v4",
						Namespace: ns,
						Labels:    managedsliceLabels,
					},
					AddressType: discovery.AddressTypeIPv4,
					Endpoints: []discovery.Endpoint{
						{
							Addresses: []string{"128.0.0.1"},
							TargetRef: podReference,
						},
					},
					Ports: []discovery.EndpointPort{{
						Name: &portName, Port: &portNum,
					}},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "v6",
						Namespace: ns,
						Labels:    managedsliceLabels,
					},
					AddressType: discovery.AddressTypeIPv6,
					Endpoints: []discovery.Endpoint{
						{
							Addresses: []string{"2001:1::1"},
							TargetRef: podReference,
						},
					},
					Ports: []discovery.EndpointPort{{
						Name: &portName, Port: &portNum,
					}},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "manual-v4",
						Namespace: ns,
						Labels:    sliceLabels,
					},
					AddressType: discovery.AddressTypeIPv4,
					Endpoints: []discovery.Endpoint{
						// Completely random IP
						{Addresses: []string{"129.0.0.1"}},
					},
					Ports: []discovery.EndpointPort{{
						Name: &portName, Port: &portNum,
					}},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "manual-v6",
						Namespace: ns,
						Labels:    sliceLabels,
					},
					AddressType: discovery.AddressTypeIPv6,
					Endpoints: []discovery.Endpoint{
						// Completely random IP
						{Addresses: []string{"2001:1::42"}},
					},
					Ports: []discovery.EndpointPort{{
						Name: &portName, Port: &portNum,
					}},
				},
			},
			assertion: [][]string{{"128.0.0.1", "2001:1::1"}, {"129.0.0.1"}, {"2001:1::42"}},
		},
		{
			name:    "unknown pod targetRef",
			pod:     dualStackPod,
			service: basicService,
			slices: []*discovery.EndpointSlice{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "v4",
						Namespace: ns,
						Labels:    managedsliceLabels,
					},
					AddressType: discovery.AddressTypeIPv4,
					Endpoints: []discovery.Endpoint{
						{
							Addresses: []string{"128.0.0.1"},
							TargetRef: podReference,
						},
						{
							Addresses: []string{"129.0.0.1"},
							TargetRef: &corev1.ObjectReference{
								Kind:      "Pod",
								Namespace: ns,
								Name:      "unknown-pod-name",
							},
						},
					},
					Ports: []discovery.EndpointPort{{
						Name: &portName, Port: &portNum,
					}},
				},
			},
			// 129.0.0.1 references a pod, but we don't know about it (yet?). Do not include it. Otherwise we would send traffic
			// to it but without valid configuration.
			assertion: [][]string{{"128.0.0.1", "2001:1::1"}},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			controller, fx := NewFakeControllerWithOptions(t, FakeControllerOptions{})
			eps := clienttest.Wrap(t, controller.endpoints.slices)

			node := generateNode("node1", map[string]string{
				NodeZoneLabel:              "zone1",
				NodeRegionLabel:            "region1",
				label.TopologySubzone.Name: "subzone1",
			})
			addNodes(t, controller, node)

			addPods(t, controller, fx, tt.pod)
			clienttest.Wrap(t, controller.services).CreateOrUpdate(tt.service)
			controller.opts.XDSUpdater.(*xdsfake.Updater).WaitOrFail(t, "service")

			for _, ep := range tt.slices {
				eps.Create(ep)
			}
			assert.EventuallyEqual(t, func() [][]string {
				iep := controller.endpoints.endpointCache.Get(hostname)
				return slices.SortBy(slices.Map(iep, func(e *model.IstioEndpoint) []string {
					return e.Addresses
				}), func(a []string) string {
					return strings.Join(a, ",")
				})
			}, tt.assertion)
		})
	}
}

func TestEndpointSliceMetadataOnlyUpdate(t *testing.T) {
	controller, fx := NewFakeControllerWithOptions(t, FakeControllerOptions{})

	createServiceWithoutClusterIP(controller, "svc1", "nsa", nil,
		[]int32{8080}, map[string]string{"app": "prod-app"}, t)
	fx.WaitOrFail(t, "service")

	createEndpoints(t, controller, "svc1", "nsa", []string{"tcp-port"}, []string{"128.0.0.1"}, nil, nil)
	host := string(kube.ServiceHostname("svc1", "nsa", controller.opts.DomainSuffix))
	fx.MatchOrFail(t, xdsfake.Event{Type: "xds", ID: host})
	fx.Clear()

	esClient := clienttest.Wrap(t, controller.endpoints.slices)
	es := esClient.Get("svc1", "nsa").DeepCopy()
	es.Annotations = map[string]string{"example.com/git-sha": "abc"}
	esClient.Update(es)
	fx.AssertEmpty(t, 100*time.Millisecond)

	es = esClient.Get("svc1", "nsa").DeepCopy()
	es.Endpoints = append(es.Endpoints, discovery.Endpoint{Addresses: []string{"128.0.0.2"}})
	esClient.Update(es)
	fx.MatchOrFail(t, xdsfake.Event{Type: "xds", ID: host})
}

func TestEndpointSliceDeletedServiceLeavesNoShardKey(t *testing.T) {
	c, fx := NewFakeControllerWithOptions(t, FakeControllerOptions{})
	createServiceWait(c, "svc1", "nsa", []string{"10.0.0.1"}, nil, nil, []int32{8080}, map[string]string{"app": "test"}, t)
	hostname := kube.ServiceHostname("svc1", "nsa", c.opts.DomainSuffix)
	writer := clienttest.NewWriter[*discovery.EndpointSlice](t, c.client)
	portName, port := "tcp-port", int32(8080)
	slices := clienttest.Wrap(t, c.endpoints.slices)
	for i, ip := range []string{"128.0.0.1", "128.0.0.2"} {
		writer.CreateOrUpdate(&discovery.EndpointSlice{
			ObjectMeta:  metav1.ObjectMeta{Name: fmt.Sprintf("svc1-%d", i), Namespace: "nsa", Labels: map[string]string{discovery.LabelServiceName: "svc1"}},
			AddressType: discovery.AddressTypeIPv4,
			Ports:       []discovery.EndpointPort{{Name: &portName, Port: &port}},
			Endpoints:   []discovery.Endpoint{{Addresses: []string{ip}}},
		})
	}
	assert.EventuallyEqual(t, func() int { return len(c.endpoints.endpointCache.Get(hostname)) }, 2)

	// The Service is gone before its slices are, so the slice events arrive for an unknown Service.
	clienttest.Wrap(t, c.services).Delete("svc1", "nsa")
	assert.EventuallyEqual(t, func() bool { return c.GetService(hostname) == nil }, true)
	fx.Clear()
	slices.Delete("svc1-0", "nsa")
	slices.Delete("svc1-1", "nsa")
	assert.EventuallyEqual(t, func() bool { return c.endpoints.endpointCache.Has(hostname) }, false)

	// The first slice delete still has endpoints left; the last one is for a Service that is gone.
	fx.MatchOrFail(t,
		xdsfake.Event{Type: "eds", ID: string(hostname)},
		xdsfake.Event{Type: "service", ID: string(hostname)},
	)
	_, found := c.Endpoints.ShardsForService(string(hostname), "nsa")
	assert.Equal(t, found, false)
}

// A pod metadata update must refresh every affected slice without replacing
// endpoint objects in unrelated slices, including across selecting Services.
func TestPodLabelUpdatePreservesUnchangedSlices(t *testing.T) {
	for _, withRef := range []bool{true, false} {
		t.Run(fmt.Sprintf("targetRef=%v", withRef), func(t *testing.T) {
			c, fx := NewFakeControllerWithOptions(t, FakeControllerOptions{})
			pod := generatePod([]string{"128.0.0.1"}, "changed", "nsa", "", "", map[string]string{"app": "test", "version": "old"}, nil)
			other := generatePod([]string{"128.0.0.2"}, "unchanged", "nsa", "", "", map[string]string{"app": "test"}, nil)
			addPods(t, c, fx, pod, other)
			writer := clienttest.NewWriter[*discovery.EndpointSlice](t, c.client)
			hosts := []host.Name{}
			for _, service := range []string{"first", "second"} {
				createServiceWait(c, service, "nsa", []string{"10.0.0.1"}, nil, nil, []int32{8080}, map[string]string{"app": "test"}, t)
				hostname := kube.ServiceHostname(service, "nsa", c.opts.DomainSuffix)
				hosts = append(hosts, hostname)
				// Two slices reference the changed pod to cover duplicate membership during movement.
				for i, p := range []*corev1.Pod{pod, other, pod} {
					var ref *corev1.ObjectReference
					if withRef {
						ref = &corev1.ObjectReference{Kind: "Pod", Namespace: p.Namespace, Name: p.Name}
					}
					portName, port := "tcp-port", int32(8080)
					writer.CreateOrUpdate(&discovery.EndpointSlice{
						ObjectMeta:  metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", service, i), Namespace: "nsa", Labels: map[string]string{discovery.LabelServiceName: service}},
						AddressType: discovery.AddressTypeIPv4,
						Ports:       []discovery.EndpointPort{{Name: &portName, Port: &port}},
						Endpoints:   []discovery.Endpoint{{Addresses: []string{p.Status.PodIP}, TargetRef: ref}},
					})
				}
			}
			snapshot := func() map[string]*model.IstioEndpoint {
				cache := c.endpoints.endpointCache
				cache.mu.RLock()
				defer cache.mu.RUnlock()
				result := map[string]*model.IstioEndpoint{}
				for _, hostname := range hosts {
					for name, endpoints := range cache.endpointsByServiceAndSlice[hostname] {
						if len(endpoints) == 1 {
							result[name] = endpoints[0]
						}
					}
				}
				return result
			}
			assert.EventuallyEqual(t, func() int { return len(snapshot()) }, 6)
			before := snapshot()
			updated := pod.DeepCopy()
			updated.Labels["version"] = "new"
			clienttest.Wrap(t, c.podsClient).CreateOrUpdate(updated)
			assert.EventuallyEqual(t, func() int {
				count := 0
				for _, ep := range snapshot() {
					if ep.Labels["version"] == "new" {
						count++
					}
				}
				return count
			}, 4)
			after := snapshot()
			for _, service := range []string{"first", "second"} {
				name := service + "-1"
				if before[name] != after[name] {
					t.Errorf("unchanged slice %s had its endpoint rebuilt", name)
				}
			}
			for _, hostname := range hosts {
				assert.Equal(t, len(c.endpoints.endpointCache.Get(hostname)), 2)
				assert.EventuallyEqual(t, func() int { return len(GetEndpoints(c.GetService(hostname), c.Endpoints)) }, 2)
				assert.EventuallyEqual(t, func() int {
					count := 0
					for _, ep := range GetEndpoints(c.GetService(hostname), c.Endpoints) {
						if ep.Labels["version"] == "new" {
							count++
						}
					}
					return count
				}, 1)
			}
		})
	}
}

func TestEndpointSliceContainsPod(t *testing.T) {
	pod := generatePod([]string{"10.0.0.1", "2001:db8::1"}, "pod", "ns", "", "", nil, nil)
	// A second pod in another namespace, to check that references are matched by namespace and name together.
	other := generatePod([]string{"10.0.1.1"}, "other-pod", "other", "", "", nil, nil)
	for _, tt := range []struct {
		name      string
		namespace string
		address   string
		ref       *corev1.ObjectReference
		want      bool
	}{
		{"pod reference", "ns", "10.0.0.99", &corev1.ObjectReference{Kind: "Pod", Name: "pod", Namespace: "ns"}, true},
		{"different pod same IP", "ns", "10.0.0.1", &corev1.ObjectReference{Kind: "Pod", Name: "other", Namespace: "ns"}, false},
		{"different reference namespace", "ns", "10.0.0.1", &corev1.ObjectReference{Kind: "Pod", Name: "pod", Namespace: "other"}, false},
		{"manual IPv4", "ns", "10.0.0.1", nil, true},
		{"manual IPv6", "ns", "2001:db8::1", nil, true},
		{"manual other namespace", "other", "10.0.0.1", nil, false},
		{"manual other address", "ns", "10.0.0.2", nil, false},
		{"non-pod reference", "ns", "10.0.0.1", &corev1.ObjectReference{Kind: "Node", Name: "node"}, true},
		{"cross-namespace pod reference", "ns", "10.0.0.99", &corev1.ObjectReference{Kind: "Pod", Name: "other-pod", Namespace: "other"}, true},
		{"pod name in wrong namespace", "ns", "10.0.0.99", &corev1.ObjectReference{Kind: "Pod", Name: "other-pod", Namespace: "ns"}, false},
		{"manual IP of pod in other namespace", "ns", "10.0.1.1", nil, false},
		{"manual IP of second pod", "other", "10.0.1.1", nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			slice := &discovery.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{Namespace: tt.namespace},
				Endpoints:  []discovery.Endpoint{{Addresses: []string{tt.address}, TargetRef: tt.ref}},
			}
			assert.Equal(t, endpointSliceContainsPods(slice, newPodRefs(other, pod)), tt.want)
		})
	}
}
