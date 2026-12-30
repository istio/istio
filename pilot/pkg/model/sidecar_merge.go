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
)

// scopeForSidecar combines at most one Sidecar per level before resolving services.
// Workload selection still returns the first matching scope in precedence order.
func (ps *PushContext) scopeForSidecar(cfg, namespaceDefault *config.Config) *SidecarScope {
	if !features.SidecarInheritEnabled() {
		return convertToSidecarScope(ps, cfg, cfg.Namespace)
	}
	matches := []*config.Config{cfg}
	if cfg.Spec.(*networking.Sidecar).WorkloadSelector != nil && namespaceDefault != nil {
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
	for _, parent := range matches[1:] {
		scope.AddConfigDependencies(ConfigKey{
			Kind: kind.Sidecar, Namespace: parent.Namespace, Name: parent.Name,
		}.HashCode())
	}
	return scope
}

// mergeSidecars receives matching resources from highest to lowest priority. Each top-level field is taken
// whole from the first Sidecar that sets it; values from different Sidecars are never combined. An empty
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
	return out
}
