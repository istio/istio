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

package uninstall

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	"istio.io/istio/operator/pkg/util/clog"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/schema/gvr"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test/util/assert"
)

func createResource(t *testing.T, c kube.CLIClient, kind schema.GroupVersionKind, ns, name string, labels map[string]string) {
	t.Helper()
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(kind)
	obj.SetNamespace(ns)
	obj.SetName(name)
	obj.SetUID(types.UID("uid-" + name))
	obj.SetLabels(labels)
	client, err := c.DynamicClientFor(kind, obj, "")
	assert.NoError(t, err)
	_, err = client.Create(t.Context(), obj, metav1.CreateOptions{})
	assert.NoError(t, err)
}

func pilotLabels(rev string) map[string]string {
	return map[string]string{
		"istio.io/rev":                              rev,
		"operator.istio.io/component":               "Pilot",
		"install.operator.istio.io/owning-resource": "mesh",
	}
}

func TestUninstallRevisionLeases(t *testing.T) {
	c := kube.NewFakeClient()
	const ns = "mesh-system"
	createResource(t, c, gvk.Deployment.Kubernetes(), ns, "istiod-1-27-3", pilotLabels("1-27-3"))
	createResource(t, c, gvk.Deployment.Kubernetes(), ns, "istiod-1-28-5", pilotLabels("1-28-5"))
	// Older istiod versions create these locks without labels.
	for _, name := range []string{
		"istio-gateway-deployment-1-27-3", "istio-gateway-status-leader-1-27-3",
		"istio-gateway-deployment-1-28-5", "istio-gateway-status-leader-1-28-5",
		"istio-status-leader", "other-1-27-3", "istio-gateway-deployment-1-27-30",
	} {
		createResource(t, c, gvk.Lease.Kubernetes(), ns, name, nil)
	}
	createResource(t, c, gvk.Lease.Kubernetes(), "other", "istio-gateway-deployment-1-27-3", nil)

	objects, err := GetPrunedResources(c, "mesh", "", "1-27-3", false)
	assert.NoError(t, err)
	assert.Equal(t, slices.Contains(PrunedResourcesSchemas(), gvk.Lease.Kubernetes()), false)
	var output bytes.Buffer
	logger := clog.NewConsoleLogger(&output, io.Discard, nil)
	assert.NoError(t, DeleteObjectsList(c, true, logger, objects))
	assert.Equal(t, strings.Contains(output.String(), "istio-gateway-status-leader-1-27-3"), true)
	fake := c.Dynamic().(*dynamicfake.FakeDynamicClient)
	for _, a := range fake.Actions() {
		if a.GetVerb() == "delete" || a.Matches("list", "leases") {
			t.Fatalf("unexpected dry-run action: %v", a)
		}
	}

	fake.PrependReactor("delete", "leases", func(a clienttesting.Action) (bool, runtime.Object, error) {
		del := a.(clienttesting.DeleteAction)
		uid := types.UID("uid-" + del.GetName())
		assert.Equal(t, del.GetDeleteOptions().Preconditions, &metav1.Preconditions{UID: &uid})
		return false, nil, nil
	})
	assert.NoError(t, DeleteObjectsList(c, false, logger, objects))
	remaining, err := c.Dynamic().Resource(gvr.Lease).List(t.Context(), metav1.ListOptions{})
	assert.NoError(t, err)
	names := slices.Map(remaining.Items, func(l unstructured.Unstructured) string { return l.GetNamespace() + "/" + l.GetName() })
	assert.Equal(t, slices.Sort(names), []string{
		"mesh-system/istio-gateway-deployment-1-27-30",
		"mesh-system/istio-gateway-deployment-1-28-5",
		"mesh-system/istio-gateway-status-leader-1-28-5",
		"mesh-system/istio-status-leader",
		"mesh-system/other-1-27-3",
		"other/istio-gateway-deployment-1-27-3",
	})
}

func TestUninstallGatewayOnlyKeepsLeases(t *testing.T) {
	c := kube.NewFakeClient()
	createResource(t, c, gvk.Deployment.Kubernetes(), "ns", "istiod-stable", pilotLabels("stable"))
	createResource(t, c, gvk.Deployment.Kubernetes(), "ns", "ingress", map[string]string{
		"istio.io/rev":                              "stable",
		"operator.istio.io/component":               "IngressGateways",
		"install.operator.istio.io/owning-resource": "gateways",
	})
	createResource(t, c, gvk.Lease.Kubernetes(), "ns", "istio-gateway-deployment-stable", nil)
	objects, err := GetPrunedResources(c, "gateways", "", "stable", false)
	assert.NoError(t, err)
	assert.Equal(t, len(objects), 1)
	assert.Equal(t, objects[0].Items[0].GetName(), "ingress")
}

func TestUninstallKeepsLeasesOnControlPlaneFailure(t *testing.T) {
	for _, resource := range []string{"deployments", "roles", "rolebindings"} {
		t.Run(resource, func(t *testing.T) {
			c := kube.NewFakeClient()
			for _, rev := range []string{"stable", "canary"} {
				createResource(t, c, gvk.Deployment.Kubernetes(), "ns", "istiod-"+rev, pilotLabels(rev))
				createResource(t, c, gvk.Lease.Kubernetes(), "ns", "istio-gateway-deployment-"+rev, nil)
			}
			for _, kind := range []string{"Role", "RoleBinding"} {
				createResource(t, c, rbacv1.SchemeGroupVersion.WithKind(kind), "ns", "istiod-stable", pilotLabels("stable"))
			}
			fake := c.Dynamic().(*dynamicfake.FakeDynamicClient)
			fake.PrependReactor("delete", resource, func(a clienttesting.Action) (bool, runtime.Object, error) {
				if a.(clienttesting.DeleteAction).GetName() == "istiod-stable" {
					return true, nil, errors.New("failed to delete " + resource)
				}
				return false, nil, nil
			})
			objects, err := GetPrunedResources(c, "mesh", "", "", false)
			assert.NoError(t, err)
			err = DeleteObjectsList(c, false, clog.NewDefaultLogger(), objects)
			assert.Error(t, err)
			assert.Equal(t, err.Error(), "failed to delete "+resource)
			leases, err := c.Dynamic().Resource(gvr.Lease).List(t.Context(), metav1.ListOptions{})
			assert.NoError(t, err)
			assert.Equal(t, len(leases.Items), 1)
			assert.Equal(t, leases.Items[0].GetName(), "istio-gateway-deployment-stable")
		})
	}
}

func TestUninstallLeaseErrors(t *testing.T) {
	const name = "istio-gateway-deployment-default"
	forbidden := kerrors.NewForbidden(gvr.Lease.GroupResource(), name, errors.New("denied"))
	failure := errors.New("API failure")
	for _, tt := range []struct {
		verb string
		err  error
	}{
		{"get", forbidden},
		{"delete", forbidden},
		{"get", failure},
		{"delete", failure},
	} {
		t.Run(tt.verb+"/"+tt.err.Error(), func(t *testing.T) {
			c := kube.NewFakeClient()
			createResource(t, c, gvk.Deployment.Kubernetes(), "ns", "istiod", pilotLabels("default"))
			createResource(t, c, gvk.Lease.Kubernetes(), "ns", name, nil)
			createResource(t, c, gvk.Lease.Kubernetes(), "ns", "istio-gateway-status-leader-default", nil)
			fake := c.Dynamic().(*dynamicfake.FakeDynamicClient)
			fake.PrependReactor(tt.verb, "leases", func(a clienttesting.Action) (bool, runtime.Object, error) {
				if a.(interface{ GetName() string }).GetName() == name {
					return true, nil, tt.err
				}
				return false, nil, nil
			})

			objects, err := GetPrunedResources(c, "mesh", "", "default", false)
			if tt.verb == "get" && tt.err == failure {
				assert.Equal(t, errors.Is(err, failure), true)
				return
			}
			assert.NoError(t, err)
			var warnings bytes.Buffer
			err = DeleteObjectsList(c, false, clog.NewConsoleLogger(io.Discard, &warnings, nil), objects)
			if tt.err == failure {
				assert.Error(t, err)
				assert.Equal(t, err.Error(), failure.Error())
			} else {
				assert.NoError(t, err)
				if tt.verb == "delete" {
					assert.Equal(t, strings.Contains(warnings.String(), name), true)
				}
			}
			_, err = c.Dynamic().Resource(gvr.Deployment).Namespace("ns").Get(t.Context(), "istiod", metav1.GetOptions{})
			assert.Equal(t, kerrors.IsNotFound(err), true)
			leases, err := c.Dynamic().Resource(gvr.Lease).List(t.Context(), metav1.ListOptions{})
			assert.NoError(t, err)
			assert.Equal(t, len(leases.Items), 1)
			assert.Equal(t, leases.Items[0].GetName(), name)
		})
	}
}
