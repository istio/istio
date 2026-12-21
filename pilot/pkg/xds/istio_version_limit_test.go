// Copyright Istio Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package xds_test

import (
	"strings"
	"testing"

	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"istio.io/istio/pilot/pkg/model"
	v3 "istio.io/istio/pilot/pkg/xds/v3"
	"istio.io/istio/pilot/test/xds"
)

func TestOversizedIstioVersionRejected(t *testing.T) {
	oversized := model.NodeMetadata{IstioVersion: strings.Repeat("A", 1<<20)}

	t.Run("sotw", func(t *testing.T) {
		s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{})
		ads := s.ConnectADS().WithType(v3.ClusterType).WithMetadata(oversized)
		ads.Request(t, &discovery.DiscoveryRequest{})
		if code := status.Code(ads.ExpectError(t)); code != codes.InvalidArgument {
			t.Fatalf("expected InvalidArgument, got %v", code)
		}
		if n := len(s.Discovery.AllClients()); n != 0 {
			t.Fatalf("expected no registered clients, got %d", n)
		}
	})

	t.Run("delta", func(t *testing.T) {
		s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{})
		ads := s.ConnectDeltaADS().WithType(v3.ClusterType).WithMetadata(oversized)
		ads.Request(&discovery.DeltaDiscoveryRequest{})
		if code := status.Code(ads.ExpectError()); code != codes.InvalidArgument {
			t.Fatalf("expected InvalidArgument, got %v", code)
		}
		if n := len(s.Discovery.AllClients()); n != 0 {
			t.Fatalf("expected no registered clients, got %d", n)
		}
	})

	t.Run("normal version accepted", func(t *testing.T) {
		s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{})
		ads := s.ConnectADS().WithType(v3.ClusterType).WithMetadata(model.NodeMetadata{IstioVersion: "1.32.1"})
		ads.RequestResponseAck(t, nil)
	})
}
