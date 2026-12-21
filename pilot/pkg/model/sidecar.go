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
	"encoding/json"
	"sort"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/types"

	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/serviceregistry/provider"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/labels"
	"istio.io/istio/pkg/config/protocol"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/maps"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/util/sets"
)

const (
	wildcardNamespace = "*"
	currentNamespace  = "."
	wildcardService   = host.Name("*")
	excludePrefix     = "~"
)

var (
	sidecarScopedKnownConfigTypes = sets.New(
		kind.Endpoints,
		kind.ServiceEntry,
		kind.DNSName,
		kind.VirtualService,
		kind.DestinationRule,
		kind.Sidecar,
		kind.PeerAuthentication,
	)

	// clusterScopedKnownConfigTypes includes configs when they are in root namespace,
	// they will be applied to all namespaces within the cluster.
	clusterScopedKnownConfigTypes = sets.New(
		kind.EnvoyFilter,
		kind.AuthorizationPolicy,
		kind.RequestAuthentication,
		kind.WasmPlugin,
		kind.TrafficExtension,
		kind.Telemetry,
	)
)

type hostClassification struct {
	exactHosts    sets.Set[host.Name]
	allHosts      []host.Name
	excludedHosts []host.Name
}

// Excluded reports whether h matches any ~-prefixed exclusion entry scoped to this namespace.
func (hc hostClassification) Excluded(h host.Name) bool {
	for _, excluded := range hc.excludedHosts {
		if h.SubsetOf(excluded) {
			return true
		}
	}
	return false
}

// Matches checks if the hostClassification(sidecar egress hosts) matches the Service's hostname
func (hc hostClassification) Matches(h host.Name) bool {
	// exact lookup is fast, so check that first
	if hc.exactHosts.Contains(h) {
		return true
	}

	// exactHosts not found, fallback to loop allHosts
	hIsWildCarded := h.IsWildCarded()
	for _, importedHost := range hc.allHosts {
		// If both are exact hosts, then fallback is not needed.
		// In this scenario it should be determined by exact lookup.
		if !hIsWildCarded && !importedHost.IsWildCarded() {
			continue
		}
		// Check if the hostnames match per usual hostname matching rules
		if h.SubsetOf(importedHost) {
			return true
		}
	}
	return false
}

// VSMatches checks if the hostClassification(sidecar egress hosts) matches the VirtualService's host
func (hc hostClassification) VSMatches(vsHost host.Name, useGatewaySemantics bool) bool {
	// first, check exactHosts
	if hc.exactHosts.Contains(vsHost) {
		return true
	}

	// exactHosts not found, fallback to loop allHosts
	hIsWildCard := vsHost.IsWildCarded()
	for _, importedHost := range hc.allHosts {
		// If both are exact hosts, then fallback is not needed.
		// In this scenario it should be determined by exact lookup.
		if !hIsWildCard && !importedHost.IsWildCarded() {
			continue
		}

		var match bool
		if useGatewaySemantics {
			// The new way. Matching logic exactly mirrors Service matching
			// If a route defines `*.com` and we import `a.com`, it will not match
			match = vsHost.SubsetOf(importedHost)
		} else {
			// The old way. We check Matches which is bi-directional. This is for backwards compatibility
			match = vsHost.Matches(importedHost)
		}
		if match {
			return true
		}
	}
	return false
}

// SidecarScope is a wrapper over the Sidecar resource with some
// preprocessed data to determine the list of services, virtualServices,
// and destinationRules that are accessible to a given
// sidecar. Precomputing the list of services, virtual services, dest rules
// for a sidecar improves performance as we no longer need to compute this
// list for every sidecar. We simply have to match a sidecar to a
// SidecarScope. Note that this is not the same as public/private scoped
// services. The list of services seen by every sidecar scope (namespace
// wide or per workload) depends on the imports, the listeners, and other
// settings.
//
// Every proxy workload of SidecarProxy type will always map to a
// SidecarScope object. If the proxy's namespace does not have a user
// specified Sidecar CRD, we will construct one that has a catch all egress
// listener that imports every public service/virtualService in the mesh.
type SidecarScope struct {
	Name string
	// This is the namespace where the sidecar takes effect,
	// maybe different from the ns where sidecar resides if sidecar is in root ns.
	Namespace string
	// The cr itself. Can be nil if we are constructing the default
	// sidecar scope
	Sidecar *networking.Sidecar

	// Version this sidecar was computed for
	Version string

	// Set of egress listeners, and their associated services.  A sidecar
	// scope should have either ingress/egress listeners or both.  For
	// every proxy workload that maps to a sidecar API object (or the
	// default object), we will go through every egress listener in the
	// object and process the Envoy listener or RDS based on the imported
	// services/virtual services in that listener.
	EgressListeners []*IstioEgressListenerWrapper

	// Union of services imported across all egress listeners, plus VirtualService destinations they don't
	// import, for use by CDS calculation. servicesByHostname holds the merged service per hostname of this union.
	services           []*Service
	servicesByHostname map[host.Name]*Service
	// Services selected by egress listeners, per hostname, in listener order. Only set for hostnames with selected
	// services other than servicesByHostname[h]. A nil value marks a hostname that only comes from a VirtualService.
	// Nil if not collected.
	shadowedServicesByHostname map[host.Name][]*Service

	// Destination rules imported across all egress listeners. This
	// contains the computed set based on public/private destination rules
	// as well as the inherited ones, in addition to the wildcard matches
	// such as *.com applying to foo.bar.com. Each hostname in this map
	// corresponds to a service in the services array above. When computing
	// CDS, we simply have to find the matching service and return the
	// destination rule.
	destinationRules        map[host.Name][]*ConsolidatedDestRule
	destinationRulesByNames map[types.NamespacedName]*config.Config

	// AuthnPolicies contains the PeerAuthentication policies relevant to this sidecar scope.
	// It only includes policies from the root namespace, the config namespace, and namespaces
	// from which services have been imported.
	AuthnPolicies PeerAuthnPolicies

	// OutboundTrafficPolicy defines the outbound traffic policy for this sidecar.
	// If OutboundTrafficPolicy is ALLOW_ANY traffic to unknown destinations will
	// be forwarded.
	OutboundTrafficPolicy *networking.OutboundTrafficPolicy

	// Set of known configs this sidecar depends on. Service and DestinationRule dependencies are
	// answered from servicesByHostname and destinationRulesByNames instead.
	// This field will be used to determine the config/resource scope
	// which means which config changes will affect the proxies within this scope.
	configDependencies sets.Set[ConfigHash]

	// VirtualServices bound to each gateway selected by this scope. Gateway names are namespace/name.
	gatewayVirtualServices map[string][]*config.Config
	// The VirtualServices above as dependencies. Kept separate from configDependencies, which
	// gateway scopes share with their namespace scope.
	gatewayConfigDependencies sets.Set[ConfigHash]

	// initOnce defers initialization of the internal indexes until first use. It is nil for scopes
	// that are fully built on creation. The PushContext is passed at initialization rather than
	// captured, so scopes reused across pushes do not retain the PushContext that created them.
	initOnce *sync.Once
	// initPush pins initialization to the creating PushContext when ScopeSidecarUpdates is disabled.
	// It is cleared once initialized.
	initPush *PushContext
}

// initialize builds the internal indexes of a lazily evaluated scope from ps. Reused scopes are only
// shared between pushes whose scope inputs are unchanged, so any such ps yields the same result.
func (sc *SidecarScope) initialize(ps *PushContext) {
	if sc.initOnce == nil {
		return
	}
	sc.initOnce.Do(func() {
		if sc.initPush != nil {
			ps = sc.initPush
			sc.initPush = nil
		}
		initSidecarScopeInternalIndexes(ps, sc, sc.Namespace)
	})
}

// MarshalJSON implements json.Marshaller
func (sc *SidecarScope) MarshalJSON() ([]byte, error) {
	// Json cannot expose unexported fields, so copy the ones we want here
	return json.MarshalIndent(map[string]any{
		"version":               sc.Version,
		"name":                  sc.Name,
		"namespace":             sc.Namespace,
		"outboundTrafficPolicy": sc.OutboundTrafficPolicy,
		"services":              sc.services,
		"egressListenerServices": slices.Map(sc.EgressListeners, func(e *IstioEgressListenerWrapper) []*Service {
			return e.services
		}),
		"servicesByHostname":     sc.servicesByHostname,
		"sidecar":                sc.Sidecar,
		"destinationRules":       sc.destinationRules,
		"gatewayVirtualServices": sc.gatewayVirtualServices,
	}, "", "  ")
}

// IstioEgressListenerWrapper is a wrapper for
// networking.IstioEgressListener object. The wrapper provides performance
// optimizations as it allows us to precompute and store the list of
// services/virtualServices that apply to this listener.
type IstioEgressListenerWrapper struct {
	// The actual IstioEgressListener api object from the Config. It can be
	// nil if this is for the default sidecar scope.
	IstioListener *networking.IstioEgressListener

	// Specifies whether matching ports is required.
	matchPort bool

	// List of services imported by this egress listener above.
	// This will be used by LDS and RDS code when
	// building the set of virtual hosts or the tcp filterchain matches for
	// a given listener port. Two listeners, on user specified ports or
	// unix domain sockets could have completely different sets of
	// services. So a global list of services per sidecar scope will be
	// incorrect. Hence the per listener set of services.
	services []*Service

	// List of virtual services imported by this egress listener above.
	// As with per listener services, this
	// will be used by RDS code to compute the virtual host configs for
	// http listeners, as well as by TCP/TLS filter code to compute the
	// service routing configs and the filter chain matches. We need a
	// virtualService set per listener and not one per sidecarScope because
	// each listener imports an independent set of virtual services.
	// Listener 1 could import a public virtual service for serviceA from
	// namespace A that has some path rewrite, while listener2 could import
	// a private virtual service for serviceA from the local namespace,
	// with a different path rewrite or no path rewrites.
	// Stored as pointers to avoid copying config.Config structs.
	virtualServices []*config.Config

	// An index of hostname to the namespaced name of the VirtualService containing the most
	// specific host match.
	mostSpecificWildcardVsIndex map[host.Name]types.NamespacedName

	// configDependencies is the set of VirtualService dependency hashes for just this listener,
	// mirroring SidecarScope.configDependencies but scoped per listener. It lets a config update be
	// checked against this listener's imports via an O(1) hash lookup per update instead of
	// scanning the (potentially large) virtualServices list on every push.
	configDependencies sets.Set[ConfigHash]
}

const defaultSidecar = "default-sidecar"

// DefaultSidecarScopeForGateway builds a SidecarScope containing services and destination rules for a gateway.
func DefaultSidecarScopeForGateway(ps *PushContext, configNamespace string) *SidecarScope {
	return sidecarScopeForServices(ps, configNamespace, ps.servicesExportedToNamespace(configNamespace))
}

func sidecarScopeForServices(ps *PushContext, configNamespace string, services []*Service) *SidecarScope {
	out := &SidecarScope{
		Name:                    defaultSidecar,
		Namespace:               configNamespace,
		destinationRules:        make(map[host.Name][]*ConsolidatedDestRule),
		destinationRulesByNames: make(map[types.NamespacedName]*config.Config),
		servicesByHostname:      make(map[host.Name]*Service, len(services)),
		Version:                 ps.PushVersion,
	}

	servicesAdded := make(map[host.Name]sidecarServiceIndex)
	// The gateway name table uses every exported service, so they act as its egress listener services.
	out.shadowedServicesByHostname = make(map[host.Name][]*Service)
	for _, s := range services {
		prev, found := servicesAdded[s.Hostname]
		out.appendSidecarServices(servicesAdded, s)
		if shadowed, f := out.shadowedServicesByHostname[s.Hostname]; f {
			out.shadowedServicesByHostname[s.Hostname] = appendEgressService(shadowed, s)
		} else if found && !sameEgressService(prev.svc, s) {
			out.shadowedServicesByHostname[s.Hostname] = []*Service{prev.svc, s}
		}
	}
	out.selectDestinationRules(ps, configNamespace)

	out.selectAuthnPolicies(ps, configNamespace)

	return out
}

// virtualServicesForServices returns the VirtualServices with a host matching one of the services. A waypoint
// only routes the services in its scope, so other VirtualServices cannot change its config.
func virtualServicesForServices(virtualServices []*config.Config, services []*Service) []*config.Config {
	exact := sets.NewWithLength[host.Name](len(services))
	var wildcards []host.Name
	for _, s := range services {
		if s.Hostname.IsWildCarded() {
			wildcards = append(wildcards, s.Hostname)
		} else {
			exact.Insert(s.Hostname)
		}
	}
	matches := func(vsHost host.Name) bool {
		if !vsHost.IsWildCarded() && exact.Contains(vsHost) {
			return true
		}
		for _, w := range wildcards {
			if vsHost.Matches(w) {
				return true
			}
		}
		if vsHost.IsWildCarded() {
			for h := range exact {
				if vsHost.Matches(h) {
					return true
				}
			}
		}
		return false
	}
	out := make([]*config.Config, 0, len(virtualServices))
	for _, vs := range virtualServices {
		for _, h := range vs.Spec.(*networking.VirtualService).Hosts {
			if matches(host.Name(h)) {
				out = append(out, vs)
				break
			}
		}
	}
	return out
}

// gatewaySidecarScope extends the initialized namespace scope of a router or ambient east-west gateway
// with the VirtualServices bound to its gateway set. The common indexes, including the mesh egress
// listener of a waypoint base, are immutable and shared with the namespace scope.
func gatewaySidecarScope(ps *PushContext, base *SidecarScope, gateways []string) *SidecarScope {
	out := *base
	out.Version = ps.PushVersion
	out.gatewayVirtualServices = make(map[string][]*config.Config, len(gateways))
	for _, gateway := range gateways {
		virtualServices := ps.virtualServicesForGateway(base.Namespace, gateway)
		out.gatewayVirtualServices[gateway] = virtualServices
		if out.gatewayConfigDependencies == nil {
			out.gatewayConfigDependencies = sets.NewWithLength[ConfigHash](len(virtualServices))
		}
		for _, vs := range virtualServices {
			out.gatewayConfigDependencies.Insert(ConfigKey{
				Kind: kind.VirtualService, Namespace: vs.Namespace, Name: vs.Name,
			}.HashCode())
		}
	}
	return &out
}

// DefaultSidecarScopeForWaypoint extends the gateway scope with mesh VirtualServices for waypoint routing.
func DefaultSidecarScopeForWaypoint(ps *PushContext, configNamespace string) *SidecarScope {
	return waypointScopeForServices(ps, configNamespace, ps.servicesExportedToNamespace(configNamespace))
}

func waypointScopeForServices(ps *PushContext, configNamespace string, services []*Service) *SidecarScope {
	out := sidecarScopeForServices(ps, configNamespace, services)

	waypointEgressListener := &IstioEgressListenerWrapper{
		virtualServices: ps.virtualServicesForGateway(configNamespace, constants.IstioMeshGateway),
	}
	waypointEgressListener.configDependencies = buildEgressListenerConfigDependencies(
		virtualServicesForServices(waypointEgressListener.virtualServices, services))
	out.EgressListeners = []*IstioEgressListenerWrapper{waypointEgressListener}

	return out
}

// convertToSidecarScope converts from Sidecar config to SidecarScope object
func convertToSidecarScope(ps *PushContext, sidecarConfig *config.Config, configNamespace string) *SidecarScope {
	out := &SidecarScope{
		Name:               defaultSidecar,
		Namespace:          configNamespace,
		servicesByHostname: make(map[host.Name]*Service),
		configDependencies: make(sets.Set[ConfigHash]),
		Version:            ps.PushVersion,
	}
	var sidecar *networking.Sidecar
	if sidecarConfig != nil {
		sidecar = sidecarConfig.Spec.(*networking.Sidecar)
		out.Sidecar = sidecar
		out.Name = sidecarConfig.Name
		out.AddConfigDependencies(ConfigKey{
			Kind:      kind.Sidecar,
			Name:      sidecarConfig.Name,
			Namespace: sidecarConfig.Namespace,
		}.HashCode())

	}

	out.initOnce = &sync.Once{}
	if !features.ScopeSidecarUpdates {
		out.initPush = ps
	}

	if features.ConvertSidecarScopeConcurrency > 1 || !features.EnableLazySidecarEvaluation {
		out.initialize(ps)
	}

	return out
}

// initSidecarScopeInternalIndexes initializes SidecarScope's internal indexes derived from PushContext
func initSidecarScopeInternalIndexes(ps *PushContext, sidecarScope *SidecarScope, configNamespace string) {
	egressConfigs := sidecarScope.Sidecar.GetEgress()
	// If egress not set, setup a default listener
	if len(egressConfigs) == 0 {
		egressConfigs = append(egressConfigs, &networking.IstioEgressListener{Hosts: []string{"*/*"}})
	}
	sidecarScope.EgressListeners = make([]*IstioEgressListenerWrapper, 0, len(egressConfigs))
	for _, e := range egressConfigs {
		sidecarScope.EgressListeners = append(sidecarScope.EgressListeners,
			convertIstioListenerToWrapper(ps, configNamespace, e))
	}

	// Now collect all the imported services across all egress listeners in
	// this sidecar crd. This is needed to generate CDS output
	sidecarScope.collectImportedServices(ps, configNamespace)

	// Select PeerAuthentication policies from namespaces relevant to this sidecar:
	// root namespace, config namespace, and namespaces of imported services.
	sidecarScope.selectAuthnPolicies(ps, configNamespace)

	// Now that we have all the services that sidecars using this scope (in
	// this config namespace) will see, identify all the destinationRules
	// that these services need
	sidecarScope.selectDestinationRules(ps, configNamespace)

	if sidecarScope.Sidecar.GetOutboundTrafficPolicy() == nil {
		if ps.Mesh.OutboundTrafficPolicy != nil {
			mode := networking.OutboundTrafficPolicy_Mode(ps.Mesh.OutboundTrafficPolicy.Mode)
			sidecarScope.OutboundTrafficPolicy = &networking.OutboundTrafficPolicy{Mode: mode}
		}
	} else {
		sidecarScope.OutboundTrafficPolicy = sidecarScope.Sidecar.GetOutboundTrafficPolicy()
	}
}

func (sc *SidecarScope) collectImportedServices(ps *PushContext, configNamespace string) {
	imported := 0
	for _, ilw := range sc.EgressListeners {
		imported += len(ilw.services)
	}
	servicesAdded := make(map[host.Name]sidecarServiceIndex, imported)
	sc.services = make([]*Service, 0, imported)
	if len(sc.servicesByHostname) == 0 {
		sc.servicesByHostname = make(map[host.Name]*Service, imported)
	}
	sc.shadowedServicesByHostname = make(map[host.Name][]*Service)
	// appendDestination adds a VirtualService destination, recording the hostname's listener services if it
	// adds the hostname or replaces its merged service with a different one (not just more ports).
	appendDestination := func(s *Service) {
		prev, found := servicesAdded[s.Hostname]
		sc.appendSidecarServices(servicesAdded, s)
		if _, f := sc.shadowedServicesByHostname[s.Hostname]; f {
			return
		}
		if !found {
			sc.shadowedServicesByHostname[s.Hostname] = nil
		} else if !sameEgressService(servicesAdded[s.Hostname].svc, prev.svc) {
			sc.shadowedServicesByHostname[s.Hostname] = []*Service{prev.svc}
		}
	}
	for _, ilw := range sc.EgressListeners {
		// First add the explicitly requested services, which take priority
		for _, s := range ilw.services {
			prev, found := servicesAdded[s.Hostname]
			sc.appendSidecarServices(servicesAdded, s)
			if services, f := sc.shadowedServicesByHostname[s.Hostname]; f {
				sc.shadowedServicesByHostname[s.Hostname] = appendEgressService(services, s)
			} else if found && !sameEgressService(prev.svc, s) {
				sc.shadowedServicesByHostname[s.Hostname] = []*Service{prev.svc, s}
			}
		}

		// Infer more possible destinations from virtual services. These are CDS dependencies,
		// so select their ports using the route destinations, which may differ from the listener port.
		// Services chosen here will not override services explicitly requested in ilw.services.
		// That way, if there is ambiguity around what hostname to pick, a user can specify the one they
		// want in the hosts field, and the potentially random choice below won't matter
		for _, vs := range ilw.virtualServices {
			// VirtualService dependency is answered by DependsOnConfig delegating to each
			// EgressListener's own configDependencies, so it isn't tracked again here.
			v := vs.Spec.(*networking.VirtualService)
			for h, ports := range virtualServiceDestinationsFilteredBySourceNamespace(v, configNamespace) {
				byNamespace := ps.ServiceIndex.HostnameAndNamespace[host.Name(h)]
				// Default to this hostname in our config namespace
				if s, ok := byNamespace[configNamespace]; ok {
					// This won't overwrite hostnames that have already been found eg because they were requested in hosts
					if matchedSvc := serviceMatchingVirtualServicePorts(s, ports); matchedSvc != nil {
						appendDestination(matchedSvc)
					}
				} else {
					// We couldn't find the hostname in our config namespace
					// We have to pick one arbitrarily for now, so we'll pick the first namespace alphabetically
					// TODO: could we choose services more intelligently based on their ports?
					if len(byNamespace) == 0 {
						// This hostname isn't found anywhere
						log.Debugf("Could not find service hostname %s parsed from %s", h, vs.Key())
						continue
					}
					// This won't overwrite hostnames that have already been found eg because they were requested in hosts
					pickNamespace := pickFirstVisibleNamespace
					if features.SidecarPickBestServiceNamespace {
						pickNamespace = pickBestVisibleNamespace
					}
					if ns := pickNamespace(ps, byNamespace, configNamespace); ns != "" {
						if matchedSvc := serviceMatchingVirtualServicePorts(byNamespace[ns], ports); matchedSvc != nil {
							appendDestination(matchedSvc)
						}
					}
				}
			}
		}
	}
}

// appendEgressService appends s unless it is already present.
func appendEgressService(services []*Service, s *Service) []*Service {
	for _, existing := range services {
		if sameEgressService(existing, s) {
			return services
		}
	}
	return append(services, s)
}

// sameEgressService reports whether a and b are the same service, ignoring ports: listeners can select it directly
// or as copies trimmed to different ports. Services sharing a hostname differ by name, registry or address.
func sameEgressService(a, b *Service) bool {
	return a == b || (a.Attributes.Namespace == b.Attributes.Namespace &&
		a.Attributes.K8sAttributes.ObjectName == b.Attributes.K8sAttributes.ObjectName &&
		a.Attributes.ServiceRegistry == b.Attributes.ServiceRegistry &&
		a.DefaultAddress == b.DefaultAddress)
}

func (sc *SidecarScope) selectAuthnPolicies(ps *PushContext, configNamespace string) {
	if ps.AuthnPolicies == nil {
		return
	}

	// Collect relevant namespaces: root namespace + config namespace + namespaces of all imported services.
	relevantNamespaces := sets.New(configNamespace, ps.AuthnPolicies.GetRootNamespace())
	for _, svc := range sc.services {
		relevantNamespaces.Insert(svc.Attributes.Namespace)
	}

	sc.AuthnPolicies = ps.AuthnPolicies.FilterPeerAuthenticationNamespaces(relevantNamespaces)

	// Add all selected PeerAuthentication policies as config dependencies
	for _, configs := range sc.AuthnPolicies.GetPeerAuthentications() {
		for _, cfg := range configs {
			sc.AddConfigDependencies(ConfigKey{
				Kind:      kind.PeerAuthentication,
				Name:      cfg.Name,
				Namespace: cfg.Namespace,
			}.HashCode())
		}
	}
}

func (sc *SidecarScope) selectDestinationRules(ps *PushContext, configNamespace string) {
	sc.destinationRules = make(map[host.Name][]*ConsolidatedDestRule)
	sc.destinationRulesByNames = make(map[types.NamespacedName]*config.Config)
	for _, s := range sc.services {
		drList := ps.destinationRule(configNamespace, s)
		if drList != nil {
			sc.destinationRules[s.Hostname] = drList
			for _, dr := range drList {
				for _, key := range dr.from {
					sc.destinationRulesByNames[key] = dr.rule
				}
			}
		}
	}
}

func convertIstioListenerToWrapper(ps *PushContext, configNamespace string,
	istioListener *networking.IstioEgressListener,
) *IstioEgressListenerWrapper {
	out := &IstioEgressListenerWrapper{
		IstioListener: istioListener,
		matchPort:     needsPortMatch(istioListener),
	}

	hostsByNamespace := make(map[string]hostClassification)

	allExactHosts := true
	for _, h := range istioListener.Hosts {
		if strings.Count(h, "/") != 1 {
			log.Errorf("Illegal host in sidecar resource: %s, host must be of form namespace/dnsName", h)
			continue
		}
		ns, name, _ := strings.Cut(h, "/")

		excluded := strings.HasPrefix(ns, excludePrefix)
		if excluded {
			ns = strings.TrimPrefix(ns, excludePrefix)
			if ns == "" {
				ns = wildcardNamespace
			}
		}
		if ns == currentNamespace {
			ns = configNamespace
		}

		hName := host.Name(name)
		hc, exists := hostsByNamespace[ns]
		if !exists {
			hc = hostClassification{exactHosts: sets.New[host.Name](), allHosts: make([]host.Name, 0)}
		}

		if excluded {
			hc.excludedHosts = append(hc.excludedHosts, hName)
			hostsByNamespace[ns] = hc
			continue
		}

		// exact hosts are saved separately for map lookup
		if !hName.IsWildCarded() {
			hc.exactHosts.Insert(hName)
		} else {
			allExactHosts = false
		}
		if ns == wildcardNamespace {
			allExactHosts = false
		}

		// allHosts contains the exact hosts and wildcard hosts,
		// since SelectVirtualServices will use `Matches` semantic matching.
		hc.allHosts = append(hc.allHosts, hName)
		hostsByNamespace[ns] = hc
	}

	out.virtualServices = SelectVirtualServices(ps.virtualServiceIndex, configNamespace, hostsByNamespace)
	var svces []*Service
	if allExactHosts {
		svces = ps.servicesForExactHosts(configNamespace, hostsByNamespace)
	} else {
		svces = ps.servicesExportedToNamespace(configNamespace)
	}
	out.services = out.selectServices(svces, configNamespace, hostsByNamespace)
	out.mostSpecificWildcardVsIndex = computeWildcardHostVirtualServiceIndex(out.virtualServices, out.services)
	out.configDependencies = buildEgressListenerConfigDependencies(out.virtualServices)

	return out
}

// buildEgressListenerConfigDependencies computes the per-listener config dependency hashes (see
// IstioEgressListenerWrapper.configDependencies) for the given listener's imported VirtualServices.
func buildEgressListenerConfigDependencies(virtualServices []*config.Config) sets.Set[ConfigHash] {
	deps := sets.New[ConfigHash]()
	for _, vs := range virtualServices {
		deps.Insert(ConfigKey{Kind: kind.VirtualService, Namespace: vs.Namespace, Name: vs.Name}.HashCode())
	}
	return deps
}

// servicesForExactHosts resolves the candidate services for an egress listener whose hosts are all exact
// (non-wildcard) and explicitly namespaced, via direct lookups in ps.ServiceIndex.HostnameAndNamespace instead
// of scanning every service visible to configNamespace. It is a fast-path replacement for
// servicesExportedToNamespace; the returned list is fed to selectServices, exactly like the scan-based path.
func (ps *PushContext) servicesForExactHosts(configNamespace string,
	hostsByNamespace map[string]hostClassification,
) []*Service {
	var candidates []*Service
	for ns, hc := range hostsByNamespace {
		for hName := range hc.exactHosts {
			byNamespace, ok := ps.ServiceIndex.HostnameAndNamespace[hName]
			if !ok {
				continue
			}
			svc, ok := byNamespace[ns]
			if !ok {
				continue
			}
			// HostnameAndNamespace contains all services regardless of exportTo, so visibility is reapplied.
			if !ps.IsServiceVisible(svc, configNamespace) {
				continue
			}
			candidates = append(candidates, svc)
		}
	}
	// Sort for deterministic output, matching servicesExportedToNamespace (built from creation-ordered services).
	return SortServicesByCreationTime(candidates)
}

// GetEgressListenerForRDS returns the egress listener corresponding to
// the listener port or the bind address or the catch all listener
func (sc *SidecarScope) GetEgressListenerForRDS(port int, bind string) *IstioEgressListenerWrapper {
	if sc == nil {
		return nil
	}

	for _, e := range sc.EgressListeners {
		// We hit a catchall listener. This is the last listener in the list of listeners
		// return as is
		if e.IstioListener == nil || e.IstioListener.Port == nil {
			return e
		}

		// Check if the ports match
		// for unix domain sockets (i.e. port == 0), check if the bind is equal to the routeName
		if int(e.IstioListener.Port.Number) == port {
			if port == 0 { // unix domain socket
				if e.IstioListener.Bind == bind {
					return e
				}
				// no match.. continue searching
				continue
			}
			// this is a non-zero port match
			return e
		}
	}

	// This should never be reached unless user explicitly set an empty array for egress
	// listeners which we actually forbid
	return nil
}

// HasIngressListener returns if the sidecar scope has ingress listener set
func (sc *SidecarScope) HasIngressListener() bool {
	if sc == nil {
		return false
	}

	if sc.Sidecar == nil || len(sc.Sidecar.Ingress) == 0 {
		return false
	}

	return true
}

// InboundConnectionPoolForPort returns the connection pool settings for a specific inbound port. If there's not a
// setting for that specific port, then the settings at the Sidecar resource are returned. If neither exist,
// then nil is returned so the caller can decide what values to fall back on.
func (sc *SidecarScope) InboundConnectionPoolForPort(port int) *networking.ConnectionPoolSettings {
	if sc == nil || sc.Sidecar == nil {
		return nil
	}

	for _, in := range sc.Sidecar.Ingress {
		if int(in.Port.Number) == port {
			if in.GetConnectionPool() != nil {
				return in.ConnectionPool
			}
		}
	}

	// if set, it'll be non-nil and have values (guaranteed by validation); or if unset it'll be nil
	return sc.Sidecar.GetInboundConnectionPool()
}

// Services returns the list of services imported by this egress listener
func (ilw *IstioEgressListenerWrapper) Services() []*Service {
	return ilw.services
}

// VirtualServices returns the list of virtual services imported by this
// egress listener. Returns pointers to avoid copying config.Config structs.
func (ilw *IstioEgressListenerWrapper) VirtualServices() []*config.Config {
	return ilw.virtualServices
}

// MostSpecificWildcardVirtualServiceIndex returns the mostSpecificWildcardVsIndex for this egress
// listener.
func (ilw *IstioEgressListenerWrapper) MostSpecificWildcardVirtualServiceIndex() map[host.Name]types.NamespacedName {
	return ilw.mostSpecificWildcardVsIndex
}

// DependsOnConfig determines if this egress listener's built content depends on the given
// VirtualService, via an O(1) lookup against the hashes precomputed in configDependencies rather
// than scanning VirtualServices().
func (ilw *IstioEgressListenerWrapper) DependsOnConfig(key ConfigKey) bool {
	return ilw.configDependencies.Contains(key.HashCode())
}

// MayUseHosts reports whether a host could match a service in the scope. A nil scope matches everything.
func (sc *SidecarScope) MayUseHosts(hosts []host.Name) bool {
	if sc == nil {
		return true
	}
	for _, h := range hosts {
		if !h.IsWildCarded() {
			if _, f := sc.servicesByHostname[h]; f {
				return true
			}
		}
		for name := range sc.servicesByHostname {
			if h.Matches(name) {
				return true
			}
		}
	}
	return false
}

// DependsOnConfig determines if the proxy depends on the given config.
// Returns whether depends on this config or this kind of config is not scoped(unknown to be depended) here.
// Gateway-specific scopes also depend on the VirtualServices bound to their gateways.
func (sc *SidecarScope) DependsOnConfig(config ConfigKey, rootNs string) bool {
	if sc == nil {
		return true
	}

	// This kind of config will trigger a change if made in the root namespace or the same namespace
	if clusterScopedKnownConfigTypes.Contains(config.Kind) {
		return config.Namespace == rootNs || config.Namespace == sc.Namespace
	}

	// This kind of config is unknown to sidecarScope.
	if _, f := sidecarScopedKnownConfigTypes[config.Kind]; !f {
		return true
	}

	switch config.Kind {
	case kind.Endpoints:
		// Only EDS uses endpoints, and only those of the merged service for the hostname.
		if svc := sc.servicesByHostname[host.Name(config.Name)]; svc != nil && svc.Attributes.Namespace == config.Namespace {
			return true
		}
	case kind.ServiceEntry:
		// Listeners and the name table also use egress listener services shadowed by the merged one.
		hostname := host.Name(config.Name)
		if svc := sc.servicesByHostname[hostname]; svc != nil && svc.Attributes.Namespace == config.Namespace {
			return true
		}
		for _, svc := range sc.shadowedServicesByHostname[hostname] {
			if svc.Attributes.Namespace == config.Namespace {
				return true
			}
		}
	case kind.DNSName:
		// Only the name table uses DNSName, and only with egress listener services, not VirtualService destinations.
		hostname := host.Name(config.Name)
		services, f := sc.shadowedServicesByHostname[hostname]
		if !f {
			if svc := sc.servicesByHostname[hostname]; svc != nil {
				services = []*Service{svc}
			}
		}
		for _, svc := range services {
			if svc.Attributes.Namespace == config.Namespace {
				return true
			}
		}
	case kind.DestinationRule:
		// Only DestinationRules selected for the scope's services.
		if _, f := sc.destinationRulesByNames[types.NamespacedName{Name: config.Name, Namespace: config.Namespace}]; f {
			return true
		}
	case kind.VirtualService:
		// Each EgressListener tracks its own VirtualService dependencies.
		for _, ilw := range sc.EgressListeners {
			if ilw.DependsOnConfig(config) {
				return true
			}
		}
	}

	// Dependencies added through AddConfigDependencies still apply.
	hash := config.HashCode()
	return sc.configDependencies.Contains(hash) || sc.gatewayConfigDependencies.Contains(hash)
}

// GatewayVirtualServices returns the VirtualServices bound to the namespace/name gateway in this scope.
// Only the gateway-specific scopes of routers and ambient east-west gateways carry them. SetSidecarScope
// selects those scopes from the proxy's merged gateways, so it must run after SetGatewaysForProxy.
func (sc *SidecarScope) GatewayVirtualServices(gateway string) []*config.Config {
	return sc.gatewayVirtualServices[gateway]
}

func (sc *SidecarScope) GetService(hostname host.Name) *Service {
	if sc == nil {
		return nil
	}
	return sc.servicesByHostname[hostname]
}

// AddConfigDependencies add extra config dependencies to this scope. This action should be done before the
// SidecarScope being used to avoid concurrent read/write.
func (sc *SidecarScope) AddConfigDependencies(dependencies ...ConfigHash) {
	if sc == nil {
		return
	}
	if sc.configDependencies == nil {
		sc.configDependencies = sets.New(dependencies...)
	} else {
		sc.configDependencies.InsertAll(dependencies...)
	}
}

// DestinationRule returns a destinationrule for a svc.
func (sc *SidecarScope) DestinationRule(direction TrafficDirection, proxy *Proxy, svc host.Name) *ConsolidatedDestRule {
	destinationRules := sc.destinationRules[svc]
	var catchAllDr *ConsolidatedDestRule
	for _, destRule := range destinationRules {
		destinationRule := destRule.rule.Spec.(*networking.DestinationRule)
		if destinationRule.GetWorkloadSelector() == nil {
			catchAllDr = destRule
		}
		// filter DestinationRule based on workloadSelector for outbound configs.
		// WorkloadSelector configuration is honored only for outbound configuration, because
		// for inbound configuration, the settings at sidecar would be more explicit and the preferred way forward.
		if sc.Namespace == destRule.rule.Namespace &&
			destinationRule.GetWorkloadSelector() != nil && direction == TrafficDirectionOutbound {
			workloadSelector := labels.Instance(destinationRule.GetWorkloadSelector().GetMatchLabels())
			// return destination rule if workload selector matches
			if workloadSelector.SubsetOf(proxy.Labels) {
				return destRule
			}
		}
	}
	// If there is no workload specific destinationRule, return the wild carded dr if present.
	if catchAllDr != nil {
		return catchAllDr
	}
	return nil
}

// DestinationRuleConfig returns merged destination rules for a svc.
func (sc *SidecarScope) DestinationRuleConfig(direction TrafficDirection, proxy *Proxy, svc host.Name) *config.Config {
	cdr := sc.DestinationRule(direction, proxy, svc)
	if cdr == nil {
		return nil
	}
	return cdr.rule
}

// Services returns the list of services that are visible to a sidecar.
func (sc *SidecarScope) Services() []*Service {
	return sc.services
}

// Services returns the list of services that are visible to a sidecar.
func (sc *SidecarScope) ServicesByHostname() map[host.Name]*Service {
	return sc.servicesByHostname
}

// ServicesForEgressHostname returns the egress listener services for the hostname, in listener order, including
// those shadowed by ServicesByHostname.
func (sc *SidecarScope) ServicesForEgressHostname(hostname host.Name) []*Service {
	if sc.shadowedServicesByHostname == nil {
		return nil
	}
	if services, f := sc.shadowedServicesByHostname[hostname]; f {
		return services
	}
	if svc := sc.servicesByHostname[hostname]; svc != nil {
		return []*Service{svc}
	}
	return nil
}

// Testing Only. This allows tests to inject a config without having the mock.
func (sc *SidecarScope) SetDestinationRulesForTesting(configs []config.Config) {
	sc.destinationRulesByNames = make(map[types.NamespacedName]*config.Config)
	for _, c := range configs {
		sc.destinationRulesByNames[types.NamespacedName{Name: c.Name, Namespace: c.Namespace}] = &c
	}
}

func (sc *SidecarScope) DestinationRuleByName(name, namespace string) *config.Config {
	if sc == nil {
		return nil
	}
	return sc.destinationRulesByNames[types.NamespacedName{
		Name:      name,
		Namespace: namespace,
	}]
}

// ServicesForHostname returns a list of services that fall under the hostname provided. This hostname
// can be a wildcard.
func (sc *SidecarScope) ServicesForHostname(hostname host.Name) []*Service {
	if !hostname.IsWildCarded() {
		if svc, f := sc.servicesByHostname[hostname]; f {
			return []*Service{svc}
		}
		return nil
	}
	services := make([]*Service, 0)
	for _, svc := range sc.services {
		if hostname.Matches(svc.Hostname) {
			services = append(services, svc)
		}
	}
	return services
}

// Return filtered services through the hosts field in the egress portion of the Sidecar config.
// Note that the returned service could be trimmed.
// TODO: support merging services within this egress listener to align with SidecarScope's behavior.
func (ilw *IstioEgressListenerWrapper) selectServices(services []*Service, configNamespace string, hostsByNamespace map[string]hostClassification) []*Service {
	importedServices := make([]*Service, 0)
	wildcardHosts, wnsFound := hostsByNamespace[wildcardNamespace]
	for _, s := range services {
		configNamespace := s.Attributes.Namespace
		nsHosts, nsFound := hostsByNamespace[configNamespace]

		// Skip services excluded by a ~-prefixed host in the service's namespace or wildcard scope.
		if (nsFound && nsHosts.Excluded(s.Hostname)) || (wnsFound && wildcardHosts.Excluded(s.Hostname)) {
			continue
		}

		// Check if there is an explicit import of form ns/* or ns/host
		if nsFound {
			if svc := matchingAliasService(nsHosts, matchingService(nsHosts, s, ilw)); svc != nil {
				importedServices = append(importedServices, svc)
				continue
			}
		}

		// Check if there is an import of form */host or */*
		if wnsFound {
			if svc := matchingAliasService(wildcardHosts, matchingService(wildcardHosts, s, ilw)); svc != nil {
				importedServices = append(importedServices, svc)
			}
		}
	}

	if features.UnifiedSidecarScoping {
		type namespaceProvider struct {
			Namespace         string
			KubernetesService bool
		}
		validServices := make(map[host.Name]namespaceProvider, len(importedServices))
		for _, svc := range importedServices {
			np := namespaceProvider{Namespace: svc.Attributes.Namespace, KubernetesService: svc.Attributes.ServiceRegistry == provider.Kubernetes}
			ex, f := validServices[svc.Hostname]
			// Select a single namespace for a given hostname.
			// If the same hostname is imported from multiple namespaces, pick the one in the configNamespace
			// If neither are in configNamespace, an arbitrary one will be chosen, preferring Kubernetes services over ServiceEntry
			if !f {
				// First time we saw the hostname, take it
				validServices[svc.Hostname] = np
			} else if svc.Attributes.Namespace == configNamespace {
				// We have seen the hostname, but now its in the configNamespace which has precedence
				validServices[svc.Hostname] = np
			} else if !ex.KubernetesService && np.KubernetesService && (np.Namespace == configNamespace || ex.Namespace != configNamespace) {
				// We saw the hostname, but this time it is a Kubernetes service, rather than a ServiceEntry for the same hostname.
				// Make sure this isn't preempting the "same namespace wins" rule as well.
				// Prefer this one.
				validServices[svc.Hostname] = np
			}
		}

		// Filter down to just instances in scope for the service
		return slices.FilterInPlace(importedServices, func(svc *Service) bool {
			return validServices[svc.Hostname].Namespace == svc.Attributes.Namespace
		})
	}
	// Legacy path
	validServices := make(map[host.Name]string, len(importedServices))
	for _, svc := range importedServices {
		_, f := validServices[svc.Hostname]
		// Select a single namespace for a given hostname.
		// If the same hostname is imported from multiple namespaces, pick the one in the configNamespace
		// If neither are in configNamespace, an arbitrary one will be chosen
		if !f || svc.Attributes.Namespace == configNamespace {
			validServices[svc.Hostname] = svc.Attributes.Namespace
		}
	}

	// Filter down to just instances in scope for the service
	return slices.FilterInPlace(importedServices, func(svc *Service) bool {
		return validServices[svc.Hostname] == svc.Attributes.Namespace
	})
}

// Return the original service or a trimmed service which has a subset of the ports in original service.
func matchingService(importedHosts hostClassification, service *Service, ilw *IstioEgressListenerWrapper) *Service {
	if importedHosts.Matches(service.Hostname) {
		if ilw.matchPort {
			return serviceMatchingListenerPort(service, ilw)
		}
		return service
	}
	return nil
}

// matchingAliasService the original service or a trimmed service which has a subset of aliases, based on imports from sidecar
func matchingAliasService(importedHosts hostClassification, service *Service) *Service {
	if service == nil {
		return nil
	}
	matched := make([]NamespacedHostname, 0, len(service.Attributes.Aliases))
	for _, alias := range service.Attributes.Aliases {
		if importedHosts.Matches(alias.Hostname) {
			matched = append(matched, alias)
		}
	}

	if len(matched) == len(service.Attributes.Aliases) {
		return service
	}
	sc := service.ShallowCopy()
	sc.Attributes.Aliases = matched
	return sc
}

// serviceMatchingListenerPort constructs service with listener port.
func serviceMatchingListenerPort(service *Service, ilw *IstioEgressListenerWrapper) *Service {
	for _, port := range service.Ports {
		if port.Port == int(ilw.IstioListener.Port.GetNumber()) {
			// when there is one port, the port is listener port, we do not need to update the `service`,
			// so DeepCopy is not needed. Most services may only have one port, this special treatment
			// allows us to save DeepCopy consumption.
			if len(service.Ports) == 1 {
				return service
			}
			// when there are multiple ports, construct service with listener port
			sc := service.ShallowCopy()
			p := *port
			sc.Ports = PortList{&p}
			return sc
		}
	}
	return nil
}

func serviceMatchingVirtualServicePorts(service *Service, vsDestPorts sets.Set[int]) *Service {
	// A value of 0 in vsDestPorts is used as a sentinel to indicate a dependency
	// on every port of the service.
	if len(vsDestPorts) == 0 || vsDestPorts.Contains(0) {
		return service
	}

	foundPorts := make([]*Port, 0)
	for _, port := range service.Ports {
		if vsDestPorts.Contains(port.Port) {
			p := *port
			foundPorts = append(foundPorts, &p)
		}
	}

	if len(foundPorts) == len(service.Ports) {
		return service
	}

	if len(foundPorts) > 0 {
		sc := service.ShallowCopy()
		sc.Ports = foundPorts
		return sc
	}

	// If the service has more than one port, and the Virtual Service only
	// specifies destination ports not found in the service, we'll simply
	// not add the service to the sidecar as an optimization, because
	// traffic will not route properly anyway.
	log.Warnf("Failed to find any VirtualService destination ports %v exposed by Service %s", vsDestPorts, service.Hostname)
	return nil
}

// computeWildcardHostVirtualServiceIndex computes the wildcardHostVirtualServiceIndex for a given
// (sorted) list of virtualServices. This is used to optimize the lookup of the most specific wildcard host.
//
// N.B the caller MUST presort virtualServices based on the desired precedence for duplicate hostnames.
// This function will persist that order and not overwrite any previous entries for a given hostname.
func computeWildcardHostVirtualServiceIndex(virtualServices []*config.Config, services []*Service) map[host.Name]types.NamespacedName {
	fqdnVirtualServiceHostIndex := make(map[host.Name]*config.Config, len(virtualServices))
	wildcardVirtualServiceHostIndex := make(map[host.Name]*config.Config, len(virtualServices))
	for _, vs := range virtualServices {
		v := vs.Spec.(*networking.VirtualService)
		for _, h := range v.Hosts {
			// We may have duplicate (not just overlapping) hosts; assume the list of VS is sorted already
			// and never overwrite existing entries
			if host.Name(h).IsWildCarded() {
				_, exists := wildcardVirtualServiceHostIndex[host.Name(h)]
				if !exists {
					wildcardVirtualServiceHostIndex[host.Name(h)] = vs
				}
			} else {
				_, exists := fqdnVirtualServiceHostIndex[host.Name(h)]
				if !exists {
					fqdnVirtualServiceHostIndex[host.Name(h)] = vs
				}
			}
		}
	}

	mostSpecificWildcardVsIndex := make(map[host.Name]types.NamespacedName)
	for _, svc := range services {
		_, ref, exists := MostSpecificHostMatch(svc.Hostname, fqdnVirtualServiceHostIndex, wildcardVirtualServiceHostIndex)
		if !exists {
			// This svc doesn't have a virtualService; skip
			continue
		}
		mostSpecificWildcardVsIndex[svc.Hostname] = ref.NamespacedName()
	}

	return mostSpecificWildcardVsIndex
}

func needsPortMatch(l *networking.IstioEgressListener) bool {
	// If a listener is defined with a port, we should match services with port except in the following case.
	//  - If Port's protocol is proxy protocol(HTTP_PROXY) in which case the egress listener is used as generic egress http proxy.
	return l != nil && l.Port.GetNumber() != 0 &&
		protocol.Parse(l.Port.Protocol) != protocol.HTTP_PROXY
}

type sidecarServiceIndex struct {
	svc   *Service
	index int // index record the position of the svc in slice
}

// append services to the sidecar scope, and merge services with the same hostname.
func (sc *SidecarScope) appendSidecarServices(servicesAdded map[host.Name]sidecarServiceIndex, s *Service) {
	if s == nil {
		return
	}
	if foundSvc, found := servicesAdded[s.Hostname]; !found {
		sc.services = append(sc.services, s)
		servicesAdded[s.Hostname] = sidecarServiceIndex{s, len(sc.services) - 1}
		sc.servicesByHostname[s.Hostname] = s
	} else {
		existing := foundSvc.svc
		// Skip services which are already added, this can happen when a service is explicitly requested
		// but is also a virtualservice destination, or if the service is a destination of multiple virtualservices
		if s == existing {
			log.Debugf("Service %s/%s from registry %s ignored as it is already added", s.Attributes.Namespace, s.Hostname, s.Attributes.ServiceRegistry)
			return
		}
		// We do not merge k8s service with any other services from other registries
		if existing.Attributes.ServiceRegistry == provider.Kubernetes && s.Attributes.ServiceRegistry != provider.Kubernetes {
			log.Debugf("Service %s/%s from registry %s ignored as there is an existing service in Kubernetes already %s/%s/%s",
				s.Attributes.Namespace, s.Hostname, s.Attributes.ServiceRegistry,
				existing.Attributes.Namespace, existing.Hostname, existing.Attributes.ServiceRegistry)
			return
		}
		// In some scenarios, there may be multiple Services defined for the same hostname due to ServiceEntry allowing
		// arbitrary hostnames. In these cases, we want to pick the first Service, which is the oldest. This ensures
		// newly created Services cannot take ownership unexpectedly. However, the Service is from Kubernetes it should
		// take precedence over ones not. This prevents someone from "domain squatting" on the hostname before a Kubernetes Service is created.
		if existing.Attributes.ServiceRegistry != provider.Kubernetes && s.Attributes.ServiceRegistry == provider.Kubernetes {
			log.Debugf("Service %s/%s from registry %s ignored as there is a Kubernetes service with the same host name %s/%s/%s",
				existing.Attributes.Namespace, existing.Hostname, existing.Attributes.ServiceRegistry,
				s.Attributes.Namespace, s.Hostname, s.Attributes.ServiceRegistry)
			// replace service in slice
			sc.services[foundSvc.index] = s
			// Update index as well, so that future reads will merge into the new service
			foundSvc.svc = s
			servicesAdded[foundSvc.svc.Hostname] = foundSvc
			sc.servicesByHostname[s.Hostname] = s
			return
		}

		// if both services have the same ports, no need to merge and we save a deepcopy
		if existing.Ports.EqualsIgnoringTargetPorts(s.Ports) {
			log.Debugf("Service %s/%s from registry %s ignored as it has the same ports as %s/%s/%s", s.Attributes.Namespace, s.Hostname,
				s.Attributes.ServiceRegistry, existing.Attributes.Namespace, existing.Hostname, existing.Attributes.ServiceRegistry)
			return
		}

		if !canMergeServices(existing, s) {
			log.Debugf("Service %s/%s from registry %s ignored by %s/%s/%s", s.Attributes.Namespace, s.Hostname, s.Attributes.ServiceRegistry,
				existing.Attributes.Namespace, existing.Hostname, existing.Attributes.ServiceRegistry)
			return
		}

		// If it comes here, it means we can merge the services.
		// Merge the ports to service when each listener generates partial service.
		// We only merge if the found service is in the same namespace as the one we're trying to add
		copied := foundSvc.svc.ShallowCopy()
		// Deep copy existing ports
		copied.Ports = make(PortList, 0, len(foundSvc.svc.Ports)+len(s.Ports))
		for _, port := range foundSvc.svc.Ports {
			p := *port
			copied.Ports = append(copied.Ports, &p)
		}
		// Add new ports from s, avoiding duplicates
		for _, p := range s.Ports {
			found := false
			for _, osp := range copied.Ports {
				if p.Port == osp.Port {
					found = true
					break
				}
			}
			if !found {
				copied.Ports = append(copied.Ports, p)
			}
		}
		// replace service in slice
		sc.services[foundSvc.index] = copied
		// Update index as well, so that future reads will merge into the new service
		foundSvc.svc = copied
		servicesAdded[foundSvc.svc.Hostname] = foundSvc
		// update the existing service in the map to the merged one
		sc.servicesByHostname[s.Hostname] = copied
	}
}

func canMergeServices(s1, s2 *Service) bool {
	// Hostname has been compared in the caller `appendSidecarServices`, so we do not need to compare again.
	if s1.Attributes.Namespace != s2.Attributes.Namespace {
		return false
	}
	if s1.Resolution != s2.Resolution {
		return false
	}
	// kuberneres service registry has been checked before
	if s1.Attributes.ServiceRegistry != s2.Attributes.ServiceRegistry {
		return false
	}

	if !maps.Equal(s1.Attributes.Labels, s2.Attributes.Labels) {
		return false
	}

	if !maps.Equal(s1.Attributes.LabelSelectors, s2.Attributes.LabelSelectors) {
		return false
	}

	if !maps.Equal(s1.Attributes.ExportTo, s2.Attributes.ExportTo) {
		return false
	}

	return true
}

// Pick the Service namespace visible to the configNamespace namespace.
// If it does not exist, return an empty string,
// If there are more than one, pick the first alphabetically.
func pickFirstVisibleNamespace(ps *PushContext, byNamespace map[string]*Service, configNamespace string) string {
	nss := make([]string, 0, len(byNamespace))
	for ns := range byNamespace {
		if ps.IsServiceVisible(byNamespace[ns], configNamespace) {
			nss = append(nss, ns)
		}
	}
	if len(nss) > 0 {
		sort.Strings(nss)
		return nss[0]
	}
	return ""
}

// Pick the best Service namespace visible to the configNamespace namespace.
// If it does not exist, return an empty string.
// Best is defined as:
// 1. contains a Kubernetes service and is visible to configNamespace
// 2. contains the oldest non-Kubernetes service which is visible to configNamespace
// This does not consider whether a svc is in the configNamespace,
// the calling logic has already attempted a direct lookup of byNamespace[configNamespace]
func pickBestVisibleNamespace(ps *PushContext, byNamespace map[string]*Service, configNamespace string) string {
	var currentBestService *Service
	for _, svc := range byNamespace {
		if ps.IsServiceVisible(svc, configNamespace) {
			// if we have a visible kube service, use it
			if svc.Attributes.ServiceRegistry == provider.Kubernetes {
				return svc.NamespacedName().Namespace
			}
			// if this is the first visible service, or it's older than our current best, then it is the new best that we have seen
			if currentBestService == nil || svc.CreationTime.Before(currentBestService.CreationTime) {
				currentBestService = svc
			}
		}
	}
	if currentBestService != nil {
		return currentBestService.NamespacedName().Namespace
	}
	return ""
}
