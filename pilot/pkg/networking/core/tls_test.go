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

	"istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/labels"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/util/sets"
)

func TestMatchTLS(t *testing.T) {
	type args struct {
		match       *v1alpha3.TLSMatchAttributes
		proxyLabels labels.Instance
		gateways    sets.String
		port        int
		namespace   string
	}
	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			"source namespace match",
			args{
				match: &v1alpha3.TLSMatchAttributes{
					SourceNamespace: "foo",
				},
				namespace: "foo",
			},
			true,
		},
		{
			"source namespace not match",
			args{
				match: &v1alpha3.TLSMatchAttributes{
					SourceNamespace: "foo",
				},
				namespace: "bar",
			},
			false,
		},
		{
			"source namespace not match when empty",
			args{
				match: &v1alpha3.TLSMatchAttributes{
					SourceNamespace: "foo",
				},
				namespace: "",
			},
			false,
		},
		{
			"source namespace any",
			args{
				match:     &v1alpha3.TLSMatchAttributes{},
				namespace: "bar",
			},
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := matchTLS(tt.args.match, tt.args.proxyLabels, tt.args.gateways, tt.args.port, tt.args.namespace); got != tt.want {
				t.Errorf("matchTLS() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMatchTCP(t *testing.T) {
	type args struct {
		match       *v1alpha3.L4MatchAttributes
		proxyLabels labels.Instance
		gateways    sets.String
		port        int
		namespace   string
	}
	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			"source namespace match",
			args{
				match: &v1alpha3.L4MatchAttributes{
					SourceNamespace: "foo",
				},
				namespace: "foo",
			},
			true,
		},
		{
			"source namespace not match",
			args{
				match: &v1alpha3.L4MatchAttributes{
					SourceNamespace: "foo",
				},
				namespace: "bar",
			},
			false,
		},
		{
			"source namespace not match when empty",
			args{
				match: &v1alpha3.L4MatchAttributes{
					SourceNamespace: "foo",
				},
				namespace: "",
			},
			false,
		},
		{
			"source namespace any",
			args{
				match:     &v1alpha3.L4MatchAttributes{},
				namespace: "bar",
			},
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := matchTCP(tt.args.match, tt.args.proxyLabels, tt.args.gateways, tt.args.port, tt.args.namespace); got != tt.want {
				t.Errorf("matchTLS() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetConfigsForHost(t *testing.T) {
	svc := &model.Service{
		Hostname:   host.Name("echo.server.svc.cluster.local"),
		Attributes: model.ServiceAttributes{Namespace: "server"},
	}
	vs := func(name, ns string, gatewaySemantics bool) *config.Config {
		cfg := &config.Config{
			Meta: config.Meta{Name: name, Namespace: ns},
			Spec: &v1alpha3.VirtualService{Hosts: []string{"echo.server.svc.cluster.local"}},
		}
		if gatewaySemantics {
			cfg.Annotations = map[string]string{constants.InternalRouteSemantics: constants.RouteSemanticsGateway}
		}
		return cfg
	}
	configs := []*config.Config{
		vs("producer", "server", true),
		vs("consumer-a", "client-a", true),
		vs("istio-vs", "client-a", false),
	}
	cases := []struct {
		proxyNamespace string
		want           []string
	}{
		{"server", []string{"producer", "istio-vs"}},
		{"client-a", []string{"producer", "consumer-a", "istio-vs"}},
		{"client-b", []string{"producer", "istio-vs"}},
	}
	for _, tt := range cases {
		t.Run(tt.proxyNamespace, func(t *testing.T) {
			var got []string
			for _, c := range getConfigsForHost(tt.proxyNamespace, svc, configs) {
				got = append(got, c.Name)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}
