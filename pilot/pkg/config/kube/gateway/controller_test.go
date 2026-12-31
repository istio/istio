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

package gateway

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8s "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"

	"istio.io/api/label"
	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/model/credentials"
	"istio.io/istio/pilot/pkg/networking/core"
	"istio.io/istio/pilot/pkg/serviceregistry/kube/controller"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/kclient/clienttest"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/env"
	"istio.io/istio/pkg/test/util/assert"
)

type backendTLSUpdater struct {
	model.XDSUpdater
	updates chan *model.PushRequest
}

func (u backendTLSUpdater) ConfigUpdate(req *model.PushRequest) {
	u.updates <- req
}

func TestBackendClientCertificateGrantUpdates(t *testing.T) {
	cert, err := os.ReadFile(filepath.Join(env.IstioSrc, "tests/testdata/certs/default/cert-chain.pem"))
	assert.NoError(t, err)
	key, err := os.ReadFile(filepath.Join(env.IstioSrc, "tests/testdata/certs/default/key.pem"))
	assert.NoError(t, err)
	gateway := &k8s.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: "ns"},
		Spec:       *gatewaySpec.DeepCopy(),
	}
	gateway.Spec.TLS = &k8s.GatewayTLSConfig{Backend: &k8s.GatewayBackendTLS{
		ClientCertificateRef: &k8s.SecretObjectReference{Name: "client", Namespace: ptr.Of(k8s.Namespace("certs"))},
	}}
	grant := &gatewayv1beta1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{Name: "client", Namespace: "certs"},
		Spec: gatewayv1beta1.ReferenceGrantSpec{
			From: []gatewayv1beta1.ReferenceGrantFrom{{Group: k8s.GroupName, Kind: "Gateway", Namespace: "ns"}},
			To:   []gatewayv1beta1.ReferenceGrantTo{{Group: "", Kind: "Secret", Name: ptr.Of(k8s.ObjectName("client"))}},
		},
	}
	kc := kube.NewFakeClient(gateway, grant,
		&k8s.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: "gwclass"}, Spec: *gatewayClassSpec},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "client", Namespace: "certs"},
			Type:       corev1.SecretTypeTLS,
			Data:       map[string][]byte{corev1.TLSCertKey: cert, corev1.TLSPrivateKeyKey: key},
		})
	setupClientCRDs(t, kc)
	stop := test.NewStop(t)
	updater := backendTLSUpdater{updates: make(chan *model.PushRequest, 20)}
	ctrl := NewController(kc, AlwaysReady, controller.Options{KrtDebugger: krt.GlobalDebugHandler}, updater)
	kc.RunAndWait(stop)
	go ctrl.Run(stop)
	ctrl.Reconcile(core.NewConfigGenTest(t, core.TestOptions{}).PushContext())
	kube.WaitForCacheSync("test", stop, ctrl.HasSynced)
	parent := types.NamespacedName{Namespace: "ns", Name: "edge"}
	credential := "kubernetes-gateway://certs/client"
	assert.EventuallyEqual(t, func() string { return ctrl.GetGatewayBackendClientCredentialName(parent) }, credential)
	// Ignore initial synchronization; only grant changes below should cause these updates.
	for len(updater.updates) > 0 {
		<-updater.updates
	}
	parentKey := model.ConfigKey{Kind: kind.Gateway, Namespace: parent.Namespace, Name: parent.Name}
	for _, tt := range []struct {
		name    string
		revoked bool
		want    string
	}{
		{
			name:    "revoked",
			revoked: true,
			want:    credentials.InvalidSecretTypeURI,
		},
		{
			name:    "restored",
			revoked: false,
			want:    credential,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			grants := kc.GatewayAPI().GatewayV1beta1().ReferenceGrants("certs")
			if tt.revoked {
				assert.NoError(t, grants.Delete(context.Background(), grant.Name, metav1.DeleteOptions{}))
			} else {
				_, err := grants.Create(context.Background(), grant.DeepCopy(), metav1.CreateOptions{})
				assert.NoError(t, err)
			}
			assert.EventuallyEqual(t, func() string { return ctrl.GetGatewayBackendClientCredentialName(parent) }, tt.want)
			assert.EventuallyEqual(t, func() bool {
				select {
				case req := <-updater.updates:
					return req.ConfigsUpdated.Contains(parentKey)
				default:
					return false
				}
			}, true)
		})
	}
}

var (
	gatewayClassSpec = &k8s.GatewayClassSpec{
		ControllerName: k8s.GatewayController(features.ManagedGatewayController),
	}
	gatewaySpec = &k8s.GatewaySpec{
		GatewayClassName: "gwclass",
		Listeners: []k8s.Listener{
			{
				Name:          "default",
				Port:          9009,
				Protocol:      "HTTP",
				AllowedRoutes: &k8s.AllowedRoutes{Namespaces: &k8s.RouteNamespaces{From: func() *k8s.FromNamespaces { x := k8s.NamespacesFromAll; return &x }()}},
			},
		},
	}
	httpRouteSpec = &k8s.HTTPRouteSpec{
		CommonRouteSpec: k8s.CommonRouteSpec{ParentRefs: []k8s.ParentReference{{
			Name: "gwspec",
		}}},
		Hostnames: []k8s.Hostname{"test.cluster.local"},
	}

	expectedgw = &networking.Gateway{
		Servers: []*networking.Server{
			{
				Port: &networking.Port{
					Number:   9009,
					Name:     "default",
					Protocol: "HTTP",
				},
				Hosts: []string{"*/*"},
			},
		},
	}
)

var AlwaysReady = func(class schema.GroupVersionResource, stop <-chan struct{}) bool {
	return true
}

func setupController(t *testing.T, objs ...runtime.Object) *Controller {
	return setupControllerWithRevision(t, "", objs...)
}

func setupControllerWithRevision(t *testing.T, revision string, objs ...runtime.Object) *Controller {
	kc := kube.NewFakeClient(objs...)
	setupClientCRDs(t, kc)
	stop := test.NewStop(t)
	controller := NewController(
		kc,
		AlwaysReady,
		controller.Options{KrtDebugger: krt.GlobalDebugHandler, Revision: revision},
		nil)
	kc.RunAndWait(stop)
	go controller.Run(stop)
	cg := core.NewConfigGenTest(t, core.TestOptions{})
	controller.Reconcile(cg.PushContext())
	kube.WaitForCacheSync("test", stop, controller.HasSynced)

	return controller
}

func TestListInvalidGroupVersionKind(t *testing.T) {
	controller := setupController(t)

	typ := config.GroupVersionKind{Kind: "wrong-kind"}
	c := controller.List(typ, "ns1")
	assert.Equal(t, len(c), 0)
}

func TestListGatewayResourceType(t *testing.T) {
	controller := setupController(t,
		&k8s.GatewayClass{
			ObjectMeta: metav1.ObjectMeta{
				Name: "gwclass",
			},
			Spec: *gatewayClassSpec,
		},
		&k8s.Gateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "gwspec",
				Namespace: "ns1",
			},
			Spec: *gatewaySpec,
		},
		&k8s.HTTPRoute{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "http-route",
				Namespace: "ns1",
			},
			Spec: *httpRouteSpec,
		})

	dumpOnFailure(t, krt.GlobalDebugHandler)
	cfg := controller.List(gvk.Gateway, "ns1")
	assert.Equal(t, len(cfg), 1)
	for _, c := range cfg {
		assert.Equal(t, c.GroupVersionKind, gvk.Gateway)
		assert.Equal(t, c.Name, "gwspec"+"~"+constants.KubernetesGatewayName+"~default")
		assert.Equal(t, c.Namespace, "ns1")
		assert.Equal(t, c.Spec, any(expectedgw))
	}
}

// TestListGatewayResourceAcrossRevisions verifies that a Gateway whose istio.io/rev label
// points to a different revision is still emitted as config by this control plane. Without
// this behavior, changing the istio.io/rev label on a live Gateway causes the previously
// owning control plane to push empty xDS config to pods still running on the old revision,
// breaking traffic for ~30s during a canary upgrade. See issue #59959.
//
// Status writes for non-owning revisions are filtered separately in
// pilot/pkg/status/collections.go (RegisterStatus), and Deployment management is filtered in
// pilot/pkg/config/kube/gatewaycommon/deploymentcontroller.go, so cross-revision config
// emission does not cause status flapping or duplicate Deployment management.
func TestListGatewayResourceAcrossRevisions(t *testing.T) {
	controller := setupControllerWithRevision(t, "stable",
		&k8s.GatewayClass{
			ObjectMeta: metav1.ObjectMeta{
				Name: "gwclass",
			},
			Spec: *gatewayClassSpec,
		},
		// Gateway labeled for a *different* revision than the one we're running.
		// Pre-fix, this Gateway would be filtered out by tagWatcher.IsMine in
		// gateway_collection.go and produce no config, leading to an empty xDS push.
		&k8s.Gateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "canary-gw",
				Namespace: "ns1",
				Labels: map[string]string{
					label.IoIstioRev.Name: "canary",
				},
			},
			Spec: *gatewaySpec,
		},
	)

	dumpOnFailure(t, krt.GlobalDebugHandler)
	cfg := controller.List(gvk.Gateway, "ns1")
	assert.Equal(t, len(cfg), 1)
	got := cfg[0]
	assert.Equal(t, got.GroupVersionKind, gvk.Gateway)
	assert.Equal(t, got.Name, "canary-gw"+"~"+constants.KubernetesGatewayName+"~default")
	assert.Equal(t, got.Namespace, "ns1")
	assert.Equal(t, got.Spec, any(expectedgw))
}

// TestListListenerSetResourceAcrossRevisions is the ListenerSet counterpart of
// TestListGatewayResourceAcrossRevisions. A ListenerSet whose istio.io/rev label points to a
// different revision must still be emitted as config by this control plane. Unlike Gateways,
// ListenerSets were not exempt from the informer-level revision filter in buildClient: the
// relabeled object was filtered out before it ever reached ListenerSetCollection (delivered as
// a deletion), so the old control plane stripped the ListenerSet's listeners from gateway pods
// still running on the old revision -- the same failure mode #59959 described for Gateways.
// See #60388.
func TestListListenerSetResourceAcrossRevisions(t *testing.T) {
	controller := setupControllerWithRevision(t, "stable",
		&k8s.GatewayClass{
			ObjectMeta: metav1.ObjectMeta{
				Name: "gwclass",
			},
			Spec: *gatewayClassSpec,
		},
		&k8s.Gateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "gwspec",
				Namespace: "ns1",
			},
			Spec: k8s.GatewaySpec{
				GatewayClassName: "gwclass",
				AllowedListeners: &k8s.AllowedListeners{
					Namespaces: &k8s.ListenerNamespaces{From: ptr.Of(k8s.NamespacesFromAll)},
				},
				Listeners: []k8s.Listener{
					{
						Name:     "default",
						Port:     9009,
						Protocol: "HTTP",
					},
				},
			},
		},
		// ListenerSet labeled for a *different* revision than the one we're running.
		// Pre-fix, this object was dropped by the informer-level revision filter in
		// buildClient, so its listener never made it into the emitted config.
		&k8s.ListenerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "canary-ls",
				Namespace: "ns1",
				Labels: map[string]string{
					label.IoIstioRev.Name: "canary",
				},
			},
			Spec: k8s.ListenerSetSpec{
				ParentRef: k8s.ParentGatewayReference{
					Group: ptr.Of(k8s.Group("gateway.networking.k8s.io")),
					Kind:  ptr.Of(k8s.Kind("Gateway")),
					Name:  "gwspec",
				},
				Listeners: []k8s.ListenerEntry{
					{
						Name:     "ls",
						Port:     9010,
						Protocol: "HTTP",
					},
				},
			},
		},
	)

	dumpOnFailure(t, krt.GlobalDebugHandler)
	cfg := controller.List(gvk.Gateway, "ns1")
	// The Gateway's own listener plus the ListenerSet's listener.
	assert.Equal(t, len(cfg), 2)
	var lsCfg *config.Config
	for i := range cfg {
		if cfg[i].Name == "canary-ls"+"~"+constants.KubernetesGatewayName+"~ls" {
			lsCfg = &cfg[i]
		}
	}
	if lsCfg == nil {
		t.Fatalf("ListenerSet-derived config %q not found in %v",
			"canary-ls~"+constants.KubernetesGatewayName+"~ls", cfg)
	}
	assert.Equal(t, lsCfg.GroupVersionKind, gvk.Gateway)
	assert.Equal(t, lsCfg.Namespace, "ns1")
}

// TestHTTPRouteAndGRPCRouteWithSameName verifies that an HTTPRoute and a GRPCRoute that share a
// name and namespace are both programmed when they attach to the same Gateway and hostname, even
// when the GRPCRoute is created after the HTTPRoute. See https://github.com/istio/istio/issues/61191.
func TestHTTPRouteAndGRPCRouteWithSameName(t *testing.T) {
	controller := setupController(t,
		&k8s.GatewayClass{
			ObjectMeta: metav1.ObjectMeta{Name: "gwclass"},
			Spec:       *gatewayClassSpec,
		},
		&k8s.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: "gwspec", Namespace: "ns1"},
			Spec:       *gatewaySpec,
		},
		&k8s.HTTPRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "ns1"},
			Spec: k8s.HTTPRouteSpec{
				CommonRouteSpec: k8s.CommonRouteSpec{ParentRefs: []k8s.ParentReference{{Name: "gwspec"}}},
				Hostnames:       []k8s.Hostname{"test.cluster.local"},
				Rules: []k8s.HTTPRouteRule{{
					Matches: []k8s.HTTPRouteMatch{{
						Path: &k8s.HTTPPathMatch{Type: ptr.Of(k8s.PathMatchPathPrefix), Value: ptr.Of("/http")},
					}},
				}},
			},
		})
	dumpOnFailure(t, krt.GlobalDebugHandler)

	routeCount := func() int {
		total := 0
		for _, c := range controller.List(gvk.VirtualService, "ns1") {
			total += len(c.Spec.(*networking.VirtualService).Http)
		}
		return total
	}
	assert.EventuallyEqual(t, routeCount, 1)

	// Create a GRPCRoute with the same name and namespace after the HTTPRoute has been processed.
	clienttest.NewWriter[*k8s.GRPCRoute](t, controller.client).Create(&k8s.GRPCRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "ns1"},
		Spec: k8s.GRPCRouteSpec{
			CommonRouteSpec: k8s.CommonRouteSpec{ParentRefs: []k8s.ParentReference{{Name: "gwspec"}}},
			Hostnames:       []k8s.Hostname{"test.cluster.local"},
			Rules: []k8s.GRPCRouteRule{{
				Matches: []k8s.GRPCRouteMatch{{
					Method: &k8s.GRPCMethodMatch{Service: ptr.Of("grpc.health.v1.Health"), Method: ptr.Of("Check")},
				}},
			}},
		},
	})
	assert.EventuallyEqual(t, routeCount, 2)
}
