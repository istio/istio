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

package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/serviceregistry/kube"
	"istio.io/istio/pilot/pkg/serviceregistry/util/xdsfake"
	"istio.io/istio/pkg/config/labels"
	"istio.io/istio/pkg/kube/kclient/clienttest"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
	"istio.io/istio/pkg/util/sets"
)

// Prepare k8s. This can be used in multiple tests, to
// avoid duplicating creation, which can be tricky. It can be used with the fake or
// standalone apiserver.
func initTestEnv(t *testing.T, ki kubernetes.Interface, fx *xdsfake.Updater) {
	cleanup(ki)
	for _, n := range []string{"nsa", "nsb"} {
		_, err := ki.CoreV1().Namespaces().Create(context.TODO(), &v1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: n,
				Labels: map[string]string{
					"istio-injection": "enabled",
				},
			},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("failed creating test namespace: %v", err)
		}

		// K8S 1.10 also checks if service account exists
		_, err = ki.CoreV1().ServiceAccounts(n).Create(context.TODO(), &v1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name: "default",
				Annotations: map[string]string{
					"kubernetes.io/enforce-mountable-secrets": "false",
				},
			},
			Secrets: []v1.ObjectReference{
				{
					Name: "default-token-2",
					UID:  "1",
				},
			},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("failed creating test service account: %v", err)
		}

		_, err = ki.CoreV1().Secrets(n).Create(context.TODO(), &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: "default-token-2",
				Annotations: map[string]string{
					"kubernetes.io/service-account.name": "default",
					"kubernetes.io/service-account.uid":  "1",
				},
			},
			Type: v1.SecretTypeServiceAccountToken,
			Data: map[string][]byte{
				"token": []byte("1"),
			},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("failed creating test secret: %v", err)
		}
	}
	fx.Clear()
}

func cleanup(ki kubernetes.Interface) {
	for _, n := range []string{"nsa", "nsb"} {
		pods, err := ki.CoreV1().Pods(n).List(context.TODO(), metav1.ListOptions{})
		if err == nil {
			// Make sure the pods don't exist
			for _, pod := range pods.Items {
				_ = ki.CoreV1().Pods(pod.Namespace).Delete(context.TODO(), pod.Name, metav1.DeleteOptions{})
			}
		}
	}
}

func TestPodLabelUpdate(t *testing.T) {
	cases := []struct {
		name         string
		notConverted string
		pushed       string
	}{
		{name: "all services converted", pushed: "ratings.nsa.svc.company.com,reviews.nsa.svc.company.com"},
		{name: "ratings not converted", notConverted: "ratings", pushed: "reviews.nsa.svc.company.com"},
		{name: "reviews not converted", notConverted: "reviews", pushed: "ratings.nsa.svc.company.com"},
	}
	for _, tc := range cases {
		// workloadEntries only toggles the EDS cache refresh in addOrUpdateService.
		for _, workloadEntries := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/workloadEntries=%v", tc.name, workloadEntries), func(t *testing.T) {
				test.SetForTest(t, &features.EnableK8SServiceSelectWorkloadEntries, workloadEntries)
				c, fx := NewFakeControllerWithOptions(t, FakeControllerOptions{
					WatchedNamespaces: "nsa,nsb",
				})
				initTestEnv(t, c.client.Kube(), fx)

				// Stands in for the endpoint index: the endpoints last sent for each service.
				sent := map[string][]*model.IstioEndpoint{}
				waitFor := func(eventType, id string) {
					t.Helper()
					timeout := time.After(5 * time.Second)
					for {
						select {
						case e := <-fx.Events:
							if e.Type == "eds" || e.Type == "eds cache" {
								sent[e.ID] = e.Endpoints
							}
							if e.Type == eventType && e.ID == id {
								return
							}
						case <-timeout:
							t.Fatalf("timed out waiting for %s %s", eventType, id)
						}
					}
				}

				services := []string{"ratings", "reviews"}
				pod := generatePod([]string{"128.0.0.1"}, "cpod1", "nsa", "", "", map[string]string{"app": "test", "foo": "bar"}, map[string]string{})
				for i, svc := range services {
					createServiceWait(c, svc, "nsa", []string{fmt.Sprintf("10.0.0.%d", i+1)},
						nil, nil, []int32{8080}, map[string]string{"app": "test"}, t)
				}
				addPods(t, c, fx, pod)
				for _, svc := range services {
					createEndpoints(t, c, svc, "nsa", []string{"tcp-port"}, []string{"128.0.0.1"}, []*v1.ObjectReference{
						{Kind: "Pod", Namespace: "nsa", Name: "cpod1"},
					}, nil)
					waitFor("eds", svc+".nsa.svc.company.com")
				}
				fx.Clear()

				// Verify podCache
				got := c.pods.getPodsByIP("128.0.0.1")
				assert.Equal(t, got != nil, true)
				assert.Equal(t, map[string]string{"app": "test", "foo": "bar"}, got[0].Labels)

				if tc.notConverted != "" {
					c.Lock()
					delete(c.servicesMap, kube.ServiceHostname(tc.notConverted, "nsa", c.opts.DomainSuffix))
					c.Unlock()
				}

				pod.Labels["foo"] = "not-bar"
				clienttest.Wrap(t, c.podsClient).CreateOrUpdate(pod)
				waitFor("xds", tc.pushed)

				got = c.pods.getPodsByIP("128.0.0.1")
				assert.Equal(t, got != nil, true)
				assert.Equal(t, map[string]string{"app": "test", "foo": "not-bar"}, got[0].Labels)

				if tc.notConverted != "" {
					svc := c.services.Get(tc.notConverted, "nsa")
					assert.NoError(t, c.onServiceEvent(nil, svc, model.EventAdd))
					waitFor("service", tc.notConverted+".nsa.svc.company.com")
				}
				for _, svc := range services {
					eps := sent[svc+".nsa.svc.company.com"]
					assert.Equal(t, len(eps) > 0, true)
					for _, ep := range eps {
						assert.Equal(t, ep.Labels["foo"], "not-bar")
					}
				}
			})
		}
	}
}

func TestPodIgnoredLabelUpdate(t *testing.T) {
	test.SetForTest(t, &features.EndpointIgnoredPodLabels, sets.New("role"))
	c, fx := NewFakeControllerWithOptions(t, FakeControllerOptions{
		WatchedNamespaces: "nsa,nsb",
	})

	initTestEnv(t, c.client.Kube(), fx)
	createServiceWait(c, "ratings", "nsa", []string{"10.0.0.1"},
		nil, nil, []int32{8080}, map[string]string{"app": "test"}, t)
	pod := generatePod([]string{"128.0.0.1"}, "cpod1", "nsa", "", "",
		map[string]string{"app": "test", "foo": "bar", "role": "canary"}, map[string]string{})
	addPods(t, c, fx, pod)
	createEndpoints(t, c, "ratings", "nsa", []string{"tcp-port"}, []string{"128.0.0.1"}, []*v1.ObjectReference{
		{
			Kind:      "Pod",
			Namespace: "nsa",
			Name:      "cpod1",
		},
	}, nil)
	fx.WaitOrFail(t, "eds")
	hostname := kube.ServiceHostname("ratings", "nsa", c.opts.DomainSuffix)
	endpointLabels := func() labels.Instance {
		t.Helper()
		var eps []*model.IstioEndpoint
		retry.UntilOrFail(t, func() bool {
			eps = c.endpoints.endpointCache.Get(hostname)
			return len(eps) == 1
		}, retry.Timeout(time.Second*2))
		return eps[0].Labels
	}

	// The ignored label never reaches the endpoint; other labels do.
	got := endpointLabels()
	assert.Equal(t, got["foo"], "bar")
	if _, f := got["role"]; f {
		t.Fatalf("ignored label is present on the endpoint: %v", got)
	}
	// Let the slice events settle before checking which events a pod update produces.
	fx.AssertEmpty(t, time.Millisecond*100)
	fx.Clear()

	// A change limited to an ignored label refreshes the proxy but does not recompute endpoints.
	pod.Labels["role"] = "stable"
	clienttest.Wrap(t, c.podsClient).CreateOrUpdate(pod)
	fx.StrictMatchOrFail(t, xdsfake.Event{
		Type: "proxy",
		ID:   "128.0.0.1",
	})
	fx.AssertEmpty(t, time.Millisecond*100)
	pods := c.pods.getPodsByIP("128.0.0.1")
	assert.Equal(t, pods != nil, true)
	assert.Equal(t, pods[0].Labels["role"], "stable")

	// A label that is not ignored still recomputes endpoints.
	pod.Labels["foo"] = "not-bar"
	clienttest.Wrap(t, c.podsClient).CreateOrUpdate(pod)
	fx.StrictMatchOrFail(t, xdsfake.Event{
		Type: "proxy",
		ID:   "128.0.0.1",
	},
		xdsfake.Event{
			Type:          "eds cache",
			ID:            "ratings.nsa.svc.company.com",
			EndpointCount: 1,
		},
		xdsfake.Event{
			Type: "xds",
			ID:   "ratings.nsa.svc.company.com",
		})
	got = endpointLabels()
	assert.Equal(t, got["foo"], "not-bar")
	if _, f := got["role"]; f {
		t.Fatalf("ignored label is present on the endpoint: %v", got)
	}
}

func TestHostNetworkPod(t *testing.T) {
	c, fx := NewFakeControllerWithOptions(t, FakeControllerOptions{})
	pods := clienttest.Wrap(t, c.podsClient)
	events := assert.NewTracker[string](t)
	c.AppendWorkloadHandler(func(instance *model.WorkloadInstance, event model.Event) {
		events.Record(fmt.Sprintf("%v/%v", instance.Name, event))
	})
	initTestEnv(t, c.client.Kube(), fx)
	createPod := func(ip, name string) {
		addPods(t, c, fx, generatePod([]string{ip}, name, "ns", "1", "", map[string]string{}, map[string]string{}))
	}

	createPod("128.0.0.1", "pod1")
	assert.Equal(t, c.pods.getPodKeys("128.0.0.1"), []types.NamespacedName{{Name: "pod1", Namespace: "ns"}})
	events.WaitOrdered("pod1/add", "pod1/update")
	createPod("128.0.0.1", "pod2")
	events.WaitOrdered("pod2/add", "pod2/update")
	assert.Equal(t, sets.New(c.pods.getPodKeys("128.0.0.1")...), sets.New(
		types.NamespacedName{Name: "pod1", Namespace: "ns"},
		types.NamespacedName{Name: "pod2", Namespace: "ns"},
	))

	p := c.pods.getPodByKey(types.NamespacedName{Name: "pod1", Namespace: "ns"})
	if p == nil || p.Name != "pod1" {
		t.Fatalf("unexpected pod: %v", p)
	}
	pods.Delete("pod1", "ns")
	pods.Delete("pod2", "ns")
	events.WaitOrdered("pod1/delete", "pod2/delete")
}

// Regression test for https://github.com/istio/istio/issues/20676
func TestIPReuse(t *testing.T) {
	c, fx := NewFakeControllerWithOptions(t, FakeControllerOptions{})
	pods := clienttest.Wrap(t, c.podsClient)
	initTestEnv(t, c.client.Kube(), fx)

	createPod := func(ip, name string) {
		addPods(t, c, fx, generatePod([]string{ip}, name, "ns", "1", "", map[string]string{}, map[string]string{}))
	}

	createPod("128.0.0.1", "pod")
	assert.Equal(t, c.pods.getPodKeys("128.0.0.1"), []types.NamespacedName{{Name: "pod", Namespace: "ns"}})

	// Change the pod IP. This can happen if the pod moves to another node, for example.
	createPod("128.0.0.2", "pod")
	assert.Equal(t, c.pods.getPodKeys("128.0.0.2"), []types.NamespacedName{{Name: "pod", Namespace: "ns"}})
	assert.Equal(t, c.pods.getPodKeys("128.0.0.1"), nil)

	// A new pod is created with the old IP. We should get new-pod, not pod
	createPod("128.0.0.1", "new-pod")
	assert.Equal(t, c.pods.getPodKeys("128.0.0.1"), []types.NamespacedName{{Name: "new-pod", Namespace: "ns"}})

	// A new pod is created with the same IP. This happens with hostNetwork, or maybe we miss an update somehow.
	createPod("128.0.0.1", "another-pod")
	assert.Equal(t, sets.New(c.pods.getPodKeys("128.0.0.1")...), sets.New(
		types.NamespacedName{Name: "new-pod", Namespace: "ns"},
		types.NamespacedName{Name: "another-pod", Namespace: "ns"},
	))

	fetch := func() sets.Set[types.NamespacedName] { return sets.New(c.pods.getPodKeys("128.0.0.1")...) }
	pods.Delete("another-pod", "ns")
	assert.EventuallyEqual(t, fetch, sets.New(types.NamespacedName{Name: "new-pod", Namespace: "ns"}))

	pods.Delete("new-pod", "ns")
	assert.EventuallyEqual(t, fetch, nil)
}

func waitForPod(t test.Failer, c *FakeController, ip string) {
	retry.UntilOrFail(t, func() bool {
		c.pods.RLock()
		defer c.pods.RUnlock()
		if _, ok := c.pods.podsByIP[ip]; ok {
			return true
		}
		return false
	})
}

func waitForNode(t test.Failer, c *FakeController, name string) {
	retry.UntilOrFail(t, func() bool {
		return c.nodes.Get(name, "") != nil
	}, retry.Timeout(time.Second*1), retry.Delay(time.Millisecond*5))
}

// Checks that events from the watcher create the proper internal structures
func TestPodCacheEvents(t *testing.T) {
	test.SetAtomicBoolForTest(t, features.DefaultSendUnhealthyEndpoints, false)
	test.SetAtomicBoolForTest(t, features.GlobalSendUnhealthyEndpoints, false)
	c, _ := NewFakeControllerWithOptions(t, FakeControllerOptions{})

	ns := "default"
	podCache := c.pods

	handled := 0
	podCache.c.handlers.AppendWorkloadHandler(func(*model.WorkloadInstance, model.Event) {
		handled++
	})

	f := podCache.onEvent

	ip := "172.0.3.35"
	pod1 := metav1.ObjectMeta{Name: "pod1", Namespace: ns}
	if err := f(nil, &v1.Pod{ObjectMeta: pod1}, model.EventAdd); err != nil {
		t.Error(err)
	}

	notReadyCondition := []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionFalse}}
	readyCondition := []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}

	if err := f(&v1.Pod{ObjectMeta: pod1, Status: v1.PodStatus{Conditions: notReadyCondition, PodIP: ip, Phase: v1.PodPending}},
		&v1.Pod{ObjectMeta: pod1, Status: v1.PodStatus{Conditions: notReadyCondition, PodIP: ip, Phase: v1.PodPending}},
		model.EventUpdate); err != nil {
		t.Error(err)
	}
	if handled != 0 {
		t.Errorf("notified workload handler %d times, want %d", handled, 0)
	}

	if err := f(&v1.Pod{ObjectMeta: pod1, Status: v1.PodStatus{Conditions: notReadyCondition, PodIP: ip, Phase: v1.PodPending}},
		&v1.Pod{ObjectMeta: pod1, Status: v1.PodStatus{Conditions: readyCondition, PodIP: ip, Phase: v1.PodPending}},
		model.EventUpdate); err != nil {
		t.Error(err)
	}
	if handled != 1 {
		t.Errorf("notified workload handler %d times, want %d", handled, 1)
	}
	assert.Equal(t, c.pods.getPodKeys(ip), []types.NamespacedName{{Name: "pod1", Namespace: "default"}})

	if err := f(&v1.Pod{ObjectMeta: pod1, Status: v1.PodStatus{Conditions: readyCondition, PodIP: ip, Phase: v1.PodPending}},
		&v1.Pod{ObjectMeta: pod1, Status: v1.PodStatus{Conditions: readyCondition, PodIP: ip, Phase: v1.PodFailed}}, model.EventUpdate); err != nil {
		t.Error(err)
	}
	if handled != 2 {
		t.Errorf("notified workload handler %d times, want %d", handled, 2)
	}
	assert.Equal(t, podCache.getPodKeys(ip), nil)

	pod1.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	if err := f(&v1.Pod{ObjectMeta: pod1, Status: v1.PodStatus{Conditions: readyCondition, PodIP: ip, Phase: v1.PodFailed}},
		&v1.Pod{ObjectMeta: pod1, Status: v1.PodStatus{PodIP: ip, Phase: v1.PodFailed}}, model.EventUpdate); err != nil {
		t.Error(err)
	}
	if handled != 2 {
		t.Errorf("notified workload handler %d times, want %d", handled, 2)
	}

	pod2 := metav1.ObjectMeta{Name: "pod2", Namespace: ns}
	if err := f(&v1.Pod{ObjectMeta: pod1, Status: v1.PodStatus{PodIP: ip, Phase: v1.PodFailed}},
		&v1.Pod{ObjectMeta: pod2, Status: v1.PodStatus{Conditions: readyCondition, PodIP: ip, Phase: v1.PodRunning}},
		model.EventAdd); err != nil {
		t.Error(err)
	}
	if handled != 3 {
		t.Errorf("notified workload handler %d times, want %d", handled, 3)
	}
	assert.Equal(t, sets.New(c.pods.getPodKeys(ip)...), sets.New(types.NamespacedName{Name: "pod2", Namespace: "default"}))

	if err := f(nil, &v1.Pod{ObjectMeta: pod1, Status: v1.PodStatus{PodIP: ip, Phase: v1.PodFailed}}, model.EventDelete); err != nil {
		t.Error(err)
	}
	if handled != 3 {
		t.Errorf("notified workload handler %d times, want %d", handled, 3)
	}
	assert.Equal(t, sets.New(c.pods.getPodKeys(ip)...), sets.New(types.NamespacedName{Name: "pod2", Namespace: "default"}))

	if err := f(&v1.Pod{ObjectMeta: pod2, Spec: v1.PodSpec{
		RestartPolicy: v1.RestartPolicyOnFailure,
	}, Status: v1.PodStatus{Conditions: readyCondition, PodIP: ip, Phase: v1.PodFailed}},
		&v1.Pod{ObjectMeta: pod2, Spec: v1.PodSpec{
			RestartPolicy: v1.RestartPolicyOnFailure,
		}, Status: v1.PodStatus{Conditions: readyCondition, PodIP: ip, Phase: v1.PodFailed}}, model.EventUpdate); err != nil {
		t.Error(err)
	}
	if handled != 4 {
		t.Errorf("notified workload handler %d times, want %d", handled, 4)
	}

	assert.Equal(t, c.pods.getPodsByIP(ip), nil)

	if err := f(nil, &v1.Pod{ObjectMeta: pod2, Status: v1.PodStatus{Conditions: readyCondition, PodIP: ip, Phase: v1.PodFailed}}, model.EventDelete); err != nil {
		t.Error(err)
	}
	if handled != 4 {
		t.Errorf("notified workload handler %d times, want %d", handled, 5)
	}
}

func TestPodCacheUnhealthyWorkloadEvents(t *testing.T) {
	for _, flags := range []struct {
		auto   bool
		global bool
	}{
		{auto: false, global: false},
		{auto: true, global: false},
		{auto: false, global: true},
		{auto: true, global: true},
	} {
		t.Run(fmt.Sprintf("auto=%v/global=%v", flags.auto, flags.global), func(t *testing.T) {
			test.SetAtomicBoolForTest(t, features.DefaultSendUnhealthyEndpoints, flags.auto)
			test.SetAtomicBoolForTest(t, features.GlobalSendUnhealthyEndpoints, flags.global)
			c, _ := NewFakeControllerWithOptions(t, FakeControllerOptions{})
			sendUnhealthy := flags.auto || flags.global
			type workloadEvent struct {
				Event  model.Event
				Health model.HealthStatus
			}
			var events []workloadEvent
			c.AppendWorkloadHandler(func(wi *model.WorkloadInstance, event model.Event) {
				assert.Equal(t, wi.Endpoint.SendUnhealthyEndpoints, sendUnhealthy)
				events = append(events, workloadEvent{Event: event, Health: wi.Endpoint.HealthStatus})
			})
			pod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "default"},
				Status: v1.PodStatus{
					Phase:      v1.PodRunning,
					Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionFalse}},
				},
			}
			var want []workloadEvent
			apply := func(next *v1.Pod, event model.Event, registered bool) {
				t.Helper()
				assert.NoError(t, c.pods.onEvent(pod, next, event))
				pod = next
				assert.Equal(t, events, want)
				assert.Equal(t, len(c.pods.getPodKeys("172.0.3.35")) > 0, registered)
			}
			// Even with unhealthy endpoints enabled, pods need an IP.
			apply(pod, model.EventAdd, false)
			pod.Status.PodIP = "172.0.3.35"
			if sendUnhealthy {
				want = append(want, workloadEvent{model.EventAdd, model.UnHealthy})
			}
			apply(pod, model.EventAdd, sendUnhealthy)

			ready := pod.DeepCopy()
			ready.Status.Conditions[0].Status = v1.ConditionTrue
			want = append(want, workloadEvent{model.EventUpdate, model.Healthy})
			apply(ready, model.EventUpdate, true)

			unready := pod.DeepCopy()
			unready.Status.Conditions[0].Status = v1.ConditionFalse
			event := model.EventDelete
			if sendUnhealthy {
				event = model.EventUpdate
			}
			want = append(want, workloadEvent{event, model.UnHealthy})
			apply(unready, model.EventUpdate, sendUnhealthy)

			ready = pod.DeepCopy()
			ready.Status.Conditions[0].Status = v1.ConditionTrue
			want = append(want, workloadEvent{model.EventUpdate, model.Healthy})
			apply(ready, model.EventUpdate, true)

			terminating := pod.DeepCopy()
			terminating.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			want = append(want, workloadEvent{model.EventDelete, model.Healthy})
			apply(terminating, model.EventUpdate, false)
			// The final delete must not notify handlers twice.
			apply(pod, model.EventDelete, false)

			// An eviction can remove the IP at the same time the pod becomes terminal.
			active := ready.DeepCopy()
			want = append(want, workloadEvent{model.EventAdd, model.Healthy})
			apply(active, model.EventAdd, true)
			failed := pod.DeepCopy()
			failed.Status.Phase = v1.PodFailed
			failed.Status.PodIP = ""
			want = append(want, workloadEvent{model.EventDelete, model.Healthy})
			apply(failed, model.EventUpdate, false)
		})
	}
}

func TestPodUpdates(t *testing.T) {
	c, fx := NewFakeControllerWithOptions(t, FakeControllerOptions{
		WatchedNamespaces: "nsa,nsb",
	})

	initTestEnv(t, c.client.Kube(), fx)

	// Namespace must be lowercase (nsA doesn't work)
	pods := []*v1.Pod{
		generatePod([]string{"128.0.0.1"}, "cpod1", "nsa", "", "", map[string]string{"app": "test-app"}, map[string]string{}),
		generatePod([]string{"128.0.0.2"}, "cpod2", "nsa", "", "", map[string]string{"app": "prod-app-1"}, map[string]string{}),
		generatePod([]string{"128.0.0.3"}, "cpod3", "nsb", "", "", map[string]string{"app": "prod-app-2"}, map[string]string{}),
	}

	addPods(t, c, fx, pods...)

	// Verify podCache
	wantLabels := map[string]labels.Instance{
		"128.0.0.1": {"app": "test-app"},
		"128.0.0.2": {"app": "prod-app-1"},
		"128.0.0.3": {"app": "prod-app-2"},
	}
	for addr, wantTag := range wantLabels {
		pod := c.pods.getPodsByIP(addr)
		if pod == nil {
			t.Error("Not found ", addr)
			continue
		}
		if !apiequality.Semantic.DeepEqual(wantTag, labels.Instance(pod[0].Labels)) {
			t.Errorf("Expected %v got %v", wantTag, labels.Instance(pod[0].Labels))
		}
	}

	// This pod exists, but should not be in the cache because it is in a
	// namespace not watched by the controller.
	assert.Equal(t, c.pods.getPodsByIP("128.0.0.4"), nil)

	// This pod should not be in the cache because it never existed.
	assert.Equal(t, c.pods.getPodsByIP("128.0.0.128"), nil)
}

func TestGetPortMapNativeSidecar(t *testing.T) {
	nativeSidecarRestartPolicy := v1.ContainerRestartPolicyAlways
	pod := &v1.Pod{
		Spec: v1.PodSpec{
			InitContainers: []v1.Container{
				{
					Name: "regular-init",
					Ports: []v1.ContainerPort{
						{
							Name:          "init-port",
							ContainerPort: 9090,
							Protocol:      v1.ProtocolTCP,
						},
					},
				},
				{
					Name:          "native-sidecar",
					RestartPolicy: &nativeSidecarRestartPolicy,
					Ports: []v1.ContainerPort{
						{
							Name:          "grpc",
							ContainerPort: 8080,
							Protocol:      v1.ProtocolTCP,
						},
					},
				},
			},
			Containers: []v1.Container{
				{
					Name: "main",
					Ports: []v1.ContainerPort{
						{
							Name:          "http",
							ContainerPort: 80,
							Protocol:      v1.ProtocolTCP,
						},
					},
				},
			},
		},
	}

	pmap := getPortMap(pod)

	// Regular container port should be included.
	if port, ok := pmap["http"]; !ok || port != 80 {
		t.Errorf("expected http port 80, got %d (found=%v)", port, ok)
	}

	// Native sidecar init container port should be included.
	if port, ok := pmap["grpc"]; !ok || port != 8080 {
		t.Errorf("expected grpc port 8080, got %d (found=%v)", port, ok)
	}

	// Regular init container port should NOT be included.
	if _, ok := pmap["init-port"]; ok {
		t.Error("regular init container port should not be in port map")
	}
}
