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
	api "istio.io/api/networking/v1alpha1"
	selectorpb "istio.io/api/type/v1beta1"
	"istio.io/istio/pilot/pkg/serviceregistry/provider"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/labels"
	"istio.io/istio/pkg/ptr"
)

// InboundTrafficPolicies indexes immutable policy configuration for a push.
// Each namespace's policies are sorted by creation time, then name.
type InboundTrafficPolicies struct {
	byNamespace   map[string][]config.Config
	rootNamespace string
}

// Resolve returns the single winning policy, including policies with empty settings.
// Service context is required for waypoints because configuration applies per
// Service, not per waypoint. Policies do not merge across scopes.
func (p *InboundTrafficPolicies) Resolve(proxy *Proxy, service *Service) *config.Config {
	if p == nil {
		return nil
	}
	namespace := proxy.ConfigNamespace
	if proxy.IsWaypointProxy() {
		if service == nil {
			return nil
		}
		namespace = service.Attributes.Namespace
	}
	winner := p.resolveInNamespace(proxy, service, namespace)
	if winner != nil || namespace == p.rootNamespace {
		return winner
	}
	for _, cfg := range p.byNamespace[p.rootNamespace] {
		policy := cfg.Spec.(*api.InboundTrafficPolicy)
		if len(policy.TargetRefs) == 0 && len(policy.GetSelector().GetMatchLabels()) == 0 {
			return &cfg
		}
	}
	return nil
}

func (p *InboundTrafficPolicies) resolveInNamespace(proxy *Proxy, service *Service, namespace string) *config.Config {
	var winner *config.Config
	best := 0
	for _, cfg := range p.byNamespace[namespace] {
		priority := matchingPolicyPriority(cfg, proxy, service)
		if priority > best {
			winner, best = &cfg, priority
		}
	}
	return winner
}

// matchingPolicyPriority returns 3 for a targetRef, 2 for a workload selector,
// 1 for a namespace default, and 0 when the policy does not match.
func matchingPolicyPriority(cfg config.Config, proxy *Proxy, service *Service) int {
	policy := cfg.Spec.(*api.InboundTrafficPolicy)
	if len(policy.TargetRefs) > 0 {
		for _, ref := range policy.TargetRefs {
			if inboundPolicyTargetMatches(ref, cfg.Namespace, proxy, service) {
				return 3
			}
		}
		return 0
	}
	selector := policy.GetSelector().GetMatchLabels()
	if len(selector) == 0 {
		return 1
	}
	if proxy.IsWaypointProxy() {
		return 0
	}
	if _, gatewayAPI := workloadGatewayName(proxy.Labels); proxy.Type == Router && gatewayAPI {
		return 0
	}
	if labels.Instance(selector).SubsetOf(proxy.Labels) {
		return 2
	}
	return 0
}

func inboundPolicyTargetMatches(ref *selectorpb.PolicyTargetReference, namespace string, proxy *Proxy, service *Service) bool {
	if ref.GetNamespace() != "" && ref.GetNamespace() != namespace {
		return false
	}
	if proxy.IsWaypointProxy() {
		return service != nil && service.Attributes.ServiceRegistry == provider.Kubernetes &&
			ref.GetKind() == "Service" && (ref.GetGroup() == "" || ref.GetGroup() == "core") &&
			ref.GetName() == ptr.NonEmptyOrDefault(service.Attributes.ObjectName, service.Attributes.Name)
	}
	gateway, gatewayAPI := workloadGatewayName(proxy.Labels)
	return proxy.Type == Router && gatewayAPI && ref.GetKind() == "Gateway" &&
		ref.GetGroup() == "gateway.networking.k8s.io" && ref.GetName() == gateway
}

// HTTPForPort applies a numeric port override in full, without inheriting HTTP
// settings from the policy. In particular, an empty override disables compression.
func (p *InboundTrafficPolicies) HTTPForPort(proxy *Proxy, service *Service, port uint32) *api.HTTPSettings {
	winner := p.Resolve(proxy, service)
	if winner == nil {
		return nil
	}
	policy := winner.Spec.(*api.InboundTrafficPolicy)
	for _, override := range policy.GetPortLevelSettings() {
		if override.GetPort().GetNumber() == port {
			return override.GetHttp()
		}
	}
	return policy.GetHttp()
}
