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
	"istio.io/istio/pilot/pkg/networking/core"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/jwt"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/util/sets"
)

type CdsGenerator struct {
	ConfigGenerator core.ConfigGenerator
}

var _ model.XdsDeltaResourceGenerator = &CdsGenerator{}

// Map of all configs that do not impact CDS
var skippedCdsConfigs = sets.New(
	kind.Gateway,
	kind.WorkloadEntry,
	kind.WorkloadGroup,
	kind.AuthorizationPolicy,
	kind.RequestAuthentication,
	kind.Secret,
	kind.ConfigMap,
	kind.Telemetry,
	kind.WasmPlugin,
	kind.TrafficExtension,
	kind.ProxyConfig,
	kind.DNSName,
	kind.Endpoints,
	// we can skip Address here to avoid pushing Sidecars and Gateways on Address changes,
	// it's already checked in waypointNeedsPush
	kind.Address,
)

// Map all additional configs that impact CDS for gateways.
var pushCdsGatewayConfig = func() sets.Set[kind.Kind] {
	s := sets.New[kind.Kind]()
	if features.JwksFetchMode != jwt.Istiod {
		s.Insert(kind.RequestAuthentication)
	}
	return s
}()

// cdsNeedsPush may return a new PushRequest with ConfigsUpdated filtered to only include configs that impact CDS,
// this is done because cluster generator checks if only some specific types of configs are present to enable delta generation.
func cdsNeedsPush(req *model.PushRequest, proxy *model.Proxy) (*model.PushRequest, bool) {
	if res, ok := xdsNeedsPush(req, proxy); ok {
		return req, res
	}
	if proxy.Type == model.Waypoint && waypointNeedsPush(req, proxy) {
		return req, true
	}

	// Optimization: Skip CDS for headless endpoint updates.
	// For routers: Clusters are EDS type - endpoint IPs delivered via EDS.
	// For sidecars: Clusters are ORIGINAL_DST (no endpoints) or EDS type.
	// In both cases, cluster definitions are static when only endpoints change.
	// However, if ServiceUpdate is also present, the service definition changed
	// (ports, labels, etc.) and we need to push CDS. The same applies when the endpoints
	// changed the auto-mTLS mode inferred for the service (EndpointMTLSChange).
	headlessOnly := req.Reason.Has(model.HeadlessEndpointUpdate) &&
		!req.Reason.Has(model.ServiceUpdate) &&
		!req.Reason.Has(model.EndpointMTLSChange)

	relevantUpdates := make(sets.Set[model.ConfigKey])
	filtered := false
	var gatewayConfigs []model.ConfigKey
	for config := range req.ConfigsUpdated {
		// Exclude irrelevant EnvoyFilters first so they do not defeat the headless-only optimization.
		if config.Kind == kind.EnvoyFilter &&
			req.EnvoyFilterImpact(config, proxy)&model.EnvoyFilterImpactCDS == 0 {
			filtered = true
			continue
		}

		// Check if all updates are ServiceEntry (headless endpoint marker)
		if config.Kind != kind.ServiceEntry {
			headlessOnly = false
		}

		// Ambient east-west gateways merge Gateway resources like routers do, and their AUTO_PASSTHROUGH
		// servers drive the SNI-DNAT clusters, so Gateway changes must be considered for them as well.
		if proxy.Type == model.Router || proxy.IsAmbientEastWestGateway() {
			if config.Kind == kind.Gateway {
				// Defer the gateway diff check until after the loop.
				gatewayConfigs = append(gatewayConfigs, config)
				continue
			}

			if _, f := pushCdsGatewayConfig[config.Kind]; f {
				relevantUpdates.Insert(config)
				continue
			}
		}

		if !skippedCdsConfigs.Contains(config.Kind) {
			relevantUpdates.Insert(config)
		} else {
			// we filtered a config
			filtered = true
		}
	}

	if headlessOnly {
		return req, false
	}

	needsPush := false

	if len(gatewayConfigs) > 0 {
		autoPassthroughModeChanged := proxy.MergedGateway.HasAutoPassthroughGateways() != proxy.PrevMergedGateway.HasAutoPassthroughGateway()
		autoPassthroughHostsChanged := !proxy.MergedGateway.GetAutoPassthroughGatewaySNIHosts().Equals(proxy.PrevMergedGateway.GetAutoPassthroughSNIHosts())
		// Gateway name changes can impact VirtualService selection and gateway-scoped clusters.
		gatewayNamesChanged := !slices.Equal(proxy.MergedGateway.GetGatewayNames(), proxy.PrevMergedGateway.GetGatewayNames())
		// Toggling an ISTIO_MUTUAL TLS server adds or removes the gateway wildcard TLS internal cluster.
		istioMutualTLSChanged := features.EnableWildcardHostServiceEntriesForTLS &&
			proxy.MergedGateway.HasIstioMutualTLSGatewayServer() != proxy.PrevMergedGateway.HasIstioMutualTLSGatewayServer()
		if autoPassthroughModeChanged || autoPassthroughHostsChanged || gatewayNamesChanged || istioMutualTLSChanged ||
			gatewayBackendClientCredentialChanged(req, proxy) {
			needsPush = true
			relevantUpdates.InsertAll(gatewayConfigs...)
		} else {
			filtered = true
		}
	}

	if filtered {
		newPushRequest := *req
		newPushRequest.ConfigsUpdated = relevantUpdates
		req = &newPushRequest
	}

	return req, needsPush || len(req.ConfigsUpdated) > 0
}

func (c CdsGenerator) Generate(proxy *model.Proxy, w *model.WatchedResource, req *model.PushRequest) (model.Resources, model.XdsLogDetails, error) {
	req, needsPush := cdsNeedsPush(req, proxy)
	if !needsPush {
		return nil, model.DefaultXdsLogDetails, nil
	}
	clusters, logs := c.ConfigGenerator.BuildClusters(proxy, req)
	return clusters, logs, nil
}

func (c CdsGenerator) GenerateDeltas(proxy *model.Proxy, req *model.PushRequest,
	w *model.WatchedResource,
) (model.Resources, model.DeletedResources, model.XdsLogDetails, bool, error) {
	req, needsPush := cdsNeedsPush(req, proxy)
	if !needsPush {
		return nil, nil, model.DefaultXdsLogDetails, false, nil
	}
	updatedClusters, removedClusters, logs, usedDelta := c.ConfigGenerator.BuildDeltaClusters(proxy, req, w)
	return updatedClusters, removedClusters, logs, usedDelta, nil
}
