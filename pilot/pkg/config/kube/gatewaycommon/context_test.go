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

package gatewaycommon_test

import (
	"testing"

	"istio.io/api/label"
	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/config/kube/gatewaycommon"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/networking/core"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/test/util/assert"
)

func TestResolveGatewayInstancesExternalAddresses(t *testing.T) {
	const (
		local  cluster.ID = "local"
		remote cluster.ID = "remote"
		name              = "gw-istio"
		ns                = "default"
	)
	hostname := host.Name(name + "." + ns + ".svc.cluster.local")
	servers := []*networking.Server{{Port: &networking.Port{Number: 80}}}

	cases := []struct {
		name         string
		managed      bool
		addresses    map[cluster.ID][]string
		wantExternal []string
		wantPending  []string
	}{
		{
			// Multicluster race: the aggregate registry serves the remote cluster's Service for this hostname
			// before the local generated Service is added. Its load balancer address must not be reported.
			name:        "managed, only remote cluster has an address",
			managed:     true,
			addresses:   map[cluster.ID][]string{remote: {"10.0.0.2"}},
			wantPending: []string{string(hostname)},
		},
		{
			name:         "managed, local and remote addresses",
			managed:      true,
			addresses:    map[cluster.ID][]string{local: {"10.0.0.1"}, remote: {"10.0.0.2"}},
			wantExternal: []string{"10.0.0.1"},
		},
		{
			name:         "managed, local address",
			managed:      true,
			addresses:    map[cluster.ID][]string{local: {"10.0.0.1"}},
			wantExternal: []string{"10.0.0.1"},
		},
		{
			// Manually deployed gateways may reference a Service in any cluster; keep reporting all addresses.
			name:         "unmanaged, only remote cluster has an address",
			managed:      false,
			addresses:    map[cluster.ID][]string{remote: {"10.0.0.2"}},
			wantExternal: []string{"10.0.0.2"},
		},
		{
			name:        "managed, no addresses",
			managed:     true,
			wantPending: []string{string(hostname)},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			labels := map[string]string{}
			if tt.managed {
				labels[label.GatewayManaged.Name] = "istio.io-gateway-controller"
			}
			port := &model.Port{Name: "http", Port: 80, Protocol: "HTTP"}
			svc := &model.Service{
				Hostname: hostname,
				Ports:    model.PortList{port},
				Attributes: model.ServiceAttributes{
					Name:                     name,
					Namespace:                ns,
					K8sAttributes:            model.K8sAttributes{Type: "LoadBalancer"},
					Labels:                   labels,
					ClusterExternalAddresses: model.AddressMap{Addresses: tt.addresses},
				},
			}
			cg := core.NewConfigGenTest(t, core.TestOptions{
				Services: []*model.Service{svc},
				Instances: []*model.ServiceInstance{{
					Service:     svc,
					ServicePort: port,
					Endpoint:    &model.IstioEndpoint{EndpointPort: 80},
				}},
			})
			gc := gatewaycommon.NewGatewayContext(cg.PushContext(), local)
			_, _, external, pending, _, _ := gc.ResolveGatewayInstances(ns, []string{string(hostname)}, servers)
			assert.Equal(t, external, tt.wantExternal)
			assert.Equal(t, pending, tt.wantPending)
		})
	}
}
