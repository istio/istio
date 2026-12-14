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
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8s "sigs.k8s.io/gateway-api/apis/v1"

	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/networking/core"
	"istio.io/istio/pilot/pkg/serviceregistry/kube/controller"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/kclient/clienttest"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
	"istio.io/istio/pkg/util/sets"
)

// gatewayPushRecorder is an XDSUpdater that records, for every push naming a Gateway, the gateway
// configs a push context built at that moment would see: Controller.List(gvk.Gateway), which is what
// PushContext.initGateways reads. The push context rebuilds its gateway index only for pushes that name
// a Gateway (or full pushes), so a push for a Gateway must see its current state.
type gatewayPushRecorder struct {
	model.XDSUpdater
	ctrl   atomic.Pointer[Controller]
	mu     sync.Mutex
	pushes []gatewayPush
}

type gatewayPush struct {
	keys   sets.Set[model.ConfigKey]
	listed map[types.NamespacedName]config.Config
}

func (r *gatewayPushRecorder) ConfigUpdate(req *model.PushRequest) {
	ctrl := r.ctrl.Load()
	if ctrl == nil || !model.HasConfigsOfKind(req.ConfigsUpdated, kind.Gateway) {
		return
	}
	listed := listGateways(ctrl)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pushes = append(r.pushes, gatewayPush{keys: req.ConfigsUpdated, listed: listed})
}

func (r *gatewayPushRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pushes)
}

// pushSaw reports whether a push naming key, after the first `since` pushes, saw want.
func (r *gatewayPushRecorder) pushSaw(key model.ConfigKey, since int,
	observe func(map[types.NamespacedName]config.Config) uint32, want uint32,
) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.pushes[since:] {
		if p.keys.Contains(key) && observe(p.listed) == want {
			return true
		}
	}
	return false
}

// waitForController waits until the controller's own gateway configs give want.
func (r *gatewayPushRecorder) waitForController(t *testing.T, observe func(map[types.NamespacedName]config.Config) uint32, want uint32) {
	t.Helper()
	ctrl := r.ctrl.Load()
	assert.EventuallyEqual(t, func() uint32 { return observe(listGateways(ctrl)) }, want)
}

// expect waits until the controller's gateway configs give want, then checks that a push naming key, after
// the first `since` pushes, saw want too. If none did, the push context keeps a stale gateway index.
func (r *gatewayPushRecorder) expect(t *testing.T, key model.ConfigKey, since int,
	observe func(map[types.NamespacedName]config.Config) uint32, want uint32,
) {
	t.Helper()
	r.waitForController(t, observe, want)
	err := retry.UntilSuccess(func() error {
		if !r.pushSaw(key, since, observe, want) {
			return fmt.Errorf("no push for %v saw gateway port %d", key.Name, want)
		}
		return nil
	}, retry.Timeout(3*time.Second), retry.Delay(10*time.Millisecond))
	if err != nil {
		t.Errorf("no push for %v saw gateway port %d: each was sent before GatewayConfigs had the change, "+
			"so the push context keeps a stale gateway index", key.Name, want)
	}
}

func listGateways(ctrl *Controller) map[types.NamespacedName]config.Config {
	listed := map[types.NamespacedName]config.Config{}
	for _, c := range ctrl.List(gvk.Gateway, metav1.NamespaceAll) {
		listed[types.NamespacedName{Namespace: c.Namespace, Name: c.Name}] = c
	}
	return listed
}

func setupGatewayPushRecorder(t *testing.T, objs ...runtime.Object) (*gatewayPushRecorder, kube.CLIClient) {
	kc := kube.NewFakeClient(objs...)
	setupClientCRDs(t, kc)
	stop := test.NewStop(t)
	r := &gatewayPushRecorder{}
	ctrl := NewController(kc, AlwaysReady, controller.Options{KrtDebugger: krt.GlobalDebugHandler}, r)
	r.ctrl.Store(ctrl)
	kc.RunAndWait(stop)
	go ctrl.Run(stop)
	ctrl.Reconcile(core.NewConfigGenTest(t, core.TestOptions{}).PushContext())
	kube.WaitForCacheSync("test", stop, ctrl.HasSynced)
	return r, kc
}

// TestGatewayPushSeesGatewayConfig checks that when a Gateway changes, the last push naming it is sent
// only once the gateway configs the push context reads have the change. If it is sent earlier, the push
// context keeps a stale gateway index, as nothing pushes again, and proxies for that Gateway get no
// listeners (or old ones) until an unrelated full push. See https://github.com/istio/istio/issues/63181.
func TestGatewayPushSeesGatewayConfig(t *testing.T) {
	gwClass := &k8s.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: "gwclass"}, Spec: *gatewayClassSpec}
	gw := &k8s.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gwspec", Namespace: "ns1"}, Spec: *gatewaySpec.DeepCopy()}
	key := model.ConfigKey{Kind: kind.Gateway, Namespace: "ns1", Name: "gwspec~" + constants.KubernetesGatewayName + "~default"}
	nn := types.NamespacedName{Namespace: key.Namespace, Name: key.Name}
	// port gives the port of the Gateway's listener, or 0 if the Gateway is missing.
	port := func(listed map[types.NamespacedName]config.Config) uint32 {
		c, ok := listed[nn]
		if !ok {
			return 0
		}
		return c.Spec.(*networking.Gateway).Servers[0].Port.Number
	}
	withPort := func(p k8s.PortNumber) *k8s.Gateway {
		g := gw.DeepCopy()
		g.Spec.Listeners[0].Port = p
		return g
	}

	// The two collections are updated on separate queues, so each case runs several times.
	for i := range 10 {
		t.Run(fmt.Sprintf("existing at startup/%d", i), func(t *testing.T) {
			r, _ := setupGatewayPushRecorder(t, gwClass, gw.DeepCopy())
			r.expect(t, key, 0, port, 9009)
		})
		t.Run(fmt.Sprintf("created/%d", i), func(t *testing.T) {
			r, kc := setupGatewayPushRecorder(t, gwClass)
			since := r.count()
			clienttest.NewWriter[*k8s.Gateway](t, kc).Create(gw.DeepCopy())
			r.expect(t, key, since, port, 9009)
		})
		t.Run(fmt.Sprintf("listener changed/%d", i), func(t *testing.T) {
			r, kc := setupGatewayPushRecorder(t, gwClass, gw.DeepCopy())
			r.waitForController(t, port, 9009)
			since := r.count()
			clienttest.NewWriter[*k8s.Gateway](t, kc).Update(withPort(9010))
			r.expect(t, key, since, port, 9010)
		})
		t.Run(fmt.Sprintf("deleted/%d", i), func(t *testing.T) {
			r, kc := setupGatewayPushRecorder(t, gwClass, gw.DeepCopy())
			r.waitForController(t, port, 9009)
			since := r.count()
			clienttest.NewWriter[*k8s.Gateway](t, kc).Delete(gw.Name, gw.Namespace)
			r.expect(t, key, since, port, 0)
		})
	}
}
