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

package tlsinfo

import (
	"context"
	"crypto/tls"
	"testing"

	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/stats"

	"istio.io/istio/pkg/monitoring/monitortest"
)

func TestGRPCStatsHandler(t *testing.T) {
	mt := monitortest.New(t)
	h := GRPCStatsHandler()

	// gRPC sets the peer before TagConn
	newConn := func(id tls.CurveID) context.Context {
		ctx := peer.NewContext(context.Background(), &peer.Peer{
			AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{Version: tls.VersionTLS13, CurveID: id}},
		})
		return h.TagConn(ctx, &stats.ConnTagInfo{})
	}
	hybrid := map[string]string{"tls_group": "X25519MLKEM768", "tls_version": "TLSv1.3", "resumed": "false"}
	classical := map[string]string{"tls_group": "X25519", "tls_version": "TLSv1.3", "resumed": "false"}

	// open two hybrid connections and one classical connection
	c1, c2, c3 := newConn(tls.X25519MLKEM768), newConn(tls.X25519MLKEM768), newConn(tls.X25519)
	for _, ctx := range []context.Context{c1, c2, c3} {
		h.HandleConn(ctx, &stats.ConnBegin{})
	}
	mt.Assert("pilot_tls_connections", hybrid, monitortest.Exactly(2))
	mt.Assert("pilot_tls_connections", classical, monitortest.Exactly(1))

	// close connections
	h.HandleConn(c1, &stats.ConnEnd{})
	h.HandleConn(c3, &stats.ConnEnd{})
	mt.Assert("pilot_tls_connections", hybrid, monitortest.Exactly(1))
	mt.Assert("pilot_tls_connections", classical, monitortest.Exactly(0))
}
