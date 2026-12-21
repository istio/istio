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
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8s "sigs.k8s.io/gateway-api/apis/v1"

	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/networking/core"
	"istio.io/istio/pilot/pkg/serviceregistry/kube/controller"
	"istio.io/istio/pilot/pkg/status"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/kclient/clienttest"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
)

// allowedRoutesKindsEnv is a running Gateway API controller with a status queue attached.
type allowedRoutesKindsEnv struct {
	ctrl         *Controller
	sq           *TestStatusQueue
	gateways     clienttest.TestWriter[*k8s.Gateway]
	listenerSets clienttest.TestWriter[*k8s.ListenerSet]
}

func setupAllowedRoutesKindsEnv(t *testing.T) *allowedRoutesKindsEnv {
	t.Helper()
	test.SetForTest(t, &features.EnableGatewayAPIGatewayClassController, false)
	stop := test.NewStop(t)
	kc := kube.NewFakeClient()
	setupClientCRDs(t, kc)
	cg := core.NewConfigGenTest(t, core.TestOptions{})

	ctrl := NewController(kc, AlwaysReady, controller.Options{DomainSuffix: "domain.suffix", KrtDebugger: &krt.DebugHandler{}}, nil)
	sq := &TestStatusQueue{state: map[status.Resource]any{}}
	go ctrl.Run(stop)
	kc.RunAndWait(stop)
	ctrl.Reconcile(cg.PushContext())
	kube.WaitForCacheSync("test", stop, ctrl.HasSynced)
	ctrl.status.SetQueue(sq)

	clienttest.NewWriter[*k8s.GatewayClass](t, kc).Create(&k8s.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "istio"},
		Spec:       k8s.GatewayClassSpec{ControllerName: "istio.io/gateway-controller"},
	})
	return &allowedRoutesKindsEnv{
		ctrl:         ctrl,
		sq:           sq,
		gateways:     clienttest.NewWriter[*k8s.Gateway](t, kc),
		listenerSets: clienttest.NewWriter[*k8s.ListenerSet](t, kc),
	}
}

func routeKinds(kinds ...string) []k8s.RouteGroupKind {
	out := make([]k8s.RouteGroupKind, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, k8s.RouteGroupKind{Kind: k8s.Kind(k)})
	}
	return out
}

// routeStatus returns "<Accepted status>/<reason>" for the route of the given kind.
func (e *allowedRoutesKindsEnv) routeStatus(kind string) string {
	for _, s := range e.sq.Statuses() {
		var parents []k8s.RouteParentStatus
		switch st := s.(type) {
		case *k8s.HTTPRouteStatus:
			if kind == "HTTPRoute" {
				parents = st.Parents
			}
		case k8s.HTTPRouteStatus:
			if kind == "HTTPRoute" {
				parents = st.Parents
			}
		case *k8s.GRPCRouteStatus:
			if kind == "GRPCRoute" {
				parents = st.Parents
			}
		case k8s.GRPCRouteStatus:
			if kind == "GRPCRoute" {
				parents = st.Parents
			}
		}
		if len(parents) > 0 {
			for _, c := range parents[0].Conditions {
				if c.Type == string(k8s.RouteConditionAccepted) {
					return string(c.Status) + "/" + c.Reason
				}
			}
		}
	}
	return "<none>"
}

// supportedKinds returns the supportedKinds reported for a listener in Gateway or ListenerSet status.
func (e *allowedRoutesKindsEnv) supportedKinds(listener string) string {
	join := func(kinds []k8s.RouteGroupKind) string {
		out := ""
		for _, k := range kinds {
			out += string(k.Kind) + ","
		}
		return out
	}
	check := func(listeners []k8s.ListenerStatus) (string, bool) {
		for _, l := range listeners {
			if string(l.Name) == listener {
				return join(l.SupportedKinds), true
			}
		}
		return "", false
	}
	checkLS := func(listeners []k8s.ListenerEntryStatus) (string, bool) {
		for _, l := range listeners {
			if string(l.Name) == listener {
				return join(l.SupportedKinds), true
			}
		}
		return "", false
	}
	for _, s := range e.sq.Statuses() {
		switch st := s.(type) {
		case *k8s.GatewayStatus:
			if v, ok := check(st.Listeners); ok {
				return v
			}
		case k8s.GatewayStatus:
			if v, ok := check(st.Listeners); ok {
				return v
			}
		case *k8s.ListenerSetStatus:
			if v, ok := checkLS(st.Listeners); ok {
				return v
			}
		case k8s.ListenerSetStatus:
			if v, ok := checkLS(st.Listeners); ok {
				return v
			}
		}
	}
	return "<none>"
}

// virtualServiceHTTPRoutes counts the HTTP/gRPC rules in generated VirtualServices in ns.
func (e *allowedRoutesKindsEnv) virtualServiceHTTPRoutes(ns string) int {
	total := 0
	for _, c := range e.ctrl.List(gvk.VirtualService, ns) {
		total += len(c.Spec.(*networking.VirtualService).Http)
	}
	return total
}

// TestGatewayAllowedRoutesKindsUpdateReconcilesRoutes verifies that changing
// listeners[].allowedRoutes.kinds on a Gateway re-evaluates the routes attached to it,
// both when a previously rejected kind becomes allowed and when an allowed kind is removed.
// See https://github.com/istio/istio/issues/63514.
func TestGatewayAllowedRoutesKindsUpdateReconcilesRoutes(t *testing.T) {
	e := setupAllowedRoutesKindsEnv(t)
	gw := &k8s.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "api-gw", Namespace: "gw-test"},
		Spec: k8s.GatewaySpec{
			GatewayClassName: "istio",
			Listeners: []k8s.Listener{{
				Name:     "http",
				Port:     80,
				Protocol: k8s.HTTPProtocolType,
				AllowedRoutes: &k8s.AllowedRoutes{
					Kinds: routeKinds("GRPCRoute"),
				},
			}},
		},
	}
	e.gateways.Create(gw)
	createAttachedRoutes(t, e, k8s.ParentReference{Name: "api-gw"})

	assert.EventuallyEqual(t, func() string { return e.supportedKinds("http") }, "GRPCRoute,")
	assert.EventuallyEqual(t, func() string { return e.routeStatus("HTTPRoute") }, "False/NotAllowedByListeners")
	assert.EventuallyEqual(t, func() string { return e.routeStatus("GRPCRoute") }, "True/Accepted")
	assert.EventuallyEqual(t, func() int { return e.virtualServiceHTTPRoutes("gw-test") }, 1)

	// Allow HTTPRoute as well: the HTTPRoute must be accepted and programmed without a restart.
	updated := gw.DeepCopy()
	updated.Spec.Listeners[0].AllowedRoutes.Kinds = routeKinds("GRPCRoute", "HTTPRoute")
	e.gateways.Update(updated)
	assert.EventuallyEqual(t, func() string { return e.supportedKinds("http") }, "HTTPRoute,GRPCRoute,")
	assert.EventuallyEqual(t, func() string { return e.routeStatus("HTTPRoute") }, "True/Accepted")
	assert.EventuallyEqual(t, func() int { return e.virtualServiceHTTPRoutes("gw-test") }, 2)

	// Disallow GRPCRoute: the GRPCRoute must be rejected and removed from the VirtualService.
	updated = updated.DeepCopy()
	updated.Spec.Listeners[0].AllowedRoutes.Kinds = routeKinds("HTTPRoute")
	e.gateways.Update(updated)
	assert.EventuallyEqual(t, func() string { return e.supportedKinds("http") }, "HTTPRoute,")
	assert.EventuallyEqual(t, func() string { return e.routeStatus("GRPCRoute") }, "False/NotAllowedByListeners")
	assert.EventuallyEqual(t, func() string { return e.routeStatus("HTTPRoute") }, "True/Accepted")
	assert.EventuallyEqual(t, func() int { return e.virtualServiceHTTPRoutes("gw-test") }, 1)
}

func createAttachedRoutes(t *testing.T, e *allowedRoutesKindsEnv, parent k8s.ParentReference) {
	t.Helper()
	clienttest.NewWriter[*k8s.HTTPRoute](t, e.ctrl.client).Create(&k8s.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "hello", Namespace: "gw-test"},
		Spec: k8s.HTTPRouteSpec{
			CommonRouteSpec: k8s.CommonRouteSpec{ParentRefs: []k8s.ParentReference{parent}},
			Rules:           []k8s.HTTPRouteRule{{Matches: []k8s.HTTPRouteMatch{{Path: &k8s.HTTPPathMatch{Value: ptr.Of("/hello")}}}}},
		},
	})
	clienttest.NewWriter[*k8s.GRPCRoute](t, e.ctrl.client).Create(&k8s.GRPCRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "grpc-hello", Namespace: "gw-test"},
		Spec: k8s.GRPCRouteSpec{
			CommonRouteSpec: k8s.CommonRouteSpec{ParentRefs: []k8s.ParentReference{parent}},
			Rules:           []k8s.GRPCRouteRule{{}},
		},
	})
}

// TestListenerSetAllowedRoutesKindsUpdateReconcilesRoutes verifies the same behavior as
// TestGatewayAllowedRoutesKindsUpdateReconcilesRoutes for listeners defined in a ListenerSet
// attached to a Gateway. See https://github.com/istio/istio/issues/63514.
func TestListenerSetAllowedRoutesKindsUpdateReconcilesRoutes(t *testing.T) {
	e := setupAllowedRoutesKindsEnv(t)
	e.gateways.Create(&k8s.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "parent", Namespace: "gw-test"},
		Spec: k8s.GatewaySpec{
			GatewayClassName: "istio",
			AllowedListeners: &k8s.AllowedListeners{
				Namespaces: &k8s.ListenerNamespaces{From: ptr.Of(k8s.NamespacesFromAll)},
			},
			Listeners: []k8s.Listener{{
				Name:     "http",
				Port:     80,
				Protocol: k8s.HTTPProtocolType,
			}},
		},
	})
	ls := &k8s.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "set", Namespace: "gw-test"},
		Spec: k8s.ListenerSetSpec{
			ParentRef: k8s.ParentGatewayReference{
				Group: ptr.Of(k8s.Group("gateway.networking.k8s.io")),
				Kind:  ptr.Of(k8s.Kind("Gateway")),
				Name:  "parent",
			},
			Listeners: []k8s.ListenerEntry{{
				Name:     "ls-http",
				Port:     8080,
				Protocol: k8s.HTTPProtocolType,
				AllowedRoutes: &k8s.AllowedRoutes{
					Kinds: routeKinds("GRPCRoute"),
				},
			}},
		},
	}
	e.listenerSets.Create(ls)
	createAttachedRoutes(t, e, k8s.ParentReference{
		Group: ptr.Of(k8s.Group("gateway.networking.k8s.io")),
		Kind:  ptr.Of(k8s.Kind("ListenerSet")),
		Name:  "set",
	})

	assert.EventuallyEqual(t, func() string { return e.supportedKinds("ls-http") }, "GRPCRoute,")
	assert.EventuallyEqual(t, func() string { return e.routeStatus("HTTPRoute") }, "False/NotAllowedByListeners")
	assert.EventuallyEqual(t, func() string { return e.routeStatus("GRPCRoute") }, "True/Accepted")
	assert.EventuallyEqual(t, func() int { return e.virtualServiceHTTPRoutes("gw-test") }, 1)

	// Allow HTTPRoute as well on the ListenerSet listener.
	updated := ls.DeepCopy()
	updated.Spec.Listeners[0].AllowedRoutes.Kinds = routeKinds("GRPCRoute", "HTTPRoute")
	e.listenerSets.Update(updated)
	assert.EventuallyEqual(t, func() string { return e.supportedKinds("ls-http") }, "HTTPRoute,GRPCRoute,")
	assert.EventuallyEqual(t, func() string { return e.routeStatus("HTTPRoute") }, "True/Accepted")
	assert.EventuallyEqual(t, func() int { return e.virtualServiceHTTPRoutes("gw-test") }, 2)

	// Disallow GRPCRoute again.
	updated = updated.DeepCopy()
	updated.Spec.Listeners[0].AllowedRoutes.Kinds = routeKinds("HTTPRoute")
	e.listenerSets.Update(updated)
	assert.EventuallyEqual(t, func() string { return e.supportedKinds("ls-http") }, "HTTPRoute,")
	assert.EventuallyEqual(t, func() string { return e.routeStatus("GRPCRoute") }, "False/NotAllowedByListeners")
	assert.EventuallyEqual(t, func() string { return e.routeStatus("HTTPRoute") }, "True/Accepted")
	assert.EventuallyEqual(t, func() int { return e.virtualServiceHTTPRoutes("gw-test") }, 1)
}
