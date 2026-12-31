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
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8s "sigs.k8s.io/gateway-api/apis/v1"

	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/networking/core"
	"istio.io/istio/pilot/pkg/serviceregistry/kube/controller"
	"istio.io/istio/pilot/pkg/status"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/kclient/clienttest"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
)

// listenerSetStatusStore reads and writes ListenerSet status straight through the fake client,
// standing in for the CRD client used by the real status manager. Unlike a recording queue, this
// exercises the status manager's generation check and keeps status across spec updates, as the
// API server does.
type listenerSetStatusStore struct {
	model.ConfigStoreController
	kc kube.Client

	// When gate is non-nil, status reads block until it is closed, which holds queued status
	// writes until the test releases them. entered is closed by the first blocked read.
	mu      sync.Mutex
	gate    chan struct{}
	entered chan struct{}
}

func (d *listenerSetStatusStore) holdReads() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.gate = make(chan struct{})
	d.entered = make(chan struct{})
}

func (d *listenerSetStatusStore) releaseReads() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.gate != nil {
		close(d.gate)
		d.gate = nil
	}
}

func (d *listenerSetStatusStore) Get(typ config.GroupVersionKind, name, namespace string) *config.Config {
	if typ != gvk.ListenerSet {
		return nil
	}
	d.mu.Lock()
	gate, entered := d.gate, d.entered
	d.mu.Unlock()
	if gate != nil {
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-gate
	}
	o, err := d.kc.GatewayAPI().GatewayV1().ListenerSets(namespace).Get(context.TODO(), name, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	return &config.Config{
		Meta: config.Meta{
			GroupVersionKind: typ, Name: name, Namespace: namespace,
			Generation: o.Generation, ResourceVersion: o.ResourceVersion,
		},
		Spec:   &o.Spec,
		Status: o.Status.DeepCopy(),
	}
}

func (d *listenerSetStatusStore) UpdateStatus(cfg config.Config) (string, error) {
	if cfg.GroupVersionKind != gvk.ListenerSet {
		return "", nil
	}
	o, err := d.kc.GatewayAPI().GatewayV1().ListenerSets(cfg.Namespace).Get(context.TODO(), cfg.Name, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	o.Status = *cfg.Status.(*k8s.ListenerSetStatus)
	r, err := d.kc.GatewayAPI().GatewayV1().ListenerSets(cfg.Namespace).UpdateStatus(context.TODO(), o, metav1.UpdateOptions{})
	if err != nil {
		return "", err
	}
	return r.ResourceVersion, nil
}

// TestListenerSetStatusClearedWhenParentRefRepointed covers https://github.com/istio/istio/issues/63611.
// When a ListenerSet's spec.parentRef is changed to a Gateway that does not exist (or is not managed
// by Istio), the ListenerSet leaves the status collection. Its previously written status must be
// cleared rather than left frozen with a stale observedGeneration.
func TestListenerSetStatusClearedWhenParentRefRepointed(t *testing.T) {
	test.SetForTest(t, &features.EnableGatewayAPIGatewayClassController, false)
	stop := test.NewStop(t)
	kc := kube.NewFakeClient()
	setupClientCRDs(t, kc)
	cg := core.NewConfigGenTest(t, core.TestOptions{})

	mgr := status.NewManager(&listenerSetStatusStore{kc: kc})
	mgr.Start(stop)

	ctrl := NewController(kc, AlwaysReady, controller.Options{DomainSuffix: "domain.suffix"}, nil)
	go ctrl.Run(stop)
	kc.RunAndWait(stop)
	ctrl.Reconcile(cg.PushContext())
	kube.WaitForCacheSync("test", stop, ctrl.HasSynced)
	ctrl.SetStatusWrite(true, mgr)

	const ns = "listenerset-repoint"
	clienttest.NewWriter[*k8s.GatewayClass](t, kc).Create(&k8s.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "istio"},
		Spec:       k8s.GatewayClassSpec{ControllerName: "istio.io/gateway-controller"},
	})
	clienttest.NewWriter[*k8s.Gateway](t, kc).Create(&k8s.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "parent-gw", Namespace: ns},
		Spec: k8s.GatewaySpec{
			GatewayClassName: "istio",
			AllowedListeners: &k8s.AllowedListeners{
				Namespaces: &k8s.ListenerNamespaces{From: ptr.Of(k8s.NamespacesFromAll)},
			},
			Listeners: []k8s.Listener{{Name: "http", Protocol: k8s.HTTPProtocolType, Port: 80}},
		},
	})
	listenerSets := clienttest.NewWriter[*k8s.ListenerSet](t, kc)
	listenerSets.Create(&k8s.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "all-denied", Namespace: ns, Generation: 1},
		Spec: k8s.ListenerSetSpec{
			ParentRef: k8s.ParentGatewayReference{
				Group: ptr.Of(k8s.Group("gateway.networking.k8s.io")),
				Kind:  ptr.Of(k8s.Kind("Gateway")),
				Name:  "parent-gw",
			},
			Listeners: []k8s.ListenerEntry{{
				Name: "bad-https", Protocol: k8s.HTTPSProtocolType, Port: 8443,
				TLS: &k8s.ListenerTLSConfig{
					Mode:            ptr.Of(k8s.TLSModeTerminate),
					CertificateRefs: []k8s.SecretObjectReference{{Name: "missing-cert"}},
				},
			}},
		},
	})

	get := func() *k8s.ListenerSet {
		ls, err := kc.GatewayAPI().GatewayV1().ListenerSets(ns).Get(context.TODO(), "all-denied", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return ls
	}
	rejected := func() bool {
		for _, c := range get().Status.Conditions {
			if c.Type == string(k8s.ListenerSetConditionAccepted) && c.Reason == string(k8s.ListenerSetReasonListenersNotValid) {
				return true
			}
		}
		return false
	}
	assert.EventuallyEqual(t, rejected, true)

	// Repoint parentRef the way a kubectl patch does: update the current object and keep its status.
	cur := get()
	ls := cur.DeepCopy()
	ls.Generation = 2
	ls.Spec.ParentRef.Name = "unmanaged-gw"
	listenerSets.Update(ls)

	assert.EventuallyEqual(t, func() k8s.ListenerSetStatus {
		return get().Status
	}, k8s.ListenerSetStatus{})
	assert.Equal(t, get().Generation, int64(2))

	// Pointing it back at the Istio Gateway must restore the computed status.
	ls = get().DeepCopy()
	ls.Generation = 3
	ls.Spec.ParentRef.Name = "parent-gw"
	listenerSets.Update(ls)
	assert.EventuallyEqual(t, rejected, true)
}

// TestListenerSetStatusClearPreservesNewOwnerStatus covers the takeover race raised in review on
// https://github.com/istio/istio/pull/63612. When a ListenerSet moves to a Gateway owned by another
// controller, Istio queues a clear of its own status. If the new owner writes its status for the new
// generation before that clear is written, the clear must not overwrite it.
func TestListenerSetStatusClearPreservesNewOwnerStatus(t *testing.T) {
	test.SetForTest(t, &features.EnableGatewayAPIGatewayClassController, false)
	stop := test.NewStop(t)
	kc := kube.NewFakeClient()
	setupClientCRDs(t, kc)
	cg := core.NewConfigGenTest(t, core.TestOptions{})

	store := &listenerSetStatusStore{kc: kc}
	mgr := status.NewManager(store)
	mgr.Start(stop)

	ctrl := NewController(kc, AlwaysReady, controller.Options{DomainSuffix: "domain.suffix"}, nil)
	go ctrl.Run(stop)
	kc.RunAndWait(stop)
	ctrl.Reconcile(cg.PushContext())
	kube.WaitForCacheSync("test", stop, ctrl.HasSynced)
	ctrl.SetStatusWrite(true, mgr)

	const ns = "listenerset-takeover"
	classes := clienttest.NewWriter[*k8s.GatewayClass](t, kc)
	classes.Create(&k8s.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "istio"},
		Spec:       k8s.GatewayClassSpec{ControllerName: "istio.io/gateway-controller"},
	})
	classes.Create(&k8s.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "other"},
		Spec:       k8s.GatewayClassSpec{ControllerName: "example.com/other-controller"},
	})
	gateways := clienttest.NewWriter[*k8s.Gateway](t, kc)
	for _, gw := range []struct{ name, class string }{{"parent-gw", "istio"}, {"other-gw", "other"}} {
		gateways.Create(&k8s.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: gw.name, Namespace: ns},
			Spec: k8s.GatewaySpec{
				GatewayClassName: k8s.ObjectName(gw.class),
				AllowedListeners: &k8s.AllowedListeners{
					Namespaces: &k8s.ListenerNamespaces{From: ptr.Of(k8s.NamespacesFromAll)},
				},
				Listeners: []k8s.Listener{{Name: "http", Protocol: k8s.HTTPProtocolType, Port: 80}},
			},
		})
	}
	listenerSets := clienttest.NewWriter[*k8s.ListenerSet](t, kc)
	listenerSets.Create(&k8s.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "all-denied", Namespace: ns, Generation: 1},
		Spec: k8s.ListenerSetSpec{
			ParentRef: k8s.ParentGatewayReference{
				Group: ptr.Of(k8s.Group("gateway.networking.k8s.io")),
				Kind:  ptr.Of(k8s.Kind("Gateway")),
				Name:  "parent-gw",
			},
			Listeners: []k8s.ListenerEntry{{
				Name: "bad-https", Protocol: k8s.HTTPSProtocolType, Port: 8443,
				TLS: &k8s.ListenerTLSConfig{
					Mode:            ptr.Of(k8s.TLSModeTerminate),
					CertificateRefs: []k8s.SecretObjectReference{{Name: "missing-cert"}},
				},
			}},
		},
	})

	get := func() *k8s.ListenerSet {
		ls, err := kc.GatewayAPI().GatewayV1().ListenerSets(ns).Get(context.TODO(), "all-denied", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return ls
	}
	assert.EventuallyEqual(t, func() bool {
		for _, c := range get().Status.Conditions {
			if c.Type == string(k8s.ListenerSetConditionAccepted) && c.Reason == string(k8s.ListenerSetReasonListenersNotValid) {
				return true
			}
		}
		return false
	}, true)

	// Hold status writes so the clear stays queued while the new owner writes.
	store.holdReads()
	defer store.releaseReads()

	ls := get().DeepCopy()
	ls.Generation = 2
	ls.Spec.ParentRef.Name = "other-gw"
	listenerSets.Update(ls)

	select {
	case <-store.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("status worker did not read the ListenerSet after the parentRef change")
	}

	// The other controller publishes its own status for generation 2.
	owner := k8s.ListenerSetStatus{
		Conditions: []metav1.Condition{{
			Type:               string(k8s.ListenerSetConditionAccepted),
			Status:             metav1.ConditionTrue,
			Reason:             string(k8s.ListenerSetReasonAccepted),
			Message:            "Accepted by the other controller",
			ObservedGeneration: 2,
			LastTransitionTime: metav1.Now(),
		}},
	}
	cur := get().DeepCopy()
	cur.Status = *owner.DeepCopy()
	listenerSets.UpdateStatus(cur)

	store.releaseReads()

	// Give the worker time to apply the queued clear, then check the new owner's status survived.
	assert.Consistently(t, func() k8s.ListenerSetStatus {
		return get().Status
	}, owner, 3*time.Second)
}
