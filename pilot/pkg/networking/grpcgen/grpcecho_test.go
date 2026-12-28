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
package grpcgen_test

import (
	"context"
	"fmt"
	"math"
	"net"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/orca"
	_ "google.golang.org/grpc/xds" // To install the xds resolvers and balancers.

	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/test/xds"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/protocol"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/test/echo"
	"istio.io/istio/pkg/test/echo/common"
	"istio.io/istio/pkg/test/echo/proto"
	"istio.io/istio/pkg/test/echo/server/endpoint"
	"istio.io/istio/pkg/test/util/retry"
)

type echoCfg struct {
	version   string
	namespace string
	tls       bool
}

type configGenTest struct {
	*testing.T
	endpoints []endpoint.Instance
	ds        *xds.FakeDiscoveryServer
	xdsPort   int
}

// newConfigGenTest creates a FakeDiscoveryServer that listens for gRPC on grpcXdsAddr
// For each of the given servers, we serve echo (only supporting Echo, no ForwardEcho) and
// create a corresponding WorkloadEntry. The WorkloadEntry will have the given format:
//
//	meta:
//	  name: echo-{generated portnum}-{server.version}
//	  namespace: {server.namespace or "default"}
//	  labels: {"app": "grpc", "version": "{server.version}"}
//	spec:
//	  address: {grpcEchoHost}
//	  ports:
//	    grpc: {generated portnum}
func newConfigGenTest(t *testing.T, discoveryOpts xds.FakeOptions, servers ...echoCfg) *configGenTest {
	if runtime.GOOS == "darwin" && len(servers) > 1 {
		// TODO always skip if this breaks anywhere else
		t.Skip("cannot use 127.0.0.2-255 on OSX without manual setup")
	}

	cgt := &configGenTest{T: t}
	wg := sync.WaitGroup{}
	var cfgs []config.Config

	discoveryOpts.ListenerBuilder = func() (net.Listener, error) {
		return net.Listen("tcp", "127.0.0.1:0")
	}
	// Start XDS server
	cgt.ds = xds.NewFakeDiscoveryServer(t, discoveryOpts)
	_, xdsPorts, _ := net.SplitHostPort(cgt.ds.Listener.Addr().String())
	xdsPort, _ := strconv.Atoi(xdsPorts)
	cgt.xdsPort = xdsPort
	for i, s := range servers {
		if s.namespace == "" {
			s.namespace = "default"
		}
		// TODO this breaks without extra ifonfig aliases on OSX, and probably elsewhere
		ip := fmt.Sprintf("127.0.0.%d", i+1)

		ep, err := endpoint.New(endpoint.Config{
			Port: &common.Port{
				Name:             "grpc",
				Port:             0,
				Protocol:         protocol.GRPC,
				XDSServer:        true,
				XDSReadinessTLS:  s.tls,
				XDSTestBootstrap: GRPCBootstrap("echo-"+s.version, s.namespace, ip, xdsPort),
			},
			ListenerIP: ip,
			Version:    s.version,
			ReportRequest: func() {
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		if err := ep.Start(func() {
			wg.Done()
		}); err != nil {
			t.Fatal(err)
		}

		cfgs = append(cfgs, makeWE(s, ip, ep.GetConfig().Port.Port))
		cgt.endpoints = append(cgt.endpoints, ep)
		t.Cleanup(func() {
			if err := ep.Close(); err != nil {
				t.Errorf("failed to close endpoint %s: %v", ip, err)
			}
		})
	}
	for _, cfg := range cfgs {
		if _, err := cgt.ds.Env().Create(cfg); err != nil {
			t.Fatalf("failed to create config %v: %v", cfg.Name, err)
		}
	}
	// we know onReady will get called because there are internal timeouts for this
	wg.Wait()
	return cgt
}

func makeWE(s echoCfg, host string, port int) config.Config {
	ns := "default"
	if s.namespace != "" {
		ns = s.namespace
	}
	return config.Config{
		Meta: config.Meta{
			Name:             fmt.Sprintf("echo-%d-%s", port, s.version),
			Namespace:        ns,
			GroupVersionKind: gvk.WorkloadEntry,
			Labels: map[string]string{
				"app":     "echo",
				"version": s.version,
			},
		},
		Spec: &networking.WorkloadEntry{
			Address: host,
			Ports:   map[string]uint32{"grpc": uint32(port)},
		},
	}
}

func (t *configGenTest) dialEcho(addr string) *echo.Client {
	resolver := resolverForTest(t, t.xdsPort, "default")
	out, err := echo.New(addr, nil, grpc.WithResolvers(resolver))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestTrafficShifting(t *testing.T) {
	t.Skip("https://github.com/istio/istio/issues/53202")
	tt := newConfigGenTest(t, xds.FakeOptions{
		KubernetesObjectString: `
apiVersion: v1
kind: Service
metadata:
  labels:
    app: echo-app
  name: echo-app
  namespace: default
spec:
  clusterIP: 1.2.3.4
  selector:
    app: echo
  ports:
  - name: grpc
    targetPort: grpc
    port: 7070
`,
		ConfigString: `
apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata:
  name: echo-dr
  namespace: default
spec:
  host: echo-app.default.svc.cluster.local
  subsets:
    - name: v1
      labels:
        version: v1
    - name: v2
      labels:
        version: v2
---
apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: echo-vs
  namespace: default
spec:
  hosts:
  - echo-app.default.svc.cluster.local
  http:
  - route:
    - destination:
        host: echo-app.default.svc.cluster.local
        subset: v1
      weight: 20
    - destination:
        host: echo-app.default.svc.cluster.local
        subset: v2
      weight: 80

`,
	}, echoCfg{version: "v1"}, echoCfg{version: "v2"})

	retry.UntilSuccessOrFail(tt.T, func() error {
		cw := tt.dialEcho("xds:///echo-app.default.svc.cluster.local:7070")
		distribution := map[string]int{}
		for i := 0; i < 100; i++ {
			res, err := cw.Echo(context.Background(), &proto.EchoRequest{Message: "needle"})
			if err != nil {
				return err
			}
			distribution[res.Version]++
		}

		if err := expectAlmost(distribution["v1"], 20, 10); err != nil {
			return err
		}
		if err := expectAlmost(distribution["v2"], 80, 10); err != nil {
			return err
		}
		return nil
	}, retry.Timeout(5*time.Second), retry.Delay(0))
}

func TestMtls(t *testing.T) {
	t.Skip("https://github.com/istio/istio/issues/53202")
	tt := newConfigGenTest(t, xds.FakeOptions{
		KubernetesObjectString: `
apiVersion: v1
kind: Service
metadata:
  labels:
    app: echo-app
  name: echo-app
  namespace: default
spec:
  clusterIP: 1.2.3.4
  selector:
    app: echo
  ports:
  - name: grpc
    targetPort: grpc
    port: 7070
`,
		ConfigString: `
apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata:
  name: echo-dr
  namespace: default
spec:
  host: echo-app.default.svc.cluster.local
  trafficPolicy:
    tls:
      mode: ISTIO_MUTUAL
---
apiVersion: security.istio.io/v1
kind: PeerAuthentication
metadata:
  name: default
  namespace: default
spec:
  mtls:
    mode: STRICT
`,
	}, echoCfg{version: "v1", tls: true})

	// ensure we can make 10 consecutive successful requests
	retry.UntilSuccessOrFail(tt.T, func() error {
		cw := tt.dialEcho("xds:///echo-app.default.svc.cluster.local:7070")
		for i := 0; i < 10; i++ {
			_, err := cw.Echo(context.Background(), &proto.EchoRequest{Message: "needle"})
			if err != nil {
				return err
			}
		}
		return nil
	}, retry.Timeout(5*time.Second), retry.Delay(0))
}

func TestFault(t *testing.T) {
	tt := newConfigGenTest(t, xds.FakeOptions{
		KubernetesObjectString: `
apiVersion: v1
kind: Service
metadata:
  labels:
    app: echo-app
  name: echo-app
  namespace: default
spec:
  clusterIP: 1.2.3.4
  selector:
    app: echo
  ports:
  - name: grpc
    targetPort: grpc
    port: 7071
`,
		ConfigString: `
apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: echo-delay
spec:
  hosts:
  - echo-app.default.svc.cluster.local
  http:
  - fault:
      delay:
        percent: 100
        fixedDelay: 100ms
    route:
    - destination:
        host: echo-app.default.svc.cluster.local
`,
	}, echoCfg{version: "v1"})
	c := tt.dialEcho("xds:///echo-app.default.svc.cluster.local:7071")

	// without a delay it usually takes ~500us
	st := time.Now()
	_, err := c.Echo(context.Background(), &proto.EchoRequest{})
	duration := time.Since(st)
	if err != nil {
		t.Fatal(err)
	}
	if duration < time.Millisecond*100 {
		t.Fatalf("expected to take over 1s but took %v", duration)
	}

	// TODO test timeouts, aborts
}

// orcaEchoServer is a minimal echo server that attaches a fixed ORCA load report to each response.
type orcaEchoServer struct {
	proto.UnimplementedEchoTestServiceServer
	version     string
	utilization float64
	locality    string
}

func (s *orcaEchoServer) Echo(ctx context.Context, _ *proto.EchoRequest) (*proto.EchoResponse, error) {
	recorder := orca.CallMetricsRecorderFromContext(ctx)
	recorder.SetApplicationUtilization(s.utilization)
	recorder.SetQPS(100)
	return &proto.EchoResponse{Message: s.version}, nil
}

// TestBackendUtilization verifies that a real gRPC client accepts the generated cluster and shifts
// traffic towards the backends reporting lower utilization.
func TestBackendUtilization(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("cannot use 127.0.0.2-255 on OSX without manual setup")
	}
	t.Run("single locality", func(t *testing.T) {
		testBackendUtilization(t, "", []*orcaEchoServer{
			{version: "idle", utilization: 0.1},
			{version: "busy", utilization: 0.9},
		}, map[string]int{
			// The weights are 100/0.1 and 100/0.9, a 9:1 split.
			"idle": 90,
			"busy": 10,
		})
	})
	t.Run("locality weights", func(t *testing.T) {
		testBackendUtilization(t, `
      localityLbSetting:
        distribute:
        - from: "*"
          to:
            region1: 40
            region2: 60
`, []*orcaEchoServer{
			{version: "region1-idle", utilization: 0.1, locality: "region1"},
			{version: "region1-busy", utilization: 0.9, locality: "region1"},
			{version: "region2-busy", utilization: 0.9, locality: "region2"},
		}, map[string]int{
			// The utilization only decides the 9:1 split inside region1. If it decided the split between
			// the regions as well, this would be about 82, 9 and 9.
			"region1-idle": 36,
			"region1-busy": 4,
			"region2-busy": 60,
		})
	})
}

// testBackendUtilization sends requests to the given backends until the share of each one, in
// percent, is close to want. extraConfig is appended to the load balancer settings.
func testBackendUtilization(t *testing.T, extraConfig string, backends []*orcaEchoServer, want map[string]int) {
	tt := newConfigGenTest(t, xds.FakeOptions{
		KubernetesObjectString: `
apiVersion: v1
kind: Service
metadata:
  labels:
    app: echo-app
  name: echo-app
  namespace: default
spec:
  clusterIP: 1.2.3.4
  selector:
    app: echo
  ports:
  - name: grpc
    targetPort: grpc
    port: 7072
`,
		ConfigString: `
apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata:
  name: echo-dr
  namespace: default
spec:
  host: echo-app.default.svc.cluster.local
  trafficPolicy:
    loadBalancer:
      backendUtilization:
        weightStabilizationPeriod: 0.1s
        weightUpdatePeriod: 0.1s` + extraConfig,
	})

	for i, s := range backends {
		ip := fmt.Sprintf("127.0.0.%d", i+1)
		lis, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
		if err != nil {
			t.Fatal(err)
		}
		srv := grpc.NewServer(orca.CallMetricsServerOption(nil))
		proto.RegisterEchoTestServiceServer(srv, s)
		go srv.Serve(lis) // nolint: errcheck
		t.Cleanup(srv.Stop)

		we := makeWE(echoCfg{version: s.version}, ip, lis.Addr().(*net.TCPAddr).Port)
		we.Spec.(*networking.WorkloadEntry).Locality = s.locality
		if _, err := tt.ds.Env().Create(we); err != nil {
			t.Fatalf("failed to create config %v: %v", we.Name, err)
		}
	}

	cw := tt.dialEcho("xds:///echo-app.default.svc.cluster.local:7072")
	retry.UntilSuccessOrFail(t, func() error {
		distribution := map[string]int{}
		for i := 0; i < 1000; i++ {
			res, err := cw.Echo(context.Background(), &proto.EchoRequest{Message: "needle"})
			if err != nil {
				return err
			}
			distribution[res.RawContent]++
		}
		for version, percent := range want {
			// Below the smallest expected share, so that a backend without any traffic fails the test.
			if err := expectAlmost(distribution[version]/10, percent, 3); err != nil {
				return fmt.Errorf("%s: %v (distribution: %v)", version, err, distribution)
			}
		}
		return nil
	}, retry.Timeout(20*time.Second), retry.Delay(100*time.Millisecond))
}

func expectAlmost(got, want, tolerance int) error {
	if math.Abs(float64(want-got)) > float64(tolerance) {
		return fmt.Errorf("expected within %d of %d but got %d", tolerance, want, got)
	}
	return nil
}
