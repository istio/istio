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
	"fmt"
	"strings"
	"testing"

	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/networking/core"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/config/visibility"
	"istio.io/istio/pkg/util/sets"
	"istio.io/istio/pkg/workloadapi"
)

type perWaypointIndex struct {
	model.NoopAmbientIndexes
	byNs map[string][]*model.ServiceInfo
}

func (a perWaypointIndex) ServicesForWaypoint(k model.WaypointKey) []*model.ServiceInfo {
	return a.byNs[k.Namespace]
}

// Measures the waypoint scope work after one DestinationRule change, in a mesh with a waypoint per namespace.
func BenchmarkWaypointDRChange(b *testing.B) {
	for _, n := range []int{100, 500, 1500} {
		b.Run(fmt.Sprintf("ns=%d", n), func(b *testing.B) {
			var svcs []*model.Service
			var cfg strings.Builder
			idx := perWaypointIndex{byNs: map[string][]*model.ServiceInfo{}}
			wps := map[string]*model.Service{}
			for i := 0; i < n; i++ {
				ns := fmt.Sprintf("scale-%04d", i)
				mk := func(name string) *model.Service {
					return &model.Service{
						Hostname:   host.Name(name + "." + ns + ".svc.cluster.local"),
						Attributes: model.ServiceAttributes{Name: name, Namespace: ns, ExportTo: sets.New(visibility.Public)},
					}
				}
				wp := mk("waypoint")
				wps[ns] = wp
				svcs = append(svcs, wp)
				for j := 0; j < 6; j++ {
					s := mk(fmt.Sprintf("svc-%d", j))
					svcs = append(svcs, s)
					idx.byNs[ns] = append(idx.byNs[ns], &model.ServiceInfo{
						Service: &workloadapi.Service{Namespace: ns, Hostname: s.Hostname.String()},
					})
					fmt.Fprintf(&cfg, `
apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata: {name: dr-%[1]d, namespace: %[2]s}
spec:
  host: svc-%[1]d.%[2]s.svc.cluster.local
  subsets: [{name: v1, labels: {version: v1}}]
---
apiVersion: networking.istio.io/v1
kind: VirtualService
metadata: {name: vs-%[1]d, namespace: %[2]s}
spec:
  hosts: [svc-%[1]d.%[2]s.svc.cluster.local]
  http: [{route: [{destination: {host: svc-%[1]d.%[2]s.svc.cluster.local}}]}]
---
`, j, ns)
				}
			}
			cg := core.NewConfigGenTest(b, core.TestOptions{Services: svcs, ConfigString: cfg.String()})
			env := cg.Env()
			env.AmbientIndexes = idx
			proxies := make([]*model.Proxy, 0, n)
			for i := 0; i < n; i++ {
				ns := fmt.Sprintf("scale-%04d", i)
				proxies = append(proxies, &model.Proxy{
					Type: model.Waypoint, ConfigNamespace: ns, Metadata: &model.NodeMetadata{},
					ServiceTargets:   []model.ServiceTarget{{Service: wps[ns]}},
					WatchedResources: map[string]*model.WatchedResource{},
				})
			}
			old := model.NewPushContext()
			old.InitContext(env, nil, nil)
			for _, p := range proxies {
				p.SetSidecarScope(old)
			}
			req := &model.PushRequest{ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.DestinationRule, Name: "dr-0", Namespace: "scale-0000"})}
			ds := &DiscoveryServer{Env: env}
			b.ResetTimer()
			b.Run("InitContext", func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					p := model.NewPushContext()
					req.Push = p
					p.InitContext(env, old, req)
				}
			})
			b.Run("ColdScopeAll", func(b *testing.B) {
				b.StopTimer()
				for i := 0; i < b.N; i++ {
					p := model.NewPushContext()
					p.InitContext(env, nil, nil)
					b.StartTimer()
					for _, px := range proxies {
						px.SetSidecarScope(p)
					}
					b.StopTimer()
				}
			})
			b.Run("SetSidecarScopeAll", func(b *testing.B) {
				b.StopTimer()
				for i := 0; i < b.N; i++ {
					p := model.NewPushContext()
					req.Push = p
					p.InitContext(env, old, req)
					b.StartTimer()
					for _, px := range proxies {
						ds.computeProxyState(px, req)
					}
					b.StopTimer()
				}
			})
		})
	}
}
