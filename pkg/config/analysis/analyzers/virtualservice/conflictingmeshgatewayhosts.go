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
	"sort"
	"strings"

	meshconfig "istio.io/api/mesh/v1alpha1"
	"istio.io/api/networking/v1alpha3"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/analysis"
	"istio.io/istio/pkg/config/analysis/analyzers/util"
	"istio.io/istio/pkg/config/analysis/msg"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/resource"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/visibility"
	"istio.io/istio/pkg/util/sets"
)

// ConflictingMeshGatewayHostsAnalyzer checks if multiple virtual services
// associated with the mesh gateway have conflicting hosts. The behavior is
// undefined if conflicts exist.
type ConflictingMeshGatewayHostsAnalyzer struct{}

var _ analysis.Analyzer = &ConflictingMeshGatewayHostsAnalyzer{}

// Metadata implements Analyzer
func (c *ConflictingMeshGatewayHostsAnalyzer) Metadata() analysis.Metadata {
	return analysis.Metadata{
		Name:        "virtualservice.ConflictingMeshGatewayHostsAnalyzer",
		Description: "Checks if multiple virtual services associated with the mesh gateway have conflicting hosts",
		Inputs: []config.GroupVersionKind{
			gvk.VirtualService,
			gvk.MeshConfig,
		},
	}
}

// Analyze implements Analyzer
func (c *ConflictingMeshGatewayHostsAnalyzer) Analyze(ctx analysis.Context) {
	hs := initMeshGatewayHosts(ctx)

	var publicHosts, publicWildcards []host.Name
	for scopedFqdn := range hs {
		scope, fqdn := scopedFqdn.GetScopeAndFqdn()
		if scope != util.ExportToAllNamespaces {
			continue
		}
		h := host.Name(fqdn)
		publicHosts = append(publicHosts, h)
		if h.IsWildCarded() {
			publicWildcards = append(publicWildcards, h)
		}
	}

	reported := make(map[resource.FullName]bool)
	for scopedFqdn, vsList := range hs {
		scope, fqdn := scopedFqdn.GetScopeAndFqdn()
		if scope != util.ExportToAllNamespaces {
			h := host.Name(fqdn)
			candidates := publicHosts
			if !h.IsWildCarded() {
				// After an exact lookup, only public wildcards can still match.
				key := util.NewScopedFqdn(util.ExportToAllNamespaces, "", fqdn)
				vsList = append(vsList, hs[key]...)
				candidates = publicWildcards
			}
			for _, candidate := range candidates {
				if h.Matches(candidate) {
					key := util.NewScopedFqdn(util.ExportToAllNamespaces, "", candidate.String())
					vsList = append(vsList, hs[key]...)
				}
			}
		}
		if len(vsList) > 1 {
			vsNames := combineResourceEntryNames(vsList)
			for i := range vsList {
				if reported[vsList[i].Metadata.FullName] {
					continue
				}
				reported[vsList[i].Metadata.FullName] = true
				m := msg.NewConflictingMeshGatewayVirtualServiceHosts(vsList[i], vsNames, string(scopedFqdn))

				if line, ok := util.ErrorLine(vsList[i], fmt.Sprintf(util.MetadataName)); ok {
					m.Line = line
				}

				ctx.Report(gvk.VirtualService, m)
			}
		}

	}
}

func combineResourceEntryNames(rList []*resource.Instance) string {
	names := make([]string, 0, len(rList))
	for _, r := range rList {
		names = append(names, r.Metadata.FullName.String())
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

func initMeshGatewayHosts(ctx analysis.Context) map[util.ScopedFqdn][]*resource.Instance {
	var defaultExportTo []string
	ctx.ForEach(gvk.MeshConfig, func(r *resource.Instance) bool {
		defaultExportTo = r.Message.(*meshconfig.MeshConfig).GetDefaultVirtualServiceExportTo()
		return false
	})

	hostsVirtualServices := map[util.ScopedFqdn][]*resource.Instance{}
	ctx.ForEach(gvk.VirtualService, func(r *resource.Instance) bool {
		vs := r.Message.(*v1alpha3.VirtualService)
		vsNamespace := r.Metadata.FullName.Namespace
		vsAttachedToMeshGateway := false
		// No entry in gateways imply "mesh" by default
		if len(vs.Gateways) == 0 {
			vsAttachedToMeshGateway = true
		} else {
			for _, g := range vs.Gateways {
				if g == util.MeshGateway {
					vsAttachedToMeshGateway = true
				}
			}
		}
		if vsAttachedToMeshGateway {
			exportTo := vs.ExportTo
			if len(exportTo) == 0 {
				exportTo = defaultExportTo
			}

			// determine the scope of hosts i.e. local to VirtualService namespace or
			// all namespaces
			hostsNamespaceScope := make([]string, 0)
			if util.IsExportToAllNamespaces(exportTo) {
				hostsNamespaceScope = append(hostsNamespaceScope, util.ExportToAllNamespaces)
			} else {
				nss := sets.New[string]()
				for _, et := range exportTo {
					switch visibility.Instance(et) {
					case visibility.None:
						return true
					case visibility.Private:
						nss.Insert(vsNamespace.String())
					default:
						nss.Insert(et)
					}
				}
				hostsNamespaceScope = nss.UnsortedList()
			}

			for _, nsScope := range hostsNamespaceScope {
				for _, h := range vs.Hosts {
					scopedFqdn := util.NewScopedFqdn(nsScope, vsNamespace, h)
					vsNames := hostsVirtualServices[scopedFqdn]
					if len(vsNames) == 0 {
						hostsVirtualServices[scopedFqdn] = []*resource.Instance{r}
					} else {
						hostsVirtualServices[scopedFqdn] = append(hostsVirtualServices[scopedFqdn], r)
					}
				}
			}
		}
		return true
	})
	return hostsVirtualServices
}
