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

package pilot

import (
	"fmt"
	"testing"

	"istio.io/istio/pkg/config/mesh"
	"istio.io/istio/pkg/test/framework"
	"istio.io/istio/pkg/test/framework/components/crd"
	"istio.io/istio/pkg/test/framework/components/echo"
	"istio.io/istio/pkg/test/framework/components/echo/common/ports"
	"istio.io/istio/pkg/test/framework/components/echo/deployment"
	"istio.io/istio/pkg/test/framework/components/echo/util/compression"
	"istio.io/istio/pkg/test/framework/components/namespace"
)

func TestInboundResponseCompression(t *testing.T) {
	framework.NewTest(t).Run(func(t framework.TestContext) {
		source := apps.Naked[0]
		ns := apps.Namespace.Name()
		t.NewSubTest("sidecar").Run(func(t framework.TestContext) {
			compression.Run(t, source, "http://b."+ns+".svc.cluster.local:80", ns, "  selector:\n    matchLabels:\n      app: b")
		})
		t.NewSubTest("istio gateway").Run(func(t framework.TestContext) {
			ingress := i.IngressFor(source.Config().Cluster)
			gatewayLabel := i.Settings().IngressGatewayIstioLabel
			if gatewayLabel == "" {
				gatewayLabel = "ingressgateway"
			}
			cfg := fmt.Sprintf(`apiVersion: networking.istio.io/v1
kind: Gateway
metadata:
  name: response-compression
spec:
  selector:
    istio: %s
  servers:
  - port: {number: 80, name: http, protocol: HTTP}
    hosts: ["*"]
---
apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: response-compression
spec:
  hosts: ["*"]
  gateways: [response-compression]
  http:
  - route:
    - destination:
        host: b.%s.svc.cluster.local
        port: {number: 80}
`, gatewayLabel, ns)
			t.ConfigIstio().YAML(ns, cfg).ApplyOrFail(t)
			destination := fmt.Sprintf("http://%s.%s.svc.cluster.local:80", ingress.ServiceName(), ingress.Namespace())
			attachment := fmt.Sprintf("  selector:\n    matchLabels:\n      istio: %s", gatewayLabel)
			compression.Run(t, source, destination, ingress.Namespace(), attachment)
		})
		t.NewSubTest("gateway API").Run(func(t framework.TestContext) {
			crd.DeployGatewayAPIOrSkip(t)
			cfg := fmt.Sprintf(`apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: response-compression
spec:
  gatewayClassName: %s
  listeners:
  - name: http
    port: 80
    protocol: HTTP
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: response-compression
spec:
  parentRefs:
  - name: response-compression
  rules:
  - backendRefs:
    - name: b
      port: 80
`, i.Settings().GatewayClassName)
			t.ConfigIstio().YAML(ns, cfg).ApplyOrFail(t)
			attachment := "  targetRefs:\n  - group: gateway.networking.k8s.io\n    kind: Gateway\n    name: response-compression"
			compression.Run(t, source, "http://response-compression-istio."+ns+".svc.cluster.local:80", ns, attachment)
		})
	})
}

func TestInboundResponseCompressionDefaults(t *testing.T) {
	framework.NewTest(t).Run(func(t framework.TestContext) {
		source := apps.Naked[0]
		ns := apps.Namespace.Name()
		otherNS := namespace.NewOrFail(t, namespace.Config{Prefix: "compression-defaults", Inject: true})
		other := deployment.New(t, source.Config().Cluster).WithConfig(echo.Config{
			Namespace: otherNS, Service: "compression-defaults", Ports: echo.Ports{ports.HTTP},
		}).BuildOrFail(t)[0]
		localURL := "http://b." + ns + ".svc.cluster.local:80"
		otherURL := "http://" + other.Config().Service + "." + otherNS.Name() + ".svc.cluster.local:80"
		cfg, err := i.MeshConfig()
		if err != nil {
			t.Fatal(err)
		}
		root := cfg.GetRootNamespace()
		if root == "" {
			root = mesh.DefaultMeshConfig().RootNamespace
		}
		localPolicy := compression.DefaultPolicy("compression-namespace-default", compression.Gzip)
		t.ConfigIstio().YAML(ns, localPolicy).ApplyOrFail(t)
		t.NewSubTest("namespace isolation").Run(func(t framework.TestContext) {
			compression.CheckDefault(t, source, localURL, compression.Gzip, nil)
			compression.CheckDefault(t, source, otherURL, compression.Identity, nil)
		})
		t.ConfigIstio().YAML(root, compression.DefaultPolicy("compression-mesh-default", compression.Zstd)).ApplyOrFail(t)
		t.NewSubTest("mesh default and namespace override").Run(func(t framework.TestContext) {
			compression.CheckDefault(t, source, otherURL, compression.Zstd, nil)
			compression.CheckDefault(t, source, localURL, compression.Gzip, nil)
		})
		t.ConfigIstio().YAML(ns, localPolicy).DeleteOrFail(t)
		t.NewSubTest("mesh fallback after deletion").Run(func(t framework.TestContext) {
			compression.CheckDefault(t, source, localURL, compression.Zstd, nil)
		})
	})
}
