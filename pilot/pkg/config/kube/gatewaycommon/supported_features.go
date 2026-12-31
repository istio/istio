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

package gatewaycommon

import (
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/gateway-api/pkg/features"

	"istio.io/istio/pkg/slices"
)

// TODO: Fix skipped tests and reenable these features.
var skippedExtendedFeatures = []features.Feature{
	// HTTPRouteHTTPSListenerDetectMisdirectedRequests
	features.GatewayHTTPSListenerDetectMisdirectedRequestsFeature,
	// UDPRoute* - Istio does not support UDPRoute
	features.UDPRouteFeature,
	// The following features were added in v1.7.0
	// GatewayRouteHostnameIntersectionPrecedence: route precedence by original route hostname specificity
	features.GatewayRouteHostnameIntersectionPrecedenceFeature,
	// HTTPRouteBackendURLRewrite: URLRewrite filter on backendRefs
	features.HTTPRouteBackendURLRewriteFeature,
	// Listener-level filters are not translated into gateway configuration.
	features.GatewayListenerFiltersFeature,
	// Address allocation does not implement the requested routability scope.
	features.GatewayAddressRoutabilityFeature,
	features.GatewayAddressRoutabilityClusterFeature,
	// Gateway frontend and BackendTLSPolicy CA references do not resolve ClusterTrustBundles.
	features.ClusterTrustBundleFeature,
}

var SupportedFeatures = features.AllFeatures.Clone().Delete(skippedExtendedFeatures...)

// AgentgatewaySupportedFeatures additionally covers HTTP 421 detection, which only the agentgateway data plane implements.
var AgentgatewaySupportedFeatures = SupportedFeatures.Clone().Insert(features.GatewayHTTPSListenerDetectMisdirectedRequestsFeature)

// gatewayClassFeatures leaves out mesh features, which belong on the Mesh resource, and sorts by name as the API requires.
func gatewayClassFeatures(all []features.Feature) []gatewayv1.SupportedFeature {
	res := slices.MapFilter(all, func(f features.Feature) *gatewayv1.SupportedFeature {
		if features.MeshCoreFeatures.Has(f) || features.MeshExtendedFeatures.Has(f) {
			return nil
		}
		return &gatewayv1.SupportedFeature{Name: gatewayv1.FeatureName(f.Name)}
	})
	return slices.SortBy(res, func(f gatewayv1.SupportedFeature) gatewayv1.FeatureName {
		return f.Name
	})
}
