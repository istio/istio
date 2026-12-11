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

package core

import (
	"testing"

	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/sets"
)

func TestFilterWaypointOutboundServicesWildcardReferences(t *testing.T) {
	svc := func(name string) *model.Service {
		return &model.Service{Hostname: host.Name(name)}
	}
	owned, outside := svc("owned.a.svc.cluster.local"), svc("outside.b.svc.cluster.local")
	referenced := map[string]sets.String{"*.a.svc.cluster.local": sets.New(outside.Hostname.String())}
	lookup := func(h string) sets.String {
		out := sets.New[string]()
		for k, v := range referenced {
			if host.Name(k).Matches(host.Name(h)) {
				out.Merge(v)
			}
		}
		return out
	}
	got := filterWaypointOutboundServices(
		lookup, map[host.Name]*model.Service{owned.Hostname: owned}, nil, nil, []*model.Service{owned, outside},
	)
	assert.Equal(t, got, []*model.Service{outside})
}
