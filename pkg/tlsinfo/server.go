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
	"cmp"
	"context"
	"strconv"
	"sync"

	"google.golang.org/grpc/stats"

	"istio.io/istio/pkg/monitoring"
)

var (
	groupLabel   = monitoring.CreateLabel("tls_group")
	versionLabel = monitoring.CreateLabel("tls_version")
	resumedLabel = monitoring.CreateLabel("resumed")

	liveConnections = monitoring.NewGauge(
		"pilot_tls_connections",
		"Live TLS connections on istiod's secure gRPC server (XDS and CA) by negotiated TLS version and key exchange group.",
	)

	liveMu     sync.Mutex
	liveCounts = map[liveKey]float64{}
)

type liveKey struct {
	group, version string
	resumed        bool
}

// addLive adds delta to the live connection gauge of st. A series whose last connection closes is
// exported as 0 (a synchronous gauge can't drop it), which is bounded by the groups the TLS stack supports.
func addLive(st connState, delta float64) {
	k := liveKey{
		// same value as the Envoy and ztunnel connection_tls_group label when the group isn't known
		group:   cmp.Or(st.Group, "unknown"),
		version: st.Version,
		resumed: st.Resumed,
	}
	liveMu.Lock()
	defer liveMu.Unlock()
	count := liveCounts[k] + delta
	if count <= 0 {
		delete(liveCounts, k)
		count = 0
	} else {
		liveCounts[k] = count
	}
	liveConnections.With(
		groupLabel.Value(k.group),
		versionLabel.Value(k.version),
		resumedLabel.Value(strconv.FormatBool(k.resumed)),
	).Record(count)
}

type stateKey struct{}

// GRPCStatsHandler returns a gRPC stats.Handler that counts the live TLS connections of a gRPC
// server in the pilot_tls_connections gauge. Connections without TLS are not counted. It can be combined
// with other handlers.
func GRPCStatsHandler() stats.Handler {
	return grpcHandler{}
}

type grpcHandler struct{}

// TagConn reads the TLS state of the transport (gRPC sets the peer on ctx before calling it)
func (grpcHandler) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	st := fromContext(ctx)
	// not counted without TLS (e.g. a plaintext server)
	if st.Version == "" {
		return ctx
	}
	return context.WithValue(ctx, stateKey{}, st)
}

func (grpcHandler) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}

func (grpcHandler) HandleRPC(context.Context, stats.RPCStats) {}

func (grpcHandler) HandleConn(ctx context.Context, s stats.ConnStats) {
	st, ok := ctx.Value(stateKey{}).(connState)
	if !ok {
		return
	}
	switch s.(type) {
	case *stats.ConnBegin:
		addLive(st, 1)
	case *stats.ConnEnd:
		addLive(st, -1)
	}
}
