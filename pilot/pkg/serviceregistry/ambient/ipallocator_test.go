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
	"context"
	"fmt"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"

	meshapi "istio.io/api/mesh/v1alpha1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/mesh"
	"istio.io/istio/pkg/config/mesh/meshwatcher"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/kube/kclient"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/kube/multicluster"
	"istio.io/istio/pkg/network"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
)

func TestIPAllocatorReconcileServiceCIDR(t *testing.T) {
	initial := &networking.ServiceCIDR{
		Spec: networking.ServiceCIDRSpec{CIDRs: []string{"10.0.0.0/24", "fd00::/64"}},
	}
	updated := &networking.ServiceCIDR{
		Spec: networking.ServiceCIDRSpec{CIDRs: []string{"10.1.0.0/24", "fd01::/64"}},
	}
	for _, tt := range []struct {
		name          string
		events        []krt.Event[*networking.ServiceCIDR]
		wantAddresses []string
	}{
		{
			name:          "add",
			events:        []krt.Event[*networking.ServiceCIDR]{{Event: controllers.EventAdd, New: &initial}},
			wantAddresses: []string{"10.0.0.1", "fd00::1"},
		},
		{
			name: "update",
			events: []krt.Event[*networking.ServiceCIDR]{
				{Event: controllers.EventAdd, New: &initial},
				{Event: controllers.EventUpdate, Old: &initial, New: &updated},
			},
			wantAddresses: []string{"10.1.0.1", "fd01::1"},
		},
		{
			name: "delete",
			events: []krt.Event[*networking.ServiceCIDR]{
				{Event: controllers.EventAdd, New: &initial},
				{Event: controllers.EventDelete, Old: &initial},
			},
		},
		{
			name: "batch",
			events: []krt.Event[*networking.ServiceCIDR]{
				{Event: controllers.EventAdd, New: &initial},
				{Event: controllers.EventUpdate, Old: &initial, New: &updated},
				{Event: controllers.EventDelete, Old: &updated},
				{Event: controllers.EventAdd, New: &initial},
			},
			wantAddresses: []string{"10.0.0.1", "fd00::1"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := kube.NewFakeClient()
			t.Cleanup(client.Shutdown)
			ipallocator := &IPAllocator{
				ipAddressWriter: kclient.NewWriteClient[*networking.IPAddress](client),
				v4Allocator:     allocator{cidrIndex: make(map[netip.Prefix]int)},
				v6Allocator:     allocator{cidrIndex: make(map[netip.Prefix]int)},
				usedAddresses:   make(map[netip.Addr]bool),
				globalServices:  krt.NewStaticCollection[GlobalService](nil, nil, krt.WithStop(test.NewStop(t))),
			}
			assert.NoError(t, ipallocator.reconcile(&tt.events))
			allocationError := ipallocator.allocate(&GlobalService{
				service: types.NamespacedName{Namespace: "default", Name: "httpbin"},
				network: "remote-network",
			}, nil)
			assert.Equal(t, allocationError != nil, len(tt.wantAddresses) == 0)
			addresses, err := client.Kube().NetworkingV1beta1().IPAddresses().List(t.Context(), metav1.ListOptions{})
			assert.NoError(t, err)
			var names []string
			for _, address := range addresses.Items {
				names = append(names, address.Name)
			}
			assert.Equal(t, names, tt.wantAddresses)
		})
	}
}

func TestIPAllocatorReconcileIPAddress(t *testing.T) {
	address := &networking.IPAddress{ObjectMeta: metav1.ObjectMeta{Name: "10.0.0.1"}}
	v6Address := &networking.IPAddress{ObjectMeta: metav1.ObjectMeta{Name: "fd00::1"}}
	invalid := &networking.IPAddress{ObjectMeta: metav1.ObjectMeta{Name: "invalid"}}
	for _, tt := range []struct {
		name          string
		events        []krt.Event[*networking.IPAddress]
		wantAddresses []string
	}{
		{
			name:          "add",
			events:        []krt.Event[*networking.IPAddress]{{Event: controllers.EventAdd, New: &address}},
			wantAddresses: []string{"10.0.0.2", "fd00::1"},
		},
		{
			name:          "update",
			events:        []krt.Event[*networking.IPAddress]{{Event: controllers.EventUpdate, Old: &address, New: &address}},
			wantAddresses: []string{"10.0.0.2", "fd00::1"},
		},
		{
			name: "delete",
			events: []krt.Event[*networking.IPAddress]{
				{Event: controllers.EventAdd, New: &address},
				{Event: controllers.EventDelete, Old: &address},
			},
			wantAddresses: []string{"10.0.0.1", "fd00::1"},
		},
		{
			name: "invalid addresses do not stop the batch",
			events: []krt.Event[*networking.IPAddress]{
				{Event: controllers.EventAdd, New: &invalid},
				{Event: controllers.EventUpdate, Old: &invalid, New: &invalid},
				{Event: controllers.EventDelete, Old: &invalid},
				{Event: controllers.EventAdd, New: &v6Address},
			},
			wantAddresses: []string{"10.0.0.1", "fd00::2"},
		},
		{
			name: "batch",
			events: []krt.Event[*networking.IPAddress]{
				{Event: controllers.EventAdd, New: &address},
				{Event: controllers.EventUpdate, Old: &address, New: &address},
				{Event: controllers.EventAdd, New: &v6Address},
				{Event: controllers.EventDelete, Old: &address},
			},
			wantAddresses: []string{"10.0.0.1", "fd00::2"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := kube.NewFakeClient()
			t.Cleanup(client.Shutdown)
			ipallocator := &IPAllocator{
				ipAddressWriter: kclient.NewWriteClient[*networking.IPAddress](client),
				v4Allocator:     allocator{cidrIndex: make(map[netip.Prefix]int)},
				v6Allocator:     allocator{cidrIndex: make(map[netip.Prefix]int)},
				usedAddresses:   make(map[netip.Addr]bool),
				globalServices:  krt.NewStaticCollection[GlobalService](nil, nil, krt.WithStop(test.NewStop(t))),
			}
			ipallocator.addServiceCIDR(&networking.ServiceCIDR{Spec: networking.ServiceCIDRSpec{CIDRs: []string{"10.0.0.0/24", "fd00::/120"}}})
			assert.NoError(t, ipallocator.reconcile(&tt.events))
			assert.NoError(t, ipallocator.allocate(&GlobalService{
				service: types.NamespacedName{Namespace: "default", Name: "httpbin"},
				network: "remote-network",
			}, nil))
			addresses, err := client.Kube().NetworkingV1beta1().IPAddresses().List(t.Context(), metav1.ListOptions{})
			assert.NoError(t, err)
			var names []string
			for _, address := range addresses.Items {
				names = append(names, address.Name)
			}
			assert.Equal(t, names, tt.wantAddresses)
		})
	}
}

func TestIPAllocatorReconcileGlobalService(t *testing.T) {
	service := GlobalService{
		service:      types.NamespacedName{Namespace: "default", Name: "httpbin"},
		network:      "remote-network",
		serviceScope: model.Global,
	}
	localScope := service
	localScope.serviceScope = model.Local
	localNetwork := service
	localNetwork.network = "local-network"
	otherService := service
	otherService.service.Name = "other"
	for _, tt := range []struct {
		name          string
		events        []krt.Event[GlobalService]
		wantAddresses int
	}{
		{
			name:          "add remote global service",
			events:        []krt.Event[GlobalService]{{Event: controllers.EventAdd, New: &service}},
			wantAddresses: 1,
		},
		{
			name:   "ignore local scope",
			events: []krt.Event[GlobalService]{{Event: controllers.EventAdd, New: &localScope}},
		},
		{
			name:   "ignore local network",
			events: []krt.Event[GlobalService]{{Event: controllers.EventAdd, New: &localNetwork}},
		},
		{
			name:          "update local to global scope",
			events:        []krt.Event[GlobalService]{{Event: controllers.EventUpdate, Old: &localScope, New: &service}},
			wantAddresses: 1,
		},
		{
			name:   "update global to local scope",
			events: []krt.Event[GlobalService]{{Event: controllers.EventUpdate, Old: &service, New: &localScope}},
		},
		{
			name:   "ignore update from local network",
			events: []krt.Event[GlobalService]{{Event: controllers.EventUpdate, Old: &localNetwork, New: &service}},
		},
		{
			name:   "delete",
			events: []krt.Event[GlobalService]{{Event: controllers.EventDelete, Old: &service}},
		},
		{
			name: "batch",
			events: []krt.Event[GlobalService]{
				{Event: controllers.EventAdd, New: &localNetwork},
				{Event: controllers.EventAdd, New: &service},
				{Event: controllers.EventUpdate, Old: &localScope, New: &otherService},
			},
			wantAddresses: 2,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := kube.NewFakeClient()
			t.Cleanup(client.Shutdown)
			stop := test.NewStop(t)
			addresses := krt.NewStaticCollection[*networking.IPAddress](nil, nil, krt.WithStop(stop))
			ipallocator := &IPAllocator{
				globalServices:      krt.NewStaticCollection[GlobalService](nil, nil, krt.WithStop(stop)),
				ipAddressWriter:     kclient.NewWriteClient[*networking.IPAddress](client),
				ipAddressClient:     client.Kube().NetworkingV1beta1().IPAddresses(),
				v4Allocator:         allocator{cidrIndex: make(map[netip.Prefix]int)},
				usedAddresses:       make(map[netip.Addr]bool),
				localClusterNetwork: krt.NewStatic(&clusterNetwork{network: "local-network"}, true, krt.WithStop(stop)),
				serviceAddressIndex: krt.NewIndex(addresses, "serviceAddressIndex", func(*networking.IPAddress) []GlobalService {
					return nil
				}),
			}
			ipallocator.addServiceCIDR(&networking.ServiceCIDR{
				Spec: networking.ServiceCIDRSpec{CIDRs: []string{"10.0.0.0/24"}},
			})
			assert.NoError(t, ipallocator.reconcile(&tt.events))
			allocated, err := client.Kube().NetworkingV1beta1().IPAddresses().List(context.Background(), metav1.ListOptions{})
			assert.NoError(t, err)
			assert.Equal(t, len(allocated.Items), tt.wantAddresses)
		})
	}
}

func TestIPAllocatorRetryCurrentState(t *testing.T) {
	service := GlobalService{
		service:      types.NamespacedName{Namespace: "default", Name: "httpbin"},
		network:      "remote-network",
		serviceScope: model.Global,
	}
	local := service
	local.serviceScope = model.Local
	otherNetwork := service
	otherNetwork.network = "other-network"
	for _, tt := range []struct {
		name        string
		remaining   []GlobalService
		allocated   bool
		retired     bool
		wantRetired bool
	}{
		{name: "deleted service is not allocated"},
		{name: "deleted service is retired", allocated: true, wantRetired: true},
		{name: "service became local", remaining: []GlobalService{local}, allocated: true, wantRetired: true},
		{name: "service moved networks", remaining: []GlobalService{otherNetwork}, allocated: true, wantRetired: true},
		{name: "service was recreated", remaining: []GlobalService{service}, allocated: true, retired: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var objects []runtime.Object
			if tt.allocated {
				address := &networking.IPAddress{ObjectMeta: metav1.ObjectMeta{
					Name: "10.0.0.42",
					Labels: map[string]string{
						networking.LabelManagedBy:             "remote-service-controller.istio.io",
						constants.RemoteServiceNamespaceLabel: service.service.Namespace,
						constants.RemoteServiceNameLabel:      service.service.Name,
						constants.RemoteServiceNetworkLabel:   string(service.network),
					},
				}}
				if tt.retired {
					address.Annotations = map[string]string{constants.RemoteServiceRetiredAtAnnotation: "2026-01-01T00:00:00Z"}
				}
				objects = append(objects, address)
			}
			client := kube.NewFakeClient(objects...)
			t.Cleanup(client.Shutdown)
			stop := test.NewStop(t)
			ipallocator := &IPAllocator{
				ipAddressClient:     client.Kube().NetworkingV1beta1().IPAddresses(),
				ipAddressWriter:     kclient.NewWriteClient[*networking.IPAddress](client),
				globalServices:      krt.NewStaticCollection(nil, tt.remaining, krt.WithStop(stop)),
				localClusterNetwork: krt.NewStatic(&clusterNetwork{network: "local-network"}, true, krt.WithStop(stop)),
				usedAddresses:       make(map[netip.Addr]bool),
				v4Allocator:         allocator{cidrIndex: make(map[netip.Prefix]int)},
			}
			ipallocator.addServiceCIDR(&networking.ServiceCIDR{Spec: networking.ServiceCIDRSpec{CIDRs: []string{"10.0.0.0/24"}}})
			for range 2 {
				assert.NoError(t, ipallocator.reconcile(serviceAllocation{service: service.service, network: service.network}))
				addresses, err := ipallocator.ipAddressClient.List(context.Background(), metav1.ListOptions{})
				assert.NoError(t, err)
				if !tt.allocated {
					assert.Equal(t, len(addresses.Items), 0)
					continue
				}
				assert.Equal(t, len(addresses.Items), 1)
				assert.Equal(t, addresses.Items[0].Annotations[constants.RemoteServiceRetiredAtAnnotation] != "", tt.wantRetired)
			}
		})
	}
}

func TestIPAllocatorCleanupRetired(t *testing.T) {
	expired := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)
	recent := time.Now().UTC().Format(time.RFC3339)
	service := GlobalService{
		service: types.NamespacedName{Namespace: "default", Name: "httpbin"},
		cluster: "remote-cluster", network: "remote-network", serviceScope: model.Global,
	}
	for _, tt := range []struct {
		name        string
		timeout     time.Duration
		timestamp   string
		unmanaged   bool
		reactivated bool
		remaining   []GlobalService
		deleteError error
		wantDeleted bool
	}{
		{name: "expired", timeout: time.Hour, timestamp: expired, wantDeleted: true},
		{name: "still quarantined", timeout: time.Hour, timestamp: recent},
		{name: "disabled", timestamp: expired},
		{name: "negative timeout disables cleanup", timeout: -time.Hour, timestamp: expired},
		{name: "active", timeout: time.Hour},
		{name: "invalid timestamp", timeout: time.Hour, timestamp: "invalid"},
		{name: "unmanaged", timeout: time.Hour, timestamp: expired, unmanaged: true},
		{name: "reactivated since cache update", timeout: time.Hour, timestamp: expired, reactivated: true},
		{name: "still needed by a global definition", timeout: time.Hour, timestamp: expired, remaining: []GlobalService{service}},
		{
			name: "delete conflict", timeout: time.Hour, timestamp: expired,
			deleteError: apierrors.NewConflict(networking.Resource("ipaddresses"), "10.0.0.42", fmt.Errorf("resource version changed")),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			test.SetForTest(t, &features.AmbientRemoteServiceIPRetirementTimeout, tt.timeout)
			stop := test.NewStop(t)
			address := &networking.IPAddress{ObjectMeta: metav1.ObjectMeta{
				Name: "10.0.0.42", UID: "allocation", ResourceVersion: "1",
				Labels: map[string]string{
					networking.LabelManagedBy:             "remote-service-controller.istio.io",
					constants.RemoteServiceNamespaceLabel: service.service.Namespace,
					constants.RemoteServiceNameLabel:      service.service.Name,
					constants.RemoteServiceNetworkLabel:   string(service.network),
				},
				Annotations: map[string]string{constants.RemoteServiceRetiredAtAnnotation: tt.timestamp},
			}}
			if tt.unmanaged {
				address.Labels[networking.LabelManagedBy] = "another-controller"
			}
			current := address.DeepCopy()
			if tt.reactivated {
				delete(current.Annotations, constants.RemoteServiceRetiredAtAnnotation)
				current.ResourceVersion = "2"
			}
			client := kube.NewFakeClient(current)
			t.Cleanup(client.Shutdown)
			fake := client.Kube().(*clientfake.Clientset)
			if tt.deleteError != nil {
				fake.PrependReactor("delete", "ipaddresses", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, tt.deleteError
				})
			}
			ipallocator := &IPAllocator{
				ipAddressCollection: krt.NewStaticCollection(nil, []*networking.IPAddress{address}, krt.WithStop(stop)),
				ipAddressClient:     client.Kube().NetworkingV1beta1().IPAddresses(),
				globalServices:      krt.NewStaticCollection(nil, tt.remaining, krt.WithStop(stop)),
			}
			assert.NoError(t, ipallocator.reconcile(retiredIPAddressCleanup{}))
			_, err := ipallocator.ipAddressClient.Get(context.Background(), address.Name, metav1.GetOptions{})
			assert.Equal(t, apierrors.IsNotFound(err), tt.wantDeleted)
			for _, action := range fake.Actions() {
				if action.GetVerb() == "delete" {
					preconditions := action.(clienttesting.DeleteAction).GetDeleteOptions().Preconditions
					assert.Equal(t, preconditions.UID, &current.UID)
					assert.Equal(t, preconditions.ResourceVersion, &current.ResourceVersion)
				}
			}
		})
	}
}

func TestIPAllocatorReactivate(t *testing.T) {
	service := GlobalService{
		service:      types.NamespacedName{Namespace: "default", Name: "httpbin"},
		cluster:      "remote-cluster",
		network:      "remote-network",
		serviceScope: model.Global,
	}
	localScope := service
	localScope.serviceScope = model.Local
	localNetwork := service
	localNetwork.network = "local-network"
	const retiredAt = "2026-01-01T00:00:00Z"
	for _, tt := range []struct {
		name          string
		event         krt.Event[GlobalService]
		initialMarker string
		wantMarker    string
	}{
		{
			name: "recreated global service", initialMarker: retiredAt,
			event: krt.Event[GlobalService]{Event: controllers.EventAdd, New: &service},
		},
		{
			name: "local to global scope", initialMarker: retiredAt,
			event: krt.Event[GlobalService]{Event: controllers.EventUpdate, Old: &localScope, New: &service},
		},
		{
			name:  "already active addresses",
			event: krt.Event[GlobalService]{Event: controllers.EventAdd, New: &service},
		},
		{
			name: "local scope stays retired", initialMarker: retiredAt, wantMarker: retiredAt,
			event: krt.Event[GlobalService]{Event: controllers.EventAdd, New: &localScope},
		},
		{
			name: "local network stays retired", initialMarker: retiredAt, wantMarker: retiredAt,
			event: krt.Event[GlobalService]{Event: controllers.EventAdd, New: &localNetwork},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stop := test.NewStop(t)
			var addresses []*networking.IPAddress
			var objects []runtime.Object
			used := make(map[netip.Addr]bool)
			for _, name := range []string{"10.0.0.42", "fd00::42", "10.0.0.43"} {
				address := &networking.IPAddress{ObjectMeta: metav1.ObjectMeta{
					Name: name,
					Labels: map[string]string{
						networking.LabelManagedBy:             "remote-service-controller.istio.io",
						constants.RemoteServiceNamespaceLabel: service.service.Namespace,
						constants.RemoteServiceNameLabel:      service.service.Name,
						constants.RemoteServiceNetworkLabel:   string(service.network),
					},
					Annotations: map[string]string{"preserved": "annotation"},
				}}
				if tt.initialMarker != "" {
					address.Annotations[constants.RemoteServiceRetiredAtAnnotation] = tt.initialMarker
				}
				if name == "10.0.0.43" {
					address.Labels[constants.RemoteServiceNamespaceLabel] = "other"
				}
				addresses = append(addresses, address)
				objects = append(objects, address.DeepCopy())
				used[netip.MustParseAddr(name)] = true
			}
			client := kube.NewFakeClient(objects...)
			t.Cleanup(client.Shutdown)
			collection := krt.NewStaticCollection(nil, addresses, krt.WithStop(stop))
			ipallocator := &IPAllocator{
				ipAddressWriter:     kclient.NewWriteClient[*networking.IPAddress](client),
				usedAddresses:       used,
				ipAddressClient:     client.Kube().NetworkingV1beta1().IPAddresses(),
				v4Allocator:         allocator{cidrIndex: make(map[netip.Prefix]int)},
				v6Allocator:         allocator{cidrIndex: make(map[netip.Prefix]int)},
				localClusterNetwork: krt.NewStatic(&clusterNetwork{network: "local-network"}, true, krt.WithStop(stop)),
				serviceAddressIndex: krt.NewIndex(collection, "serviceAddressIndex", func(address *networking.IPAddress) []GlobalService {
					return []GlobalService{{
						service: types.NamespacedName{
							Namespace: address.Labels[constants.RemoteServiceNamespaceLabel],
							Name:      address.Labels[constants.RemoteServiceNameLabel],
						},
						network: network.ID(address.Labels[constants.RemoteServiceNetworkLabel]),
					}}
				}),
			}
			ipallocator.addServiceCIDR(&networking.ServiceCIDR{Spec: networking.ServiceCIDRSpec{CIDRs: []string{"10.0.0.0/24", "fd00::/120"}}})
			events := []krt.Event[GlobalService]{tt.event}
			assert.NoError(t, ipallocator.reconcile(&events))
			retained, err := client.Kube().NetworkingV1beta1().IPAddresses().List(context.Background(), metav1.ListOptions{})
			assert.NoError(t, err)
			assert.Equal(t, len(retained.Items), len(addresses))
			for _, address := range retained.Items {
				wantMarker := tt.wantMarker
				if address.Name == "10.0.0.43" {
					wantMarker = tt.initialMarker
				}
				assert.Equal(t, address.Annotations[constants.RemoteServiceRetiredAtAnnotation], wantMarker)
				_, hasMarker := address.Annotations[constants.RemoteServiceRetiredAtAnnotation]
				assert.Equal(t, hasMarker, wantMarker != "")
				assert.Equal(t, address.Annotations["preserved"], "annotation")
			}
			for _, cached := range addresses {
				assert.Equal(t, cached.Annotations[constants.RemoteServiceRetiredAtAnnotation], tt.initialMarker)
				for _, address := range retained.Items {
					if cached.Name == address.Name {
						assert.Equal(t, address.Labels, cached.Labels)
					}
				}
			}
		})
	}
}

func TestIPAllocatorRetire(t *testing.T) {
	service := GlobalService{
		service:      types.NamespacedName{Namespace: "default", Name: "httpbin"},
		cluster:      "remote-cluster",
		network:      "remote-network",
		serviceScope: model.Global,
	}
	for _, tt := range []struct {
		name        string
		remaining   []GlobalService
		retiredAt   string
		wantRetired bool
	}{
		{name: "last global definition removed", wantRetired: true},
		{name: "preserve retirement time", retiredAt: "2026-01-01T00:00:00Z", wantRetired: true},
		{
			name: "another cluster still advertises a global definition",
			remaining: []GlobalService{{
				service: service.service, cluster: "other-cluster", network: service.network, serviceScope: model.Global,
			}},
		},
		{
			name: "remaining definition is local",
			remaining: []GlobalService{{
				service: service.service, cluster: service.cluster, network: service.network, serviceScope: model.Local,
			}},
			wantRetired: true,
		},
		{
			name: "global definition on another network",
			remaining: []GlobalService{{
				service: service.service, cluster: "other-cluster", network: "other-network", serviceScope: model.Global,
			}},
			wantRetired: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stop := test.NewStop(t)
			var addresses []*networking.IPAddress
			var objects []runtime.Object
			used := make(map[netip.Addr]bool)
			for _, name := range []string{"10.0.0.42", "fd00::42"} {
				address := &networking.IPAddress{ObjectMeta: metav1.ObjectMeta{
					Name: name, Labels: map[string]string{
						"preserved":                           "label",
						networking.LabelManagedBy:             "remote-service-controller.istio.io",
						constants.RemoteServiceNamespaceLabel: service.service.Namespace,
						constants.RemoteServiceNameLabel:      service.service.Name,
						constants.RemoteServiceNetworkLabel:   string(service.network),
					},
					Annotations: map[string]string{"preserved": "annotation"},
				}}
				if tt.retiredAt != "" {
					address.Annotations[constants.RemoteServiceRetiredAtAnnotation] = tt.retiredAt
				}
				addresses = append(addresses, address)
				objects = append(objects, address.DeepCopy())
				used[netip.MustParseAddr(name)] = true
			}
			client := kube.NewFakeClient(objects...)
			t.Cleanup(client.Shutdown)
			collection := krt.NewStaticCollection(nil, addresses, krt.WithStop(stop))
			ipallocator := &IPAllocator{
				ipAddressWriter: kclient.NewWriteClient[*networking.IPAddress](client),
				usedAddresses:   used,
				ipAddressClient: client.Kube().NetworkingV1beta1().IPAddresses(),
				globalServices:  krt.NewStaticCollection(nil, tt.remaining, krt.WithStop(stop)),
				serviceAddressIndex: krt.NewIndex(collection, "serviceAddressIndex", func(*networking.IPAddress) []GlobalService {
					return []GlobalService{{service: service.service, network: service.network}}
				}),
			}
			ipallocator.removeGlobalService(&service)
			for _, address := range addresses {
				retained, err := client.Kube().NetworkingV1beta1().IPAddresses().Get(context.Background(), address.Name, metav1.GetOptions{})
				assert.NoError(t, err)
				timestamp := retained.Annotations[constants.RemoteServiceRetiredAtAnnotation]
				assert.Equal(t, timestamp != "", tt.wantRetired)
				if tt.wantRetired {
					parsed, err := time.Parse(time.RFC3339, timestamp)
					assert.NoError(t, err)
					assert.Equal(t, parsed.Location() == time.UTC, true)
				}
				if tt.retiredAt != "" {
					assert.Equal(t, timestamp, tt.retiredAt)
				}
				assert.Equal(t, retained.Labels, address.Labels)
				assert.Equal(t, retained.Annotations["preserved"], "annotation")
				assert.Equal(t, address.Annotations[constants.RemoteServiceRetiredAtAnnotation], tt.retiredAt)
			}
		})
	}
}

func TestIPAllocatorServiceEvents(t *testing.T) {
	retiredAddress := networking.IPAddress{ObjectMeta: metav1.ObjectMeta{
		Name: "10.0.0.42",
		Labels: map[string]string{
			networking.LabelManagedBy:             "remote-service-controller.istio.io",
			constants.RemoteServiceNamespaceLabel: "default",
			constants.RemoteServiceNameLabel:      "httpbin",
			constants.RemoteServiceNetworkLabel:   "remote-network",
		},
		Annotations: map[string]string{constants.RemoteServiceRetiredAtAnnotation: "2026-01-01T00:00:00Z"},
	}}
	for _, tt := range []struct {
		name             string
		network          string
		initial          []corev1.Service
		updates          []corev1.Service
		deletes          []types.NamespacedName
		initialAddresses []networking.IPAddress
		deleteAddresses  []string
		beforeChanges    []string
		wantAddresses    []string
		initialCIDRs     []string
		lateCIDRs        []string
		createFailures   int32
		updateFailures   int32
		parentFailures   int32
		failAddress      string
	}{
		{
			name:    "retries parent creation and skips occupied addresses at startup",
			network: "remote-network",
			initial: []corev1.Service{{ObjectMeta: metav1.ObjectMeta{
				Namespace: "default", Name: "httpbin", Labels: map[string]string{"global": "true"},
			}}},
			initialAddresses: []networking.IPAddress{{ObjectMeta: metav1.ObjectMeta{Name: "10.0.0.1"}}},
			parentFailures:   1,
			wantAddresses:    []string{"10.0.0.1", "10.0.0.2"},
		},
		{
			name:    "retries a transient allocation error",
			network: "remote-network",
			initial: []corev1.Service{{ObjectMeta: metav1.ObjectMeta{
				Namespace: "default", Name: "httpbin", Labels: map[string]string{"global": "true"},
			}}},
			createFailures: 1,
			wantAddresses:  []string{"10.0.0.2"},
		},
		{
			name:    "retries only the missing family after partial allocation",
			network: "remote-network",
			initial: []corev1.Service{{ObjectMeta: metav1.ObjectMeta{
				Namespace: "default", Name: "httpbin", Labels: map[string]string{"global": "true"},
			}}},
			initialCIDRs:   []string{"10.0.0.0/24", "fd00::/120"},
			createFailures: 1,
			failAddress:    "fd00::1",
			wantAddresses:  []string{"10.0.0.1", "fd00::2"},
		},
		{
			name:    "adds a missing family when its pool becomes available",
			network: "remote-network",
			initial: []corev1.Service{{ObjectMeta: metav1.ObjectMeta{
				Namespace: "default", Name: "httpbin", Labels: map[string]string{"global": "true"},
			}}},
			initialCIDRs:  []string{"10.0.0.0/24"},
			lateCIDRs:     []string{"fd00::/120"},
			beforeChanges: []string{"10.0.0.1"},
			wantAddresses: []string{"10.0.0.1", "fd00::1"},
		},
		{
			name:    "retries a transient reactivation error",
			network: "remote-network",
			initial: []corev1.Service{{ObjectMeta: metav1.ObjectMeta{
				Namespace: "default", Name: "httpbin", Labels: map[string]string{"global": "true"},
			}}},
			initialAddresses: []networking.IPAddress{retiredAddress},
			updateFailures:   1,
			wantAddresses:    []string{"10.0.0.42"},
		},
		{
			name:    "retries a transient retirement error",
			network: "remote-network",
			initial: []corev1.Service{{ObjectMeta: metav1.ObjectMeta{
				Namespace: "default", Name: "httpbin", Labels: map[string]string{"global": "true"},
			}}},
			deletes:        []types.NamespacedName{{Namespace: "default", Name: "httpbin"}},
			beforeChanges:  []string{"10.0.0.1"},
			updateFailures: 1,
		},
		{
			name:    "allocates for an existing service when a pool becomes available",
			network: "remote-network",
			initial: []corev1.Service{{ObjectMeta: metav1.ObjectMeta{
				Namespace: "default", Name: "httpbin", Labels: map[string]string{"global": "true"},
			}}},
			lateCIDRs:     []string{"10.0.0.0/24"},
			wantAddresses: []string{"10.0.0.1"},
		},
		{
			name:    "allocates for a remote global Service",
			network: "remote-network",
			initial: []corev1.Service{{ObjectMeta: metav1.ObjectMeta{
				Namespace: "default", Name: "httpbin", Labels: map[string]string{"global": "true"},
			}}},
			wantAddresses: []string{"10.0.0.1"},
		},
		{
			name:    "allocates a freed address when the pool was exhausted",
			network: "remote-network",
			initial: []corev1.Service{{ObjectMeta: metav1.ObjectMeta{
				Namespace: "default", Name: "httpbin", Labels: map[string]string{"global": "true"},
			}}},
			initialCIDRs: []string{"10.0.0.0/30"},
			initialAddresses: []networking.IPAddress{
				{ObjectMeta: metav1.ObjectMeta{Name: "10.0.0.1"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "10.0.0.2"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "10.0.0.3"}},
			},
			deleteAddresses: []string{"10.0.0.1"},
			beforeChanges:   []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"},
			wantAddresses:   []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"},
		},
		{
			name:    "reuses a previously allocated address",
			network: "remote-network",
			initial: []corev1.Service{{ObjectMeta: metav1.ObjectMeta{
				Namespace: "default", Name: "httpbin", Labels: map[string]string{"global": "true"},
			}}},
			initialAddresses: []networking.IPAddress{{
				ObjectMeta: metav1.ObjectMeta{
					Name: "10.0.0.42",
					Labels: map[string]string{
						networking.LabelManagedBy:            "remote-service-controller.istio.io",
						"networking.istio.io/remote-ns":      "default",
						"networking.istio.io/remote-service": "httpbin",
						"networking.istio.io/remote-network": "remote-network",
					},
				},
				Spec: networking.IPAddressSpec{ParentRef: &networking.ParentReference{
					Resource: "services", Namespace: "default", Name: "httpbin",
				}},
			}},
			wantAddresses: []string{"10.0.0.42"},
		},
		{
			name:    "ignores a remote local Service",
			network: "remote-network",
			initial: []corev1.Service{{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "httpbin"}}},
		},
		{
			name:    "allocates when a remote Service moves from local to global",
			network: "remote-network",
			initial: []corev1.Service{{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "httpbin"}}},
			updates: []corev1.Service{{ObjectMeta: metav1.ObjectMeta{
				Namespace: "default", Name: "httpbin", Labels: map[string]string{"global": "true"},
			}}},
			wantAddresses: []string{"10.0.0.1"},
		},
		{
			name:    "removes the allocated address when a global Service becomes local",
			network: "remote-network",
			initial: []corev1.Service{{ObjectMeta: metav1.ObjectMeta{
				Namespace: "default", Name: "httpbin", Labels: map[string]string{"global": "true"},
			}}},
			updates:       []corev1.Service{{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "httpbin"}}},
			beforeChanges: []string{"10.0.0.1"},
		},
		{
			name:    "removes the allocated address when a global Service is deleted",
			network: "remote-network",
			initial: []corev1.Service{{ObjectMeta: metav1.ObjectMeta{
				Namespace: "default", Name: "httpbin", Labels: map[string]string{"global": "true"},
			}}},
			deletes:       []types.NamespacedName{{Namespace: "default", Name: "httpbin"}},
			beforeChanges: []string{"10.0.0.1"},
		},
		{
			name:    "ignores a local-to-global update on the local network",
			network: "local-network",
			initial: []corev1.Service{{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "httpbin"}}},
			updates: []corev1.Service{{ObjectMeta: metav1.ObjectMeta{
				Namespace: "default", Name: "httpbin", Labels: map[string]string{"global": "true"},
			}}},
		},
		{
			name:    "ignores a global Service on the local network",
			network: "local-network",
			initial: []corev1.Service{{ObjectMeta: metav1.ObjectMeta{
				Namespace: "default", Name: "httpbin", Labels: map[string]string{"global": "true"},
			}}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			namespace := func(network string) *corev1.Namespace {
				return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
					Name: "istio-system", Labels: map[string]string{"topology.istio.io/network": network},
				}}
			}
			localObjects := []runtime.Object{namespace("local-network")}
			initialCIDRs := tt.initialCIDRs
			if initialCIDRs == nil && len(tt.lateCIDRs) == 0 {
				initialCIDRs = []string{"10.0.0.0/24"}
			}
			if len(initialCIDRs) > 0 {
				localObjects = append(localObjects, &networking.ServiceCIDR{
					ObjectMeta: metav1.ObjectMeta{Name: "test"},
					Spec:       networking.ServiceCIDRSpec{CIDRs: initialCIDRs},
				})
			}
			for _, address := range tt.initialAddresses {
				localObjects = append(localObjects, address.DeepCopy())
			}
			client := kube.NewFakeClient(localObjects...)
			var createFailures, updateFailures, parentCreates atomic.Int32
			client.Kube().(*clientfake.Clientset).PrependReactor("create", "configmaps", func(action clienttesting.Action) (bool, runtime.Object, error) {
				parent := action.(clienttesting.CreateAction).GetObject().(*corev1.ConfigMap)
				if parent.Name == remoteServiceIPParentConfigMap && parentCreates.Add(1) <= tt.parentFailures {
					return true, nil, apierrors.NewServiceUnavailable("temporary parent creation failure")
				}
				return false, nil, nil
			})
			client.Kube().(*clientfake.Clientset).PrependReactor("create", "ipaddresses", func(action clienttesting.Action) (bool, runtime.Object, error) {
				address := action.(clienttesting.CreateAction).GetObject().(*networking.IPAddress)
				if tt.createFailures > 0 && (tt.failAddress == "" || address.Name == tt.failAddress) && createFailures.Add(1) <= tt.createFailures {
					return true, nil, apierrors.NewServiceUnavailable("temporary allocation failure")
				}
				return false, nil, nil
			})
			client.Kube().(*clientfake.Clientset).PrependReactor("update", "ipaddresses", func(clienttesting.Action) (bool, runtime.Object, error) {
				if tt.updateFailures > 0 && updateFailures.Add(1) <= tt.updateFailures {
					return true, nil, apierrors.NewServiceUnavailable("temporary update failure")
				}
				return false, nil, nil
			})
			remoteObjects := []runtime.Object{namespace(tt.network), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}}
			for _, service := range tt.initial {
				remoteObjects = append(remoteObjects, service.DeepCopy())
			}
			remote := kube.NewFakeClient(remoteObjects...)
			t.Cleanup(client.Shutdown)
			t.Cleanup(remote.Shutdown)
			stop := test.NewStop(t)
			meshConfig := mesh.DefaultMeshConfig()
			meshConfig.ServiceScopeConfigs = []*meshapi.MeshConfig_ServiceScopeConfigs{{
				ServicesSelector: &meshapi.LabelSelector{MatchLabels: map[string]string{"global": "true"}},
				Scope:            meshapi.MeshConfig_ServiceScopeConfigs_GLOBAL,
			}}
			watcher := meshwatcher.NewTestWatcher(meshConfig)
			mc := multicluster.NewController(multicluster.ControllerOptions{
				Client: client, ClusterID: "local", SystemNamespace: "istio-system", MeshConfig: watcher,
				ClientBuilder: func([]byte, cluster.ID, ...func(*rest.Config)) (kube.Client, error) {
					return remote, nil
				},
			})
			allocator := NewIPAllocator(client, stop, mc, watcher)
			assert.NoError(t, mc.Run(stop))
			client.RunAndWait(stop)
			go allocator.Run(stop)
			assert.EventuallyEqual(t, allocator.queue.HasSynced, true)
			assert.EventuallyEqual(t, allocator.globalServices.HasSynced, true)
			_, err := client.Kube().CoreV1().Secrets("istio-system").Create(context.Background(),
				makeSecret("istio-system", "remote", clusterCredential{clusterID: "remote", kubeconfig: []byte("remote")}), metav1.CreateOptions{})
			assert.NoError(t, err)
			t.Cleanup(func() {
				assert.NoError(t, client.Kube().CoreV1().Secrets("istio-system").Delete(context.Background(), "remote", metav1.DeleteOptions{}))
				assert.EventuallyEqual(t, func() bool { return mc.GetRemoteKubeClient("remote") == nil }, true)
			})
			assert.EventuallyEqual(t, func() int { return len(allocator.globalServices.List()) }, len(tt.initial))
			addressNames := func() []string {
				addresses, err := client.Kube().NetworkingV1beta1().IPAddresses().List(context.Background(), metav1.ListOptions{})
				assert.NoError(t, err)
				var names []string
				for _, address := range addresses.Items {
					if address.Annotations[constants.RemoteServiceRetiredAtAnnotation] != "" {
						continue
					}
					names = append(names, address.Name)
				}
				return names
			}
			if len(tt.lateCIDRs) > 0 {
				assert.EventuallyEqual(t, addressNames, tt.beforeChanges, retry.Converge(5))
				_, err := client.Kube().NetworkingV1beta1().ServiceCIDRs().Create(context.Background(), &networking.ServiceCIDR{
					ObjectMeta: metav1.ObjectMeta{Name: "late"},
					Spec:       networking.ServiceCIDRSpec{CIDRs: tt.lateCIDRs},
				}, metav1.CreateOptions{})
				assert.NoError(t, err)
			}
			if len(tt.updates) > 0 || len(tt.deletes) > 0 || len(tt.deleteAddresses) > 0 {
				initialScopes := make(map[types.NamespacedName]model.ServiceScope)
				for _, service := range tt.initial {
					scope := model.Local
					if service.Labels["global"] == "true" {
						scope = model.Global
					}
					initialScopes[types.NamespacedName{Namespace: service.Namespace, Name: service.Name}] = scope
				}
				assert.EventuallyEqual(t, func() map[types.NamespacedName]model.ServiceScope {
					scopes := make(map[types.NamespacedName]model.ServiceScope)
					for _, service := range allocator.globalServices.List() {
						scopes[service.service] = service.serviceScope
					}
					return scopes
				}, initialScopes)
				initialNames := tt.beforeChanges
				if initialNames == nil {
					for _, address := range tt.initialAddresses {
						initialNames = append(initialNames, address.Name)
					}
				}
				assert.EventuallyEqual(t, addressNames, initialNames, retry.Converge(5))
			}
			for _, name := range tt.deleteAddresses {
				assert.NoError(t, client.Kube().NetworkingV1beta1().IPAddresses().Delete(context.Background(), name, metav1.DeleteOptions{}))
				assert.EventuallyEqual(t, func() map[string]string {
					address, err := client.Kube().NetworkingV1beta1().IPAddresses().Get(context.Background(), name, metav1.GetOptions{})
					if err != nil {
						return nil
					}
					return address.Labels
				}, map[string]string{
					networking.LabelManagedBy:             "remote-service-controller.istio.io",
					constants.RemoteServiceNamespaceLabel: "default",
					constants.RemoteServiceNameLabel:      "httpbin",
					constants.RemoteServiceNetworkLabel:   tt.network,
				})
			}
			for _, update := range tt.updates {
				service, err := remote.Kube().CoreV1().Services(update.Namespace).Get(context.Background(), update.Name, metav1.GetOptions{})
				assert.NoError(t, err)
				service.Labels = update.Labels
				_, err = remote.Kube().CoreV1().Services(update.Namespace).Update(context.Background(), service, metav1.UpdateOptions{})
				assert.NoError(t, err)
				wantScope := model.Local
				if update.Labels["global"] == "true" {
					wantScope = model.Global
				}
				assert.EventuallyEqual(t, func() bool {
					for _, current := range allocator.globalServices.List() {
						if current.service.Namespace == update.Namespace && current.service.Name == update.Name {
							return current.serviceScope == wantScope
						}
					}
					return false
				}, true)
			}
			for _, service := range tt.deletes {
				assert.NoError(t, remote.Kube().CoreV1().Services(service.Namespace).Delete(context.Background(), service.Name, metav1.DeleteOptions{}))
				assert.EventuallyEqual(t, func() bool {
					for _, current := range allocator.globalServices.List() {
						if current.service == service {
							return false
						}
					}
					return true
				}, true)
			}
			assert.EventuallyEqual(t, addressNames, tt.wantAddresses, retry.Converge(5))
			if tt.parentFailures > 0 {
				assert.Equal(t, parentCreates.Load() > tt.parentFailures, true)
				parent, err := client.Kube().CoreV1().ConfigMaps("istio-system").Get(t.Context(), remoteServiceIPParentConfigMap, metav1.GetOptions{})
				assert.NoError(t, err)
				allocated, err := client.Kube().NetworkingV1beta1().IPAddresses().Get(t.Context(), "10.0.0.2", metav1.GetOptions{})
				assert.NoError(t, err)
				assert.Equal(t, allocated.Spec.ParentRef, &networking.ParentReference{
					Resource: "configmaps", Namespace: parent.Namespace, Name: parent.Name,
				})
			}
			if tt.createFailures > 0 {
				assert.Equal(t, createFailures.Load() >= tt.createFailures, true)
			}
			if tt.updateFailures > 0 {
				assert.Equal(t, updateFailures.Load() > tt.updateFailures, true)
			}
		})
	}
}

func TestIPAllocatorAllocateMissingCIDR(t *testing.T) {
	client := kube.NewFakeClient()
	ipallocator := &IPAllocator{
		ipAddressWriter: kclient.NewWriteClient[*networking.IPAddress](client),
		usedAddresses:   make(map[netip.Addr]bool),
	}
	assert.Equal(t, ipallocator.allocate(&GlobalService{}, nil) != nil, true)

	addresses, err := client.Kube().NetworkingV1beta1().IPAddresses().List(context.Background(), metav1.ListOptions{})
	assert.NoError(t, err)
	assert.Equal(t, len(addresses.Items), 0)
}

func TestIPAllocatorPoolCIDRRemoval(t *testing.T) {
	for _, tt := range []struct {
		name         string
		cidrs        []string
		advance      int
		deletedCIDRs []string
		want         []string
	}{
		{
			name:         "deletes the last CIDR while another remains",
			cidrs:        []string{"10.0.0.0/30", "10.1.0.0/30"},
			deletedCIDRs: []string{"10.1.0.0/30"},
			want:         []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "invalid IP", "10.0.0.1"},
		},
		{
			name:         "deletes the active CIDR",
			cidrs:        []string{"10.0.0.0/30", "10.1.0.0/30"},
			deletedCIDRs: []string{"10.0.0.0/30"},
			want:         []string{"10.1.0.1", "10.1.0.2", "10.1.0.3", "invalid IP", "10.1.0.1"},
		},
		{
			name:         "continues allocating when the active CIDR moves",
			cidrs:        []string{"10.0.0.0/31", "10.1.0.0/31", "10.2.0.0/29"},
			advance:      6,
			deletedCIDRs: []string{"10.0.0.0/31"},
			want:         []string{"10.2.0.5", "10.2.0.6", "10.2.0.7", "10.1.0.1"},
		},
		{
			name:         "deletes the active CIDR after exhausting its range",
			cidrs:        []string{"10.0.0.0/31", "10.1.0.0/31", "10.2.0.0/30"},
			advance:      1,
			deletedCIDRs: []string{"10.0.0.0/31"},
			want:         []string{"10.2.0.1", "10.2.0.2", "10.2.0.3", "10.1.0.1"},
		},
		{
			name:         "repeated and unknown CIDR deletions are harmless",
			cidrs:        []string{"10.0.0.0/30", "10.1.0.0/30", "10.2.0.0/30"},
			deletedCIDRs: []string{"10.1.0.0/30", "10.1.0.0/30", "10.3.0.0/30", "10.2.0.0/30"},
			want:         []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "invalid IP", "10.0.0.1"},
		},
		{
			name:         "deletes every CIDR",
			cidrs:        []string{"10.0.0.0/30"},
			deletedCIDRs: []string{"10.0.0.0/30"},
			want:         []string{"invalid IP"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pool := allocator{cidrIndex: make(map[netip.Prefix]int)}
			for _, cidr := range tt.cidrs {
				pool.add(netip.MustParsePrefix(cidr))
			}
			for range tt.advance {
				assert.Equal(t, pool.next().IsValid(), true)
			}
			for _, cidr := range tt.deletedCIDRs {
				pool.remove(netip.MustParsePrefix(cidr))
			}
			for _, want := range tt.want {
				assert.Equal(t, pool.next().String(), want)
			}
		})
	}
}

func TestIPAllocatorAllocate(t *testing.T) {
	address := func(ip string) networking.IPAddress {
		return networking.IPAddress{
			ObjectMeta: metav1.ObjectMeta{Name: ip},
		}
	}
	shortCIDR := netip.MustParsePrefix("10.0.0.0/28")
	var exhaustedAddresses []networking.IPAddress
	for addr := shortCIDR.Addr().Next(); shortCIDR.Contains(addr); addr = addr.Next() {
		exhaustedAddresses = append(exhaustedAddresses, address(addr.String()))
	}
	tests := []struct {
		name       string
		cidrs      []string
		initial    []networking.IPAddress
		want       []networking.IPAddress
		staleCache bool
		wantError  bool
	}{
		{
			name:  "creates next address",
			cidrs: []string{"10.0.0.0/24"},
			want:  []networking.IPAddress{address("10.0.0.1")},
		},
		{
			name:      "exhausted /28 creates no IPAddress",
			cidrs:     []string{shortCIDR.String()},
			initial:   exhaustedAddresses,
			want:      exhaustedAddresses,
			wantError: true,
		},
		{
			name:    "skips used address",
			cidrs:   []string{"10.0.0.0/24"},
			initial: []networking.IPAddress{address("10.0.0.1")},
			want: []networking.IPAddress{
				address("10.0.0.1"),
				address("10.0.0.2"),
			},
		},
		{
			name:    "retries existing IPAddress",
			cidrs:   []string{"10.0.0.0/24"},
			initial: []networking.IPAddress{address("10.0.0.1")},
			want: []networking.IPAddress{
				address("10.0.0.1"),
				address("10.0.0.2"),
			},
			staleCache: true,
		},
		{
			name:    "uses next CIDR when first range is used",
			cidrs:   []string{"10.0.0.0/31", "10.1.0.0/24"},
			initial: []networking.IPAddress{address("10.0.0.1")},
			want: []networking.IPAddress{
				address("10.0.0.1"),
				address("10.1.0.1"),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objects []runtime.Object
			for _, initial := range tt.initial {
				objects = append(objects, initial.DeepCopy())
			}
			client := kube.NewFakeClient(objects...)
			ipallocator := &IPAllocator{
				ipAddressWriter: kclient.NewWriteClient[*networking.IPAddress](client),
				usedAddresses:   make(map[netip.Addr]bool),
				ipAddressParent: networking.ParentReference{
					Resource: "configmaps", Namespace: "istio-system", Name: remoteServiceIPParentConfigMap,
				},
			}
			ipallocator.v4Allocator = allocator{
				cidrIndex: make(map[netip.Prefix]int),
			}
			for _, cidr := range tt.cidrs {
				ipallocator.v4Allocator.add(netip.MustParsePrefix(cidr))
			}
			if !tt.staleCache {
				for _, initial := range tt.initial {
					ipallocator.usedAddresses[netip.MustParseAddr(initial.Name)] = true
				}
			}
			service := &GlobalService{
				service: types.NamespacedName{Namespace: "default", Name: "httpbin"},
				network: "remote-network",
			}
			assert.Equal(t, ipallocator.allocate(service, nil) != nil, tt.wantError)

			addresses, err := client.Kube().NetworkingV1beta1().IPAddresses().List(context.Background(), metav1.ListOptions{})
			assert.NoError(t, err)
			got := make(map[string]networking.IPAddress)
			for _, actual := range addresses.Items {
				actual.TypeMeta = metav1.TypeMeta{}
				actual.ManagedFields = nil
				got[actual.Name] = actual
			}
			want := make(map[string]networking.IPAddress)
			initialNames := make(map[string]bool)
			for _, initial := range tt.initial {
				initialNames[initial.Name] = true
			}
			for _, expected := range tt.want {
				if !initialNames[expected.Name] {
					expected.Labels = map[string]string{
						networking.LabelManagedBy:            "remote-service-controller.istio.io",
						"networking.istio.io/remote-ns":      "default",
						"networking.istio.io/remote-service": "httpbin",
						"networking.istio.io/remote-network": "remote-network",
					}
					expected.Spec.ParentRef = &networking.ParentReference{
						Group:     "",
						Resource:  "configmaps",
						Namespace: "istio-system",
						Name:      remoteServiceIPParentConfigMap,
					}
				}
				want[expected.Name] = expected
			}
			assert.Equal(t, got, want)
		})
	}
}
