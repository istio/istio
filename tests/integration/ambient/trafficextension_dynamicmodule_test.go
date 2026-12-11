//go:build integ

// Copyright Istio Authors. All Rights Reserved.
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
	"testing"

	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/test/framework"
	"istio.io/istio/pkg/test/framework/components/crd"
	"istio.io/istio/pkg/test/framework/components/echo/check"
	"istio.io/istio/pkg/test/util/retry"
)

func TestTrafficExtension_DynamicModuleConfigurations(t *testing.T) {
	framework.NewFullTest(t).Run(func(t framework.TestContext) {
		skipIfGatewayAPIUnsupported(t)
		const image = "testing/dynamic-modules/header-injector"
		// The module sets the response header named in its config, which shows that the config reached it.
		const injectedHeader = "x-resp-dynamic-injection"
		if err := registry.SetupTagMap(map[string]string{image + ":integration": "0.0.1"}); err != nil {
			t.Fatal(err)
		}
		moduleURL := fmt.Sprintf("oci://%s/%s:integration", registry.Address(), image)
		crd.DeployGatewayAPIOrSkip(t)
		t.ConfigIstio().EvalFile(apps.Namespace.Name(), map[string]any{"To": GetTarget().Instances()}, "testdata/gateway-api.yaml").ApplyOrFail(t)
		for _, tc := range []struct{ name, targetType, targetName, hostname string }{
			{
				"gateway", "gateway", GetTarget().ServiceName() + "-gateway",
				fmt.Sprintf("%s-gateway-istio.%s.svc.cluster.local", GetTarget().ServiceName(), apps.Namespace.Name()),
			},
			{"waypoint", "gateway", constants.DefaultNamespaceWaypoint, ""},
			{"service", "service", GetTarget().Instances().ServiceName(), ""},
		} {
			t.NewSubTest(tc.name).Run(func(t framework.TestContext) {
				kind, group, targetName := getTargetRefValues(tc.targetType, tc.targetName)
				name := "dynamic-module-" + tc.name
				args := map[string]any{
					"TrafficExtensionName": name, "ModuleURL": moduleURL,
					"TargetKind": kind, "TargetGroup": group, "TargetName": targetName,
					"ResponseHeader": injectedHeader,
				}
				t.ConfigIstio().EvalFile(apps.Namespace.Name(), args, "testdata/trafficextension-dynamicmodule.yaml").ApplyOrFail(t)
				if tc.hostname != "" {
					sendTrafficToHostname(t, check.ResponseHeader(injectedHeader, "0.0.1"), tc.hostname)
				} else {
					sendTraffic(t, check.ResponseHeader(injectedHeader, "0.0.1"))
				}
				t.ConfigIstio().EvalFile(apps.Namespace.Name(), args, "testdata/trafficextension-dynamicmodule.yaml").DeleteOrFail(t)
				if tc.hostname != "" {
					sendTrafficToHostname(t, check.ResponseHeader(injectedHeader, ""), tc.hostname, retry.Converge(2))
				} else {
					sendTraffic(t, check.ResponseHeader(injectedHeader, ""), retry.Converge(2))
				}
			})
		}
	})
}
