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

package serviceentry

import (
	"cmp"
	"fmt"
	"net"
	"sort"
	"strings"
	"testing"
	"time"

	apiequality "k8s.io/apimachinery/pkg/api/equality"

	"istio.io/api/label"
	metav1alpha1 "istio.io/api/meta/v1alpha1"
	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/config/memory"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/model/status"
	"istio.io/istio/pilot/pkg/serviceregistry/util/xdsfake"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/mesh"
	"istio.io/istio/pkg/config/mesh/meshwatcher"
	"istio.io/istio/pkg/config/schema/collections"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/kube/multicluster"
	"istio.io/istio/pkg/maps"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/spiffe"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
)

func createConfigs(configs []*config.Config, store model.ConfigStore, t testing.TB) {
	t.Helper()
	for _, cfg := range configs {
		_, err := store.Create(*cfg)
		if err != nil && strings.Contains(err.Error(), "item already exists") {
			_, err := store.Update(*cfg)
			if err != nil {
				t.Fatalf("error occurred updating ServiceEntry config: %v", err)
			}
		} else if err != nil {
			t.Fatalf("error occurred creating ServiceEntry config: %v", err)
		}
	}
}

// Test-created workloads have no owning registry, so assign the same UID as a registry.
func testWorkloadUID(wi *model.WorkloadInstance) *model.WorkloadInstance {
	// Do not mutate objects already in a KRT collection.
	out := *wi
	out.UID = model.WorkloadInstanceUID(wi.Kind, wi.Endpoint.Locality.ClusterID, wi.Namespace, wi.Name)
	return &out
}

func callInstanceHandlers(instances []*model.WorkloadInstance, sd *Controller, ev model.Event, t testing.TB) {
	t.Helper()
	for _, instance := range instances {
		sd.WorkloadInstanceHandler(testWorkloadUID(instance), ev)
	}
}

func deleteConfigs(configs []*config.Config, store model.ConfigStore, t testing.TB) {
	t.Helper()
	for _, cfg := range configs {
		err := store.Delete(cfg.GroupVersionKind, cfg.Name, cfg.Namespace, nil)
		if err != nil {
			t.Errorf("error occurred crearting ServiceEntry config: %v", err)
		}
	}
}

type Event = xdsfake.Event

// nolint: unparam
func makeWorkloadEntryInstanceWithServiceAccount(cfg *config.Config, workloadName string, addresses []string, port int,
	svcPort *networking.ServicePort, svcLabels map[string]string, serviceAccount string,
) *WorkloadServiceInstance {
	i := makeInstanceWithServiceAccount(cfg, workloadName, addresses, port, svcPort, svcLabels, serviceAccount)
	i.Endpoint.HealthStatus = model.Healthy
	i.Endpoint.SendUnhealthyEndpoints = features.DefaultSendUnhealthyEndpoints.Load() || features.GlobalSendUnhealthyEndpoints.Load()
	return i
}

func initServiceDiscovery(t test.Failer) (model.ConfigStore, *Controller, *xdsfake.Updater) {
	return initServiceDiscoveryWithOpts(t, false)
}

// initServiceDiscoveryWithoutEvents initializes a test setup with no events. This avoids excessive attempts to push
// EDS updates to a full queue
func initServiceDiscoveryWithoutEvents(t test.Failer) (model.ConfigStore, *Controller) {
	configController := memory.NewController(collections.Pilot, false)

	stop := test.NewStop(t)
	go configController.Run(stop)
	fx := xdsfake.NewFakeXDS()
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-fx.Events: // drain
			}
		}
	}()

	meshcfg := meshwatcher.NewTestWatcher(mesh.DefaultMeshConfig())
	client := kube.NewFakeClient()
	multiclusterController := multicluster.NewController(multicluster.ControllerOptions{
		Client:          client,
		ClusterID:       client.ClusterID(),
		SystemNamespace: meshcfg.Mesh().RootNamespace,
		MeshConfig:      meshcfg,
		Debugger:        krt.GlobalDebugHandler,
	})
	assert.NoError(t, multiclusterController.Run(stop))
	client.RunAndWait(stop)

	serviceController := NewController(configController, fx, multiclusterController, meshcfg)
	go serviceController.Run(stop)
	return configController, serviceController
}

func initServiceDiscoveryWithOpts(t test.Failer, workloadOnly bool, opts ...Option) (model.ConfigStore, *Controller, *xdsfake.Updater) {
	configController := memory.NewController(collections.Pilot, false)

	stop := test.NewStop(t)
	go configController.Run(stop)

	endpoints := model.NewEndpointIndex(model.DisabledCache{})
	delegate := model.NewEndpointIndexUpdater(endpoints)
	xdsUpdater := xdsfake.NewWithDelegate(delegate)

	meshcfg := meshwatcher.NewTestWatcher(mesh.DefaultMeshConfig())
	client := kube.NewFakeClient()
	multiclusterController := multicluster.NewController(multicluster.ControllerOptions{
		Client:          client,
		ClusterID:       client.ClusterID(),
		SystemNamespace: meshcfg.Mesh().RootNamespace,
		MeshConfig:      meshcfg,
		Debugger:        krt.GlobalDebugHandler,
	})

	istioStore := configController
	var controller *Controller
	if !workloadOnly {
		controller = NewController(configController, xdsUpdater, multiclusterController, meshcfg, opts...)
	} else {
		controller = NewWorkloadEntryController(configController, xdsUpdater, multiclusterController, meshcfg, opts...)
	}
	assert.NoError(t, multiclusterController.Run(stop))
	client.RunAndWait(stop)
	go controller.Run(stop)
	return istioStore, controller, xdsUpdater
}

func TestWorkloadEntryHealthEvents(t *testing.T) {
	for _, workloadOnly := range []bool{false, true} {
		for _, flags := range []struct{ auto, global bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
			t.Run(fmt.Sprintf("workloadOnly=%v/auto=%v/global=%v", workloadOnly, flags.auto, flags.global), func(t *testing.T) {
				test.SetForTest(t, &features.WorkloadEntryHealthChecks, true)
				test.SetAtomicBoolForTest(t, features.DefaultSendUnhealthyEndpoints, flags.auto)
				test.SetAtomicBoolForTest(t, features.GlobalSendUnhealthyEndpoints, flags.global)
				store, sd, _ := initServiceDiscoveryWithOpts(t, workloadOnly)
				type workloadEvent struct {
					Event         model.Event
					Health        model.HealthStatus
					SendUnhealthy bool
				}
				events := assert.NewTracker[workloadEvent](t)
				sd.AppendWorkloadHandler(func(wi *model.WorkloadInstance, event model.Event) {
					events.Record(workloadEvent{event, wi.Endpoint.HealthStatus, wi.Endpoint.SendUnhealthyEndpoints})
				})
				cfg := config.Config{
					Meta: config.Meta{
						GroupVersionKind: gvk.WorkloadEntry,
						Name:             "workload",
						Namespace:        "default",
						Annotations:      map[string]string{status.WorkloadEntryHealthCheckAnnotation: "true"},
					},
					Spec: &networking.WorkloadEntry{Address: "2.2.2.2", Labels: map[string]string{"app": "wle"}},
				}
				sendUnhealthy := flags.auto || flags.global
				// A health checked entry without status starts unhealthy.
				createConfigs([]*config.Config{&cfg}, store, t)
				if sendUnhealthy {
					events.WaitOrdered(workloadEvent{model.EventAdd, model.UnHealthy, true})
				}
				cfg = status.UpdateIstioConfigCondition(cfg, &metav1alpha1.IstioCondition{Type: status.ConditionHealthy, Status: status.StatusTrue})
				createConfigs([]*config.Config{&cfg}, store, t)
				event := model.EventAdd
				if sendUnhealthy {
					event = model.EventUpdate
				}
				events.WaitOrdered(workloadEvent{event, model.Healthy, sendUnhealthy})
				cfg = status.UpdateIstioConfigCondition(cfg, &metav1alpha1.IstioCondition{Type: status.ConditionHealthy, Status: status.StatusFalse})
				createConfigs([]*config.Config{&cfg}, store, t)
				if sendUnhealthy {
					events.WaitOrdered(workloadEvent{model.EventUpdate, model.UnHealthy, true})
				} else {
					events.WaitOrdered(workloadEvent{model.EventDelete, model.Healthy, false})
				}
				// With health checks disabled, the same unhealthy status is ignored.
				test.SetForTest(t, &features.WorkloadEntryHealthChecks, false)
				cfg.Spec.(*networking.WorkloadEntry).Address = "3.3.3.3"
				createConfigs([]*config.Config{&cfg}, store, t)
				events.WaitOrdered(workloadEvent{event, model.Healthy, sendUnhealthy})
				deleteConfigs([]*config.Config{&cfg}, store, t)
				events.WaitOrdered(workloadEvent{model.EventDelete, model.Healthy, sendUnhealthy})
			})
		}
	}
}

func TestServiceEndpointDeletionHandlers(t *testing.T) {
	const namespace, hostname = "namespace", "example.com"
	obj := &InstancesByNamespaceHost{Key: namespace + "/" + hostname}
	for _, publishEmpty := range []bool{false, true} {
		t.Run(fmt.Sprintf("endpoint handler deletion/publishEmpty=%v", publishEmpty), func(t *testing.T) {
			fx := xdsfake.NewFakeXDS()
			// No output collections are set: publication and deletion must rely only on the event.
			sd := &Controller{XdsUpdater: fx}
			if publishEmpty {
				old := &InstancesByNamespaceHost{Key: obj.Key, Endpoints: []*model.IstioEndpoint{{Addresses: []string{"1.2.3.4"}}}}
				sd.pushServiceEndpointUpdates([]krt.Event[*InstancesByNamespaceHost]{{
					Event: controllers.EventUpdate, Old: &old, New: &obj,
				}})
				assert.Equal(t, assert.ChannelHasItem(t, fx.Events), Event{Type: "eds", ID: hostname, Namespace: namespace})
			}
			sd.pushServiceEndpointUpdates([]krt.Event[*InstancesByNamespaceHost]{{
				Event: controllers.EventDelete,
				Old:   &obj,
			}})
			assert.Equal(t, assert.ChannelHasItem(t, fx.Events), Event{Type: "service", ID: hostname, Namespace: namespace})
			fx.AssertEmpty(t, 0)
		})
	}
	t.Run("service handler pushes deleted index buckets", func(t *testing.T) {
		fx := xdsfake.NewFakeXDS()
		sd := &Controller{XdsUpdater: fx}
		bucket := krt.IndexObject[string, *model.Service]{Key: namespace + "/" + hostname}
		sd.pushServiceUpdates([]krt.Event[krt.IndexObject[string, *model.Service]]{{
			Event: controllers.EventDelete,
			Old:   &bucket,
		}})
		assert.Equal(t, assert.ChannelHasItem(t, fx.Events), Event{Type: "xds", ID: hostname, Reason: model.NewReasonStats(model.ServiceUpdate)})
		fx.AssertEmpty(t, 0)
	})
}

func TestServiceEndpointUpdatesSeparatePushReasons(t *testing.T) {
	const namespace = "namespace"
	fx := xdsfake.NewFakeXDS()
	services := krt.NewStaticCollection[*model.Service](nil, []*model.Service{{
		Hostname: "dns.example.com", Attributes: model.ServiceAttributes{Namespace: namespace},
	}})
	sd := &Controller{XdsUpdater: fx, outputs: Outputs{
		ServicesByNamespaceHost: krt.NewIndex(services, "namespaceHost", func(svc *model.Service) []string {
			return []string{svc.Attributes.Namespace + "/" + string(svc.Hostname)}
		}).AsCollection(),
	}}
	deleted := &InstancesByNamespaceHost{Key: namespace + "/deleted.example.com"}
	oldDNS := &InstancesByNamespaceHost{Key: namespace + "/dns.example.com", HasDNSServiceEndpoint: true}
	dns := &InstancesByNamespaceHost{
		Key:                   oldDNS.Key,
		Endpoints:             []*model.IstioEndpoint{{Addresses: []string{"1.2.3.4"}}},
		HasDNSServiceEndpoint: true,
	}
	sd.pushServiceEndpointUpdates([]krt.Event[*InstancesByNamespaceHost]{
		{Event: controllers.EventDelete, Old: &deleted},
		{Event: controllers.EventUpdate, Old: &oldDNS, New: &dns},
	})
	// The deletion only cleans up endpoint shards: its config push comes from pushServiceUpdates.
	assert.Equal(t, assert.ChannelHasItem(t, fx.Events), Event{Type: "service", ID: "deleted.example.com", Namespace: namespace})
	assert.Equal(t, assert.ChannelHasItem(t, fx.Events), Event{Type: "eds", ID: "dns.example.com", Namespace: namespace, Endpoints: dns.Endpoints})
	assert.Equal(t, assert.ChannelHasItem(t, fx.Events), Event{
		Type: "xds", ID: "dns.example.com", Reason: model.NewReasonStats(model.EndpointUpdate),
	})
	fx.AssertEmpty(t, 0)
}

func TestServiceEndpointUpdatesIndependentOfServiceExistence(t *testing.T) {
	const namespace, hostname = "namespace", "example.com"
	for _, exists := range []bool{false, true} {
		for _, event := range []controllers.EventType{controllers.EventAdd, controllers.EventUpdate} {
			t.Run(fmt.Sprintf("exists=%v/event=%v", exists, event), func(t *testing.T) {
				fx := xdsfake.NewFakeXDS()
				obj := &InstancesByNamespaceHost{
					Key:                   namespace + "/" + hostname,
					Endpoints:             []*model.IstioEndpoint{{Addresses: []string{"1.2.3.4"}}},
					HasDNSServiceEndpoint: true,
				}
				// Endpoint events must be published even if the service index has already
				// removed the service; a delete/recreate may coalesce without another endpoint event.
				serviceNamespace := "other"
				if exists {
					serviceNamespace = namespace
				}
				services := krt.NewStaticCollection[*model.Service](nil, []*model.Service{{
					Hostname: host.Name(hostname), Attributes: model.ServiceAttributes{Namespace: serviceNamespace},
				}})
				sd := &Controller{XdsUpdater: fx, outputs: Outputs{
					ServicesByNamespaceHost: krt.NewIndex(services, "namespaceHost", func(svc *model.Service) []string {
						return []string{svc.Attributes.Namespace + "/" + string(svc.Hostname)}
					}).AsCollection(),
				}}
				ev := krt.Event[*InstancesByNamespaceHost]{Event: event, New: &obj}
				if event == controllers.EventUpdate {
					ev.Old = &obj
				}
				sd.pushServiceEndpointUpdates([]krt.Event[*InstancesByNamespaceHost]{ev})
				expectEvents(t, fx,
					Event{Type: "eds", ID: hostname, Namespace: namespace, EndpointCount: 1},
					Event{Type: "xds", ID: hostname})
				fx.AssertEmpty(t, 0)
			})
		}
	}
}

func TestServiceEndpointLifetimeWithoutEndpoints(t *testing.T) {
	store, sd, fx := initServiceDiscovery(t)
	se := httpStatic.DeepCopy()
	se.Spec.(*networking.ServiceEntry).Endpoints = nil
	overlay := se.DeepCopy()
	overlay.Name += "-overlay"
	// Removing se must push the loss of its first port even though overlay keeps the host alive.
	overlay.Spec.(*networking.ServiceEntry).Ports = overlay.Spec.(*networking.ServiceEntry).Ports[1:]
	hostname := se.Spec.(*networking.ServiceEntry).Hosts[0]
	key := se.Namespace + "/" + hostname
	deleted := assert.NewTracker[string](t)
	sd.outputs.ServiceInstancesByNamespaceHost.RegisterBatch(func(events []krt.Event[*InstancesByNamespaceHost]) {
		for _, e := range events {
			if e.Event == controllers.EventDelete {
				deleted.Record(e.Latest().ResourceName())
			}
		}
	}, false)

	createConfigs([]*config.Config{&se}, store, t)
	expectEvents(t, fx, Event{Type: "service", ID: hostname}, Event{Type: "xds", ID: hostname})
	assert.EventuallyEqual(t, func() *InstancesByNamespaceHost {
		return ptr.OrEmpty(sd.outputs.ServiceInstancesByNamespaceHost.GetKey(key))
	}, &InstancesByNamespaceHost{Key: key})

	createConfigs([]*config.Config{&overlay}, store, t)
	expectEvents(t, fx, Event{Type: "service", ID: hostname}, Event{Type: "xds", ID: hostname})
	deleteConfigs([]*config.Config{&se}, store, t)
	expectEvents(t, fx, Event{Type: "service", ID: hostname}, Event{Type: "xds", ID: hostname})
	assert.EventuallyEqual(t, func() int {
		return len(ptr.OrEmpty(sd.outputs.ServicesByNamespaceHost.GetKey(key)).Objects)
	}, 1)
	assert.Equal(t, sd.outputs.ServiceInstancesByNamespaceHost.GetKey(key) != nil, true)
	deleted.Empty()

	deleteConfigs([]*config.Config{&overlay}, store, t)
	expectEvents(t, fx, Event{Type: "service", ID: hostname}, Event{Type: "xds", ID: hostname})
	deleted.WaitOrdered(key)
	assert.Equal(t, sd.outputs.ServiceInstancesByNamespaceHost.GetKey(key), nil)
}

func TestServiceDiscoveryServices(t *testing.T) {
	store, sd, fx := initServiceDiscovery(t)
	expectedServices := []*model.Service{
		makeService(
			"*.istio.io", "httpDNSRR", "httpDNSRR",
			[]string{constants.UnspecifiedIP}, "", "", map[string]int{"http-port": 80, "http-alt-port": 8080}, true, model.DNSRoundRobinLB,
		),
		makeService("*.google.com", "httpDNS", "httpDNS",
			[]string{constants.UnspecifiedIP}, "", "", map[string]int{"http-port": 80, "http-alt-port": 8080}, true, model.DNSLB),
		makeService("tcpstatic.com", "tcpStatic", "tcpStatic",
			[]string{"172.217.0.1"}, "", "", map[string]int{"tcp-444": 444}, true, model.ClientSideLB),
	}

	createConfigs([]*config.Config{httpDNS}, store, t)
	expectEvents(
		t, fx,
		Event{Type: "xds", ID: "*.google.com"},
		Event{Type: "service", ID: "*.google.com", Namespace: httpDNS.Namespace},
		Event{Type: "eds", ID: "*.google.com", Namespace: httpDNS.Namespace},
		// DNS endpoints are inlined into the cluster, so publishing them requests a push of their own.
		Event{Type: "xds", ID: "*.google.com"},
	)
	createConfigs([]*config.Config{httpDNSRR}, store, t)
	expectEvents(
		t, fx,
		Event{Type: "xds", ID: "*.istio.io"},
		Event{Type: "service", ID: "*.istio.io", Namespace: httpDNSRR.Namespace},
		Event{Type: "eds", ID: "*.istio.io", Namespace: httpDNSRR.Namespace},
		Event{Type: "xds", ID: "*.istio.io"},
	)
	createConfigs([]*config.Config{tcpStatic}, store, t)
	expectEvents(
		t, fx,
		Event{Type: "xds", ID: "tcpstatic.com"},
		Event{Type: "service", ID: "tcpstatic.com", Namespace: tcpStatic.Namespace},
		Event{Type: "eds", ID: "tcpstatic.com", Namespace: tcpStatic.Namespace},
	)
	services := sd.Services()
	sortServices(services)
	sortServices(expectedServices)
	if err := compare(t, services, expectedServices); err != nil {
		t.Error(err)
	}
}

func TestServiceDiscoveryGetService(t *testing.T) {
	hostname := "*.google.com"
	hostDNE := "does.not.exist.local"

	store, sd, fx := initServiceDiscovery(t)

	createConfigs([]*config.Config{httpDNS}, store, t)
	fx.WaitOrFail(t, "xds")
	createConfigs([]*config.Config{tcpStatic}, store, t)
	fx.WaitOrFail(t, "xds")
	service := sd.GetService(host.Name(hostDNE))
	if service != nil {
		t.Errorf("GetService(%q) => should not exist, got %s", hostDNE, service.Hostname)
	}

	service = sd.GetService(host.Name(hostname))
	if service == nil {
		t.Fatalf("GetService(%q) => should exist", hostname)
	}
	if service.Hostname != host.Name(hostname) {
		t.Errorf("GetService(%q) => %q, want %q", hostname, service.Hostname, hostname)
	}
}

func TestServiceDiscoveryServiceDeleteOverlapping(t *testing.T) {
	store, sd, events := initServiceDiscovery(t)
	se1 := selector
	se2 := func() *config.Config {
		c := selector.DeepCopy()
		c.Name = "alt"
		return &c
	}()
	wle := createWorkloadEntry("wl", selector.Name,
		&networking.WorkloadEntry{
			Address:        "2.2.2.2",
			Labels:         map[string]string{"app": "wle"},
			ServiceAccount: "default",
		})

	expected := []*WorkloadServiceInstance{
		makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"2.2.2.2"}, 444,
			selector.Spec.(*networking.ServiceEntry).Ports[0],
			map[string]string{"app": "wle"}, "default"),
		makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"2.2.2.2"}, 445,
			selector.Spec.(*networking.ServiceEntry).Ports[1],
			map[string]string{"app": "wle"}, "default"),
	}

	// Creating SE should give us instances
	createConfigs([]*config.Config{se1, wle}, store, t)
	events.WaitOrFail(t, "service")
	events.WaitOrFail(t, "xds")
	expectServiceInstances(t, sd, se1, 0, expected)

	// Create another identical SE (different name) gives us duplicate instances
	// Arguable whether this is correct or not...
	createConfigs([]*config.Config{se2}, store, t)
	events.WaitOrFail(t, "service")
	events.WaitOrFail(t, "xds")
	expectServiceInstances(t, sd, se1, 0, append(slices.Clone(expected), expected...))
	events.Clear()

	// When we delete, we should get back to the original state, not delete all instances
	deleteConfigs([]*config.Config{se1}, store, t)
	events.WaitOrFail(t, "xds")
	expectServiceInstances(t, sd, se1, 0, expected)
}

// TestServiceDiscoveryServiceUpdate test various add/update/delete events for ServiceEntry
// nolint: lll
func TestServiceDiscoveryServiceUpdate(t *testing.T) {
	store, sd, events := initServiceDiscovery(t)
	// httpStaticOverlayUpdated is the same as httpStaticOverlay but with an extra endpoint added to test updates
	httpStaticOverlayUpdated := func() *config.Config {
		c := httpStaticOverlay.DeepCopy()
		se := c.Spec.(*networking.ServiceEntry)
		se.Endpoints = append(se.Endpoints, &networking.WorkloadEntry{
			Address: "6.6.6.6",
			Labels:  map[string]string{"other": "bar"},
		})
		return &c
	}()
	// httpStaticOverlayUpdatedInstance is the same as httpStaticOverlayUpdated but with an extra endpoint added that has the same address
	httpStaticOverlayUpdatedInstance := func() *config.Config {
		c := httpStaticOverlayUpdated.DeepCopy()
		se := c.Spec.(*networking.ServiceEntry)
		se.Endpoints = append(se.Endpoints, &networking.WorkloadEntry{
			Address: "6.6.6.6",
			Labels:  map[string]string{"some-new-label": "bar"},
		})
		return &c
	}()

	// httpStaticOverlayUpdatedNop is the same as httpStaticOverlayUpdated but with a NOP change
	httpStaticOverlayUpdatedNop := func() *config.Config {
		return ptr.Of(httpStaticOverlayUpdated.DeepCopy())
	}()

	// httpStaticOverlayUpdatedNs is the same as httpStaticOverlay but with an extra endpoint and different namespace added to test updates
	httpStaticOverlayUpdatedNs := func() *config.Config {
		c := httpStaticOverlay.DeepCopy()
		c.Namespace = "other"
		se := c.Spec.(*networking.ServiceEntry)
		se.Endpoints = append(se.Endpoints, &networking.WorkloadEntry{
			Address: "7.7.7.7",
			Labels:  map[string]string{"namespace": "bar"},
		})
		return &c
	}()

	// Setup the expected instances for `httpStatic`. This will be added/removed from as we add various configs
	baseInstances := []*WorkloadServiceInstance{
		makeInstance(httpStatic, "httpStatic-0", []string{"2.2.2.2"}, 7080, httpStatic.Spec.(*networking.ServiceEntry).Ports[0], nil, MTLS),
		makeInstance(httpStatic, "httpStatic-0", []string{"2.2.2.2"}, 18080, httpStatic.Spec.(*networking.ServiceEntry).Ports[1], nil, MTLS),
		makeInstance(httpStatic, "httpStatic-1", []string{"3.3.3.3"}, 1080, httpStatic.Spec.(*networking.ServiceEntry).Ports[0], nil, MTLS),
		makeInstance(httpStatic, "httpStatic-1", []string{"3.3.3.3"}, 8080, httpStatic.Spec.(*networking.ServiceEntry).Ports[1], nil, MTLS),
		makeInstance(httpStatic, "httpStatic-2", []string{"4.4.4.4"}, 1080, httpStatic.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"foo": "bar"}, PlainText),
		makeInstance(httpStatic, "httpStatic-2", []string{"4.4.4.4"}, 8080, httpStatic.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"foo": "bar"}, PlainText),
	}

	t.Run("simple entry", func(t *testing.T) {
		// Create a SE, expect the base instances
		createConfigs([]*config.Config{httpStatic}, store, t)
		instances := baseInstances
		expectEvents(t, events,
			Event{Type: "service", ID: "*.google.com", Namespace: httpStatic.Namespace},
			Event{Type: "eds", ID: "*.google.com", Namespace: httpStatic.Namespace},
			Event{Type: "xds", ID: httpStatic.Spec.(*networking.ServiceEntry).Hosts[0]})
		expectServiceInstances(t, sd, httpStatic, 0, instances)
	})

	t.Run("add entry", func(t *testing.T) {
		// Create another SE for the same host, expect these instances to get added
		createConfigs([]*config.Config{httpStaticOverlay}, store, t)
		instances := append(baseInstances,
			makeInstance(httpStaticOverlay, "httpStaticOverlay-0", []string{"5.5.5.5"}, 4567, httpStaticOverlay.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"overlay": "bar"}, PlainText))
		expectServiceInstances(t, sd, httpStatic, 0, instances)
		expectEvents(t, events,
			Event{Type: "service", ID: "*.google.com", Namespace: httpStaticOverlay.Namespace},
			Event{Type: "eds", ID: "*.google.com", Namespace: httpStaticOverlay.Namespace},
			Event{Type: "xds", ID: httpStatic.Spec.(*networking.ServiceEntry).Hosts[0]})
	})

	t.Run("add endpoint", func(t *testing.T) {
		// Update the SE for the same host, expect these instances to get added
		createConfigs([]*config.Config{httpStaticOverlayUpdated}, store, t)
		instances := append(baseInstances,
			makeInstance(httpStaticOverlay, "httpStaticOverlay-0", []string{"5.5.5.5"}, 4567, httpStaticOverlay.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"overlay": "bar"}, PlainText),
			makeInstance(httpStaticOverlay, "httpStaticOverlay-1", []string{"6.6.6.6"}, 4567, httpStaticOverlay.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"other": "bar"}, PlainText))
		expectServiceInstances(t, sd, httpStatic, 0, instances)
		expectEvents(t, events, Event{Type: "eds", ID: "*.google.com", Namespace: httpStaticOverlay.Namespace, EndpointCount: len(instances)})

		// Make a NOP change, expect that there are no changes
		createConfigs([]*config.Config{httpStaticOverlayUpdatedNop}, store, t)
		expectServiceInstances(t, sd, httpStaticOverlayUpdatedNop, 0, instances)

		events.AssertEmpty(t, time.Second)
	})

	t.Run("overlapping address", func(t *testing.T) {
		// Add another SE with an additional endpoint with a matching address
		createConfigs([]*config.Config{httpStaticOverlayUpdatedInstance}, store, t)
		instances := append(baseInstances,
			makeInstance(httpStaticOverlay, "httpStaticOverlay-0", []string{"5.5.5.5"}, 4567, httpStaticOverlay.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"overlay": "bar"}, PlainText),
			makeInstance(httpStaticOverlay, "httpStaticOverlay-1", []string{"6.6.6.6"}, 4567, httpStaticOverlay.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"other": "bar"}, PlainText),
			makeInstance(httpStaticOverlay, "httpStaticOverlay-2", []string{"6.6.6.6"}, 4567, httpStaticOverlay.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"some-new-label": "bar"}, PlainText))
		expectServiceInstances(t, sd, httpStaticOverlayUpdatedInstance, 0, instances)
		proxyInstances := []model.ServiceTarget{
			makeTarget(httpStaticOverlay, "6.6.6.6", 4567, httpStaticOverlay.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"other": "bar"}, PlainText),
			makeTarget(httpStaticOverlay, "6.6.6.6", 4567, httpStaticOverlay.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"some-new-label": "bar"}, PlainText),
		}
		expectProxyTargets(t, sd, proxyInstances, []string{"6.6.6.6"})
		// TODO 45 is wrong
		expectEvents(t, events, Event{Type: "eds", ID: "*.google.com", Namespace: httpStaticOverlay.Namespace, EndpointCount: len(instances)})

		// Remove the additional endpoint
		createConfigs([]*config.Config{httpStaticOverlayUpdated}, store, t)
		instances = append(baseInstances,
			makeInstance(httpStaticOverlay, "httpStaticOverlay-0", []string{"5.5.5.5"}, 4567, httpStaticOverlay.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"overlay": "bar"}, PlainText),
			makeInstance(httpStaticOverlay, "httpStaticOverlay-1", []string{"6.6.6.6"}, 4567, httpStaticOverlay.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"other": "bar"}, PlainText))
		expectServiceInstances(t, sd, httpStatic, 0, instances)
		proxyInstances = []model.ServiceTarget{
			makeTarget(httpStaticOverlay, "6.6.6.6", 4567, httpStaticOverlay.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"other": "bar"}, PlainText),
		}
		expectProxyTargets(t, sd, proxyInstances, []string{"6.6.6.6"})
		expectEvents(t, events, Event{Type: "eds", ID: "*.google.com", Namespace: httpStaticOverlay.Namespace, EndpointCount: len(instances)})
	})

	t.Run("update removes endpoint", func(t *testing.T) {
		// Update the SE for the same host to remove the endpoint
		createConfigs([]*config.Config{httpStaticOverlay}, store, t)
		instances := append(baseInstances,
			makeInstance(httpStaticOverlay, "httpStaticOverlay-0", []string{"5.5.5.5"}, 4567, httpStaticOverlay.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"overlay": "bar"}, PlainText))
		expectServiceInstances(t, sd, httpStaticOverlay, 0, instances)
		expectEvents(t, events,
			Event{Type: "eds", ID: "*.google.com", Namespace: httpStaticOverlay.Namespace, EndpointCount: len(instances)})
	})

	t.Run("different namespace", func(t *testing.T) {
		// Update the SE for the same host in a different ns, expect these instances to get added
		createConfigs([]*config.Config{httpStaticOverlayUpdatedNs}, store, t)
		instances := []*WorkloadServiceInstance{
			makeInstance(httpStaticOverlayUpdatedNs, "httpStaticOverlay-0", []string{"5.5.5.5"}, 4567, httpStaticOverlayUpdatedNs.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"overlay": "bar"}, PlainText),
			makeInstance(httpStaticOverlayUpdatedNs, "httpStaticOverlay-1", []string{"7.7.7.7"}, 4567, httpStaticOverlayUpdatedNs.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"namespace": "bar"}, PlainText),
		}
		// This lookup is per-namespace, so we should only see the objects in the same namespace
		expectServiceInstances(t, sd, httpStaticOverlayUpdatedNs, 0, instances)
		// Expect a full push, as the Service has changed
		expectEvents(t, events,
			Event{Type: "service", ID: "*.google.com", Namespace: "other"},
			Event{Type: "eds", ID: "*.google.com", Namespace: "other"},
			Event{Type: "xds", ID: httpStaticOverlayUpdatedNs.Spec.(*networking.ServiceEntry).Hosts[0]})
	})

	t.Run("delete entry", func(t *testing.T) {
		// Delete the additional SE in same namespace , expect it to get removed
		deleteConfigs([]*config.Config{httpStaticOverlayUpdated}, store, t)
		expectServiceInstances(t, sd, httpStatic, 0, baseInstances)
		// Check the other namespace is untouched
		instances := []*WorkloadServiceInstance{
			makeInstance(httpStaticOverlayUpdatedNs, "httpStaticOverlay-0", []string{"5.5.5.5"}, 4567, httpStaticOverlayUpdatedNs.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"overlay": "bar"}, PlainText),
			makeInstance(httpStaticOverlayUpdatedNs, "httpStaticOverlay-1", []string{"7.7.7.7"}, 4567, httpStaticOverlayUpdatedNs.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"namespace": "bar"}, PlainText),
		}
		expectServiceInstances(t, sd, httpStaticOverlayUpdatedNs, 0, instances)
		// The surviving index bucket emits a service update and a full push, without deleting its shard.
		expectEvents(
			t, events,
			Event{Type: "service", ID: "*.google.com", Namespace: httpStaticOverlayUpdated.Namespace},
			Event{Type: "eds", ID: "*.google.com", Namespace: httpStaticOverlayUpdated.Namespace},
			Event{Type: "xds", ID: "*.google.com"},
		)

		// delete httpStatic, no "*.google.com" service exists now.
		deleteConfigs([]*config.Config{httpStatic}, store, t)
		// svcUpdate is triggered since "*.google.com" in same namespace is deleted and
		// we need to delete endpoint shards. We expect a full push as the service has changed.
		// The endpoint handler requests the push after removing the shard.
		expectServiceDeletionEvents(
			t, events, "*.google.com", httpStatic.Namespace,
			Event{Type: "service", ID: "*.google.com", Namespace: httpStatic.Namespace},
			Event{Type: "xds", ID: "*.google.com"},
		)

		// The service-index handler skips deletes without emitting a notification. Wait for a
		// later service event on that handler so it has processed the deletion before we recreate.
		marker := httpStatic.DeepCopy()
		marker.Name = "service-handler-marker"
		marker.Spec.(*networking.ServiceEntry).Hosts = []string{"service-handler-marker.example.com"}
		marker.Spec.(*networking.ServiceEntry).Endpoints = nil
		createConfigs([]*config.Config{&marker}, store, t)
		expectEvents(t, events,
			Event{Type: "service", ID: "service-handler-marker.example.com", Namespace: marker.Namespace},
			Event{Type: "xds", ID: "service-handler-marker.example.com"})

		// add back httpStatic
		createConfigs([]*config.Config{httpStatic}, store, t)
		instances = baseInstances
		expectServiceInstances(t, sd, httpStatic, 0, instances)
		expectEvents(t, events,
			Event{Type: "service", ID: "*.google.com", Namespace: httpStatic.Namespace},
			Event{Type: "eds", ID: "*.google.com", Namespace: httpStatic.Namespace},
			Event{Type: "xds", ID: httpStatic.Spec.(*networking.ServiceEntry).Hosts[0]})

		// Add back the ServiceEntry, expect these instances to get added
		createConfigs([]*config.Config{httpStaticOverlayUpdated}, store, t)
		instances = append(baseInstances,
			makeInstance(httpStaticOverlay, "httpStaticOverlay-0", []string{"5.5.5.5"}, 4567, httpStaticOverlay.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"overlay": "bar"}, PlainText),
			makeInstance(httpStaticOverlay, "httpStaticOverlay-1", []string{"6.6.6.6"}, 4567, httpStaticOverlay.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"other": "bar"}, PlainText))
		expectServiceInstances(t, sd, httpStatic, 0, instances)
		// Service change, so we need a full push
		expectEvents(
			t, events,
			Event{Type: "service", ID: "*.google.com", Namespace: httpStaticOverlay.Namespace},
			Event{Type: "eds", ID: "*.google.com", Namespace: httpStaticOverlay.Namespace},
			Event{Type: "xds", ID: "*.google.com"},
		)
	})

	t.Run("change target port", func(t *testing.T) {
		// Change the target port
		targetPortChanged := func() *config.Config {
			c := httpStaticOverlayUpdated.DeepCopy()
			c.Spec.(*networking.ServiceEntry).Ports[0].TargetPort = 33333
			return &c
		}()
		createConfigs([]*config.Config{targetPortChanged}, store, t)

		// Endpoint ports should be changed
		instances := append(baseInstances,
			makeInstance(targetPortChanged, "httpStaticOverlay-0", []string{"5.5.5.5"}, 33333, targetPortChanged.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"overlay": "bar"}, PlainText),
			makeInstance(targetPortChanged, "httpStaticOverlay-1", []string{"6.6.6.6"}, 33333, targetPortChanged.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"other": "bar"}, PlainText))
		expectServiceInstances(t, sd, targetPortChanged, 0, instances)

		// Expect a full push, as the target port has changed
		expectEvents(t, events,
			Event{Type: "service", ID: "*.google.com", Namespace: httpStaticOverlayUpdated.Namespace},
			Event{Type: "eds", ID: "*.google.com", Namespace: httpStaticOverlayUpdated.Namespace},
			Event{Type: "xds", ID: "*.google.com"})

		// Restore the target port
		createConfigs([]*config.Config{httpStaticOverlayUpdated}, store, t)

		// Endpoint ports should be changed
		instances = append(baseInstances,
			makeInstance(httpStaticOverlay, "httpStaticOverlay-0", []string{"5.5.5.5"}, 4567, httpStaticOverlay.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"overlay": "bar"}, PlainText),
			makeInstance(httpStaticOverlay, "httpStaticOverlay-1", []string{"6.6.6.6"}, 4567, httpStaticOverlay.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"other": "bar"}, PlainText))
		expectServiceInstances(t, sd, targetPortChanged, 0, instances)
		// Expect a full push, as the target port has changed
		expectEvents(t, events,
			Event{Type: "service", ID: "*.google.com", Namespace: httpStaticOverlayUpdated.Namespace},
			Event{Type: "eds", ID: "*.google.com", Namespace: httpStaticOverlayUpdated.Namespace},
			Event{Type: "xds", ID: "*.google.com"})
	})

	t.Run("change host", func(t *testing.T) {
		// same as httpStaticOverlayUpdated but with an additional host
		httpStaticHost := func() *config.Config {
			c := httpStaticOverlayUpdated.DeepCopy()
			se := c.Spec.(*networking.ServiceEntry)
			se.Hosts = append(se.Hosts, "other.com")
			return &c
		}()
		createConfigs([]*config.Config{httpStaticHost}, store, t)
		instances := append(baseInstances,
			makeInstance(httpStaticOverlay, "httpStaticOverlay-0", []string{"5.5.5.5"}, 4567, httpStaticOverlay.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"overlay": "bar"}, PlainText),
			makeInstance(httpStaticOverlay, "httpStaticOverlay-1", []string{"6.6.6.6"}, 4567, httpStaticOverlay.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"other": "bar"}, PlainText))
		// This is not applied, just to make makeInstance pick the right service.
		otherHost := func() *config.Config {
			c := httpStaticOverlayUpdated.DeepCopy()
			se := c.Spec.(*networking.ServiceEntry)
			se.Hosts = []string{"other.com"}
			return &c
		}()
		instances2 := []*WorkloadServiceInstance{
			makeInstance(otherHost, "httpStaticOverlay-0", []string{"5.5.5.5"}, 4567, httpStaticHost.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"overlay": "bar"}, PlainText),
			makeInstance(otherHost, "httpStaticOverlay-1", []string{"6.6.6.6"}, 4567, httpStaticHost.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"other": "bar"}, PlainText),
		}
		expectServiceInstances(t, sd, httpStaticHost, 0, instances, instances2)
		// Service change, so we need a full push
		expectEvents(t, events,
			Event{Type: "service", ID: "other.com", Namespace: httpStaticOverlayUpdated.Namespace},
			Event{Type: "eds", ID: "other.com", Namespace: httpStaticOverlayUpdated.Namespace},
			Event{Type: "xds", ID: "other.com"}) // service added

		// restore this config and remove the added host.
		createConfigs([]*config.Config{httpStaticOverlayUpdated}, store, t)
		expectServiceDeletionEvents(
			t, events, "other.com", httpStatic.Namespace,
			Event{Type: "service", ID: "other.com", Namespace: httpStatic.Namespace},
			Event{Type: "xds", ID: "other.com"},
		) // service deleted
	})

	t.Run("change dns endpoints", func(t *testing.T) {
		// Setup the expected instances for DNS. This will be added/removed from as we add various configs
		instances1 := []*WorkloadServiceInstance{
			makeInstance(tcpDNS, "tcpDNS-0", []string{"lon.google.com"}, 444, tcpDNS.Spec.(*networking.ServiceEntry).Ports[0],
				nil, MTLS),
			makeInstance(tcpDNS, "tcpDNS-1", []string{"in.google.com"}, 444, tcpDNS.Spec.(*networking.ServiceEntry).Ports[0],
				nil, MTLS),
		}

		// This is not applied, just to make makeInstance pick the right service.
		tcpDNSUpdated := func() *config.Config {
			c := tcpDNS.DeepCopy()
			se := c.Spec.(*networking.ServiceEntry)
			se.Endpoints = []*networking.WorkloadEntry{
				{
					Address: "lon.google.com",
					Labels:  map[string]string{label.SecurityTlsMode.Name: model.IstioMutualTLSModeLabel},
				},
			}
			return &c
		}()

		instances2 := []*WorkloadServiceInstance{
			makeInstance(tcpDNS, "tcpDNS-0", []string{"lon.google.com"}, 444, tcpDNS.Spec.(*networking.ServiceEntry).Ports[0],
				nil, MTLS),
		}

		createConfigs([]*config.Config{tcpDNS}, store, t)
		expectServiceInstances(t, sd, tcpDNS, 0, instances1)
		// Service change, so we need a full push
		expectEvents(t, events,
			Event{Type: "service", ID: "tcpdns.com", Namespace: tcpDNS.Namespace},
			Event{Type: "eds", ID: "tcpdns.com", Namespace: tcpDNS.Namespace},
			Event{Type: "xds", ID: "tcpdns.com"}, // service added
			Event{Type: "xds", ID: "tcpdns.com"}) // DNS endpoints published

		// now update the config
		createConfigs([]*config.Config{tcpDNSUpdated}, store, t)
		expectEvents(
			t, events,
			Event{Type: "xds", ID: "tcpdns.com"},
			Event{Type: "eds", ID: "tcpdns.com"},
		) // service deleted
		expectServiceInstances(t, sd, tcpDNS, 0, instances2)
	})

	t.Run("change workload selector", func(t *testing.T) {
		// same as selector but with an additional host
		selector1 := func() *config.Config {
			c := httpStaticOverlay.DeepCopy()
			se := c.Spec.(*networking.ServiceEntry)
			se.Hosts = append(se.Hosts, "selector1.com")
			se.Endpoints = nil
			se.WorkloadSelector = &networking.WorkloadSelector{
				Labels: map[string]string{"app": "wle"},
			}
			return &c
		}()
		createConfigs([]*config.Config{selector1}, store, t)
		// Service change, so we need a full push
		expectEvents(t, events,
			Event{Type: "service", ID: "selector1.com", Namespace: httpStaticOverlay.Namespace},
			Event{Type: "service", ID: "*.google.com", Namespace: httpStaticOverlay.Namespace},
			Event{Type: "eds", ID: "*.google.com", Namespace: httpStaticOverlay.Namespace},
			// selector1.com selects no workloads, so it has no endpoints and gets no EDS update.
			Event{Type: "xds", ID: "*.google.com,selector1.com"}) // service added

		selector1Updated := func() *config.Config {
			c := selector1.DeepCopy()
			se := c.Spec.(*networking.ServiceEntry)
			se.WorkloadSelector = &networking.WorkloadSelector{
				Labels: map[string]string{"app": "wle1"},
			}
			return &c
		}()
		createConfigs([]*config.Config{selector1Updated}, store, t)
		expectEvents(t, events,
			Event{Type: "service", ID: "*.google.com", Namespace: httpStaticOverlay.Namespace},
			Event{Type: "service", ID: "selector1.com", Namespace: httpStaticOverlay.Namespace},
			Event{Type: "xds", ID: "*.google.com,selector1.com"}) // service updated
	})
}

// Tests that merging produces the same endpoint order regardless of the order instances come in.
func TestMergeServiceInstancesDeterministic(t *testing.T) {
	cfg := selector.DeepCopy()
	cfg.Spec.(*networking.ServiceEntry).Addresses = []string{"10.0.0.1", "10.0.0.2"}
	workload := &model.WorkloadInstance{
		Namespace: "selector",
		Name:      "wl",
		Endpoint:  &model.IstioEndpoint{Addresses: []string{"2.2.2.2"}},
	}
	var instances []*WorkloadServiceInstance
	for _, service := range convertServices(cfg, nil, false) {
		instances = append(instances, convertWorkloadInstanceToInstances(testWorkloadUID(workload), service)...)
	}
	want := []string{
		"selector/wl/2.2.2.2/tcp-444",
		"selector/wl/2.2.2.2/http-445",
		"selector/wl/2.2.2.2/tcp-444",
		"selector/wl/2.2.2.2/http-445",
	}
	assert.Equal(t, len(instances), len(want))
	// The index can return ports and service address variants in any order.
	for offset := range len(instances) {
		for _, reverse := range []bool{false, true} {
			input := append(slices.Clone(instances[offset:]), instances[:offset]...)
			if reverse {
				slices.Reverse(input)
			}
			merged, _ := mergeServiceInstances(input)
			assert.Equal(t, slices.Map(merged, func(i *model.IstioEndpoint) string {
				return i.Key()
			}), want)
		}
	}
}

// Tests that a DNS round robin service yields a port to an older service with the same host, even one of
// another resolution, and that this does not depend on the order instances come in.
func TestMergeServiceInstancesDNSRoundRobinYieldsToOlderService(t *testing.T) {
	instance := func(name string, resolution networking.ServiceEntry_Resolution, created time.Time, address string) *WorkloadServiceInstance {
		cfg := config.Config{
			Meta: config.Meta{GroupVersionKind: gvk.ServiceEntry, Name: name, Namespace: "ns", CreationTimestamp: created},
			Spec: &networking.ServiceEntry{
				Hosts:            []string{"h.example.com"},
				Ports:            []*networking.ServicePort{{Number: 80, Name: "http", Protocol: "HTTP"}},
				Resolution:       resolution,
				WorkloadSelector: &networking.WorkloadSelector{Labels: map[string]string{"app": "a"}},
			},
		}
		wi := &model.WorkloadInstance{
			Namespace: "ns",
			Name:      name + "-wl",
			Kind:      model.WorkloadEntryKind,
			Endpoint:  &model.IstioEndpoint{Addresses: []string{address}},
		}
		return convertWorkloadInstanceToInstances(testWorkloadUID(wi), convertServices(cfg, nil, false)[0])[0]
	}
	now := time.Now()
	// The younger round robin service sorts first by name, so its precedence must come from creation time.
	roundRobin := instance("a-round-robin", networking.ServiceEntry_DNS_ROUND_ROBIN, now.Add(time.Hour), "2.2.2.2")
	static := instance("b-static", networking.ServiceEntry_STATIC, now, "1.1.1.1")

	for _, input := range [][]*WorkloadServiceInstance{{roundRobin, static}, {static, roundRobin}} {
		merged, _ := mergeServiceInstances(input)
		assert.Equal(t, slices.Map(merged, func(ep *model.IstioEndpoint) string {
			return ep.FirstAddressOrNil()
		}), []string{"1.1.1.1"})
	}
}

// Tests that a DNS round robin service keeps a Pod over a WorkloadEntry for the same port, whatever their
// names, matching the ordering used before instances were derived per workload.
func TestMergeServiceInstancesPrefersPods(t *testing.T) {
	cfg := selector.DeepCopy()
	cfg.Spec.(*networking.ServiceEntry).Resolution = networking.ServiceEntry_DNS_ROUND_ROBIN
	service := convertServices(cfg, nil, false)[0]
	pod := &model.WorkloadInstance{
		Namespace: "selector",
		Name:      "z-pod",
		Kind:      model.PodKind,
		Endpoint:  &model.IstioEndpoint{Addresses: []string{"2.2.2.2"}, Locality: model.Locality{ClusterID: "z-cluster"}},
	}
	we := &model.WorkloadInstance{
		Namespace: "selector",
		Name:      "a-workload-entry",
		Kind:      model.WorkloadEntryKind,
		Endpoint:  &model.IstioEndpoint{Addresses: []string{"3.3.3.3"}, Locality: model.Locality{ClusterID: "a-cluster"}},
	}
	instances := append(convertWorkloadInstanceToInstances(testWorkloadUID(we), service), convertWorkloadInstanceToInstances(testWorkloadUID(pod), service)...)
	merged, _ := mergeServiceInstances(instances)
	assert.Equal(t, slices.Map(merged, func(i *model.IstioEndpoint) string {
		return i.Key()
	}), []string{
		"selector/z-pod/2.2.2.2/tcp-444",
		"selector/z-pod/2.2.2.2/http-445",
	})
}

// Tests that when multiple service entries with "DNSRounbRobinLB" resolution type
// are created with different/same endpoints, we only consider the first service because
// Envoy's LogicalDNS type of cluster does not allow more than one locality LB Endpoint.
func TestServiceDiscoveryServiceInstancesForDnsRoundRobinLB(t *testing.T) {
	store, sd, events := initServiceDiscovery(t)

	se1 := ptr.Of(dnsRoundRobinLBSE1.DeepCopy())
	se1.Spec.(*networking.ServiceEntry).Endpoints = []*networking.WorkloadEntry{
		{
			Address: "1.1.1.1",
			Ports: map[string]uint32{
				"http-445": 444,
				"http-446": 445,
			},
		},
	}

	seMulti := ptr.Of(dnsRoundRobinLBSE3.DeepCopy())
	seMulti.Name = "dns-round-robin-3"
	seMulti.Spec.(*networking.ServiceEntry).Endpoints = []*networking.WorkloadEntry{
		{
			Address: "3.3.3.3",
			Ports: map[string]uint32{
				"http-445": 444,
			},
		},
	}

	createConfigs([]*config.Config{se1}, store, t)
	expectedPrimary := []*WorkloadServiceInstance{
		makeInstance(se1, "dns-round-robin-1-0", []string{"1.1.1.1"}, 444, se1.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{}, PlainText),
		makeInstance(se1, "dns-round-robin-1-0", []string{"1.1.1.1"}, 445, se1.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{}, PlainText),
	}
	expectServiceInstances(t, sd, se1, 0, expectedPrimary)
	expectEvents(
		t, events,
		Event{Type: "service", ID: "example.com", Namespace: se1.Namespace},
		Event{Type: "eds", ID: "example.com", Namespace: se1.Namespace, EndpointCount: len(expectedPrimary)},
		Event{Type: "xds", ID: se1.Spec.(*networking.ServiceEntry).Hosts[0]},
		Event{Type: "xds", ID: se1.Spec.(*networking.ServiceEntry).Hosts[0]}, // DNS endpoints published
	)

	createConfigs([]*config.Config{seMulti}, store, t)
	expectedMul := []*WorkloadServiceInstance{
		makeInstance(seMulti, "dns-round-robin-3-0", []string{"3.3.3.3"}, 444, seMulti.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{}, PlainText),
	}
	expectServiceInstances(t, sd, seMulti, 0, expectedMul)
	expectEvents(
		t, events,
		Event{Type: "service", ID: "muladdrs.example.com", Namespace: seMulti.Namespace},
		Event{Type: "eds", ID: "muladdrs.example.com", Namespace: seMulti.Namespace, EndpointCount: len(expectedMul)},
		Event{Type: "xds", ID: seMulti.Spec.(*networking.ServiceEntry).Hosts[0]},
		Event{Type: "xds", ID: seMulti.Spec.(*networking.ServiceEntry).Hosts[0]}, // DNS endpoints published
	)

	otherNs := ptr.Of(dnsRoundRobinLBSE1.DeepCopy())
	otherNs.Namespace = "other"
	otherNs.Spec.(*networking.ServiceEntry).Endpoints = []*networking.WorkloadEntry{
		{
			Address: "1.1.1.1",
			Ports: map[string]uint32{
				"http-445": 444,
				"http-446": 445,
			},
		},
	}

	createConfigs([]*config.Config{otherNs}, store, t)
	otherNsExpected := []*WorkloadServiceInstance{
		makeInstance(otherNs, "dns-round-robin-1-0", []string{"1.1.1.1"}, 444, otherNs.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{}, PlainText),
		makeInstance(otherNs, "dns-round-robin-1-0", []string{"1.1.1.1"}, 445, otherNs.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{}, PlainText),
	}
	expectServiceInstances(t, sd, se1, 0, expectedPrimary)
	expectServiceInstances(t, sd, otherNs, 0, otherNsExpected)
	expectEvents(
		t, events,
		Event{Type: "service", ID: "example.com", Namespace: otherNs.Namespace},
		Event{Type: "eds", ID: "example.com", Namespace: otherNs.Namespace, EndpointCount: len(otherNsExpected)},
		Event{Type: "xds", ID: otherNs.Spec.(*networking.ServiceEntry).Hosts[0]},
		Event{Type: "xds", ID: otherNs.Spec.(*networking.ServiceEntry).Hosts[0]}, // DNS endpoints published
	)

	se2 := ptr.Of(dnsRoundRobinLBSE2.DeepCopy())
	se2.Spec.(*networking.ServiceEntry).Endpoints = []*networking.WorkloadEntry{
		{
			Address: "2.2.2.2",
			Ports: map[string]uint32{
				"http-445": 444,
			},
		},
	}

	createConfigs([]*config.Config{se2}, store, t)
	expectEvents(
		t, events,
		Event{Type: "service", ID: "example.com", Namespace: se2.Namespace},
		Event{Type: "xds", ID: se2.Spec.(*networking.ServiceEntry).Hosts[0]},
	)

	// check that instances are the same as before, we ignored this new instance
	expectServiceInstances(t, sd, se1, 0, expectedPrimary)
	expectServiceInstances(t, sd, se2, 0, expectedPrimary)
	expectServiceInstances(t, sd, otherNs, 0, otherNsExpected)
}

// Tests that DNSRoundRobinLB deduplication only applies to the published endpoints. The single endpoint
// limit is a property of the outbound LOGICAL_DNS cluster; every workload backing the service still serves
// it, so each keeps its ServiceTargets, including when the published endpoint changes.
func TestDnsRoundRobinLBServiceTargetsIgnoreDeduplication(t *testing.T) {
	t.Run("inline endpoints across service entries", func(t *testing.T) {
		store, sd, _ := initServiceDiscovery(t)

		se1 := ptr.Of(dnsRoundRobinLBSE1.DeepCopy())
		se1.Spec.(*networking.ServiceEntry).Endpoints = []*networking.WorkloadEntry{{
			Address: "1.1.1.1",
			Ports:   map[string]uint32{"http-445": 444, "http-446": 445},
		}}
		se2 := ptr.Of(dnsRoundRobinLBSE2.DeepCopy())
		se2.Spec.(*networking.ServiceEntry).Endpoints = []*networking.WorkloadEntry{{
			Address: "2.2.2.2",
			Ports:   map[string]uint32{"http-445": 444},
		}}
		se1Instances := []*WorkloadServiceInstance{
			makeInstance(se1, "dns-round-robin-1-0", []string{"1.1.1.1"}, 444, se1.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{}, PlainText),
			makeInstance(se1, "dns-round-robin-1-0", []string{"1.1.1.1"}, 445, se1.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{}, PlainText),
		}
		se2Instances := []*WorkloadServiceInstance{
			makeInstance(se2, "dns-round-robin-2-0", []string{"2.2.2.2"}, 444, se2.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{}, PlainText),
		}

		createConfigs([]*config.Config{se1}, store, t)
		expectServiceInstances(t, sd, se1, 0, se1Instances)
		createConfigs([]*config.Config{se2}, store, t)

		// Only the first service entry's endpoints are published for the host...
		expectServiceInstances(t, sd, se1, 0, se1Instances)
		expectServiceInstances(t, sd, se2, 0, se1Instances)
		// ...but the endpoint of the second still gets its own targets.
		expectProxyInstances(t, sd, se1Instances, []string{"1.1.1.1"})
		expectProxyInstances(t, sd, se2Instances, []string{"2.2.2.2"})

		// Once the first service entry goes away the second one's endpoint is published, and its targets
		// are left untouched.
		deleteConfigs([]*config.Config{se1}, store, t)
		expectServiceInstances(t, sd, se2, 0, se2Instances)
		expectProxyInstances(t, sd, nil, []string{"1.1.1.1"})
		expectProxyInstances(t, sd, se2Instances, []string{"2.2.2.2"})
	})

	t.Run("selected workloads", func(t *testing.T) {
		store, sd, _ := initServiceDiscovery(t)

		se := ptr.Of(selector.DeepCopy())
		se.Spec.(*networking.ServiceEntry).Resolution = networking.ServiceEntry_DNS_ROUND_ROBIN
		ports := se.Spec.(*networking.ServiceEntry).Ports
		workload := func(name, address string) (*config.Config, []*WorkloadServiceInstance) {
			wle := createWorkloadEntry(name, se.Namespace, &networking.WorkloadEntry{
				Address:        address,
				Labels:         map[string]string{"app": "wle"},
				ServiceAccount: "default",
			})
			return wle, []*WorkloadServiceInstance{
				makeWorkloadEntryInstanceWithServiceAccount(se, name, []string{address}, 444, ports[0], map[string]string{"app": "wle"}, "default"),
				makeWorkloadEntryInstanceWithServiceAccount(se, name, []string{address}, 445, ports[1], map[string]string{"app": "wle"}, "default"),
			}
		}
		// Instances are ordered by workload name, so wl-a is the one published for every port.
		wlA, wlAInstances := workload("wl-a", "2.2.2.2")
		wlB, wlBInstances := workload("wl-b", "3.3.3.3")

		createConfigs([]*config.Config{se, wlA, wlB}, store, t)
		expectServiceInstances(t, sd, se, 0, wlAInstances)
		expectProxyInstances(t, sd, wlAInstances, []string{"2.2.2.2"})
		expectProxyInstances(t, sd, wlBInstances, []string{"3.3.3.3"})

		deleteConfigs([]*config.Config{wlA}, store, t)
		expectServiceInstances(t, sd, se, 0, wlBInstances)
		expectProxyInstances(t, sd, nil, []string{"2.2.2.2"})
		expectProxyInstances(t, sd, wlBInstances, []string{"3.3.3.3"})
	})
}

func TestEmptyWorkloadSelectorMatchesNoWorkloads(t *testing.T) {
	store, sd, events := initServiceDiscovery(t)

	se := selector.DeepCopy()
	se.Name = "empty-selector"
	se.Spec.(*networking.ServiceEntry).WorkloadSelector = &networking.WorkloadSelector{
		Labels: map[string]string{},
	}
	wle := createWorkloadEntry("wl", se.Namespace, &networking.WorkloadEntry{
		Address: "2.2.2.2",
		Labels:  map[string]string{"app": "wle"},
	})

	createConfigs([]*config.Config{&se}, store, t)
	expectEvents(t, events,
		Event{Type: "service", ID: "selector.com", Namespace: se.Namespace},
		// An empty selector matches no workloads, so the service has no endpoints and gets no EDS update.
		Event{Type: "xds", ID: "selector.com"})

	createConfigs([]*config.Config{wle}, store, t)
	expectServiceInstances(t, sd, &se, 0, []*WorkloadServiceInstance{})
}

func TestServiceDiscoveryWorkloadUpdate(t *testing.T) {
	store, sd, events := initServiceDiscovery(t)

	// Setup a couple workload entries for test. These will be selected by the `selector` SE
	wle := createWorkloadEntry("wl", selector.Name,
		&networking.WorkloadEntry{
			Address:        "2.2.2.2",
			Labels:         map[string]string{"app": "wle"},
			ServiceAccount: "default",
		})
	wle2 := createWorkloadEntry("wl2", selector.Name,
		&networking.WorkloadEntry{
			Address:        "3.3.3.3",
			Labels:         map[string]string{"app": "wle"},
			ServiceAccount: "default",
		})
	wle3 := createWorkloadEntry("wl3", selector.Name,
		&networking.WorkloadEntry{
			Address:        "abc.def",
			Labels:         map[string]string{"app": "wle"},
			ServiceAccount: "default",
		})
	dnsWle := createWorkloadEntry("dnswl", dnsSelector.Namespace,
		&networking.WorkloadEntry{
			Address:        "4.4.4.4",
			Labels:         map[string]string{"app": "dns-wle"},
			ServiceAccount: "default",
		})

	t.Run("service entry", func(t *testing.T) {
		// Add just the ServiceEntry with selector. We should see no instances
		createConfigs([]*config.Config{selector}, store, t)
		instances := []*WorkloadServiceInstance{}
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		expectServiceInstances(t, sd, selector, 0, instances)
		expectEvents(t, events,
			Event{Type: "service", ID: "selector.com", Namespace: selector.Namespace},
			Event{Type: "xds", ID: "selector.com"})
	})

	t.Run("add workload", func(t *testing.T) {
		// Add a WLE, we expect this to update
		createConfigs([]*config.Config{wle}, store, t)

		instances := []*WorkloadServiceInstance{
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"2.2.2.2"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0],
				map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"2.2.2.2"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1],
				map[string]string{"app": "wle"}, "default"),
		}
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		expectServiceInstances(t, sd, selector, 0, instances)
		expectEvents(
			t, events,
			Event{Type: "proxy", ID: "2.2.2.2"},
			Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 2},
		)
	})

	t.Run("update service entry host", func(t *testing.T) {
		updated := func() *config.Config {
			d := selector.DeepCopy()
			se := d.Spec.(*networking.ServiceEntry)
			se.Hosts = []string{"updated.com"}
			return &d
		}()

		instances := []*WorkloadServiceInstance{
			makeWorkloadEntryInstanceWithServiceAccount(updated, "wl", []string{"2.2.2.2"}, 444,
				updated.Spec.(*networking.ServiceEntry).Ports[0],
				map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(updated, "wl", []string{"2.2.2.2"}, 445,
				updated.Spec.(*networking.ServiceEntry).Ports[1],
				map[string]string{"app": "wle"}, "default"),
		}

		createConfigs([]*config.Config{updated}, store, t)
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		expectServiceInstances(t, sd, selector, 0, []*WorkloadServiceInstance{})
		expectServiceInstances(t, sd, updated, 0, instances)
		expectServiceDeletionEvents(
			t, events, "selector.com", selector.Namespace,
			Event{Type: "service", ID: "updated.com", Namespace: selector.Namespace},
			Event{Type: "service", ID: "selector.com", Namespace: selector.Namespace},
			Event{Type: "eds", ID: "updated.com", Namespace: selector.Namespace},
			// the deleted host is pushed together with the added one
			Event{Type: "xds", ID: "selector.com,updated.com"},
			// the workload is now an endpoint of updated.com instead of selector.com
			Event{Type: "proxy", ID: "2.2.2.2"},
		)
	})

	t.Run("restore service entry host", func(t *testing.T) {
		instances := []*WorkloadServiceInstance{
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"2.2.2.2"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0],
				map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"2.2.2.2"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1],
				map[string]string{"app": "wle"}, "default"),
		}
		updated := func() *config.Config {
			d := selector.DeepCopy()
			se := d.Spec.(*networking.ServiceEntry)
			se.Hosts = []string{"updated.com"}
			return &d
		}()

		createConfigs([]*config.Config{selector}, store, t)
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		expectServiceInstances(t, sd, selector, 0, instances)
		expectServiceInstances(t, sd, updated, 0, []*WorkloadServiceInstance{})
		expectServiceDeletionEvents(
			t, events, "updated.com", selector.Namespace,
			Event{Type: "service", ID: "selector.com", Namespace: selector.Namespace},
			Event{Type: "service", ID: "updated.com", Namespace: selector.Namespace},
			Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace},
			// the deleted host is pushed together with the added one
			Event{Type: "xds", ID: "selector.com,updated.com"},
			Event{Type: "proxy", ID: "2.2.2.2"},
		)
	})

	t.Run("add dns service entry", func(t *testing.T) {
		// Add just the ServiceEntry with selector. We should see no instances
		createConfigs([]*config.Config{dnsSelector}, store, t)
		instances := []*WorkloadServiceInstance{}
		expectProxyInstances(t, sd, instances, []string{"4.4.4.4"})
		expectServiceInstances(t, sd, dnsSelector, 0, instances)
		expectEvents(t, events,
			Event{Type: "service", ID: "dns.selector.com", Namespace: dnsSelector.Namespace},
			Event{Type: "xds", ID: "dns.selector.com"})
	})

	t.Run("add dns workload", func(t *testing.T) {
		// Add a WLE, we expect this to update
		createConfigs([]*config.Config{dnsWle}, store, t)
		instances := []*WorkloadServiceInstance{
			makeWorkloadEntryInstanceWithServiceAccount(dnsSelector, "dnswl", []string{"4.4.4.4"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0],
				map[string]string{"app": "dns-wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(dnsSelector, "dnswl", []string{"4.4.4.4"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1],
				map[string]string{"app": "dns-wle"}, "default"),
		}
		expectProxyInstances(t, sd, instances, []string{"4.4.4.4"})
		expectServiceInstances(t, sd, dnsSelector, 0, instances)
		expectEvents(
			t, events,
			Event{Type: "eds", ID: "dns.selector.com", Namespace: dnsSelector.Namespace},
			Event{Type: "xds", ID: "dns.selector.com"},
			// cannot void proxy update for dns workload
			Event{Type: "proxy", ID: "4.4.4.4"},
		)
	})

	t.Run("another workload", func(t *testing.T) {
		// Add a different WLE
		createConfigs([]*config.Config{wle2}, store, t)
		instances := []*WorkloadServiceInstance{
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"2.2.2.2"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"2.2.2.2"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
		}
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		instances = append(instances,
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl2", []string{"3.3.3.3"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl2", []string{"3.3.3.3"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"))
		expectServiceInstances(t, sd, selector, 0, instances)
		expectEvents(
			t, events,
			Event{Type: "proxy", ID: "3.3.3.3"},
			Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 4},
		)
	})

	t.Run("ignore host workload", func(t *testing.T) {
		// Add a WLE with host address. Should be ignored by static service entry.
		createConfigs([]*config.Config{wle3}, store, t)
		instances := []*WorkloadServiceInstance{
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"2.2.2.2"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"2.2.2.2"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
		}
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		instances = append(instances,
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl2", []string{"3.3.3.3"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl2", []string{"3.3.3.3"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"))
		expectServiceInstances(t, sd, selector, 0, instances)
		// The workload produces no instance, so nothing is pushed for it.
		events.AssertEmpty(t, 40*time.Millisecond)
	})

	t.Run("deletion", func(t *testing.T) {
		// Delete the configs, it should be gone
		deleteConfigs([]*config.Config{wle2}, store, t)
		instances := []*WorkloadServiceInstance{
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"2.2.2.2"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"2.2.2.2"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
		}
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		expectServiceInstances(t, sd, selector, 0, instances)
		expectEvents(t, events, Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 2})

		// Delete the other config
		deleteConfigs([]*config.Config{wle}, store, t)
		instances = []*WorkloadServiceInstance{}
		expectServiceInstances(t, sd, selector, 0, instances)
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		expectEvents(t, events, Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 0})

		// Add the config back
		createConfigs([]*config.Config{wle}, store, t)
		instances = []*WorkloadServiceInstance{
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"2.2.2.2"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"2.2.2.2"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
		}
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		expectServiceInstances(t, sd, selector, 0, instances)
		expectEvents(
			t, events,
			Event{Type: "proxy", ID: "2.2.2.2"},
			Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 2},
		)
	})

	t.Run("update", func(t *testing.T) {
		updated := func() *config.Config {
			d := wle.DeepCopy()
			we := d.Spec.(*networking.WorkloadEntry)
			we.Address = "9.9.9.9"
			return &d
		}()
		// Update the configs
		createConfigs([]*config.Config{updated}, store, t)
		instances := []*WorkloadServiceInstance{
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"9.9.9.9"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"9.9.9.9"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
		}
		// Old IP is gone
		expectProxyInstances(t, sd, nil, []string{"2.2.2.2"})
		expectProxyInstances(t, sd, instances, []string{"9.9.9.9"})
		expectServiceInstances(t, sd, selector, 0, instances)
		expectEvents(
			t, events,
			Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 2},
			Event{Type: "proxy", ID: "9.9.9.9"},
			// The WorkloadEntry still exists (just moved address), so the old address's proxy
			// (if still connected there) is pushed too, to drop the stale ServiceTarget.
			Event{Type: "proxy", ID: "2.2.2.2"},
		)
	})

	t.Run("cleanup", func(t *testing.T) {
		deleteConfigs([]*config.Config{wle, wle3}, store, t)
		expectEvents(
			t, events,
			Event{Type: "eds", ID: "selector.com"},
		)
		deleteConfigs([]*config.Config{selector}, store, t)
		expectServiceDeletionEvents(
			t, events, "selector.com", selector.Namespace,
			Event{Type: "service", ID: "selector.com"},
			Event{Type: "xds", ID: "selector.com"},
		)
		deleteConfigs([]*config.Config{dnsWle}, store, t)
		// DNS endpoints are inlined into the cluster, so losing the last one still has to regenerate it.
		expectEvents(
			t, events,
			Event{Type: "eds", ID: "dns.selector.com", Namespace: dnsSelector.Namespace},
			Event{Type: "xds", ID: "dns.selector.com"},
		)
		deleteConfigs([]*config.Config{dnsSelector}, store, t)
		expectServiceDeletionEvents(
			t, events, "dns.selector.com", dnsSelector.Namespace,
			Event{Type: "service", ID: "dns.selector.com"},
			Event{Type: "xds", ID: "dns.selector.com"},
		)

		assertControllerEmpty(t, sd)
	})
}

func assertControllerEmpty(t *testing.T, sd *Controller) {
	t.Helper()
	// KRT-based controller: validate via outputs
	retry.UntilSuccessOrFail(t, func() error {
		if n := len(sd.outputs.Services.List()); n != 0 {
			return fmt.Errorf("expected 0 services, got %d", n)
		}
		if n := len(sd.outputs.ServiceInstances.List()); n != 0 {
			return fmt.Errorf("expected 0 service instances, got %d", n)
		}
		return nil
	}, retry.Timeout(time.Second*2))
}

func TestServiceDiscoveryWorkloadChangeLabel(t *testing.T) {
	store, sd, events := initServiceDiscovery(t)

	wle := createWorkloadEntry("wl", selector.Name,
		&networking.WorkloadEntry{
			Address:        "2.2.2.2",
			Labels:         map[string]string{"app": "wle"},
			ServiceAccount: "default",
		})

	wle2 := createWorkloadEntry("wl", selector.Name,
		&networking.WorkloadEntry{
			Address:        "2.2.2.2",
			Labels:         map[string]string{"app": "wle2"},
			ServiceAccount: "default",
		})
	wle3 := createWorkloadEntry("wl3", selector.Name,
		&networking.WorkloadEntry{
			Address:        "3.3.3.3",
			Labels:         map[string]string{"app": "wle"},
			ServiceAccount: "default",
		})

	t.Run("service entry", func(t *testing.T) {
		// Add just the ServiceEntry with selector. We should see no instances
		createConfigs([]*config.Config{selector}, store, t)
		instances := []*WorkloadServiceInstance{}
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		expectServiceInstances(t, sd, selector, 0, instances)
		expectEvents(t, events,
			Event{Type: "service", ID: "selector.com", Namespace: selector.Namespace},
			Event{Type: "xds", ID: "selector.com"})
	})

	t.Run("change label removing all", func(t *testing.T) {
		// Add a WLE, we expect this to update
		createConfigs([]*config.Config{wle}, store, t)
		instances := []*WorkloadServiceInstance{
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"2.2.2.2"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0],
				map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"2.2.2.2"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1],
				map[string]string{"app": "wle"}, "default"),
		}
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		expectServiceInstances(t, sd, selector, 0, instances)
		expectEvents(
			t, events,
			Event{Type: "proxy", ID: "2.2.2.2"},
			Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 2},
		)

		createConfigs([]*config.Config{wle2}, store, t)
		instances = []*WorkloadServiceInstance{}
		expectServiceInstances(t, sd, selector, 0, instances)
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		expectEvents(
			t, events,
			Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 0},
			// The WorkloadEntry still exists (relabeled), so it no longer matches selector.com -
			// push its own proxy so it drops the stale ServiceTarget.
			Event{Type: "proxy", ID: "2.2.2.2"},
		)
	})

	t.Run("change label removing one", func(t *testing.T) {
		// Add a WLE, we expect this to update
		createConfigs([]*config.Config{wle}, store, t)
		expectEvents(
			t, events,
			Event{Type: "proxy", ID: "2.2.2.2"},
			Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 2},
		)
		// add a wle, expect this to be an add
		createConfigs([]*config.Config{wle3}, store, t)
		instances := []*WorkloadServiceInstance{
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"2.2.2.2"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0],
				map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl", []string{"2.2.2.2"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1],
				map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl3", []string{"3.3.3.3"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0],
				map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl3", []string{"3.3.3.3"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1],
				map[string]string{"app": "wle"}, "default"),
		}
		expectProxyInstances(t, sd, instances[:2], []string{"2.2.2.2"})
		expectProxyInstances(t, sd, instances[2:], []string{"3.3.3.3"})
		expectServiceInstances(t, sd, selector, 0, instances)
		expectEvents(
			t, events,
			Event{Type: "proxy", ID: "3.3.3.3"},
			Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 4},
		)

		createConfigs([]*config.Config{wle2}, store, t)
		instances = []*WorkloadServiceInstance{
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl3", []string{"3.3.3.3"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0],
				map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selector, "wl3", []string{"3.3.3.3"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1],
				map[string]string{"app": "wle"}, "default"),
		}
		expectServiceInstances(t, sd, selector, 0, instances)
		expectProxyInstances(t, sd, instances, []string{"3.3.3.3"})
		expectEvents(
			t, events,
			Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 2},
			// The WorkloadEntry still exists (relabeled), so it no longer matches selector.com -
			// push its own proxy so it drops the stale ServiceTarget.
			Event{Type: "proxy", ID: "2.2.2.2"},
		)
	})
}

func TestWorkloadInstanceFullPush(t *testing.T) {
	store, sd, events := initServiceDiscovery(t)

	// Setup a WorkloadEntry with selector the same as ServiceEntry
	wle := createWorkloadEntry("wl", selectorDNS.Name,
		&networking.WorkloadEntry{
			Address:        "postman-echo.com",
			Labels:         map[string]string{"app": "wle"},
			ServiceAccount: "default",
		})

	fi1 := &model.WorkloadInstance{
		Name:      "additional-name",
		Namespace: selectorDNS.Name,
		Endpoint: &model.IstioEndpoint{
			Addresses:      []string{"4.4.4.4"},
			Labels:         map[string]string{"app": "wle"},
			ServiceAccount: genTestSpiffe(selectorDNS.Name, "default"),
			TLSMode:        model.IstioMutualTLSModeLabel,
		},
	}

	fi2 := &model.WorkloadInstance{
		Name:      "another-name",
		Namespace: selectorDNS.Namespace,
		Endpoint: &model.IstioEndpoint{
			Addresses:      []string{"2.2.2.2"},
			Labels:         map[string]string{"app": "wle"},
			ServiceAccount: genTestSpiffe(selector.Name, "default"),
			TLSMode:        model.IstioMutualTLSModeLabel,
		},
	}

	fiwithmulAddrs := &model.WorkloadInstance{
		Name:      "additional-name-with-mulAddrs",
		Namespace: selectorDNS.Name,
		Endpoint: &model.IstioEndpoint{
			Addresses:      []string{"3.3.3.3", "2001:1::1"},
			Labels:         map[string]string{"app": "wle"},
			ServiceAccount: genTestSpiffe(selectorDNS.Name, "default"),
			TLSMode:        model.IstioMutualTLSModeLabel,
		},
	}

	t.Run("service entry", func(t *testing.T) {
		// Add just the ServiceEntry with selector. We should see no instances
		createConfigs([]*config.Config{selectorDNS}, store, t)
		instances := []*WorkloadServiceInstance{}
		expectProxyInstances(t, sd, instances, []string{"4.4.4.4"})
		expectServiceInstances(t, sd, selectorDNS, 0, instances)
		expectEvents(t, events,
			Event{Type: "service", ID: "selector.com", Namespace: selectorDNS.Namespace},
			Event{Type: "xds", ID: "selector.com"})
	})

	t.Run("add workload", func(t *testing.T) {
		// Add a WLE, we expect this to update
		createConfigs([]*config.Config{wle}, store, t)

		instances := []*WorkloadServiceInstance{
			makeWorkloadEntryInstanceWithServiceAccount(selectorDNS, "wl", []string{"postman-echo.com"}, 444,
				selectorDNS.Spec.(*networking.ServiceEntry).Ports[0],
				map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selectorDNS, "wl", []string{"postman-echo.com"}, 445,
				selectorDNS.Spec.(*networking.ServiceEntry).Ports[1],
				map[string]string{"app": "wle"}, "default"),
		}
		expectProxyInstances(t, sd, instances, []string{"postman-echo.com"})
		expectServiceInstances(t, sd, selectorDNS, 0, instances)
		expectEvents(
			t, events,
			Event{Type: "eds", ID: "selector.com", Namespace: selectorDNS.Namespace},
			Event{Type: "xds", ID: "selector.com"},
			Event{Type: "proxy", ID: "postman-echo.com"},
		)
	})

	t.Run("full push for new instance", func(t *testing.T) {
		callInstanceHandlers([]*model.WorkloadInstance{fi1}, sd, model.EventAdd, t)
		instances := []*WorkloadServiceInstance{
			makeInstanceWithServiceAccount(selectorDNS, "additional-name", []string{"4.4.4.4"}, 444,
				selectorDNS.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeInstanceWithServiceAccount(selectorDNS, "additional-name", []string{"4.4.4.4"}, 445,
				selectorDNS.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selectorDNS, "wl", []string{"postman-echo.com"}, 444,
				selectorDNS.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selectorDNS, "wl", []string{"postman-echo.com"}, 445,
				selectorDNS.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
		}

		expectProxyInstances(t, sd, instances[:2], []string{"4.4.4.4"})
		expectProxyInstances(t, sd, instances[2:], []string{"postman-echo.com"})
		expectServiceInstances(t, sd, selectorDNS, 0, instances)
		expectEvents(t, events,
			Event{Type: "eds", ID: "selector.com", Namespace: selectorDNS.Namespace, EndpointCount: len(instances)},
			Event{Type: "xds", ID: "selector.com"},
			Event{Type: "proxy", ID: "4.4.4.4"})
	})

	t.Run("full push for another new workload instance", func(t *testing.T) {
		callInstanceHandlers([]*model.WorkloadInstance{fi2}, sd, model.EventAdd, t)
		expectEvents(t, events,
			Event{Type: "eds", ID: "selector.com", Namespace: selectorDNS.Namespace, EndpointCount: 6},
			Event{Type: "xds", ID: "selector.com"},
			Event{Type: "proxy", ID: "2.2.2.2"})
	})

	t.Run("full push for new instance with multiple addresses", func(t *testing.T) {
		callInstanceHandlers([]*model.WorkloadInstance{fiwithmulAddrs}, sd, model.EventAdd, t)
		expectEvents(t, events,
			Event{Type: "eds", ID: "selector.com", Namespace: selectorDNS.Namespace, EndpointCount: 8},
			Event{Type: "xds", ID: "selector.com"},
			Event{Type: "proxy", ID: "3.3.3.3"})
	})

	t.Run("full push on delete workload instance", func(t *testing.T) {
		callInstanceHandlers([]*model.WorkloadInstance{fi1}, sd, model.EventDelete, t)
		instances := []*WorkloadServiceInstance{
			makeInstanceWithServiceAccount(selectorDNS, "another-name", []string{"2.2.2.2"}, 444,
				selectorDNS.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeInstanceWithServiceAccount(selectorDNS, "another-name", []string{"2.2.2.2"}, 445,
				selectorDNS.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
			makeInstanceWithServiceAccount(selectorDNS, "additional-name-with-mulAddrs", []string{"3.3.3.3", "2001:1::1"}, 444,
				selectorDNS.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeInstanceWithServiceAccount(selectorDNS, "additional-name-with-mulAddrs", []string{"3.3.3.3", "2001:1::1"}, 445,
				selectorDNS.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selectorDNS, "wl", []string{"postman-echo.com"}, 444,
				selectorDNS.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selectorDNS, "wl", []string{"postman-echo.com"}, 445,
				selectorDNS.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
		}

		expectProxyInstances(t, sd, instances[:2], []string{"2.2.2.2"})
		expectProxyInstances(t, sd, instances[2:4], []string{"3.3.3.3", "2001:1::1"})
		expectProxyInstances(t, sd, instances[4:], []string{"postman-echo.com"})
		expectServiceInstances(t, sd, selectorDNS, 0, instances)

		expectEvents(t, events,
			Event{Type: "eds", ID: "selector.com", Namespace: selectorDNS.Namespace, EndpointCount: len(instances)},
			Event{Type: "xds", ID: "selector.com"})
	})

	t.Run("full push on delete workload instance with multiple addresses", func(t *testing.T) {
		callInstanceHandlers([]*model.WorkloadInstance{fiwithmulAddrs}, sd, model.EventDelete, t)
		instances := []*WorkloadServiceInstance{
			makeInstanceWithServiceAccount(selectorDNS, "another-name", []string{"2.2.2.2"}, 444,
				selectorDNS.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeInstanceWithServiceAccount(selectorDNS, "another-name", []string{"2.2.2.2"}, 445,
				selectorDNS.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selectorDNS, "wl", []string{"postman-echo.com"}, 444,
				selectorDNS.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeWorkloadEntryInstanceWithServiceAccount(selectorDNS, "wl", []string{"postman-echo.com"}, 445,
				selectorDNS.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
		}

		expectProxyInstances(t, sd, instances[:2], []string{"2.2.2.2"})
		expectProxyInstances(t, sd, instances[2:], []string{"postman-echo.com"})
		expectServiceInstances(t, sd, selectorDNS, 0, instances)

		expectEvents(t, events,
			Event{Type: "eds", ID: "selector.com", Namespace: selectorDNS.Namespace, EndpointCount: len(instances)},
			Event{Type: "xds", ID: "selector.com"})
	})
}

func TestServiceDiscoveryWorkloadInstance(t *testing.T) {
	store, sd, events := initServiceDiscovery(t)

	// Setup a couple of workload instances for test. These will be selected by the `selector` SE
	fi1 := &model.WorkloadInstance{
		Name:      selector.Name,
		Namespace: selector.Namespace,
		Endpoint: &model.IstioEndpoint{
			Addresses:      []string{"2.2.2.2"},
			Labels:         map[string]string{"app": "wle"},
			ServiceAccount: genTestSpiffe(selector.Name, "default"),
			TLSMode:        model.IstioMutualTLSModeLabel,
		},
	}

	fi2 := &model.WorkloadInstance{
		Name:      "some-other-name",
		Namespace: selector.Namespace,
		Endpoint: &model.IstioEndpoint{
			Addresses:      []string{"3.3.3.3"},
			Labels:         map[string]string{"app": "wle"},
			ServiceAccount: genTestSpiffe(selector.Name, "default"),
			TLSMode:        model.IstioMutualTLSModeLabel,
		},
	}

	fi3 := &model.WorkloadInstance{
		Name:      "another-name",
		Namespace: dnsSelector.Namespace,
		Endpoint: &model.IstioEndpoint{
			Addresses:      []string{"2.2.2.2"},
			Labels:         map[string]string{"app": "dns-wle"},
			ServiceAccount: genTestSpiffe(dnsSelector.Name, "default"),
			TLSMode:        model.IstioMutualTLSModeLabel,
		},
	}

	fi4 := &model.WorkloadInstance{
		Name:      "workload-with-muladdrs",
		Namespace: selector.Namespace,
		Endpoint: &model.IstioEndpoint{
			Addresses:      []string{"4.4.4.4", "2001:1::1"},
			Labels:         map[string]string{"app": "wle"},
			ServiceAccount: genTestSpiffe(selector.Name, "default"),
			TLSMode:        model.IstioMutualTLSModeLabel,
		},
	}

	t.Run("service entry", func(t *testing.T) {
		// Add just the ServiceEntry with selector. We should see no instances
		createConfigs([]*config.Config{selector}, store, t)
		instances := []*WorkloadServiceInstance{}
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		expectServiceInstances(t, sd, selector, 0, instances)
		expectEvents(t, events,
			Event{Type: "service", ID: "selector.com", Namespace: selector.Namespace},
			Event{Type: "xds", ID: "selector.com"})
	})

	t.Run("add another service entry", func(t *testing.T) {
		createConfigs([]*config.Config{dnsSelector}, store, t)
		instances := []*WorkloadServiceInstance{}
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		expectServiceInstances(t, sd, dnsSelector, 0, instances)
		expectEvents(t, events,
			Event{Type: "service", ID: "dns.selector.com", Namespace: dnsSelector.Namespace},
			Event{Type: "xds", ID: "dns.selector.com"})
	})

	t.Run("add workload instance", func(t *testing.T) {
		// Add a workload instance, we expect this to update
		callInstanceHandlers([]*model.WorkloadInstance{fi1}, sd, model.EventAdd, t)
		instances := []*WorkloadServiceInstance{
			makeInstanceWithServiceAccount(selector, "selector", []string{"2.2.2.2"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeInstanceWithServiceAccount(selector, "selector", []string{"2.2.2.2"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
		}
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		expectServiceInstances(t, sd, selector, 0, instances)
		expectEvents(t, events,
			Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 2},
			Event{Type: "proxy", ID: "2.2.2.2"})
	})

	t.Run("another workload instance", func(t *testing.T) {
		// Add a different instance
		callInstanceHandlers([]*model.WorkloadInstance{fi2}, sd, model.EventAdd, t)
		instances := []*WorkloadServiceInstance{
			makeInstanceWithServiceAccount(selector, "selector", []string{"2.2.2.2"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeInstanceWithServiceAccount(selector, "selector", []string{"2.2.2.2"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
		}
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		instances = append(instances,
			makeInstanceWithServiceAccount(selector, "some-other-name", []string{"3.3.3.3"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeInstanceWithServiceAccount(selector, "some-other-name", []string{"3.3.3.3"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"))
		expectServiceInstances(t, sd, selector, 0, instances)
		expectEvents(t, events,
			Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 4},
			Event{Type: "proxy", ID: "3.3.3.3"})
	})

	t.Run("add workload instance with multiple addresses", func(t *testing.T) {
		// Add a workload instance, we expect this to update
		callInstanceHandlers([]*model.WorkloadInstance{fi4}, sd, model.EventAdd, t)
		instances := []*WorkloadServiceInstance{
			makeInstanceWithServiceAccount(selector, "selector", []string{"2.2.2.2"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeInstanceWithServiceAccount(selector, "selector", []string{"2.2.2.2"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
			makeInstanceWithServiceAccount(selector, "some-other-name", []string{"3.3.3.3"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeInstanceWithServiceAccount(selector, "some-other-name", []string{"3.3.3.3"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
			makeInstanceWithServiceAccount(selector, "workload-with-muladdrs", []string{"4.4.4.4", "2001:1::1"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeInstanceWithServiceAccount(selector, "workload-with-muladdrs", []string{"4.4.4.4", "2001:1::1"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
		}
		expectProxyInstances(t, sd, instances[:2], []string{"2.2.2.2"})
		expectProxyInstances(t, sd, instances[2:4], []string{"3.3.3.3"})
		expectProxyInstances(t, sd, instances[4:], []string{"4.4.4.4", "2001:1::1"})
		expectServiceInstances(t, sd, selector, 0, instances)
		expectEvents(t, events,
			Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 6},
			Event{Type: "proxy", ID: "4.4.4.4"})
	})

	t.Run("delete workload instance", func(t *testing.T) {
		// Delete the instances, it should be gone
		callInstanceHandlers([]*model.WorkloadInstance{fi2}, sd, model.EventDelete, t)
		instances := []*WorkloadServiceInstance{
			makeInstanceWithServiceAccount(selector, "selector", []string{"2.2.2.2"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeInstanceWithServiceAccount(selector, "selector", []string{"2.2.2.2"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
			makeInstanceWithServiceAccount(selector, "workload-with-muladdrs", []string{"4.4.4.4", "2001:1::1"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeInstanceWithServiceAccount(selector, "workload-with-muladdrs", []string{"4.4.4.4", "2001:1::1"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
		}
		expectProxyInstances(t, sd, instances[:2], []string{"2.2.2.2"})
		expectProxyInstances(t, sd, instances[2:], []string{"4.4.4.4", "2001:1::1"})
		expectServiceInstances(t, sd, selector, 0, instances)
		expectEvents(t, events, Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 4})

		// Delete the instance with multiple addresses, it should be gone
		callInstanceHandlers([]*model.WorkloadInstance{fi4}, sd, model.EventDelete, t)
		instances = []*WorkloadServiceInstance{
			makeInstanceWithServiceAccount(selector, "selector", []string{"2.2.2.2"}, 444,
				selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
			makeInstanceWithServiceAccount(selector, "selector", []string{"2.2.2.2"}, 445,
				selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
		}
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		expectServiceInstances(t, sd, selector, 0, instances)
		expectEvents(t, events, Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 2})

		// Validate we have exactly 1 instance for selector host in outputs
		countForSelector := 0
		for _, si := range sd.outputs.ServiceInstances.List() {
			if si.Service.Attributes.Namespace == selector.Namespace && string(si.Service.Hostname) == "selector.com" {
				countForSelector++
			}
		}
		if countForSelector != 2 {
			t.Fatalf("service instances count mismatch for selector.com, expect 2, got %d", countForSelector)
		}

		// The following sections mimic this scenario:
		// f1 starts terminating, f3 picks up the IP, f3 delete event (pod
		// not ready yet) comes before f1
		//
		// Delete f3 event
		callInstanceHandlers([]*model.WorkloadInstance{fi3}, sd, model.EventDelete, t)
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		expectServiceInstances(t, sd, selector, 0, instances)

		// Delete f1 event
		callInstanceHandlers([]*model.WorkloadInstance{fi1}, sd, model.EventDelete, t)
		instances = []*WorkloadServiceInstance{}
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		expectServiceInstances(t, sd, selector, 0, instances)
		expectEvents(t, events, Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 0})

		// After deletions, ensure we have zero instances for selector host
		countForSelector = 0
		for _, si := range sd.outputs.ServiceInstances.List() {
			if si.Service.Attributes.Namespace == selector.Namespace && string(si.Service.Hostname) == "selector.com" {
				countForSelector++
			}
		}
		if countForSelector != 0 {
			t.Fatalf("service instances count mismatch for selector.com, expect 0, got %d", countForSelector)
		}

		// Add f3 event
		callInstanceHandlers([]*model.WorkloadInstance{fi3}, sd, model.EventAdd, t)
		instances = []*WorkloadServiceInstance{
			makeInstanceWithServiceAccount(dnsSelector, "another-name", []string{"2.2.2.2"}, 444,
				dnsSelector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "dns-wle"}, "default"),
			makeInstanceWithServiceAccount(dnsSelector, "another-name", []string{"2.2.2.2"}, 445,
				dnsSelector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "dns-wle"}, "default"),
		}
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		expectServiceInstances(t, sd, dnsSelector, 0, instances)
		expectEvents(
			t, events,
			Event{Type: "eds", ID: "dns.selector.com", Namespace: dnsSelector.Namespace, EndpointCount: 2},
			Event{Type: "xds", ID: "dns.selector.com"},
			Event{Type: "proxy", ID: "2.2.2.2"},
		)
	})
}

func TestServiceDiscoveryWorkloadInstanceChangeLabel(t *testing.T) {
	store, sd, events := initServiceDiscovery(t)

	type expectedProxyInstances struct {
		instancesWithSA []*WorkloadServiceInstance
		address         string
	}

	type testWorkloadInstance struct {
		name                   string
		namespace              string
		address                string
		labels                 map[string]string
		serviceAccount         string
		tlsmode                string
		expectedProxyInstances []expectedProxyInstances
		expectProxyUpdate      bool
	}

	t.Run("service entry", func(t *testing.T) {
		// Add just the ServiceEntry with selector. We should see no instances
		createConfigs([]*config.Config{selector}, store, t)
		instances := []*WorkloadServiceInstance{}
		expectProxyInstances(t, sd, instances, []string{"2.2.2.2"})
		expectServiceInstances(t, sd, selector, 0, instances)
		expectEvents(t, events,
			Event{Type: "service", ID: "selector.com", Namespace: selector.Namespace},
			Event{Type: "xds"})
	})

	cases := []struct {
		name      string
		instances []testWorkloadInstance
	}{
		{
			name: "change label removing all 0",
			instances: []testWorkloadInstance{
				{
					name:              selector.Name,
					namespace:         selector.Namespace,
					address:           "2.2.2.2",
					labels:            map[string]string{"app": "wle"},
					expectProxyUpdate: true,
					serviceAccount:    "default",
					tlsmode:           model.IstioMutualTLSModeLabel,
					expectedProxyInstances: []expectedProxyInstances{
						{
							instancesWithSA: []*WorkloadServiceInstance{
								makeInstanceWithServiceAccount(selector,
									selector.Name,
									[]string{"2.2.2.2"}, 444,
									selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
								makeInstanceWithServiceAccount(selector,
									selector.Name,
									[]string{"2.2.2.2"}, 445,
									selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
							},
							address: "2.2.2.2",
						},
					},
				},
				{
					name:              selector.Name,
					namespace:         selector.Namespace,
					address:           "2.2.2.2",
					labels:            map[string]string{"app": "wle2"},
					expectProxyUpdate: true, // relabeled workload still exists, but no longer matches selector.com
					serviceAccount:    "default",
					tlsmode:           model.IstioMutualTLSModeLabel,
					expectedProxyInstances: []expectedProxyInstances{
						{
							instancesWithSA: []*WorkloadServiceInstance{}, // The instance labels don't match the se anymore, so adding this wi removes 2 instances
							address:         "2.2.2.2",
						},
					},
				},
			},
		},
		{
			name: "change label removing all 1",
			instances: []testWorkloadInstance{
				{
					name:              selector.Name,
					namespace:         selector.Namespace,
					address:           "2.2.2.2",
					labels:            map[string]string{"app": "wle"},
					expectProxyUpdate: true,
					serviceAccount:    "default",
					tlsmode:           model.IstioMutualTLSModeLabel,
					expectedProxyInstances: []expectedProxyInstances{
						{
							instancesWithSA: []*WorkloadServiceInstance{
								makeInstanceWithServiceAccount(selector,
									selector.Name,
									[]string{"2.2.2.2"}, 444,
									selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
								makeInstanceWithServiceAccount(selector,
									selector.Name,
									[]string{"2.2.2.2"}, 445,
									selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
							},
							address: "2.2.2.2",
						},
					},
				},
				{
					name:              "another-name",
					namespace:         selector.Namespace,
					address:           "3.3.3.3",
					labels:            map[string]string{"app": "wle"},
					expectProxyUpdate: true,
					serviceAccount:    "default",
					tlsmode:           model.IstioMutualTLSModeLabel,
					expectedProxyInstances: []expectedProxyInstances{
						{
							instancesWithSA: []*WorkloadServiceInstance{
								makeInstanceWithServiceAccount(selector,
									selector.Name,
									[]string{"2.2.2.2"}, 444,
									selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
								makeInstanceWithServiceAccount(selector,
									selector.Name,
									[]string{"2.2.2.2"}, 445,
									selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
							},
							address: "2.2.2.2",
						},
						{
							instancesWithSA: []*WorkloadServiceInstance{
								makeInstanceWithServiceAccount(selector,
									"another-name",
									[]string{"3.3.3.3"}, 444,
									selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
								makeInstanceWithServiceAccount(selector,
									"another-name",
									[]string{"3.3.3.3"}, 445,
									selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
							},
							address: "3.3.3.3",
						},
					},
				},
				{
					name:              selector.Name,
					namespace:         selector.Namespace,
					address:           "2.2.2.2",
					labels:            map[string]string{"app": "wle2"},
					expectProxyUpdate: true, // relabeled workload still exists, but no longer matches selector.com
					serviceAccount:    "default",
					tlsmode:           model.IstioMutualTLSModeLabel,
					expectedProxyInstances: []expectedProxyInstances{
						{
							instancesWithSA: []*WorkloadServiceInstance{
								makeInstanceWithServiceAccount(selector,
									"another-name",
									[]string{"3.3.3.3"}, 444,
									selector.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"app": "wle"}, "default"),
								makeInstanceWithServiceAccount(selector,
									"another-name",
									[]string{"3.3.3.3"}, 445,
									selector.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"app": "wle"}, "default"),
							},
							address: "3.3.3.3",
						},
					},
				},
			},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			for _, instance := range testCase.instances {

				wi := &model.WorkloadInstance{
					Name:      instance.name,
					Namespace: instance.namespace,
					Endpoint: &model.IstioEndpoint{
						Addresses:      []string{instance.address},
						Labels:         instance.labels,
						ServiceAccount: genTestSpiffe(selector.Name, instance.serviceAccount),
						TLSMode:        instance.tlsmode,
					},
				}

				callInstanceHandlers([]*model.WorkloadInstance{wi}, sd, model.EventAdd, t)

				totalInstances := []*WorkloadServiceInstance{}
				for _, expectedProxyInstance := range instance.expectedProxyInstances {
					expectProxyInstances(t, sd, expectedProxyInstance.instancesWithSA, []string{expectedProxyInstance.address})
					totalInstances = append(totalInstances, expectedProxyInstance.instancesWithSA...)
				}

				expectServiceInstances(t, sd, selector, 0, totalInstances)
				wantEvents := []Event{{
					Type: "eds", ID: selector.Spec.(*networking.ServiceEntry).Hosts[0],
					Namespace: selector.Namespace, EndpointCount: len(totalInstances),
				}}
				if instance.expectProxyUpdate {
					wantEvents = append(wantEvents, Event{Type: "proxy", ID: instance.address})
				}
				expectEvents(t, events, wantEvents...)
			}
		})
	}
}

func TestWorkloadInstanceSameNameDifferentKinds(t *testing.T) {
	for _, source := range []string{"config", "external"} {
		t.Run(source, func(t *testing.T) {
			store, sd, _ := initServiceDiscovery(t)
			createConfigs([]*config.Config{selector}, store, t)
			pod := &model.WorkloadInstance{
				Name: "shared", Namespace: selector.Namespace, Kind: model.PodKind,
				Endpoint: &model.IstioEndpoint{
					Addresses: []string{"2.2.2.2"},
					Labels:    map[string]string{"app": "wle"},
				},
			}
			wle := pod.DeepCopy()
			wle.Kind = model.WorkloadEntryKind
			wle.Endpoint.Addresses = []string{"3.3.3.3"}
			updateWLE := func(event model.Event) {
				t.Helper()
				if source == "external" {
					sd.WorkloadInstanceHandler(testWorkloadUID(wle), event)
					return
				}
				cfg := createWorkloadEntry(wle.Name, wle.Namespace, &networking.WorkloadEntry{
					Address: wle.Endpoint.Addresses[0], Labels: wle.Endpoint.Labels,
				})
				if event == model.EventDelete {
					deleteConfigs([]*config.Config{cfg}, store, t)
				} else {
					createConfigs([]*config.Config{cfg}, store, t)
				}
			}
			svc := convertServices(*selector, nil, false)[0]
			expectAddresses := func(want ...string) {
				t.Helper()
				assert.EventuallyEqual(t, func() []string {
					endpoints := GetEndpointsForPort(svc, sd.XdsUpdater.(*xdsfake.Updater).Delegate.(*model.FakeEndpointIndexUpdater).Index, svc.Ports[0].Port)
					return slices.Sort(slices.Map(endpoints, func(ep *model.IstioEndpoint) string {
						return ep.FirstAddressOrNil()
					}))
				}, want)
			}

			sd.WorkloadInstanceHandler(testWorkloadUID(pod), model.EventAdd)
			expectAddresses("2.2.2.2")
			updateWLE(model.EventAdd)
			expectAddresses("2.2.2.2", "3.3.3.3")

			pod = pod.DeepCopy()
			pod.Endpoint.Addresses = []string{"2.2.2.3"}
			sd.WorkloadInstanceHandler(testWorkloadUID(pod), model.EventUpdate)
			expectAddresses("2.2.2.3", "3.3.3.3")
			wle = wle.DeepCopy()
			wle.Endpoint.Addresses = []string{"3.3.3.4"}
			updateWLE(model.EventUpdate)
			expectAddresses("2.2.2.3", "3.3.3.4")

			sd.WorkloadInstanceHandler(testWorkloadUID(pod), model.EventDelete)
			expectAddresses("3.3.3.4")
			sd.WorkloadInstanceHandler(testWorkloadUID(pod), model.EventAdd)
			expectAddresses("2.2.2.3", "3.3.3.4")
			updateWLE(model.EventDelete)
			expectAddresses("2.2.2.3")
		})
	}
}

func TestServiceEntrySameNamedPodsInDifferentClusters(t *testing.T) {
	store, sd, events := initServiceDiscovery(t)
	createConfigs([]*config.Config{selector}, store, t)
	expectEvents(t, events, Event{Type: "service", ID: "selector.com"}, Event{Type: "xds", ID: "selector.com"})
	svc := convertServices(*selector, nil, false)[0]

	first := &model.WorkloadInstance{
		Name: "shared-0", Namespace: selector.Namespace, Kind: model.PodKind,
		Endpoint: &model.IstioEndpoint{
			Locality:  model.Locality{ClusterID: "first"},
			Addresses: []string{"2.2.2.2"},
			Labels:    map[string]string{"app": "wle"},
		},
	}
	second := first.DeepCopy()
	second.Endpoint.Locality.ClusterID = "second"
	second.Endpoint.Addresses = []string{"3.3.3.3"}

	expectAddresses := func(want ...string) {
		t.Helper()
		assert.EventuallyEqual(t, func() []string {
			index := sd.XdsUpdater.(*xdsfake.Updater).Delegate.(*model.FakeEndpointIndexUpdater).Index
			endpoints := GetEndpointsForPort(svc, index, svc.Ports[0].Port)
			return slices.Sort(slices.Map(endpoints, func(ep *model.IstioEndpoint) string {
				return ep.FirstAddressOrNil()
			}))
		}, want)
	}

	sd.WorkloadInstanceHandler(testWorkloadUID(first), model.EventAdd)
	expectEvents(t, events, Event{Type: "eds", ID: "selector.com", EndpointCount: 2}, Event{Type: "proxy", ID: "2.2.2.2", Cluster: "first"})
	expectAddresses("2.2.2.2")
	sd.WorkloadInstanceHandler(testWorkloadUID(second), model.EventAdd)
	expectEvents(t, events, Event{Type: "eds", ID: "selector.com", EndpointCount: 4}, Event{Type: "proxy", ID: "3.3.3.3", Cluster: "second"})
	expectAddresses("2.2.2.2", "3.3.3.3")

	second = second.DeepCopy()
	second.Endpoint.Addresses = []string{"3.3.3.4"}
	sd.WorkloadInstanceHandler(testWorkloadUID(second), model.EventUpdate)
	expectEvents(t, events,
		Event{Type: "eds", ID: "selector.com", EndpointCount: 4},
		Event{Type: "proxy", ID: "3.3.3.3", Cluster: "second"},
		Event{Type: "proxy", ID: "3.3.3.4", Cluster: "second"},
	)
	expectAddresses("2.2.2.2", "3.3.3.4")

	sd.WorkloadInstanceHandler(testWorkloadUID(first), model.EventDelete)
	expectEvents(t, events, Event{Type: "eds", ID: "selector.com", EndpointCount: 2})
	events.AssertEmpty(t, 100*time.Millisecond)
	expectAddresses("3.3.3.4")
	sd.WorkloadInstanceHandler(testWorkloadUID(first), model.EventAdd)
	expectEvents(t, events, Event{Type: "eds", ID: "selector.com", EndpointCount: 4}, Event{Type: "proxy", ID: "2.2.2.2", Cluster: "first"})
	expectAddresses("2.2.2.2", "3.3.3.4")
	relabelled := first.DeepCopy()
	relabelled.Endpoint.Labels = map[string]string{"app": "other"}
	sd.WorkloadInstanceHandler(testWorkloadUID(relabelled), model.EventUpdate)
	expectEvents(t, events, Event{Type: "eds", ID: "selector.com", EndpointCount: 2}, Event{Type: "proxy", ID: "2.2.2.2", Cluster: "first"})
	events.AssertEmpty(t, 100*time.Millisecond)
	expectAddresses("3.3.3.4")
	sd.WorkloadInstanceHandler(testWorkloadUID(first), model.EventUpdate)
	expectEvents(t, events, Event{Type: "eds", ID: "selector.com", EndpointCount: 4}, Event{Type: "proxy", ID: "2.2.2.2", Cluster: "first"})

	sd.WorkloadInstanceHandler(testWorkloadUID(second), model.EventDelete)
	expectAddresses("2.2.2.2")

	withoutCluster := first.DeepCopy()
	withoutCluster.Endpoint.Locality.ClusterID = ""
	withoutCluster.Endpoint.Addresses = []string{"4.4.4.4"}
	sd.WorkloadInstanceHandler(testWorkloadUID(withoutCluster), model.EventAdd)
	expectAddresses("2.2.2.2", "4.4.4.4")
	sd.WorkloadInstanceHandler(testWorkloadUID(withoutCluster), model.EventDelete)
	expectAddresses("2.2.2.2")
}

func TestServiceEntrySameNamedWorkloadEntriesInDifferentClusters(t *testing.T) {
	store, sd, _ := initServiceDiscoveryWithOpts(t, false, WithClusterID("local"))
	remoteStore, remote, _ := initServiceDiscoveryWithOpts(t, true, WithClusterID("remote"))
	remote.AppendWorkloadHandler(sd.WorkloadInstanceHandler)

	createConfigs([]*config.Config{selector}, store, t)
	svc := convertServices(*selector, nil, false)[0]
	expectAddresses := func(want ...string) {
		t.Helper()
		assert.EventuallyEqual(t, func() []string {
			index := sd.XdsUpdater.(*xdsfake.Updater).Delegate.(*model.FakeEndpointIndexUpdater).Index
			endpoints := GetEndpointsForPort(svc, index, svc.Ports[0].Port)
			return slices.Sort(slices.Map(endpoints, func(ep *model.IstioEndpoint) string {
				return ep.FirstAddressOrNil()
			}))
		}, want)
	}
	entry := func(address string) *config.Config {
		return createWorkloadEntry("shared-vm", selector.Namespace, &networking.WorkloadEntry{
			Address: address,
			Labels:  map[string]string{"app": "wle"},
		})
	}
	local := entry("2.2.2.2")
	remoteEntry := entry("3.3.3.3")
	createConfigs([]*config.Config{local}, store, t)
	expectAddresses("2.2.2.2")
	createConfigs([]*config.Config{remoteEntry}, remoteStore, t)
	expectAddresses("2.2.2.2", "3.3.3.3")
	remoteEntry = entry("3.3.3.4")
	createConfigs([]*config.Config{remoteEntry}, remoteStore, t)
	expectAddresses("2.2.2.2", "3.3.3.4")
	assert.NoError(t, remoteStore.Delete(gvk.WorkloadEntry, remoteEntry.Name, remoteEntry.Namespace, nil))
	expectAddresses("2.2.2.2")
	createConfigs([]*config.Config{remoteEntry}, remoteStore, t)
	expectAddresses("2.2.2.2", "3.3.3.4")
	deleteConfigs([]*config.Config{local}, store, t)
	expectAddresses("3.3.3.4")
	createConfigs([]*config.Config{local}, store, t)
	expectAddresses("2.2.2.2", "3.3.3.4")
}

func TestServiceEntryProxyLookupsByCluster(t *testing.T) {
	store, sd, _ := initServiceDiscovery(t)
	createConfigs([]*config.Config{selector}, store, t)
	for _, id := range []cluster.ID{"first", "second"} {
		target := uint32(1111)
		if id == "second" {
			target = 2222
		}
		wi := &model.WorkloadInstance{
			UID:  model.WorkloadInstanceUID(model.PodKind, id, selector.Namespace, "shared"),
			Kind: model.PodKind, Name: "shared", Namespace: selector.Namespace,
			Endpoint: &model.IstioEndpoint{
				Addresses: []string{"2.2.2.2"},
				Labels:    map[string]string{"app": "wle", "source": id.String()},
				Locality:  model.Locality{ClusterID: id},
			},
			PortMap: map[string]uint32{"tcp-444": target},
		}
		sd.WorkloadInstanceHandler(wi, model.EventAdd)
	}
	for _, tc := range []struct {
		id   cluster.ID
		port uint32
	}{{"first", 1111}, {"second", 2222}} {
		proxy := &model.Proxy{IPAddresses: []string{"2.2.2.2"}, Metadata: &model.NodeMetadata{Namespace: selector.Namespace, ClusterID: tc.id}}
		assert.EventuallyEqual(t, func() []uint32 {
			return slices.Sort(slices.Map(sd.GetProxyServiceTargets(proxy), func(s model.ServiceTarget) uint32 { return s.Port.TargetPort }))
		}, []uint32{445, tc.port})
		assert.EventuallyEqual(t, func() string { return sd.GetProxyWorkloadLabels(proxy)["source"] }, tc.id.String())
	}
	proxy := &model.Proxy{IPAddresses: []string{"2.2.2.2"}, Metadata: &model.NodeMetadata{Namespace: selector.Namespace, ClusterID: "third"}}
	assert.Equal(t, len(sd.GetProxyServiceTargets(proxy)), 0)
	assert.Equal(t, sd.GetProxyWorkloadLabels(proxy), nil)
	proxy.Metadata.ClusterID = ""
	assert.EventuallyEqual(t, func() int { return len(sd.GetProxyServiceTargets(proxy)) }, 4)
}

// A pod reaches this registry only after its proxy connected and snapshotted ServiceTargets from an
// empty membership. Nothing else recomputes that snapshot, so the registry must push the pod's own
// proxy once the pod starts backing a ServiceEntry.
func TestPodEndpointForcesOwnProxyPush(t *testing.T) {
	store, sd, events := initServiceDiscovery(t)

	createConfigs([]*config.Config{selector}, store, t)
	expectEvents(t, events,
		Event{Type: "service", ID: "selector.com", Namespace: selector.Namespace},
		Event{Type: "xds", ID: "selector.com"})

	pod := &model.WorkloadInstance{
		Name:      "pod-1",
		Namespace: selector.Namespace,
		Kind:      model.PodKind,
		Endpoint: &model.IstioEndpoint{
			Addresses: []string{"2.2.2.2"},
			Labels:    map[string]string{"app": "wle"},
		},
	}
	proxy := &model.Proxy{IPAddresses: []string{"2.2.2.2"}, Metadata: &model.NodeMetadata{}}

	// The state a proxy connecting before its pod is Ready would snapshot.
	if targets := sd.GetProxyServiceTargets(proxy); len(targets) != 0 {
		t.Fatalf("expected no service targets before the pod is registered, got %v", targets)
	}

	callInstanceHandlers([]*model.WorkloadInstance{pod}, sd, model.EventAdd, t)

	// The push must be requested for this pod's own proxy...
	expectEvents(t, events,
		Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 2},
		Event{Type: "proxy", ID: "2.2.2.2"})

	// ...and by then re-resolving must yield the hostname, since that is what the push
	// regenerates config from.
	targets := sd.GetProxyServiceTargets(proxy)
	if len(targets) != 2 {
		t.Fatalf("expected 2 service targets after the pod is registered, got %d: %v", len(targets), targets)
	}
	for _, target := range targets {
		if got := string(target.Service.Hostname); got != "selector.com" {
			t.Fatalf("expected target hostname selector.com, got %q", got)
		}
	}
}

// The push is scoped to pods, and a WorkloadEntry from a non-config cluster lands in
// ExternalWorkloads alongside them. model.PodKind is the zero value of workloadKind, so without the
// explicit Kind check the scoping would hold only by accident.
func TestWorkloadEntryEndpointPushesProxyOnce(t *testing.T) {
	store, sd, events := initServiceDiscovery(t)

	createConfigs([]*config.Config{selector}, store, t)
	expectEvents(t, events,
		Event{Type: "service", ID: "selector.com", Namespace: selector.Namespace},
		Event{Type: "xds", ID: "selector.com"})

	// Same shape as a pod-derived instance, but explicitly a WorkloadEntry.
	wle := &model.WorkloadInstance{
		Name:      "vm-1",
		Namespace: selector.Namespace,
		Kind:      model.WorkloadEntryKind,
		Endpoint: &model.IstioEndpoint{
			Addresses: []string{"2.2.2.2"},
			Labels:    map[string]string{"app": "wle"},
		},
	}
	callInstanceHandlers([]*model.WorkloadInstance{wle}, sd, model.EventAdd, t)

	proxy := &model.Proxy{IPAddresses: []string{"2.2.2.2"}, Metadata: &model.NodeMetadata{}}
	retry.UntilSuccessOrFail(t, func() error {
		if got := len(sd.GetProxyServiceTargets(proxy)); got != 2 {
			return fmt.Errorf("expected 2 service targets for the WorkloadEntry, got %d", got)
		}
		return nil
	}, retry.Timeout(5*time.Second))

	// The workload produces one instance per port, but its proxy is only pushed once.
	expectEvents(t, events,
		Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 2},
		Event{Type: "proxy", ID: "2.2.2.2"})
	select {
	case e := <-events.Events:
		t.Fatalf("expected no further events for a WorkloadEntry-derived instance, got %q/%v", e.Type, e.ID)
	case <-time.After(2 * time.Second):
	}
}

// Editing a ServiceEntry's WorkloadSelector so it no longer matches a WorkloadEntry it used to
// select must push that workload's own proxy, so it drops the stale ServiceTarget - the same as
// if the workload had been relabeled out from under the (unchanged) service.
func TestServiceEntrySelectorChangeForcesProxyPush(t *testing.T) {
	store, sd, events := initServiceDiscoveryWithOpts(t, false, WithClusterID("cluster-1"))

	createConfigs([]*config.Config{selector}, store, t)
	expectEvents(t, events,
		Event{Type: "service", ID: "selector.com", Namespace: selector.Namespace},
		Event{Type: "xds", ID: "selector.com"})

	wle := createWorkloadEntry("wl", selector.Name,
		&networking.WorkloadEntry{
			Address:        "2.2.2.2",
			Labels:         map[string]string{"app": "wle"},
			ServiceAccount: "default",
		})
	createConfigs([]*config.Config{wle}, store, t)
	expectEvents(t, events,
		Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 2},
		Event{Type: "proxy", ID: "2.2.2.2"})

	proxy := &model.Proxy{IPAddresses: []string{"2.2.2.2"}, Metadata: &model.NodeMetadata{}}
	retry.UntilSuccessOrFail(t, func() error {
		if got := len(sd.GetProxyServiceTargets(proxy)); got != 2 {
			return fmt.Errorf("expected 2 service targets before the selector change, got %d", got)
		}
		return nil
	}, retry.Timeout(5*time.Second))

	// The service is modified - not the workload - so that it no longer matches the WorkloadEntry.
	updated := selector.DeepCopy()
	updated.Spec.(*networking.ServiceEntry).WorkloadSelector.Labels = map[string]string{"app": "other"}
	createConfigs([]*config.Config{&updated}, store, t)

	// The WorkloadEntry still exists, so its own proxy is pushed to recompute its (now empty)
	// ServiceTargets for selector.com. The selector edit also changes Service.Attributes, which
	// triggers the usual config-update push for every proxy in the namespace.
	expectEvents(t, events,
		Event{Type: "service", ID: "selector.com", Namespace: selector.Namespace},
		Event{Type: "xds", ID: "selector.com"},
		Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 0},
		Event{Type: "proxy", ID: "2.2.2.2"})

	retry.UntilSuccessOrFail(t, func() error {
		if got := len(sd.GetProxyServiceTargets(proxy)); got != 0 {
			return fmt.Errorf("expected 0 service targets after the selector change, got %d", got)
		}
		return nil
	}, retry.Timeout(5*time.Second))
}

// Changing a selected WorkloadEntry's address keeps its instance UIDs, so the instances are updated
// rather than deleted and re-added. Its ServiceTargets still move from the old address to the new one,
// so the proxies at both addresses must be pushed.
func TestWorkloadEntryAddressChangeForcesProxyPush(t *testing.T) {
	store, sd, events := initServiceDiscovery(t)

	createConfigs([]*config.Config{selector}, store, t)
	expectEvents(t, events,
		Event{Type: "service", ID: "selector.com", Namespace: selector.Namespace},
		Event{Type: "xds", ID: "selector.com"})

	wle := createWorkloadEntry("wl", selector.Name,
		&networking.WorkloadEntry{
			Address:        "2.2.2.2",
			Labels:         map[string]string{"app": "wle"},
			ServiceAccount: "default",
		})
	createConfigs([]*config.Config{wle}, store, t)
	expectEvents(t, events,
		Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 2},
		Event{Type: "proxy", ID: "2.2.2.2"})

	moved := createWorkloadEntry("wl", selector.Name,
		&networking.WorkloadEntry{
			Address:        "3.3.3.3",
			Labels:         map[string]string{"app": "wle"},
			ServiceAccount: "default",
		})
	createConfigs([]*config.Config{moved}, store, t)
	expectEvents(t, events,
		Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 2},
		Event{Type: "proxy", ID: "2.2.2.2"},
		Event{Type: "proxy", ID: "3.3.3.3"})

	retry.UntilSuccessOrFail(t, func() error {
		oldProxy := &model.Proxy{IPAddresses: []string{"2.2.2.2"}, Metadata: &model.NodeMetadata{}}
		if got := len(sd.GetProxyServiceTargets(oldProxy)); got != 0 {
			return fmt.Errorf("expected 0 service targets at the old address, got %d", got)
		}
		newProxy := &model.Proxy{IPAddresses: []string{"3.3.3.3"}, Metadata: &model.NodeMetadata{}}
		if got := len(sd.GetProxyServiceTargets(newProxy)); got != 2 {
			return fmt.Errorf("expected 2 service targets at the new address, got %d", got)
		}
		return nil
	}, retry.Timeout(5*time.Second))
}

// Removing a workload entirely - rather than just unselecting it - must not push its own proxy:
// there is no useful recomputation left to trigger, since the workload (and its proxy connection,
// if any) is going away. Covers both a WorkloadEntry config deletion and an external (pod) deletion.
func TestWorkloadRemovalSkipsOwnProxyPush(t *testing.T) {
	t.Run("WorkloadEntry deleted", func(t *testing.T) {
		store, _, events := initServiceDiscovery(t)

		createConfigs([]*config.Config{selector}, store, t)
		expectEvents(t, events,
			Event{Type: "service", ID: "selector.com", Namespace: selector.Namespace},
			Event{Type: "xds", ID: "selector.com"})

		wle := createWorkloadEntry("wl", selector.Name,
			&networking.WorkloadEntry{
				Address:        "2.2.2.2",
				Labels:         map[string]string{"app": "wle"},
				ServiceAccount: "default",
			})
		createConfigs([]*config.Config{wle}, store, t)
		expectEvents(t, events,
			Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 2},
			Event{Type: "proxy", ID: "2.2.2.2"})

		deleteConfigs([]*config.Config{wle}, store, t)
		// Only the EDS teardown is expected - no proxy push, since the WorkloadEntry is gone, not
		// just unselected.
		expectEvents(t, events, Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 0})
	})

	t.Run("pod deleted", func(t *testing.T) {
		store, sd, events := initServiceDiscovery(t)

		createConfigs([]*config.Config{selector}, store, t)
		expectEvents(t, events,
			Event{Type: "service", ID: "selector.com", Namespace: selector.Namespace},
			Event{Type: "xds", ID: "selector.com"})

		pod := &model.WorkloadInstance{
			Name:      "pod-1",
			Namespace: selector.Namespace,
			Kind:      model.PodKind,
			Endpoint: &model.IstioEndpoint{
				Addresses: []string{"2.2.2.2"},
				Labels:    map[string]string{"app": "wle"},
			},
		}
		callInstanceHandlers([]*model.WorkloadInstance{pod}, sd, model.EventAdd, t)
		expectEvents(t, events,
			Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 2},
			Event{Type: "proxy", ID: "2.2.2.2"})

		callInstanceHandlers([]*model.WorkloadInstance{pod}, sd, model.EventDelete, t)
		expectEvents(t, events, Event{Type: "eds", ID: "selector.com", Namespace: selector.Namespace, EndpointCount: 0})
	})
}

func expectProxyInstances(t testing.TB, sd *Controller, expected []*WorkloadServiceInstance, ips []string) {
	t.Helper()
	expectProxyTargets(t, sd, slices.Map(expected, func(e *WorkloadServiceInstance) model.ServiceTarget {
		return model.ServiceTarget{
			Service: e.Service,
			Port: model.ServiceInstancePort{
				ServicePort: e.ServicePort,
				TargetPort:  e.Endpoint.EndpointPort,
			},
		}
	}), ips)
}

func expectProxyTargets(t testing.TB, sd *Controller, expected []model.ServiceTarget, ips []string) {
	t.Helper()
	// The system is eventually consistent, so add some retries
	retry.UntilSuccessOrFail(t, func() error {
		instances := sd.GetProxyServiceTargets(&model.Proxy{IPAddresses: ips, Metadata: &model.NodeMetadata{}})
		sortServiceTargets(instances)
		sortServiceTargets(expected)
		if err := compare(t, instances, expected); err != nil {
			return err
		}
		return nil
	}, retry.Converge(2), retry.Timeout(time.Second*5))
}

func expectEvents(t testing.TB, ch *xdsfake.Updater, events ...Event) {
	t.Helper()
	ch.StrictMatchOrFail(t, events...)
}

// Removing the instances may publish an empty endpoint set before the service key is deleted.
// Allow that optional EDS event, but still require all deletion notifications and config pushes.
func expectServiceDeletionEvents(t testing.TB, ch *xdsfake.Updater, hostname, namespace string, events ...Event) {
	t.Helper()
	allowEDS := true
	for len(events) > 0 {
		e := assert.ChannelHasItem(t, ch.Events)
		if allowEDS && e.Type == "eds" && e.ID == hostname && e.Namespace == namespace && len(e.Endpoints) == 0 {
			allowEDS = false
			continue
		}
		if e.Type == "service" && e.ID == hostname && e.Namespace == namespace {
			allowEDS = false
		}
		matched := false
		for i, want := range events {
			if e.Type == want.Type &&
				(want.ID == "" || e.ID == want.ID) &&
				(want.Namespace == "" || e.Namespace == want.Namespace) &&
				(want.EndpointCount == 0 || len(e.Endpoints) == want.EndpointCount) {
				events = slices.Delete(events, i)
				matched = true
				break
			}
		}
		if !matched {
			t.Fatalf("unexpected event %+v; waiting for %+v", e, events)
		}
	}
}

func expectServiceInstances(t testing.TB, sd *Controller, cfg *config.Config, port int, expected ...[]*WorkloadServiceInstance) {
	t.Helper()
	svcs := convertServices(*cfg, nil, false)
	if len(svcs) != len(expected) {
		t.Fatalf("got more services than expected: %v vs %v", len(svcs), len(expected))
	}
	expe := [][]*model.IstioEndpoint{}
	for _, o := range expected {
		res := []*model.IstioEndpoint{}
		for _, i := range o {
			res = append(res, i.Endpoint)
		}
		sortEndpoints(res)
		expe = append(expe, res)
	}
	// The system is eventually consistent, so add some retries
	retry.UntilSuccessOrFail(t, func() error {
		for i, svc := range svcs {
			endpoints := GetEndpointsForPort(svc, sd.XdsUpdater.(*xdsfake.Updater).Delegate.(*model.FakeEndpointIndexUpdater).Index, port)
			if endpoints == nil {
				endpoints = []*model.IstioEndpoint{} // To simplify tests a bit
			}
			sortEndpoints(endpoints)
			if err := compare(t, endpoints, expe[i]); err != nil {
				return fmt.Errorf("%s\n%s", jsonBytes(t, endpoints), jsonBytes(t, expe[i]))
			}
		}
		return nil
	}, retry.Converge(2), retry.Timeout(time.Second*1))
}

func TestServiceDiscoveryGetProxyServiceTargets(t *testing.T) {
	store, sd, _ := initServiceDiscovery(t)

	createConfigs([]*config.Config{httpStatic, tcpStatic}, store, t)

	expectProxyInstances(t, sd, []*WorkloadServiceInstance{
		makeInstance(httpStatic, "httpStatic", []string{"2.2.2.2"}, 7080, httpStatic.Spec.(*networking.ServiceEntry).Ports[0], nil, MTLS),
		makeInstance(httpStatic, "httpStatic", []string{"2.2.2.2"}, 18080, httpStatic.Spec.(*networking.ServiceEntry).Ports[1], nil, MTLS),
		makeInstance(tcpStatic, "tcpStatic", []string{"2.2.2.2"}, 444, tcpStatic.Spec.(*networking.ServiceEntry).Ports[0], nil, MTLS),
	}, []string{"2.2.2.2"})
}

// Keeping this test for legacy - but it never happens in real life.
func TestServiceDiscoveryInstances(t *testing.T) {
	store, sd, _ := initServiceDiscovery(t)

	createConfigs([]*config.Config{httpDNS, tcpStatic}, store, t)

	expectServiceInstances(t, sd, httpDNS, 0, []*WorkloadServiceInstance{
		makeInstance(httpDNS, "httpDNS-0", []string{"us.google.com"}, 7080, httpDNS.Spec.(*networking.ServiceEntry).Ports[0], nil, MTLS),
		makeInstance(httpDNS, "httpDNS-0", []string{"us.google.com"}, 18080, httpDNS.Spec.(*networking.ServiceEntry).Ports[1], nil, MTLS),
		makeInstance(httpDNS, "httpDNS-1", []string{"uk.google.com"}, 1080, httpDNS.Spec.(*networking.ServiceEntry).Ports[0], nil, MTLS),
		makeInstance(httpDNS, "httpDNS-1", []string{"uk.google.com"}, 8080, httpDNS.Spec.(*networking.ServiceEntry).Ports[1], nil, MTLS),
		makeInstance(httpDNS, "httpDNS-2", []string{"de.google.com"}, 80, httpDNS.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"foo": "bar"}, MTLS),
		makeInstance(httpDNS, "httpDNS-2", []string{"de.google.com"}, 8080, httpDNS.Spec.(*networking.ServiceEntry).Ports[1], map[string]string{"foo": "bar"}, MTLS),
	})
}

// Keeping this test for legacy - but it never happens in real life.
func TestServiceDiscoveryInstances1Port(t *testing.T) {
	store, sd, _ := initServiceDiscovery(t)

	createConfigs([]*config.Config{httpDNS, tcpStatic}, store, t)

	expectServiceInstances(t, sd, httpDNS, 80, []*WorkloadServiceInstance{
		makeInstance(httpDNS, "httpDNS-0", []string{"us.google.com"}, 7080, httpDNS.Spec.(*networking.ServiceEntry).Ports[0], nil, MTLS),
		makeInstance(httpDNS, "httpDNS-1", []string{"uk.google.com"}, 1080, httpDNS.Spec.(*networking.ServiceEntry).Ports[0], nil, MTLS),
		makeInstance(httpDNS, "httpDNS-2", []string{"de.google.com"}, 80, httpDNS.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"foo": "bar"}, MTLS),
	})
}

func TestNonServiceConfig(t *testing.T) {
	store, sd, _ := initServiceDiscovery(t)

	// Create a non-service configuration element. This should not affect the service registry at all.
	cfg := config.Config{
		Meta: config.Meta{
			GroupVersionKind:  gvk.DestinationRule,
			Name:              "fakeDestinationRule",
			Namespace:         "default",
			Domain:            "cluster.local",
			CreationTimestamp: GlobalTime,
		},
		Spec: &networking.DestinationRule{
			Host: "fakehost",
		},
	}
	_, err := store.Create(cfg)
	if err != nil {
		t.Errorf("error occurred crearting ServiceEntry config: %v", err)
	}

	// Now create some service entries and verify that it's added to the registry.
	createConfigs([]*config.Config{httpDNS, tcpStatic}, store, t)
	expectServiceInstances(t, sd, httpDNS, 80, []*WorkloadServiceInstance{
		makeInstance(httpDNS, "httpDNS-0", []string{"us.google.com"}, 7080, httpDNS.Spec.(*networking.ServiceEntry).Ports[0], nil, MTLS),
		makeInstance(httpDNS, "httpDNS-1", []string{"uk.google.com"}, 1080, httpDNS.Spec.(*networking.ServiceEntry).Ports[0], nil, MTLS),
		makeInstance(httpDNS, "httpDNS-2", []string{"de.google.com"}, 80, httpDNS.Spec.(*networking.ServiceEntry).Ports[0], map[string]string{"foo": "bar"}, MTLS),
	})
}

// nolint: lll
func TestServicesDiff(t *testing.T) {
	updatedHTTPDNS := &config.Config{
		Meta: config.Meta{
			GroupVersionKind:  gvk.ServiceEntry,
			Name:              "httpDNS",
			Namespace:         "httpDNS",
			CreationTimestamp: GlobalTime,
			Labels:            map[string]string{label.SecurityTlsMode.Name: model.IstioMutualTLSModeLabel},
		},
		Spec: &networking.ServiceEntry{
			Hosts: []string{"*.google.com", "*.mail.com"},
			Ports: []*networking.ServicePort{
				{Number: 80, Name: "http-port", Protocol: "http"},
				{Number: 8080, Name: "http-alt-port", Protocol: "http"},
			},
			Endpoints: []*networking.WorkloadEntry{
				{
					Address: "us.google.com",
					Ports:   map[string]uint32{"http-port": 7080, "http-alt-port": 18080},
					Labels:  map[string]string{label.SecurityTlsMode.Name: model.IstioMutualTLSModeLabel},
				},
				{
					Address: "uk.google.com",
					Ports:   map[string]uint32{"http-port": 1080},
					Labels:  map[string]string{label.SecurityTlsMode.Name: model.IstioMutualTLSModeLabel},
				},
				{
					Address: "de.google.com",
					Labels:  map[string]string{"foo": "bar", label.SecurityTlsMode.Name: model.IstioMutualTLSModeLabel},
				},
			},
			Location:   networking.ServiceEntry_MESH_EXTERNAL,
			Resolution: networking.ServiceEntry_DNS,
		},
	}

	updatedHTTPDNSPort := func() *config.Config {
		c := updatedHTTPDNS.DeepCopy()
		se := c.Spec.(*networking.ServiceEntry)
		var ports []*networking.ServicePort
		ports = append(ports, se.Ports...)
		ports = append(ports, &networking.ServicePort{Number: 9090, Name: "http-new-port", Protocol: "http"})
		se.Ports = ports
		return &c
	}()

	updatedEndpoint := func() *config.Config {
		c := updatedHTTPDNS.DeepCopy()
		se := c.Spec.(*networking.ServiceEntry)
		var endpoints []*networking.WorkloadEntry
		endpoints = append(endpoints, se.Endpoints...)
		endpoints = append(endpoints, &networking.WorkloadEntry{
			Address: "in.google.com",
			Labels:  map[string]string{"foo": "bar", label.SecurityTlsMode.Name: model.IstioMutualTLSModeLabel},
		})
		se.Endpoints = endpoints
		return &c
	}()

	stringsToHosts := func(hosts []string) []host.Name {
		ret := make([]host.Name, len(hosts))
		for i, hostname := range hosts {
			ret[i] = host.Name(hostname)
		}
		return ret
	}

	cases := []struct {
		name    string
		current *config.Config
		new     *config.Config

		added     []host.Name
		deleted   []host.Name
		updated   []host.Name
		unchanged []host.Name
	}{
		{
			name:      "same config",
			current:   updatedHTTPDNS,
			new:       updatedHTTPDNS,
			unchanged: stringsToHosts(updatedHTTPDNS.Spec.(*networking.ServiceEntry).Hosts),
		},
		{
			name:    "different resolution",
			current: updatedHTTPDNS,
			new: func() *config.Config {
				c := updatedHTTPDNS.DeepCopy()
				c.Spec.(*networking.ServiceEntry).Resolution = networking.ServiceEntry_NONE
				return &c
			}(),
			updated: stringsToHosts(updatedHTTPDNS.Spec.(*networking.ServiceEntry).Hosts),
		},
		{
			name:    "config modified with added/deleted host",
			current: updatedHTTPDNS,
			new: func() *config.Config {
				c := updatedHTTPDNS.DeepCopy()
				se := c.Spec.(*networking.ServiceEntry)
				se.Hosts = []string{"*.google.com", "host.com"}
				return &c
			}(),
			added:     []host.Name{"host.com"},
			deleted:   []host.Name{"*.mail.com"},
			unchanged: []host.Name{"*.google.com"},
		},
		{
			name:    "config modified with additional port",
			current: updatedHTTPDNS,
			new:     updatedHTTPDNSPort,
			updated: stringsToHosts(updatedHTTPDNS.Spec.(*networking.ServiceEntry).Hosts),
		},
		{
			name:      "same config with additional endpoint",
			current:   updatedHTTPDNS,
			new:       updatedEndpoint,
			unchanged: stringsToHosts(updatedHTTPDNS.Spec.(*networking.ServiceEntry).Hosts),
		},
	}

	servicesHostnames := func(services []*model.Service) []host.Name {
		if len(services) == 0 {
			return nil
		}
		ret := make([]host.Name, len(services))
		for i, svc := range services {
			ret[i] = svc.Hostname
		}
		return ret
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			as := convertServices(*tt.current, nil, false)
			bs := convertServices(*tt.new, nil, false)
			added, deleted, updated, unchanged := servicesDiff(as, bs)
			for i, item := range []struct {
				hostnames []host.Name
				services  []*model.Service
			}{
				{tt.added, added},
				{tt.deleted, deleted},
				{tt.updated, updated},
				{tt.unchanged, unchanged},
			} {
				if !apiequality.Semantic.DeepEqual(servicesHostnames(item.services), item.hostnames) {
					t.Errorf("ServicesChanged %d got %v, want %v", i, servicesHostnames(item.services), item.hostnames)
				}
			}
		})
	}
}

func sortServices(services []*model.Service) {
	sort.Slice(services, func(i, j int) bool { return services[i].Hostname < services[j].Hostname })
	for _, service := range services {
		sortPorts(service.Ports)
	}
}

func sortServiceTargets(instances []model.ServiceTarget) {
	sort.Slice(instances, func(i, j int) bool {
		if instances[i].Service.Hostname == instances[j].Service.Hostname {
			return instances[i].Port.TargetPort < instances[j].Port.TargetPort
		}
		return instances[i].Service.Hostname < instances[j].Service.Hostname
	})
}

func sortServiceInstances(instances []*WorkloadServiceInstance) {
	slices.SortStableFunc(instances, func(a, b *WorkloadServiceInstance) int {
		return cmp.Compare(a.ResourceName(), b.ResourceName())
	})
}

func sortEndpoints(endpoints []*model.IstioEndpoint) {
	slices.SortStableFunc(endpoints, func(a, b *model.IstioEndpoint) int {
		return cmp.Compare(a.Key(), b.Key())
	})
}

func sortPorts(ports []*model.Port) {
	sort.Slice(ports, func(i, j int) bool {
		if ports[i].Port == ports[j].Port {
			if ports[i].Name == ports[j].Name {
				return ports[i].Protocol < ports[j].Protocol
			}
			return ports[i].Name < ports[j].Name
		}
		return ports[i].Port < ports[j].Port
	})
}

func Test_legacyAutoAllocateIP_conditions(t *testing.T) {
	// We are testing the old IP allocation which turns off if the new one is enabled
	test.SetForTest(t, &features.EnableIPAutoallocate, false)
	tests := []struct {
		name         string
		inServices   []*model.Service
		wantServices []*model.Service
	}{
		{
			name: "no allocation for passthrough",
			inServices: []*model.Service{
				{
					Hostname:       "foo.com",
					Resolution:     model.Passthrough,
					DefaultAddress: "0.0.0.0",
				},
			},
			wantServices: []*model.Service{
				{
					Hostname:       "foo.com",
					Resolution:     model.Passthrough,
					DefaultAddress: "0.0.0.0",
				},
			},
		},
		{
			name: "no allocation if address exists",
			inServices: []*model.Service{
				{
					Hostname:       "foo.com",
					Resolution:     model.ClientSideLB,
					DefaultAddress: "1.1.1.1",
				},
			},
			wantServices: []*model.Service{
				{
					Hostname:       "foo.com",
					Resolution:     model.ClientSideLB,
					DefaultAddress: "1.1.1.1",
				},
			},
		},
		{
			name: "no allocation if hostname is wildcard",
			inServices: []*model.Service{
				{
					Hostname:       "*.foo.com",
					Resolution:     model.ClientSideLB,
					DefaultAddress: "1.1.1.1",
				},
			},
			wantServices: []*model.Service{
				{
					Hostname:       "*.foo.com",
					Resolution:     model.ClientSideLB,
					DefaultAddress: "1.1.1.1",
				},
			},
		},
		{
			name: "allocate IP for clientside lb",
			inServices: []*model.Service{
				{
					Hostname:       "foo.com",
					Resolution:     model.ClientSideLB,
					DefaultAddress: "0.0.0.0",
				},
			},
			wantServices: []*model.Service{
				{
					Hostname:                 "foo.com",
					Resolution:               model.ClientSideLB,
					DefaultAddress:           "0.0.0.0",
					AutoAllocatedIPv4Address: "240.240.227.81",
					AutoAllocatedIPv6Address: "2001:2::f0f0:e351",
				},
			},
		},
		{
			name: "allocate IP for dns lb",
			inServices: []*model.Service{
				{
					Hostname:       "foo.com",
					Resolution:     model.DNSLB,
					DefaultAddress: "0.0.0.0",
				},
			},
			wantServices: []*model.Service{
				{
					Hostname:                 "foo.com",
					Resolution:               model.DNSLB,
					DefaultAddress:           "0.0.0.0",
					AutoAllocatedIPv4Address: "240.240.227.81",
					AutoAllocatedIPv6Address: "2001:2::f0f0:e351",
				},
			},
		},
		{
			name: "collision",
			inServices: []*model.Service{
				{
					Hostname:       "a17061.example.com",
					Resolution:     model.DNSLB,
					DefaultAddress: "0.0.0.0",
				},
				{
					// hashes to the same value as the hostname above,
					// a new collision needs to be found if the hash algorithm changes
					Hostname:       "a44155.example.com",
					Resolution:     model.DNSLB,
					DefaultAddress: "0.0.0.0",
				},
			},
			wantServices: []*model.Service{
				{
					Hostname:                 "a17061.example.com",
					Resolution:               model.DNSLB,
					DefaultAddress:           "0.0.0.0",
					AutoAllocatedIPv4Address: "240.240.25.11",
					AutoAllocatedIPv6Address: "2001:2::f0f0:19b",
				},
				{
					Hostname:                 "a44155.example.com",
					Resolution:               model.DNSLB,
					DefaultAddress:           "0.0.0.0",
					AutoAllocatedIPv4Address: "240.240.31.17",
					AutoAllocatedIPv6Address: "2001:2::f0f0:1f11",
				},
			},
		},
		{
			name: "stable IP - baseline test",
			inServices: []*model.Service{
				{
					Hostname:       "a.example.com",
					Resolution:     model.DNSLB,
					DefaultAddress: "0.0.0.0",
					Attributes:     model.ServiceAttributes{Namespace: "a"},
				},
			},
			wantServices: []*model.Service{
				{
					Hostname:                 "a.example.com",
					Resolution:               model.DNSLB,
					DefaultAddress:           "0.0.0.0",
					AutoAllocatedIPv4Address: "240.240.134.206",
					AutoAllocatedIPv6Address: "2001:2::f0f0:86ce",
				},
			},
		},
		{
			name: "stable IP - not affected by other namespace",
			inServices: []*model.Service{
				{
					Hostname:       "a.example.com",
					Resolution:     model.DNSLB,
					DefaultAddress: "0.0.0.0",
					Attributes:     model.ServiceAttributes{Namespace: "a"},
				},
				{
					Hostname:       "a.example.com",
					Resolution:     model.DNSLB,
					DefaultAddress: "0.0.0.0",
					Attributes:     model.ServiceAttributes{Namespace: "b"},
				},
			},
			wantServices: []*model.Service{
				{
					Hostname:                 "a.example.com",
					Resolution:               model.DNSLB,
					DefaultAddress:           "0.0.0.0",
					AutoAllocatedIPv4Address: "240.240.134.206",
					AutoAllocatedIPv6Address: "2001:2::f0f0:86ce",
				},
				{
					Hostname:                 "a.example.com",
					Resolution:               model.DNSLB,
					DefaultAddress:           "0.0.0.0",
					AutoAllocatedIPv4Address: "240.240.41.100",
					AutoAllocatedIPv6Address: "2001:2::f0f0:2964",
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotServices := autoAllocateIPs(tt.inServices)
			for i, got := range gotServices {
				if got.AutoAllocatedIPv4Address != tt.wantServices[i].AutoAllocatedIPv4Address {
					t.Errorf("autoAllocateIPs() AutoAllocatedIPv4Address = %v, want %v",
						got.AutoAllocatedIPv4Address, tt.wantServices[i].AutoAllocatedIPv4Address)
				}
				if got.AutoAllocatedIPv6Address != tt.wantServices[i].AutoAllocatedIPv6Address {
					t.Errorf("autoAllocateIPs() AutoAllocatedIPv6Address = %v, want %v",
						got.AutoAllocatedIPv6Address, tt.wantServices[i].AutoAllocatedIPv6Address)
				}
			}
		})
	}
}

func Test_legacyAutoAllocateIP_values(t *testing.T) {
	// We are testing the old IP allocation which turns off if the new one is enabled
	test.SetForTest(t, &features.EnableIPAutoallocate, false)
	ips := maxIPs
	inServices := make([]*model.Service, ips)
	for i := 0; i < ips; i++ {
		temp := model.Service{
			Hostname:       host.Name(fmt.Sprintf("foo%d.com", i)),
			Resolution:     model.ClientSideLB,
			DefaultAddress: constants.UnspecifiedIP,
		}
		inServices[i] = &temp
	}
	gotServices := autoAllocateIPs(inServices)

	// We don't expect the following pattern of IPs.
	// 240.240.0.0
	// 240.240.0.255
	// 240.240.1.0
	// 240.240.1.255
	// 240.240.2.0
	// 240.240.2.255
	// 240.240.3.0
	// 240.240.3.255
	// The last IP should be 240.240.202.167
	doNotWant := map[string]bool{
		"240.240.0.0":   true,
		"240.240.0.255": true,
		"240.240.1.0":   true,
		"240.240.1.255": true,
		"240.240.2.0":   true,
		"240.240.2.255": true,
		"240.240.3.0":   true,
		"240.240.3.255": true,
	}
	expectedLastIP := "240.240.10.222"
	if gotServices[len(gotServices)-1].AutoAllocatedIPv4Address != expectedLastIP {
		t.Errorf("expected last IP address to be %s, got %s", expectedLastIP, gotServices[len(gotServices)-1].AutoAllocatedIPv4Address)
	}

	gotIPMap := make(map[string]string)
	for _, svc := range gotServices {
		if svc.AutoAllocatedIPv4Address == "" || doNotWant[svc.AutoAllocatedIPv4Address] {
			t.Errorf("unexpected value for auto allocated IP address %s for service %s", svc.AutoAllocatedIPv4Address, svc.Hostname.String())
		}
		if v, ok := gotIPMap[svc.AutoAllocatedIPv4Address]; ok && v != svc.Hostname.String() {
			t.Errorf("multiple allocations of same IP address to different services with different hostname: %s", svc.AutoAllocatedIPv4Address)
		}
		gotIPMap[svc.AutoAllocatedIPv4Address] = svc.Hostname.String()
		// Validate that IP address is valid.
		ip := net.ParseIP(svc.AutoAllocatedIPv4Address)
		if ip == nil {
			t.Errorf("invalid IP address %s : %s", svc.AutoAllocatedIPv4Address, svc.Hostname.String())
		}
		// Validate that IP address is in the expected range.
		_, subnet, _ := net.ParseCIDR("240.240.0.0/16")
		if !subnet.Contains(ip) {
			t.Errorf("IP address not in range %s : %s", svc.AutoAllocatedIPv4Address, svc.Hostname.String())
		}
	}
	assert.Equal(t, maxIPs, len(gotIPMap))
}

func BenchmarkAutoAllocateIPs(t *testing.B) {
	inServices := make([]*model.Service, 255*255)
	for i := 0; i < 255*255; i++ {
		temp := model.Service{
			Hostname:       host.Name(fmt.Sprintf("foo%d.com", i)),
			Resolution:     model.ClientSideLB,
			DefaultAddress: constants.UnspecifiedIP,
		}
		inServices[i] = &temp
	}
	t.ResetTimer()
	for i := 0; i < t.N; i++ {
		autoAllocateIPs(inServices)
	}
}

// Validate that ipaddress allocation is deterministic based on hash.
func Test_legacyAutoAllocateIP_deterministic(t *testing.T) {
	// We are testing the old IP allocation which turns off if the new one is enabled
	test.SetForTest(t, &features.EnableIPAutoallocate, false)
	inServices := make([]*model.Service, 0)
	originalServices := map[string]string{
		"a.com": "240.240.109.8",
		"c.com": "240.240.234.51",
		"e.com": "240.240.85.60",
		"g.com": "240.240.23.172",
		"i.com": "240.240.15.2",
		"k.com": "240.240.160.161",
		"l.com": "240.240.42.96",
		"n.com": "240.240.121.61",
		"o.com": "240.240.122.71",
	}

	allocateAndValidate := func() {
		gotServices := autoAllocateIPs(model.SortServicesByCreationTime(inServices))
		gotIPMap := make(map[string]string)
		serviceIPMap := make(map[string]string)
		for _, svc := range gotServices {
			if v, ok := gotIPMap[svc.AutoAllocatedIPv4Address]; ok && v != svc.Hostname.String() {
				t.Errorf("multiple allocations of same IP address to different services with different hostname: %s", svc.AutoAllocatedIPv4Address)
			}
			gotIPMap[svc.AutoAllocatedIPv4Address] = svc.Hostname.String()
			serviceIPMap[svc.Hostname.String()] = svc.AutoAllocatedIPv4Address
		}
		for k, v := range originalServices {
			if gotIPMap[v] != k {
				t.Errorf("ipaddress changed for service %s. expected: %s, got: %s", k, v, serviceIPMap[k])
			}
		}
		for k, v := range gotIPMap {
			if net.ParseIP(k) == nil {
				t.Errorf("invalid ipaddress for service %s. got: %s", v, k)
			}
		}
	}

	// Validate that IP addresses are allocated for original list of services.
	for k := range originalServices {
		inServices = append(inServices, &model.Service{
			Hostname:       host.Name(k),
			Resolution:     model.ClientSideLB,
			DefaultAddress: constants.UnspecifiedIP,
		})
	}
	allocateAndValidate()

	// Now add few services in between and validate that IPs are retained for original services.
	addServices := map[string]bool{
		"b.com": true,
		"d.com": true,
		"f.com": true,
		"h.com": true,
		"j.com": true,
		"m.com": true,
		"p.com": true,
		"q.com": true,
		"r.com": true,
	}

	for k := range addServices {
		inServices = append(inServices, &model.Service{
			Hostname:       host.Name(k),
			Resolution:     model.ClientSideLB,
			DefaultAddress: constants.UnspecifiedIP,
		})
	}
	allocateAndValidate()

	// Now delete few services and validate that IPs are retained for original services.
	deleteServices := []*model.Service{}
	for i, svc := range inServices {
		if _, exists := originalServices[svc.Hostname.String()]; !exists {
			if i%2 == 0 {
				continue
			}
		}
		deleteServices = append(deleteServices, svc)
	}
	inServices = deleteServices
	allocateAndValidate()
}

func Test_autoAllocateIP_with_duplicated_host(t *testing.T) {
	// Only the old IP auto-allocator has this functionality
	// TODO(https://github.com/istio/istio/issues/53676): implement this in the new one, and test both
	test.SetForTest(t, &features.EnableIPAutoallocate, false)
	inServices := make([]*model.Service, 0)
	originalServices := map[string]string{
		"a.com": "240.240.109.8",
		"c.com": "240.240.234.51",
		"e.com": "240.240.85.60",
		"g.com": "240.240.23.172",
		"i.com": "240.240.15.2",
		"k.com": "240.240.160.161",
		"l.com": "240.240.42.96",
		"n.com": "240.240.121.61",
		"o.com": "240.240.122.71",
	}

	allocateAndValidate := func() {
		gotServices := autoAllocateIPs(model.SortServicesByCreationTime(inServices))
		gotIPMap := make(map[string]string)
		serviceIPMap := make(map[string]string)
		for _, svc := range gotServices {
			if v, ok := gotIPMap[svc.AutoAllocatedIPv4Address]; ok && v != svc.Hostname.String() {
				t.Errorf("multiple allocations of same IP address to different services with different hostname: %s", svc.AutoAllocatedIPv4Address)
			}
			gotIPMap[svc.AutoAllocatedIPv4Address] = svc.Hostname.String()
			serviceIPMap[svc.Hostname.String()] = svc.AutoAllocatedIPv4Address
		}
		for k, v := range originalServices {
			if gotIPMap[v] != k {
				t.Errorf("ipaddress changed for service %s. expected: %s, got: %s", k, v, serviceIPMap[k])
			}
		}
		for k, v := range gotIPMap {
			if net.ParseIP(k) == nil {
				t.Errorf("invalid ipaddress for service %s. got: %s", v, k)
			}
		}
	}

	// Validate that IP addresses are allocated for original list of services.
	for k := range originalServices {
		inServices = append(inServices, &model.Service{
			Hostname:       host.Name(k),
			Resolution:     model.ClientSideLB,
			DefaultAddress: constants.UnspecifiedIP,
		})
	}
	allocateAndValidate()

	// Now add service with duplicated hostname validate that IPs are retained for original services and duplicated reuse the same IP
	addServices := map[string]bool{
		"i.com": true,
	}

	for k := range addServices {
		inServices = append(inServices, &model.Service{
			Hostname:       host.Name(k),
			Resolution:     model.ClientSideLB,
			DefaultAddress: constants.UnspecifiedIP,
		})
	}
	allocateAndValidate()
}

func TestWorkloadEntryOnlyMode(t *testing.T) {
	store, registry, _ := initServiceDiscoveryWithOpts(t, true)
	createConfigs([]*config.Config{httpStatic}, store, t)
	svcs := registry.Services()
	if len(svcs) > 0 {
		t.Fatalf("expected 0 services, got %d", len(svcs))
	}
	svc := registry.GetService("*.google.com")
	if svc != nil {
		t.Fatalf("expected nil, got %v", svc)
	}
}

func BenchmarkWorkloadInstanceHandler(b *testing.B) {
	store, sd := initServiceDiscoveryWithoutEvents(b)
	// Add just the ServiceEntry with selector. We should see no instances
	createConfigs([]*config.Config{selector, dnsSelector}, store, b)

	// Setup a couple of workload instances for test. These will be selected by the `selector` SE
	fi1 := &model.WorkloadInstance{
		Name:      selector.Name,
		Namespace: selector.Namespace,
		Endpoint: &model.IstioEndpoint{
			Addresses:      []string{"2.2.2.2"},
			Labels:         map[string]string{"app": "wle"},
			ServiceAccount: genTestSpiffe(selector.Name, "default"),
			TLSMode:        model.IstioMutualTLSModeLabel,
		},
	}

	fi2 := &model.WorkloadInstance{
		Name:      "some-other-name",
		Namespace: selector.Namespace,
		Endpoint: &model.IstioEndpoint{
			Addresses:      []string{"3.3.3.3"},
			Labels:         map[string]string{"app": "wle"},
			ServiceAccount: genTestSpiffe(selector.Name, "default"),
			TLSMode:        model.IstioMutualTLSModeLabel,
		},
	}

	fi3 := &model.WorkloadInstance{
		Name:      "another-name",
		Namespace: dnsSelector.Namespace,
		Endpoint: &model.IstioEndpoint{
			Addresses:      []string{"2.2.2.2"},
			Labels:         map[string]string{"app": "dns-wle"},
			ServiceAccount: genTestSpiffe(dnsSelector.Name, "default"),
			TLSMode:        model.IstioMutualTLSModeLabel,
		},
	}
	fi1, fi2, fi3 = testWorkloadUID(fi1), testWorkloadUID(fi2), testWorkloadUID(fi3)
	for i := 0; i < b.N; i++ {
		sd.WorkloadInstanceHandler(fi1, model.EventAdd)
		sd.WorkloadInstanceHandler(fi2, model.EventAdd)
		sd.WorkloadInstanceHandler(fi3, model.EventDelete)

		sd.WorkloadInstanceHandler(fi2, model.EventDelete)
		sd.WorkloadInstanceHandler(fi1, model.EventDelete)
		sd.WorkloadInstanceHandler(fi3, model.EventDelete)
	}
}

func GetEndpointsForPort(s *model.Service, endpoints *model.EndpointIndex, port int) []*model.IstioEndpoint {
	shards, ok := endpoints.ShardsForService(string(s.Hostname), s.Attributes.Namespace)
	if !ok {
		return nil
	}
	var pn string
	for _, p := range s.Ports {
		if p.Port == port {
			pn = p.Name
			break
		}
	}
	if pn == "" && port != 0 {
		return nil
	}
	shards.RLock()
	defer shards.RUnlock()
	return slices.FilterInPlace(slices.Flatten(maps.Values(shards.Shards)), func(endpoint *model.IstioEndpoint) bool {
		return pn == "" || endpoint.ServicePortName == pn
	})
}

func genTestSpiffe(ns, serviceAccount string) string {
	return spiffe.URIPrefix + "cluster.local/ns/" + ns + "/sa/" + serviceAccount
}

func servicesDiff(os []*model.Service, ns []*model.Service) ([]*model.Service, []*model.Service, []*model.Service, []*model.Service) {
	var added, deleted, updated, unchanged []*model.Service

	oldServiceHosts := make(map[host.Name]*model.Service, len(os))
	for _, s := range os {
		oldServiceHosts[s.Hostname] = s
	}

	for _, s := range ns {
		oldSvc, ok := oldServiceHosts[s.Hostname]
		if ok && s.Equals(oldSvc) {
			unchanged = append(unchanged, s)
		} else if ok {
			updated = append(updated, s)
		} else {
			added = append(added, s)
		}
		delete(oldServiceHosts, s.Hostname)
	}
	deleted = maps.Values(oldServiceHosts)

	return added, deleted, updated, unchanged
}

func TestMergeServiceInstancesDNSRoundRobinPreservesWorkloadOrder(t *testing.T) {
	cfg := selector.DeepCopy()
	cfg.Spec.(*networking.ServiceEntry).Resolution = networking.ServiceEntry_DNS_ROUND_ROBIN
	service := convertServices(cfg, nil, false)[0]
	instance := func(name string, id cluster.ID, address string) []*WorkloadServiceInstance {
		return convertWorkloadInstanceToInstances(testWorkloadUID(&model.WorkloadInstance{
			Namespace: "selector",
			Name:      name,
			Kind:      model.WorkloadEntryKind,
			Endpoint: &model.IstioEndpoint{
				Addresses: []string{address},
				Locality:  model.Locality{ClusterID: id},
			},
		}), service)
	}
	for _, tc := range []struct {
		name, left, right         string
		leftCluster, rightCluster cluster.ID
		want                      string
	}{
		{"name before cluster", "aa", "zz", "z-cluster", "a-cluster", "2.2.2.2"},
		{"legacy name prefix", "worker", "worker-0", "a-cluster", "z-cluster", "3.3.3.3"},
		{"same-name cluster tie", "worker", "worker", "z-cluster", "a-cluster", "3.3.3.3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instances := append(instance(tc.left, tc.leftCluster, "2.2.2.2"), instance(tc.right, tc.rightCluster, "3.3.3.3")...)
			for _, reverse := range []bool{false, true} {
				input := slices.Clone(instances)
				if reverse {
					slices.Reverse(input)
				}
				merged, _ := mergeServiceInstances(input)
				assert.Equal(t, slices.Map(merged, func(ep *model.IstioEndpoint) string {
					return ep.FirstAddressOrNil()
				}), []string{tc.want, tc.want})
			}
		})
	}
}
