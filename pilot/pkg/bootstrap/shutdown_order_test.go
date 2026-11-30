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
	conn, err := grpc.NewClient(l.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	assert.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	_, err = conn.NewStream(ctx, &holdService.Streams[0], "/istio.test.Hold/Hold")
	assert.NoError(t, err)
	return assert.ChannelHasItem(t, streams)
}

func newShutdownTestServer(t *testing.T) *Server {
	t.Helper()
	args := NewPilotArgs(func(p *PilotArgs) {
		p.Namespace = "istio-system"
		p.ServerOptions = DiscoveryServerOptions{HTTPAddr: ":0", MonitoringAddr: ":0", GRPCAddr: ":0"}
		p.RegistryOptions = RegistryOptions{FileDir: t.TempDir()}
		// Streams in these tests are never closed by the client, so a drained gRPC server only
		// stops when this elapses.
		p.ShutdownDuration = 200 * time.Millisecond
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

// Components tear down state that xDS streams are served from, so they must not be stopped
// while a gRPC server still has a stream open.
func TestComponentsStopAfterGrpc(t *testing.T) {
	for _, tt := range []struct {
		name       string
		grpc, late bool
	}{
		{name: "grpc", grpc: true},
		{name: "late", late: true},
		{name: "grpc and late", grpc: true, late: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newShutdownTestServer(t)
			streams := make(chan context.Context, 1)
			s.grpcServer.RegisterService(&holdService, streams)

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

			if tt.grpc {
				streamCtxs = append(streamCtxs, openHoldStream(t, s.grpcServer, streams))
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

// A gRPC server must not start serving once shutdown has started: nothing would stop it.
func TestLateCertGrpcServerRefusedAfterStop(t *testing.T) {
	s := newShutdownTestServer(t)
	stopped := make(chan struct{})
	onComponentStop(s, func() { close(stopped) })
	stop := startServer(t, s)
	assert.Equal(t, s.addLateCertGrpcServer(newHoldServer(t, nil)), true)

	go stop()
	assert.ChannelHasItem(t, stopped)
	assert.Equal(t, s.addLateCertGrpcServer(newHoldServer(t, nil)), false)
}

// Closing stop while a component is still starting stops that component, so Start returns.
func TestStartCancelled(t *testing.T) {
	s := newShutdownTestServer(t)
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

// A component that fails to start stops the components started before it.
func TestStartFailureStopsComponents(t *testing.T) {
	s := newShutdownTestServer(t)
	stopped := make(chan struct{})
	onComponentStop(s, func() { close(stopped) })
	s.addStartFunc("failing", func(<-chan struct{}) error {
		return errors.New("failed")
	})

	assert.Error(t, s.Start(make(chan struct{})))
	assert.ChannelHasItem(t, stopped)
	s.WaitUntilCompletion()
}

// gatedCreds are server credentials whose handshake does not finish until released.
type gatedCreds struct {
	credentials.TransportCredentials
	entered, release chan struct{}
}

func (c gatedCreds) ServerHandshake(net.Conn) (net.Conn, credentials.AuthInfo, error) {
	close(c.entered)
	<-c.release
	return nil, nil, errors.New("released")
}

func (c gatedCreds) Info() credentials.ProtocolInfo          { return credentials.ProtocolInfo{} }
func (c gatedCreds) Clone() credentials.TransportCredentials { return c }

// Stopping a gRPC server waits for its handshakes in progress. That must not hold up stopping
// the other gRPC servers, and components still wait for all of them.
func TestGrpcServersStopConcurrently(t *testing.T) {
	s := newShutdownTestServer(t)
	streams := make(chan context.Context, 1)
	s.grpcServer.RegisterService(&holdService, streams)
	creds := gatedCreds{entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(creds.release) })
	s.secureGrpcServer = grpc.NewServer(grpc.Creds(creds))
	componentStopped := make(chan struct{})
	onComponentStop(s, func() { close(componentStopped) })
	stop := startServer(t, s)
	// Cleanups run last first: stop only returns once the handshake has been released.
	t.Cleanup(release)

	streamCtx := openHoldStream(t, s.grpcServer, streams)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NoError(t, err)
	go func() { _ = s.secureGrpcServer.Serve(l) }()
	conn, err := net.Dial("tcp", l.Addr().String())
	assert.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	assert.ChannelHasItem(t, creds.entered)

	go stop()
	assert.ChannelHasItem(t, streamCtx.Done())
	assert.ChannelIsEmpty(t, componentStopped)
	release()
	assert.ChannelHasItem(t, componentStopped)
}
