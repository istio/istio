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
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/types"

	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/sets"
)

func TestWaypointIndexMatchesScan(t *testing.T) {
	svc := func(name, ns string) *Service {
		return &Service{Hostname: host.Name(name), Attributes: ServiceAttributes{Name: name, Namespace: ns}}
	}
	vs := func(name, ns string, hosts ...string) *config.Config {
		return &config.Config{
			Meta: config.Meta{GroupVersionKind: gvk.VirtualService, Name: name, Namespace: ns},
			Spec: &networking.VirtualService{Hosts: hosts},
		}
	}
	ps := NewPushContext()
	private := svc("private.ns", "ns")
	public := []*Service{
		svc("a.ns", "ns"), svc("b.ns", "ns"), svc("a.ns", "other"), svc("c.other", "other"), svc("*.wild.com", "other"),
	}
	ps.ServiceIndex.exportedToNamespace["ns"] = []*Service{private}
	ps.ServiceIndex.public = public
	mesh := constants.IstioMeshGateway
	private1 := vs("private", "ns", "a.ns")
	exported1 := vs("exported", "other", "b.ns")
	publicVS := []*config.Config{
		vs("exact-a", "ns", "a.ns"),
		vs("exact-c", "other", "c.other"),
		vs("wild", "other", "*.ns"),
		vs("multi", "other", "nothing.example.com", "b.ns"),
		vs("none", "other", "nothing.example.com"),
		vs("star", "other", "*"),
		vs("on-wildcard-svc", "other", "x.wild.com"),
	}
	ps.virtualServiceIndex.privateByNamespaceAndGateway[types.NamespacedName{Namespace: "ns", Name: mesh}] = []*config.Config{private1}
	ps.virtualServiceIndex.exportedToNamespaceByGateway[types.NamespacedName{Namespace: "ns", Name: mesh}] = []*config.Config{exported1}
	ps.virtualServiceIndex.publicByGateway[mesh] = publicVS

	for name, services := range map[string][]*Service{
		"none":     nil,
		"exact":    {public[0]},
		"two":      {public[1], public[3]},
		"wildcard": {public[0], public[4]},
		"private":  {private},
	} {
		t.Run(name, func(t *testing.T) {
			matcher := newVirtualServiceMatcher(services)
			var want []*config.Config
			for _, v := range ps.virtualServicesForGateway("ns", mesh) {
				if matcher.matches(v) {
					want = append(want, v)
				}
			}
			assert.Equal(t, ps.meshVirtualServicesForServices("ns", services), want)
		})
	}

	hostnames := sets.New("a.ns", "private.ns", "missing")
	namespaced := sets.New(NamespacedHostname{Hostname: "a.ns", Namespace: "other"}, NamespacedHostname{Hostname: "c.other", Namespace: "other"})
	var want []*Service
	for _, s := range ps.servicesExportedToNamespace("ns") {
		if hostnames.Contains(s.Hostname.String()) ||
			namespaced.Contains(NamespacedHostname{Hostname: s.Hostname, Namespace: s.Attributes.Namespace}) {
			want = append(want, s)
		}
	}
	assert.Equal(t, fmt.Sprint(ps.servicesExportedToNamespaceByHostname("ns", hostnames, namespaced)), fmt.Sprint(want))
	assert.Equal(t, len(want), 4)
}
