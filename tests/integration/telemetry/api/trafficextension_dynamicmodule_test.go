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

package api

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/storage/names"

	"istio.io/istio/pkg/test/framework"
	"istio.io/istio/pkg/test/framework/components/echo/check"
	"istio.io/istio/pkg/test/util/retry"
	"istio.io/istio/pkg/util/sets"
)

const (
	dynamicModuleImageName      = "testing/dynamic-modules/header-injector"
	dynamicModuleInjectedHeader = "x-resp-dynamic-injection"
	dynamicModuleConfigFile     = "testdata/trafficextension-dynamicmodule.yaml"
)

// mapDynamicModuleTag points tag at one of the published image tags and returns its URL.
func mapDynamicModuleTag(t framework.TestContext, tag, publishedTag string) string {
	t.Helper()
	if err := registry.SetupTagMap(map[string]string{
		dynamicModuleImageName + ":" + tag: publishedTag,
	}); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("oci://%s/%s:%s", registry.Address(), dynamicModuleImageName, tag)
}

func installDynamicModuleTrafficExtension(t framework.TestContext, name, moduleURL, policy, header string) {
	t.Helper()
	t.ConfigIstio().EvalFile(apps.Namespace.Name(), map[string]any{
		"TrafficExtensionName": name,
		"TargetAppName":        GetTarget().ServiceName(),
		"ModuleURL":            moduleURL,
		"ImagePullPolicy":      policy,
		"ResponseHeader":       header,
	}, dynamicModuleConfigFile).ApplyOrFail(t)
}

func resetDynamicModuleTrafficExtension(t framework.TestContext, name, header string) {
	t.Helper()
	t.ConfigIstio().YAML(apps.Namespace.Name(), fmt.Sprintf(`apiVersion: extensions.istio.io/v1alpha1
kind: TrafficExtension
metadata:
  name: %s
`, name)).DeleteOrFail(t)
	sendTraffic(t, check.ResponseHeader(header, ""), retry.Converge(2))
}

// Exercise authenticated multi-platform OCI pulls and version changes through real traffic.
// The module sets the response header named in its plugin config, so the header also shows that
// Envoy receives the plugin config after the agent removes its envelope.
func TestTrafficExtension_DynamicModuleImagePullPolicy(t *testing.T) {
	framework.NewFullTest(t).Run(func(t framework.TestContext) {
		tag := names.SimpleNameGenerator.GenerateName("dynamic-policy-")
		name := names.SimpleNameGenerator.GenerateName("dynamic-policy-")
		var header string
		for _, tc := range []struct{ name, upstream, policy, expected string }{
			{"initial", "0.0.1", "", "0.0.1"},
			{"IfNotPresent", "0.0.2", "IfNotPresent", "0.0.1"},
			{"default", "0.0.2", "", "0.0.1"},
			{"Always", "0.0.2", "Always", "0.0.2"},
		} {
			// Update one resource in place. The header identifies the config revision and its value identifies the library.
			header = dynamicModuleInjectedHeader + "-" + strings.ToLower(tc.name)
			moduleURL := mapDynamicModuleTag(t, tag, tc.upstream)
			installDynamicModuleTrafficExtension(t, name, moduleURL, tc.policy, header)
			sendTraffic(t, check.ResponseHeader(header, tc.expected))
		}
		resetDynamicModuleTrafficExtension(t, name, header)
	})
}

// mismatchedArchitecture returns the architecture that the target's nodes do not run, so that a test
// can use a module built for the wrong one. It skips the test unless all nodes share one of the
// architectures the single-architecture modules are published for.
func mismatchedArchitecture(t framework.TestContext) string {
	t.Helper()
	architectures := sets.New[string]()
	for _, c := range GetTarget().Instances().Clusters() {
		nodes, err := c.Kube().CoreV1().Nodes().List(context.TODO(), metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for _, node := range nodes.Items {
			architectures.Insert(node.Status.NodeInfo.Architecture)
		}
	}
	switch {
	case architectures.Equals(sets.New("amd64")):
		return "arm64"
	case architectures.Equals(sets.New("arm64")):
		return "amd64"
	default:
		t.Skip("requires all nodes to be amd64 or all arm64, found ", sets.SortedList(architectures))
		return ""
	}
}

// A module built for another architecture must be rejected, and the rejected update must keep
// the previously working filter; it must not silently skip it or load the wrong library.
func TestTrafficExtension_DynamicModuleArchitectureMismatch(t *testing.T) {
	framework.NewFullTest(t).Run(func(t framework.TestContext) {
		wrongArchitecture := mismatchedArchitecture(t)
		name := names.SimpleNameGenerator.GenerateName("dynamic-architecture-")
		goodTag := names.SimpleNameGenerator.GenerateName("dynamic-good-")
		installDynamicModuleTrafficExtension(t, name, mapDynamicModuleTag(t, goodTag, "0.0.1"), "Always", dynamicModuleInjectedHeader)
		sendTraffic(t, check.ResponseHeader(dynamicModuleInjectedHeader, "0.0.1"))

		badTag := names.SimpleNameGenerator.GenerateName("dynamic-mismatch-")
		moduleURL := mapDynamicModuleTag(t, badTag, "0.0.1-"+wrongArchitecture)
		installDynamicModuleTrafficExtension(t, name, moduleURL, "Always", dynamicModuleInjectedHeader+"-rejected")
		for _, workload := range GetTarget().Instances().WorkloadsOrFail(t) {
			retry.UntilSuccessOrFail(t, func() error {
				sidecar := workload.Sidecar()
				if sidecar == nil {
					return fmt.Errorf("%s has no sidecar", workload.PodName())
				}
				logs, err := sidecar.Logs()
				if err != nil {
					return err
				}
				for _, line := range strings.Split(logs, "\n") {
					if strings.Contains(line, moduleURL) &&
						(strings.Contains(line, "no dynamic module image for linux/") || strings.Contains(line, "does not match linux/")) {
						return nil
					}
				}
				return fmt.Errorf("%s has not rejected the %s image", workload.PodName(), wrongArchitecture)
			}, retry.Delay(time.Second), retry.Timeout(80*time.Second))
		}
		sendTraffic(t, check.ResponseHeader(dynamicModuleInjectedHeader, "0.0.1"), retry.Converge(3))
		resetDynamicModuleTrafficExtension(t, name, dynamicModuleInjectedHeader)
	})
}
