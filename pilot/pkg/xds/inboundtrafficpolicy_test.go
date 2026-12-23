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
	"testing"

	mesh "istio.io/api/mesh/v1alpha1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/networking/core"
	v3 "istio.io/istio/pilot/pkg/xds/v3"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/sets"
	"istio.io/istio/pkg/workloadapi"
)

func TestInboundTrafficPolicyPushTypes(t *testing.T) {
	for _, nodeType := range []model.NodeType{model.SidecarProxy, model.Router, model.Waypoint} {
		t.Run(string(nodeType), func(t *testing.T) {
			proxy := &model.Proxy{Type: nodeType}
			req := &model.PushRequest{ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.InboundTrafficPolicy, Namespace: "apps", Name: "compression"})}
			assert.Equal(t, ldsNeedsPush(proxy, req), true)
			_, cds := cdsNeedsPush(req, proxy)
			assert.Equal(t, cds, false)
			_, rds := rdsNeedsPush(req, proxy)
			assert.Equal(t, rds, false)
		})
	}
}

func TestInboundTrafficPolicyPushScope(t *testing.T) {
	for _, filterWaypoint := range []bool{true, false} {
		name := "waypoint filtering enabled"
		if !filterWaypoint {
			name = "waypoint filtering disabled"
		}
		t.Run(name, func(t *testing.T) {
			test.SetForTest(t, &features.FilterWaypointConfig, filterWaypoint)
			cg := core.NewConfigGenTest(t, core.TestOptions{MeshConfig: &mesh.MeshConfig{RootNamespace: "root"}})
			env := cg.Env()
			env.AmbientIndexes = attachedServicesIndex{attached: []*model.ServiceInfo{
				{Service: &workloadapi.Service{Namespace: "backend", Hostname: "one.backend.svc.cluster.local"}},
				{Service: &workloadapi.Service{Namespace: "payments", Hostname: "two.payments.svc.cluster.local"}},
			}}
			push := model.NewPushContext()
			push.InitContext(env, nil, nil)
			for _, nodeType := range []model.NodeType{model.SidecarProxy, model.Router, model.Waypoint} {
				t.Run(string(nodeType), func(t *testing.T) {
					proxy := &model.Proxy{Type: nodeType, ConfigNamespace: "hosting", Metadata: &model.NodeMetadata{}}
					proxy.SetSidecarScope(push)
					for _, namespace := range []string{"hosting", "backend", "payments", "root", "unrelated"} {
						t.Run(namespace, func(t *testing.T) {
							key := model.ConfigKey{Kind: kind.InboundTrafficPolicy, Namespace: namespace, Name: "policy"}
							// No policy exists in the snapshot: scoping must also work for deleted keys.
							req := &model.PushRequest{Push: push, ConfigsUpdated: sets.New(key)}
							filtered, needsPush := DefaultProxyNeedsPush(proxy, req)
							want := namespace == "root" || namespace == "hosting"
							if nodeType == model.Waypoint {
								want = !filterWaypoint || namespace == "root" || namespace == "backend" || namespace == "payments"
							}
							assert.Equal(t, needsPush, want)
							assert.Equal(t, filtered.ConfigsUpdated.Contains(key), want)
							assert.Equal(t, req.ConfigsUpdated.Contains(key), true)
						})
					}
				})
			}
		})
	}
}

func TestInboundTrafficPolicyPushScopeMixedUpdates(t *testing.T) {
	test.SetForTest(t, &features.FilterWaypointConfig, true)
	cg := core.NewConfigGenTest(t, core.TestOptions{})
	push := cg.PushContext()
	for _, nodeType := range []model.NodeType{model.SidecarProxy, model.Router, model.Waypoint} {
		t.Run(string(nodeType), func(t *testing.T) {
			proxy := &model.Proxy{Type: nodeType, ConfigNamespace: "apps", Metadata: &model.NodeMetadata{}}
			proxy.SetSidecarScope(push)
			irrelevant := model.ConfigKey{Kind: kind.InboundTrafficPolicy, Namespace: "unrelated", Name: "policy"}
			other := model.ConfigKey{Kind: kind.AuthorizationPolicy, Namespace: "apps", Name: "authz"}
			req := &model.PushRequest{Push: push, ConfigsUpdated: sets.New(irrelevant, other)}
			filtered, needsPush := DefaultProxyNeedsPush(proxy, req)
			assert.Equal(t, needsPush, true)
			assert.Equal(t, filtered.ConfigsUpdated.Equals(sets.New(other)), true)
			assert.Equal(t, req.ConfigsUpdated.Equals(sets.New(irrelevant, other)), true)

			req.ConfigsUpdated = sets.New(irrelevant)
			req.Forced = true
			filtered, needsPush = DefaultProxyNeedsPush(proxy, req)
			assert.Equal(t, needsPush, true)
			assert.Equal(t, filtered == req, true)
			req.Forced = false
			req.AddressesUpdated = sets.New("workload")
			_, needsPush = DefaultProxyNeedsPush(proxy, req)
			assert.Equal(t, needsPush, false)
			proxy.WatchedResources = map[string]*model.WatchedResource{v3.WorkloadType: {TypeUrl: v3.WorkloadType}}
			filtered, needsPush = DefaultProxyNeedsPush(proxy, req)
			assert.Equal(t, needsPush, true)
			assert.Equal(t, len(filtered.ConfigsUpdated), 0)
			assert.Equal(t, filtered.AddressesUpdated.Contains("workload"), true)
		})
	}
}
