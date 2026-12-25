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
	"google.golang.org/protobuf/proto"

	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/proto/merge"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/util/protomarshal"
	"istio.io/istio/pkg/util/sets"
)

// scopeForSidecar combines at most one Sidecar per level before resolving services.
// Workload selection still returns the first matching scope in precedence order.
func (ps *PushContext) scopeForSidecar(cfg, namespaceDefault *config.Config) *SidecarScope {
	if !features.SidecarMergeEnabled() {
		return convertToSidecarScope(ps, cfg, cfg.Namespace)
	}
	selector := cfg.Spec.(*networking.Sidecar).WorkloadSelector
	matches := []*config.Config{cfg}
	if selector != nil && namespaceDefault != nil {
		matches = append(matches, namespaceDefault)
	}
	if root := ps.sidecarIndex.meshRootSidecarConfig; root != nil && root.Namespace != cfg.Namespace {
		matches = append(matches, root)
	}
	if len(matches) == 1 {
		return convertToSidecarScope(ps, cfg, cfg.Namespace)
	}
	effective := *cfg
	effective.Spec = mergeSidecars(matches)
	scope := convertToSidecarScope(ps, &effective, cfg.Namespace)
	scope.workloadSelector = selector.GetLabels()
	for _, parent := range matches[1:] {
		scope.AddConfigDependencies(ConfigKey{
			Kind: kind.Sidecar, Namespace: parent.Namespace, Name: parent.Name,
		}.HashCode())
	}
	return scope
}

// mergeSidecars receives matching resources from highest to lowest priority.
func mergeSidecars(matches []*config.Config) *networking.Sidecar {
	out := &networking.Sidecar{}
	// Overlay policies from lowest to highest priority.
	for i := len(matches) - 1; i >= 0; i-- {
		cfg := matches[i]
		sc := cfg.Spec.(*networking.Sidecar)
		if sc.InboundConnectionPool != nil {
			if out.InboundConnectionPool == nil {
				out.InboundConnectionPool = &networking.ConnectionPoolSettings{}
			}
			merge.Merge(out.InboundConnectionPool, sc.InboundConnectionPool)
			// These settings are mutually exclusive. Keep the one supplied by
			// the higher-priority Sidecar and preserve unrelated pool settings.
			http := out.InboundConnectionPool.Http
			if http.GetUseClientProtocol() && http.H2UpgradePolicy == networking.ConnectionPoolSettings_HTTPSettings_UPGRADE {
				if sc.InboundConnectionPool.GetHttp().GetUseClientProtocol() {
					http.H2UpgradePolicy = networking.ConnectionPoolSettings_HTTPSettings_DEFAULT
				} else {
					http.UseClientProtocol = false
				}
			}
		}
		// Resolve mode and destination independently. An intermediate REGISTRY_ONLY
		// must not discard a proxy that a higher-priority ALLOW_ANY can inherit.
		if policy := sc.OutboundTrafficPolicy; policy != nil {
			inherited := out.OutboundTrafficPolicy.GetEgressProxy()
			out.OutboundTrafficPolicy = protomarshal.Clone(policy)
			if policy.EgressProxy == nil {
				out.OutboundTrafficPolicy.EgressProxy = inherited
			}
		}
	}
	if policy := out.OutboundTrafficPolicy; policy != nil && policy.Mode == networking.OutboundTrafficPolicy_REGISTRY_ONLY {
		policy.EgressProxy = nil
	}

	ingress := sets.New[uint32]()
	type egressKey struct {
		port   uint32
		socket string
	}
	egress := make(map[egressKey]*networking.IstioEgressListener)
	for _, cfg := range matches {
		sc := cfg.Spec.(*networking.Sidecar)
		for _, in := range sc.Ingress {
			if !ingress.InsertContains(in.GetPort().GetNumber()) {
				out.Ingress = append(out.Ingress, in)
			}
		}
		for _, listener := range sc.Egress {
			key := egressKey{port: listener.GetPort().GetNumber()}
			if listener.Port != nil && key.port == 0 {
				key.socket = listener.Bind
			}
			// The highest-priority listener wins conflicts. Only compatible
			// listeners contribute hosts, including exclusions, in priority order.
			if current := egress[key]; current != nil {
				if current.Bind == listener.Bind && current.CaptureMode == listener.CaptureMode && proto.Equal(current.Port, listener.Port) {
					current.Hosts = append(current.Hosts, listener.Hosts...)
				}
				continue
			}
			// Appending hosts must never mutate a shared source listener.
			egress[key] = protomarshal.Clone(listener)
			if listener.Port != nil {
				out.Egress = append(out.Egress, egress[key])
			}
		}
	}
	// RDS stops at the first portless listener.
	if catchAll := egress[egressKey{}]; catchAll != nil {
		out.Egress = append(out.Egress, catchAll)
	}
	for _, listener := range out.Egress {
		if len(listener.Hosts) > 1 {
			seen := sets.New[string]()
			listener.Hosts = slices.FilterInPlace(listener.Hosts, func(host string) bool {
				return !seen.InsertContains(host)
			})
		}
	}
	return out
}
