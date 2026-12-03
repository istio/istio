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

package server

import (
	"strings"

	"k8s.io/apimachinery/pkg/types"

	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/networking/util"
	"istio.io/istio/pilot/pkg/serviceregistry/provider"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/host"
	dnsutil "istio.io/istio/pkg/dns"
	dnsProto "istio.io/istio/pkg/dns/proto"
	"istio.io/istio/pkg/slices"
	netutil "istio.io/istio/pkg/util/net"
	"istio.io/istio/pkg/util/sets"
)

// Config for building the name table.
type Config struct {
	Node *model.Proxy
	Push *model.PushContext

	// MulticlusterHeadlessEnabled if true, the DNS name table for a headless service will resolve to
	// same-network endpoints in any cluster.
	MulticlusterHeadlessEnabled bool

	// EndpointIndex provides live endpoints for out-of-scope entries even when the push reuses its PushContext.
	EndpointIndex *model.EndpointIndex
}

// nameTableServices returns the services to include in the name table, grouped per egress listener.
// Sidecars iterate their egress listeners, mirroring LDS, so that every model.Service for a host
// (for example a ServiceEntry with multiple addresses) is included.
// Gateways always use a default scope (egress: */*), but its egress listeners are not a reliable source of
// services: the gateway scope may have none, or only a listener without services. Use all services exported
// to the gateway's namespace instead, as a sidecar's default egress listener does. SidecarScope.Services is
// not used because it keeps only one service per hostname, which would drop addresses of multi-address
// ServiceEntries.
func nameTableServices(node *model.Proxy, push *model.PushContext) [][]*model.Service {
	if node.Type == model.Router {
		return [][]*model.Service{push.ServicesExportedToNamespace(node.ConfigNamespace)}
	}
	out := make([][]*model.Service, 0, len(node.SidecarScope.EgressListeners))
	for _, el := range node.SidecarScope.EgressListeners {
		out = append(out, el.Services())
	}
	return out
}

// BuildNameTable produces a table of hostnames and their associated IPs that can then
// be used by the agent to resolve DNS. This logic is always active. However, local DNS resolution
// will only be effective if DNS capture is enabled in the proxy
func BuildNameTable(cfg Config) *dnsProto.NameTable {
	out := &dnsProto.NameTable{
		Table: make(map[string]*dnsProto.NameTable_NameInfo),
	}
	for _, services := range nameTableServices(cfg.Node, cfg.Push) {
		for _, svc := range services {
			addServiceToTable(out, cfg, svc)
		}
	}
	return out
}

func buildNameTableForServices(cfg Config, services []*model.Service) *dnsProto.NameTable {
	out := &dnsProto.NameTable{Table: make(map[string]*dnsProto.NameTable_NameInfo, len(services))}
	for _, svc := range services {
		addServiceToTable(out, cfg, svc)
	}
	return out
}

func addServiceToTable(out *dnsProto.NameTable, cfg Config, svc *model.Service) {
	var addressList []string
	hostName := svc.Hostname
	headless := false
	for _, svcAddress := range svc.GetAllAddressesForProxy(cfg.Node) {
		if svcAddress == constants.UnspecifiedIP {
			headless = true
			break
		}
		// Filter out things we cannot parse as IP. Generally this means CIDRs, as anything else
		// should be caught in validation.
		if !netutil.IsValidIPAddress(svcAddress) {
			continue
		}
		addressList = append(addressList, svcAddress)
	}
	if headless {
		// The IP will be unspecified here if its headless service or if the auto
		// IP allocation logic for service entry was unable to allocate an IP.
		if svc.Resolution == model.Passthrough && len(svc.Ports) > 0 {
			localAddresses := make(map[string][]string)
			remoteAddresses := make(map[string][]string)
			hostMetadata := make(map[string]types.NamespacedName)
			// Iterate all ports to collect endpoints from every EndpointSlice.
			// Dedup by address since pod IPs are unique (IPAM guarantee).
			seen := sets.New[string]()
			for _, endpoints := range cfg.Push.ServiceEndpoints(svc.Key()) {
				for _, instance := range endpoints {
					isValidInstance := true
					for _, addr := range instance.Addresses {
						if !netutil.IsValidIPAddress(addr) {
							isValidInstance = false
							break
						}
					}
					if len(instance.Addresses) == 0 || !isValidInstance ||
						(!svc.Attributes.PublishNotReadyAddresses && instance.HealthStatus != model.Healthy) {
						continue
					}
					if seen.InsertContains(instance.FirstAddressOrNil()) {
						continue
					}
					// TODO(stevenctl): headless across-networks https://github.com/istio/istio/issues/38327
					sameNetwork := cfg.Node.InNetwork(instance.Network)
					sameCluster := cfg.Node.InCluster(instance.Locality.ClusterID)
					// For all k8s headless services, populate the dns table with the endpoint IPs as k8s does.
					// And for each individual pod, populate the dns table with the endpoint IP with a manufactured host name.
					if instance.SubDomain != "" && sameNetwork {
						// Follow k8s pods dns naming convention of "<hostname>.<subdomain>.<pod namespace>.svc.<cluster domain>"
						// i.e. "mysql-0.mysql.default.svc.cluster.local".
						parts := strings.SplitN(hostName.String(), ".", 2)
						if len(parts) != 2 {
							continue
						}
						shortName := instance.HostName + "." + instance.SubDomain
						host := shortName + "." + parts[1] // Add cluster domain.
						hostMetadata[host] = types.NamespacedName{Name: shortName, Namespace: svc.Attributes.Namespace}
						if sameCluster {
							localAddresses[host] = append(localAddresses[host], instance.Addresses...)
						} else {
							remoteAddresses[host] = append(remoteAddresses[host], instance.Addresses...)
						}
					}
					skipForMulticluster := !cfg.MulticlusterHeadlessEnabled && !sameCluster
					if skipForMulticluster || !sameNetwork {
						// We take only cluster-local endpoints. While this seems contradictory to
						// our logic other parts of the code, where cross-cluster is the default.
						// However, this only impacts the DNS response. If we were to send all
						// endpoints, cross network routing would break, as we do passthrough LB and
						// don't go through the network gateway. While we could, hypothetically, send
						// "network-local" endpoints, this would still make enabling DNS give vastly
						// different load balancing than without, so its probably best to filter.
						// This ends up matching the behavior of Kubernetes DNS.
						continue
					}
					addressList = append(addressList, instance.Addresses...)
				}
			}
			// Write local cluster entries first
			for host, ips := range localAddresses {
				meta := hostMetadata[host]
				out.Table[host] = &dnsProto.NameTable_NameInfo{
					Ips:       ips,
					Registry:  string(svc.Attributes.ServiceRegistry),
					Namespace: meta.Namespace,
					Shortname: meta.Name,
				}
			}
			// Write remote cluster entries only if local doesn't exist
			for host, ips := range remoteAddresses {
				if _, exists := localAddresses[host]; !exists {
					meta := hostMetadata[host]
					out.Table[host] = &dnsProto.NameTable_NameInfo{
						Ips:       ips,
						Registry:  string(svc.Attributes.ServiceRegistry),
						Namespace: meta.Namespace,
						Shortname: meta.Name,
					}
				}
			}
		}
	}
	if len(addressList) == 0 {
		// could not reliably determine the addresses of endpoints of headless service
		// or this is not a k8s service
		return
	}

	if ni, f := out.Table[hostName.String()]; !f {
		nameInfo := &dnsProto.NameTable_NameInfo{
			Ips:      addressList,
			Registry: string(svc.Attributes.ServiceRegistry),
		}
		if svc.Attributes.ServiceRegistry == provider.Kubernetes &&
			!strings.HasSuffix(hostName.String(), "."+constants.DefaultClusterSetLocalDomain) {
			// The agent will take care of resolving a, a.ns, a.ns.svc, etc.
			// No need to provide a DNS entry for each variant.
			//
			// NOTE: This is not done for Kubernetes Multi-Cluster Services (MCS) hosts, in order
			// to avoid conflicting with the entries for the regular (cluster.local) service.
			nameInfo.Namespace = svc.Attributes.Namespace
			nameInfo.Shortname = svc.Attributes.Name
		}
		out.Table[hostName.String()] = nameInfo
	} else if provider.ID(ni.Registry) != provider.Kubernetes {
		// 2 possible cases:
		// 1. If the SE has multiple addresses(vips) specified, merge the ips
		// 2. If the previous SE is a decorator of the k8s service, give precedence to the k8s service
		if svc.Attributes.ServiceRegistry == provider.Kubernetes {
			ni.Ips = addressList
			ni.Registry = string(provider.Kubernetes)
			if !strings.HasSuffix(hostName.String(), "."+constants.DefaultClusterSetLocalDomain) {
				ni.Namespace = svc.Attributes.Namespace
				ni.Shortname = svc.Attributes.Name
			}
		} else {
			ni.Ips = append(ni.Ips, addressList...)
		}
	}
}

// BuildNameTablesByHostname builds one NameTable per service hostname in the proxy's scope, and in
// ALLOW_ANY_DYNAMIC_DNS mode per hostname routable via DFP, holding the hostname,
// any headless per-pod names it produces, and their aliases. If only is non-empty, other hostnames are skipped.
// Colliding names across hostnames are left for the agent to resolve.
func BuildNameTablesByHostname(cfg Config, only sets.String) map[string]*dnsProto.NameTable {
	if cfg.Node == nil || cfg.Node.SidecarScope == nil {
		return nil
	}
	scope := cfg.Node.SidecarScope
	includePodIPs := cfg.EndpointIndex != nil && util.IsAllowAnyDynamicDNSOutbound(cfg.Node)
	hostnames := only
	if len(hostnames) == 0 && includePodIPs {
		exportedServices := cfg.Push.ServicesExportedToNamespace(cfg.Node.ConfigNamespace)
		hostnames = sets.NewWithLength[string](len(exportedServices))
		for _, svc := range scope.Services() {
			hostnames.Insert(svc.Hostname.String())
		}
		for _, svc := range exportedServices {
			if svc.Attributes.ServiceRegistry == provider.Kubernetes {
				hostnames.Insert(svc.Hostname.String())
			}
		}
	}
	aliases := newAliasContext(cfg.Node)
	size := len(hostnames)
	if size == 0 {
		size = len(scope.Services())
	}
	out := make(map[string]*dnsProto.NameTable, size)
	build := func(hostname host.Name) {
		services := scope.ServicesForEgressHostname(hostname)
		var nt *dnsProto.NameTable
		if len(services) > 0 {
			nt = buildNameTableForServices(cfg, services)
		} else if includePodIPs {
			nt = buildOutOfScopePodIPNameTable(cfg, hostname)
		}
		if len(nt.GetTable()) == 0 {
			return
		}
		for name, info := range nt.Table {
			info.Aliases = aliases.forEntry(name, info)
		}
		out[hostname.String()] = nt
	}
	if len(hostnames) > 0 {
		for hostname := range hostnames {
			build(host.Name(hostname))
		}
	} else {
		for _, svc := range scope.Services() {
			build(svc.Hostname)
		}
	}
	return out
}

// IncludesOutOfScopePodIPs reports whether a service outside the sidecar scope resolves to its pod IPs in
// ALLOW_ANY_DYNAMIC_DNS mode. ServiceEntries are skipped, as their endpoints are not routable pods.
func IncludesOutOfScopePodIPs(push *model.PushContext, svc *model.Service, proxyNamespace string) bool {
	return svc != nil && svc.Attributes.ServiceRegistry == provider.Kubernetes && push.IsServiceVisible(svc, proxyNamespace)
}

// buildOutOfScopePodIPNameTable builds the table of a hostname outside the sidecar scope from every routable pod IP
// of its services, in any cluster on the proxy's network.
func buildOutOfScopePodIPNameTable(cfg Config, hostname host.Name) *dnsProto.NameTable {
	nt := &dnsProto.NameTable{Table: make(map[string]*dnsProto.NameTable_NameInfo)}
	addIP := func(dnsName, shortname, namespace, ip string) {
		info := nt.Table[dnsName]
		if info == nil {
			info = &dnsProto.NameTable_NameInfo{Registry: string(provider.Kubernetes), Shortname: shortname, Namespace: namespace}
			nt.Table[dnsName] = info
		}
		info.Ips = append(info.Ips, ip)
	}
	name := hostname.String()
	_, domain, hasDomain := strings.Cut(name, ".")
	for _, svc := range cfg.Push.ServiceIndex.HostnameAndNamespace[hostname] {
		if !IncludesOutOfScopePodIPs(cfg.Push, svc, cfg.Node.ConfigNamespace) {
			continue
		}
		shards, found := cfg.EndpointIndex.ShardsForService(name, svc.Attributes.Namespace)
		if !found {
			continue
		}
		ns := svc.Attributes.Namespace
		shortname, namespace := svc.Attributes.Name, ns
		if strings.HasSuffix(name, "."+constants.DefaultClusterSetLocalDomain) {
			shortname, namespace = "", ""
		}
		headless := hasDomain && svc.Resolution == model.Passthrough && svc.DefaultAddress == constants.UnspecifiedIP
		shards.RLock()
		for _, endpoints := range shards.Shards {
			for _, ep := range endpoints {
				if !cfg.Node.InNetwork(ep.Network) || (!svc.Attributes.PublishNotReadyAddresses && ep.HealthStatus != model.Healthy) {
					continue
				}
				for _, ip := range ep.Addresses {
					if !netutil.IsValidIPAddress(ip) {
						continue
					}
					addIP(name, shortname, namespace, ip)
					if headless && ep.HostName != "" && ep.SubDomain != "" {
						podName := ep.HostName + "." + ep.SubDomain
						addIP(podName+"."+domain, podName, ns, ip)
					}
				}
			}
		}
		shards.RUnlock()
	}
	for _, info := range nt.Table {
		info.Ips = sets.SortedList(sets.New(info.Ips...))
	}
	return nt
}

// aliasContext holds the proxy's namespace and domain, parsed the same way as the agent's LocalDNSServer.
type aliasContext struct {
	proxyNamespace   string
	proxyDomain      string
	proxyDomainParts []string
}

func newAliasContext(node *model.Proxy) aliasContext {
	ns := model.GetProxyConfigNamespace(node)
	parts := strings.Split(strings.TrimSuffix(node.DNSDomain, "."), ".")
	if parts[0] == ns {
		parts = parts[1:]
	}
	return aliasContext{proxyNamespace: ns, proxyDomain: strings.Join(parts, "."), proxyDomainParts: parts}
}

// forEntry returns the sorted aliases of a Kubernetes entry, excluding the name itself.
func (c aliasContext) forEntry(name string, info *dnsProto.NameTable_NameInfo) []string {
	if info.Registry != string(provider.Kubernetes) || info.Shortname == "" || info.Namespace == "" {
		return nil
	}
	var out []string
	for alias := range dnsutil.GenerateAltHosts(name, info, c.proxyNamespace, c.proxyDomain, c.proxyDomainParts) {
		if alias = strings.TrimSuffix(alias, "."); alias != name {
			out = append(out, alias)
		}
	}
	return slices.Sort(out)
}
