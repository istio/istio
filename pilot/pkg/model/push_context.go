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
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/atomic"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"k8s.io/apimachinery/pkg/types"

	extensions "istio.io/api/extensions/v1alpha1"
	meshconfig "istio.io/api/mesh/v1alpha1"
	networking "istio.io/api/networking/v1alpha3"
	"istio.io/api/security/v1beta1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/serviceregistry/provider"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/labels"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/config/security"
	"istio.io/istio/pkg/config/visibility"
	"istio.io/istio/pkg/jwt"
	"istio.io/istio/pkg/maps"
	"istio.io/istio/pkg/monitoring"
	"istio.io/istio/pkg/network"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/spiffe"
	"istio.io/istio/pkg/util/hash"
	"istio.io/istio/pkg/util/sets"
	"istio.io/istio/pkg/workloadapi"
	"istio.io/istio/pkg/xds"
)

// Metrics is an interface for capturing metrics on a per-node basis.
type Metrics interface {
	// AddMetric will add an case to the metric for the given node.
	AddMetric(metric monitoring.Metric, key string, proxyID, msg string)
}

var _ Metrics = &PushContext{}

// serviceIndex is an index of all services by various fields for easy access during push.
type serviceIndex struct {
	count int
	// public are services reachable within the mesh with exportTo "*"
	public []*Service
	// exportedToNamespace are services that were made visible to this namespace
	// by an exportTo explicitly specifying this namespace or because they are private to the namespace.
	exportedToNamespace map[string][]*Service

	// HostnameAndNamespace has all services, indexed by hostname then namespace.
	HostnameAndNamespace map[host.Name]map[string]*Service `json:"-"`

	// instancesByPort contains a map of service key and instances by port. It is stored here
	// to avoid recomputations during push. This caches instanceByPort calls with empty labels.
	// Call InstancesByPort directly when instances need to be filtered by actual labels.
	instancesByPort map[string]map[int][]*IstioEndpoint
}

func newServiceIndex() serviceIndex {
	return serviceIndex{
		count:                0,
		public:               []*Service{},
		exportedToNamespace:  map[string][]*Service{},
		HostnameAndNamespace: map[host.Name]map[string]*Service{},
		instancesByPort:      map[string]map[int][]*IstioEndpoint{},
	}
}

// exportToDefaults contains the default exportTo values.
type exportToDefaults struct {
	service         sets.Set[visibility.Instance]
	virtualService  sets.Set[visibility.Instance]
	destinationRule sets.Set[visibility.Instance]
}

// virtualServiceIndex is the index of virtual services by various fields.
type virtualServiceIndex struct {
	exportedToNamespaceByGateway map[types.NamespacedName][]*config.Config
	// this contains all the virtual services with exportTo "." and current namespace. The keys are namespace,gateway.
	privateByNamespaceAndGateway map[types.NamespacedName][]*config.Config
	// This contains all virtual services whose exportTo is "*", keyed by gateway
	publicByGateway map[string][]*config.Config

	// This contains destination hosts of virtual services, keyed by gateway's namespace/name,
	// only used when PILOT_FILTER_GATEWAY_CLUSTER_CONFIG is enabled
	destinationsByGateway map[string]sets.String

	// Map of VS hostname -> referenced hostnames
	referencedDestinations map[string]sets.String
	// Wildcard keys of referencedDestinations, which match more than their own name.
	referencedWildcards []string

	// hosts holds the hosts of every virtual service.
	hosts map[types.NamespacedName][]host.Name
}

func newVirtualServiceIndex() virtualServiceIndex {
	out := virtualServiceIndex{
		publicByGateway:              map[string][]*config.Config{},
		privateByNamespaceAndGateway: map[types.NamespacedName][]*config.Config{},
		exportedToNamespaceByGateway: map[types.NamespacedName][]*config.Config{},
		referencedDestinations:       map[string]sets.String{},
	}
	if features.FilterGatewayClusterConfig {
		out.destinationsByGateway = make(map[string]sets.String)
	}
	return out
}

// destinationRuleIndex is the index of destination rules by various fields.
type destinationRuleIndex struct {
	//  namespaceLocal contains all public/private dest rules pertaining to a service defined in a given namespace.
	namespaceLocal map[string]*consolidatedDestRules
	//  exportedByNamespace contains all dest rules pertaining to a service exported by a namespace.
	exportedByNamespace map[string]*consolidatedDestRules
	rootNamespaceLocal  *consolidatedDestRules
	// passthroughHosts are the hosts of dest rules whose traffic policy, or a subset's, uses a PASSTHROUGH load balancer.
	passthroughHosts []host.Name
	// hosts holds the resolved host of every dest rule.
	hosts map[types.NamespacedName]host.Name
}

func newDestinationRuleIndex() destinationRuleIndex {
	return destinationRuleIndex{
		namespaceLocal:      map[string]*consolidatedDestRules{},
		exportedByNamespace: map[string]*consolidatedDestRules{},
	}
}

// sidecarIndex is the index of sidecar rules
type sidecarIndex struct {
	// user configured sidecars for each namespace if available.
	sidecarsByNamespace map[string][]*SidecarScope
	// the Sidecar for the root namespace (if present). This applies to any namespace without its own Sidecar.
	meshRootSidecarConfig *config.Config
	// meshRootSidecarsByNamespace contains the default sidecar for namespaces that do not have a sidecar.
	// These are converted from root namespace sidecar if it exists.
	// These are lazy-loaded. Access protected by derivedSidecarMutex.
	meshRootSidecarsByNamespace map[string]*SidecarScope
	// defaultSidecarsByNamespace contains the default sidecar for namespaces that do not have a sidecar,
	// These are *always* computed from DefaultSidecarScopeForNamespace i.e. a sidecar that has listeners
	// for all services in the mesh. This will be used if there is no sidecar specified in root namespace.
	// These are lazy-loaded. Access protected by derivedSidecarMutex.
	defaultSidecarsByNamespace map[string]*SidecarScope
	// Scopes of routers and waypoints. A key without gateways holds the namespace scope of the proxy
	// type, computed from DefaultSidecarScopeForGateway or DefaultSidecarScopeForWaypoint. Routers and
	// ambient east-west gateways with merged gateways get a gateway-specific scope layered on it.
	// These are lazy-loaded. Access protected by derivedSidecarMutex.
	sidecarsForGatewaysByGatewayScope map[GatewayScopeKey]*SidecarScope

	// mutex to protect derived sidecars i.e. not specified by user.
	derivedSidecarMutex *sync.RWMutex
}

func newSidecarIndex() sidecarIndex {
	return sidecarIndex{
		sidecarsByNamespace:               map[string][]*SidecarScope{},
		meshRootSidecarsByNamespace:       map[string]*SidecarScope{},
		defaultSidecarsByNamespace:        map[string]*SidecarScope{},
		sidecarsForGatewaysByGatewayScope: map[GatewayScopeKey]*SidecarScope{},
		derivedSidecarMutex:               &sync.RWMutex{},
	}
}

// gatewayIndex is the index of gateways by various fields.
type gatewayIndex struct {
	// namespace contains gateways by namespace.
	namespace map[string][]config.Config
	// all contains all gateways.
	all []config.Config
}

func newGatewayIndex() gatewayIndex {
	return gatewayIndex{
		namespace: map[string][]config.Config{},
		all:       []config.Config{},
	}
}

type serviceAccountKey struct {
	hostname  host.Name
	namespace string
}

// PushContext tracks the status of a push - metrics and errors.
// Metrics are reset after a push - at the beginning all
// values are zero, and when push completes the status is reset.
// The struct is exposed in a debug endpoint - fields public to allow
// easy serialization as json.
type PushContext struct {
	proxyStatusMutex sync.RWMutex
	// ProxyStatus is keyed by the error code, and holds a map keyed
	// by the ID.
	ProxyStatus map[string]map[string]ProxyPushStatus

	// Synthesized from env.Mesh
	exportToDefaults exportToDefaults

	// ServiceIndex is the index of services by various fields.
	ServiceIndex serviceIndex

	// serviceAccounts contains a map of hostname and port to service accounts.
	serviceAccounts map[serviceAccountKey][]string

	// virtualServiceIndex is the index of virtual services by various fields.
	virtualServiceIndex virtualServiceIndex

	waypointIdx waypointIndex

	// destinationRuleIndex is the index of destination rules by various fields.
	destinationRuleIndex destinationRuleIndex

	// gatewayIndex is the index of gateways.
	gatewayIndex gatewayIndex

	// clusterLocalHosts extracted from the MeshConfig
	clusterLocalHosts ClusterLocalHosts

	// sidecarIndex stores sidecar resources
	sidecarIndex sidecarIndex

	// dynamicDNSTargetPortConfigs caches the per route config of a targetPort (int to *anypb.Any).
	dynamicDNSTargetPortConfigs sync.Map

	// envoy filters for each namespace including global config namespace
	envoyFiltersByNamespace map[string][]*EnvoyFilterWrapper

	// extension filters for each namespace including global config namespace
	trafficExtensionsByNamespace map[string][]*TrafficExtensionWrapper

	// AuthnPolicies contains Authn policies by namespace.
	AuthnPolicies *AuthenticationPolicies `json:"-"`

	// AuthzPolicies stores the existing authorization policies in the cluster. Could be nil if there
	// are no authorization policies in the cluster.
	AuthzPolicies *AuthorizationPolicies `json:"-"`

	// Telemetry stores the existing Telemetry resources for the cluster.
	Telemetry *Telemetries `json:"-"`

	// ProxyConfig stores the existing ProxyConfig resources for the cluster.
	ProxyConfigs *ProxyConfigs `json:"-"`

	// The following data is either a global index or used in the inbound path.
	// Namespace specific views do not apply here.

	// Mesh configuration for the mesh.
	Mesh *meshconfig.MeshConfig `json:"-"`

	// PushVersion describes the push version this push context was computed for
	PushVersion string

	// seq orders push contexts by creation; see latestPushContext.
	seq uint64

	// JwtKeyResolver holds a reference to the JWT key resolver instance.
	JwtKeyResolver *JwksResolver

	// GatewayAPIController holds a reference to the gateway API controller.
	GatewayAPIController GatewayController

	// AgentgatewayController holds a reference to the agent gateway controller when enabled.
	AgentgatewayController AgentgatewayController

	// cache gateways addresses for each network
	// this is mainly used for kubernetes multi-cluster scenario
	networkMgr *NetworkManager

	Networks *meshconfig.MeshNetworks

	InitDone        atomic.Bool
	initializeMutex sync.Mutex
	ambientIndex    AmbientIndexes
}

type consolidatedDestRules struct {
	// Map of dest rule host and the merged destination rules for that host.
	// Only stores specific non-wildcard destination rules
	specificDestRules map[host.Name][]*ConsolidatedDestRule
	// Map of dest rule host and the merged destination rules for that host.
	// Only stores wildcard destination rules
	wildcardDestRules map[host.Name][]*ConsolidatedDestRule
}

// ConsolidatedDestRule represents a dr and from which it is consolidated.
type ConsolidatedDestRule struct {
	// the list of namespaces to which this destination rule has been exported to
	exportTo sets.Set[visibility.Instance]
	// rule is merged from the following destinationRules.
	rule *config.Config
	// the original dest rules from which above rule is merged.
	from []types.NamespacedName
}

// MarshalJSON implements json.Marshaller
func (l *ConsolidatedDestRule) MarshalJSON() ([]byte, error) {
	// Json cannot expose unexported fields, so copy the ones we want here
	return json.MarshalIndent(map[string]any{
		"exportTo": l.exportTo,
		"rule":     l.rule,
		"from":     l.from,
	}, "", "  ")
}

type EdsUpdateFn func(shard ShardKey, hostname string, namespace string, entry []*IstioEndpoint)

// XDSUpdater is used for direct updates of the xDS model and incremental push.
// Pilot uses multiple registries - for example each K8S cluster is a registry
// instance. Each registry is responsible for tracking a set
// of endpoints associated with mesh services, and calling the EDSUpdate on changes.
// A registry may group endpoints for a service in smaller subsets - for example by
// deployment, or to deal with very large number of endpoints for a service. We want
// to avoid passing around large objects - like full list of endpoints for a registry,
// or the full list of endpoints for a service across registries, since it limits
// scalability.
//
// Future optimizations will include grouping the endpoints by labels, gateway or region to
// reduce the time when subsetting or split-horizon is used. This design assumes pilot
// tracks all endpoints in the mesh and they fit in RAM - so limit is few M endpoints.
// It is possible to split the endpoint tracking in future.
type XDSUpdater interface {
	// EDSUpdate is called when the list of endpoints or labels in a Service is changed.
	// For each cluster and hostname, the full list of active endpoints (including empty list)
	// must be sent. The shard name is used as a key - current implementation is using the
	// registry name.
	EDSUpdate(shard ShardKey, hostname string, namespace string, entry []*IstioEndpoint)

	// EDSReplace is EDSUpdate for callers that only publish endpoints when they changed, such as krt
	// collections. It skips comparing the endpoints with the previous ones and always pushes.
	EDSReplace(shard ShardKey, hostname string, namespace string, entry []*IstioEndpoint)

	// EDSCacheUpdate is called when the list of endpoints or labels in a Service is changed.
	// For each cluster and hostname, the full list of active endpoints (including empty list)
	// must be sent. The shard name is used as a key - current implementation is using the
	// registry name.
	// Note: the difference with `EDSUpdate` is that it only update the cache rather than requesting a push
	EDSCacheUpdate(shard ShardKey, hostname string, namespace string, entry []*IstioEndpoint)

	// SvcUpdate is called when a service definition is updated/deleted.
	SvcUpdate(shard ShardKey, hostname string, namespace string, event Event)

	// ConfigUpdate is called to notify the XDS server of config updates and request a push.
	// The requests may be collapsed and throttled.
	ConfigUpdate(req *PushRequest)

	// ProxyUpdate is called to notify the XDS server to send a push to the specified proxy.
	// The requests may be collapsed and throttled.
	ProxyUpdate(clusterID cluster.ID, ip string)

	// RemoveShard removes all endpoints for the given shard key
	RemoveShard(shardKey ShardKey)

	// PruneShard removes the given shard key from every (hostname, namespace) pair not present
	// in keep. Called after a registry completes a full resync (e.g. following a credential
	// rotation) to clean up shard entries for services that no longer exist in the source -
	// such a service never generates a delete event of its own, since a full resync only lists
	// what currently exists.
	PruneShard(shardKey ShardKey, keep map[string]sets.String)
}

// PushRequest defines a request to push to proxies
// It is used to send updates to the config update debouncer and pass to the PushQueue.
type PushRequest struct {
	// ConfigsUpdated keeps track of configs that have changed.
	// This is used as an optimization to avoid unnecessary pushes to proxies that are scoped with a Sidecar.
	// If this is empty, then all proxies will get an update.
	// Otherwise only proxies depend on these configs will get an update.
	// The kind of resources are defined in pkg/config/schemas.
	ConfigsUpdated sets.Set[ConfigKey]

	AddressesUpdated sets.Set[string]

	// WaypointsUpdated keeps track of the waypoints that the services/workloads behind the
	// kind.Address entries in ConfigsUpdated are attached to, including waypoints they were
	// attached to before the update. This is used to scope Address pushes to the waypoint
	// proxies actually affected; Address updates that reference no waypoint (e.g. ordinary
	// pod churn) leave this empty so waypoints can skip them entirely.
	WaypointsUpdated sets.Set[WaypointReference]

	// Push stores the push context to use for the update. This may initially be nil, as we will
	// debounce changes before a PushContext is eventually created.
	Push *PushContext

	// Start represents the time a push was started. This represents the time of adding to the PushQueue.
	// Note that this does not include time spent debouncing.
	Start time.Time

	// Reason represents the reason for requesting a push. This should only be a fixed set of values,
	// to avoid unbounded cardinality in metrics. If this is not set, it may be automatically filled in later.
	// There should only be multiple reasons if the push request is the result of two distinct triggers, rather than
	// classifying a single trigger as having multiple reasons.
	Reason ReasonStats

	// Delta defines the resources that were added or removed as part of this push request.
	// This is set only on requests from the client which change the set of resources they (un)subscribe from.
	Delta ResourceDelta

	// Forced defines that configs should be generated and pushed regardless if they have changed or not.
	Forced bool

	// envoyFilterImpacts holds the union of old and new xDS impacts for EnvoyFilters updated in this push.
	envoyFilterImpacts map[ConfigKey]envoyFilterTypeImpacts
}

type ResourceDelta = xds.ResourceDelta

type ReasonStats map[TriggerReason]int

func NewReasonStats(reasons ...TriggerReason) ReasonStats {
	ret := make(ReasonStats)
	for _, reason := range reasons {
		ret.Add(reason)
	}
	return ret
}

func (r ReasonStats) Add(reason TriggerReason) {
	r[reason]++
}

func (r ReasonStats) Merge(other ReasonStats) {
	for reason, count := range other {
		r[reason] += count
	}
}

func (r ReasonStats) CopyMerge(other ReasonStats) ReasonStats {
	if len(r) == 0 {
		return other
	}
	if len(other) == 0 {
		return r
	}

	merged := make(ReasonStats, len(r)+len(other))
	merged.Merge(r)
	merged.Merge(other)

	return merged
}

func (r ReasonStats) Count() int {
	var ret int
	for _, count := range r {
		ret += count
	}
	return ret
}

func (r ReasonStats) Has(reason TriggerReason) bool {
	return r[reason] > 0
}

type TriggerReason string

// If adding a new reason, update xds/monitoring.go:triggerMetric
const (
	// EndpointUpdate describes a push triggered by an Endpoint change
	EndpointUpdate TriggerReason = "endpoint"
	// HeadlessEndpointUpdate describes a push triggered by an Endpoint change for headless service
	HeadlessEndpointUpdate TriggerReason = "headlessendpoint"
	// EndpointMTLSChange describes an Endpoint change that flips the auto-mTLS mode clients infer for the service
	EndpointMTLSChange TriggerReason = "endpointmtls"
	// ConfigUpdate describes a push triggered by a config (generally and Istio CRD) change.
	ConfigUpdate TriggerReason = "config"
	// ServiceUpdate describes a push triggered by a Service change
	ServiceUpdate TriggerReason = "service"
	// ProxyUpdate describes a push triggered by a change to an individual proxy (such as label change)
	ProxyUpdate TriggerReason = "proxy"
	// GlobalUpdate describes a push triggered by a change to global config, such as mesh config
	GlobalUpdate TriggerReason = "global"
	// AmbientUpdate describes a push triggered by a change to ambient mesh config
	AmbientUpdate TriggerReason = "ambient"
	// UnknownTrigger describes a push triggered by an unknown reason
	UnknownTrigger TriggerReason = "unknown"
	// DebugTrigger describes a push triggered for debugging
	DebugTrigger TriggerReason = "debug"
	// SecretTrigger describes a push triggered for a Secret change
	SecretTrigger TriggerReason = "secret"
	// NetworksTrigger describes a push triggered for Networks change
	NetworksTrigger TriggerReason = "networks"
	// ProxyRequest describes a push triggered based on proxy request
	ProxyRequest TriggerReason = "proxyrequest"
	// DependentResource describes a push triggered based on a proxy request for a
	// resource that depends on this resource (e.g. a CDS request triggers an EDS response as well)
	// This is mainly used in Delta for now.
	DependentResource TriggerReason = "depdendentresource"
	// NamespaceUpdate describes a push triggered by a Namespace change
	NamespaceUpdate TriggerReason = "namespace"
	// ClusterUpdate describes a push triggered by a Cluster change
	ClusterUpdate TriggerReason = "cluster"
	// TagUpdate occurs when the revision's tags change, and all resources must be recalculated.
	TagUpdate TriggerReason = "tag"
)

// Merge two update requests together
// Merge behaves similarly to a list append; usage should in the form `a = a.merge(b)`.
// Importantly, Merge may decide to allocate a new PushRequest object or reuse the existing one - both
// inputs should not be used after completion.
func (pr *PushRequest) Merge(other *PushRequest) *PushRequest {
	if pr == nil {
		return other
	}
	if other == nil {
		return pr
	}

	// Keep the first (older) start time

	// Merge the two reasons. Note that we shouldn't deduplicate here, or we would under count
	if len(other.Reason) > 0 {
		if pr.Reason == nil {
			pr.Reason = make(map[TriggerReason]int)
		}
		pr.Reason.Merge(other.Reason)
	}

	// If either is forced we need a forced push
	pr.Forced = pr.Forced || other.Forced

	// Keep the most recent push context
	pr.Push = latestPushContext(pr.Push, other.Push)

	if pr.ConfigsUpdated == nil {
		pr.ConfigsUpdated = other.ConfigsUpdated
	} else {
		pr.ConfigsUpdated.Merge(other.ConfigsUpdated)
	}

	if pr.AddressesUpdated == nil {
		pr.AddressesUpdated = other.AddressesUpdated
	} else {
		pr.AddressesUpdated.Merge(other.AddressesUpdated)
	}

	if pr.WaypointsUpdated == nil {
		pr.WaypointsUpdated = other.WaypointsUpdated
	} else {
		pr.WaypointsUpdated.Merge(other.WaypointsUpdated)
	}

	pr.envoyFilterImpacts = mergeEnvoyFilterImpacts(pr.envoyFilterImpacts, other.envoyFilterImpacts)

	return pr
}

// CopyMerge two update requests together. Unlike Merge, this will not mutate either input.
// This should be used when we are modifying a shared PushRequest (typically any time it's in the context
// of a single proxy)
func (pr *PushRequest) CopyMerge(other *PushRequest) *PushRequest {
	if pr == nil {
		return other
	}
	if other == nil {
		return pr
	}

	var reason ReasonStats
	if len(pr.Reason)+len(other.Reason) > 0 {
		reason = make(ReasonStats)
		reason.Merge(pr.Reason)
		reason.Merge(other.Reason)
	}
	merged := &PushRequest{
		// Keep the first (older) start time
		Start: pr.Start,

		// If either is forced we need a forced push
		Forced: pr.Forced || other.Forced,

		// Keep the most recent push context
		Push: latestPushContext(pr.Push, other.Push),

		// Merge the two reasons. Note that we shouldn't deduplicate here, or we would under count
		Reason: reason,
	}

	if pr.ConfigsUpdated == nil && other.ConfigsUpdated == nil {
		merged.ConfigsUpdated = nil
	} else {
		merged.ConfigsUpdated = make(sets.Set[ConfigKey], len(pr.ConfigsUpdated)+len(other.ConfigsUpdated))
		merged.ConfigsUpdated.Merge(pr.ConfigsUpdated)
		merged.ConfigsUpdated.Merge(other.ConfigsUpdated)
	}

	if len(pr.AddressesUpdated) > 0 || len(other.AddressesUpdated) > 0 {
		merged.AddressesUpdated = make(sets.Set[string], len(pr.AddressesUpdated)+len(other.AddressesUpdated))
		merged.AddressesUpdated.Merge(pr.AddressesUpdated)
		merged.AddressesUpdated.Merge(other.AddressesUpdated)
	}

	if len(pr.WaypointsUpdated) > 0 || len(other.WaypointsUpdated) > 0 {
		merged.WaypointsUpdated = make(sets.Set[WaypointReference], len(pr.WaypointsUpdated)+len(other.WaypointsUpdated))
		merged.WaypointsUpdated.Merge(pr.WaypointsUpdated)
		merged.WaypointsUpdated.Merge(other.WaypointsUpdated)
	}

	merged.envoyFilterImpacts = mergeEnvoyFilterImpacts(pr.envoyFilterImpacts, other.envoyFilterImpacts)

	return merged
}

// EnvoyFilterImpact returns the xDS impact of config on proxy for this push request.
func (pr *PushRequest) EnvoyFilterImpact(config ConfigKey, proxy *Proxy) EnvoyFilterImpact {
	if impacts, ok := pr.envoyFilterImpacts[config]; ok {
		return impacts.forProxyType(proxy.Type)
	}
	// Impacts are recorded in updateContext; without them we cannot know the previous
	// version of the filter, so push everything rather than guess from the current state.
	return EnvoyFilterImpactAll
}

func (pr *PushRequest) IsRequest() bool {
	return len(pr.Reason) == 1 && pr.Reason.Has(ProxyRequest)
}

func (pr *PushRequest) IsProxyUpdate() bool {
	return pr.Reason.Has(ProxyUpdate)
}

func (pr *PushRequest) PushReason() string {
	if pr.IsRequest() {
		return " request"
	}
	return ""
}

// ProxyPushStatus represents an event captured during config push to proxies.
// It may contain additional message and the affected proxy.
type ProxyPushStatus struct {
	Proxy   string `json:"proxy,omitempty"`
	Message string `json:"message,omitempty"`
}

// DynamicDNSTargetPortConfig returns the per route config of port, building it at most once per push.
func (ps *PushContext) DynamicDNSTargetPortConfig(port int, build func(int) *anypb.Any) *anypb.Any {
	if cached, ok := ps.dynamicDNSTargetPortConfigs.Load(port); ok {
		return cached.(*anypb.Any)
	}
	cached, _ := ps.dynamicDNSTargetPortConfigs.LoadOrStore(port, build(port))
	return cached.(*anypb.Any)
}

// AddMetric will add an case to the metric.
func (ps *PushContext) AddMetric(metric monitoring.Metric, key string, proxyID, msg string) {
	if ps == nil {
		log.Infof("Metric without context %s %v %s", key, proxyID, msg)
		return
	}
	ps.proxyStatusMutex.Lock()
	defer ps.proxyStatusMutex.Unlock()

	metricMap, f := ps.ProxyStatus[metric.Name()]
	if !f {
		metricMap = map[string]ProxyPushStatus{}
		ps.ProxyStatus[metric.Name()] = metricMap
	}
	ev := ProxyPushStatus{Message: msg, Proxy: proxyID}
	metricMap[key] = ev
}

func (ps *PushContext) GetMetric(metric string) map[string]ProxyPushStatus {
	ps.proxyStatusMutex.RLock()
	defer ps.proxyStatusMutex.RUnlock()
	return ps.ProxyStatus[metric]
}

var (

	// EndpointNoPod tracks endpoints without an associated pod. This is an error condition, since
	// we can't figure out the labels. It may be a transient problem, if endpoint is processed before
	// pod.
	EndpointNoPod = monitoring.NewGauge(
		"endpoint_no_pod",
		"Endpoints without an associated pod.",
	)

	// ProxyStatusNoService represents proxies not selected by any service
	// This can be normal - for workloads that act only as client, or are not covered by a Service.
	// It can also be an error, for example in cases the Endpoint list of a service was not updated by the time
	// the sidecar calls.
	// Updated by GetProxyServiceTargets
	ProxyStatusNoService = monitoring.NewGauge(
		"pilot_no_ip",
		"Pods not found in the endpoint table, possibly invalid.",
	)

	// ProxyStatusEndpointNotReady represents proxies found not be ready.
	// Updated by GetProxyServiceTargets. Normal condition when starting
	// an app with readiness, error if it doesn't change to 0.
	ProxyStatusEndpointNotReady = monitoring.NewGauge(
		"pilot_endpoint_not_ready",
		"Endpoint found in unready state.",
	)

	// ProxyStatusConflictOutboundListenerTCPOverTCP metric tracks number of
	// TCP listeners that conflicted with existing TCP listeners on same port
	ProxyStatusConflictOutboundListenerTCPOverTCP = monitoring.NewGauge(
		"pilot_conflict_outbound_listener_tcp_over_current_tcp",
		"Number of conflicting tcp listeners with current tcp listener.",
	)

	// ProxyStatusConflictInboundListener tracks cases of multiple inbound
	// listeners - 2 services selecting the same port of the pod.
	ProxyStatusConflictInboundListener = monitoring.NewGauge(
		"pilot_conflict_inbound_listener",
		"Number of conflicting inbound listeners.",
	)

	// DuplicatedClusters tracks duplicate clusters seen while computing CDS
	DuplicatedClusters = monitoring.NewGauge(
		"pilot_duplicate_envoy_clusters",
		"Duplicate envoy clusters caused by service entries with same hostname",
	)

	// DNSNoEndpointClusters tracks dns clusters without endpoints
	DNSNoEndpointClusters = monitoring.NewGauge(
		"pilot_dns_cluster_without_endpoints",
		"DNS clusters without endpoints caused by the endpoint field in "+
			"STRICT_DNS type cluster is not set or the corresponding subset cannot select any endpoint",
	)

	// ProxyStatusClusterNoInstances tracks clusters (services) without workloads.
	ProxyStatusClusterNoInstances = monitoring.NewGauge(
		"pilot_eds_no_instances",
		"Number of clusters without instances.",
	)

	// DuplicatedDomains tracks rejected VirtualServices due to duplicated hostname.
	DuplicatedDomains = monitoring.NewGauge(
		"pilot_vservice_dup_domain",
		"Virtual services with dup domains.",
	)

	// DuplicatedSubsets tracks duplicate subsets that we rejected while merging multiple destination rules for same host
	DuplicatedSubsets = monitoring.NewGauge(
		"pilot_destrule_subsets",
		"Duplicate subsets across destination rules for same host",
	)

	// totalVirtualServices tracks the total number of virtual service
	totalVirtualServices = monitoring.NewGauge(
		"pilot_virt_services",
		"Total virtual services known to pilot.",
	)

	// LastPushStatus preserves the metrics and data collected during lasts global push.
	// It can be used by debugging tools to inspect the push event. It will be reset after each push with the
	// new version.
	LastPushStatus *PushContext
	// LastPushMutex will protect the LastPushStatus
	LastPushMutex sync.Mutex

	// All metrics we registered.
	metrics = []monitoring.Metric{
		DNSNoEndpointClusters,
		EndpointNoPod,
		ProxyStatusNoService,
		ProxyStatusEndpointNotReady,
		ProxyStatusConflictOutboundListenerTCPOverTCP,
		ProxyStatusConflictInboundListener,
		DuplicatedClusters,
		ProxyStatusClusterNoInstances,
		DuplicatedDomains,
		DuplicatedSubsets,
	}
)

// pushContextSeq is incremented for every PushContext created by NewPushContext.
var pushContextSeq atomic.Uint64

// latestPushContext returns the more recently created of a and b, preferring b if neither is newer.
// Push requests may be merged out of order: an un-debounced EDS push can read the global push context
// just before a full push replaces it, and be enqueued after it. Taking the later-enqueued context would
// then regress the proxy to a push context older than the configs the merged request carries.
func latestPushContext(a, b *PushContext) *PushContext {
	if a == nil || (b != nil && b.seq >= a.seq) {
		return b
	}
	return a
}

// NewPushContext creates a new PushContext structure to track push status.
func NewPushContext() *PushContext {
	return &PushContext{
		seq:                     pushContextSeq.Inc(),
		ServiceIndex:            newServiceIndex(),
		virtualServiceIndex:     newVirtualServiceIndex(),
		destinationRuleIndex:    newDestinationRuleIndex(),
		sidecarIndex:            newSidecarIndex(),
		envoyFiltersByNamespace: map[string][]*EnvoyFilterWrapper{},
		gatewayIndex:            newGatewayIndex(),
		ProxyStatus:             map[string]map[string]ProxyPushStatus{},
		serviceAccounts:         map[serviceAccountKey][]string{},
	}
}

// AddPublicServices adds the services to context public services - mainly used in tests.
func (ps *PushContext) AddPublicServices(services []*Service) {
	ps.ServiceIndex.public = append(ps.ServiceIndex.public, services...)
}

// AddServiceInstances adds instances to the context service instances - mainly used in tests.
func (ps *PushContext) AddServiceInstances(service *Service, instances map[int][]*IstioEndpoint) {
	svcKey := service.Key()
	for port, inst := range instances {
		if _, exists := ps.ServiceIndex.instancesByPort[svcKey]; !exists {
			ps.ServiceIndex.instancesByPort[svcKey] = make(map[int][]*IstioEndpoint)
		}
		ps.ServiceIndex.instancesByPort[svcKey][port] = append(ps.ServiceIndex.instancesByPort[svcKey][port], inst...)
	}
}

// StatusJSON implements json.Marshaller, with a lock.
func (ps *PushContext) StatusJSON() ([]byte, error) {
	if ps == nil {
		return []byte{'{', '}'}, nil
	}
	ps.proxyStatusMutex.RLock()
	defer ps.proxyStatusMutex.RUnlock()
	return json.MarshalIndent(ps.ProxyStatus, "", "    ")
}

// OnConfigChange is called when a config change is detected.
func (ps *PushContext) OnConfigChange() {
	LastPushMutex.Lock()
	LastPushStatus = ps
	LastPushMutex.Unlock()
	ps.UpdateMetrics()
}

// UpdateMetrics will update the prometheus metrics based on the
// current status of the push.
func (ps *PushContext) UpdateMetrics() {
	ps.proxyStatusMutex.RLock()
	defer ps.proxyStatusMutex.RUnlock()

	for _, pm := range metrics {
		mmap := ps.ProxyStatus[pm.Name()]
		pm.Record(float64(len(mmap)))
	}
}

// It is called after virtual service short host name is resolved to FQDN
func virtualServiceDestinations(v *networking.VirtualService) map[string]sets.Set[int] {
	return virtualServiceDestinationsFilteredBySourceNamespace(v, "")
}

// It is called after virtual service short host name is resolved to FQDN
// It filters destinations present in VirtualService by using configNamespace, when the value is empty string, then filtering is disabled
func virtualServiceDestinationsFilteredBySourceNamespace(v *networking.VirtualService, configNamespace string) map[string]sets.Set[int] {
	if v == nil {
		return nil
	}

	out := make(map[string]sets.Set[int])

	addDestination := func(host string, port *networking.PortSelector) {
		// Use the value 0 as a sentinel indicating that one of the destinations
		// in the Virtual Service does not specify a port for this host.
		pn := 0
		if port != nil {
			pn = int(port.Number)
		}
		sets.InsertOrNew(out, host, pn)
	}

	for _, h := range v.Http {
		if configNamespace != "" {
			namespaceMatched := true
			for _, m := range h.Match {
				if m.SourceNamespace != "" {
					if m.SourceNamespace == configNamespace {
						namespaceMatched = true
						break
					}
					namespaceMatched = false
				}
			}
			if !namespaceMatched {
				continue
			}
		}
		for _, r := range h.Route {
			if r.Destination != nil {
				addDestination(r.Destination.Host, r.Destination.GetPort())
			}
		}
		if h.Mirror != nil {
			addDestination(h.Mirror.Host, h.Mirror.GetPort())
		}
		for _, m := range h.Mirrors {
			if m.Destination != nil {
				addDestination(m.Destination.Host, m.Destination.GetPort())
			}
		}
	}
	for _, t := range v.Tcp {
		for _, r := range t.Route {
			if r.Destination != nil {
				addDestination(r.Destination.Host, r.Destination.GetPort())
			}
		}
	}
	for _, t := range v.Tls {
		for _, r := range t.Route {
			if r.Destination != nil {
				addDestination(r.Destination.Host, r.Destination.GetPort())
			}
		}
	}

	return out
}

func (ps *PushContext) ExtraWaypointServices(proxy *Proxy, patches *MergedEnvoyFilterWrapper, services []*Service) (sets.Set[NamespacedHostname], sets.String) {
	return ps.extraServicesForProxy(proxy, patches, services)
}

// GatewayServices returns the set of services which are referred from the proxy gateways.
func (ps *PushContext) GatewayServices(proxy *Proxy, patches *MergedEnvoyFilterWrapper) []*Service {
	svcs := proxy.SidecarScope.services

	// host set.
	namespacedHostsFromGateways, hostsFromGateways := ps.extraServicesForProxy(proxy, patches, nil)
	// MergedGateway will be nil when there are no configs in the
	// system during initial installation.
	if proxy.MergedGateway != nil {
		for _, gw := range proxy.MergedGateway.GatewayNames {
			hostsFromGateways.Merge(ps.virtualServiceIndex.destinationsByGateway[gw])
		}
	}
	log.Debugf("GatewayServices: gateway %v is exposing these hosts:%v", proxy.ID, hostsFromGateways)

	gwSvcs := make([]*Service, 0, len(svcs))

	for _, s := range svcs {
		svcHost := string(s.Hostname)
		if hostsFromGateways.Contains(svcHost) || namespacedHostsFromGateways.Contains(NamespacedHostname{
			Hostname:  s.Hostname,
			Namespace: s.Attributes.Namespace,
		}) {
			gwSvcs = append(gwSvcs, s)
		}
	}

	log.Debugf("GatewayServices: gateways len(services)=%d, len(filtered)=%d", len(svcs), len(gwSvcs))

	return gwSvcs
}

// ReferencedDestinations returns the hostnames referenced by the mesh VirtualServices whose hosts match hostname,
// including wildcard hosts.
func (ps *PushContext) ReferencedDestinations(hostname string) sets.String {
	idx := &ps.virtualServiceIndex
	out := idx.referencedDestinations[hostname]
	for _, w := range idx.referencedWildcards {
		if w != hostname && host.Name(w).Matches(host.Name(hostname)) {
			out = out.Union(idx.referencedDestinations[w])
		}
	}
	return out
}

func (ps *PushContext) ServiceAttachedToGateway(hostname string, namespace string, proxy *Proxy) bool {
	gw := proxy.MergedGateway
	// MergedGateway will be nil when there are no configs in the
	// system during initial installation.
	if gw == nil {
		return false
	}
	if gw.ContainsAutoPassthroughGateways {
		return true
	}
	for _, g := range gw.GatewayNames {
		if hosts := ps.virtualServiceIndex.destinationsByGateway[g]; hosts != nil {
			if hosts.Contains(hostname) {
				return true
			}
		}
	}
	patches := ps.EnvoyFilters(proxy)
	namespaced, hosts := ps.extraServicesForProxy(proxy, patches, nil)
	return hosts.Contains(hostname) || namespaced.Contains(NamespacedHostname{Hostname: host.Name(hostname), Namespace: namespace})
}

// wellknownProviders is a list of all known providers.
// This exists
var wellknownProviders = sets.New(
	"envoy_ext_authz_http",
	"envoy_ext_authz_grpc",
	"zipkin",
	"lightstep",
	"datadog",
	"opencensus",
	"stackdriver",
	"prometheus",
	"skywalking",
	"envoy_http_als",
	"envoy_tcp_als",
	"envoy_otel_als",
	"opentelemetry",
	"envoy_file_access_log",
	"sds", // TODO: implement this
)

func AssertProvidersHandled(expected int) {
	if expected != len(wellknownProviders) {
		panic(fmt.Sprintf("Not all providers handled; This function handles %v but there are %v known providers", expected, len(wellknownProviders)))
	}
}

// addHostsFromMeshConfigProvidersHandled contains the number of providers we handle below.
// This is to ensure this stays in sync as new handlers are added
// STOP. DO NOT UPDATE THIS WITHOUT UPDATING extraServicesForProxy.
const addHostsFromMeshConfigProvidersHandled = 15

// extraServicesForProxy returns a subset of services referred from the proxy gateways, including:
// 1. MeshConfig.ExtensionProviders
// 2. RequestAuthentication.JwtRules.JwksUri
// 3. EnvoyFilters with explicitly annotated references
func (ps *PushContext) extraServicesForProxy(proxy *Proxy, patches *MergedEnvoyFilterWrapper, services []*Service) (sets.Set[NamespacedHostname], sets.String) {
	hosts := sets.String{}
	namespaceScoped := sets.New[NamespacedHostname]()
	addService := func(s string) {
		if ns, h, ok := strings.Cut(s, "/"); ok {
			namespaceScoped.Insert(NamespacedHostname{
				Hostname:  host.Name(h),
				Namespace: ns,
			})
		} else {
			hosts.Insert(s)
		}
	}
	// add services from MeshConfig.ExtensionProviders
	for _, prov := range ps.Mesh.ExtensionProviders {
		switch p := prov.Provider.(type) {
		case *meshconfig.MeshConfig_ExtensionProvider_EnvoyExtAuthzHttp:
			addService(p.EnvoyExtAuthzHttp.Service)
		case *meshconfig.MeshConfig_ExtensionProvider_EnvoyExtAuthzGrpc:
			addService(p.EnvoyExtAuthzGrpc.Service)
		case *meshconfig.MeshConfig_ExtensionProvider_Zipkin:
			addService(p.Zipkin.Service)
		case *meshconfig.MeshConfig_ExtensionProvider_Lightstep:
			log.Warnf("Lightstep provider is deprecated, please use OpenTelemetry instead")
		case *meshconfig.MeshConfig_ExtensionProvider_Datadog:
			addService(p.Datadog.Service)
		case *meshconfig.MeshConfig_ExtensionProvider_Skywalking:
			addService(p.Skywalking.Service)
		case *meshconfig.MeshConfig_ExtensionProvider_Opencensus:
			log.Warnf("Opencensus provider is deprecated, please use OpenTelemetry instead")
		case *meshconfig.MeshConfig_ExtensionProvider_Opentelemetry:
			addService(p.Opentelemetry.Service)
		case *meshconfig.MeshConfig_ExtensionProvider_EnvoyHttpAls:
			addService(p.EnvoyHttpAls.Service)
		case *meshconfig.MeshConfig_ExtensionProvider_EnvoyTcpAls:
			addService(p.EnvoyTcpAls.Service)
		case *meshconfig.MeshConfig_ExtensionProvider_EnvoyOtelAls:
			addService(p.EnvoyOtelAls.Service)
		case *meshconfig.MeshConfig_ExtensionProvider_Sds:
			addService(p.Sds.Service)
			// TODO: implement SDS provider
		case *meshconfig.MeshConfig_ExtensionProvider_EnvoyFileAccessLog: // No services
		case *meshconfig.MeshConfig_ExtensionProvider_Prometheus: // No services
		case *meshconfig.MeshConfig_ExtensionProvider_Stackdriver: // No services
		}
	}
	// add services from RequestAuthentication.JwtRules.JwksUri
	if features.JwksFetchMode != jwt.Istiod {
		forWorkload := PolicyMatcherForProxy(proxy).WithServices(services)
		jwtPolicies := ps.AuthnPolicies.GetJwtPoliciesForWorkload(forWorkload)
		for _, cfg := range jwtPolicies {
			rules := cfg.Spec.(*v1beta1.RequestAuthentication).JwtRules
			for _, r := range rules {
				if uri := r.GetJwksUri(); len(uri) > 0 {
					jwksInfo, err := security.ParseJwksURI(uri)
					if err == nil {
						hosts.Insert(jwksInfo.Hostname.String())
					}
				}
			}
		}
	}

	if patches != nil {
		namespaceScoped.Merge(patches.ReferencedNamespacedServices)
		hosts.Merge(patches.ReferencedServices)
	}
	return namespaceScoped, hosts
}

// servicesExportedToNamespace returns the list of services that are visible to a namespace.
func (ps *PushContext) servicesExportedToNamespace(ns string) []*Service {
	var out []*Service

	// First add private services and explicitly exportedTo services
	exportedServices := ps.ServiceIndex.exportedToNamespace[ns]
	out = make([]*Service, 0, len(exportedServices)+len(ps.ServiceIndex.public))
	out = append(out, exportedServices...)

	// Second add public services
	out = append(out, ps.ServiceIndex.public...)

	return out
}

// RuleHosts returns the resolved hosts of a DestinationRule or VirtualService as of this push. It reports false for
// a rule this push does not hold, such as a deleted one.
func (ps *PushContext) RuleHosts(k kind.Kind, name, namespace string) ([]host.Name, bool) {
	key := types.NamespacedName{Name: name, Namespace: namespace}
	switch k {
	case kind.DestinationRule:
		h, f := ps.destinationRuleIndex.hosts[key]
		return []host.Name{h}, f
	case kind.VirtualService:
		h, f := ps.virtualServiceIndex.hosts[key]
		return h, f
	}
	return nil, false
}

// ServicesExportedToNamespace returns all services visible to the given namespace. Unlike
// SidecarScope.Services, services that share a hostname (for example a ServiceEntry with
// multiple addresses) are not merged.
func (ps *PushContext) ServicesExportedToNamespace(ns string) []*Service {
	return ps.servicesExportedToNamespace(ns)
}

// GetTotalServiceCount returns the total services within the mesh.
// Note: per proxy services should use SidecarScope.Services.
func (ps *PushContext) GetTotalServiceCount() int {
	return ps.ServiceIndex.count
}

// serviceExportTo returns the effective exportTo set for a service: the declared exportTo (or the
// mesh default when unset), capped by the service's resolved Visibility when
// MeshConfig.serviceEntryVisibility.applyToSidecars is enabled. This is the visibility-safe way to
// read a service's scope; callers must not read Attributes.ExportTo directly for scoping decisions.
func (ps *PushContext) serviceExportTo(service *Service) sets.Set[visibility.Instance] {
	exportToSet := ps.exportToDefaults.service
	if !service.Attributes.ExportTo.IsEmpty() {
		exportToSet = service.Attributes.ExportTo
	}
	// The user requested only None (~), so honor it; else run through the ServiceEntryVisibility logic
	// to ensure we don't leak
	if exportToSet.Len() == 1 && exportToSet.Contains(visibility.None) {
		return exportToSet
	}
	// serviceEntryVisibility caps exportTo for classic (sidecar) proxies when opted in. It only
	// ever narrows: NAMESPACE clamps to namespace-local, NONE hides the service entirely.
	if ps.Mesh.GetServiceEntryVisibility().GetApplyToSidecars() {
		switch service.Attributes.Visibility {
		case ServiceVisibilityNamespace:
			// Clamp to own-ns: keep Private only if the declared exportTo includes own namespace
			// (*, ., or a literal own-ns entry); otherwise the intersection is None.
			ns := service.Attributes.Namespace
			if exportToSet.Contains(visibility.Public) ||
				exportToSet.Contains(visibility.Private) ||
				exportToSet.Contains(visibility.Instance(ns)) {
				return sets.New(visibility.Private)
			}
			return sets.New(visibility.None)
		case ServiceVisibilityNone:
			return sets.New(visibility.None)
		}
	}
	return exportToSet
}

// IsServiceVisible returns true if the input service is visible to the given namespace.
func (ps *PushContext) IsServiceVisible(service *Service, namespace string) bool {
	if service == nil {
		return false
	}

	ns := service.Attributes.Namespace
	exportToSet := ps.serviceExportTo(service)

	return exportToSet.Contains(visibility.Public) ||
		(exportToSet.Contains(visibility.Private) && ns == namespace) ||
		exportToSet.Contains(visibility.Instance(namespace))
}

// virtualServicesForGateway lists all virtual services bound to the specified gateway as visible from
// proxyNamespace.
func (ps *PushContext) virtualServicesForGateway(proxyNamespace, gateway string) []*config.Config {
	name := types.NamespacedName{
		Namespace: proxyNamespace,
		Name:      gateway,
	}
	res := make([]*config.Config, 0, len(ps.virtualServiceIndex.privateByNamespaceAndGateway[name])+
		len(ps.virtualServiceIndex.exportedToNamespaceByGateway[name])+
		len(ps.virtualServiceIndex.publicByGateway[gateway]))
	// Use index-based iteration to get stable pointers to slice elements
	res = append(res, ps.virtualServiceIndex.privateByNamespaceAndGateway[name]...)
	res = append(res, ps.virtualServiceIndex.exportedToNamespaceByGateway[name]...)
	// Favor same-namespace Gateway routes, to give the "consumer override" preference.
	// We do 2 iterations here to avoid extra allocations.
	for _, vs := range ps.virtualServiceIndex.publicByGateway[gateway] {
		if UseGatewaySemantics(*vs) && vs.Namespace == proxyNamespace {
			res = append(res, vs)
		}
	}
	for _, vs := range ps.virtualServiceIndex.publicByGateway[gateway] {
		if !(UseGatewaySemantics(*vs) && vs.Namespace == proxyNamespace) {
			res = append(res, vs)
		}
	}

	return res
}

// getSidecarScope returns a SidecarScope object associated with the
// proxy. The SidecarScope object is a semi-processed view of the service
// registry, and config state associated with the sidecar crd. The scope contains
// a set of inbound and outbound listeners, services/configs per listener,
// etc. The sidecar scopes are precomputed in the initSidecarContext
// function based on the Sidecar API objects in each namespace. If there is
// no sidecar api object, a default sidecarscope is assigned to the
// namespace which enables connectivity to all services in the mesh.
//
// Callers can check if the sidecarScope is from user generated object or not
// by checking the sidecarScope.Config field, that contains the user provided config
func (ps *PushContext) getSidecarScope(proxy *Proxy, workloadLabels labels.Instance) *SidecarScope {
	sidecar := ps.doGetSidecarScope(proxy, workloadLabels)
	// we need to make sure sidecar scope is initialized before returning
	if sidecar != nil && features.EnableLazySidecarEvaluation {
		sidecar.initialize(ps)
	}

	return sidecar
}

func (ps *PushContext) doGetSidecarScope(proxy *Proxy, workloadLabels labels.Instance) *SidecarScope {
	sidecars, hasSidecar := ps.sidecarIndex.sidecarsByNamespace[proxy.ConfigNamespace]
	switch proxy.Type {
	case Router, Waypoint:
		ps.sidecarIndex.derivedSidecarMutex.Lock()
		defer ps.sidecarIndex.derivedSidecarMutex.Unlock()

		return ps.gatewayScope(proxy)
	case SidecarProxy:
		if hasSidecar {
			for _, wrapper := range sidecars {
				if wrapper.Sidecar != nil {
					sidecar := wrapper.Sidecar
					// if there is no workload selector, the config applies to all workloads
					// if there is a workload selector, check for matching workload labels
					if sidecar.GetWorkloadSelector() != nil {
						workloadSelector := labels.Instance(sidecar.GetWorkloadSelector().GetLabels())
						// exclude workload selector that not match
						if !workloadSelector.SubsetOf(workloadLabels) {
							continue
						}
					}

					// it is guaranteed sidecars with selectors are put in front
					// and the sidecars are sorted by creation timestamp,
					// return exact/wildcard matching one directly
					return wrapper
				}

				// this happens at last, it is the default sidecar scope
				return wrapper
			}
		}
		ps.sidecarIndex.derivedSidecarMutex.Lock()
		defer ps.sidecarIndex.derivedSidecarMutex.Unlock()

		if ps.sidecarIndex.meshRootSidecarConfig != nil {
			if sc, exists := ps.sidecarIndex.meshRootSidecarsByNamespace[proxy.ConfigNamespace]; exists {
				// We have already computed the scope for this namespace, just return it.
				return sc
			}
			// We need to compute this namespace
			computed := convertToSidecarScope(ps, ps.sidecarIndex.meshRootSidecarConfig, proxy.ConfigNamespace)
			ps.sidecarIndex.meshRootSidecarsByNamespace[proxy.ConfigNamespace] = computed
			return computed
		}
		if sc, exists := ps.sidecarIndex.defaultSidecarsByNamespace[proxy.ConfigNamespace]; exists {
			// We have already computed the scope for this namespace, just return it.
			return sc
		}
		// We need to compute this namespace
		computed := convertToSidecarScope(ps, ps.sidecarIndex.meshRootSidecarConfig, proxy.ConfigNamespace)
		ps.sidecarIndex.defaultSidecarsByNamespace[proxy.ConfigNamespace] = computed
		return computed
	}
	return nil
}

// gatewayScope returns the namespace scope of a router or waypoint, extended with the VirtualServices
// bound to the merged gateways of routers and ambient east-west gateways. Callers must hold derivedSidecarMutex.
func (ps *PushContext) gatewayScope(proxy *Proxy) *SidecarScope {
	scopes := ps.sidecarIndex.sidecarsForGatewaysByGatewayScope
	baseKey := GatewayScopeKey{ProxyType: proxy.Type, Namespace: proxy.ConfigNamespace}
	var attached []*Service
	if features.FilterWaypointConfig && proxy.Type == Waypoint && !proxy.IsAmbientEastWestGateway() {
		var id string
		if id, attached = ps.waypointScopeServices(proxy); id != "" {
			baseKey.Waypoint = id
		}
	}
	base, found := scopes[baseKey]
	if !found {
		if baseKey.Waypoint != "" {
			base = waypointScopeForServices(ps, proxy.ConfigNamespace, attached, true)
		} else if proxy.Type == Waypoint {
			base = DefaultSidecarScopeForWaypoint(ps, proxy.ConfigNamespace)
		} else {
			base = DefaultSidecarScopeForGateway(ps, proxy.ConfigNamespace)
		}
		scopes[baseKey] = base
	}
	if proxy.Type == Waypoint && !proxy.IsAmbientEastWestGateway() {
		return base
	}
	gateways := proxy.MergedGateway.GetGatewayNames()
	if len(gateways) == 0 {
		return base
	}
	key := proxy.MergedGateway.GatewayScopeKey
	if sc, found := scopes[key]; found {
		return sc
	}
	computed := gatewaySidecarScope(ps, base, gateways)
	scopes[key] = computed
	return computed
}

// waypointScopeServices returns the services a waypoint's scope needs: the waypoint's own service, the services
// attached to it, the destinations of their mesh VirtualServices, and services referenced by extensions. The
// identity is a fingerprint of that set, so waypoints and pods that resolve the same set share a scope and any
// change to the set selects a new one. It is empty when the waypoint cannot be identified, which keeps the
// namespace-wide scope.
func (ps *PushContext) waypointScopeServices(proxy *Proxy) (string, []*Service) {
	if ps.ambientIndex == nil || len(proxy.ServiceTargets) == 0 {
		return "", nil
	}
	key := WaypointKeyForProxy(proxy)

	wanted := sets.New(key.Hostnames...)
	var attached []*Service
	for _, si := range ps.ServicesForWaypoint(key) {
		hostname := si.Service.GetHostname()
		if svc, ok := ps.ServiceIndex.HostnameAndNamespace[host.Name(hostname)][si.Service.GetNamespace()]; ok {
			attached = append(attached, svc)
		}
		wanted.Insert(hostname)
		wanted.Merge(ps.ReferencedDestinations(hostname))
	}

	wantedNamespaced, hosts := ps.extraServicesForProxy(proxy, ps.EnvoyFilters(proxy), attached)
	wanted.Merge(hosts)

	out := ps.servicesExportedToNamespaceByHostname(proxy.ConfigNamespace, wanted, wantedNamespaced)
	return waypointScopeID(out), out
}

func waypointScopeID(services []*Service) string {
	names := make([]string, 0, len(services))
	for _, s := range services {
		names = append(names, s.Attributes.Namespace+"/"+s.Hostname.String())
	}
	slices.Sort(names)
	h := hash.New()
	for _, n := range names {
		h.WriteString(n)
		h.WriteString("\x00")
	}
	return h.Sum()
}

// destinationRule returns a destination rule for a service name in a given namespace.
func (ps *PushContext) destinationRule(proxyNameSpace string, service *Service) []*ConsolidatedDestRule {
	if service == nil {
		return nil
	}
	// If the proxy config namespace is same as the root config namespace
	// look for dest rules in the service's namespace first. This hack is needed
	// because sometimes, istio-system tends to become the root config namespace.
	// Destination rules are defined here for global purposes. We do not want these
	// catch all destination rules to be the only dest rule, when processing CDS for
	// proxies like the istio-ingressgateway or istio-egressgateway.
	// If there are no service specific dest rules, we will end up picking up the same
	// rules anyway, later in the code

	// 1. select destination rule from proxy config namespace
	if proxyNameSpace != ps.Mesh.RootNamespace {
		// search through the DestinationRules in proxy's namespace first
		if ps.destinationRuleIndex.namespaceLocal[proxyNameSpace] != nil {
			if _, drs, ok := MostSpecificHostMatch(
				service.Hostname,
				ps.destinationRuleIndex.namespaceLocal[proxyNameSpace].specificDestRules,
				ps.destinationRuleIndex.namespaceLocal[proxyNameSpace].wildcardDestRules,
			); ok {
				return drs
			}
		}
	} else {
		// If this is a namespace local DR in the same namespace, this must be meant for this proxy, so we do not
		// need to worry about overriding other DRs with *.local type rules here. If we ignore this, then exportTo=. in
		// root namespace would always be ignored
		if _, drs, ok := MostSpecificHostMatch(
			service.Hostname,
			ps.destinationRuleIndex.rootNamespaceLocal.specificDestRules,
			ps.destinationRuleIndex.rootNamespaceLocal.wildcardDestRules,
		); ok {
			return drs
		}
	}

	// 2. select destination rule from service namespace
	svcNs := service.Attributes.Namespace

	// This can happen when finding the subset labels for a proxy in root namespace.
	// Because based on a pure cluster's fqdn, we do not know the service and
	// construct a fake service without setting Attributes at all.
	if svcNs == "" {
		for _, svc := range ps.servicesExportedToNamespace(proxyNameSpace) {
			if service.Hostname == svc.Hostname && svc.Attributes.Namespace != "" {
				svcNs = svc.Attributes.Namespace
				break
			}
		}
	}

	// 3. if no private/public rule matched in the calling proxy's namespace,
	// check the target service's namespace for exported rules
	if svcNs != "" {
		if out := ps.getExportedDestinationRuleFromNamespace(svcNs, service.Hostname, proxyNameSpace); len(out) > 0 {
			return out
		}
	}

	// 4. if no public/private rule in calling proxy's namespace matched, and no public rule in the
	// target service's namespace matched, search for any exported destination rule in the config root namespace
	if out := ps.getExportedDestinationRuleFromNamespace(ps.Mesh.RootNamespace, service.Hostname, proxyNameSpace); len(out) > 0 {
		return out
	}

	return nil
}

func (ps *PushContext) getExportedDestinationRuleFromNamespace(owningNamespace string, hostname host.Name, clientNamespace string) []*ConsolidatedDestRule {
	if ps.destinationRuleIndex.exportedByNamespace[owningNamespace] != nil {
		if _, drs, ok := MostSpecificHostMatch(
			hostname,
			ps.destinationRuleIndex.exportedByNamespace[owningNamespace].specificDestRules,
			ps.destinationRuleIndex.exportedByNamespace[owningNamespace].wildcardDestRules,
		); ok {
			out := make([]*ConsolidatedDestRule, 0, len(drs))
			for _, mdr := range drs {
				// Check if the dest rule for this host is actually exported to the proxy's (client) namespace
				exportToSet := mdr.exportTo
				if exportToSet.IsEmpty() || exportToSet.Contains(visibility.Public) || exportToSet.Contains(visibility.Instance(clientNamespace)) {
					out = append(out, mdr)
				}
			}
			return out
		}
	}
	return nil
}

// IsClusterLocal indicates whether the endpoints for the service should only be accessible to clients
// within the cluster.
func (ps *PushContext) IsClusterLocal(service *Service) bool {
	if ps == nil || service == nil {
		return false
	}
	return ps.clusterLocalHosts.IsClusterLocal(service.Hostname)
}

// InitContext will initialize the data structures used for code generation.
// This should be called before starting the push, from the thread creating
// the push context.
func (ps *PushContext) InitContext(env *Environment, oldPushContext *PushContext, pushReq *PushRequest) {
	// Acquire a lock to ensure we don't concurrently initialize the same PushContext.
	// If this does happen, one thread will block then exit early from InitDone=true
	ps.initializeMutex.Lock()
	defer ps.initializeMutex.Unlock()
	if ps.InitDone.Load() {
		return
	}

	ps.Mesh = env.Mesh()
	ps.Networks = env.MeshNetworks()

	// Must be initialized first as initServiceRegistry/VirtualServices/Destrules
	// use the default export map.
	ps.initDefaultExportMaps()

	// create new or incremental update
	if pushReq == nil || oldPushContext == nil || !oldPushContext.InitDone.Load() || pushReq.Forced {
		ps.createNewContext(env)
	} else {
		ps.updateContext(env, oldPushContext, pushReq)
	}

	ps.networkMgr = env.NetworkManager

	ps.clusterLocalHosts = env.ClusterLocal().GetClusterLocalHosts()

	ps.InitDone.Store(true)
}

func (ps *PushContext) createNewContext(env *Environment) {
	ps.initServiceRegistry(env, nil)

	ps.initKubernetesGateways(env)

	ps.initVirtualServices(env)

	ps.initDestinationRules(env)
	ps.initAuthnPolicies(env)

	ps.initAuthorizationPolicies(env)
	ps.initTelemetry(env)
	ps.initProxyConfigs(env)
	ps.initTrafficExtensions(env)
	ps.initEnvoyFilters(env, nil, nil)
	ps.initGateways(env)
	ps.initAmbient(env)

	// Must be initialized in the end
	ps.initSidecarScopes(env)
}

func (ps *PushContext) updateContext(
	env *Environment,
	oldPushContext *PushContext,
	pushReq *PushRequest,
) {
	var servicesChanged, virtualServicesChanged, destinationRulesChanged, gatewayChanged,
		authnChanged, authzChanged, envoyFiltersChanged, sidecarsChanged, telemetryChanged,
		trafficExtensionsChanged, proxyConfigsChanged bool

	changedEnvoyFilters := sets.New[types.NamespacedName]()
	changedSidecars := sets.New[types.NamespacedName]()

	// We do not need to watch Ingress or Gateway API changes. Both of these have their own controllers which will send
	// events for Istio types (Gateway and VirtualService).
	for conf := range pushReq.ConfigsUpdated {
		switch conf.Kind {
		case kind.ServiceEntry, kind.DNSName:
			servicesChanged = true
		case kind.DestinationRule:
			destinationRulesChanged = true
		case kind.VirtualService:
			virtualServicesChanged = true
		case kind.Gateway:
			gatewayChanged = true
		case kind.Sidecar:
			sidecarsChanged = true
			changedSidecars.Insert(types.NamespacedName{Namespace: conf.Namespace, Name: conf.Name})
		case kind.TrafficExtension:
			trafficExtensionsChanged = true
		case kind.EnvoyFilter:
			envoyFiltersChanged = true
			changedEnvoyFilters.Insert(types.NamespacedName{Namespace: conf.Namespace, Name: conf.Name})
		case kind.AuthorizationPolicy:
			authzChanged = true
		case kind.RequestAuthentication,
			kind.PeerAuthentication:
			authnChanged = true
		case kind.Telemetry:
			telemetryChanged = true
		case kind.ProxyConfig:
			proxyConfigsChanged = true
		}
	}

	if servicesChanged {
		// Services have changed. initialize service registry
		ps.initServiceRegistry(env, pushReq.ConfigsUpdated)
	} else {
		// make sure we copy over things that would be generated in initServiceRegistry
		ps.ServiceIndex = oldPushContext.ServiceIndex
		ps.serviceAccounts = oldPushContext.serviceAccounts
	}

	if servicesChanged {
		// Gateway status depends on services, so recompute if they change as well
		ps.initKubernetesGateways(env)
	} else {
		ps.GatewayAPIController = oldPushContext.GatewayAPIController
		if features.EnableAgentgateway {
			ps.AgentgatewayController = oldPushContext.AgentgatewayController
		}
	}

	if virtualServicesChanged {
		ps.initVirtualServices(env)
	} else {
		ps.virtualServiceIndex = oldPushContext.virtualServiceIndex
	}

	if destinationRulesChanged {
		ps.initDestinationRules(env)
	} else {
		ps.destinationRuleIndex = oldPushContext.destinationRuleIndex
	}

	if authnChanged {
		ps.initAuthnPolicies(env)
	} else {
		ps.AuthnPolicies = oldPushContext.AuthnPolicies
	}

	if authzChanged {
		ps.initAuthorizationPolicies(env)
	} else {
		ps.AuthzPolicies = oldPushContext.AuthzPolicies
	}

	// we should reinitialize telemetry only if it is changed
	// or service is changed, as telemetry depends on services
	// referenced in the provider.
	if telemetryChanged || servicesChanged {
		// TODO: find a way to avoid reinitializing telemetry
		// if the services are not related to telemetry provider.
		ps.initTelemetry(env)
	} else {
		ps.Telemetry = oldPushContext.Telemetry
	}

	if proxyConfigsChanged {
		ps.initProxyConfigs(env)
	} else {
		ps.ProxyConfigs = oldPushContext.ProxyConfigs
	}

	if trafficExtensionsChanged {
		ps.initTrafficExtensions(env)
	} else {
		ps.trafficExtensionsByNamespace = oldPushContext.trafficExtensionsByNamespace
	}

	if envoyFiltersChanged {
		impacts := ps.initEnvoyFilters(env, changedEnvoyFilters, oldPushContext.envoyFiltersByNamespace)
		pushReq.envoyFilterImpacts = mergeEnvoyFilterImpacts(pushReq.envoyFilterImpacts, impacts)
	} else {
		ps.envoyFiltersByNamespace = oldPushContext.envoyFiltersByNamespace
	}

	if gatewayChanged {
		ps.initGateways(env)
	} else {
		ps.gatewayIndex = oldPushContext.gatewayIndex
	}

	ps.initAmbient(env)

	// Must be initialized in the end
	// Sidecars need to be updated if services, virtual services, destination rules, envoy filters, or the sidecar configs change
	if servicesChanged || virtualServicesChanged || destinationRulesChanged || authnChanged || envoyFiltersChanged ||
		(sidecarsChanged && !features.ScopeSidecarUpdates) {
		ps.initSidecarScopes(env)
	} else if sidecarsChanged {
		ps.updateSidecarScopes(env, oldPushContext, changedSidecars)
	} else {
		// new ADS connection may insert new entry to computedSidecarsByNamespace/gatewayDefaultSidecarsByNamespace.
		oldPushContext.sidecarIndex.derivedSidecarMutex.RLock()
		ps.sidecarIndex = oldPushContext.sidecarIndex
		oldPushContext.sidecarIndex.derivedSidecarMutex.RUnlock()
	}
}

// Caches list of services in the registry, and creates a map
// of hostname to service
func (ps *PushContext) initServiceRegistry(env *Environment, configsUpdate sets.Set[ConfigKey]) {
	// Sort the services in order of creation.
	allServices := SortServicesByCreationTime(env.Services())
	resolveServiceAliases(allServices, configsUpdate)

	ps.ServiceIndex.count = len(allServices)

	ps.ServiceIndex.instancesByPort = make(map[string]map[int][]*IstioEndpoint, len(allServices))
	ps.serviceAccounts = make(map[serviceAccountKey][]string, len(allServices))
	for _, s := range allServices {
		portMap := make(map[string]int, len(s.Ports))
		ports := sets.NewWithLength[int](len(s.Ports))
		for _, port := range s.Ports {
			portMap[port.Name] = port.Port
			ports.Insert(port.Port)
		}

		svcKey := s.Key()
		instancesByPort, ok := ps.ServiceIndex.instancesByPort[svcKey]
		if !ok {
			instancesByPort = make(map[int][]*IstioEndpoint, len(s.Ports))
			ps.ServiceIndex.instancesByPort[svcKey] = instancesByPort
		}
		var accounts sets.String
		shards, ok := env.EndpointIndex.ShardsForService(string(s.Hostname), s.Attributes.Namespace)
		if ok {
			endpoints := shards.CopyEndpoints(portMap, ports)
			// Iterate over the instances and add them to the service index to avoid overriding the existing port instances.
			for port, instances := range endpoints {
				instancesByPort[port] = instances
			}
			// Extract service accounts while we have the shards.
			shards.RLock()
			accounts = shards.ServiceAccounts.Copy()
			shards.RUnlock()
		}
		ps.addServiceAccounts(s, accounts)

		hostMap, f := ps.ServiceIndex.HostnameAndNamespace[s.Hostname]
		if !f {
			hostMap = map[string]*Service{}
			ps.ServiceIndex.HostnameAndNamespace[s.Hostname] = hostMap
		}
		// In some scenarios, there may be multiple Services defined for the same hostname due to ServiceEntry allowing
		// arbitrary hostnames. In these cases, we want to pick the first Service, which is the oldest. This ensures
		// newly created Services cannot take ownership unexpectedly.
		// However, the Service is from Kubernetes it should take precedence over ones not. This prevents someone from
		// "domain squatting" on the hostname before a Kubernetes Service is created.
		if existing := hostMap[s.Attributes.Namespace]; existing != nil &&
			!(existing.Attributes.ServiceRegistry != provider.Kubernetes && s.Attributes.ServiceRegistry == provider.Kubernetes) {
			log.Debugf("Service %s/%s from registry %s ignored by %s/%s/%s", s.Attributes.Namespace, s.Hostname, s.Attributes.ServiceRegistry,
				existing.Attributes.ServiceRegistry, existing.Attributes.Namespace, existing.Hostname)
		} else {
			hostMap[s.Attributes.Namespace] = s
		}

		ns := s.Attributes.Namespace
		exportToSet := ps.serviceExportTo(s)

		// if service has exportTo *, make it public and ignore all other exportTos.
		// if service does not have exportTo *, but has exportTo ~ - i.e. not visible to anyone, ignore all exportTos.
		// if service has exportTo ., replace with current namespace.
		if exportToSet.Contains(visibility.Public) {
			ps.ServiceIndex.public = append(ps.ServiceIndex.public, s)
			continue
		}
		if exportToSet.Contains(visibility.None) {
			ps.ServiceIndex.count--
			continue
		}
		// . or other namespaces
		includesPrivate := false
		for exportTo := range exportToSet {
			key := string(exportTo)
			if exportTo == visibility.Private || key == ns {
				// exportTo with same namespace is effectively private
				if includesPrivate {
					continue
				}
				key = ns
				includesPrivate = true
			}

			// exportTo is a specific target namespace
			exportedServices, ok := ps.ServiceIndex.exportedToNamespace[key]
			if !ok {
				exportedServices = make([]*Service, 0)
			}
			ps.ServiceIndex.exportedToNamespace[key] = append(exportedServices, s)
		}
	}
}

func (ps *PushContext) addServiceAccounts(s *Service, accounts sets.String) {
	if len(s.ServiceAccounts) > 0 {
		if accounts == nil {
			accounts = sets.New(s.ServiceAccounts...)
		} else {
			accounts = accounts.InsertAll(s.ServiceAccounts...)
		}
	}
	ps.serviceAccounts[serviceAccountKey{
		hostname:  s.Hostname,
		namespace: s.Attributes.Namespace,
	}] = sets.SortedList(spiffe.ExpandWithTrustDomains(accounts, ps.Mesh.TrustDomainAliases))
}

// resolveServiceAliases sets the Aliases attributes on all services. The incoming Service's will just have AliasFor set,
// but in our usage we often need the opposite: for a given service, what are all the aliases?
// resolveServiceAliases walks this 'graph' of services and updates the Alias field in-place.
func resolveServiceAliases(allServices []*Service, configsUpdated sets.Set[ConfigKey]) {
	// rawAlias builds a map of Service -> AliasFor. So this will be ExternalName -> Service.
	// In an edge case, we can have ExternalName -> ExternalName; we resolve that below.
	rawAlias := map[NamespacedHostname]host.Name{}
	for _, s := range allServices {
		if s.Resolution != Alias {
			continue
		}
		nh := NamespacedHostname{
			Hostname:  s.Hostname,
			Namespace: s.Attributes.Namespace,
		}
		rawAlias[nh] = host.Name(s.Attributes.K8sAttributes.ExternalName)
	}

	if len(rawAlias) == 0 {
		return
	}

	// unnamespacedRawAlias is like rawAlias but without namespaces.
	// This is because an `ExternalName` isn't namespaced. If there is a conflict, the behavior is undefined.
	// This is split from above as a minor optimization to right-size the map
	unnamespacedRawAlias := make(map[host.Name]host.Name, len(rawAlias))
	for k, v := range rawAlias {
		unnamespacedRawAlias[k.Hostname] = v
	}

	// resolvedAliases builds a map of Alias -> Concrete, fully resolving through multiple hops.
	// Ex: Alias1 -> Alias2 -> Concrete will flatten to Alias1 -> Concrete.
	resolvedAliases := make(map[NamespacedHostname]host.Name, len(rawAlias))
	for alias, referencedService := range rawAlias {
		// referencedService may be another alias or a concrete service.
		if _, f := unnamespacedRawAlias[referencedService]; !f {
			// Common case: alias pointing to a concrete service
			resolvedAliases[alias] = referencedService
			continue
		}
		// Otherwise, we need to traverse the alias "graph".
		// In an obscure edge case, a user could make a loop, so we will need to handle that.
		seen := sets.New(alias.Hostname, referencedService)
		for {
			n, f := unnamespacedRawAlias[referencedService]
			if !f {
				// The destination we are pointing to is not an alias, so this is the terminal step
				resolvedAliases[alias] = referencedService
				break
			}
			if seen.InsertContains(n) {
				// We did a loop!
				// Kubernetes will make these NXDomain, so we can just treat it like it doesn't exist at all
				break
			}
			referencedService = n
		}
	}

	// aliasesForService builds a map of Concrete -> []Aliases
	// This basically reverses our resolvedAliased map, which is Alias -> Concrete,
	aliasesForService := map[host.Name][]NamespacedHostname{}
	for alias, concrete := range resolvedAliases {
		aliasesForService[concrete] = append(aliasesForService[concrete], alias)

		// We also need to update configsUpdated, such that any "alias" updated also marks the concrete service as updated.
		aliasKey := ConfigKey{
			Kind:      kind.ServiceEntry,
			Name:      alias.Hostname.String(),
			Namespace: alias.Namespace,
		}
		// Alias. We should mark all the concrete services as updated as well.
		if configsUpdated.Contains(aliasKey) {
			// We only have the hostname, but we need the namespace...
			for _, svc := range allServices {
				if svc.Hostname == concrete {
					configsUpdated.Insert(ConfigKey{
						Kind:      kind.ServiceEntry,
						Name:      concrete.String(),
						Namespace: svc.Attributes.Namespace,
					})
				}
			}
		}
	}
	// Sort aliases so order is deterministic.
	for _, v := range aliasesForService {
		slices.SortFunc(v, func(a, b NamespacedHostname) int {
			if r := strings.Compare(a.Namespace, b.Namespace); r != 0 {
				return r
			}
			return cmp.Compare(a.Hostname, b.Hostname)
		})
	}

	// Finally, we can traverse all services and update the ones that have aliases
	for i, s := range allServices {
		if aliases, f := aliasesForService[s.Hostname]; f {
			// This service has an alias; set it. We need to make a copy since the underlying Service is shared
			ss := s.ShallowCopy()
			ss.Attributes.Aliases = aliases
			allServices[i] = ss
		}
	}
}

// SortServicesByCreationTime sorts the list of services in ascending order by their creation time (if available).
func SortServicesByCreationTime(services []*Service) []*Service {
	slices.SortStableFunc(services, func(i, j *Service) int {
		if r := i.CreationTime.Compare(j.CreationTime); r != 0 {
			return r
		}
		// If creation time is the same, then behavior is nondeterministic. In this case, we can
		// pick an arbitrary but consistent ordering based on name and namespace, which is unique.
		// CreationTimestamp is stored in seconds, so this is not uncommon.
		if r := strings.Compare(i.Attributes.Name, j.Attributes.Name); r != 0 {
			return r
		}
		return strings.Compare(i.Attributes.Namespace, j.Attributes.Namespace)
	})
	return services
}

// Caches list of authentication policies
func (ps *PushContext) initAuthnPolicies(env *Environment) {
	ps.AuthnPolicies = initAuthenticationPolicies(env)
}

// Caches list of virtual services
func (ps *PushContext) initVirtualServices(env *Environment) {
	ps.virtualServiceIndex.exportedToNamespaceByGateway = map[types.NamespacedName][]*config.Config{}
	ps.virtualServiceIndex.privateByNamespaceAndGateway = map[types.NamespacedName][]*config.Config{}
	ps.virtualServiceIndex.publicByGateway = map[string][]*config.Config{}
	ps.virtualServiceIndex.referencedDestinations = map[string]sets.String{}
	ps.virtualServiceIndex.referencedWildcards = nil
	ps.virtualServiceIndex.hosts = map[types.NamespacedName][]host.Name{}

	if features.FilterGatewayClusterConfig {
		ps.virtualServiceIndex.destinationsByGateway = make(map[string]sets.String)
	}

	vservices := env.VirtualServiceController.MergedVirtualServices()

	totalVirtualServices.Record(float64(len(vservices)))

	for _, virtualService := range vservices {
		ns := virtualService.Namespace
		rule := virtualService.Spec.(*networking.VirtualService)
		ps.virtualServiceIndex.hosts[virtualService.NamespacedName()] = slices.Map(rule.Hosts, func(h string) host.Name { return host.Name(h) })
		gwNames := getGatewayNames(rule)
		exportToSet := ps.exportToDefaults.virtualService
		if len(virtualService.ExportTo) > 0 {
			exportToSet = virtualService.ExportTo
		}

		// if vs has exportTo ~ - i.e. not visible to anyone, ignore all exportTos
		// if vs has exportTo *, make public and ignore all other exportTos
		// virtualService.ExportTo will never have visibility.Private, it's converted in the controller into the private namespace name.
		if exportToSet.Contains(visibility.Public) {
			for _, gw := range gwNames {
				ps.virtualServiceIndex.publicByGateway[gw] = append(ps.virtualServiceIndex.publicByGateway[gw], virtualService.Config)
			}
		} else if !exportToSet.Contains(visibility.None) {
			// other namespaces
			for exportTo := range exportToSet {
				key := string(exportTo)
				if key == ns {
					// exportTo with same namespace is effectively private
					private := ps.virtualServiceIndex.privateByNamespaceAndGateway
					for _, gw := range gwNames {
						n := types.NamespacedName{Namespace: ns, Name: gw}
						private[n] = append(private[n], virtualService.Config)
					}
				} else {
					exported := ps.virtualServiceIndex.exportedToNamespaceByGateway
					for _, gw := range gwNames {
						n := types.NamespacedName{Namespace: key, Name: gw}
						exported[n] = append(exported[n], virtualService.Config)
					}
				}
			}
		}

		if features.FilterGatewayClusterConfig {
			for _, gw := range gwNames {
				if gw == constants.IstioMeshGateway {
					continue
				}
				if features.ScopeGatewayToNamespace {
					gatewayNamespace := ns
					if gwNs, _, found := strings.Cut(gw, "/"); found {
						gatewayNamespace = gwNs
					}
					for host := range virtualServiceDestinationsFilteredBySourceNamespace(rule, gatewayNamespace) {
						sets.InsertOrNew(ps.virtualServiceIndex.destinationsByGateway, gw, host)
					}
				} else {
					for host := range virtualServiceDestinations(rule) {
						sets.InsertOrNew(ps.virtualServiceIndex.destinationsByGateway, gw, host)
					}
				}

			}
		}

		// For mesh virtual services, build a map of host -> referenced destinations
		if features.EnableAmbientWaypoints && (len(rule.Gateways) == 0 || slices.Contains(rule.Gateways, constants.IstioMeshGateway)) {
			for dest := range virtualServiceDestinations(rule) {
				for _, rhost := range rule.Hosts {
					if _, f := ps.virtualServiceIndex.referencedDestinations[rhost]; !f {
						ps.virtualServiceIndex.referencedDestinations[rhost] = sets.New[string]()
						if host.Name(rhost).IsWildCarded() {
							ps.virtualServiceIndex.referencedWildcards = append(ps.virtualServiceIndex.referencedWildcards, rhost)
						}
					}
					ps.virtualServiceIndex.referencedDestinations[rhost].Insert(dest)
				}
			}
		}
	}
}

var meshGateways = []string{constants.IstioMeshGateway}

func getGatewayNames(vs *networking.VirtualService) []string {
	if len(vs.Gateways) == 0 {
		return meshGateways
	}
	res := make([]string, 0, len(vs.Gateways))
	res = append(res, vs.Gateways...)
	return res
}

func (ps *PushContext) initDefaultExportMaps() {
	ps.exportToDefaults.destinationRule = sets.New[visibility.Instance]()
	if ps.Mesh.DefaultDestinationRuleExportTo != nil {
		for _, e := range ps.Mesh.DefaultDestinationRuleExportTo {
			ps.exportToDefaults.destinationRule.Insert(visibility.Instance(e))
		}
	} else {
		// default to *
		ps.exportToDefaults.destinationRule.Insert(visibility.Public)
	}

	ps.exportToDefaults.service = sets.New[visibility.Instance]()
	if ps.Mesh.DefaultServiceExportTo != nil {
		for _, e := range ps.Mesh.DefaultServiceExportTo {
			ps.exportToDefaults.service.Insert(visibility.Instance(e))
		}
	} else {
		ps.exportToDefaults.service.Insert(visibility.Public)
	}

	ps.exportToDefaults.virtualService = sets.New[visibility.Instance]()
	if ps.Mesh.DefaultVirtualServiceExportTo != nil {
		for _, e := range ps.Mesh.DefaultVirtualServiceExportTo {
			ps.exportToDefaults.virtualService.Insert(visibility.Instance(e))
		}
	} else {
		ps.exportToDefaults.virtualService.Insert(visibility.Public)
	}
}

// initSidecarScopes synthesizes Sidecar CRDs into objects called
// SidecarScope.  The SidecarScope object is a semi-processed view of the
// service registry, and config state associated with the sidecar CRD. The
// scope contains a set of inbound and outbound listeners, services/configs
// per listener, etc. The sidecar scopes are precomputed based on the
// Sidecar API objects in each namespace. If there is no sidecar api object
// for a namespace, a default sidecarscope is assigned to the namespace
// which enables connectivity to all services in the mesh.
//
// When proxies connect to Pilot, we identify the sidecar scope associated
// with the proxy and derive listeners/routes/clusters based on the sidecar
// scope.
func (ps *PushContext) initSidecarScopes(env *Environment) {
	sidecarConfigs := orderSidecarConfigs(env.List(gvk.Sidecar, NamespaceAll))
	// The oldest selectorless Sidecar in each namespace is its default.
	defaults := make(map[string]*config.Config)
	for i := range sidecarConfigs {
		if sidecarConfigs[i].Spec.(*networking.Sidecar).WorkloadSelector != nil {
			continue
		}
		if _, found := defaults[sidecarConfigs[i].Namespace]; !found {
			defaults[sidecarConfigs[i].Namespace] = &sidecarConfigs[i]
		}
	}

	ps.sidecarIndex.meshRootSidecarConfig = defaults[ps.Mesh.RootNamespace]
	ps.sidecarIndex.sidecarsByNamespace = make(map[string][]*SidecarScope)
	ps.convertSidecarScopes(sidecarConfigs, defaults)
}

// IsRootDefaultSidecar reports whether conf is the mesh root namespace's selectorless default Sidecar.
func (ps *PushContext) IsRootDefaultSidecar(conf ConfigKey) bool {
	if conf.Kind != kind.Sidecar || ps == nil || ps.sidecarIndex.meshRootSidecarConfig == nil {
		return false
	}
	root := ps.sidecarIndex.meshRootSidecarConfig
	return conf.Namespace == root.Namespace && conf.Name == root.Name
}

func orderSidecarConfigs(rawSidecarConfigs []config.Config) []config.Config {
	sortConfigByCreationTime(rawSidecarConfigs)

	sidecarConfigs := make([]config.Config, 0, len(rawSidecarConfigs))
	for _, sidecarConfig := range rawSidecarConfigs {
		sidecar := sidecarConfig.Spec.(*networking.Sidecar)
		// sidecars with selector take preference
		if sidecar.WorkloadSelector != nil {
			sidecarConfigs = append(sidecarConfigs, sidecarConfig)
		}
	}
	for _, sidecarConfig := range rawSidecarConfigs {
		sidecar := sidecarConfig.Spec.(*networking.Sidecar)
		// sidecars without selector placed behind
		if sidecar.WorkloadSelector == nil {
			sidecarConfigs = append(sidecarConfigs, sidecarConfig)
		}
	}
	return sidecarConfigs
}

// defaultSidecarConfig returns the selectorless Sidecar that applies to a namespace, or nil if there is none.
// The configs must all be from that namespace and ordered by orderSidecarConfigs.
func defaultSidecarConfig(ordered []config.Config) *config.Config {
	for i := range ordered {
		if ordered[i].Spec.(*networking.Sidecar).WorkloadSelector == nil {
			return &ordered[i]
		}
	}
	return nil
}

// sidecarConfigChanged reports whether a namespace's default Sidecar was added, removed, replaced or updated.
func sidecarConfigChanged(prev, cur *config.Config, changed sets.Set[types.NamespacedName]) bool {
	if prev == nil || cur == nil {
		return prev != cur
	}
	return prev.Name != cur.Name || changed.Contains(cur.NamespacedName()) ||
		!proto.Equal(prev.Spec.(*networking.Sidecar), cur.Spec.(*networking.Sidecar))
}

func (ps *PushContext) updateSidecarScopes(env *Environment, oldPushContext *PushContext, changed sets.Set[types.NamespacedName]) {
	changedNamespaces := sets.New[string]()
	for ck := range changed {
		changedNamespaces.Insert(ck.Namespace)
	}

	inheritEnabled := features.SidecarInheritEnabled()
	// Scopes in every namespace can inherit from the root default, so rebuild all of them if it changed. Check
	// before converting any namespace, since conversion reads the root default. The loop below must reuse this
	// listing: a second one could see a newer root default without rebuilding the scopes that inherit from it.
	var rootSidecarConfigs []config.Config
	if inheritEnabled && changedNamespaces.Contains(ps.Mesh.RootNamespace) {
		rootSidecarConfigs = orderSidecarConfigs(env.List(gvk.Sidecar, ps.Mesh.RootNamespace))
		root := defaultSidecarConfig(rootSidecarConfigs)
		if sidecarConfigChanged(oldPushContext.sidecarIndex.meshRootSidecarConfig, root, changed) {
			ps.initSidecarScopes(env)
			return
		}
	}

	if len(oldPushContext.sidecarIndex.sidecarsByNamespace) > 0 {
		ps.sidecarIndex.sidecarsByNamespace = maps.Clone(oldPushContext.sidecarIndex.sidecarsByNamespace)
	}
	ps.sidecarIndex.meshRootSidecarConfig = oldPushContext.sidecarIndex.meshRootSidecarConfig

	rootNSChanged := false
	for ns := range changedNamespaces {
		var sidecarConfigs []config.Config
		if inheritEnabled && ns == ps.Mesh.RootNamespace {
			sidecarConfigs = rootSidecarConfigs
		} else {
			sidecarConfigs = orderSidecarConfigs(env.List(gvk.Sidecar, ns))
		}
		if len(sidecarConfigs) == 0 {
			delete(ps.sidecarIndex.sidecarsByNamespace, ns)
			if ns == ps.Mesh.RootNamespace && ps.sidecarIndex.meshRootSidecarConfig != nil {
				ps.sidecarIndex.meshRootSidecarConfig = nil
				rootNSChanged = true
			}
			continue
		}

		nsDefault := defaultSidecarConfig(sidecarConfigs)
		if ns == ps.Mesh.RootNamespace {
			rootNSChanged = sidecarConfigChanged(oldPushContext.sidecarIndex.meshRootSidecarConfig, nsDefault, changed)
			ps.sidecarIndex.meshRootSidecarConfig = nsDefault
		}

		prevNs := oldPushContext.sidecarIndex.sidecarsByNamespace[ns]
		prevByName := make(map[string]*SidecarScope, len(prevNs))
		prevDefault := ""
		for _, sc := range prevNs {
			prevByName[sc.Name] = sc
			if prevDefault == "" && sc.Sidecar.GetWorkloadSelector() == nil {
				prevDefault = sc.Name
			}
		}
		// Scopes that inherit from the namespace default also depend on its name, so they cannot be reused if a
		// different Sidecar became the default, even one with the same spec.
		defaultChanged := false
		if inheritEnabled {
			if nsDefault == nil {
				defaultChanged = prevDefault != ""
			} else {
				defaultChanged = prevDefault != nsDefault.Name || changed.Contains(nsDefault.NamespacedName())
			}
		}

		scopes := make([]*SidecarScope, len(sidecarConfigs))
		var toConvert []config.Config
		var toConvertIdx []int
		for i, sidecarConfig := range sidecarConfigs {
			if !defaultChanged && !changed.Contains(sidecarConfig.NamespacedName()) {
				// The store may already hold a newer spec whose event is still pending. Ordering above uses that
				// spec, so a scope is reused only if it was built from the same spec, including inherited fields.
				if prev, ok := prevByName[sidecarConfig.Name]; ok {
					if spec, _ := ps.effectiveSidecar(&sidecarConfigs[i], nsDefault); proto.Equal(prev.Sidecar, spec) {
						// Reused scopes intentionally keep their old Version, matching pushes that share the full index.
						scopes[i] = prev
						continue
					}
				}
			}
			toConvert = append(toConvert, sidecarConfig)
			toConvertIdx = append(toConvertIdx, i)
		}

		if len(toConvert) > 0 {
			converted := ps.convertSidecarConfigSlice(toConvert, map[string]*config.Config{ns: nsDefault})
			for j, idx := range toConvertIdx {
				scopes[idx] = converted[j]
			}
		}
		ps.sidecarIndex.sidecarsByNamespace[ns] = scopes
	}

	oldPushContext.sidecarIndex.derivedSidecarMutex.RLock()
	// Safe to clone unconditionally: doGetSidecarScope prefers meshRootSidecarsByNamespace whenever a root
	// config exists, and cached defaults stay valid if the root default is removed since services did not change.
	if len(oldPushContext.sidecarIndex.defaultSidecarsByNamespace) > 0 {
		ps.sidecarIndex.defaultSidecarsByNamespace = maps.Clone(oldPushContext.sidecarIndex.defaultSidecarsByNamespace)
	}
	if len(oldPushContext.sidecarIndex.sidecarsForGatewaysByGatewayScope) > 0 {
		ps.sidecarIndex.sidecarsForGatewaysByGatewayScope = maps.Clone(oldPushContext.sidecarIndex.sidecarsForGatewaysByGatewayScope)
	}
	if !rootNSChanged && len(oldPushContext.sidecarIndex.meshRootSidecarsByNamespace) > 0 {
		ps.sidecarIndex.meshRootSidecarsByNamespace = maps.Clone(oldPushContext.sidecarIndex.meshRootSidecarsByNamespace)
	}
	oldPushContext.sidecarIndex.derivedSidecarMutex.RUnlock()
}

func (ps *PushContext) convertSidecarScopes(sidecarConfigs []config.Config, defaults map[string]*config.Config) {
	if len(sidecarConfigs) == 0 {
		return
	}
	for _, sc := range ps.convertSidecarConfigSlice(sidecarConfigs, defaults) {
		ps.sidecarIndex.sidecarsByNamespace[sc.Namespace] = append(ps.sidecarIndex.sidecarsByNamespace[sc.Namespace], sc)
	}
}

func (ps *PushContext) convertSidecarConfigSlice(sidecarConfigs []config.Config, defaults map[string]*config.Config) []*SidecarScope {
	if features.ConvertSidecarScopeConcurrency > 1 && len(sidecarConfigs) > 1 {
		return ps.concurrentConvertToSidecarScope(sidecarConfigs, defaults)
	}
	scopes := make([]*SidecarScope, len(sidecarConfigs))
	for i := range sidecarConfigs {
		scopes[i] = ps.scopeForSidecar(&sidecarConfigs[i], defaults[sidecarConfigs[i].Namespace])
	}
	return scopes
}

func (ps *PushContext) concurrentConvertToSidecarScope(sidecarConfigs []config.Config, defaults map[string]*config.Config) []*SidecarScope {
	type taskItem struct {
		idx int
		cfg config.Config
	}

	var wg sync.WaitGroup
	taskItems := make(chan taskItem)
	sidecarScopes := make([]*SidecarScope, len(sidecarConfigs))
	for i := 0; i < features.ConvertSidecarScopeConcurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				item, ok := <-taskItems
				if !ok {
					break
				}
				sc := ps.scopeForSidecar(&item.cfg, defaults[item.cfg.Namespace])
				sidecarScopes[item.idx] = sc
			}
		}()
	}

	// note: sidecarScopes order matters and needs to be kept in the same order as sidecarConfigs.
	// The order indicates priority, see getSidecarScope.
	for idx, cfg := range sidecarConfigs {
		taskItems <- taskItem{idx: idx, cfg: cfg}
	}

	close(taskItems)
	wg.Wait()

	return sidecarScopes
}

// Split out of DestinationRule expensive conversions - once per push.
func (ps *PushContext) initDestinationRules(env *Environment) {
	configs := env.List(gvk.DestinationRule, NamespaceAll)

	// values returned from ConfigStore.List are immutable.
	// Therefore, we make a copy
	destRules := make([]config.Config, len(configs))
	for i := range destRules {
		destRules[i] = configs[i]
	}

	ps.setDestinationRules(destRules)
}

func newConsolidatedDestRules() *consolidatedDestRules {
	return &consolidatedDestRules{
		specificDestRules: map[host.Name][]*ConsolidatedDestRule{},
		wildcardDestRules: map[host.Name][]*ConsolidatedDestRule{},
	}
}

// Testing Only. This allows tests to inject a config without having the mock.
func (ps *PushContext) SetDestinationRulesForTesting(configs []config.Config) {
	ps.setDestinationRules(configs)
}

// sortConfigBySelectorAndCreationTime sorts the list of config objects based on priority and creation time.
func sortConfigBySelectorAndCreationTime(configs []config.Config) []config.Config {
	return slices.SortFunc(configs, func(a, b config.Config) int {
		// check if one of the configs has workload selector
		idr := a.Spec.(*networking.DestinationRule)
		jdr := b.Spec.(*networking.DestinationRule)
		if idr.GetWorkloadSelector() != nil && jdr.GetWorkloadSelector() == nil {
			return -1
		}
		if idr.GetWorkloadSelector() == nil && jdr.GetWorkloadSelector() != nil {
			return +1
		}

		// If priority is the same or neither has priority, fallback to creation time ordering
		if r := a.CreationTimestamp.Compare(b.CreationTimestamp); r != 0 {
			return r
		}
		if r := strings.Compare(a.Name, b.Name); r != 0 {
			return r
		}
		return strings.Compare(a.Namespace, b.Namespace)
	})
}

// setDestinationRules updates internal structures using a set of configs.
// Split out of DestinationRule expensive conversions, computed once per push.
// This will not work properly for Sidecars, which will precompute their
// destination rules on init.
func (ps *PushContext) setDestinationRules(configs []config.Config) {
	// Sort by time first. So if two destination rule have top level traffic policies
	// we take the first one.
	sortConfigBySelectorAndCreationTime(configs)
	namespaceLocalDestRules := make(map[string]*consolidatedDestRules)
	exportedDestRulesByNamespace := make(map[string]*consolidatedDestRules)
	rootNamespaceLocalDestRules := newConsolidatedDestRules()
	var passthroughHosts []host.Name
	hosts := make(map[types.NamespacedName]host.Name, len(configs))

	for i := range configs {
		rule := configs[i].Spec.(*networking.DestinationRule)

		rule.Host = string(ResolveShortnameToFQDN(rule.Host, configs[i].Meta))
		hosts[configs[i].NamespacedName()] = host.Name(rule.Host)
		if hasPassthroughLoadBalancer(rule) {
			passthroughHosts = append(passthroughHosts, host.Name(rule.Host))
		}
		var exportToSet sets.Set[visibility.Instance]

		// destination rules with workloadSelector should not be exported to other namespaces
		if rule.GetWorkloadSelector() == nil {
			exportToSet = sets.NewWithLength[visibility.Instance](len(rule.ExportTo))
			for _, e := range rule.ExportTo {
				exportToSet.Insert(visibility.Instance(e))
			}
		} else {
			exportToSet = sets.New(visibility.Private)
		}

		// add only if the dest rule is exported with . or * or explicit exportTo containing this namespace
		// The global exportTo doesn't matter here (its either . or * - both of which are applicable here)
		if exportToSet.IsEmpty() || exportToSet.Contains(visibility.Public) || exportToSet.Contains(visibility.Private) ||
			exportToSet.Contains(visibility.Instance(configs[i].Namespace)) {
			// Store in an index for the config's namespace
			// a proxy from this namespace will first look here for the destination rule for a given service
			// This pool consists of both public/private destination rules.
			if _, exist := namespaceLocalDestRules[configs[i].Namespace]; !exist {
				namespaceLocalDestRules[configs[i].Namespace] = newConsolidatedDestRules()
			}
			// Merge this destination rule with any public/private dest rules for same host in the same namespace
			// If there are no duplicates, the dest rule will be added to the list
			ps.mergeDestinationRule(namespaceLocalDestRules[configs[i].Namespace], configs[i], exportToSet)
		}

		isPrivateOnly := false
		// No exportTo in destinationRule. Use the global default
		// We only honor . and *
		if exportToSet.IsEmpty() && ps.exportToDefaults.destinationRule.Contains(visibility.Private) {
			isPrivateOnly = true
		} else if exportToSet.Len() == 1 && (exportToSet.Contains(visibility.Private) || exportToSet.Contains(visibility.Instance(configs[i].Namespace))) {
			isPrivateOnly = true
		}

		if !isPrivateOnly {
			if _, exist := exportedDestRulesByNamespace[configs[i].Namespace]; !exist {
				exportedDestRulesByNamespace[configs[i].Namespace] = newConsolidatedDestRules()
			}
			// Merge this destination rule with any other exported dest rule for the same host in the same namespace
			// If there are no duplicates, the dest rule will be added to the list
			ps.mergeDestinationRule(exportedDestRulesByNamespace[configs[i].Namespace], configs[i], exportToSet)
		} else if configs[i].Namespace == ps.Mesh.RootNamespace {
			// Keep track of private root namespace destination rules
			ps.mergeDestinationRule(rootNamespaceLocalDestRules, configs[i], exportToSet)
		}
	}

	ps.destinationRuleIndex.namespaceLocal = namespaceLocalDestRules
	ps.destinationRuleIndex.exportedByNamespace = exportedDestRulesByNamespace
	ps.destinationRuleIndex.rootNamespaceLocal = rootNamespaceLocalDestRules
	ps.destinationRuleIndex.passthroughHosts = passthroughHosts
	ps.destinationRuleIndex.hosts = hosts
}

// hasPassthroughLoadBalancer mirrors the traffic policies cluster building passes to BestEffortInferServiceMTLSMode.
func hasPassthroughLoadBalancer(rule *networking.DestinationRule) bool {
	if rule.GetTrafficPolicy().GetLoadBalancer().GetSimple() == networking.LoadBalancerSettings_PASSTHROUGH {
		return true
	}
	for _, subset := range rule.GetSubsets() {
		if subset.GetTrafficPolicy().GetLoadBalancer().GetSimple() == networking.LoadBalancerSettings_PASSTHROUGH {
			return true
		}
	}
	return false
}

// HasPassthroughDestinationRule reports whether any DestinationRule for the hostname uses a PASSTHROUGH load balancer.
func (ps *PushContext) HasPassthroughDestinationRule(hostname host.Name) bool {
	return slices.ContainsFunc(ps.destinationRuleIndex.passthroughHosts, hostname.SubsetOf)
}

// pre computes all AuthorizationPolicies per namespace
func (ps *PushContext) initAuthorizationPolicies(env *Environment) {
	ps.AuthzPolicies = GetAuthorizationPolicies(env)
}

func (ps *PushContext) initTelemetry(env *Environment) {
	ps.Telemetry = getTelemetries(env)
}

func (ps *PushContext) initProxyConfigs(env *Environment) {
	ps.ProxyConfigs = GetProxyConfigs(env.ConfigStore, env.Mesh())
}

func (ps *PushContext) initTrafficExtensions(env *Environment) {
	extensionfilters := env.List(gvk.TrafficExtension, NamespaceAll)

	sortConfigByCreationTime(extensionfilters)
	ps.trafficExtensionsByNamespace = map[string][]*TrafficExtensionWrapper{}
	for _, filter := range extensionfilters {
		if filterWrapper := convertToTrafficExtensionWrapper(filter); filterWrapper != nil {
			ps.trafficExtensionsByNamespace[filter.Namespace] = append(ps.trafficExtensionsByNamespace[filter.Namespace], filterWrapper)
		}
	}
}

// sortByPriority sorts a map of slices by priority (highest first).
func sortByPriority(items map[extensions.TrafficExtension_ExecutionPhase][]*TrafficExtensionWrapper) {
	for phase, slice := range items {
		sort.SliceStable(slice, func(i, j int) bool {
			iPriority := int32(math.MinInt32)
			if prio := slice[i].Priority; prio != nil {
				iPriority = prio.Value
			}
			jPriority := int32(math.MinInt32)
			if prio := slice[j].Priority; prio != nil {
				jPriority = prio.Value
			}
			return iPriority > jPriority
		})
		items[phase] = slice
	}
}

// TrafficExtensions return the TrafficExtensionWrappers of a proxy.
// For most proxy types, we include only the root namespace and same-namespace objects.
// However, waypoints allow cross-namespace access based on attached Service objects.
// In this case, include all referenced services in the selection criteria
func (ps *PushContext) TrafficExtensions(proxy *Proxy) map[extensions.TrafficExtension_ExecutionPhase][]*TrafficExtensionWrapper {
	listenerInfo := ListenerInfo{}
	if proxy.IsWaypointProxy() {
		servicesInfo := ps.ServicesForWaypoint(WaypointKeyForProxy(proxy))
		for _, si := range servicesInfo {
			s := si.Service
			svc, exist := ps.ServiceIndex.HostnameAndNamespace[host.Name(s.Hostname)][s.Namespace]
			if !exist {
				log.Warnf("cannot find waypoint service in serviceindex, namespace/hostname: %s/%s", s.Namespace, s.Hostname)
				continue
			}
			listenerInfo = listenerInfo.WithService(svc)
		}
	}
	return ps.TrafficExtensionsByListenerInfo(proxy, listenerInfo, FilterChainTypeAny)
}

func (ps *PushContext) TrafficExtensionsByName(proxy *Proxy, names []types.NamespacedName) []*TrafficExtensionWrapper {
	res := make([]*TrafficExtensionWrapper, 0, len(names))
	// With more plumbing, there is probably a better way of doing this.
	allowedNamespaces := sets.New(proxy.ConfigNamespace, ps.Mesh.RootNamespace)
	// We allow cross namespace for waypoints
	if proxy.IsWaypointProxy() {
		for _, si := range ps.ServicesForWaypoint(WaypointKeyForProxy(proxy)) {
			allowedNamespaces.Insert(si.GetNamespace())
		}
	}

	for _, n := range names {
		if !allowedNamespaces.Contains(n.Namespace) {
			log.Warnf("proxy requested invalid TrafficExtension configuration: %v", n)
			continue
		}
		for _, filter := range ps.trafficExtensionsByNamespace[n.Namespace] {
			if filter.Name == n.Name {
				res = append(res, filter)
				break
			}
		}
	}
	return res
}

// TrafficExtensionsByListenerInfo return the TrafficExtensionWrappers which are matched with TrafficSelector in the given proxy.
func (ps *PushContext) TrafficExtensionsByListenerInfo(proxy *Proxy, info ListenerInfo,
	chainType FilterChainType,
) map[extensions.TrafficExtension_ExecutionPhase][]*TrafficExtensionWrapper {
	matchedFilters := make(map[extensions.TrafficExtension_ExecutionPhase][]*TrafficExtensionWrapper)
	lookupInNamespaces := []string{proxy.ConfigNamespace, ps.Mesh.RootNamespace}
	for i := range info.Services {
		lookupInNamespaces = append(lookupInNamespaces, info.Services[i].NamespacedName().Namespace)
	}
	selectionOpts := PolicyMatcherForProxy(proxy).WithServices(info.Services).WithRootNamespace(ps.Mesh.GetRootNamespace())
	for _, ns := range slices.FilterDuplicates(lookupInNamespaces) {
		if trafficExtensions, ok := ps.trafficExtensionsByNamespace[ns]; ok {
			for _, filter := range trafficExtensions {
				if filter.MatchType(chainType) && filter.MatchListener(selectionOpts, info) {
					matchedFilters[filter.Phase] = append(matchedFilters[filter.Phase], filter)
				}
			}
		}
	}

	sortByPriority(matchedFilters)
	return matchedFilters
}

// pre computes envoy filters per namespace. For incremental updates, it returns the union of the old and new
// xDS impacts of each changed filter.
func (ps *PushContext) initEnvoyFilters(
	env *Environment,
	changed sets.Set[types.NamespacedName],
	previousIndex map[string][]*EnvoyFilterWrapper,
) map[ConfigKey]envoyFilterTypeImpacts {
	if changed == nil || previousIndex == nil {
		envoyFilterConfigs := env.List(gvk.EnvoyFilter, NamespaceAll)
		for _, envoyFilterConfig := range envoyFilterConfigs {
			efw := convertToEnvoyFilterWrapper(&envoyFilterConfig)
			ps.envoyFiltersByNamespace[envoyFilterConfig.Namespace] = append(ps.envoyFiltersByNamespace[envoyFilterConfig.Namespace], efw)
		}

		// sorting each namespace should be less expensive than sorting the entire list together
		for _, filters := range ps.envoyFiltersByNamespace {
			sortEnvoyFilters(filters)
		}
		return nil
	}

	changedByNamespace := map[string][]string{}
	for ck := range changed {
		changedByNamespace[ck.Namespace] = append(changedByNamespace[ck.Namespace], ck.Name)
	}

	ps.envoyFiltersByNamespace = maps.Clone(previousIndex)
	impacts := make(map[ConfigKey]envoyFilterTypeImpacts, len(changed))

	for ns, names := range changedByNamespace {
		// Only changed filters are read from the store. Unchanged filters keep their previous wrapper, even if the
		// store already reflects a pending update or deletion, until their own event arrives. This keeps the
		// old and new indexes differing only by changed keys, so recorded push impacts cover every change.
		efws := make([]*EnvoyFilterWrapper, 0, len(previousIndex[ns])+len(names))
		for _, efw := range previousIndex[ns] {
			if changed.Contains(types.NamespacedName{Namespace: ns, Name: efw.Name}) {
				impacts[ConfigKey{Kind: kind.EnvoyFilter, Name: efw.Name, Namespace: ns}] = efw.impacts
				continue
			}
			efws = append(efws, efw)
		}
		for _, name := range names {
			key := ConfigKey{Kind: kind.EnvoyFilter, Name: name, Namespace: ns}
			// Record every changed key, even if absent from both indexes, so it does not fall back to a full push.
			imp := impacts[key]
			if cfg := env.ConfigStore.Get(gvk.EnvoyFilter, name, ns); cfg != nil {
				efw := convertToEnvoyFilterWrapper(cfg)
				efws = append(efws, efw)
				imp = imp.merge(efw.impacts)
			}
			impacts[key] = imp
		}
		if len(efws) == 0 {
			delete(ps.envoyFiltersByNamespace, ns)
			continue
		}

		sortEnvoyFilters(efws)
		ps.envoyFiltersByNamespace[ns] = efws
	}
	return impacts
}

func sortEnvoyFilters(filters []*EnvoyFilterWrapper) {
	slices.SortFunc(filters, func(a, b *EnvoyFilterWrapper) int {
		if c := cmp.Compare(a.Priority, b.Priority); c != 0 {
			return c
		}
		if c := a.creationTime.Compare(b.creationTime); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
}

type MergedEnvoyFilterWrapper struct {
	Patches map[networking.EnvoyFilter_ApplyTo][]*EnvoyFilterConfigPatchWrapper

	ReferencedNamespacedServices sets.Set[NamespacedHostname]
	ReferencedServices           sets.String
}

// EnvoyFilters return the merged EnvoyFilterWrapper of a proxy
func (ps *PushContext) EnvoyFilters(proxy *Proxy) *MergedEnvoyFilterWrapper {
	var matchedEnvoyFilters []*EnvoyFilterWrapper
	// EnvoyFilters supports inheritance (global ones plus namespace local ones).
	// First get all the filter configs from the config root namespace
	// and then add the ones from proxy's own namespace
	if ps.Mesh.RootNamespace != "" {
		matchedEnvoyFilters = ps.getMatchedEnvoyFilters(proxy, ps.Mesh.RootNamespace)
	}

	// To prevent duplicate envoyfilters in case root namespace equals proxy's namespace
	if proxy.ConfigNamespace != ps.Mesh.RootNamespace {
		matched := ps.getMatchedEnvoyFilters(proxy, proxy.ConfigNamespace)
		matchedEnvoyFilters = append(matchedEnvoyFilters, matched...)
	}

	sort.Slice(matchedEnvoyFilters, func(i, j int) bool {
		ifilter := matchedEnvoyFilters[i]
		jfilter := matchedEnvoyFilters[j]
		if ifilter.Priority != jfilter.Priority {
			return ifilter.Priority < jfilter.Priority
		}
		// Prefer root namespace filters over non-root namespace filters.
		if ifilter.Namespace != jfilter.Namespace &&
			(ifilter.Namespace == ps.Mesh.RootNamespace || jfilter.Namespace == ps.Mesh.RootNamespace) {
			return ifilter.Namespace == ps.Mesh.RootNamespace
		}
		if ifilter.creationTime != jfilter.creationTime {
			return ifilter.creationTime.Before(jfilter.creationTime)
		}
		in := ifilter.Name + "." + ifilter.Namespace
		jn := jfilter.Name + "." + jfilter.Namespace
		return in < jn
	})
	var out *MergedEnvoyFilterWrapper
	if len(matchedEnvoyFilters) > 0 {
		out = &MergedEnvoyFilterWrapper{
			ReferencedNamespacedServices: sets.New[NamespacedHostname](),
			ReferencedServices:           sets.New[string](),
			// no need populate workloadSelector, as it is not used later.
			Patches: make(map[networking.EnvoyFilter_ApplyTo][]*EnvoyFilterConfigPatchWrapper),
		}
		// merge EnvoyFilterWrapper
		for _, efw := range matchedEnvoyFilters {
			out.ReferencedNamespacedServices.Merge(efw.ReferencedNamespacedServices)
			out.ReferencedServices.Merge(efw.ReferencedServices)
			for applyTo, cps := range efw.Patches {
				for _, cp := range cps {
					if proxyMatch(proxy, cp) {
						out.Patches[applyTo] = append(out.Patches[applyTo], cp)
					}
				}
			}
		}
	}

	return out
}

// if there is no workload selector, the config applies to all workloads
// if there is a workload selector, check for matching workload labels
func (ps *PushContext) getMatchedEnvoyFilters(proxy *Proxy, namespaces string) []*EnvoyFilterWrapper {
	matchedEnvoyFilters := make([]*EnvoyFilterWrapper, 0)
	matcher := PolicyMatcherForProxy(proxy).WithRootNamespace(ps.Mesh.GetRootNamespace())
	for _, efw := range ps.envoyFiltersByNamespace[namespaces] {
		if matcher.ShouldAttachPolicy(gvk.EnvoyFilter, efw.NamespacedName(), efw) {
			matchedEnvoyFilters = append(matchedEnvoyFilters, efw)
		}
	}
	return matchedEnvoyFilters
}

// HasEnvoyFilters checks if an EnvoyFilter exists with the given name at the given namespace.
func (ps *PushContext) HasEnvoyFilters(name, namespace string) bool {
	for _, efw := range ps.envoyFiltersByNamespace[namespace] {
		if efw.Name == name {
			return true
		}
	}
	return false
}

// pre computes gateways per namespace
func (ps *PushContext) initGateways(env *Environment) {
	gatewayConfigs := env.List(gvk.Gateway, NamespaceAll)

	sortConfigByCreationTime(gatewayConfigs)

	if features.ScopeGatewayToNamespace {
		ps.gatewayIndex.namespace = make(map[string][]config.Config)
		for _, gatewayConfig := range gatewayConfigs {
			if _, exists := ps.gatewayIndex.namespace[gatewayConfig.Namespace]; !exists {
				ps.gatewayIndex.namespace[gatewayConfig.Namespace] = make([]config.Config, 0)
			}
			ps.gatewayIndex.namespace[gatewayConfig.Namespace] = append(ps.gatewayIndex.namespace[gatewayConfig.Namespace], gatewayConfig)
		}
	} else {
		ps.gatewayIndex.all = gatewayConfigs
	}
}

// kubernetesGatewayParent returns the Kubernetes Gateway parent for a given
// Istio Gateway config, and a boolean representing whether a parentGateway exists.
func kubernetesGatewayParent(gatewayConfig config.Config) (types.NamespacedName, bool) {
	if parent := gatewayConfig.Annotations[constants.InternalGatewayParent]; parent != "" {
		namespace, name, found := strings.Cut(parent, "/")
		if found && namespace != "" && name != "" {
			return types.NamespacedName{Namespace: namespace, Name: name}, true
		}
	}
	for parent := range strings.SplitSeq(gatewayConfig.Annotations[constants.InternalParentNames], ",") {
		encoded, found := strings.CutPrefix(parent, gvk.KubernetesGateway.Kind+"/")
		if !found {
			continue
		}
		namespaceSeparator := strings.LastIndexByte(encoded, '.')
		if namespaceSeparator < 0 {
			continue
		}
		nameAndSection, namespace := encoded[:namespaceSeparator], encoded[namespaceSeparator+1:]
		name, _, _ := strings.Cut(nameAndSection, "/")
		return types.NamespacedName{Namespace: namespace, Name: name}, true
	}
	return types.NamespacedName{}, false
}

func (ps *PushContext) initAmbient(env *Environment) {
	ps.ambientIndex = env
}

// InternalGatewayServiceAnnotation represents the hostname of the service a gateway will use. This is
// only used internally to transfer information from the Kubernetes Gateway API to the Istio Gateway API
// which does not have a field to represent this.
// The format is a comma separated list of hostnames. For example, "ingress.istio-system.svc.cluster.local,ingress.example.com"
// The Gateway will apply to all ServiceInstances of these services, *in the same namespace as the Gateway*.
const InternalGatewayServiceAnnotation = "internal.istio.io/gateway-service"

type gatewayWithInstances struct {
	gateway config.Config
	// If true, ports that are not present in any instance will be used directly (without targetPort translation)
	// This supports the legacy behavior of selecting gateways by pod label selector
	legacyGatewaySelector bool
	instances             []ServiceTarget
	clientCertificateRef  string
}

func (ps *PushContext) mergeGateways(proxy *Proxy) *MergedGateway {
	gatewayInstances := make([]gatewayWithInstances, 0)

	var configs []config.Config
	if features.ScopeGatewayToNamespace {
		configs = ps.gatewayIndex.namespace[proxy.ConfigNamespace]
	} else {
		configs = ps.gatewayIndex.all
	}

	for _, cfg := range configs {
		var clientCertificateRef string
		parentGateway, ok := kubernetesGatewayParent(cfg)
		if ok {
			clientCertificateRef = ps.GatewayAPIController.GetGatewayBackendClientCredentialName(parentGateway)
		}
		gw := cfg.Spec.(*networking.Gateway)
		if gwsvcstr, f := cfg.Annotations[InternalGatewayServiceAnnotation]; f {
			gwsvcs := strings.Split(gwsvcstr, ",")
			known := sets.New(gwsvcs...)
			cfgNamespace := ptr.NonEmptyOrDefault(cfg.Annotations[constants.InternalParentNamespace], cfg.Namespace)
			matchingInstances := make([]ServiceTarget, 0, len(proxy.ServiceTargets))
			for _, si := range proxy.ServiceTargets {
				if _, f := known[string(si.Service.Hostname)]; f && si.Service.Attributes.Namespace == cfgNamespace {
					matchingInstances = append(matchingInstances, si)
				}
			}
			// Only if we have a matching instance should we apply the configuration
			if len(matchingInstances) > 0 {
				gatewayInstances = append(gatewayInstances, gatewayWithInstances{cfg, false, matchingInstances, clientCertificateRef})
			}
		} else if gw.GetSelector() == nil {
			// no selector. Applies to all workloads asking for the gateway
			gatewayInstances = append(gatewayInstances, gatewayWithInstances{cfg, true, proxy.ServiceTargets, clientCertificateRef})
		} else {
			gatewaySelector := labels.Instance(gw.GetSelector())
			if gatewaySelector.SubsetOf(proxy.Labels) {
				gatewayInstances = append(gatewayInstances, gatewayWithInstances{cfg, true, proxy.ServiceTargets, clientCertificateRef})
			}
		}
	}

	if len(gatewayInstances) == 0 {
		return nil
	}

	if features.EnableStrictGatewayMerging {
		gatewayInstances = filterStrictGatewayMerging(gatewayInstances)
		if len(gatewayInstances) == 0 {
			return nil
		}
	}

	return mergeGateways(gatewayInstances, proxy, ps)
}

// isGatewayAPIGateway reports whether the config is an Istio Gateway synthesized from a Kubernetes Gateway API Gateway.
// The annotation alone is not trusted: annotations can be set by users on resources read from the CRD store, so we
// additionally require the in-memory provenance marker which only Istio's own controllers set.
func isGatewayAPIGateway(cfg config.Config) bool {
	return cfg.Synthesized && cfg.Annotations[constants.InternalGatewaySemantics] == constants.GatewaySemanticsGateway
}

// filterStrictGatewayMerging filters gateway instances when strict gateway merging is enabled.
// When managed GatewayAPI gateways are present, Istio gateways from different namespaces are excluded
// to prevent cross-namespace credential leaking.
func filterStrictGatewayMerging(instances []gatewayWithInstances) []gatewayWithInstances {
	managedGWAPINamespaces := sets.New[string]()
	for _, gwi := range instances {
		cfg := gwi.gateway
		if isGatewayAPIGateway(cfg) && cfg.Annotations[constants.InternalServiceAccount] != "" {
			// A ListenerSet's listeners are generated in the ListenerSet's namespace, but belong to the parent Gateway.
			managedGWAPINamespaces.Insert(ptr.NonEmptyOrDefault(cfg.Annotations[constants.InternalParentNamespace], cfg.Namespace))
		}
	}

	if managedGWAPINamespaces.Len() == 0 {
		return instances
	}

	if managedGWAPINamespaces.Len() > 1 {
		log.Warnf("strict gateway merging: multiple managed GatewayAPI gateway namespaces: %v", managedGWAPINamespaces)
	}

	filtered := make([]gatewayWithInstances, 0, len(instances))
	for _, gwi := range instances {
		cfg := gwi.gateway
		isGWAPI := isGatewayAPIGateway(cfg)
		if isGWAPI || managedGWAPINamespaces.Contains(cfg.Namespace) {
			filtered = append(filtered, gwi)
		} else {
			gatewayName := cfg.Namespace + "/" + cfg.Name
			log.Infof("strict gateway merging: skipping gateway %s not in managed GatewayAPI namespace", gatewayName)
			RecordRejectedConfig(gatewayName)
		}
	}
	return filtered
}

func (ps *PushContext) NetworkManager() *NetworkManager {
	return ps.networkMgr
}

// AllInstancesSupportHBONE checks whether all instances of a service support HBONE. This is used in cases where we need
// to decide if we are always going to send HBONE, so we can set service-level properties.
// Mostly this works around limitations in the dataplane that don't support per-endpoint properties we would want to be
// per-endpoint.
func (ps *PushContext) AllInstancesSupportHBONE(service *Service, port *Port) bool {
	instances := ps.ServiceEndpointsByPort(service, port.Port, nil)
	if len(instances) == 0 {
		return false
	}
	for _, e := range instances {
		addressSupportsTunnel := false
		if SupportsTunnel(e.Labels, TunnelHTTP) {
			addressSupportsTunnel = true
		} else {
			for _, addr := range e.Addresses {
				if ps.SupportsTunnel(e.Network, addr) {
					addressSupportsTunnel = true
					break
				}
			}
		}
		if !addressSupportsTunnel {
			return false
		}
	}
	return true
}

// BestEffortInferServiceMTLSMode infers the mTLS mode for the service + port from all authentication
// policies (both alpha and beta) in the system. The function always returns MTLSUnknown for external service.
// The result is a best effort. It is because the PeerAuthentication is workload-based, this function is unable
// to compute the correct service mTLS mode without knowing service to workload binding. For now, this
// function uses only mesh and namespace level PeerAuthentication and ignore workload & port level policies.
// This function is used to give a hint for auto-mTLS configuration on client side.
func (ps *PushContext) BestEffortInferServiceMTLSMode(
	authnPolicies PeerAuthnPolicies, tp *networking.TrafficPolicy,
	service *Service, port *Port,
) MutualTLSMode {
	if service.MeshExternal {
		// Only need the authentication mTLS mode when service is not external.
		return MTLSUnknown
	}

	// For passthrough traffic (headless service or explicitly defined in DestinationRule), we look at the instances
	// If ALL instances have a sidecar, we enable TLS, otherwise we disable
	// TODO(https://github.com/istio/istio/issues/27376) enable mixed deployments
	// A service with passthrough resolution is always passthrough, regardless of the TrafficPolicy.
	if service.Resolution == Passthrough || tp.GetLoadBalancer().GetSimple() == networking.LoadBalancerSettings_PASSTHROUGH {
		instances := ps.ServiceEndpointsByPort(service, port.Port, nil)
		if len(instances) == 0 {
			return MTLSDisable
		}
		for _, i := range instances {
			// Infer mTls disabled if any of the endpoint is with tls disabled
			if i.TLSMode == DisabledTLSModeLabel {
				return MTLSDisable
			}
		}
	}

	// 2. check mTLS settings from beta policy (i.e PeerAuthentication) at namespace / mesh level.
	// If the mode is not unknown, use it.
	if serviceMTLSMode := authnPolicies.GetNamespaceMutualTLSMode(service.Attributes.Namespace); serviceMTLSMode != MTLSUnknown {
		return serviceMTLSMode
	}

	// Fallback to permissive.
	return MTLSPermissive
}

// ServiceEndpointsByPort returns the cached instances by port if it exists.
func (ps *PushContext) ServiceEndpointsByPort(svc *Service, port int, labels labels.Instance) []*IstioEndpoint {
	var out []*IstioEndpoint

	// For InferencePool services, return ALL endpoints regardless of port
	// because they may have different target ports but belong to the same cluster
	if svc.UseInferenceSemantics() {
		allPorts := ps.ServiceIndex.instancesByPort[svc.Key()]
		for _, instances := range allPorts {
			if len(labels) == 0 {
				out = append(out, instances...)
				continue
			}
			for _, instance := range instances {
				if labels.SubsetOf(instance.Labels) {
					out = append(out, instance)
				}
			}
		}
		return out
	}

	if instances, exists := ps.ServiceIndex.instancesByPort[svc.Key()][port]; exists {
		// Use cached version of instances by port when labels are empty.
		if len(labels) == 0 {
			return instances
		}
		// If there are labels,	we will filter instances by pod labels.
		for _, instance := range instances {
			// check that one of the input labels is a subset of the labels
			if labels.SubsetOf(instance.Labels) {
				out = append(out, instance)
			}
		}
	}

	return out
}

// ServiceEndpoints returns the cached instances by svc if exists.
func (ps *PushContext) ServiceEndpoints(svcKey string) map[int][]*IstioEndpoint {
	if instances, exists := ps.ServiceIndex.instancesByPort[svcKey]; exists {
		return instances
	}

	return nil
}

// initKubernetesGateways initializes Kubernetes gateway-api objects
func (ps *PushContext) initKubernetesGateways(env *Environment) {
	if env.GatewayAPIController != nil {
		ps.GatewayAPIController = env.GatewayAPIController
		env.GatewayAPIController.Reconcile(ps)
	}

	if env.AgentgatewayController != nil && features.EnableAgentgateway {
		ps.AgentgatewayController = env.AgentgatewayController
		env.AgentgatewayController.Reconcile(ps)
	}
}

// TODO(jaellio): support for agentgatewaycontroller (?)
// SecretAllowed determines if a given resource (of type `Secret` and name `resourceName`) can be
// accessed by `namespace`, based of specific reference policies.
// Note: this function only determines if a reference is *explicitly* allowed; the reference may not require
// explicit authorization to be made at all in most cases. Today, this only is for allowing cross-namespace
// secret access.
func (ps *PushContext) SecretAllowed(ourKind config.GroupVersionKind, resourceName string, namespace string) bool {
	// GatewayAPIController is nil when PILOT_ENABLE_GATEWAY_API is disabled. Reference grants are only
	// implemented by the Gateway API controller, so nothing can be explicitly allowed: fail closed.
	if ps.GatewayAPIController == nil {
		return false
	}
	return ps.GatewayAPIController.SecretAllowed(ourKind, resourceName, namespace)
}

func (ps *PushContext) ServiceAccounts(hostname host.Name, namespace string) []string {
	return ps.serviceAccounts[serviceAccountKey{
		hostname:  hostname,
		namespace: namespace,
	}]
}

// SupportsTunnel checks if a given IP address supports tunneling.
// This currently only accepts workload IPs as arguments; services will always return "false".
func (ps *PushContext) SupportsTunnel(n network.ID, ip string) bool {
	// There should be a 1:1 relationship between IP and Workload but the interface doesn't allow this lookup.
	// We should get 0 or 1 workloads, so just return the first.
	infos, _ := ps.ambientIndex.AddressInformation(sets.New(n.String() + "/" + ip))
	for _, wl := range ExtractWorkloadsFromAddresses(infos) {
		if wl.Workload.TunnelProtocol == workloadapi.TunnelProtocol_HBONE {
			return true
		}
	}
	return false
}

// WorkloadsForWaypoint returns all workloads associated with a given waypoint identified by it's WaypointKey
// Used when calculating the workloads which should be configured for a specific waypoint proxy
func (ps *PushContext) WorkloadsForWaypoint(key WaypointKey) []*WorkloadInfo {
	return ps.ambientIndex.WorkloadsForWaypoint(key)
}

// ServicesForWaypoint returns all services associated with a given waypoint identified by it's WaypointKey
// Used when calculating the services which should be configured for a specific waypoint proxy
func (ps *PushContext) ServicesForWaypoint(key WaypointKey) []*ServiceInfo {
	if ps.ambientIndex == nil {
		return nil
	}
	return ps.ambientIndex.ServicesForWaypoint(key)
}

// ServicesWithWaypoint returns all services associated with any waypoint.
// Key can optionally be provided in the form 'namespace/hostname'. If unset, all are returned
func (ps *PushContext) ServicesWithWaypoint(key string) []ServiceWaypointInfo {
	return ps.ambientIndex.ServicesWithWaypoint(key)
}

// ServiceInfo returns the ambient info about the given service, if present.
// Key identifiies the service and expected to be in the form of 'namespace/hostname'.
func (ps *PushContext) ServiceInfo(key string) *ServiceInfo {
	return ps.ambientIndex.ServiceInfo(key)
}
