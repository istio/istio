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
	"google.golang.org/protobuf/reflect/protoreflect"

	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/util/protomarshal"
)

// scopeForSidecar combines at most one Sidecar per level before resolving services.
// Workload selection still returns the first matching scope in precedence order.
func (ps *PushContext) scopeForSidecar(cfg, namespaceDefault *config.Config) *SidecarScope {
	spec, parents := ps.effectiveSidecar(cfg, namespaceDefault)
	effective := *cfg
	effective.Spec = spec
	scope := convertToSidecarScope(ps, &effective, cfg.Namespace)
	for _, parent := range parents {
		scope.AddConfigDependencies(ConfigKey{
			Kind: kind.Sidecar, Namespace: parent.Namespace, Name: parent.Name,
		}.HashCode())
	}
	return scope
}

// effectiveSidecar returns the spec of cfg including anything it inherits, and the Sidecars it can inherit from.
func (ps *PushContext) effectiveSidecar(cfg, namespaceDefault *config.Config) (*networking.Sidecar, []*config.Config) {
	if !features.SidecarInheritEnabled() {
		return cfg.Spec.(*networking.Sidecar), nil
	}
	matches := []*config.Config{cfg}
	if cfg.Spec.(*networking.Sidecar).WorkloadSelector != nil && namespaceDefault != nil {
		matches = append(matches, namespaceDefault)
	}
	if root := ps.sidecarIndex.meshRootSidecarConfig; root != nil && root.Namespace != cfg.Namespace {
		matches = append(matches, root)
	}
	if len(matches) == 1 {
		return cfg.Spec.(*networking.Sidecar), nil
	}
	return mergeSidecars(matches), matches[1:]
}

// mergeSidecars receives matching resources from highest to lowest priority. Each top-level field is taken
// from the first Sidecar that sets it, with optional host merging for catch-all egress listeners. An empty
// list counts as unset. Only workload Sidecars have a selector, so the result keeps the workload's own.
//
// The result shares field values with its inputs, so it must be treated as read-only.
func mergeSidecars(matches []*config.Config) *networking.Sidecar {
	out := &networking.Sidecar{}
	dst := out.ProtoReflect()
	for _, cfg := range matches {
		// Range visits only populated fields.
		cfg.Spec.(*networking.Sidecar).ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
			if !dst.Has(fd) {
				dst.Set(fd, v)
			}
			return true
		})
	}
	if features.SidecarMergeCatchAllEgressEnabled() {
		mergeCatchAllHosts(out, matches)
	}
	return out
}

// mergeCatchAllHosts appends the hosts of parent catch-all egress listeners to the effective one. It lets users split
// the egress hosts of a workload across levels, so that shared hosts are not repeated in every workload Sidecar.
//
// The result is intentionally the same as writing all the hosts in the workload's own listener. To keep this simple,
// levels have no precedence among hosts, and users are responsible for avoiding conflicts between them:
//   - Exclusions apply to the combined hosts, so "~/*" in a default removes everything the workload imports.
//   - If several namespaces provide the same hostname, the usual service selection applies. The level and position
//     of a host do not matter.
//   - VirtualServices imported by any level apply.
//   - The most specific listener's bind and captureMode apply to all hosts. Services that share a bind address and
//     port conflict as they would in a single Sidecar, including on proxies with interception mode NONE.
//
// A valid catch-all is always last. A level with only explicit ports replaces the entire parent egress list,
// so more distant catch-alls cannot contribute.
func mergeCatchAllHosts(out *networking.Sidecar, matches []*config.Config) {
	var merged *networking.IstioEgressListener
	for _, cfg := range matches {
		egress := cfg.Spec.(*networking.Sidecar).Egress
		if len(egress) == 0 {
			continue
		}
		last := egress[len(egress)-1]
		if last == nil || last.Port != nil {
			break
		}
		if merged == nil {
			// Keep the most specific listener's settings without modifying the source config.
			merged = protomarshal.Clone(last)
		} else {
			merged.Hosts = append(merged.Hosts, last.Hosts...)
		}
	}
	if merged == nil {
		return
	}
	merged.Hosts = slices.FilterDuplicates(merged.Hosts)
	out.Egress = slices.Clone(out.Egress)
	out.Egress[len(out.Egress)-1] = merged
}
