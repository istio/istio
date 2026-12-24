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

func TestResolveGatewayInstancesMulticluster(t *testing.T) {
	const (
		local  cluster.ID = "local"
		remote cluster.ID = "remote"
		name              = "gw-istio"
		ns                = "default"
	)
	hostname := host.Name(name + "." + ns + ".svc.cluster.local")
	servers := []*networking.Server{{Port: &networking.Port{Number: 80}}}

	// Services are built the way the aggregate registry serves them: ClusterVIPs holds one entry per cluster that has
	// the Service, and DefaultAddress and ClusterExternalAddresses come from the cluster the Service was taken from. That
	// is the local cluster once it has the Service, otherwise another cluster.
	cases := []struct {
		name         string
		noClusterID  bool // gateway controller runs without a cluster ID
		managed      bool
		vips         map[cluster.ID][]string
		external     map[cluster.ID][]string
		wantInternal []string
		wantIP       []string
		wantExternal []string
		wantPending  []string
		wantWarning  string
	}{
		{
			// Multicluster race: the registry only has the remote cluster's same-named Service so far. Neither its
			// ClusterIP nor its load balancer address may be reported.
			name:        "managed, only remote cluster's Service",
			managed:     true,
			vips:        map[cluster.ID][]string{remote: {"10.1.0.2"}},
			external:    map[cluster.ID][]string{remote: {"9.9.9.9"}},
			wantPending: []string{string(hostname)},
			wantWarning: `address pending for hostname "gw-istio.default.svc.cluster.local": Service not yet found in cluster "local"`,
		},
		{
			name:        "managed, only remote cluster's Service, remote LB pending",
			managed:     true,
			vips:        map[cluster.ID][]string{remote: {"10.1.0.2"}},
			wantPending: []string{string(hostname)},
			wantWarning: `address pending for hostname "gw-istio.default.svc.cluster.local": Service not yet found in cluster "local"`,
		},
		{
			// Once the local Service is added, the registry serves it: only the local ClusterIP and LB address.
			name:         "managed, local and remote Services",
			managed:      true,
			vips:         map[cluster.ID][]string{local: {"10.0.0.1"}, remote: {"10.1.0.2"}},
			external:     map[cluster.ID][]string{local: {"1.1.1.1"}},
			wantInternal: []string{string(hostname) + ":80"},
			wantIP:       []string{"10.0.0.1"},
			wantExternal: []string{"1.1.1.1"},
		},
		{
			name:         "managed, local Service with LB address",
			managed:      true,
			vips:         map[cluster.ID][]string{local: {"10.0.0.1"}},
			external:     map[cluster.ID][]string{local: {"1.1.1.1"}},
			wantInternal: []string{string(hostname) + ":80"},
			wantIP:       []string{"10.0.0.1"},
			wantExternal: []string{"1.1.1.1"},
		},
		{
			name:         "managed, local Service with LB pending",
			managed:      true,
			vips:         map[cluster.ID][]string{local: {"10.0.0.1"}},
			wantInternal: []string{string(hostname) + ":80"},
			wantIP:       []string{"10.0.0.1"},
			wantPending:  []string{string(hostname)},
			wantWarning:  `address pending for hostname "gw-istio.default.svc.cluster.local"`,
		},
		{
			// Without a gateway cluster ID (e.g. CLUSTER_ID=""), there is nothing to compare ClusterVIPs against:
			// keep the previous behavior instead of reporting every managed Service as pending.
			name:         "managed, gateway controller without cluster ID",
			noClusterID:  true,
			managed:      true,
			vips:         map[cluster.ID][]string{"Kubernetes": {"10.0.0.1"}},
			external:     map[cluster.ID][]string{"Kubernetes": {"1.1.1.1"}},
			wantInternal: []string{string(hostname) + ":80"},
			wantIP:       []string{"10.0.0.1"},
			wantExternal: []string{"1.1.1.1"},
		},
		{
			// Manually deployed gateways may reference a Service that only exists in another cluster: unchanged.
			name:         "unmanaged, only remote cluster's Service",
			managed:      false,
			vips:         map[cluster.ID][]string{remote: {"10.1.0.2"}},
			external:     map[cluster.ID][]string{remote: {"9.9.9.9"}},
			wantInternal: []string{string(hostname) + ":80"},
			wantIP:       []string{"10.1.0.2"},
			wantExternal: []string{"9.9.9.9"},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			labels := map[string]string{}
			if tt.managed {
				labels[label.GatewayManaged.Name] = "istio.io-gateway-controller"
			}
			defaultAddress := ""
			for _, c := range []cluster.ID{local, "Kubernetes", remote} {
				if v := tt.vips[c]; len(v) > 0 && defaultAddress == "" {
					defaultAddress = v[0]
				}
			}
			port := &model.Port{Name: "http", Port: 80, Protocol: "HTTP"}
			svc := &model.Service{
				Hostname:       hostname,
				Ports:          model.PortList{port},
				DefaultAddress: defaultAddress,
				ClusterVIPs:    model.AddressMap{Addresses: tt.vips},
				Attributes: model.ServiceAttributes{
					Name:                     name,
					Namespace:                ns,
					K8sAttributes:            model.K8sAttributes{Type: "LoadBalancer"},
					Labels:                   labels,
					ClusterExternalAddresses: model.AddressMap{Addresses: tt.external},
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
			gwCluster := local
			if tt.noClusterID {
				gwCluster = ""
			}
			gc := gatewaycommon.NewGatewayContext(cg.PushContext(), gwCluster)
			internal, internalIP, external, pending, warnings, allUsable := gc.ResolveGatewayInstances(ns, []string{string(hostname)}, servers)
			assert.Equal(t, internal, tt.wantInternal)
			assert.Equal(t, internalIP, tt.wantIP)
			assert.Equal(t, external, tt.wantExternal)
			assert.Equal(t, pending, tt.wantPending)
			var wantWarnings []string
			if tt.wantWarning != "" {
				wantWarnings = []string{tt.wantWarning}
			}
			assert.Equal(t, warnings, wantWarnings)
			assert.Equal(t, allUsable, true)
		})
	}
}
