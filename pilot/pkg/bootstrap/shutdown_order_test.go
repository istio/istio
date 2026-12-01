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

package bootstrap

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/stats"

	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/test/util/assert"
)

// holdService is a gRPC service whose only stream stays open until the server closes it. The
// service implementation is the channel that each stream's context is reported on.
var holdService = grpc.ServiceDesc{
	ServiceName: "istio.test.Hold",
	HandlerType: (*any)(nil),
	Streams: []grpc.StreamDesc{{
		StreamName:    "Hold",
		ServerStreams: true,
		ClientStreams: true,
		Handler: func(srv any, stream grpc.ServerStream) error {
			srv.(chan context.Context) <- stream.Context()
			<-stream.Context().Done()
			return nil
		},
	}},
}

// newHoldServer returns a gRPC server with holdService registered.
func newHoldServer(t *testing.T, streams chan context.Context) *grpc.Server {
	srv := grpc.NewServer()
	t.Cleanup(srv.Stop)
	srv.RegisterService(&holdService, streams)
	return srv
}

// openHoldStream serves srv, which must have holdService registered with streams, on a new
// listener, opens a stream to it and returns the server side context of that stream.
func openHoldStream(t *testing.T, srv *grpc.Server, streams chan context.Context) context.Context {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NoError(t, err)
	go func() { _ = srv.Serve(l) }()
	return dialHoldStream(t, l.Addr().String(), streams)
}

// dialHoldStream opens a stream to the holdService registered with streams that is served at addr,
// and returns the server side context of that stream.
func dialHoldStream(t *testing.T, addr string, streams chan context.Context) context.Context {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	assert.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	_, err = conn.NewStream(ctx, &holdService.Streams[0], "/istio.test.Hold/Hold")
	assert.NoError(t, err)
	return assert.ChannelHasItem(t, streams)
}

// newShutdownTestServer returns a server that serves plaintext gRPC on its own port, or on the HTTP
// port if multiplexed is set.
func newShutdownTestServer(t *testing.T, shutdownDuration time.Duration, multiplexed bool) *Server {
	t.Helper()
	args := NewPilotArgs(func(p *PilotArgs) {
		p.Namespace = "istio-system"
		p.ServerOptions = DiscoveryServerOptions{HTTPAddr: "127.0.0.1:0", MonitoringAddr: ":0", GRPCAddr: ":0"}
		if multiplexed {
			p.ServerOptions.GRPCAddr = ""
		}
		p.RegistryOptions = RegistryOptions{FileDir: t.TempDir()}
		p.ShutdownDuration = shutdownDuration
	})
	s, err := NewServer(args, func(s *Server) { s.kubeClient = kube.NewFakeClient() })
	assert.NoError(t, err)
	return s
}

// onComponentStop adds a component to s that calls f when it is stopped.
func onComponentStop(s *Server, f func()) {
	s.addStartFunc("test", func(stop <-chan struct{}) error {
		go func() {
			<-stop
			f()
		}()
		return nil
	})
}

// startServer starts s and returns the function that stops it, which is also run on cleanup.
func startServer(t *testing.T, s *Server) (stop func()) {
	t.Helper()
	stopCh := make(chan struct{})
	stop = sync.OnceFunc(func() {
		close(stopCh)
		s.WaitUntilCompletion()
	})
	t.Cleanup(stop)
	assert.NoError(t, s.Start(stopCh))
	return stop
}

// Streams in these tests are never closed by the client. A gRPC server that is drained only closes
// them once drainDuration elapses. A gRPC server that is not drained closes them at once: with
// noDrainDuration, the test would time out otherwise.
const (
	drainDuration   = 200 * time.Millisecond
	noDrainDuration = time.Hour
)

// Components tear down state that xDS streams are served from, so they must not be stopped
// while a gRPC server still has a stream open.
func TestComponentsStopAfterGrpc(t *testing.T) {
	for _, tt := range []struct {
		name                            string
		grpc, multiplexed, secure, late bool
		shutdownDuration                time.Duration
	}{
		{name: "grpc", grpc: true, shutdownDuration: drainDuration},
		{name: "grpc on the http port", grpc: true, multiplexed: true, shutdownDuration: noDrainDuration},
		{name: "secure", secure: true, shutdownDuration: noDrainDuration},
		{name: "late", late: true, shutdownDuration: drainDuration},
		{name: "grpc and late", grpc: true, late: true, shutdownDuration: drainDuration},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newShutdownTestServer(t, tt.shutdownDuration, tt.multiplexed)
			streams := make(chan context.Context, 1)
			s.grpcServer.RegisterService(&holdService, streams)
			if tt.secure {
				s.secureGrpcServer = newHoldServer(t, streams)
			}

			// Report how many streams were still open when the component was stopped.
			var streamCtxs []context.Context
			open := make(chan int, 1)
			onComponentStop(s, func() {
				n := 0
				for _, ctx := range streamCtxs {
					if ctx.Err() == nil {
						n++
					}
				}
				open <- n
			})
			stop := startServer(t, s)

			switch {
			case tt.multiplexed:
				streamCtxs = append(streamCtxs, dialHoldStream(t, s.httpAddr, streams))
			case tt.grpc:
				streamCtxs = append(streamCtxs, openHoldStream(t, s.grpcServer, streams))
			}
			if tt.secure {
				streamCtxs = append(streamCtxs, openHoldStream(t, s.secureGrpcServer, streams))
			}
			if tt.late {
				lateServer := newHoldServer(t, streams)
				assert.Equal(t, s.addLateCertGrpcServer(lateServer), true)
				streamCtxs = append(streamCtxs, openHoldStream(t, lateServer, streams))
			}

			go stop()
			assert.Equal(t, assert.ChannelHasItem(t, open), 0)
		})
	}
}

// connEndGate is a gRPC stats handler that, once armed, holds up the end of the first connection
// that ends until it is released.
type connEndGate struct {
	stats.Handler
	armed             chan struct{}
	entered, released chan struct{}
	enter             func()
}

func (g connEndGate) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context   { return ctx }
func (g connEndGate) HandleRPC(context.Context, stats.RPCStats)                         {}
func (g connEndGate) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context { return ctx }
func (g connEndGate) HandleConn(_ context.Context, st stats.ConnStats) {
	if _, ok := st.(*stats.ConnEnd); !ok {
		return
	}
	select {
	case <-g.armed:
		g.enter()
		<-g.released
	default:
	}
}

// The plaintext gRPC server does not own the HTTP port it is multiplexed on, so a stream can still
// arrive while it is being stopped. That stream is closed as well, instead of holding up shutdown.
func TestGrpcOnHTTPPortStreamDuringStop(t *testing.T) {
	s := newShutdownTestServer(t, noDrainDuration, true)
	gate := connEndGate{armed: make(chan struct{}), entered: make(chan struct{}), released: make(chan struct{})}
	gate.enter = sync.OnceFunc(func() { close(gate.entered) })
	streams := make(chan context.Context, 1)
	s.grpcServer = grpc.NewServer(grpc.StatsHandler(gate))
	s.grpcServer.RegisterService(&holdService, streams)
	componentStopped := make(chan struct{})
	onComponentStop(s, func() { close(componentStopped) })
	stop := startServer(t, s)
	release := sync.OnceFunc(func() { close(gate.released) })
	t.Cleanup(release)
	dialHoldStream(t, s.httpAddr, streams)

	// Stop the server and hold it up while it waits for the stream above to end.
	close(gate.armed)
	go stop()
	assert.ChannelHasItem(t, gate.entered)
	conn, err := grpc.NewClient(s.httpAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	assert.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	late, err := conn.NewStream(ctx, &holdService.Streams[0], "/istio.test.Hold/Hold")
	assert.NoError(t, err)
	lateErr := make(chan error, 1)
	go func() { lateErr <- late.RecvMsg(new(any)) }()
	// Wait for the stream to reach the server, where it is either served or closed.
	select {
	case <-streams:
	case err := <-lateErr:
		lateErr <- err
	case <-time.After(5 * time.Second):
		t.Fatal("stream did not reach the server")
	}
	release()

	assert.Error(t, assert.ChannelHasItem(t, lateErr))
	assert.ChannelHasItem(t, componentStopped)
}

// Closing stop while a component is still starting stops that component, so Start returns.
func TestStartCancelled(t *testing.T) {
	s := newShutdownTestServer(t, drainDuration, false)
	starting := make(chan struct{})
	s.addStartFunc("test", func(stop <-chan struct{}) error {
		close(starting)
		<-stop
		return nil
	})
	stopCh := make(chan struct{})
	stop := sync.OnceFunc(func() { close(stopCh) })
	t.Cleanup(stop)
	result := make(chan error, 1)
	go func() { result <- s.Start(stopCh) }()
	assert.ChannelHasItem(t, starting)

	stop()
	assert.Error(t, assert.ChannelHasItem(t, result))
	s.WaitUntilCompletion()
}

// gatedCreds are server credentials whose handshake does not finish until release is called.
type gatedCreds struct {
	credentials.TransportCredentials
	entered, released chan struct{}
	enter, release    func()
}

func newGatedCreds() gatedCreds {
	c := gatedCreds{entered: make(chan struct{}), released: make(chan struct{})}
	c.enter = sync.OnceFunc(func() { close(c.entered) })
	c.release = sync.OnceFunc(func() { close(c.released) })
	return c
}

func (c gatedCreds) ServerHandshake(net.Conn) (net.Conn, credentials.AuthInfo, error) {
	c.enter()
	<-c.released
	return nil, nil, errors.New("released")
}

func (c gatedCreds) Info() credentials.ProtocolInfo          { return credentials.ProtocolInfo{} }
func (c gatedCreds) Clone() credentials.TransportCredentials { return c }

// startHandshake serves srv, which must use creds, and starts a handshake with it. Stopping srv
// waits for that handshake, which does not finish until creds are released.
func startHandshake(t *testing.T, srv *grpc.Server, creds gatedCreds) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NoError(t, err)
	go func() { _ = srv.Serve(l) }()
	conn, err := net.Dial("tcp", l.Addr().String())
	assert.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	assert.ChannelHasItem(t, creds.entered)
}

// While one gRPC server is still stopping, the other gRPC servers are stopped, no new gRPC server
// is accepted, and components are not stopped yet.
func TestGrpcServerStopStalled(t *testing.T) {
	s := newShutdownTestServer(t, drainDuration, false)
	streams := make(chan context.Context, 1)
	s.grpcServer.RegisterService(&holdService, streams)
	creds := newGatedCreds()
	s.secureGrpcServer = grpc.NewServer(grpc.Creds(creds))
	componentStopped := make(chan struct{})
	onComponentStop(s, func() { close(componentStopped) })
	stop := startServer(t, s)
	// Cleanups run last first: release the handshake before stopping.
	t.Cleanup(creds.release)
	streamCtx := openHoldStream(t, s.grpcServer, streams)
	lateServer := newHoldServer(t, streams)
	assert.Equal(t, s.addLateCertGrpcServer(lateServer), true)
	lateStreamCtx := openHoldStream(t, lateServer, streams)
	startHandshake(t, s.secureGrpcServer, creds)

	go stop()
	assert.ChannelHasItem(t, streamCtx.Done())
	assert.ChannelHasItem(t, lateStreamCtx.Done())
	assert.Equal(t, s.addLateCertGrpcServer(newHoldServer(t, nil)), false)
	assert.ChannelIsEmpty(t, componentStopped)
	creds.release()
	assert.ChannelHasItem(t, componentStopped)
}
