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

package virtualservice

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	klabels "k8s.io/apimachinery/pkg/labels"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"istio.io/api/annotation"
	"istio.io/api/label"
	meshconfig "istio.io/api/mesh/v1alpha1"
	"istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/config/kube/gatewaycommon"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/serviceregistry/kube"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/analysis"
	"istio.io/istio/pkg/config/analysis/analyzers/util"
	"istio.io/istio/pkg/config/analysis/msg"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/gateway"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/protocol"
	"istio.io/istio/pkg/config/resource"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/util/sets"
)

// The analyzers in this file check TLS routes to wildcard DYNAMIC_DNS ServiceEntries. istiod builds these routes
// only when ENABLE_WILDCARD_HOST_SERVICE_ENTRIES_FOR_TLS is set, so both analyzers stay silent unless every istiod
// Deployment sets it. When the analyzers cannot tell what istiod does, they stay silent.

// WildcardSNIGatewayAnalyzer checks gateway PASSTHROUGH TLS routes to wildcard DYNAMIC_DNS ServiceEntries.
type WildcardSNIGatewayAnalyzer struct{}

// WildcardSNIWaypointAnalyzer checks waypoint TLS matches for wildcard DYNAMIC_DNS ServiceEntries.
type WildcardSNIWaypointAnalyzer struct{}

var (
	_ analysis.Analyzer = &WildcardSNIGatewayAnalyzer{}
	_ analysis.Analyzer = &WildcardSNIWaypointAnalyzer{}
)

const (
	wildcardTLSFlag             = "ENABLE_WILDCARD_HOST_SERVICE_ENTRIES_FOR_TLS"
	scopeGatewayToNamespaceFlag = "PILOT_SCOPE_GATEWAY_TO_NAMESPACE"
	strictGatewayMergingFlag    = "PILOT_ENABLE_STRICT_GATEWAY_MERGING"
)

// Metadata implements Analyzer
func (a *WildcardSNIGatewayAnalyzer) Metadata() analysis.Metadata {
	return analysis.Metadata{
		Name:        "virtualservice.WildcardSNIGatewayAnalyzer",
		Description: "Checks gateway TLS routes to wildcard DYNAMIC_DNS ServiceEntries",
		Inputs: []config.GroupVersionKind{
			gvk.Deployment,
			gvk.Gateway,
			gvk.KubernetesGateway,
			gvk.MeshConfig,
			gvk.MutatingWebhookConfiguration,
			gvk.Namespace,
			gvk.Pod,
			gvk.ServiceEntry,
			gvk.TLSRoute,
			gvk.VirtualService,
		},
	}
}

// Metadata implements Analyzer
func (a *WildcardSNIWaypointAnalyzer) Metadata() analysis.Metadata {
	return analysis.Metadata{
		Name:        "virtualservice.WildcardSNIWaypointAnalyzer",
		Description: "Checks waypoint TLS routes to wildcard DYNAMIC_DNS ServiceEntries",
		Inputs: []config.GroupVersionKind{
			gvk.Deployment,
			gvk.GatewayClass,
			gvk.KubernetesGateway,
			gvk.MeshConfig,
			gvk.MutatingWebhookConfiguration,
			gvk.Namespace,
			gvk.ServiceEntry,
			gvk.TLSRoute,
			gvk.VirtualService,
		},
	}
}

// Analyze implements Analyzer
func (a *WildcardSNIGatewayAnalyzer) Analyze(c analysis.Context) {
	istiod := readIstiodFlags(c)
	if !istiod.wildcardTLS || !istiod.gatewayWildcardTLS {
		return
	}
	mesh := fetchMeshConfig(c)
	serviceEntries := indexServiceEntries(c, mesh)
	if !serviceEntries.hasWildcard {
		return
	}
	proxies := newGatewayProxyIndex(c, istiod)

	c.ForEach(gvk.VirtualService, func(r *resource.Instance) bool {
		vs := r.Message.(*v1alpha3.VirtualService)
		// Only rules with one destination to a wildcard ServiceEntry host get the wildcard check
		// (gatewayWildcardDestination).
		if !slices.ContainsFunc(vs.Tls, func(tls *v1alpha3.TLSRoute) bool {
			h := tls.GetRoute()
			return len(h) == 1 && host.Name(h[0].GetDestination().GetHost()).IsWildCarded() && len(serviceEntries.byHost[h[0].GetDestination().GetHost()]) > 0
		}) {
			return true
		}
		vsNs := r.Metadata.FullName.Namespace.String()
		reported := sets.New[string]()
		for _, gwName := range vs.Gateways {
			if gwName == util.MeshGateway {
				continue
			}
			gwFullName := resolveGatewayName(gwName, vsNs)
			gwNs, gwLocalName, _ := strings.Cut(gwFullName, "/")
			gwResource := c.Find(gvk.Gateway, resource.NewFullName(resource.Namespace(gwNs), resource.LocalName(gwLocalName)))
			if gwResource == nil {
				continue
			}
			gw := gwResource.Message.(*v1alpha3.Gateway)
			// A Gateway without a selector applies to every gateway pod, and the analyzer cannot tell gateway pods from
			// pods without a proxy once istioctl strips pod specs, so it stays silent.
			if len(gw.Selector) == 0 {
				continue
			}
			pods := proxies.podsFor(gw, gwNs, false)
			// istiod resolves routes and services from the namespace of the gateway pods, not of the Gateway.
			for _, proxyNs := range proxies.namespaces(gw, gwNs) {
				if !exportedTo(vs.ExportTo, mesh.GetDefaultVirtualServiceExportTo(), vsNs, proxyNs) {
					continue
				}
				for si, server := range gw.Servers {
					// istiod uses tls routes only on a TLS server (gateway.IsTLSServer): a server without tls settings gets
					// an opaque TCP chain from the tcp routes, and an HTTP server with httpsRedirect an HTTP chain
					// (gateway.go, createGatewayTCPFilterChainOpts and buildGatewayTCPBasedFilterChains). GetMode() alone
					// is PASSTHROUGH for both. A server without a port (only in files; the CRD requires it) is not
					// configured.
					if server.GetPort() == nil || !gateway.IsTLSServer(server) ||
						server.GetTls().GetMode() != v1alpha3.ServerTLSSettings_PASSTHROUGH || !serverBindsVirtualService(server, gwNs, vs, vsNs) ||
						proxies.duplicated(istioServerID(gwResource, si), server.Port.Number, server.Bind,
							sanitizeServerHosts(server.Hosts, gwNs), false, pods) {
						continue
					}
					for i, tls := range vs.Tls {
						// Files are not validated, so a list item can be null.
						if len(tls.GetRoute()) != 1 {
							continue
						}
						seHost := tls.Route[0].GetDestination().GetHost()
						if serviceEntries.wildcardDynamicDNS(seHost, proxyNs) == nil {
							continue
						}
						for j, match := range tls.Match {
							if match == nil || !l4Match(match.Port, match.Gateways, server, gwFullName, vsNs) || sniHostsUnder(match.SniHosts, seHost) {
								continue
							}
							// istiod skips this rule (gateway.go, buildGatewayNetworkFiltersFromTLSRoutes).
							if reported.InsertContains(fmt.Sprintf("%s/%d/%d", gwFullName, i, j)) {
								continue
							}
							m := msg.NewGatewayWildcardSNIHostsNotUnderHost(r, gwFullName, i, fmt.Sprint(match.SniHosts), seHost)
							if line, ok := util.ErrorLine(r, fmt.Sprintf(util.VSTLSMatchSNIHost, i, j)); ok {
								m.Line = line
							}
							c.Report(gvk.VirtualService, m)
						}
					}
				}
			}
		}
		return true
	})
	analyzeGatewayTLSRoutes(c, serviceEntries, mesh, istiod.revisions, proxies)
}

// Analyze implements Analyzer
func (a *WildcardSNIWaypointAnalyzer) Analyze(c analysis.Context) {
	istiod := readIstiodFlags(c)
	if !istiod.wildcardTLS {
		return
	}
	mesh := fetchMeshConfig(c)
	serviceEntries := indexServiceEntries(c, mesh)
	if !serviceEntries.hasWildcard {
		return
	}
	bound := waypointBoundServiceEntries(c, serviceEntries, mesh, istiod.revisions)
	if len(bound) == 0 {
		return
	}
	analyzeWaypointTLSRoutes(c, bound, serviceEntries, mesh)

	c.ForEach(gvk.VirtualService, func(r *resource.Instance) bool {
		vs := r.Message.(*v1alpha3.VirtualService)
		vsNs := r.Metadata.FullName.Namespace.String()
		seList := bound[vsNs]
		if len(vs.Tls) == 0 || len(seList) == 0 || (len(vs.Gateways) > 0 && !slices.Contains(vs.Gateways, util.MeshGateway)) {
			return true
		}
		for _, s := range seList {
			// The waypoint uses VirtualServices in its own or the ServiceEntry namespace whose hosts match the
			// ServiceEntry host (listener_waypoint.go, getVirtualServiceForWaypoint), if they are visible to it.
			if !exportedTo(vs.ExportTo, mesh.GetDefaultVirtualServiceExportTo(), vsNs, s.waypointNamespace) ||
				!slices.ContainsFunc(vs.Hosts, func(h string) bool { return host.Name(h).Matches(host.Name(s.host)) }) {
				continue
			}
			for i, tls := range vs.Tls {
				// Only rules for traffic to this ServiceEntry: they send to it, or a match names SNI hosts that overlap it.
				// The destination can be another host. Rules only for other hosts of the VirtualService are not meant for it.
				if !slices.ContainsFunc(tls.Route, func(d *v1alpha3.RouteDestination) bool { return d.GetDestination().GetHost() == s.host }) &&
					!slices.ContainsFunc(tls.Match, func(m *v1alpha3.TLSMatchAttributes) bool {
						return slices.ContainsFunc(m.SniHosts, func(h string) bool { return host.Name(h).Matches(host.Name(s.host)) })
					}) {
					continue
				}
				// listener_waypoint.go, getTLSRouteMatch: for each port, the waypoint uses the whole rule when one match
				// that applies on that port has sniHosts == [<ServiceEntry host>]; otherwise every match of the rule is
				// ignored on that port. istiod picks routes for each port on its own, so track the used ports.
				var ignored []int
				usedPorts := sets.New[uint32]()
				for j, match := range tls.Match {
					if (len(match.Gateways) > 0 && !slices.Contains(match.Gateways, util.MeshGateway)) ||
						(match.Port != 0 && !s.tlsPorts.Contains(match.Port)) {
						continue
					}
					if len(match.SniHosts) == 1 && match.SniHosts[0] == s.host {
						// matchTLS gets no source labels and no source namespace (tls.go), so a match that sets either one
						// is not used. It names the ServiceEntry host, so it is not a narrower match to warn about.
						if len(match.SourceLabels) == 0 && match.SourceNamespace == "" {
							usedPorts.Merge(s.matchPorts(match))
						}
						continue
					}
					// SNI hosts with their own ServiceEntry in ambient go to that service, not through the wildcard one.
					if len(match.SniHosts) > 0 && !slices.ContainsFunc(match.SniHosts, func(h string) bool {
						return host.Name(s.host).SubsetOf(host.Name(h)) || !serviceEntries.inAmbientFor(h, s.r)
					}) {
						continue
					}
					ignored = append(ignored, j)
				}
				for _, j := range ignored {
					// Only the ports where no exact-host match makes the waypoint use the rule.
					ports := s.matchPorts(tls.Match[j]).Difference(usedPorts)
					if ports.IsEmpty() {
						continue
					}
					m := msg.NewWaypointWildcardSNIMatchIgnored(r, s.r.Metadata.FullName.String(), i, portList(ports), s.host,
						fmt.Sprint(tls.Match[j].SniHosts))
					if line, ok := util.ErrorLine(r, fmt.Sprintf(util.VSTLSMatchSNIHost, i, j)); ok {
						m.Line = line
					}
					c.Report(gvk.VirtualService, m)
				}
			}
		}
		return true
	})
}

// matchPorts returns the ServiceEntry TLS ports a match applies to: its own port, or every TLS port when it sets none.
func (s waypointServiceEntry) matchPorts(match *v1alpha3.TLSMatchAttributes) sets.Set[uint32] {
	if match.Port != 0 {
		return sets.New(match.Port)
	}
	return s.tlsPorts
}

// portList formats ports in ascending order, like [443 8443].
func portList(ports sets.Set[uint32]) string {
	return fmt.Sprint(sets.SortedList(ports))
}

// istiodFlags holds the istiod settings that change what these analyzers expect.
type istiodFlags struct {
	// wildcardTLS is true when there is an istiod Deployment and every istiod Deployment sets the flag. With revisions,
	// a proxy may be served by any of them, so one istiod without the flag makes the result unknown. Without an
	// istiod Deployment (for example, file-only analysis) the flag state is unknown too.
	wildcardTLS bool
	// scopeGatewayToNamespace is true when any istiod Deployment sets the flag or its value is unknown (valueFrom,
	// envFrom). Limiting gateways to their own namespace can only remove warnings, so this is the safe choice.
	scopeGatewayToNamespace bool
	// strictGatewayMerging is true when any istiod Deployment keeps the flag at its default (true) or its value is
	// unknown. Then istiod drops Istio Gateways from other namespaces on pods of managed Gateway API Gateways
	// (filterStrictGatewayMerging). That can only remove warnings, so it is the safe choice.
	strictGatewayMerging bool
	// scopeSurelyOn and strictSurelyOn are true when every istiod Deployment has the flag on, as a known value. They
	// decide which Gateways can compete for a server: there an unknown value must count as off.
	scopeSurelyOn, strictSurelyOn bool
	// gatewayWildcardTLS is true when every istiod Deployment runs Istio 1.33 or later, which added gateway wildcard
	// TLS support (not backported). The version comes from the image tag; without one (digest, "latest") it is unknown.
	gatewayWildcardTLS bool
	// revisions are the istio.io/rev values of the istiod Deployments and the revision tags that point to them.
	// istioctl analyze reads one revision, so proxies of other revisions are served by an istiod it did not read.
	revisions sets.Set[string]
	// istiodRevisions are only the istio.io/rev values of the istiod Deployments, without tags.
	istiodRevisions sets.Set[string]
}

func readIstiodFlags(c analysis.Context) istiodFlags {
	found, allWildcardTLS, anyScope, anyStrict, gatewaySupport := false, true, false, false, true
	allScope, allStrict := true, true
	revisions := sets.New[string]()
	c.ForEach(gvk.Deployment, func(r *resource.Instance) bool {
		if r.Metadata.Labels["app"] != "istiod" {
			return true
		}
		found = true
		revisions.Insert(revisionOf(r.Metadata.Labels))
		discovery := discoveryContainer(r.Message.(*appsv1.DeploymentSpec))
		wildcardTLS, _ := containerEnv(discovery, wildcardTLSFlag, false)
		allWildcardTLS = allWildcardTLS && wildcardTLS
		// An unknown scope value counts as set: it can only remove warnings.
		scope, known := containerEnv(discovery, scopeGatewayToNamespaceFlag, false)
		anyScope = anyScope || scope || !known
		allScope = allScope && scope && known
		strict, known := containerEnv(discovery, strictGatewayMergingFlag, true)
		anyStrict = anyStrict || strict || !known
		allStrict = allStrict && strict && known
		// Without a discovery container the version is unknown.
		gatewaySupport = gatewaySupport && discovery != nil && imageVersionAtLeast(discovery.Image, 1, 33)
		return true
	})
	// Revision tags point to a revision through the istio.io/tag and istio.io/rev labels of their injection webhook.
	tags := sets.New[string]()
	c.ForEach(gvk.MutatingWebhookConfiguration, func(r *resource.Instance) bool {
		if tag, ok := r.Metadata.Labels[label.IoIstioTag.Name]; ok && revisions.Contains(revisionOf(r.Metadata.Labels)) {
			tags.Insert(tag)
		}
		return true
	})
	istiodRevisions := revisions.Copy()
	revisions.InsertAll(tags.UnsortedList()...)
	return istiodFlags{
		istiodRevisions:         istiodRevisions,
		wildcardTLS:             found && allWildcardTLS,
		scopeGatewayToNamespace: anyScope,
		strictGatewayMerging:    anyStrict,
		scopeSurelyOn:           allScope,
		strictSurelyOn:          allStrict,
		gatewayWildcardTLS:      gatewaySupport,
		revisions:               revisions,
	}
}

// imageVersion matches the version at the start of an image tag, such as 1.33.0, 1.33.0-distroless or 1.33.0-beta.1.
var imageVersion = regexp.MustCompile(`^(\d+)\.(\d+)\.`)

// imageVersionAtLeast returns true if the image tag starts with a version of at least major.minor. An image without
// such a tag (a digest only, "latest", a custom tag) has an unknown version and returns false.
func imageVersionAtLeast(image string, major, minor int) bool {
	image, _, _ = strings.Cut(image, "@")
	i := strings.LastIndex(image, ":")
	if i < 0 || strings.Contains(image[i:], "/") {
		return false
	}
	m := imageVersion.FindStringSubmatch(image[i+1:])
	if m == nil {
		return false
	}
	gotMajor, _ := strconv.Atoi(m[1])
	gotMinor, _ := strconv.Atoi(m[2])
	return gotMajor > major || (gotMajor == major && gotMinor >= minor)
}

// revisionOf returns the istio.io/rev label, or "default" without it.
func revisionOf(labels map[string]string) string {
	if rev := labels[label.IoIstioRev.Name]; rev != "" {
		return rev
	}
	return "default"
}

// namespaceLabels returns the labels of the namespace, and false if its Namespace object is not in view.
func namespaceLabels(c analysis.Context, namespace string) (map[string]string, bool) {
	if ns := c.Find(gvk.Namespace, resource.NewFullName("", resource.LocalName(namespace))); ns != nil {
		return ns.Metadata.Labels, true
	}
	return nil, false
}

// gatewayServedByRevision mirrors tagWatcher.IsMine (pkg/revisions/tag_watcher.go), which picks the istiod revision
// that deploys a Gateway: the istio.io/rev label of the Gateway, or else of its namespace. Without a Namespace object
// (for example, in files) the namespace label is unknown, so only the Gateway labels count.
func gatewayServedByRevision(c analysis.Context, gw *resource.Instance, revisions sets.Set[string]) bool {
	labels := gw.Metadata.Labels
	if _, ok := labels[label.IoIstioRev.Name]; !ok {
		if ns := c.Find(gvk.Namespace, resource.NewFullName("", resource.LocalName(gw.Metadata.FullName.Namespace))); ns != nil {
			labels = ns.Metadata.Labels
		}
	}
	return revisions.Contains(revisionOf(labels))
}

// discoveryContainer returns the istiod container of the Deployment, or nil. istiod reads its flags only from there.
func discoveryContainer(d *appsv1.DeploymentSpec) *corev1.Container {
	for i := range d.Template.Spec.Containers {
		if d.Template.Spec.Containers[i].Name == "discovery" {
			return &d.Template.Spec.Containers[i]
		}
	}
	return nil
}

// containerEnv returns the bool value of an env var in the container (def when it is not set), and whether the value
// is known. A value from valueFrom or with a $(VAR) reference, or a var that is not set while the container has
// envFrom, is not in the Deployment. When a name is set
// more than once, the last one applies.
func containerEnv(container *corev1.Container, name string, def bool) (value, known bool) {
	if container == nil {
		return false, false
	}
	var found *corev1.EnvVar
	for i := range container.Env {
		if container.Env[i].Name == name {
			found = &container.Env[i]
		}
	}
	if found == nil {
		return def, len(container.EnvFrom) == 0
	}
	// Kubernetes expands $(VAR) references when it starts the container.
	if found.ValueFrom != nil || strings.Contains(found.Value, "$(") {
		return false, false
	}
	// istiod uses the default for a value that is not a bool (pkg/env/var.go, BoolVar.Lookup).
	v, err := strconv.ParseBool(found.Value)
	if err != nil {
		return def, true
	}
	return v, true
}

func fetchMeshConfig(c analysis.Context) *meshconfig.MeshConfig {
	var mesh *meshconfig.MeshConfig
	c.ForEach(gvk.MeshConfig, func(r *resource.Instance) bool {
		mesh = r.Message.(*meshconfig.MeshConfig)
		return r.Metadata.FullName.Name != util.MeshConfigName
	})
	return mesh
}

// serviceEntryIndex holds every ServiceEntry by exact host.
type serviceEntryIndex struct {
	byHost          map[string][]*resource.Instance
	hasWildcard     bool
	defaultExportTo []string
	// visibility holds the serviceEntryVisibility result of each ServiceEntry. Ambient always applies it; sidecars and
	// gateways only when applyToSidecars is set.
	visibility      map[*resource.Instance]model.ServiceVisibility
	applyToSidecars bool
	// visibilityUnknown holds the ServiceEntries whose visibility is not known: the policies do not compile (istiod
	// keeps its previous matcher), or policies are set and the Namespace object of the ServiceEntry is not in view.
	visibilityUnknown sets.Set[*resource.Instance]
}

func indexServiceEntries(c analysis.Context, mesh *meshconfig.MeshConfig) serviceEntryIndex {
	idx := serviceEntryIndex{
		byHost:            map[string][]*resource.Instance{},
		defaultExportTo:   mesh.GetDefaultServiceExportTo(),
		visibility:        map[*resource.Instance]model.ServiceVisibility{},
		applyToSidecars:   mesh.GetServiceEntryVisibility().GetApplyToSidecars(),
		visibilityUnknown: sets.New[*resource.Instance](),
	}
	matcher, compiled := model.CompileServiceEntryVisibility(mesh.GetServiceEntryVisibility())
	hasPolicies := len(mesh.GetServiceEntryVisibility().GetPolicies()) > 0
	c.ForEach(gvk.ServiceEntry, func(r *resource.Instance) bool {
		se := r.Message.(*v1alpha3.ServiceEntry)
		for _, h := range se.Hosts {
			idx.byHost[h] = append(idx.byHost[h], r)
			if se.Resolution == v1alpha3.ServiceEntry_DYNAMIC_DNS && host.Name(h).IsWildCarded() {
				idx.hasWildcard = true
			}
		}
		nsLabels, found := namespaceLabels(c, r.Metadata.FullName.Namespace.String())
		idx.visibility[r] = matcher.VisibilityFor(nsLabels)
		if !compiled || (hasPolicies && !found) {
			idx.visibilityUnknown.Insert(r)
		}
		return true
	})
	return idx
}

// visibleIn mirrors serviceExportTo (pilot/pkg/model/push_context.go): the ServiceEntry exportTo, or the mesh default,
// limited by serviceEntryVisibility when applyToSidecars is set.
func (idx serviceEntryIndex) visibleIn(r *resource.Instance, namespace string) bool {
	seNs := r.Metadata.FullName.Namespace.String()
	if !exportedTo(r.Message.(*v1alpha3.ServiceEntry).ExportTo, idx.defaultExportTo, seNs, namespace) {
		return false
	}
	if !idx.applyToSidecars {
		return true
	}
	switch idx.visibility[r] {
	case model.ServiceVisibilityNone:
		return false
	case model.ServiceVisibilityNamespace:
		return namespace == seNs
	}
	return true
}

// inAmbientFor returns true if ztunnel gives every client of the ServiceEntry se a ServiceEntry with exactly the host.
// Ambient ignores exportTo. It drops visibility NONE, and shows visibility NAMESPACE only to clients in the same
// namespace (ambient services.go, serviceEntriesInfo and the canonical service pick). se has the same rule, so a
// NAMESPACE ServiceEntry covers the clients of a NAMESPACE se in its own namespace.
func (idx serviceEntryIndex) inAmbientFor(h string, se *resource.Instance) bool {
	return slices.ContainsFunc(idx.byHost[h], func(r *resource.Instance) bool {
		switch idx.visibility[r] {
		case model.ServiceVisibilityNone:
			return false
		case model.ServiceVisibilityNamespace:
			return idx.visibility[se] == model.ServiceVisibilityNamespace && r.Metadata.FullName.Namespace == se.Metadata.FullName.Namespace
		}
		return true
	})
}

// wildcardDynamicDNS returns the wildcard DYNAMIC_DNS ServiceEntry that a destination host resolves to from the
// namespace. The lookup is exact, as istiod's sidecar scope lookup. istiod lists the ServiceEntries exported to the
// namespace before the public ones (servicesExportedToNamespace) and keeps the first one for a host, so only the first
// group counts. Within it istiod picks one by creation time. gatewayWildcardDestination reads only the host and the
// resolution, so the result is known when all of them are DYNAMIC_DNS; otherwise nil is returned.
func (idx serviceEntryIndex) wildcardDynamicDNS(h, namespace string) *resource.Instance {
	if !host.Name(h).IsWildCarded() {
		return nil
	}
	var exported, public []*resource.Instance
	for _, r := range idx.byHost[h] {
		// serviceEntryVisibility only narrows exportTo, so a ServiceEntry not exported to the namespace stays out.
		if !exportedTo(r.Message.(*v1alpha3.ServiceEntry).ExportTo, idx.defaultExportTo, r.Metadata.FullName.Namespace.String(), namespace) {
			continue
		}
		if idx.applyToSidecars && idx.visibilityUnknown.Contains(r) {
			return nil
		}
		if !idx.visibleIn(r, namespace) {
			continue
		}
		if idx.public(r) {
			public = append(public, r)
		} else {
			exported = append(exported, r)
		}
	}
	candidates := exported
	if len(candidates) == 0 {
		candidates = public
	}
	if len(candidates) == 0 || slices.ContainsFunc(candidates, func(r *resource.Instance) bool {
		return r.Message.(*v1alpha3.ServiceEntry).Resolution != v1alpha3.ServiceEntry_DYNAMIC_DNS
	}) {
		return nil
	}
	return candidates[0]
}

// public mirrors serviceExportTo and initServiceRegistry (pilot/pkg/model/push_context.go): a ServiceEntry is public
// when its exportTo (or the mesh default) has "*" and serviceEntryVisibility does not clamp it to its namespace.
func (idx serviceEntryIndex) public(r *resource.Instance) bool {
	exportTo := r.Message.(*v1alpha3.ServiceEntry).ExportTo
	if len(exportTo) == 0 {
		exportTo = idx.defaultExportTo
	}
	if len(exportTo) > 0 && !slices.Contains(exportTo, util.ExportToAllNamespaces) {
		return false
	}
	return !idx.applyToSidecars || idx.visibility[r] != model.ServiceVisibilityNamespace
}

// exportedTo returns true if a config in ownNamespace with exportTo (or the mesh default) is visible in namespace.
func exportedTo(exportTo, defaultExportTo []string, ownNamespace, namespace string) bool {
	if len(exportTo) == 0 {
		exportTo = defaultExportTo
	}
	if len(exportTo) == 0 {
		return true
	}
	for _, e := range exportTo {
		switch e {
		case util.ExportToAllNamespaces:
			return true
		case util.ExportToNamespaceLocal:
			if ownNamespace == namespace {
				return true
			}
		default:
			if e == namespace {
				return true
			}
		}
	}
	return false
}

// gatewayProxyIndex answers which gateway pods a Gateway applies to, counting only pods of the analyzed istiod
// revisions, and which TLS servers istiod may drop as duplicates on those pods. Pods and servers are read on first use,
// so clusters without a TLS VirtualService or TLSRoute on a Gateway do not read them.
type gatewayProxyIndex struct {
	c      analysis.Context
	istiod istiodFlags
	pods   []gatewayPod
	loaded bool
	// managedPods holds the pods of each managed Gateway API Gateway, by namespace/name.
	managedPods map[string][]int
	// matched holds, for each selector, the matching pods, split by managed and other pods.
	matched map[string]gatewayPodMatch
	// applies caches the pods of each selector and Gateway namespace.
	applies map[string]sets.Set[int]
	// servers holds the gateway servers by port and bind.
	servers       map[string][]gatewayServer
	serversLoaded bool
}

type gatewayPod struct {
	namespace string
	labels    klabels.Set
	// managed is true for a pod of a managed Gateway API Gateway, which lives in the Gateway namespace.
	managed bool
}

type gatewayPodMatch struct{ managed, other []int }

// gatewayServer is a server on gateway pods, as mergeGateways (pilot/pkg/model/gateway.go) sees it.
type gatewayServer struct {
	id string
	// plainText is true for a server that gateway.IsTLSServer does not count as TLS.
	plainText bool
	// hosts are the server hosts after sanitizeServerHostNamespace. anyHost is true when they are not known.
	hosts   []string
	anyHost bool
	pods    sets.Set[int]
}

func newGatewayProxyIndex(c analysis.Context, istiod istiodFlags) *gatewayProxyIndex {
	return &gatewayProxyIndex{
		c: c, istiod: istiod, matched: map[string]gatewayPodMatch{}, applies: map[string]sets.Set[int]{}, managedPods: map[string][]int{},
	}
}

func (x *gatewayProxyIndex) load() {
	x.loaded = true
	x.c.ForEach(gvk.Pod, func(r *resource.Instance) bool {
		// Every gateway template and injection writes the revision of the istiod that serves the pod in the istio.io/rev
		// annotation, never a tag (gateway-injection-template.yaml, kube-gateway.yaml, the istio-egress and
		// istio-ingress charts). A pod without it has no proxy.
		if rev, ok := r.Metadata.Annotations[label.IoIstioRev.Name]; !ok || !x.istiod.istiodRevisions.Contains(rev) {
			return true
		}
		// istiod applies Istio Gateways only to router proxies (SetGatewaysForProxy). Sidecar injection labels the pod
		// with security.istio.io/tlsMode (injection-template.yaml); the gateway templates do not.
		if _, sidecar := r.Metadata.Labels[label.SecurityTlsMode.Name]; sidecar {
			return true
		}
		// Of the managed Gateway API pods, only gateways are routers. Waypoints and agentgateway pods get no Istio
		// Gateway. East-west gateways get them only with ambient multi-network, which the analyzer does not read, so
		// it stays silent for them.
		managedBy, managed := r.Metadata.Labels[label.GatewayManaged.Name]
		if managed && managedBy != constants.ManagedGatewayControllerLabel {
			return true
		}
		ns := r.Metadata.FullName.Namespace.String()
		if managed {
			key := ns + "/" + r.Metadata.Labels[label.IoK8sNetworkingGatewayGatewayName.Name]
			x.managedPods[key] = append(x.managedPods[key], len(x.pods))
		}
		x.pods = append(x.pods, gatewayPod{namespace: ns, labels: r.Metadata.Labels, managed: managed})
		return true
	})
}

// podsFor returns the pods an Istio Gateway in gwNamespace applies to. With PILOT_SCOPE_GATEWAY_TO_NAMESPACE, only pods
// in its own namespace (push_context.go, mergeGateways). With PILOT_ENABLE_STRICT_GATEWAY_MERGING, on managed Gateway
// API pods only Gateways from the same namespace (filterStrictGatewayMerging). For a Gateway that may compete for a
// server, a flag counts only when it is surely on, so that it can only add competitors.
func (x *gatewayProxyIndex) podsFor(gw *v1alpha3.Gateway, gwNamespace string, competitor bool) sets.Set[int] {
	if !x.loaded {
		x.load()
	}
	// A Gateway without a selector applies to all gateway pods (push_context.go, initGateways).
	selector := klabels.SelectorFromSet(gw.Selector)
	key := selector.String()
	scope, strict := x.istiod.scopeGatewayToNamespace, x.istiod.strictGatewayMerging
	if competitor {
		scope, strict = x.istiod.scopeSurelyOn, x.istiod.strictSurelyOn
	}
	cacheKey := fmt.Sprintf("%t/%s/%s", competitor, gwNamespace, key)
	if pods, ok := x.applies[cacheKey]; ok {
		return pods
	}
	m, ok := x.matched[key]
	if !ok {
		for i, p := range x.pods {
			if !selector.Matches(p.labels) {
				continue
			}
			if p.managed {
				m.managed = append(m.managed, i)
			} else {
				m.other = append(m.other, i)
			}
		}
		x.matched[key] = m
	}
	pods := sets.New[int]()
	for _, i := range m.other {
		if !scope || x.pods[i].namespace == gwNamespace {
			pods.Insert(i)
		}
	}
	for _, i := range m.managed {
		if (!scope && !strict) || x.pods[i].namespace == gwNamespace {
			pods.Insert(i)
		}
	}
	x.applies[cacheKey] = pods
	return pods
}

// namespaces returns the namespaces of the pods an Istio Gateway applies to.
func (x *gatewayProxyIndex) namespaces(gw *v1alpha3.Gateway, gwNamespace string) []string {
	out := sets.New[string]()
	for i := range x.podsFor(gw, gwNamespace, false) {
		out.Insert(x.pods[i].namespace)
	}
	return sets.SortedList(out)
}

// kubeGatewayPods returns the pods of a managed Gateway API Gateway.
func (x *gatewayProxyIndex) kubeGatewayPods(namespace, name string) sets.Set[int] {
	if !x.loaded {
		x.load()
	}
	return sets.New(x.managedPods[namespace+"/"+name]...)
}

func serverKey(port uint32, bind string) string {
	return fmt.Sprintf("%d/%s", port, bind)
}

func (x *gatewayProxyIndex) loadServers() {
	x.serversLoaded = true
	x.servers = map[string][]gatewayServer{}
	x.c.ForEach(gvk.Gateway, func(r *resource.Instance) bool {
		gw := r.Message.(*v1alpha3.Gateway)
		ns := r.Metadata.FullName.Namespace.String()
		pods := x.podsFor(gw, ns, true)
		if len(pods) == 0 {
			return true
		}
		for i, s := range gw.Servers {
			if s.GetPort() == nil {
				continue
			}
			key := serverKey(s.Port.Number, s.Bind)
			x.servers[key] = append(x.servers[key], gatewayServer{
				id: istioServerID(r, i), plainText: !gateway.IsTLSServer(s), hosts: sanitizeServerHosts(s.Hosts, ns), pods: pods,
			})
		}
		return true
	})
	x.c.ForEach(gvk.KubernetesGateway, func(r *resource.Instance) bool {
		gw := r.Message.(*gatewayv1.GatewaySpec)
		if gw.GatewayClassName != constants.IstioLabel || !gatewaycommon.IsManaged(gw) {
			return true
		}
		ns := r.Metadata.FullName.Namespace.String()
		pods := x.kubeGatewayPods(ns, string(r.Metadata.FullName.Name))
		if len(pods) == 0 {
			return true
		}
		for _, l := range gw.Listeners {
			hosts, known := listenerServerHosts(l, ns)
			key := serverKey(uint32(l.Port), "")
			x.servers[key] = append(x.servers[key], gatewayServer{
				id: kubeListenerID(r, l.Name), plainText: l.TLS == nil, hosts: hosts, anyHost: !known, pods: pods,
			})
		}
		return true
	})
}

// duplicated returns true if mergeGateways can drop this TLS server: another server on some of the same pods, port
// and bind is plain text (the protocols do not merge), or is TLS with a host in common ("duplicate host names").
// mergeGateways keeps the server of the Gateway that comes first, by creation time, so the analyzer does not know which
// server istiod uses.
func (x *gatewayProxyIndex) duplicated(id string, port uint32, bind string, hosts []string, anyHost bool, pods sets.Set[int]) bool {
	if !x.serversLoaded {
		x.loadServers()
	}
	for _, o := range x.servers[serverKey(port, bind)] {
		if o.id == id || o.pods.Intersection(pods).IsEmpty() {
			continue
		}
		if o.plainText || anyHost || o.anyHost || slices.ContainsFunc(o.hosts, func(h string) bool { return slices.Contains(hosts, h) }) {
			return true
		}
	}
	return false
}

func istioServerID(r *resource.Instance, i int) string {
	return fmt.Sprintf("Gateway %s/%d", r.Metadata.FullName, i)
}

func kubeListenerID(r *resource.Instance, listener gatewayv1.SectionName) string {
	return fmt.Sprintf("KubernetesGateway %s/%s", r.Metadata.FullName, listener)
}

// sanitizeServerHosts mirrors sanitizeServerHostNamespace (pilot/pkg/model/gateway.go).
func sanitizeServerHosts(hosts []string, namespace string) []string {
	out := make([]string, 0, len(hosts))
	for _, h := range hosts {
		ns, name, found := strings.Cut(h, "/")
		switch {
		case !found:
			out = append(out, h)
		case ns == ".":
			out = append(out, namespace+"/"+name)
		case ns == "*" && name == "*":
			return []string{"*"}
		case ns == "*":
			out = append(out, name)
		default:
			out = append(out, h)
		}
	}
	return out
}

// listenerServerHosts mirrors buildHostnameMatch (pilot/pkg/config/kube/gateway/conversion.go) and
// sanitizeServerHostNamespace: the server hosts of a Gateway API listener. A namespace selector needs the namespace
// labels, so its hosts are not known.
func listenerServerHosts(l gatewayv1.Listener, namespace string) ([]string, bool) {
	hostname := "*"
	if l.Hostname != nil {
		hostname = string(*l.Hostname)
	}
	from := gatewayv1.NamespacesFromSame
	if l.AllowedRoutes != nil && l.AllowedRoutes.Namespaces != nil && l.AllowedRoutes.Namespaces.From != nil {
		from = *l.AllowedRoutes.Namespaces.From
	}
	switch from {
	case gatewayv1.NamespacesFromSame:
		return []string{namespace + "/" + hostname}, true
	case gatewayv1.NamespacesFromAll:
		return sanitizeServerHosts([]string{"*/" + hostname}, namespace), true
	}
	return nil, false
}

// resolveGatewayName mirrors resolveGatewayName in pilot/pkg/model/config.go: it returns "namespace/name".
func resolveGatewayName(gwName, namespace string) string {
	if before, after, found := strings.Cut(gwName, "/"); found {
		if before == "." {
			return namespace + "/" + after
		}
		return gwName
	}
	name, rest, found := strings.Cut(gwName, ".")
	if !found {
		return namespace + "/" + gwName
	}
	// Legacy FQDN format: name.ns.svc.cluster.local -> ns/name
	ns, _, _ := strings.Cut(rest, ".")
	return ns + "/" + name
}

// serverBindsVirtualService mirrors pickMatchingGatewayHosts in pilot/pkg/networking/core/gateway.go, with the
// server hosts normalized as in sanitizeServerHostNamespace (pilot/pkg/model/gateway.go).
func serverBindsVirtualService(server *v1alpha3.Server, gatewayNamespace string, vs *v1alpha3.VirtualService, vsNamespace string) bool {
	for _, h := range server.Hosts {
		serverHost := h
		if ns, name, found := strings.Cut(h, "/"); found {
			if ns == "." {
				ns = gatewayNamespace
			}
			if ns != "*" && ns != vsNamespace {
				continue
			}
			serverHost = name
		}
		if slices.ContainsFunc(vs.Hosts, func(vsHost string) bool { return host.Name(serverHost).Matches(host.Name(vsHost)) }) {
			return true
		}
	}
	return false
}

// l4Match mirrors l4SingleMatch in pilot/pkg/networking/core/gateway.go: an empty port or gateway list matches.
func l4Match(port uint32, gateways []string, server *v1alpha3.Server, gateway, vsNamespace string) bool {
	if port != 0 && port != server.GetPort().GetNumber() {
		return false
	}
	// "mesh" is the mesh gateway, never a Gateway of that name (ResolveVirtualServiceShortnames keeps it as is).
	return len(gateways) == 0 || slices.ContainsFunc(gateways, func(g string) bool {
		return g != util.MeshGateway && resolveGatewayName(g, vsNamespace) == gateway
	})
}

// sniHostsUnder mirrors sniHostsUnder in pilot/pkg/networking/core/gateway_wildcard_tls.go: true if there are SNI
// hosts and all of them are under the wildcard host.
func sniHostsUnder(sniHosts []string, wildcardHost string) bool {
	return len(sniHosts) > 0 && !slices.ContainsFunc(sniHosts, func(h string) bool { return !host.Name(h).SubsetOf(host.Name(wildcardHost)) })
}

// waypointServiceEntry is a waypoint-bound wildcard DYNAMIC_DNS ServiceEntry host with its TLS ports.
type waypointServiceEntry struct {
	r                 *resource.Instance
	host              string
	tlsPorts          sets.Set[uint32]
	waypointNamespace string
}

// waypointBoundServiceEntries returns the wildcard DYNAMIC_DNS ServiceEntry hosts with TLS ports that are bound to
// a waypoint for service traffic, by the namespaces whose VirtualServices the waypoint uses for them.
func waypointBoundServiceEntries(
	c analysis.Context, idx serviceEntryIndex, mesh *meshconfig.MeshConfig, revisions sets.Set[string],
) map[string][]waypointServiceEntry {
	out := map[string][]waypointServiceEntry{}
	c.ForEach(gvk.ServiceEntry, func(r *resource.Instance) bool {
		se := r.Message.(*v1alpha3.ServiceEntry)
		// istiod skips DYNAMIC_DNS ServiceEntries that are not MESH_EXTERNAL (waypoint.go, findWaypointResources).
		if se.Resolution != v1alpha3.ServiceEntry_DYNAMIC_DNS || se.Location == v1alpha3.ServiceEntry_MESH_INTERNAL {
			return true
		}
		// istiod does not configure a ServiceEntry with visibility NONE (ambient services.go, serviceEntriesInfo).
		if idx.visibility[r] == model.ServiceVisibilityNone {
			return true
		}
		tlsPorts := sets.New[uint32]()
		for _, p := range se.Ports {
			if protocol.Parse(p.Protocol).IsTLS() {
				tlsPorts.Insert(p.Number)
			}
		}
		if tlsPorts.IsEmpty() {
			return true
		}
		waypointNs, ok := serviceWaypointNamespace(c, r, mesh, revisions)
		if !ok {
			return true
		}
		ns := r.Metadata.FullName.Namespace.String()
		for _, h := range se.Hosts {
			// Skip hosts shared with another ServiceEntry: istiod picks one by age.
			if host.Name(h).IsWildCarded() && len(idx.byHost[h]) == 1 {
				s := waypointServiceEntry{r: r, host: h, tlsPorts: tlsPorts, waypointNamespace: waypointNs}
				out[ns] = append(out[ns], s)
				if waypointNs != ns {
					out[waypointNs] = append(out[waypointNs], s)
				}
			}
		}
		return true
	})
	return out
}

// serviceWaypointNamespace mirrors fetchWaypointForService (pilot/pkg/serviceregistry/ambient/waypoints.go): the
// istio.io/use-waypoint label of the ServiceEntry, or else of its namespace, names an existing istio-waypoint Gateway
// for service traffic that accepts the ServiceEntry namespace, served by an analyzed istiod revision. It returns the
// waypoint namespace.
func serviceWaypointNamespace(c analysis.Context, r *resource.Instance, mesh *meshconfig.MeshConfig, revisions sets.Set[string]) (string, bool) {
	seNs := r.Metadata.FullName.Namespace
	nsResource := c.Find(gvk.Namespace, resource.NewFullName("", resource.LocalName(seNs)))
	labels := r.Metadata.Labels
	if _, ok := labels[label.IoIstioUseWaypoint.Name]; !ok {
		if nsResource == nil {
			return "", false
		}
		labels = nsResource.Metadata.Labels
	}
	name, ok := labels[label.IoIstioUseWaypoint.Name]
	if !ok || name == "" || name == "none" {
		return "", false
	}
	waypointNs := seNs.String()
	if override, ok := labels[label.IoIstioUseWaypointNamespace.Name]; ok {
		waypointNs = override
	}
	gw := c.Find(gvk.KubernetesGateway, resource.NewFullName(resource.Namespace(waypointNs), resource.LocalName(name)))
	if gw == nil {
		return "", false
	}
	// istiod uses a waypoint only after it has addresses (waypoints.go, gatewayToWaypointTransform).
	if status, ok := gw.Status.(*gatewayv1.GatewayStatus); !ok || status == nil || len(status.Addresses) == 0 {
		return "", false
	}
	spec := gw.Message.(*gatewayv1.GatewaySpec)
	if string(spec.GatewayClassName) != constants.WaypointGatewayClassName || !gatewayServedByRevision(c, gw, revisions) {
		return "", false
	}
	trafficType := constants.ServiceTraffic
	if class := c.Find(gvk.GatewayClass, resource.NewFullName("", constants.WaypointGatewayClassName)); class != nil {
		if tt, ok := class.Metadata.Labels[label.IoIstioWaypointFor.Name]; ok {
			trafficType = tt
		}
	}
	if tt, ok := gw.Metadata.Labels[label.IoIstioWaypointFor.Name]; ok {
		trafficType = tt
	}
	if trafficType != constants.ServiceTraffic && trafficType != constants.AllTraffic {
		return "", false
	}
	// Cross-namespace: ServiceEntry visibility settings can refuse it (crossNamespaceWaypointForbidden), so stay
	// silent when they are configured.
	if waypointNs != seNs.String() && mesh.GetServiceEntryVisibility() != nil {
		return "", false
	}
	// The waypoint listener must accept the ServiceEntry namespace, also in its own namespace
	// (AllowsAttachmentFromNamespace).
	var classAnnotations, nsLabels map[string]string
	if class := c.Find(gvk.GatewayClass, resource.NewFullName("", resource.LocalName(spec.GatewayClassName))); class != nil {
		classAnnotations = class.Metadata.Annotations
	}
	if nsResource != nil {
		nsLabels = nsResource.Metadata.Labels
	}
	if !waypointAllowsNamespace(spec, gw.Metadata.Annotations, classAnnotations, waypointNs, seNs.String(), nsLabels) {
		return "", false
	}
	return waypointNs, true
}

// waypointAllowsNamespace mirrors makeAllowedRoutes and AllowsAttachmentFromNamespace
// (pilot/pkg/serviceregistry/ambient/waypoints.go): the listener named by the inbound binding annotation decides, else
// the HBONE listener on port 15008, else only the waypoint namespace is allowed.
func waypointAllowsNamespace(
	spec *gatewayv1.GatewaySpec, annotations, classAnnotations map[string]string, waypointNs, namespace string, nsLabels map[string]string,
) bool {
	listener, found := boundListener(spec, annotations, classAnnotations)
	if !found {
		for _, l := range spec.Listeners {
			if l.Protocol == "HBONE" && l.Port == 15008 {
				listener, found = l, true
				break
			}
		}
	}
	from := gatewayv1.NamespacesFromSame
	if found && listener.AllowedRoutes != nil && listener.AllowedRoutes.Namespaces != nil && listener.AllowedRoutes.Namespaces.From != nil {
		from = *listener.AllowedRoutes.Namespaces.From
	}
	switch from {
	case gatewayv1.NamespacesFromAll:
		return true
	case gatewayv1.NamespacesFromSelector:
		selector, err := metav1.LabelSelectorAsSelector(listener.AllowedRoutes.Namespaces.Selector)
		return err == nil && nsLabels != nil && selector.Matches(klabels.Set(nsLabels))
	}
	return waypointNs == namespace
}

// boundListener mirrors makeInboundBinding and findBoundListener (pilot/pkg/serviceregistry/ambient/waypoints.go):
// the annotation on the Gateway, else on its GatewayClass, is "<protocol>" or "<protocol>/<port>".
func boundListener(spec *gatewayv1.GatewaySpec, annotations, classAnnotations map[string]string) (gatewayv1.Listener, bool) {
	binding, ok := annotations[annotation.AmbientWaypointInboundBinding.Name]
	if !ok {
		if binding, ok = classAnnotations[annotation.AmbientWaypointInboundBinding.Name]; !ok {
			return gatewayv1.Listener{}, false
		}
	}
	parts := strings.Split(binding, "/")
	if len(parts) > 2 || (parts[0] != "NONE" && parts[0] != "PROXY") {
		return gatewayv1.Listener{}, false
	}
	port := uint64(0)
	if len(parts) == 2 {
		// istiod logs an invalid port and keeps the binding with port 0.
		port, _ = strconv.ParseUint(parts[1], 10, 32)
	}
	for _, l := range spec.Listeners {
		if (port != 0 && uint64(l.Port) == port) ||
			(port == 0 && parts[0] == "PROXY" && l.Protocol == constants.WaypointSandwichListenerProxyProtocol) {
			return l, true
		}
	}
	return gatewayv1.Listener{}, false
}

// listenerRejected reports whether the Gateway status says istiod rejected the listener: a listener in conflict with
// an earlier one (ComputeGatewayListenerConflicts) or not accepted gets no server, so no route uses it.
func listenerRejected(gw *resource.Instance, name gatewayv1.SectionName) bool {
	status, ok := gw.Status.(*gatewayv1.GatewayStatus)
	if !ok || status == nil {
		return false
	}
	for _, l := range status.Listeners {
		if l.Name != name {
			continue
		}
		return slices.ContainsFunc(l.Conditions, func(c metav1.Condition) bool {
			return (c.Type == string(gatewayv1.ListenerConditionConflicted) && c.Status == metav1.ConditionTrue) ||
				(c.Type == string(gatewayv1.ListenerConditionAccepted) && c.Status == metav1.ConditionFalse)
		})
	}
	return false
}

// acceptedParents returns the parents that istiod accepted the route for, from the route status entries of istiod's
// controller (createRouteStatus). A route without status (for example, in files) has no known binding.
func acceptedParents(r *resource.Instance) []gatewayv1.ParentReference {
	status, ok := r.Status.(*gatewayv1.TLSRouteStatus)
	if !ok || status == nil {
		return nil
	}
	var out []gatewayv1.ParentReference
	for _, p := range status.Parents {
		if p.ControllerName != gatewayv1.GatewayController(features.ManagedGatewayController) {
			continue
		}
		if slices.ContainsFunc(p.Conditions, func(c metav1.Condition) bool {
			return c.Type == string(gatewayv1.RouteConditionAccepted) && c.Status == metav1.ConditionTrue
		}) {
			out = append(out, p.ParentRef)
		}
	}
	return out
}

func refIs(group *gatewayv1.Group, kind *gatewayv1.Kind, wantGroup, wantKind string) bool {
	g, k := gatewayv1.GroupName, "Gateway"
	if group != nil {
		g = string(*group)
	}
	if kind != nil {
		k = string(*kind)
	}
	return g == wantGroup && k == wantKind
}

// tlsRouteDropped mirrors the errors of buildDestination (pilot/pkg/config/kube/gateway/conversion.go) that make
// istiod drop every rule of the route while the route stays Accepted, for a backend with weight > 0: a Service backend
// named by a hostname, a Hostname backend with a namespace, or a Service, ServiceImport or Hostname backend without a
// port. Without a ReferenceGrant some of these give an empty destination instead, so the result is unknown and the
// route is skipped too.
func tlsRouteDropped(route *gatewayv1.TLSRouteSpec) bool {
	for _, rule := range route.Rules {
		for _, b := range rule.BackendRefs {
			if b.Weight != nil && *b.Weight == 0 {
				continue
			}
			group, kind := ptr.OrEmpty((*string)(b.Group)), ptr.OrDefault((*string)(b.Kind), gvk.Service.Kind)
			service := group == gvk.Service.Group && kind == gvk.Service.Kind
			hostname := group == gvk.ServiceEntry.Group && kind == "Hostname"
			serviceImport := group == features.MCSAPIGroup && kind == "ServiceImport"
			switch {
			case service && strings.Contains(string(b.Name), "."):
				return true
			case hostname && b.Namespace != nil:
				return true
			case (service || hostname || serviceImport) && b.Port == nil:
				return true
			}
		}
	}
	return false
}

// tlsRouteBackendHost mirrors convertTLSRoute (pilot/pkg/config/kube/gateway/conversion.go) for the one case that
// can name a wildcard host: a single backend with weight > 0 of kind networking.istio.io/Hostname.
func tlsRouteBackendHost(rule gatewayv1.TLSRouteRule) (string, bool) {
	var backends []gatewayv1.BackendRef
	for _, b := range rule.BackendRefs {
		if b.Weight == nil || *b.Weight != 0 {
			backends = append(backends, b)
		}
	}
	if len(backends) != 1 || !refIs(backends[0].Group, backends[0].Kind, gvk.ServiceEntry.Group, "Hostname") {
		return "", false
	}
	return string(backends[0].Name), true
}

// listenerAcceptsRoute mirrors the parts of Gateway API route attachment that select a listener for an accepted
// parent: sectionName and port of the parentRef, a TLS Passthrough listener, and the listener allowedRoutes.
func listenerAcceptsRoute(
	c analysis.Context, l gatewayv1.Listener, gwLabels map[string]string, ref gatewayv1.ParentReference, gwNs, routeNs string,
) bool {
	if ref.SectionName != nil && *ref.SectionName != l.Name {
		return false
	}
	if ref.Port != nil && *ref.Port != l.Port {
		return false
	}
	// An AUTO_PASSTHROUGH listener does not use TLS routes (gateway.go, buildGatewayNetworkFiltersFromTLSRoutes).
	if l.Protocol != gatewayv1.TLSProtocolType || l.TLS == nil || l.TLS.Mode == nil || *l.TLS.Mode != gatewayv1.TLSModePassthrough ||
		kube.IsAutoPassthrough(gwLabels, l) {
		return false
	}
	if l.AllowedRoutes != nil && len(l.AllowedRoutes.Kinds) > 0 && !slices.ContainsFunc(l.AllowedRoutes.Kinds, func(k gatewayv1.RouteGroupKind) bool {
		return refIs(k.Group, &k.Kind, gatewayv1.GroupName, "TLSRoute")
	}) {
		return false
	}
	from := gatewayv1.NamespacesFromSame
	if l.AllowedRoutes != nil && l.AllowedRoutes.Namespaces != nil && l.AllowedRoutes.Namespaces.From != nil {
		from = *l.AllowedRoutes.Namespaces.From
	}
	switch from {
	case gatewayv1.NamespacesFromAll:
		return true
	case gatewayv1.NamespacesFromSame:
		return gwNs == routeNs
	case gatewayv1.NamespacesFromSelector:
		ns := c.Find(gvk.Namespace, resource.NewFullName("", resource.LocalName(routeNs)))
		selector, err := metav1.LabelSelectorAsSelector(l.AllowedRoutes.Namespaces.Selector)
		return ns != nil && err == nil && selector.Matches(klabels.Set(ns.Metadata.Labels))
	}
	return false
}

// analyzeGatewayTLSRoutes checks Gateway API TLSRoutes on istio-class Gateways. istiod converts each rule to a
// VirtualService rule with sniHosts = route hostnames, narrowed by the listener hostname
// (constrainTLSRoutesToListenerHost), so the same skip as for VirtualServices applies.
func analyzeGatewayTLSRoutes(
	c analysis.Context, serviceEntries serviceEntryIndex, mesh *meshconfig.MeshConfig, revisions sets.Set[string], proxies *gatewayProxyIndex,
) {
	c.ForEach(gvk.TLSRoute, func(r *resource.Instance) bool {
		route := r.Message.(*gatewayv1.TLSRouteSpec)
		// Only rules with one backend to a wildcard ServiceEntry host get the wildcard check.
		if tlsRouteDropped(route) || !slices.ContainsFunc(route.Rules, func(rule gatewayv1.TLSRouteRule) bool {
			h, ok := tlsRouteBackendHost(rule)
			return ok && host.Name(h).IsWildCarded() && len(serviceEntries.byHost[h]) > 0
		}) {
			return true
		}
		routeNs := r.Metadata.FullName.Namespace.String()
		reported := sets.New[string]()
		for _, ref := range acceptedParents(r) {
			if !refIs(ref.Group, ref.Kind, gatewayv1.GroupName, "Gateway") {
				continue
			}
			gwNs := routeNs
			if ref.Namespace != nil {
				gwNs = string(*ref.Namespace)
			}
			// istiod creates the route's VirtualService in the route namespace with the mesh default exportTo
			// (route_collections.go); the gateway pods in the Gateway namespace must see it.
			if !exportedTo(nil, mesh.GetDefaultVirtualServiceExportTo(), routeNs, gwNs) {
				continue
			}
			gwResource := c.Find(gvk.KubernetesGateway, resource.NewFullName(resource.Namespace(gwNs), resource.LocalName(ref.Name)))
			if gwResource == nil {
				continue
			}
			gw := gwResource.Message.(*gatewayv1.GatewaySpec)
			// A manual Gateway (spec.addresses names an existing Service) has no pods of its own. Which proxy gets the route
			// depends on that Service, which the analyzer does not follow.
			if gw.GatewayClassName != constants.IstioLabel || !gatewaycommon.IsManaged(gw) || !gatewayServedByRevision(c, gwResource, revisions) {
				continue
			}
			gwFullName := gwNs + "/" + string(ref.Name)
			// Without pods of an analyzed revision, no proxy of this istiod gets the route.
			pods := proxies.kubeGatewayPods(gwNs, string(ref.Name))
			if len(pods) == 0 {
				continue
			}
			for _, l := range gw.Listeners {
				if listenerRejected(gwResource, l.Name) || !listenerAcceptsRoute(c, l, gwResource.Metadata.Labels, ref, gwNs, routeNs) {
					continue
				}
				if hosts, known := listenerServerHosts(l, gwNs); proxies.duplicated(kubeListenerID(gwResource, l.Name),
					uint32(l.Port), "", hosts, !known, pods) {
					continue
				}
				sniHosts := tlsRouteSNIHosts(route)
				if l.Hostname != nil {
					names := host.NewNames(sniHosts).Intersection(host.NewNames([]string{string(*l.Hostname)}))
					sniHosts = slices.Map(names, func(n host.Name) string { return string(n) })
				}
				if len(sniHosts) == 0 {
					// istiod drops the rule for this listener.
					continue
				}
				for i, rule := range route.Rules {
					seHost, ok := tlsRouteBackendHost(rule)
					// The gateway pods run in the Gateway namespace.
					if !ok || serviceEntries.wildcardDynamicDNS(seHost, gwNs) == nil ||
						sniHostsUnder(sniHosts, seHost) || reported.InsertContains(fmt.Sprintf("%s/%d", gwFullName, i)) {
						continue
					}
					// A TLSRoute rule has one match (buildTLSMatch).
					c.Report(gvk.TLSRoute, msg.NewGatewayWildcardSNIHostsNotUnderHost(r, gwFullName, i, fmt.Sprint(sniHosts), seHost))
				}
			}
		}
		return true
	})
}

// analyzeWaypointTLSRoutes checks Gateway API TLSRoutes attached to waypoint-bound wildcard DYNAMIC_DNS
// ServiceEntries. istiod narrows the hostnames to those matching the ServiceEntry host (compatibleRoutesForHost);
// the waypoint then uses the rule only when they are exactly the ServiceEntry host.
func analyzeWaypointTLSRoutes(
	c analysis.Context, bound map[string][]waypointServiceEntry, serviceEntries serviceEntryIndex, mesh *meshconfig.MeshConfig,
) {
	c.ForEach(gvk.TLSRoute, func(r *resource.Instance) bool {
		route := r.Message.(*gatewayv1.TLSRouteSpec)
		if tlsRouteDropped(route) {
			return true
		}
		routeNs := r.Metadata.FullName.Namespace.String()
		for _, ref := range acceptedParents(r) {
			if !refIs(ref.Group, ref.Kind, gvk.ServiceEntry.Group, gvk.ServiceEntry.Kind) {
				continue
			}
			seNs := routeNs
			if ref.Namespace != nil {
				seNs = string(*ref.Namespace)
			}
			for _, s := range bound[routeNs] {
				// istiod creates the route's VirtualService in the route namespace with the mesh default exportTo
				// (route_collections.go); the waypoint must see it, as for VirtualServices.
				if s.r.Metadata.FullName.Namespace.String() != seNs || string(s.r.Metadata.FullName.Name) != string(ref.Name) ||
					!exportedTo(nil, mesh.GetDefaultVirtualServiceExportTo(), routeNs, s.waypointNamespace) {
					continue
				}
				ports := s.tlsPorts
				if ref.Port != nil {
					if !s.tlsPorts.Contains(uint32(*ref.Port)) {
						continue
					}
					ports = sets.New(uint32(*ref.Port))
				}
				sniHosts := tlsRouteSNIHosts(route)
				if slices.Equal(sniHosts, []string{"*"}) {
					// istiod replaces "*" with all the ServiceEntry hosts (augmentTLSPortMatch). Overlapping hosts then
					// survive the filter below for each other, and the waypoint ignores the rule.
					sniHosts = slices.Clone(s.r.Message.(*v1alpha3.ServiceEntry).Hosts)
				}
				// The message names the rule's hosts before the filter, which can leave none.
				routeHosts := slices.Clone(sniHosts)
				if len(sniHosts) > 1 {
					sniHosts = slices.FilterInPlace(sniHosts, func(h string) bool { return host.Name(s.host).Matches(host.Name(h)) })
				}
				if len(sniHosts) == 1 && sniHosts[0] == s.host {
					continue
				}
				// SNI hosts with their own ServiceEntry in ambient go to that service, as for VirtualServices.
				if len(sniHosts) > 0 && !slices.ContainsFunc(sniHosts, func(h string) bool {
					return host.Name(s.host).SubsetOf(host.Name(h)) || !serviceEntries.inAmbientFor(h, s.r)
				}) {
					continue
				}
				for i, rule := range route.Rules {
					// A rule whose backends all have weight 0 has no match (convertTLSRoute), and the waypoint always uses it.
					if !slices.ContainsFunc(rule.BackendRefs, func(b gatewayv1.BackendRef) bool { return b.Weight == nil || *b.Weight != 0 }) {
						continue
					}
					c.Report(gvk.TLSRoute, msg.NewWaypointWildcardSNIMatchIgnored(r, s.r.Metadata.FullName.String(), i, portList(ports), s.host,
						fmt.Sprint(routeHosts)))
				}
			}
		}
		return true
	})
}

// tlsRouteSNIHosts mirrors buildTLSMatch (pilot/pkg/config/kube/gateway/conversion.go): the route hostnames, or "*"
// without hostnames.
func tlsRouteSNIHosts(route *gatewayv1.TLSRouteSpec) []string {
	if len(route.Hostnames) == 0 {
		return []string{"*"}
	}
	out := make([]string, 0, len(route.Hostnames))
	for _, h := range route.Hostnames {
		out = append(out, string(h))
	}
	return out
}
