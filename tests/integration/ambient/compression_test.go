//go:build integ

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

package ambient

import (
	"fmt"
	"net/http"
	"testing"

	"istio.io/istio/pkg/config/mesh"
	"istio.io/istio/pkg/test/framework"
	"istio.io/istio/pkg/test/framework/components/crd"
	"istio.io/istio/pkg/test/framework/components/echo/util/compression"
	"istio.io/istio/pkg/test/framework/components/namespace"
)

func TestWaypointResponseCompression(t *testing.T) {
	framework.NewTest(t).Run(func(t framework.TestContext) {
		source := apps.Captured[0]
		destination := apps.ServiceAddressedWaypoint[0]
		ns := destination.Config().Namespace.Name()
		attachment := fmt.Sprintf("  targetRefs:\n  - kind: Service\n    name: %s", destination.Config().Service)
		compression.Run(t, source, "http://"+destination.Config().Service+"."+ns+".svc.cluster.local:80", ns, attachment)
	})
}

func TestWaypointResponseCompressionDefaults(t *testing.T) {
	framework.NewTest(t).Run(func(t framework.TestContext) {
		crd.DeployGatewayAPIOrSkip(t)
		source := apps.Captured[0]
		destination := apps.ServiceAddressedWaypoint[0]
		ns := destination.Config().Namespace.Name()
		hostingNS := namespace.NewOrFail(t, namespace.Config{Prefix: "compression-waypoint", Inject: false})
		// Install this before starting the waypoint so its initial configuration includes the hosting default.
		t.ConfigIstio().YAML(hostingNS.Name(), compression.DefaultPolicy("compression-hosting-default", compression.Brotli)).ApplyOrFail(t)
		t.ConfigKube().YAML(hostingNS.Name(), `apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: compression-defaults
  annotations:
    networking.istio.io/service-type: ClusterIP
spec:
  gatewayClassName: istio-waypoint
  listeners:
  - name: mesh
    port: 15008
    protocol: HBONE
    allowedRoutes:
      namespaces:
        from: All
`).ApplyOrFail(t)
		t.ConfigKube().YAML(ns, fmt.Sprintf(`apiVersion: v1
kind: Service
metadata:
  name: compression-defaults
  labels:
    istio.io/use-waypoint: compression-defaults
    istio.io/use-waypoint-namespace: %s
spec:
  selector:
    app: %s
  ports:
  - name: http
    port: 80
    targetPort: %d
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: compression-defaults
spec:
  parentRefs:
  - group: ""
    kind: Service
    name: compression-defaults
  rules:
  - backendRefs:
    - name: compression-defaults
      port: 80
    filters:
    - type: ResponseHeaderModifier
      responseHeaderModifier:
        set:
        - name: X-Compression-Waypoint
          value: compression-defaults
`, hostingNS.Name(), destination.Config().Service, destination.PortForName("http").WorkloadPort)).ApplyOrFail(t)
		target := "http://compression-defaults." + ns + ".svc.cluster.local:80"
		marker := http.Header{"X-Compression-Waypoint": {"compression-defaults"}}
		t.NewSubTest("hosting namespace default ignored").Run(func(t framework.TestContext) {
			compression.CheckDefault(t, source, target, compression.Identity, marker)
		})
		localPolicy := compression.DefaultPolicy("compression-service-namespace-default", compression.Gzip)
		t.ConfigIstio().YAML(ns, localPolicy).ApplyOrFail(t)
		t.NewSubTest("service namespace default").Run(func(t framework.TestContext) {
			compression.CheckDefault(t, source, target, compression.Gzip, marker)
		})
		cfg, err := i.MeshConfig()
		if err != nil {
			t.Fatal(err)
		}
		root := cfg.GetRootNamespace()
		if root == "" {
			root = mesh.DefaultMeshConfig().RootNamespace
		}
		t.ConfigIstio().YAML(root, compression.DefaultPolicy("compression-mesh-default", compression.Zstd)).ApplyOrFail(t)
		t.NewSubTest("service namespace overrides mesh default").Run(func(t framework.TestContext) {
			compression.CheckDefault(t, source, target, compression.Gzip, marker)
		})
		t.ConfigIstio().YAML(ns, localPolicy).DeleteOrFail(t)
		t.NewSubTest("mesh fallback ignores hosting default").Run(func(t framework.TestContext) {
			compression.CheckDefault(t, source, target, compression.Zstd, marker)
		})
	})
}
