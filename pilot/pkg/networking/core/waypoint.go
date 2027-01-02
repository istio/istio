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

package core

import (
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/log"
	"istio.io/istio/pkg/maps"
	"istio.io/istio/pkg/util/sets"
)

const (
	// ConnectTerminate is the name for the resources associated with the termination of HTTP CONNECT.
	ConnectTerminate = "connect_terminate"

	// MainInternalName is the name for the resources associated with the main (non-tunnel) internal listener.
	MainInternalName = "main_internal"

	// ConnectOriginate is the name for the resources associated with the origination of HTTP CONNECT.
	ConnectOriginate = "connect_originate"

	// ForwardInnerConnect is the name for resources associated with the forwarding of an inner CONNECT tunnel.
	ForwardInnerConnect = "forward_inner_connect"

	// EncapClusterName is the name of the cluster used for traffic to the connect_originate listener.
	EncapClusterName = "encap"

	// DoubleHBONEInnerConnectOriginate and DoubleHBONEOuterConnectOriginate is the name for resources (cluster and
	// listener) associated with estabslishing double HBONE (CONNECT within CONNECT) tunnel.
	// DoubleHBONEInnerConnectOriginate is used for the inner CONNECT tunnel and DoubleHBONEOuterConnectOriginate
	// is used for the outer CONNECT tunnel.
	DoubleHBONEInnerConnectOriginate = "inner_connect_originate"
	DoubleHBONEOuterConnectOriginate = "outer_connect_originate"

	// ConnectUpgradeType is the type of upgrade for HTTP CONNECT.
	ConnectUpgradeType = "CONNECT"
)

// waypointServices holds the services bound to a waypoint. Services in different namespaces can share a hostname.
type waypointServices struct {
	// services is used when only the hostname is known: the canonical service if it is bound, else the oldest.
	services        map[host.Name]*model.Service
	orderedServices []*model.Service
	byHostname      map[host.Name][]*model.Service
	// namespaced are the non-canonical services. Their cluster names include the namespace.
	namespaced sets.Set[model.NamespacedHostname]
}

// newWaypointServices keeps every service and uses the canonical service from the ambient index, same as ztunnel,
// to tell apart the ones that share a hostname.
func newWaypointServices(services []*model.Service, canonical sets.Set[model.NamespacedHostname]) *waypointServices {
	w := &waypointServices{
		services:        make(map[host.Name]*model.Service, len(services)),
		orderedServices: model.SortServicesByCreationTime(services),
		byHostname:      make(map[host.Name][]*model.Service, len(services)),
		namespaced:      sets.New[model.NamespacedHostname](),
	}
	for _, svc := range w.orderedServices {
		key := model.NamespacedHostname{Hostname: svc.Hostname, Namespace: svc.Attributes.Namespace}
		w.byHostname[svc.Hostname] = append(w.byHostname[svc.Hostname], svc)
		if canonical.Contains(key) {
			w.services[svc.Hostname] = svc
			continue
		}
		w.namespaced.Insert(key)
		if _, f := w.services[svc.Hostname]; !f {
			w.services[svc.Hostname] = svc
		}
	}
	return w
}

// newLegacyWaypointServices keeps a single, arbitrary service per hostname.
func newLegacyWaypointServices(services []*model.Service) *waypointServices {
	w := &waypointServices{services: make(map[host.Name]*model.Service, len(services))}
	for _, svc := range services {
		w.services[svc.Hostname] = svc
	}
	w.orderedServices = model.SortServicesByCreationTime(maps.Values(w.services))
	return w
}

// clusterNamespace returns the namespace to put in the service's cluster names, or "" for a canonical service.
func (w *waypointServices) clusterNamespace(svc *model.Service) string {
	if w.namespaced.Contains(model.NamespacedHostname{Hostname: svc.Hostname, Namespace: svc.Attributes.Namespace}) {
		return svc.Attributes.Namespace
	}
	return ""
}

func (w *waypointServices) ownsHostname(svc *model.Service) bool {
	owner, f := w.services[svc.Hostname]
	return !f || owner.Attributes.Namespace == svc.Attributes.Namespace
}

// destination returns the bound service a route in the given namespace refers to, preferring the one in the same
// namespace. It returns nil if the hostname is not bound.
func (w *waypointServices) destination(hostname host.Name, namespace string) *model.Service {
	svcs := w.byHostname[hostname]
	if len(svcs) == 0 {
		return nil
	}
	for _, svc := range svcs {
		if svc.Attributes.Namespace == namespace {
			return svc
		}
	}
	return w.services[hostname]
}

// findWaypointResources returns workloads and services associated with the waypoint proxy
func findWaypointResources(node *model.Proxy, push *model.PushContext) ([]*model.WorkloadInfo, *waypointServices) {
	var key model.WaypointKey
	if isAmbientEastWestGateway(node) {
		key = model.WaypointKeyForNetworkGatewayProxy(node)
	} else {
		key = model.WaypointKeyForProxy(node)
	}

	workloads := push.WorkloadsForWaypoint(key)
	serviceInfos := push.ServicesForWaypoint(key)

	services := make([]*model.Service, 0, len(serviceInfos))
	canonical := sets.New[model.NamespacedHostname]()
	for _, s := range serviceInfos {
		svc, ok := push.ServiceIndex.HostnameAndNamespace[host.Name(s.Service.Hostname)][s.Service.Namespace]
		if !ok {
			continue
		}
		// Exclude MESH_INTERNAL services with DYNAMIC_DNS resolution from waypoint.
		if svc.Resolution == model.DynamicDNS && !svc.MeshExternal {
			log.Warnf("DYNAMIC_DNS is supported only for MESH_EXTERNAL services; skipping waypoint service %s/%s", svc.Attributes.Namespace, svc.Hostname)
			continue
		}
		services = append(services, svc)
		if s.Service.Canonical {
			canonical.Insert(model.NamespacedHostname{Hostname: svc.Hostname, Namespace: svc.Attributes.Namespace})
		}
	}
	if !features.EnableAmbientWaypointCanonicalServices {
		return workloads, newLegacyWaypointServices(services)
	}
	return workloads, newWaypointServices(services, canonical)
}

// filterWaypointOutboundServices is used to determine the set of outbound clusters we need to build for waypoints.
// Waypoints typically only have inbound clusters, except in cases where we have a route from
// a service owned by the waypoint to a service not owned by the waypoint.
// It looks at:
// * referencedServices: all services referenced by mesh virtual services
// * waypointServices: all services owned by this waypoint
// * extraServices: extra services required by the waypoint (extensions configured, etc)
// * all services
// We want to find any VirtualServices that are from a waypointServices to a non-waypointService
func filterWaypointOutboundServices(
	referencedServices func(hostname string) sets.String,
	waypointServices map[host.Name]*model.Service,
	extraNamespacedHostnames sets.Set[model.NamespacedHostname],
	extraHostnames sets.String,
	services []*model.Service,
) []*model.Service {
	outboundServices := sets.New[string]()
	for waypointService := range waypointServices {
		refs := referencedServices(waypointService.String())
		for ref := range refs {
			// We reference this service. Is it "inbound" for the waypoint or "outbound"?
			ws, f := waypointServices[host.Name(ref)]
			if !f || ws.MeshExternal {
				outboundServices.Insert(ref)
			}
		}
	}
	res := make([]*model.Service, 0, len(outboundServices))
	for _, s := range services {
		if outboundServices.Contains(s.Hostname.String()) ||
			extraHostnames.Contains(s.Hostname.String()) ||
			extraNamespacedHostnames.Contains(model.NamespacedHostname{
				Hostname:  s.Hostname,
				Namespace: s.Attributes.Namespace,
			}) {
			res = append(res, s)
		}
	}
	return res
}

func isAmbientEastWestGateway(node *model.Proxy) bool {
	return node.IsAmbientEastWestGateway()
}
