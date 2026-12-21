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

package model

import (
	"sync"

	"k8s.io/apimachinery/pkg/types"

	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/util/sets"
)

type indexedService struct {
	svc *Service
	pos int
}

type indexedVirtualService struct {
	vs  *config.Config
	pos int
}

// waypointIndex finds the public services and mesh VirtualServices a waypoint scope needs by hostname, so building
// a scope does not scan every service and VirtualService in the mesh. It is built on first use, after the push
// context is initialized.
type waypointIndex struct {
	once sync.Once
	// publicServices holds ServiceIndex.public by hostname.
	publicServices map[host.Name][]indexedService
	// virtualServices holds the public mesh VirtualServices by exact host.
	virtualServices map[host.Name][]indexedVirtualService
	// wildcardVirtualServices holds the public mesh VirtualServices with a wildcard host.
	wildcardVirtualServices []indexedVirtualService
}

func (ps *PushContext) waypointIndex() *waypointIndex {
	idx := &ps.waypointIdx
	idx.once.Do(func() {
		idx.publicServices = make(map[host.Name][]indexedService, len(ps.ServiceIndex.public))
		for i, s := range ps.ServiceIndex.public {
			idx.publicServices[s.Hostname] = append(idx.publicServices[s.Hostname], indexedService{s, i})
		}
		public := ps.virtualServiceIndex.publicByGateway[constants.IstioMeshGateway]
		idx.virtualServices = make(map[host.Name][]indexedVirtualService, len(public))
		for i, vs := range public {
			entry := indexedVirtualService{vs, i}
			wildcard := false
			for _, h := range vs.Spec.(*networking.VirtualService).Hosts {
				if name := host.Name(h); name.IsWildCarded() {
					wildcard = true
				} else {
					idx.virtualServices[name] = append(idx.virtualServices[name], entry)
				}
			}
			if wildcard {
				idx.wildcardVirtualServices = append(idx.wildcardVirtualServices, entry)
			}
		}
	})
	return idx
}

// servicesExportedToNamespaceByHostname returns the services of servicesExportedToNamespace, in its order, that
// have one of the hostnames or one of the namespaced hostnames.
func (ps *PushContext) servicesExportedToNamespaceByHostname(
	ns string, hostnames sets.String, namespaced sets.Set[NamespacedHostname],
) []*Service {
	exported := ps.ServiceIndex.exportedToNamespace[ns]
	var found []indexedService
	for i, s := range exported {
		if hostnames.Contains(s.Hostname.String()) ||
			namespaced.Contains(NamespacedHostname{Hostname: s.Hostname, Namespace: s.Attributes.Namespace}) {
			found = append(found, indexedService{s, i})
		}
	}
	idx := ps.waypointIndex()
	seen := sets.New[int]()
	add := func(candidates []indexedService, namespace string) {
		for _, c := range candidates {
			if namespace != "" && c.svc.Attributes.Namespace != namespace {
				continue
			}
			if seen.InsertContains(c.pos) {
				continue
			}
			found = append(found, indexedService{c.svc, len(exported) + c.pos})
		}
	}
	for h := range hostnames {
		add(idx.publicServices[host.Name(h)], "")
	}
	for nh := range namespaced {
		add(idx.publicServices[nh.Hostname], nh.Namespace)
	}
	slices.SortFunc(found, func(a, b indexedService) int { return a.pos - b.pos })
	return slices.Map(found, func(i indexedService) *Service { return i.svc })
}

// virtualServiceMatcher reports whether a VirtualService has a host matching one of a set of services.
type virtualServiceMatcher struct {
	exact     sets.Set[host.Name]
	wildcards []host.Name
}

func newVirtualServiceMatcher(services []*Service) virtualServiceMatcher {
	m := virtualServiceMatcher{exact: sets.NewWithLength[host.Name](len(services))}
	for _, s := range services {
		if s.Hostname.IsWildCarded() {
			m.wildcards = append(m.wildcards, s.Hostname)
		} else {
			m.exact.Insert(s.Hostname)
		}
	}
	return m
}

func (m virtualServiceMatcher) matchesHost(vsHost host.Name) bool {
	if !vsHost.IsWildCarded() && m.exact.Contains(vsHost) {
		return true
	}
	for _, w := range m.wildcards {
		if vsHost.Matches(w) {
			return true
		}
	}
	if vsHost.IsWildCarded() {
		for h := range m.exact {
			if vsHost.Matches(h) {
				return true
			}
		}
	}
	return false
}

func (m virtualServiceMatcher) matches(vs *config.Config) bool {
	for _, h := range vs.Spec.(*networking.VirtualService).Hosts {
		if m.matchesHost(host.Name(h)) {
			return true
		}
	}
	return false
}

// meshVirtualServicesForServices returns the VirtualServices of virtualServicesForGateway for the mesh gateway,
// in its order, that have a host matching one of the services. A waypoint only routes the services in its
// scope, so other VirtualServices cannot change its config.
func (ps *PushContext) meshVirtualServicesForServices(proxyNamespace string, services []*Service) []*config.Config {
	matcher := newVirtualServiceMatcher(services)
	name := types.NamespacedName{Namespace: proxyNamespace, Name: constants.IstioMeshGateway}
	var out []*config.Config
	for _, list := range [][]*config.Config{
		ps.virtualServiceIndex.privateByNamespaceAndGateway[name],
		ps.virtualServiceIndex.exportedToNamespaceByGateway[name],
	} {
		for _, vs := range list {
			if matcher.matches(vs) {
				out = append(out, vs)
			}
		}
	}

	public := ps.virtualServiceIndex.publicByGateway[constants.IstioMeshGateway]
	var matched []*config.Config
	if len(matcher.wildcards) > 0 {
		// A wildcard service can match any exact VirtualService host.
		for _, vs := range public {
			if matcher.matches(vs) {
				matched = append(matched, vs)
			}
		}
	} else {
		idx := ps.waypointIndex()
		var found []indexedVirtualService
		seen := sets.New[int]()
		add := func(candidates []indexedVirtualService) {
			for _, c := range candidates {
				if !seen.InsertContains(c.pos) {
					found = append(found, c)
				}
			}
		}
		for h := range matcher.exact {
			add(idx.virtualServices[h])
		}
		for _, c := range idx.wildcardVirtualServices {
			if matcher.matches(c.vs) {
				add([]indexedVirtualService{c})
			}
		}
		slices.SortFunc(found, func(a, b indexedVirtualService) int { return a.pos - b.pos })
		matched = slices.Map(found, func(i indexedVirtualService) *config.Config { return i.vs })
	}
	// Favor same-namespace Gateway routes, to give the "consumer override" preference.
	var preferred, rest []*config.Config
	for _, vs := range matched {
		if vs.Namespace == proxyNamespace && UseGatewaySemantics(*vs) {
			preferred = append(preferred, vs)
		} else {
			rest = append(rest, vs)
		}
	}
	out = append(out, preferred...)
	out = append(out, rest...)
	return out
}
