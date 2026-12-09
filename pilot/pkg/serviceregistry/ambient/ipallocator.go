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
	"errors"
	"fmt"
	"math"
	"net/netip"
	"time"

	corev1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	typedcore "k8s.io/client-go/kubernetes/typed/core/v1"
	typednetworking "k8s.io/client-go/kubernetes/typed/networking/v1beta1"

	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/kube/kclient"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/log"
	"istio.io/istio/pkg/network"

	"istio.io/api/label"
	"istio.io/istio/pkg/kube/multicluster"
	"istio.io/istio/pkg/ptr"

	"istio.io/istio/pilot/pkg/model"
)

var ipalog = log.RegisterScope("ambient-ipallocator", "ambient IP allocator")

// This is the name of the ConfigMap used as a dummy parent for IPAddress
// resources allocated for remote services. It ensure that the parentRef
// used in the IPAddresses are a valid resource reference in this cluster.
const remoteServiceIPParentConfigMap = "istio-remote-service-ip-parent"

type clusterNetwork struct {
	cluster cluster.ID
	network network.ID
}

func (g clusterNetwork) ResourceName() string {
	return fmt.Sprintf("%s/%s", g.network, g.cluster)
}

func systemNamespaceNetwork(ctx krt.HandlerContext, cluster cluster.ID, systemNamespace string, namespaces krt.Collection[*corev1.Namespace]) *clusterNetwork {
	ns := ptr.Flatten(krt.FetchOne(ctx, namespaces, krt.FilterKey(systemNamespace)))
	if ns == nil {
		return nil
	}
	nw, f := ns.Labels[label.TopologyNetwork.Name]
	if !f {
		return nil
	}
	return &clusterNetwork{
		cluster: cluster,
		network: network.ID(nw),
	}
}

func ClusterNetworksCollection(mc *multicluster.Controller, systemNamespace string, opts krt.OptionsBuilder) krt.Collection[clusterNetwork] {
	configCluster := mc.ConfigCluster()
	localNamespaces := configCluster.Namespaces()

	localClusterNetwork := krt.NewSingleton(func(ctx krt.HandlerContext) *clusterNetwork {
		return systemNamespaceNetwork(ctx, configCluster.ID(), systemNamespace, localNamespaces)
	}, opts.WithName("LocalClusterNetworkMapping")...)

	clusterNetworks := multicluster.NestedCollectionFromLocalAndRemote(
		mc,
		localClusterNetwork.AsCollection(),
		func(ctx krt.HandlerContext, c multicluster.ClusterCollections) *krt.Collection[clusterNetwork] {
			opts := []krt.CollectionOption{
				krt.WithName(fmt.Sprintf("RemoteClusterNetworkMapping[%s]", c.ID())),
				krt.WithDebugging(opts.Debugger()),
				krt.WithStop(c.GetStop()),
			}
			return ptr.Of(krt.NewSingleton(func(ctx krt.HandlerContext) *clusterNetwork {
				return systemNamespaceNetwork(ctx, c.ID(), systemNamespace, c.Namespaces())
			}, opts...).AsCollection())
		},
		"PerClusterNetworksMapping",
		opts)
	return krt.NestedJoinWithMergeCollection(
		clusterNetworks,
		func(ns []clusterNetwork) *clusterNetwork {
			return &ns[0]
		},
		opts.WithName("ClusterNetworksMapping")...)
}

type GlobalService struct {
	service      types.NamespacedName
	cluster      cluster.ID
	network      network.ID
	serviceScope model.ServiceScope
}

func (g GlobalService) ResourceName() string {
	return fmt.Sprintf("%s/%s/%s/%s", g.network, g.cluster, g.service.Namespace, g.service.Name)
}

func (g GlobalService) String() string {
	return fmt.Sprintf("%s/%s/%s", g.network, g.service.Namespace, g.service.Name)
}

func clusterGlobalServices(ctx krt.HandlerContext, cluster cluster.ID, clusterNetworkIndex krt.Index[cluster.ID, clusterNetwork], meshConfig krt.Singleton[MeshConfig], namespaces krt.Collection[*corev1.Namespace], svc *corev1.Service) *GlobalService {
	serviceScope := model.Local
	meshCfg := krt.FetchOne(ctx, meshConfig.AsCollection())
	if meshCfg != nil {
		serviceScope = matchServiceScope(ctx, meshCfg, namespaces, svc)
	}
	clusterNetworks := clusterNetworkIndex.Fetch(ctx, cluster)
	if len(clusterNetworks) == 0 {
		return nil
	}
	return &GlobalService{
		service:      types.NamespacedName{Namespace: svc.Namespace, Name: svc.Name},
		cluster:      cluster,
		network:      clusterNetworks[0].network,
		serviceScope: serviceScope,
	}
}

func GlobalServicesCollection(mc *multicluster.Controller, meshConfig krt.Singleton[MeshConfig], clusterNetworks krt.Collection[clusterNetwork], opts krt.OptionsBuilder) krt.Collection[GlobalService] {
	clusterNetworkIndex := krt.NewIndex(clusterNetworks, "clusterNetworkIndex", func(o clusterNetwork) []cluster.ID {
		return []cluster.ID{o.cluster}
	})

	configCluster := mc.ConfigCluster()
	localClusterNamespaces := configCluster.Namespaces()
	localClusterGlobalServices := krt.NewCollection(configCluster.Services(), func(ctx krt.HandlerContext, svc *corev1.Service) *GlobalService {
		return clusterGlobalServices(ctx, configCluster.ID(), clusterNetworkIndex, meshConfig, localClusterNamespaces, svc)
	}, append(
		opts.WithName("LocalClusterGlobalServices"),
		krt.WithMetadata(krt.Metadata{
			multicluster.ClusterKRTMetadataKey: configCluster.ID(),
		}),
	)...)

	globalServices := multicluster.NestedCollectionFromLocalAndRemote(
		mc,
		localClusterGlobalServices,
		func(ctx krt.HandlerContext, c multicluster.ClusterCollections) *krt.Collection[GlobalService] {
			opts := []krt.CollectionOption{
				krt.WithName(fmt.Sprintf("RemoteClusterNetworkMapping[%s]", c.ID())),
				krt.WithDebugging(opts.Debugger()),
				krt.WithStop(c.GetStop()),
			}

			return ptr.Of(krt.NewCollection(c.Services(), func(ctx krt.HandlerContext, svc *corev1.Service) *GlobalService {
				return clusterGlobalServices(ctx, c.ID(), clusterNetworkIndex, meshConfig, c.Namespaces(), svc)
			}, opts...))
		},
		"PerClusterGlobalServices",
		opts)
	return krt.NestedJoinWithMergeCollection(
		globalServices,
		func(gs []GlobalService) *GlobalService {
			return &gs[0]
		},
		opts.WithName("GlobalServices")...)
}

// When do we allocate a new IP address for the service?
//
// We allocate a new IP address when all of the following is true:
// * There is a service definition with a global service scope
// * There is no service definition on the local network
//
//
// When do we release an IP address we allocated for a service?
//
// We release an IP address when all of the following is true:
// * There is no service definitions for the service in any cluster
//
//
// How do we trigger those conditions based on the collection returned by
// GlobalServicesCollection?
//
// * When a new service added/updated we check:
//    - is the service scope global?
//    - is the service on a remote network?
//    - did we already allocate an IP address for this service?
// * When a service get deleted we check:
//    - is it the last service definition?

type allocator struct {
	cidrIndex   map[netip.Prefix]int
	cidrs       []netip.Prefix
	currentCidr int
	nextAddress netip.Addr
}

func (a *allocator) empty() bool {
	return len(a.cidrs) == 0
}

func (a *allocator) next() netip.Addr {
	for i := 0; i < len(a.cidrs); i++ {
		c := a.cidrs[a.currentCidr]
		if a.nextAddress.IsValid() && c.Contains(a.nextAddress) {
			addr := a.nextAddress
			a.nextAddress = a.nextAddress.Next()
			return addr
		}
		a.nextCidr()
	}
	return netip.Addr{}
}

func (a *allocator) add(cidr netip.Prefix) {
	if !cidr.IsValid() {
		return
	}
	if _, exists := a.cidrIndex[cidr]; exists {
		return
	}
	a.cidrs = append(a.cidrs, cidr)
	a.cidrIndex[cidr] = len(a.cidrs) - 1
	if len(a.cidrs) == 1 {
		a.currentCidr = 0
		a.nextAddress = cidr.Addr().Next()
	}
}

func (a *allocator) nextCidr() {
	if len(a.cidrs) > 0 {
		a.currentCidr = (a.currentCidr + 1) % len(a.cidrs)
		c := a.cidrs[a.currentCidr]
		a.nextAddress = c.Addr().Next()
	}
}

func (a *allocator) remove(cidr netip.Prefix) {
	if !cidr.IsValid() {
		return
	}

	ci, exists := a.cidrIndex[cidr]
	if !exists {
		return
	}

	last := len(a.cidrs) - 1
	removedCurrent := a.currentCidr == ci
	a.cidrs[ci] = a.cidrs[last]
	a.cidrs = a.cidrs[:last]
	delete(a.cidrIndex, cidr)

	// If we have no CIDRs left
	if len(a.cidrIndex) == 0 {
		a.nextAddress = netip.Addr{}
		a.currentCidr = 0
		return
	}

	if ci < len(a.cidrs) {
		a.cidrIndex[a.cidrs[ci]] = ci
	}

	if removedCurrent {
		a.currentCidr = ci % len(a.cidrs)
		a.nextAddress = a.cidrs[a.currentCidr].Addr().Next()
	} else if a.currentCidr == last {
		a.currentCidr = ci
	}
}

type IPAllocator struct {
	queue                 controllers.Queue
	ipAddressCollection   krt.Collection[*networking.IPAddress]
	ipAddressWriter       kclient.Writer[*networking.IPAddress]
	ipAddressClient       typednetworking.IPAddressInterface
	configMapClient       typedcore.ConfigMapInterface
	ipAddressParent       networking.ParentReference
	serviceCidrCollection krt.Collection[*networking.ServiceCIDR]
	v4Allocator           allocator
	v6Allocator           allocator
	usedAddresses         map[netip.Addr]bool
	globalServices        krt.Collection[GlobalService]
	localClusterNetwork   krt.Singleton[clusterNetwork]
	serviceAddressIndex   krt.Index[GlobalService, *networking.IPAddress]
}

type retiredIPAddressCleanup struct{}

type serviceAllocation struct {
	service types.NamespacedName
	network network.ID
}

func NewIPAllocator(client kube.Client, stop <-chan struct{}, mc *multicluster.Controller, meshConfig krt.Singleton[MeshConfig]) *IPAllocator {
	if client == nil {
		return nil
	}

	configCluster := mc.ConfigCluster()
	localNamespaces := configCluster.Namespaces()
	localClusterNetwork := krt.NewSingleton(func(ctx krt.HandlerContext) *clusterNetwork {
		return systemNamespaceNetwork(ctx, configCluster.ID(), meshConfig.Get().RootNamespace, localNamespaces)
	}, krt.WithName("LocalClusterNetwork"), krt.WithStop(stop))
	clusterNetworks := ClusterNetworksCollection(mc, "istio-system", krt.NewOptionsBuilder(stop, "ClusterNetworks", nil))

	ipallocator := IPAllocator{
		ipAddressCollection: krt.WrapClient(kclient.New[*networking.IPAddress](client), krt.WithStop(stop)),
		ipAddressWriter:     kclient.NewWriteClient[*networking.IPAddress](client),
		ipAddressClient:     client.Kube().NetworkingV1beta1().IPAddresses(),
		configMapClient:     client.Kube().CoreV1().ConfigMaps(meshConfig.Get().RootNamespace),
		ipAddressParent: networking.ParentReference{
			Resource:  "configmaps",
			Namespace: meshConfig.Get().RootNamespace,
			Name:      remoteServiceIPParentConfigMap,
		},
		serviceCidrCollection: krt.WrapClient(kclient.New[*networking.ServiceCIDR](client), krt.WithStop(stop)),
		v4Allocator:           allocator{cidrIndex: make(map[netip.Prefix]int)},
		v6Allocator:           allocator{cidrIndex: make(map[netip.Prefix]int)},
		usedAddresses:         make(map[netip.Addr]bool),
		globalServices:        GlobalServicesCollection(mc, meshConfig, clusterNetworks, krt.NewOptionsBuilder(stop, "GlobalServices", nil)),
		localClusterNetwork:   localClusterNetwork,
	}
	ipallocator.queue = controllers.NewQueue("ambient-ipallocator",
		controllers.WithGenericReconciler(ipallocator.reconcile), controllers.WithMaxAttempts(math.MaxInt))
	ipalog.Debug("IP allocator initialized; queue is awaiting Run")

	ipallocator.globalServices.RegisterBatch(func(events []krt.Event[GlobalService]) {
		ipalog.Debugf("enqueueing %d GlobalService events", len(events))
		ipallocator.queue.Add(&events)
	}, true)

	ipallocator.ipAddressCollection.RegisterBatch(func(events []krt.Event[*networking.IPAddress]) {
		ipalog.Debugf("enqueueing %d IPAddress events", len(events))
		ipallocator.queue.Add(&events)
	}, true)

	ipallocator.serviceCidrCollection.RegisterBatch(func(events []krt.Event[*networking.ServiceCIDR]) {
		ipalog.Debugf("enqueueing %d ServiceCIDR events", len(events))
		ipallocator.queue.Add(&events)
	}, true)

	serviceAddressIndex := krt.NewIndex(ipallocator.ipAddressCollection, "serviceAddressIndex", func(address *networking.IPAddress) []GlobalService {
		labels := address.Labels
		if labels[networking.LabelManagedBy] != "remote-service-controller.istio.io" {
			return nil
		}
		return []GlobalService{{
			service: types.NamespacedName{
				Namespace: labels[constants.RemoteServiceNamespaceLabel],
				Name:      labels[constants.RemoteServiceNameLabel],
			},
			network: network.ID(labels[constants.RemoteServiceNetworkLabel]),
		}}
	})
	ipallocator.serviceAddressIndex = serviceAddressIndex
	localClusterNetwork.AsCollection().RegisterBatch(func([]krt.Event[clusterNetwork]) {
		ipallocator.enqueueServices()
	}, false)

	return &ipallocator
}

func (a *IPAllocator) Run(stop <-chan struct{}) {
	ipalog.Debug("waiting for IP allocator collections to sync")
	if !kube.WaitForCacheSync("ambient-ipallocator", stop,
		a.ipAddressCollection.HasSynced,
		a.serviceCidrCollection.HasSynced,
		a.globalServices.HasSynced,
		a.localClusterNetwork.AsCollection().HasSynced,
	) {
		a.queue.ShutDownEarly()
		return
	}
	if err := wait.PollUntilContextCancel(wait.ContextForChannel(stop), time.Second, true, func(ctx context.Context) (bool, error) {
		if err := a.ensureIPParentConfigMap(ctx); err != nil {
			ipalog.Warnf("failed to ensure IPAddress parent ConfigMap: %v", err)
			return false, nil
		}
		return true, nil
	}); err != nil {
		a.queue.ShutDownEarly()
		return
	}
	for _, cidr := range a.serviceCidrCollection.List() {
		a.addServiceCIDR(cidr)
	}
	for _, address := range a.ipAddressCollection.List() {
		addr, err := netip.ParseAddr(address.Name)
		if err != nil {
			ipalog.Debugf("can't parse IP address %s", address.Name)
			continue
		}
		a.usedAddresses[addr] = true
	}
	if features.AmbientRemoteServiceIPRetirementTimeout > 0 {
		a.queue.Add(retiredIPAddressCleanup{})
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		go func() {
			for {
				select {
				case <-ticker.C:
					a.queue.Add(retiredIPAddressCleanup{})
				case <-stop:
					return
				}
			}
		}()
	}
	ipalog.WithLabels("ipv4CIDRs", len(a.v4Allocator.cidrs), "ipv6CIDRs", len(a.v6Allocator.cidrs), "usedAddresses", len(a.usedAddresses)).Debug("starting IP allocator queue with warmed state")
	a.queue.Run(stop)
	_ = a.queue.WaitForClose(0)
}

func (a *IPAllocator) ensureIPParentConfigMap(ctx context.Context) error {
	_, err := a.configMapClient.Get(ctx, a.ipAddressParent.Name, metav1.GetOptions{})
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	_, err = a.configMapClient.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      a.ipAddressParent.Name,
			Namespace: a.ipAddressParent.Namespace,
		},
	}, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

func (a *IPAllocator) reconcile(item any) error {
	ipalog.Debugf("processing queued allocator batch of type %T", item)
	switch events := item.(type) {
	case serviceAllocation:
		service := GlobalService{service: events.service, network: events.network}
		for _, current := range a.globalServices.List() {
			if current.service == events.service && current.network == events.network && current.serviceScope == model.Global {
				return a.addGlobalService(&current, a.localClusterNetwork)
			}
		}
		return a.removeGlobalService(&service)
	case retiredIPAddressCleanup:
		a.cleanupRetiredIPAddresses()
	case *[]krt.Event[GlobalService]:
		a.handleGlobalServiceEvents(*events)
	case *[]krt.Event[*networking.ServiceCIDR]:
		a.handleServiceCIDREvents(*events)
		a.enqueueServices()
	case *[]krt.Event[*networking.IPAddress]:
		a.handleIPAddressEvents(*events)
		for _, event := range *events {
			if event.Event == controllers.EventDelete {
				a.enqueueServices()
				break
			}
		}
	}
	return nil
}

func (a *IPAllocator) enqueueServices() {
	// Note that at the moment we go through all the global services. This
	// can be improved in the future with a separate list for services that
	// are still pending allocation.
	for _, service := range a.globalServices.List() {
		a.queue.Add(serviceAllocation{service: service.service, network: service.network})
	}
}

func (a *IPAllocator) cleanupRetiredIPAddresses() {
	timeout := features.AmbientRemoteServiceIPRetirementTimeout
	if timeout <= 0 {
		return
	}
	cutoff := time.Now().UTC().Add(-timeout)
	for _, cached := range a.ipAddressCollection.List() {
		if cached.Labels[networking.LabelManagedBy] != "remote-service-controller.istio.io" {
			continue
		}
		timestamp := cached.Annotations[constants.RemoteServiceRetiredAtAnnotation]
		if timestamp == "" {
			continue
		}
		retiredAt, err := time.Parse(time.RFC3339, timestamp)
		if err != nil {
			ipalog.Warnf("cannot expire IPAddress %s: invalid retirement timestamp %q: %v", cached.Name, timestamp, err)
			continue
		}
		if retiredAt.After(cutoff) {
			continue
		}
		address, err := a.ipAddressClient.Get(context.Background(), cached.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			ipalog.Warnf("failed to check retired IPAddress %s before deletion: %v", cached.Name, err)
			continue
		}
		if address.UID != cached.UID || address.Labels[networking.LabelManagedBy] != "remote-service-controller.istio.io" ||
			address.Annotations[constants.RemoteServiceRetiredAtAnnotation] != timestamp {
			continue
		}
		needed := false
		for _, service := range a.globalServices.List() {
			if service.serviceScope == model.Global &&
				service.service.Namespace == address.Labels[constants.RemoteServiceNamespaceLabel] &&
				service.service.Name == address.Labels[constants.RemoteServiceNameLabel] &&
				string(service.network) == address.Labels[constants.RemoteServiceNetworkLabel] {
				needed = true
				break
			}
		}
		if needed {
			continue
		}
		err = a.ipAddressClient.Delete(context.Background(), address.Name, metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{
				UID:             ptr.Of(address.UID),
				ResourceVersion: ptr.Of(address.ResourceVersion),
			},
		})
		if err != nil && !apierrors.IsNotFound(err) {
			ipalog.Warnf("failed to delete expired retired IPAddress %s: %v", address.Name, err)
			continue
		}
		ipalog.WithLabels("address", address.Name, "retiredAt", timestamp).Debug("deleted expired retired IPAddress")
	}
}

func (a *IPAllocator) handleGlobalServiceEvents(events []krt.Event[GlobalService]) {
	for _, event := range events {
		var err error
		service := event.New
		switch event.Event {
		case controllers.EventAdd:
			err = a.addGlobalService(event.New, a.localClusterNetwork)
		case controllers.EventUpdate:
			localNetwork := a.localClusterNetwork.Get()
			if localNetwork == nil {
				err = fmt.Errorf("no information about local network available")
				break
			}
			if event.Old.network == localNetwork.network {
				continue
			}
			if event.Old.serviceScope == model.Global && event.New.serviceScope == model.Local {
				service = event.Old
				err = a.removeGlobalService(event.Old)
			} else if event.New.serviceScope == model.Global && event.Old.serviceScope == model.Local {
				err = a.addGlobalService(event.New, a.localClusterNetwork)
			}
		case controllers.EventDelete:
			service = event.Old
			err = a.removeGlobalService(event.Old)
		}
		if err != nil {
			ipalog.Warnf("failed to reconcile service %s on network %s, enqueueing retry: %v", service.service, service.network, err)
			a.queue.Add(serviceAllocation{service: service.service, network: service.network})
		}
	}
}

func (a *IPAllocator) handleServiceCIDREvents(events []krt.Event[*networking.ServiceCIDR]) {
	for _, event := range events {
		switch event.Event {
		case controllers.EventAdd:
			a.addServiceCIDR(*event.New)
		case controllers.EventDelete:
			a.removeServiceCIDR(*event.Old)
			// TODO: what to do with IPs that were
			// allocated from this CIDR
		case controllers.EventUpdate:
			a.removeServiceCIDR(*event.Old)
			a.addServiceCIDR(*event.New)
		}
	}
}

func (a *IPAllocator) handleIPAddressEvents(events []krt.Event[*networking.IPAddress]) {
	for _, event := range events {
		switch event.Event {
		case controllers.EventAdd, controllers.EventUpdate:
			addr, err := netip.ParseAddr((*event.New).Name)
			if err != nil {
				ipalog.Debugf("can't parse IP address %s", (*event.New).Name)
				continue
			}
			a.usedAddresses[addr] = true
		case controllers.EventDelete:
			addr, err := netip.ParseAddr((*event.Old).Name)
			if err != nil {
				ipalog.Debugf("can't parse IP address %s", (*event.Old).Name)
				continue
			}
			delete(a.usedAddresses, addr)
		}
	}
}

func (a *IPAllocator) serviceAddresses(service *GlobalService) ([]networking.IPAddress, error) {
	addresses, err := a.ipAddressClient.List(context.Background(), metav1.ListOptions{LabelSelector: labels.SelectorFromSet(map[string]string{
		networking.LabelManagedBy:             "remote-service-controller.istio.io",
		constants.RemoteServiceNamespaceLabel: service.service.Namespace,
		constants.RemoteServiceNameLabel:      service.service.Name,
		constants.RemoteServiceNetworkLabel:   string(service.network),
	}).String()})
	if err != nil {
		return nil, err
	}
	return addresses.Items, nil
}

func (a *IPAllocator) addGlobalService(service *GlobalService, localClusterNetwork krt.Singleton[clusterNetwork]) error {
	localNetwork := localClusterNetwork.Get()
	if localNetwork == nil {
		return fmt.Errorf("no information about local network available")
	}
	if service.network == localNetwork.network || service.serviceScope != model.Global {
		ipalog.WithLabels("service", service.service.String(), "network", service.network,
			"localNetwork", localNetwork.network, "scope", service.serviceScope).Debug("skipping IP allocation: service is local to this network or not global")
		return nil
	}
	currentIPs, err := a.serviceAddresses(service)
	if err != nil {
		return err
	}
	var result error
	for _, address := range currentIPs {
		if _, retired := address.Annotations[constants.RemoteServiceRetiredAtAnnotation]; !retired {
			continue
		}
		active := address.DeepCopy()
		delete(active.Annotations, constants.RemoteServiceRetiredAtAnnotation)
		if _, err := a.ipAddressWriter.Update(active); err != nil {
			result = errors.Join(result, fmt.Errorf("failed to reactivate IPAddress %s: %w", address.Name, err))
			continue
		}
		ipalog.WithLabels("service", service.service.String(), "network", service.network,
			"address", address.Name).Debug("reactivated IPAddress")
	}
	return errors.Join(result, a.allocate(service, currentIPs))
}

func (a *IPAllocator) removeGlobalService(service *GlobalService) error {
	for _, current := range a.globalServices.List() {
		if current.service == service.service && current.network == service.network && current.serviceScope == model.Global {
			return nil
		}
	}
	retiredAt := time.Now().UTC().Format(time.RFC3339)
	addresses, err := a.serviceAddresses(service)
	if err != nil {
		return err
	}
	var result error
	for _, address := range addresses {
		if address.Annotations[constants.RemoteServiceRetiredAtAnnotation] != "" {
			continue
		}
		retired := address.DeepCopy()
		if retired.Annotations == nil {
			retired.Annotations = make(map[string]string)
		}
		retired.Annotations[constants.RemoteServiceRetiredAtAnnotation] = retiredAt
		if _, err := a.ipAddressWriter.Update(retired); err != nil {
			result = errors.Join(result, fmt.Errorf("failed to mark IPAddress %s as retired: %w", address.Name, err))
			continue
		}
		ipalog.WithLabels("service", service.service.String(), "network", service.network,
			"address", address.Name, "retiredAt", retiredAt).Debug("marked IPAddress as retired")
	}
	return result
}

func (a *IPAllocator) addServiceCIDR(serviceCidr *networking.ServiceCIDR) {
	for _, cidr := range serviceCidr.Spec.CIDRs {
		prefix, e := netip.ParsePrefix(cidr)
		if e != nil || !prefix.IsValid() {
			continue
		}
		if prefix.Addr().Is4() {
			a.v4Allocator.add(prefix)
		} else {
			a.v6Allocator.add(prefix)
		}
	}
}

func (a *IPAllocator) removeServiceCIDR(serviceCidr *networking.ServiceCIDR) {
	for _, c := range serviceCidr.Spec.CIDRs {
		cidr, err := netip.ParsePrefix(c)
		if err != nil || !cidr.IsValid() {
			continue
		}
		a.v4Allocator.remove(cidr)
		a.v6Allocator.remove(cidr)
	}
}

func (a *IPAllocator) allocateFrom(pool *allocator, g *GlobalService) error {
	var first netip.Addr
	for {
		addr := pool.next()
		if !addr.IsValid() {
			return fmt.Errorf("ip address range exhausted")
		}
		if first.IsValid() && addr == first {
			return fmt.Errorf("all valid ip addresses have been allocated")
		}
		if !first.IsValid() {
			first = addr
		}
		if a.usedAddresses[addr] {
			continue
		}
		ipalog.WithLabels("service", g.service.String(), "network", g.network, "address", addr.String()).Debug("creating IPAddress")
		_, err := a.ipAddressWriter.Create(&networking.IPAddress{
			ObjectMeta: metav1.ObjectMeta{
				Name: addr.String(),
				Labels: map[string]string{
					networking.LabelManagedBy:             "remote-service-controller.istio.io",
					constants.RemoteServiceNamespaceLabel: g.service.Namespace,
					constants.RemoteServiceNameLabel:      g.service.Name,
					constants.RemoteServiceNetworkLabel:   string(g.network),
				},
			},
			Spec: networking.IPAddressSpec{
				ParentRef: ptr.Of(a.ipAddressParent),
			},
		})
		if apierrors.IsAlreadyExists(err) {
			a.usedAddresses[addr] = true
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to create IPAddress %s: %w", addr, err)
		}
		a.usedAddresses[addr] = true
		ipalog.WithLabels("service", g.service.String(), "network", g.network, "address", addr.String()).Debug("created IPAddress")
		return nil
	}
}

func (a *IPAllocator) allocate(g *GlobalService, currentIPs []networking.IPAddress) error {
	ipalog.WithLabels("service", g.service.String(), "network", g.network,
		"ipv4CIDRs", len(a.v4Allocator.cidrs), "ipv6CIDRs", len(a.v6Allocator.cidrs)).Debug("allocating service addresses")
	if len(currentIPs) == 0 && a.v4Allocator.empty() && a.v6Allocator.empty() {
		return fmt.Errorf("no service CIDR available")
	}
	var hasV4, hasV6 bool
	for _, address := range currentIPs {
		if ip, err := netip.ParseAddr(address.Name); err == nil {
			hasV4 = hasV4 || ip.Is4()
			hasV6 = hasV6 || ip.Is6()
		}
	}
	var result error
	if !hasV4 && !a.v4Allocator.empty() {
		if err := a.allocateFrom(&a.v4Allocator, g); err != nil {
			result = errors.Join(result, fmt.Errorf("failed to allocate IPv4 address: %w", err))
		}
	}
	if !hasV6 && !a.v6Allocator.empty() {
		if err := a.allocateFrom(&a.v6Allocator, g); err != nil {
			result = errors.Join(result, fmt.Errorf("failed to allocate IPv6 address: %w", err))
		}
	}
	return result
}

func (a *IPAllocator) release(g *GlobalService) {
	ipaddrs := a.serviceAddressIndex.Lookup(*g)
	if len(ipaddrs) == 0 {
		return
	}
	for _, ipaddr := range ipaddrs {
		addr, e := netip.ParseAddr(ipaddr.Name)
		if e != nil || !addr.IsValid() {
			continue
		}
		if err := a.ipAddressWriter.Delete(ipaddr.Name, ""); err != nil && !apierrors.IsNotFound(err) {
			ipalog.Warnf("failed to delete IPAddress %s: %v", ipaddr.Name, err)
			continue
		}
	}
}
