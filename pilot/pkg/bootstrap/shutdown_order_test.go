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
	"istio.io/istio/pkg/test"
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

func newShutdownTestServer(t *testing.T, shutdownDuration time.Duration) *Server {
	t.Helper()
	args := NewPilotArgs(func(p *PilotArgs) {
		p.Namespace = "istio-system"
		p.ServerOptions = DiscoveryServerOptions{HTTPAddr: ":0", MonitoringAddr: ":0", GRPCAddr: ":0"}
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

// Components tear down state that xDS streams are served from, so they must not be stopped
// while a gRPC server still has a stream open.
func TestComponentsStopAfterGrpc(t *testing.T) {
	for _, tt := range []struct {
		name               string
		grpc, secure, late bool
		// Streams in these tests are never closed by the client. The plaintext server drains them
		// until shutdownDuration elapses. The secure servers must close them without waiting for it.
		shutdownDuration time.Duration
	}{
		{name: "grpc", grpc: true, shutdownDuration: 200 * time.Millisecond},
		{name: "secure", secure: true, shutdownDuration: time.Hour},
		{name: "late", late: true, shutdownDuration: time.Hour},
		{name: "grpc and late", grpc: true, late: true, shutdownDuration: 200 * time.Millisecond},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newShutdownTestServer(t, tt.shutdownDuration)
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

			if tt.grpc {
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

// Closing stop while a component is still starting stops that component, so Start returns.
func TestStartCancelled(t *testing.T) {
	s := newShutdownTestServer(t, 200*time.Millisecond)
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
	release           func()
}

func newGatedCreds() gatedCreds {
	c := gatedCreds{entered: make(chan struct{}), released: make(chan struct{})}
	c.release = sync.OnceFunc(func() { close(c.released) })
	return c
}

func (c gatedCreds) ServerHandshake(net.Conn) (net.Conn, credentials.AuthInfo, error) {
	close(c.entered)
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
	s := newShutdownTestServer(t, 200*time.Millisecond)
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
	startHandshake(t, s.secureGrpcServer, creds)

	go stop()
	assert.ChannelHasItem(t, streamCtx.Done())
	assert.Equal(t, s.addLateCertGrpcServer(newHoldServer(t, nil)), false)
	assert.ChannelIsEmpty(t, componentStopped)
	creds.release()
	assert.ChannelHasItem(t, componentStopped)
}

// A gRPC server that does not stop holds up components only until grpcStopTimeout elapses.
func TestGrpcServerStopTimeout(t *testing.T) {
	test.SetForTest(t, &grpcStopTimeout, 100*time.Millisecond)
	s := newShutdownTestServer(t, 200*time.Millisecond)
	creds := newGatedCreds()
	s.secureGrpcServer = grpc.NewServer(grpc.Creds(creds))
	componentStopped := make(chan struct{})
	onComponentStop(s, func() { close(componentStopped) })
	stop := startServer(t, s)
	t.Cleanup(creds.release)
	startHandshake(t, s.secureGrpcServer, creds)

	go stop()
	assert.ChannelHasItem(t, componentStopped)
}
