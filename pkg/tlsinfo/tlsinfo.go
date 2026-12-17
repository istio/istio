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
	"fmt"

	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
)

// 0x0201: not defined in crypto/tls
const curveMLKEM768 tls.CurveID = 0x0201

// connState is the TLS state of a single connection.
type connState struct {
	// Version is the TLS version (e.g. "TLSv1.3"), empty when not TLS
	Version string
	// Group is the negotiated key exchange group (e.g. "X25519MLKEM768"), empty when not known
	Group string
	// Resumed is true when the session was resumed. On TLS 1.2 resumption Group is the group of
	// the original full handshake, not a fresh key exchange.
	Resumed bool
}

// groupName returns the name of a key exchange group. Names match the Envoy `ssl.curves.<group>`
// stats and the `connection_tls_group` metric label (e.g. "P-256" instead of Go's "CurveP256").
func groupName(id tls.CurveID) string {
	switch id {
	case 0:
		return ""
	case tls.X25519MLKEM768:
		return "X25519MLKEM768"
	case tls.SecP256r1MLKEM768:
		return "SecP256r1MLKEM768"
	case tls.SecP384r1MLKEM1024:
		return "SecP384r1MLKEM1024"
	case curveMLKEM768:
		return "MLKEM768"
	case tls.MLKEM1024:
		return "MLKEM1024"
	case tls.X25519:
		return "X25519"
	case tls.CurveP256:
		return "P-256"
	case tls.CurveP384:
		return "P-384"
	case tls.CurveP521:
		return "P-521"
	default:
		return fmt.Sprintf("0x%04x", uint16(id))
	}
}

// versionName returns the TLS version name used by Envoy `ssl.versions` stats (e.g. "TLSv1.3").
func versionName(version uint16) string {
	switch version {
	case tls.VersionTLS10:
		return "TLSv1"
	case tls.VersionTLS11:
		return "TLSv1.1"
	case tls.VersionTLS12:
		return "TLSv1.2"
	case tls.VersionTLS13:
		return "TLSv1.3"
	default:
		return tls.VersionName(version)
	}
}

// fromConnectionState returns the connState of a Go TLS connection. A nil state is a connection
// without TLS.
func fromConnectionState(cs *tls.ConnectionState) connState {
	if cs == nil {
		return connState{}
	}
	return connState{
		Version: versionName(cs.Version),
		// empty when no group was negotiated (e.g. TLS 1.2 RSA key exchange)
		Group:   groupName(cs.CurveID),
		Resumed: cs.DidResume,
	}
}

// fromContext returns the connState of the gRPC peer in ctx.
func fromContext(ctx context.Context) connState {
	p, ok := peer.FromContext(ctx)
	if !ok || p == nil {
		return connState{}
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return connState{}
	}
	return fromConnectionState(&info.State)
}
