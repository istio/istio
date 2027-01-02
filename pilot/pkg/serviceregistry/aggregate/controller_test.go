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

package aggregate

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"go.uber.org/atomic"
	apiequality "k8s.io/apimachinery/pkg/api/equality"

	meshconfig "istio.io/api/mesh/v1alpha1"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/serviceregistry"
	"istio.io/istio/pilot/pkg/serviceregistry/memory"
	"istio.io/istio/pilot/pkg/serviceregistry/mock"
	"istio.io/istio/pilot/pkg/serviceregistry/provider"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/labels"
	"istio.io/istio/pkg/test/util/retry"
)

type mockMeshConfigHolder struct {
	trustDomainAliases []string
}

func (mh mockMeshConfigHolder) Mesh() *meshconfig.MeshConfig {
	return &meshconfig.MeshConfig{
		TrustDomainAliases: mh.trustDomainAliases,
	}
}

func buildMockController() *Controller {
	discovery1 := memory.NewServiceDiscovery(mock.ReplicatedFooServiceV1.ShallowCopy(),
		mock.HelloService.ShallowCopy(),
		mock.ExtHTTPService.ShallowCopy(),
	)
	for _, port := range mock.HelloService.Ports {
		discovery1.AddInstance(mock.MakeServiceInstance(mock.HelloService, port, 0, model.Locality{}))
		discovery1.AddInstance(mock.MakeServiceInstance(mock.HelloService, port, 1, model.Locality{}))
	}

	discovery2 := memory.NewServiceDiscovery(mock.ReplicatedFooServiceV2.ShallowCopy(),
		mock.WorldService.ShallowCopy(),
		mock.ExtHTTPSService.ShallowCopy(),
	)
	for _, port := range mock.WorldService.Ports {
		discovery2.AddInstance(mock.MakeServiceInstance(mock.WorldService, port, 0, model.Locality{}))
		discovery2.AddInstance(mock.MakeServiceInstance(mock.WorldService, port, 1, model.Locality{}))
	}
	registry1 := serviceregistry.Simple{
		ProviderID:          provider.ID("mockAdapter1"),
		DiscoveryController: discovery1,
	}

	registry2 := serviceregistry.Simple{
		ProviderID:          provider.ID("mockAdapter2"),
		DiscoveryController: discovery2,
	}

	// No config cluster (should be fine since this is a test)
	ctls := NewController(Options{&mockMeshConfigHolder{}, ""})
	ctls.AddRegistry(registry1)
	ctls.AddRegistry(registry2)

	return ctls
}

// return aggregator and cluster1 and cluster2 service discovery
func buildMockControllerForMultiCluster() (*Controller, *memory.ServiceDiscovery, *memory.ServiceDiscovery) {
	discovery1 := memory.NewServiceDiscovery(mock.HelloService)

	discovery2 := memory.NewServiceDiscovery(mock.MakeService(mock.ServiceArgs{
		Hostname:        mock.HelloService.Hostname,
		Address:         "10.1.2.0",
		ServiceAccounts: []string{},
		ClusterID:       "cluster-2",
	}), mock.WorldService)

	registry1 := serviceregistry.Simple{
		ProviderID:          provider.Kubernetes,
		ClusterID:           "cluster-1",
		DiscoveryController: discovery1,
	}

	registry2 := serviceregistry.Simple{
		ProviderID:          provider.Kubernetes,
		ClusterID:           "cluster-2",
		DiscoveryController: discovery2,
	}

	ctls := NewController(Options{})
	ctls.AddRegistry(registry1)
	ctls.AddRegistry(registry2)

	return ctls, discovery1, discovery2
}

func TestServicesForMultiCluster(t *testing.T) {
	originalHelloService := mock.HelloService.ShallowCopy()
	aggregateCtl, _, registry2 := buildMockControllerForMultiCluster()
	// List Services from aggregate controller
	services := aggregateCtl.Services()

	// Set up ground truth hostname values
	hosts := map[host.Name]bool{
		mock.HelloService.Hostname: false,
		mock.WorldService.Hostname: false,
	}

	count := 0
	// Compare return value to ground truth
	for _, svc := range services {
		if counted, existed := hosts[svc.Hostname]; existed && !counted {
			count++
			hosts[svc.Hostname] = true
		}
	}

	if count != len(hosts) {
		t.Fatalf("Cluster local service map expected size %d, actual %v vs %v", count, hosts, services)
	}

	// Now verify ClusterVIPs for each service
	ClusterVIPs := map[host.Name]map[cluster.ID][]string{
		mock.HelloService.Hostname: {
			"cluster-1": []string{"10.1.0.0"},
			"cluster-2": []string{"10.1.2.0"},
		},
		mock.WorldService.Hostname: {
			"cluster-2": []string{"10.2.0.0"},
		},
	}
	for _, svc := range services {
		if !apiequality.Semantic.DeepEqual(svc.ClusterVIPs.Addresses, ClusterVIPs[svc.Hostname]) {
			t.Fatalf("Service %s ClusterVIPs actual %v, expected %v", svc.Hostname,
				svc.ClusterVIPs.Addresses, ClusterVIPs[svc.Hostname])
		}
	}

	registry2.RemoveService(mock.HelloService.Hostname)
	// List Services from aggregate controller
	services = aggregateCtl.Services()
	// Now verify ClusterVIPs for each service
	ClusterVIPs = map[host.Name]map[cluster.ID][]string{
		mock.HelloService.Hostname: {
			"cluster-1": []string{"10.1.0.0"},
		},
		mock.WorldService.Hostname: {
			"cluster-2": []string{"10.2.0.0"},
		},
	}
	for _, svc := range services {
		if !apiequality.Semantic.DeepEqual(svc.ClusterVIPs.Addresses, ClusterVIPs[svc.Hostname]) {
			t.Fatalf("Service %s ClusterVIPs actual %v, expected %v", svc.Hostname,
				svc.ClusterVIPs.Addresses, ClusterVIPs[svc.Hostname])
		}
	}

	// check HelloService is not mutated
	if !reflect.DeepEqual(originalHelloService, mock.HelloService) {
		t.Errorf("Original hello service is mutated")
	}
}

func TestServices(t *testing.T) {
	aggregateCtl := buildMockController()
	// List Services from aggregate controller
	services := aggregateCtl.Services()

	// Set up ground truth hostname values
	serviceMap := map[host.Name]bool{
		mock.HelloService.Hostname:    false,
		mock.ExtHTTPService.Hostname:  false,
		mock.WorldService.Hostname:    false,
		mock.ExtHTTPSService.Hostname: false,
	}

	svcCount := 0
	// Compare return value to ground truth
	for _, svc := range services {
		if counted, existed := serviceMap[svc.Hostname]; existed && !counted {
			svcCount++
			serviceMap[svc.Hostname] = true
		}
	}

	if svcCount != len(serviceMap) {
		t.Fatal("Return services does not match ground truth")
	}
}

func TestGetService(t *testing.T) {
	aggregateCtl := buildMockController()

	// Get service from mockAdapter1
	svc := aggregateCtl.GetService(mock.HelloService.Hostname)
	if svc == nil {
		t.Fatal("Fail to get service")
	}
	if svc.Hostname != mock.HelloService.Hostname {
		t.Fatal("Returned service is incorrect")
	}

	// Get service from mockAdapter2
	svc = aggregateCtl.GetService(mock.WorldService.Hostname)
	if svc == nil {
		t.Fatal("Fail to get service")
	}
	if svc.Hostname != mock.WorldService.Hostname {
		t.Fatal("Returned service is incorrect")
	}
}

func TestGetProxyServiceTargets(t *testing.T) {
	aggregateCtl := buildMockController()

	// Get Instances from mockAdapter1
	instances := aggregateCtl.GetProxyServiceTargets(&model.Proxy{IPAddresses: []string{mock.HelloInstanceV0}})
	if len(instances) != 6 {
		t.Fatalf("Returned GetProxyServiceTargets' amount %d is not correct", len(instances))
	}
	for _, inst := range instances {
		if inst.Service.Hostname != mock.HelloService.Hostname {
			t.Fatal("Returned Instance is incorrect")
		}
	}

	// Get Instances from mockAdapter2
	instances = aggregateCtl.GetProxyServiceTargets(&model.Proxy{IPAddresses: []string{mock.MakeIP(mock.WorldService, 1)}})
	if len(instances) != 6 {
		t.Fatalf("Returned GetProxyServiceTargets' amount %d is not correct", len(instances))
	}
	for _, inst := range instances {
		if inst.Service.Hostname != mock.WorldService.Hostname {
			t.Fatal("Returned Instance is incorrect")
		}
	}
}

func TestGetProxyWorkloadLabels(t *testing.T) {
	// If no registries return workload labels, we must return nil, rather than an empty list.
	// This ensures callers can distinguish between no labels, and labels not found.
	aggregateCtl := buildMockController()

	instances := aggregateCtl.GetProxyWorkloadLabels(&model.Proxy{IPAddresses: []string{mock.HelloInstanceV0}})
	if instances != nil {
		t.Fatalf("expected nil workload labels, got: %v", instances)
	}
}

func TestGetProxyWorkloadLabelsFromExternalRegistry(t *testing.T) {
	ctl := NewController(Options{&mockMeshConfigHolder{}, "local"})
	external := memory.NewServiceDiscovery()
	external.AddWorkload("1.2.3.4", labels.Instance{"app": "external"})
	ctl.AddRegistry(serviceregistry.Simple{ProviderID: provider.External, ClusterID: "local", DiscoveryController: external})
	local := memory.NewServiceDiscovery()
	local.AddWorkload("1.2.3.4", labels.Instance{"app": "pod"})
	ctl.AddRegistry(serviceregistry.Simple{ProviderID: provider.Kubernetes, ClusterID: "remote", DiscoveryController: local})

	p := &model.Proxy{IPAddresses: []string{"1.2.3.4"}, Metadata: &model.NodeMetadata{ClusterID: "remote"}}
	if got := ctl.GetProxyWorkloadLabels(p)["app"]; got != "pod" {
		t.Fatalf("cluster-local workload should win, got %q", got)
	}
	p.Metadata.ClusterID = "other-remote"
	if got := ctl.GetProxyWorkloadLabels(p)["app"]; got != "external" {
		t.Fatalf("external registry must be consulted for remote workloads, got %q", got)
	}
}

func TestAddRegistry(t *testing.T) {
	registries := []serviceregistry.Simple{
		{
			ProviderID:          "registry1",
			ClusterID:           "cluster1",
			DiscoveryController: memory.NewServiceDiscovery(),
		},
		{
			ProviderID:          "registry2",
			ClusterID:           "cluster2",
			DiscoveryController: memory.NewServiceDiscovery(),
		},
		{
			ProviderID:          provider.Kubernetes,
			ClusterID:           "cluster3",
			DiscoveryController: memory.NewServiceDiscovery(),
		},
	}
	ctrl := NewController(Options{})

	registry1Counter := atomic.NewInt32(0)
	registry2Counter := atomic.NewInt32(0)

	for _, r := range registries {
		counter := atomic.NewInt32(0)
		clusterID := r.Cluster()
		if clusterID == "cluster1" {
			counter = registry1Counter
		}
		if clusterID == "cluster2" {
			counter = registry2Counter
		}
		ctrl.AppendServiceHandlerForCluster(clusterID, func(_, curr *model.Service, event model.Event) {
			counter.Add(1)
		})
		ctrl.AddRegistry(r)
	}
	if l := len(ctrl.registries); l != 3 {
		t.Fatalf("Expected length of the registries slice should be 3, got %d", l)
	}

	if ctrl.registries[0].Instance.Provider() != provider.Kubernetes {
		t.Errorf("expected first registry should be %s, but got %s", provider.Kubernetes,
			ctrl.registries[0].Instance.Provider())
	}

	registries[0].DiscoveryController.(*memory.ServiceDiscovery).AddService(mock.HelloService)
	registries[1].DiscoveryController.(*memory.ServiceDiscovery).AddService(mock.HelloService)

	ctrl.DeleteRegistry(registries[1].Cluster(), registries[1].Provider())
	ctrl.UnRegisterHandlersForCluster(registries[1].Cluster())
	registries[0].DiscoveryController.(*memory.ServiceDiscovery).AddService(mock.HelloService)

	if registry1Counter.Load() != 3 {
		t.Errorf("cluster1 expected 3 event, but got %d", registry1Counter.Load())
	}
	if registry2Counter.Load() != 2 {
		t.Errorf("cluster2 expected 2 event, but got %d", registry2Counter.Load())
	}
}

// A service defined differently across clusters must merge the same way regardless of the order
// the clusters were registered in.
func TestKubeRegistryOrder(t *testing.T) {
	const hostname = "istiod-remote.istio-system.svc.cluster.local"
	kubeRegistry := func(id cluster.ID, address string, resolution model.Resolution) serviceregistry.Simple {
		svc := mock.MakeService(mock.ServiceArgs{Hostname: hostname, Address: address, ClusterID: id})
		svc.Resolution = resolution
		return serviceregistry.Simple{
			ProviderID:          provider.Kubernetes,
			ClusterID:           id,
			DiscoveryController: memory.NewServiceDiscovery(svc),
		}
	}
	external := serviceregistry.Simple{
		ProviderID:          provider.External,
		ClusterID:           "cluster-a",
		DiscoveryController: memory.NewServiceDiscovery(),
	}
	clusterA := kubeRegistry("cluster-a", "10.0.0.10", model.ClientSideLB)
	clusterB := kubeRegistry("cluster-b", "0.0.0.0", model.Passthrough)
	clusterC := kubeRegistry("cluster-c", "10.0.0.30", model.DNSLB)

	cases := []struct {
		name                      string
		configCluster             cluster.ID
		initialRegistries         []serviceregistry.Simple
		wantOrder                 []cluster.ID
		wantResolution            model.Resolution
		update                    func(*Controller)
		wantOrderAfterUpdate      []cluster.ID
		wantResolutionAfterUpdate model.Resolution
	}{
		{
			name:           "ordered by cluster ID",
			configCluster:  "cluster-c",
			wantOrder:      []cluster.ID{"cluster-a", "cluster-b"},
			wantResolution: model.ClientSideLB,
		},
		{
			name:           "config cluster first",
			configCluster:  "cluster-b",
			wantOrder:      []cluster.ID{"cluster-b", "cluster-a"},
			wantResolution: model.Passthrough,
		},
		{
			name:           "add config cluster",
			configCluster:  "cluster-c",
			wantOrder:      []cluster.ID{"cluster-a", "cluster-b"},
			wantResolution: model.ClientSideLB,
			update: func(ctrl *Controller) {
				ctrl.AddRegistry(clusterC)
			},
			wantOrderAfterUpdate:      []cluster.ID{"cluster-c", "cluster-a", "cluster-b"},
			wantResolutionAfterUpdate: model.DNSLB,
		},
		{
			name:              "delete config cluster",
			configCluster:     "cluster-b",
			initialRegistries: []serviceregistry.Simple{clusterC},
			wantOrder:         []cluster.ID{"cluster-b", "cluster-a", "cluster-c"},
			wantResolution:    model.Passthrough,
			update: func(ctrl *Controller) {
				ctrl.DeleteRegistry(clusterB.Cluster(), clusterB.Provider())
			},
			wantOrderAfterUpdate:      []cluster.ID{"cluster-a", "cluster-c"},
			wantResolutionAfterUpdate: model.ClientSideLB,
		},
	}
	checkRegistryOrder := func(t *testing.T, ctrl *Controller, want []cluster.ID) {
		t.Helper()
		registries := ctrl.GetRegistries()
		if len(registries) != len(want)+1 || registries[len(want)].Provider() != provider.External {
			t.Fatalf("expected %d Kubernetes registries followed by the external registry, got %v", len(want), registries)
		}
		for i, id := range want {
			r := registries[i]
			if r.Provider() != provider.Kubernetes || r.Cluster() != id {
				t.Errorf("registry %d = %s/%s, want %s/%s", i, r.Provider(), r.Cluster(), provider.Kubernetes, id)
			}
		}
	}
	checkResolution := func(t *testing.T, ctrl *Controller, want model.Resolution) {
		t.Helper()
		svc := ctrl.GetService(hostname)
		if svc == nil {
			t.Fatalf("GetService: expected service %s", hostname)
		}
		if got := svc.Resolution; got != want {
			t.Errorf("GetService: expected resolution %v, got %v", want, got)
		}
		services := ctrl.Services()
		if len(services) != 1 {
			t.Fatalf("expected 1 service, got %d", len(services))
		}
		if got := services[0].Resolution; got != want {
			t.Errorf("Services: expected resolution %v, got %v", want, got)
		}
	}
	for _, tt := range cases {
		for _, added := range [][]serviceregistry.Simple{{clusterA, clusterB}, {clusterB, clusterA}} {
			t.Run(fmt.Sprintf("%s/added %s then %s", tt.name, added[0].ClusterID, added[1].ClusterID), func(t *testing.T) {
				ctrl := NewController(Options{ConfigClusterID: tt.configCluster})
				ctrl.AddRegistry(external)
				for _, r := range tt.initialRegistries {
					ctrl.AddRegistry(r)
				}
				for _, r := range added {
					ctrl.AddRegistry(r)
				}

				checkRegistryOrder(t, ctrl, tt.wantOrder)
				checkResolution(t, ctrl, tt.wantResolution)
				if tt.update != nil {
					t.Run("after update", func(t *testing.T) {
						tt.update(ctrl)
						checkRegistryOrder(t, ctrl, tt.wantOrderAfterUpdate)
						checkResolution(t, ctrl, tt.wantResolutionAfterUpdate)
					})
				}
			})
		}
	}
}

func TestGetDeleteRegistry(t *testing.T) {
	registries := []serviceregistry.Simple{
		{
			ProviderID:          "registry1",
			ClusterID:           "cluster1",
			DiscoveryController: memory.NewServiceDiscovery(),
		},
		{
			ProviderID:          "registry2",
			ClusterID:           "cluster2",
			DiscoveryController: memory.NewServiceDiscovery(),
		},
		{
			ProviderID:          "registry3",
			ClusterID:           "cluster3",
			DiscoveryController: memory.NewServiceDiscovery(),
		},
	}
	wrapRegistry := func(r serviceregistry.Instance) serviceregistry.Instance {
		return &registryEntry{Instance: r}
	}

	ctrl := NewController(Options{})
	for _, r := range registries {
		ctrl.AddRegistry(r)
	}

	// Test Get
	result := ctrl.GetRegistries()
	if l := len(result); l != 3 {
		t.Fatalf("Expected length of the registries slice should be 3, got %d", l)
	}

	// Test Delete cluster2
	ctrl.DeleteRegistry(registries[1].ClusterID, registries[1].ProviderID)
	result = ctrl.GetRegistries()
	if l := len(result); l != 2 {
		t.Fatalf("Expected length of the registries slice should be 2, got %d", l)
	}
	// check left registries are orders as before
	if !reflect.DeepEqual(result[0], wrapRegistry(registries[0])) || !reflect.DeepEqual(result[1], wrapRegistry(registries[2])) {
		t.Fatal("Expected registries order has been changed")
	}
}

func TestSkipSearchingRegistryForProxy(t *testing.T) {
	cluster1 := serviceregistry.Simple{
		ClusterID:           "cluster-1",
		ProviderID:          provider.Kubernetes,
		DiscoveryController: memory.NewServiceDiscovery(),
	}
	cluster2 := serviceregistry.Simple{
		ClusterID:           "cluster-2",
		ProviderID:          provider.Kubernetes,
		DiscoveryController: memory.NewServiceDiscovery(),
	}
	// external registries may eventually be associated with a cluster
	external := serviceregistry.Simple{
		ClusterID:           "cluster-1",
		ProviderID:          provider.External,
		DiscoveryController: memory.NewServiceDiscovery(),
	}

	cases := []struct {
		nodeClusterID cluster.ID
		registry      serviceregistry.Instance
		want          bool
	}{
		// matching kube registry
		{"cluster-1", cluster1, false},
		// unmatching kube registry
		{"cluster-1", cluster2, true},
		// always search external
		{"cluster-1", external, false},
		{"cluster-2", external, false},
		{"", external, false},
		// always search for empty node cluster id
		{"", cluster1, false},
		{"", cluster2, false},
		{"", external, false},
	}

	for i, c := range cases {
		got := skipSearchingRegistryForProxy(c.nodeClusterID, c.registry)
		if got != c.want {
			t.Errorf("%s: got %v want %v",
				fmt.Sprintf("[%v] registry=%v node=%v", i, c.registry, c.nodeClusterID),
				got, c.want)
		}
	}
}

func runnableRegistry(name string) *RunnableRegistry {
	return &RunnableRegistry{
		Instance: serviceregistry.Simple{
			ClusterID: cluster.ID(name), ProviderID: "test",
			DiscoveryController: memory.NewServiceDiscovery(),
		},
		running: atomic.NewBool(false),
	}
}

type RunnableRegistry struct {
	serviceregistry.Instance
	running *atomic.Bool
}

func (rr *RunnableRegistry) Run(stop <-chan struct{}) {
	if rr.running.Load() {
		panic("--- registry has been run twice ---")
	}
	rr.running.Store(true)
	<-stop
}

func expectRunningOrFail(t *testing.T, ctrl *Controller, want bool) {
	// running gets flipped in a goroutine, retry to avoid race
	retry.UntilSuccessOrFail(t, func() error {
		for _, registry := range ctrl.registries {
			if running := registry.Instance.(*RunnableRegistry).running.Load(); running != want {
				return fmt.Errorf("%s running is %v but wanted %v", registry.Cluster(), running, want)
			}
		}
		return nil
	}, retry.Timeout(50*time.Millisecond), retry.Delay(0))
}

func TestDeferredRun(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)
	ctrl := NewController(Options{})

	t.Run("AddRegistry before aggregate Run does not run", func(t *testing.T) {
		ctrl.AddRegistry(runnableRegistry("earlyAdd"))
		ctrl.AddRegistryAndRun(runnableRegistry("earlyAddAndRun"), stop)
		expectRunningOrFail(t, ctrl, false)
	})
	t.Run("aggregate Run starts all registries", func(t *testing.T) {
		go ctrl.Run(stop)
		expectRunningOrFail(t, ctrl, true)
		ctrl.DeleteRegistry("earlyAdd", "test")
		ctrl.DeleteRegistry("earlyAddAndRun", "test")
	})
	t.Run("AddRegistry after aggregate Run does not start registry", func(t *testing.T) {
		ctrl.AddRegistry(runnableRegistry("missed"))
		expectRunningOrFail(t, ctrl, false)
		ctrl.DeleteRegistry("missed", "test")
		expectRunningOrFail(t, ctrl, true)
	})
	t.Run("AddRegistryAndRun after aggregate Run starts registry", func(t *testing.T) {
		ctrl.AddRegistryAndRun(runnableRegistry("late"), stop)
		expectRunningOrFail(t, ctrl, true)
	})
}

func TestReplaceRegistry(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)
	ctrl := NewController(Options{})

	// Add initial registry
	oldRegistry := runnableRegistry("cluster1")
	ctrl.AddRegistryAndRun(oldRegistry, stop)

	// Start the controller
	go ctrl.Run(stop)
	expectRunningOrFail(t, ctrl, true)

	// Verify initial state
	registries := ctrl.GetRegistries()
	if len(registries) != 1 {
		t.Fatalf("Expected 1 registry, got %d", len(registries))
	}
	if registries[0].Cluster() != "cluster1" {
		t.Fatalf("Expected cluster1, got %s", registries[0].Cluster())
	}

	// Caller starts the new registry before swapping it in; UpdateRegistry only swaps.
	// Wait for it to actually be running so the swap models the real ordering.
	newRegistry := runnableRegistry("cluster1")
	go newRegistry.Run(stop)
	retry.UntilSuccessOrFail(t, func() error {
		if !newRegistry.running.Load() {
			return fmt.Errorf("new registry should be running before swap")
		}
		return nil
	}, retry.Timeout(time.Second))
	ctrl.UpdateRegistry(newRegistry, stop)

	// Verify replacement - should still have 1 registry with same cluster ID
	registries = ctrl.GetRegistries()
	if len(registries) != 1 {
		t.Fatalf("Expected 1 registry after replacement, got %d", len(registries))
	}
	if registries[0].Cluster() != "cluster1" {
		t.Fatalf("Expected cluster1 after replacement, got %s", registries[0].Cluster())
	}

	// Verify the new registry is running
	retry.UntilSuccessOrFail(t, func() error {
		if !newRegistry.running.Load() {
			return fmt.Errorf("new registry should be running")
		}
		return nil
	}, retry.Timeout(50*time.Millisecond))

	// Verify the old registry is NOT the one running anymore (new one replaced it)
	// The old registry should not be running because ReplaceRegistry replaces in-place
	// Note: oldRegistry.running is still true because it was started before replacement,
	// but the controller now holds newRegistry, not oldRegistry
	if !newRegistry.running.Load() {
		t.Fatal("Expected the new registry to be running")
	}
}

func TestReplaceRegistryAddsIfNotExists(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)
	ctrl := NewController(Options{})

	// Wait until the controller is running before swapping, so its startup loop
	// doesn't also start the registry we start ourselves (double-run).
	go ctrl.Run(stop)
	retry.UntilSuccessOrFail(t, func() error {
		ctrl.storeLock.RLock()
		defer ctrl.storeLock.RUnlock()
		if !ctrl.running {
			return fmt.Errorf("controller not running yet")
		}
		return nil
	}, retry.Timeout(time.Second))

	// Wait for it to actually be running so the swap models the real ordering.
	newRegistry := runnableRegistry("newCluster")
	go newRegistry.Run(stop)
	retry.UntilSuccessOrFail(t, func() error {
		if !newRegistry.running.Load() {
			return fmt.Errorf("new registry should be running before swap")
		}
		return nil
	}, retry.Timeout(time.Second))
	ctrl.UpdateRegistry(newRegistry, stop)

	// Verify it was added
	registries := ctrl.GetRegistries()
	if len(registries) != 1 {
		t.Fatalf("Expected 1 registry, got %d", len(registries))
	}
	if registries[0].Cluster() != "newCluster" {
		t.Fatalf("Expected newCluster, got %s", registries[0].Cluster())
	}

	// Verify the new registry is running
	retry.UntilSuccessOrFail(t, func() error {
		if !newRegistry.running.Load() {
			return fmt.Errorf("new registry should be running")
		}
		return nil
	}, retry.Timeout(50*time.Millisecond))
}

// Regression test for https://github.com/istio/istio/issues/60920: after UpdateRegistry
// swaps a registry in, its gateway and service events must still reach the aggregate's handlers.
func TestReplaceRegistryReloadsGateways(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)
	ctrl := NewController(Options{})

	reloads := atomic.NewInt32(0)
	ctrl.AppendNetworkGatewayHandler(func() { reloads.Inc() })
	svcEvents := atomic.NewInt32(0)
	ctrl.AppendServiceHandler(func(_, _ *model.Service, _ model.Event) { svcEvents.Inc() })

	oldSD := memory.NewServiceDiscovery()
	oldRegistry := &RunnableRegistry{
		Instance: serviceregistry.Simple{ClusterID: "cluster1", ProviderID: "test", DiscoveryController: oldSD},
		running:  atomic.NewBool(false),
	}
	oldSD.AddGateways(model.NetworkGateway{Network: "network1", Cluster: "cluster1", Addr: "1.1.1.1", Port: 15443})
	ctrl.AddRegistryAndRun(oldRegistry, stop)
	go ctrl.Run(stop)
	expectRunningOrFail(t, ctrl, true)

	if got := ctrl.NetworkGateways(); len(got) != 1 {
		t.Fatalf("expected 1 gateway before swap, got %d", len(got))
	}

	// Caller starts and syncs the new registry before UpdateRegistry swaps it in.
	newSD := memory.NewServiceDiscovery()
	newSD.AddGateways(model.NetworkGateway{Network: "network1", Cluster: "cluster1", Addr: "1.1.1.1", Port: 15443})
	newRegistry := &RunnableRegistry{
		Instance: serviceregistry.Simple{ClusterID: "cluster1", ProviderID: "test", DiscoveryController: newSD},
		running:  atomic.NewBool(false),
	}
	go newRegistry.Run(stop)
	retry.UntilSuccessOrFail(t, func() error {
		if !newRegistry.running.Load() {
			return fmt.Errorf("new registry should be running before swap")
		}
		return nil
	}, retry.Timeout(time.Second))
	ctrl.UpdateRegistry(newRegistry, stop)

	if reloads.Load() == 0 {
		t.Fatal("expected UpdateRegistry to notify gateway handlers")
	}
	before := reloads.Load()
	newSD.AddGateways(model.NetworkGateway{Network: "network1", Cluster: "cluster1", Addr: "2.2.2.2", Port: 15443})
	retry.UntilSuccessOrFail(t, func() error {
		if reloads.Load() <= before {
			return fmt.Errorf("gateway change on swapped-in registry did not reach handler")
		}
		return nil
	}, retry.Timeout(time.Second))

	if got := ctrl.NetworkGateways(); len(got) != 2 {
		t.Fatalf("expected 2 gateways after change on swapped-in registry, got %d", len(got))
	}

	newSD.AddService(&model.Service{Hostname: "svc.example.com"})
	retry.UntilSuccessOrFail(t, func() error {
		if svcEvents.Load() == 0 {
			return fmt.Errorf("service change on swapped-in registry did not reach handler")
		}
		return nil
	}, retry.Timeout(time.Second))
}

// TestReplaceRegistrySyncsNewServices verifies that services added to the new registry
// after UpdateRegistry swaps it in are visible via the aggregate controller's Services()/
// GetService() - i.e. the swapped-in registry is actually queried, not just notified.
func TestReplaceRegistrySyncsNewServices(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)
	ctrl := NewController(Options{})

	oldSD := memory.NewServiceDiscovery()
	oldSD.AddService(&model.Service{Hostname: "old.example.com", Attributes: model.ServiceAttributes{}})
	oldRegistry := &RunnableRegistry{
		Instance: serviceregistry.Simple{ClusterID: "cluster1", ProviderID: "test", DiscoveryController: oldSD},
		running:  atomic.NewBool(false),
	}
	ctrl.AddRegistryAndRun(oldRegistry, stop)
	go ctrl.Run(stop)
	expectRunningOrFail(t, ctrl, true)

	if svc := ctrl.GetService("old.example.com"); svc == nil {
		t.Fatal("expected old service to be visible before swap")
	}

	// Caller starts and syncs the new registry - with its own, different set of services -
	// before UpdateRegistry swaps it in.
	newSD := memory.NewServiceDiscovery()
	newSD.AddService(&model.Service{Hostname: "new.example.com", Attributes: model.ServiceAttributes{}})
	newRegistry := &RunnableRegistry{
		Instance: serviceregistry.Simple{ClusterID: "cluster1", ProviderID: "test", DiscoveryController: newSD},
		running:  atomic.NewBool(false),
	}
	go newRegistry.Run(stop)
	retry.UntilSuccessOrFail(t, func() error {
		if !newRegistry.running.Load() {
			return fmt.Errorf("new registry should be running before swap")
		}
		return nil
	}, retry.Timeout(time.Second))
	ctrl.UpdateRegistry(newRegistry, stop)

	// The swapped-in registry's pre-existing service must be visible immediately.
	if svc := ctrl.GetService("new.example.com"); svc == nil {
		t.Fatal("expected new service to be visible immediately after swap")
	}
	if svc := ctrl.GetService("old.example.com"); svc != nil {
		t.Fatal("expected old registry's service to no longer be visible after swap")
	}

	// A service added to the new registry after the swap must also be synced - this only
	// works if appendHandlers actually wired the swapped-in registry's handlers.
	newSD.AddService(&model.Service{Hostname: "post-swap.example.com", Attributes: model.ServiceAttributes{}})
	retry.UntilSuccessOrFail(t, func() error {
		if svc := ctrl.GetService("post-swap.example.com"); svc == nil {
			return fmt.Errorf("expected service added after swap to be synced")
		}
		return nil
	}, retry.Timeout(time.Second))

	names := map[host.Name]bool{}
	for _, svc := range ctrl.Services() {
		names[svc.Hostname] = true
	}
	if !names["new.example.com"] || !names["post-swap.example.com"] {
		t.Fatalf("expected Services() to include new and post-swap services, got %v", names)
	}
	if names["old.example.com"] {
		t.Fatalf("expected Services() to no longer include old registry's service, got %v", names)
	}
}

func TestMergeServiceWithSameTrustDomain(t *testing.T) {
	svc1 := mock.MakeService(mock.ServiceArgs{
		Hostname:        "test.default.svc.cluster.local",
		Address:         "10.1.0.1",
		ServiceAccounts: []string{"spiffe://cluster.local/ns/default/sa/test-sa"},
		ClusterID:       "cluster-1",
	})
	svc2 := mock.MakeService(mock.ServiceArgs{
		Hostname:        "test.default.svc.cluster.local",
		Address:         "10.2.0.1",
		ServiceAccounts: []string{"spiffe://cluster.local/ns/default/sa/test-sa"},
		ClusterID:       "cluster-2",
	})

	discovery1 := memory.NewServiceDiscovery(svc1)
	discovery2 := memory.NewServiceDiscovery(svc2)

	registry1 := serviceregistry.Simple{
		ProviderID:          provider.Kubernetes,
		ClusterID:           "cluster-1",
		DiscoveryController: discovery1,
	}

	registry2 := serviceregistry.Simple{
		ProviderID:          provider.Kubernetes,
		ClusterID:           "cluster-2",
		DiscoveryController: discovery2,
	}

	ctrl := NewController(Options{
		MeshHolder: &mockMeshConfigHolder{},
	})
	ctrl.AddRegistry(registry1)
	ctrl.AddRegistry(registry2)

	mergedSvc := ctrl.GetService(svc1.Hostname)
	if mergedSvc == nil {
		t.Fatal("Failed to get merged service")
	}

	expectedClusterVIPs := map[cluster.ID][]string{
		"cluster-1": {"10.1.0.1"},
		"cluster-2": {"10.2.0.1"},
	}
	if !apiequality.Semantic.DeepEqual(mergedSvc.ClusterVIPs.Addresses, expectedClusterVIPs) {
		t.Errorf("ClusterVIPs mismatch.\nGot: %v\nWant: %v",
			mergedSvc.ClusterVIPs.Addresses, expectedClusterVIPs)
	}

	expectedServiceAccounts := []string{"spiffe://cluster.local/ns/default/sa/test-sa"}
	if !apiequality.Semantic.DeepEqual(mergedSvc.ServiceAccounts, expectedServiceAccounts) {
		t.Errorf("ServiceAccounts mismatch.\nGot: %v\nWant: %v",
			mergedSvc.ServiceAccounts, expectedServiceAccounts)
	}
}

func TestMergeServiceWithDistinctTrustDomains(t *testing.T) {
	svc1 := mock.MakeService(mock.ServiceArgs{
		Hostname:        "test.default.svc.cluster.local",
		Address:         "10.1.0.1",
		ServiceAccounts: []string{"spiffe://mesh.east/ns/default/sa/test-sa"},
		ClusterID:       "cluster-east",
	})
	svc2 := mock.MakeService(mock.ServiceArgs{
		Hostname:        "test.default.svc.cluster.local",
		Address:         "10.2.0.1",
		ServiceAccounts: []string{"spiffe://mesh.west/ns/default/sa/test-sa"},
		ClusterID:       "cluster-west",
	})

	discovery1 := memory.NewServiceDiscovery(svc1)
	discovery2 := memory.NewServiceDiscovery(svc2)

	registry1 := serviceregistry.Simple{
		ProviderID:          provider.Kubernetes,
		ClusterID:           "cluster-east",
		DiscoveryController: discovery1,
	}

	registry2 := serviceregistry.Simple{
		ProviderID:          provider.Kubernetes,
		ClusterID:           "cluster-west",
		DiscoveryController: discovery2,
	}

	ctrl := NewController(Options{
		MeshHolder: &mockMeshConfigHolder{},
	})
	ctrl.AddRegistry(registry1)
	ctrl.AddRegistry(registry2)

	mergedSvc := ctrl.GetService(svc1.Hostname)
	if mergedSvc == nil {
		t.Fatal("Failed to get merged service")
	}

	expectedClusterVIPs := map[cluster.ID][]string{
		"cluster-east": {"10.1.0.1"},
		"cluster-west": {"10.2.0.1"},
	}
	if !apiequality.Semantic.DeepEqual(mergedSvc.ClusterVIPs.Addresses, expectedClusterVIPs) {
		t.Errorf("ClusterVIPs mismatch.\nGot: %v\nWant: %v",
			mergedSvc.ClusterVIPs.Addresses, expectedClusterVIPs)
	}

	expectedServiceAccounts := []string{
		"spiffe://mesh.east/ns/default/sa/test-sa",
		"spiffe://mesh.west/ns/default/sa/test-sa",
	}
	if !apiequality.Semantic.DeepEqual(mergedSvc.ServiceAccounts, expectedServiceAccounts) {
		t.Errorf("ServiceAccounts mismatch.\nGot: %v\nWant: %v",
			mergedSvc.ServiceAccounts, expectedServiceAccounts)
	}
}
