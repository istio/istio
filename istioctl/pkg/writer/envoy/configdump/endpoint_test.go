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

package configdump

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"testing"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"

	"istio.io/istio/pilot/test/util"
	"istio.io/istio/pkg/test/util/assert"
)

func TestPrintEndpointsSummary(t *testing.T) {
	tests := []struct {
		name   string
		filter EndpointFilter
	}{
		{
			name:   "emptyfilter",
			filter: EndpointFilter{},
		},
		{
			name: "portfilter",
			filter: EndpointFilter{
				Port: 8080,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotOut := &bytes.Buffer{}
			cw := &ConfigWriter{Stdout: gotOut}
			cd, _ := os.ReadFile("testdata/endpoint/configdump.json")
			cw.Prime(cd)
			err := cw.PrintEndpointsSummary(tt.filter)
			assert.NoError(t, err)

			wantOutputFile := path.Join("testdata/endpoint", fmt.Sprintf("%s_output.txt", tt.name))
			util.CompareContent(t, gotOut.Bytes(), wantOutputFile)
		})
	}
}

func TestEndpointFilterAddress(t *testing.T) {
	socketAddress := func(address string, port uint32) *core.Address {
		return &core.Address{Address: &core.Address_SocketAddress{SocketAddress: &core.SocketAddress{
			Address:       address,
			PortSpecifier: &core.SocketAddress_PortValue{PortValue: port},
		}}}
	}
	lbEndpoint := func(address *core.Address, additional ...*core.Address) *endpoint.LbEndpoint {
		ep := &endpoint.Endpoint{Address: address}
		for _, a := range additional {
			ep.AdditionalAddresses = append(ep.AdditionalAddresses, &endpoint.Endpoint_AdditionalAddress{Address: a})
		}
		return &endpoint.LbEndpoint{HostIdentifier: &endpoint.LbEndpoint_Endpoint{Endpoint: ep}}
	}
	dualStack := lbEndpoint(socketAddress("10.244.0.8", 80), socketAddress("fd00:10:244::8", 80))
	pipe := lbEndpoint(&core.Address{Address: &core.Address_Pipe{Pipe: &core.Pipe{Path: "/var/run/app.sock"}}})

	tests := []struct {
		name   string
		ep     *endpoint.LbEndpoint
		filter EndpointFilter
		want   bool
	}{
		{"address", dualStack, EndpointFilter{Address: "10.244.0.8"}, true},
		{"address and port", dualStack, EndpointFilter{Address: "10.244.0.8:80"}, true},
		{"address with port filter", dualStack, EndpointFilter{Address: "10.244.0.8", Port: 80}, true},
		{"address with other port filter", dualStack, EndpointFilter{Address: "10.244.0.8", Port: 81}, false},
		{"additional address", dualStack, EndpointFilter{Address: "FD00:10:244::8"}, true},
		{"address prefix", dualStack, EndpointFilter{Address: "10.244.0"}, false},
		{"address and other port", dualStack, EndpointFilter{Address: "10.244.0.8:8080"}, false},
		{"pipe", pipe, EndpointFilter{Address: "/var/run/app.sock"}, true},
		{"address against pipe", pipe, EndpointFilter{Address: "10.244.0.8"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.filter.Verify(tt.ep, ""), tt.want)
		})
	}
}

func TestPrintEndpoints(t *testing.T) {
	tests := []struct {
		name         string
		outputFormat string
		filter       EndpointFilter
	}{
		{
			name:         "emptyfilter",
			outputFormat: "json",
			filter:       EndpointFilter{},
		},
		{
			name:         "emptyfilter",
			outputFormat: "yaml",
			filter:       EndpointFilter{},
		},
		{
			name:         "portfilter",
			outputFormat: "json",
			filter: EndpointFilter{
				Port: 8080,
			},
		},
		{
			name:         "portfilter",
			outputFormat: "yaml",
			filter: EndpointFilter{
				Port: 8080,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotOut := &bytes.Buffer{}
			cw := &ConfigWriter{Stdout: gotOut}
			cd, _ := os.ReadFile("testdata/endpoint/configdump.json")
			cw.Prime(cd)
			err := cw.PrintEndpoints(tt.filter, tt.outputFormat)
			assert.NoError(t, err)

			wantOutputFile := path.Join("testdata/endpoint", fmt.Sprintf("%s_output.%s", tt.name, tt.outputFormat))
			util.CompareContent(t, gotOut.Bytes(), wantOutputFile)
		})
	}
}
