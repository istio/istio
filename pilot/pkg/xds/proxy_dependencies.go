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

package xds

import (
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	v3 "istio.io/istio/pilot/pkg/xds/v3"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/util/sets"
)

// UnAffectedConfigKinds contains config types which does not affect certain proxy types.
var UnAffectedConfigKinds = map[model.NodeType]sets.Set[kind.Kind]{
	// For Gateways, we do not care about the following configs for example Sidecar.
	model.Router: sets.New(kind.Sidecar),
	// Waypoints (including ambient east-west gateways) do not use Sidecar CRDs.
	model.Waypoint: sets.New(kind.Sidecar),
	// For Sidecar, we do not care about the following configs for example Gateway.
	model.SidecarProxy: sets.New(kind.Gateway),
}

// filterRelevantUpdates filters PushRequest.ConfigsUpdated so that only configs relevant to the proxy are included,
// returning the original PushRequest if no filtering was needed or a new PushRequest if some config filtering was performed.
// The returned PushRequest should not be modified since it might be the original global PushRequest.
func filterRelevantUpdates(proxy *model.Proxy, req *model.PushRequest) *model.PushRequest {
	if len(req.ConfigsUpdated) == 0 {
		return req
	}

	relevantUpdates := make(sets.Set[model.ConfigKey])
	changed := false
	for config := range req.ConfigsUpdated {
		filteredClusterForGateway := filteredForGateway(proxy, config, req.Push)
		if !filteredClusterForGateway && proxyDependentOnConfig(proxy, config, req.Push) {
			relevantUpdates.Insert(config)
			continue
		}
		// if proxy enables self-discovery, we need to always include LocalService related configs.
		// we can avoid this elsewhere to avoid unnecessary proxy pushes.
		if proxy.Metadata.EnableSelfDiscovery && (config.Kind == kind.ServiceEntry || config.Kind == kind.Endpoints) {
			if (config.Name == proxy.PrevLocalService.Name && config.Namespace == proxy.PrevLocalService.Namespace) ||
				(config.Name == proxy.LocalService.Name && config.Namespace == proxy.LocalService.Namespace) {
				relevantUpdates.Insert(config)
				continue
			}
		}
		// With PILOT_FILTER_GATEWAY_CLUSTER_CONFIG, services without a gateway cluster are still in the gateway name
		// table, so keep their NDS updates as DNSName, which only NDS pushes.
		if filteredClusterForGateway {
			nameTableKey := model.ConfigKey{Kind: kind.DNSName, Name: config.Name, Namespace: config.Namespace}
			if proxyDependentOnConfig(proxy, nameTableKey, req.Push) {
				relevantUpdates.Insert(nameTableKey)
				changed = true
				continue
			}
		}
		// A filtered key can still be needed to fix a stale Delta NDS entry of the proxy. It is requeued as DNSName,
		// which only NDS pushes. For example:
		//   - Renaming a ServiceEntry host from old.com to new.com publishes new.com, then old.com. If they land in
		//     separate pushes, the first sends only new.com and by the second neither scope has old.com. old.com is
		//     requeued and removed.
		//   - Renaming h.com in namespace b, when a also has it, leaves b's address in h.com. h.com is requeued and
		//     rebuilt with only a's address.
		if key, ok := staleNameTableKey(proxy, config); ok {
			relevantUpdates.Insert(key)
			changed = true
			continue
		}

		// we have filtered out a config
		changed = true
	}

	// If the proxy's service updated, need push for it.
	if len(proxy.ServiceTargets) > 0 && req.ConfigsUpdated != nil {
		for _, svc := range proxy.ServiceTargets {
			key := model.ConfigKey{
				Kind:      kind.ServiceEntry,
				Name:      string(svc.Service.Hostname),
				Namespace: svc.Service.Attributes.Namespace,
			}
			if req.ConfigsUpdated.Contains(key) {
				relevantUpdates.Insert(key)
			}
		}
	}

	if changed {
		newPushRequest := *req
		newPushRequest.ConfigsUpdated = relevantUpdates
		return &newPushRequest
	}

	return req
}

func proxyDependentOnConfig(proxy *model.Proxy, config model.ConfigKey, push *model.PushContext) bool {
	// Skip config dependency check based on proxy type for certain configs.
	if UnAffectedConfigKinds[proxy.Type].Contains(config.Kind) {
		return false
	}
	// Keep Address config keys only for AddressType subscribers. WorkloadType subscribers
	// are selected in DefaultProxyNeedsPush via AddressesUpdated without retaining config keys.
	// Other sidecar and gateway dependencies are surfaced as ServiceEntry or Endpoints updates.
	if features.ScopedAddressPushes && config.Kind == kind.Address {
		return proxy.GetWatchedResource(v3.AddressType) != nil
	}
	// Only NDS uses DNSName.
	if config.Kind == kind.DNSName && proxy.GetWatchedResource(v3.NameTableType) == nil {
		return false
	}
	// Detailed config dependencies check.
	switch proxy.Type {
	case model.Router, model.SidecarProxy:
		if proxy.SidecarScope.DependsOnConfig(config, push.Mesh.RootNamespace) ||
			(proxy.PrevSidecarScope != nil && proxy.PrevSidecarScope.DependsOnConfig(config, push.Mesh.RootNamespace)) {
			return config.Kind != kind.EnvoyFilter || envoyFilterMayAffectProxy(proxy, config, push)
		}
	default:
		// TODO We'll add the check for other proxy types later.
		return true
	}
	return false
}

// envoyFilterMayAffectProxy reports whether a change to an EnvoyFilter in the proxy's namespace or the root namespace
// can change the proxy's config. 
func envoyFilterMayAffectProxy(proxy *model.Proxy, config model.ConfigKey, push *model.PushContext) bool {
	if push.EnvoyFilterAttachesToProxy(proxy, config.Name, config.Namespace) {
		return true
	}
	prev := proxy.PrevPushContext
	if prev == nil {
		return true
	}
	return prev.EnvoyFilterAttachesToProxy(proxy, config.Name, config.Namespace)
}

// filteredForGateway reports whether a gateway with filtered gateway clusters skips the config. Only services
// referenced by the proxy's gateways get clusters, whatever their visibility. The ServiceEntry key names the FQDN.
func filteredForGateway(proxy *model.Proxy, config model.ConfigKey, push *model.PushContext) bool {
	return proxy.Type == model.Router && config.Kind == kind.ServiceEntry && features.FilterGatewayClusterConfig &&
		!push.ServiceAttachedToGateway(config.Name, config.Namespace, proxy)
}

// staleNameTableKey returns the DNSName key for a ServiceEntry or DNSName key of a hostname the proxy has a Delta NDS
// resource for.
func staleNameTableKey(proxy *model.Proxy, config model.ConfigKey) (model.ConfigKey, bool) {
	if (config.Kind != kind.ServiceEntry && config.Kind != kind.DNSName) || !proxyNameTableHasHostname(proxy, config.Name) {
		return model.ConfigKey{}, false
	}
	return model.ConfigKey{Kind: kind.DNSName, Name: config.Name, Namespace: config.Namespace}, true
}

// proxyNameTableHasHostname reports whether the proxy has a Delta NDS resource for the hostname.
func proxyNameTableHasHostname(proxy *model.Proxy, hostname string) bool {
	proxy.RLock()
	defer proxy.RUnlock()
	wr := proxy.WatchedResources[v3.NameTableType]
	return wr != nil && wr.ResourceNames.Contains(hostname)
}

// DefaultProxyNeedsPush check if a proxy needs push for this push event and returns a new PushRequest in the case
// it needs to filter relevant updates for this proxy.
func DefaultProxyNeedsPush(proxy *model.Proxy, req *model.PushRequest) (*model.PushRequest, bool) {
	if req.Forced {
		return req, true
	}

	if features.FilterWaypointConfig && proxy.IsWaypointProxy() && !proxy.IsAmbientEastWestGateway() {
		return filterWaypointUpdates(proxy, req)
	}
	if proxy.IsWaypointProxy() {
		return filterUnaffectedUpdates(proxy, req)
	}
	if proxy.IsZTunnel() || proxy.IsAgentgateway() {
		// Optimizations do not apply since scoping uses different mechanism
		// TODO: implement ambient aware scoping
		return req, true
	}

	req = filterRelevantUpdates(proxy, req)
	workloadsUpdated := len(req.AddressesUpdated) > 0 && proxy.GetWatchedResource(v3.WorkloadType) != nil
	return req, workloadsUpdated || len(req.ConfigsUpdated) > 0
}

func filterUnaffectedUpdates(proxy *model.Proxy, req *model.PushRequest) (*model.PushRequest, bool) {
	unaffected := UnAffectedConfigKinds[proxy.Type]
	if len(req.ConfigsUpdated) == 0 || len(unaffected) == 0 {
		return req, true
	}
	var relevant sets.Set[model.ConfigKey]
	for config := range req.ConfigsUpdated {
		if unaffected.Contains(config.Kind) {
			relevant = make(sets.Set[model.ConfigKey], len(req.ConfigsUpdated)-1)
			for k := range req.ConfigsUpdated {
				if !unaffected.Contains(k.Kind) {
					relevant.Insert(k)
				}
			}
			break
		}
	}
	if relevant == nil {
		return req, true
	}
	filtered := *req
	filtered.ConfigsUpdated = relevant
	// Matches filterWaypointUpdates: if every config is filtered out but AddressesUpdated is set, the push proceeds
	// with empty ConfigsUpdated. The workload generator still selects resources from AddressesUpdated, while the
	// other generators find no config changes and skip the push.
	workloadsUpdated := len(req.AddressesUpdated) > 0 && proxy.GetWatchedResource(v3.WorkloadType) != nil
	return &filtered, len(relevant) > 0 || workloadsUpdated
}

// filterWaypointUpdates drops the updates a waypoint's scope does not depend on: services and their
// endpoints outside the scope, DestinationRules and VirtualServices for other services, and Address changes
// attached to other waypoints. Other kinds depend on
// more than the scope, such as policies, and are always kept.
func filterWaypointUpdates(proxy *model.Proxy, req *model.PushRequest) (*model.PushRequest, bool) {
	if len(req.ConfigsUpdated) == 0 {
		return req, true
	}
	rootNs := req.Push.Mesh.RootNamespace
	addressRelevant := waypointNeedsPush(req, proxy)
	unaffected := UnAffectedConfigKinds[proxy.Type]
	relevant := make(sets.Set[model.ConfigKey], len(req.ConfigsUpdated))
	var attached sets.Set[model.NamespacedHostname]
	for config := range req.ConfigsUpdated {
		if unaffected.Contains(config.Kind) {
			continue
		}
		switch config.Kind {
		case kind.Address:
			if addressRelevant {
				relevant.Insert(config)
			}
		case kind.ServiceEntry, kind.Endpoints:
			if proxy.SidecarScope.DependsOnConfig(config, rootNs) ||
				(proxy.PrevSidecarScope != nil && proxy.PrevSidecarScope.DependsOnConfig(config, rootNs)) ||
				isWaypointService(proxy, config) ||
				isAttachedService(req.Push, proxy, config, &attached) {
				relevant.Insert(config)
			}
		case kind.DestinationRule, kind.VirtualService:
			if proxy.SidecarScope.DependsOnConfig(config, rootNs) ||
				(proxy.PrevSidecarScope != nil && proxy.PrevSidecarScope.DependsOnConfig(config, rootNs)) {
				relevant.Insert(config)
			}
		default:
			relevant.Insert(config)
		}
	}
	workloadsUpdated := len(req.AddressesUpdated) > 0 && proxy.GetWatchedResource(v3.WorkloadType) != nil
	needsPush := len(relevant) > 0 || workloadsUpdated
	if len(relevant) == len(req.ConfigsUpdated) {
		return req, needsPush
	}
	filtered := *req
	filtered.ConfigsUpdated = relevant
	return &filtered, needsPush
}

func isWaypointService(proxy *model.Proxy, config model.ConfigKey) bool {
	for _, target := range proxy.ServiceTargets {
		if config.Name == string(target.Service.Hostname) && config.Namespace == target.Service.Attributes.Namespace {
			return true
		}
	}
	return false
}

// isAttachedService reports whether the config is a service attached to the waypoint. Such a service can sit
// outside the scope, for example when it is exported only to its own namespace.
func isAttachedService(push *model.PushContext, proxy *model.Proxy, config model.ConfigKey, attached *sets.Set[model.NamespacedHostname]) bool {
	if *attached == nil {
		*attached = sets.New[model.NamespacedHostname]()
		for _, si := range push.ServicesForWaypoint(model.WaypointKeyForProxy(proxy)) {
			attached.Insert(model.NamespacedHostname{Hostname: host.Name(si.Service.GetHostname()), Namespace: si.Service.GetNamespace()})
		}
	}
	return attached.Contains(model.NamespacedHostname{Hostname: host.Name(config.Name), Namespace: config.Namespace})
}
