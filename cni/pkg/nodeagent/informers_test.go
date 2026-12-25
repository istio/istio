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

package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"istio.io/api/annotation"
	"istio.io/api/label"
	"istio.io/istio/cni/pkg/util"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/monitoring/monitortest"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
)

func TestInformerExistingPodAddedWhenNsLabeled(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test"}}
	client := kube.NewFakeClient(ns, pod)
	fs := &fakeServer{}

	fs.On("AddPodToMesh",
		ctx,
		mock.IsType(pod),
		util.GetPodIPsIfPresent(pod),
		"",
	).Once().Return(nil)

	_, mt := populateClientAndWaitForInformer(ctx, t, client, fs, 2, 1)

	// label the namespace
	labelsPatch := []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":"%s"}}}`,
		label.IoIstioDataplaneMode.Name, constants.DataplaneModeAmbient))
	_, err := client.Kube().CoreV1().Namespaces().Patch(ctx, ns.Name,
		types.MergePatchType, labelsPatch, metav1.PatchOptions{})
	assert.NoError(t, err)

	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(4))

	assertPodAnnotated(t, client, pod)

	// Assert expected calls actually made
	fs.AssertExpectations(t)
}

func TestInformerExistingPodAddErrorRetriesIfRetryable(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test"}}
	client := kube.NewFakeClient(ns, pod)
	fs := &fakeServer{}

	fs.On("AddPodToMesh",
		ctx,
		mock.IsType(pod),
		util.GetPodIPsIfPresent(pod),
		"",
	).Once().Return(errors.New("something failed"))

	fs.On("AddPodToMesh",
		ctx,
		mock.IsType(pod),
		util.GetPodIPsIfPresent(pod),
		"",
	).Once().Return(errors.New("something failed"))

	fs.On("AddPodToMesh",
		ctx,
		mock.IsType(pod),
		util.GetPodIPsIfPresent(pod),
		"",
	).Return(nil)

	_, mt := populateClientAndWaitForInformer(ctx, t, client, fs, 2, 1)

	// label the namespace
	labelsPatch := []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":"%s"}}}`,
		label.IoIstioDataplaneMode.Name, constants.DataplaneModeAmbient))
	_, err := client.Kube().CoreV1().Namespaces().Patch(ctx, ns.Name,
		types.MergePatchType, labelsPatch, metav1.PatchOptions{})
	assert.NoError(t, err)

	mt.Assert(EventTotals.Name(), map[string]string{"type": "add"}, monitortest.Exactly(2))
	// Unfortunately the scenario tested here is inherently racy - once the first AddPodToMesh
	// fails, we annotate with a partial status, and the original event is queued by the informer for retry.
	//
	// However the partial status *also* triggers its own new update event, and given that the informer
	// doesn't "diff" old and new events, we can't tell them apart. This is fine tho, since `Adds` are
	// idempotent, one or both of them will succeed (we don't care which) and will ultimately annotate
	// + enroll the pod.
	//
	// This does make event-counting tricky tho, since the event count varies depending on which event
	// happens to win the race (or if they *both* win and AddPodToMesh gets called 2x),
	// so we have to rely on AtLeast here (sometimes it's 9, sometimes it's 8)
	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.AtLeast(8))

	assertPodAnnotated(t, client, pod)

	// Assert expected calls actually made
	fs.AssertExpectations(t)
}

func TestInformerExistingPodAddErrorAnnotatesWithPartialStatusOnRetry(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test"}}
	client := kube.NewFakeClient(ns, pod)
	fs := &fakeServer{}

	call := fs.On("AddPodToMesh",
		ctx,
		mock.IsType(pod),
		util.GetPodIPsIfPresent(pod),
		"",
	).Return(errors.New("something failed"))

	_, mt := populateClientAndWaitForInformer(ctx, t, client, fs, 2, 1)

	// label the namespace
	labelsPatch := []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":"%s"}}}`,
		label.IoIstioDataplaneMode.Name, constants.DataplaneModeAmbient))
	_, err := client.Kube().CoreV1().Namespaces().Patch(ctx, ns.Name,
		types.MergePatchType, labelsPatch, metav1.PatchOptions{})
	assert.NoError(t, err)

	// wait for all update events to settle
	// 1. init ns reconcile 2. ns label reconcile 3. pod reconcile 4. pod partial anno
	// 5. retry 6. retry
	// This must be AtLeast because informer will keep retrying. We just need to wait for enough events
	// to know the pod got a partial annotation
	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.AtLeast(6))

	assertPodAnnotatedPending(t, client, pod)

	// allow the call to succeed, this will stop further retry events from occurring
	call.Return(nil)
	// assert that the pod has been annotated before we proceed
	assertPodAnnotated(t, client, pod)

	// Assert expected calls actually made
	fs.AssertExpectations(t)
}

func TestInformerExistingPodAddErrorDoesNotRetryIfNotRetryable(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test"}}
	client := kube.NewFakeClient(ns, pod)
	fs := &fakeServer{}

	fs.On("AddPodToMesh",
		ctx,
		mock.IsType(pod),
		util.GetPodIPsIfPresent(pod),
		"",
	).Once().Return(ErrNonRetryableAdd)

	_, mt := populateClientAndWaitForInformer(ctx, t, client, fs, 2, 1)

	// label the namespace
	labelsPatch := []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":"%s"}}}`,
		label.IoIstioDataplaneMode.Name, constants.DataplaneModeAmbient))
	_, err := client.Kube().CoreV1().Namespaces().Patch(ctx, ns.Name,
		types.MergePatchType, labelsPatch, metav1.PatchOptions{})
	assert.NoError(t, err)

	// wait for all update events to settle
	// total 3:
	// 1. init ns reconcile 2. ns label reconcile 3. pod reconcile (fail)
	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(3))

	assertPodNotAnnotated(t, client, pod)

	// Assert expected calls actually made
	fs.AssertExpectations(t)
}

func TestInformerExistingPodAddedWhenDualStack(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIPs: []corev1.PodIP{
				{
					IP: "11.1.1.12",
				},
			},
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test"}}

	client := kube.NewFakeClient(ns, pod)

	fs := &fakeServer{}

	fs.On("AddPodToMesh",
		ctx,
		mock.IsType(pod),
		util.GetPodIPsIfPresent(pod),
		"",
	).Once().Return(nil)

	_, mt := populateClientAndWaitForInformer(ctx, t, client, fs, 2, 1)

	// label the namespace
	labelsPatch := []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":"%s"}}}`,
		label.IoIstioDataplaneMode.Name, constants.DataplaneModeAmbient))
	_, err := client.Kube().CoreV1().Namespaces().Patch(ctx, ns.Name,
		types.MergePatchType, labelsPatch, metav1.PatchOptions{})
	assert.NoError(t, err)

	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(4))

	assertPodAnnotated(t, client, pod)

	// Assert expected calls actually made
	fs.AssertExpectations(t)
}

func TestInformerExistingPodNotAddedIfNoIPInAnyStatusField(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIPs: []corev1.PodIP{},
			PodIP:  "",
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test"}}

	client := kube.NewFakeClient(ns, pod)

	fs := &fakeServer{}

	_, mt := populateClientAndWaitForInformer(ctx, t, client, fs, 2, 1)

	// label the namespace
	labelsPatch := []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":"%s"}}}`,
		label.IoIstioDataplaneMode.Name, constants.DataplaneModeAmbient))
	_, err := client.Kube().CoreV1().Namespaces().Patch(ctx, ns.Name,
		types.MergePatchType, labelsPatch, metav1.PatchOptions{})
	assert.NoError(t, err)

	// wait for all update events to settle
	// total 3: 1. init ns reconcile 2. ns label reconcile 3. pod reconcile
	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(3))

	assertPodNotAnnotated(t, client, pod)

	// Assert expected calls (not) actually made
	fs.AssertExpectations(t)
}

func TestInformerExistingHostNetworkPodNotAddedWhenNsLabeled(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Host network pods have no netns of their own to capture, so they must never be
	// enrolled, even in an ambient-labeled namespace. Note the pod has a valid IP:
	// hostNetwork is the only thing keeping it out of the mesh.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: corev1.PodSpec{
			NodeName:    NodeName,
			HostNetwork: true,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test"}}

	client := kube.NewFakeClient(ns, pod)

	fs := &fakeServer{}

	_, mt := populateClientAndWaitForInformer(ctx, t, client, fs, 2, 1)

	// label the namespace
	labelsPatch := []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":"%s"}}}`,
		label.IoIstioDataplaneMode.Name, constants.DataplaneModeAmbient))
	_, err := client.Kube().CoreV1().Namespaces().Patch(ctx, ns.Name,
		types.MergePatchType, labelsPatch, metav1.PatchOptions{})
	assert.NoError(t, err)

	// wait for all update events to settle
	// total 3: 1. init ns reconcile 2. ns label reconcile 3. pod reconcile
	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(3))

	assertPodNotAnnotated(t, client, pod)

	// Assert no dataplane calls (e.g. AddPodToMesh) were made
	fs.AssertExpectations(t)
}

func TestInformerExistingPodRemovedWhenNsUnlabeled(t *testing.T) {
	setupLogging()
	NodeName = "testnode"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "test"},
		// TODO: once we if the add pod bug, re-enable this and remove the patch below
		//		Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},

	}

	client := kube.NewFakeClient(ns, pod)

	fs := &fakeServer{}

	fs.On("AddPodToMesh",
		ctx,
		mock.IsType(pod),
		util.GetPodIPsIfPresent(pod),
		"",
	).Once().Return(nil)

	_, mt := populateClientAndWaitForInformer(ctx, t, client, fs, 2, 1)

	log.Debug("labeling namespace")
	_, err := client.Kube().CoreV1().Namespaces().Patch(ctx, ns.Name,
		types.MergePatchType, []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":"%s"}}}`,
			label.IoIstioDataplaneMode.Name, constants.DataplaneModeAmbient)), metav1.PatchOptions{})
	assert.NoError(t, err)

	// wait for all update events to settle
	// total 3: 1. init ns reconcile 2. ns label reconcile 3. pod reconcile 4. pod annotate
	// for all that tho, we should only get 1 ADD, as enforced by mock
	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(4))

	// wait for the pod to be annotated
	// after Pod annotated, another update event will be triggered.
	assertPodAnnotated(t, client, pod)

	// Assert expected calls actually made
	fs.AssertExpectations(t)

	// unlabelling the namespace should cause only one RemovePodFromMesh to happen
	fs.On("RemovePodFromMesh",
		ctx,
		mock.Anything,
		false,
	).Once().Return(nil)

	// unlabel the namespace
	labelsPatch := []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":null}}}`,
		label.IoIstioDataplaneMode.Name))
	_, err = client.Kube().CoreV1().Namespaces().Patch(ctx, ns.Name,
		types.MergePatchType, labelsPatch, metav1.PatchOptions{})
	assert.NoError(t, err)

	// wait for another 3 update events for unlabel, total of 7
	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(7))

	assertPodNotAnnotated(t, client, pod)

	// Assert expected calls actually made
	fs.AssertExpectations(t)
}

func TestInformerExistingPodRemovalRetriesOnFailure(t *testing.T) {
	setupLogging()
	NodeName = "testnode"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "test"},
		// TODO: once we if the add pod bug, re-enable this and remove the patch below
		//		Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},

	}

	client := kube.NewFakeClient(ns, pod)

	fs := &fakeServer{}

	fs.On("AddPodToMesh",
		ctx,
		mock.IsType(pod),
		util.GetPodIPsIfPresent(pod),
		"",
	).Once().Return(nil)

	_, mt := populateClientAndWaitForInformer(ctx, t, client, fs, 2, 1)

	log.Debug("labeling namespace")
	_, err := client.Kube().CoreV1().Namespaces().Patch(ctx, ns.Name,
		types.MergePatchType, []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":"%s"}}}`,
			label.IoIstioDataplaneMode.Name, constants.DataplaneModeAmbient)), metav1.PatchOptions{})
	assert.NoError(t, err)

	// wait for all update events to settle
	// total 3: 1. init ns reconcile 2. ns label reconcile 3. pod reconcile 4. pod annotate
	// for all that tho, we should only get 1 ADD, as enforced by mock
	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(4))

	// wait for the pod to be annotated
	// after Pod annotated, another update event will be triggered.
	assertPodAnnotated(t, client, pod)

	// Assert expected calls actually made
	fs.AssertExpectations(t)

	// Failure should cause a retry
	fs.On("RemovePodFromMesh",
		ctx,
		mock.Anything,
		false,
	).Once().Return(errors.New("SOME ERR"))

	fs.On("RemovePodFromMesh",
		ctx,
		mock.Anything,
		false,
	).Once().Return(nil)

	// unlabel the namespace
	labelsPatch := []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":null}}}`,
		label.IoIstioDataplaneMode.Name))
	_, err = client.Kube().CoreV1().Namespaces().Patch(ctx, ns.Name,
		types.MergePatchType, labelsPatch, metav1.PatchOptions{})
	assert.NoError(t, err)

	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(8))

	assertPodNotAnnotated(t, client, pod)

	// Assert expected calls actually made
	fs.AssertExpectations(t)
}

func TestInformerExistingPodRemovedWhenPodLabelRemoved(t *testing.T) {
	setupLogging()
	NodeName = "testnode"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "test"},
	}

	client := kube.NewFakeClient(ns, pod)

	fs := &fakeServer{}

	fs.On("AddPodToMesh",
		ctx,
		mock.IsType(pod),
		util.GetPodIPsIfPresent(pod),
		"",
	).Once().Return(nil)

	_, mt := populateClientAndWaitForInformer(ctx, t, client, fs, 2, 1)

	log.Debug("labeling namespace")
	_, err := client.Kube().CoreV1().Namespaces().Patch(ctx, ns.Name,
		types.MergePatchType, []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":"%s"}}}`,
			label.IoIstioDataplaneMode.Name, constants.DataplaneModeAmbient)), metav1.PatchOptions{})
	assert.NoError(t, err)

	// wait for all update events to settle
	// total 4: 1. init ns reconcile 2. ns label reconcile 3. pod reconcile 4. pod annotate
	// for all that tho, we should only get 1 ADD, as enforced by mock
	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(4))

	// wait for the pod to be annotated
	// after Pod annotated, another update event will be triggered.
	assertPodAnnotated(t, client, pod)

	// Assert expected calls actually made
	fs.AssertExpectations(t)

	// annotate Pod as disabled should cause only one RemovePodFromMesh to happen
	fs.On("RemovePodFromMesh",
		ctx,
		mock.Anything,
		false,
	).Once().Return(nil)

	// label the pod for exclusion
	labelsPatch := []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":"%s"}}}`,
		label.IoIstioDataplaneMode.Name, constants.DataplaneModeNone))
	_, err = client.Kube().CoreV1().Pods(pod.Namespace).Patch(ctx, pod.Name,
		types.MergePatchType, labelsPatch, metav1.PatchOptions{})
	assert.NoError(t, err)

	// wait for update events
	// Expecting 2 - 1. pod unlabel (us) 2. pod un-annotate (informer)
	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(6))

	assertPodNotAnnotated(t, client, pod)

	// patch a test label to emulate a POD update event
	_, err = client.Kube().CoreV1().Pods(pod.Namespace).Patch(ctx, pod.Name,
		types.MergePatchType, []byte(`{"metadata":{"labels":{"test":"update"}}}`), metav1.PatchOptions{})
	assert.NoError(t, err)

	// wait for an update event
	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(7))

	assertPodNotAnnotated(t, client, pod)

	// Assert expected calls actually made
	fs.AssertExpectations(t)
}

func TestInformerJobPodRemovalRetriesOnErrorEvenIfPodTerminal(t *testing.T) {
	setupLogging()
	NodeName = "testnode"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "test"},
		// TODO: once we if the add pod bug, re-enable this and remove the patch below
		//		Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},

	}

	client := kube.NewFakeClient(ns, pod)

	fs := &fakeServer{}

	fs.On("AddPodToMesh",
		ctx,
		mock.IsType(pod),
		util.GetPodIPsIfPresent(pod),
		"",
	).Once().Return(nil)

	_, mt := populateClientAndWaitForInformer(ctx, t, client, fs, 2, 1)

	log.Debug("labeling namespace")
	_, err := client.Kube().CoreV1().Namespaces().Patch(ctx, ns.Name,
		types.MergePatchType, []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":"%s"}}}`,
			label.IoIstioDataplaneMode.Name, constants.DataplaneModeAmbient)), metav1.PatchOptions{})
	assert.NoError(t, err)

	// wait for all update events to settle
	// total 3: 1. init ns reconcile 2. ns label reconcile 3. pod reconcile 4. Pod annotate.
	// for all that tho, we should only get 1 ADD, as enforced by mock
	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(4))

	// wait for the pod to be annotated
	// after Pod annotated, another update event will be triggered.
	assertPodAnnotated(t, client, pod)

	// Assert expected calls actually made
	fs.AssertExpectations(t)

	fs.On("RemovePodFromMesh",
		ctx,
		mock.Anything,
		true,
	).Once().Return(errors.New("SOME REMOVE ERR"))

	fs.On("RemovePodFromMesh",
		ctx,
		mock.Anything,
		true,
	).Once().Return(nil)

	// Patch the pod to a succeeded status
	phasePatch := []byte(`{"status":{"phase":"Succeeded"}}`)
	_, err = client.Kube().CoreV1().Pods(pod.Namespace).Patch(ctx, pod.Name,
		types.MergePatchType, phasePatch, metav1.PatchOptions{})
	assert.NoError(t, err)

	// wait for 2 more update events (status change + un-annotate)
	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(7))

	assertPodNotAnnotated(t, client, pod)

	// Assert expected calls actually made
	fs.AssertExpectations(t)
}

func TestInformerJobPodRemovedWhenPodTerminates(t *testing.T) {
	setupLogging()
	NodeName = "testnode"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "test"},
		// TODO: once we if the add pod bug, re-enable this and remove the patch below
		//		Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},

	}

	client := kube.NewFakeClient(ns, pod)

	fs := &fakeServer{}

	fs.On("AddPodToMesh",
		ctx,
		mock.IsType(pod),
		util.GetPodIPsIfPresent(pod),
		"",
	).Once().Return(nil)

	_, mt := populateClientAndWaitForInformer(ctx, t, client, fs, 2, 1)

	log.Debug("labeling namespace")
	_, err := client.Kube().CoreV1().Namespaces().Patch(ctx, ns.Name,
		types.MergePatchType, []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":"%s"}}}`,
			label.IoIstioDataplaneMode.Name, constants.DataplaneModeAmbient)), metav1.PatchOptions{})
	assert.NoError(t, err)

	// wait for all update events to settle
	// total 3: 1. init ns reconcile 2. ns label reconcile 3. pod reconcile 4. Pod annotate.
	// for all that tho, we should only get 1 ADD, as enforced by mock
	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(4))

	// wait for the pod to be annotated
	// after Pod annotated, another update event will be triggered.
	assertPodAnnotated(t, client, pod)

	// Assert expected calls actually made
	fs.AssertExpectations(t)

	// annotate Pod as disabled should cause only one RemovePodFromMesh to happen
	fs.On("RemovePodFromMesh",
		ctx,
		mock.Anything,
		true,
	).Once().Return(nil)

	// Patch the pod to a succeeded status
	phasePatch := []byte(`{"status":{"phase":"Succeeded"}}`)
	_, err = client.Kube().CoreV1().Pods(pod.Namespace).Patch(ctx, pod.Name,
		types.MergePatchType, phasePatch, metav1.PatchOptions{})
	assert.NoError(t, err)

	// wait for 2 more update events (status change + un-annotate)
	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(6))

	assertPodNotAnnotated(t, client, pod)

	fs.On("AddPodToMesh",
		ctx,
		mock.Anything,
		util.GetPodIPsIfPresent(pod),
		"",
	).Once().Return(nil)

	// Now bring it back
	// Patch the pod back to a running status
	phaseRunPatch := []byte(`{"status":{"phase":"Running"}}`)
	_, err = client.Kube().CoreV1().Pods(pod.Namespace).Patch(ctx, pod.Name,
		types.MergePatchType, phaseRunPatch, metav1.PatchOptions{})
	assert.NoError(t, err)

	// wait for 2 more update events (status change (again) + re-annotate)
	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(8))

	assertPodAnnotated(t, client, pod)

	// Assert expected calls actually made
	fs.AssertExpectations(t)
}

func TestInformerGetActiveAmbientPodSnapshotOnlyReturnsActivePods(t *testing.T) {
	setupLogging()
	NodeName = "testnode"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	enrolledNotRedirected := kube.EnsureTypeMeta(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "enrolled-not-redirected",
			Namespace: "test",
			UID:       "12345",
			Labels:    map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	})
	redirectedNotEnrolled := kube.EnsureTypeMeta(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "redirected-not-enrolled",
			Namespace:   "test",
			UID:         "12346",
			Annotations: map[string]string{annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled},
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.13",
		},
	})
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns, enrolledNotRedirected, redirectedNotEnrolled)
	fs := &fakeServer{}
	fs.Start(ctx)

	server := getFakeDP(fs, client.Kube())

	handlers := setupHandlers(ctx, client, server, "istio-system", defaultAmbientSelector, nil)
	client.RunAndWait(ctx.Done())
	pods := handlers.GetActiveAmbientPodSnapshot()

	// Should only return pods with the annotation indicating they are actually redirected at this time,
	// not pods that are just scheduled to be enrolled.
	assert.Equal(t, len(pods), 1)
	assert.Equal(t, pods[0], redirectedNotEnrolled)
}

func TestInformerGetActiveAmbientPodSnapshotSkipsTerminatedJobPods(t *testing.T) {
	setupLogging()
	NodeName = "testnode"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	enrolledNotRedirected := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "enrolled-not-redirected",
			Namespace: "test",
			UID:       "12345",
			Labels:    map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	enrolledButTerminated := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "enrolled-but-terminated",
			Namespace:   "test",
			UID:         "12345",
			Labels:      map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
			Annotations: map[string]string{annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled},
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
			Phase: corev1.PodFailed,
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns, enrolledNotRedirected, enrolledButTerminated)
	fs := &fakeServer{}
	fs.Start(ctx)

	server := getFakeDP(fs, client.Kube())

	handlers := setupHandlers(ctx, client, server, "istio-system", defaultAmbientSelector, nil)
	client.RunAndWait(ctx.Done())
	pods := handlers.GetActiveAmbientPodSnapshot()

	// Should skip both pods - the one that's labeled but not annotated, and the one that's annotated but terminated.
	assert.Equal(t, len(pods), 0)
}

func TestInformerAmbientEnabledReturnsPodIfEnabled(t *testing.T) {
	setupLogging()
	NodeName = "testnode"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
			UID:       "1234",
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns, pod)
	fs := &fakeServer{}
	fs.Start(ctx)

	server := getFakeDP(fs, client.Kube())

	handlers := setupHandlers(ctx, client, server, "istio-system", defaultAmbientSelector, nil)
	client.RunAndWait(ctx.Done())
	_, err := handlers.GetPodIfAmbientEnabled(pod.Name, ns.Name)

	assert.NoError(t, err)
}

func TestInformerAmbientEnabledReturnsNoPodIfNotEnabled(t *testing.T) {
	setupLogging()
	NodeName = "testnode"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
			UID:       "1234",
			Labels:    map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeNone},
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns, pod)
	fs := &fakeServer{}

	handlers, _ := populateClientAndWaitForInformer(ctx, t, client, fs, 2, 1)

	disabledPod, err := handlers.GetPodIfAmbientEnabled(pod.Name, ns.Name)

	assert.NoError(t, err)
	assert.Equal(t, disabledPod, nil)
}

func TestInformerAmbientEnabledReturnsNoPodIfHostNetwork(t *testing.T) {
	setupLogging()
	NodeName = "testnode"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// GetPodIfAmbientEnabled feeds the CNI-event enrollment path, whose netns
	// resolution can fall back to guessing via /proc scans. Host network pods must be
	// rejected here so that fallback is never entered for them.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
			UID:       "1234",
		},
		Spec: corev1.PodSpec{
			NodeName:    NodeName,
			HostNetwork: true,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns, pod)
	fs := &fakeServer{}

	handlers, _ := populateClientAndWaitForInformer(ctx, t, client, fs, 2, 1)

	hostNetworkPod, err := handlers.GetPodIfAmbientEnabled(pod.Name, ns.Name)

	assert.NoError(t, err)
	assert.Equal(t, hostNetworkPod, nil)
}

func TestInformerAmbientEnabledReturnsErrorIfBogusNS(t *testing.T) {
	setupLogging()
	NodeName = "testnode"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
			UID:       "1234",
			Labels:    map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeNone},
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns, pod)
	fs := &fakeServer{}
	fs.Start(ctx)

	server := getFakeDP(fs, client.Kube())

	handlers := setupHandlers(ctx, client, server, "istio-system", defaultAmbientSelector, nil)
	client.RunAndWait(ctx.Done())
	disabledPod, err := handlers.GetPodIfAmbientEnabled(pod.Name, "what")

	assert.Error(t, err)
	assert.Equal(t, disabledPod, nil)
}

func TestInformerExistingPodAddedWhenItPreExists(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns, pod)

	fs := &fakeServer{}

	fs.On("AddPodToMesh",
		ctx,
		mock.IsType(pod),
		util.GetPodIPsIfPresent(pod),
		"",
	).Once().Return(nil)

	_, _ = populateClientAndWaitForInformer(ctx, t, client, fs, 2, 2)

	assertPodAnnotated(t, client, pod)

	// check expectations on mocked calls
	fs.AssertExpectations(t)
}

// Double-adds are something we want to guard against - this is because unlike
// Remove operations, there are 2 sources of Adds (potentially) - the CNI plugin
// and the informer. This test is designed to simulate the case where the informer
// gets a stale event for a pod that has already been Added by the CNI plugin.
func TestInformerPendingPodSkippedIfAlreadyLabeledAndEventStale(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test",
			Namespace:   "test",
			Annotations: map[string]string{annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled},
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
			Phase: corev1.PodPending,
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns, pod)

	fs := &fakeServer{}

	handlers, mt := populateClientAndWaitForInformer(ctx, t, client, fs, 2, 1)

	// We've started the informer with a Pending pod that has an
	// annotation indicating it was already enrolled

	// Now, force thru a stale pod event that lacks that annotation
	fakePod := pod.DeepCopy()
	fakePod.ObjectMeta.Annotations = map[string]string{}

	fakeEvent := controllers.Event{
		Event: controllers.EventUpdate,
		Old:   fakePod,
		New:   fakePod,
	}
	handlers.reconcile(fakeEvent)

	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(2))

	// Pod should still be annotated
	assertPodAnnotated(t, client, pod)

	// None of our remove or add mocks should have been called
	fs.AssertExpectations(t)
}

func TestInformerSkipsUpdateEventIfPodNotActuallyPresentAnymore(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fakePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test",
			Namespace:   "test",
			Annotations: map[string]string{annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled},
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
			Phase: corev1.PodPending,
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns)

	fs := &fakeServer{}

	handlers, mt := populateClientAndWaitForInformer(ctx, t, client, fs, 1, 0)

	// Now, force thru a stale pod update event that would normally trigger add/remove
	// in the informer if the pod existed
	fakePodNew := fakePod.DeepCopy()
	fakePodNew.ObjectMeta.Annotations = map[string]string{}
	// We've started the informer, but there is no pod in the cluster.
	// Now force thru a "stale" event for an enrolled pod no longer in the cluster.
	fakeEvent := controllers.Event{
		Event: controllers.EventUpdate,
		Old:   fakePod,
		New:   fakePodNew,
	}
	handlers.reconcile(fakeEvent)

	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(1))

	// None of our remove or add mocks should have been called
	fs.AssertExpectations(t)
}

func TestInformerStillHandlesDeleteEventIfPodNotActuallyPresentAnymore(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fakePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test",
			Namespace:   "test",
			Annotations: map[string]string{annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled},
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
			Phase: corev1.PodPending,
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns)

	fs := &fakeServer{}

	// Pod deletion event should trigger one RemovePodFromMesh, even if the pod doesn't exist anymore
	fs.On("RemovePodFromMesh",
		ctx,
		mock.Anything,
		true,
	).Once().Return(nil)

	handlers, mt := populateClientAndWaitForInformer(ctx, t, client, fs, 1, 0)

	// Now, force thru a pod delete
	fakePodNew := fakePod.DeepCopy()
	fakePodNew.ObjectMeta.Annotations = map[string]string{}
	// We've started the informer, but there is no pod in the cluster.
	// Now force thru a "stale" event for an enrolled pod no longer in the cluster.
	fakeEvent := controllers.Event{
		Event: controllers.EventDelete,
		Old:   fakePod,
		New:   nil,
	}
	handlers.reconcile(fakeEvent)

	mt.Assert(EventTotals.Name(), map[string]string{"type": "delete"}, monitortest.Exactly(1))

	fs.AssertExpectations(t)
}

func TestInformerDrainsTerminatingPods(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	terminating := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test",
			Namespace:         "test",
			UID:               "12345",
			Annotations:       map[string]string{annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled},
			DeletionTimestamp: &metav1.Time{Time: time.Now()},
			Finalizers:        []string{"test"},
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
			Phase: corev1.PodRunning,
		},
	}
	running := terminating.DeepCopy()
	running.DeletionTimestamp = nil
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns, terminating)
	fs := &fakeServer{}
	handlers := setupHandlersWithFakeDataplane(ctx, client, fs)

	// The drain is called inline, so it is recorded in queue order ahead of any later delete.
	fs.On("DrainPodInMesh", mock.Anything, mock.Anything).Return(nil)
	assert.NoError(t, handlers.reconcilePod(controllers.Event{
		Event: controllers.EventUpdate,
		Old:   running,
		New:   terminating,
	}))
	fs.AssertNumberOfCalls(t, "DrainPodInMesh", 1)

	// The drain follows the pod's state, not the update that set its deletion timestamp: an update
	// whose old pod was already terminating (as after an agent restart) drains too. The ztunnel
	// server dedupes the repeat.
	assert.NoError(t, handlers.reconcilePod(controllers.Event{
		Event: controllers.EventUpdate,
		Old:   terminating,
		New:   terminating,
	}))
	fs.AssertNumberOfCalls(t, "DrainPodInMesh", 2)
}

// setupHandlersWithFakeDataplane wires the informer handlers to talk directly to the
// fakeServer mock instead of the real meshDataplane, so tests can assert on
// SyncHostProbeIPSet. The queue is intentionally not started tests drive
// reconcile() directly so the only dataplane calls are the ones under test.
func setupHandlersWithFakeDataplane(ctx context.Context, client kube.Client, fs *fakeServer) *InformerHandlers {
	handlers := setupHandlers(ctx, client, fs, "istio-system", defaultAmbientSelector, nil)
	client.RunAndWait(ctx.Done())
	kube.WaitForCacheSync("test", ctx.Done(), handlers.pods.HasSynced, handlers.namespaces.HasSynced)
	return handlers
}

// An already-enrolled pod whose probe IP reappears (e.g. the startup snapshot pruned it
// while Status.PodIPs was momentarily empty after a node/kubelet restart) should have its
// host probe ipset entry re-asserted exactly once, with no add/remove since enrollment is
// otherwise unchanged.
func TestInformerEnrolledPodProbeIPSetReassertedWhenIPReappears(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test",
			Namespace:   "test",
			Annotations: map[string]string{annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled},
		},
		Spec:   corev1.PodSpec{NodeName: NodeName},
		Status: corev1.PodStatus{PodIP: "11.1.1.12"},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns, pod)
	fs := &fakeServer{}
	fs.On("SyncHostProbeIPSet", mock.IsType(pod), util.GetPodIPsIfPresent(pod)).Once().Return(nil)
	fs.On("ReconcileEnrollment", mock.Anything, mock.IsType([]*corev1.Pod{})).Once().Return(nil)

	handlers := setupHandlersWithFakeDataplane(ctx, client, fs)

	// The previous event observed no IP (snapshot pruned the entry); the current cache has
	// it back. That IP-less -> IP transition is what triggers the self-heal.
	iplessOldPod := pod.DeepCopy()
	iplessOldPod.Status.PodIP = ""
	iplessOldPod.Status.PodIPs = nil

	assert.NoError(t, handlers.reconcile(controllers.Event{
		Event: controllers.EventUpdate,
		Old:   iplessOldPod,
		New:   pod,
	}))

	fs.AssertExpectations(t)
}

// A new pod IP on an already-enrolled pod is the observable side of a replaced sandbox: the
// pod keeps its UID, so the enrollment annotation still says "enrolled" while the network
// namespace it was enrolled in is gone. The informer must ask the dataplane to re-check that
// pod's namespace, not just re-assert its ipset entry.
func TestInformerEnrolledPodEnrollmentReconciledWhenIPChanges(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test",
			Namespace:   "test",
			Annotations: map[string]string{annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled},
		},
		Spec:   corev1.PodSpec{NodeName: NodeName},
		Status: corev1.PodStatus{PodIP: "11.1.1.12"},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns, pod)
	fs := &fakeServer{}
	fs.On("SyncHostProbeIPSet", mock.IsType(pod), util.GetPodIPsIfPresent(pod)).Once().Return(nil)
	fs.On("ReconcileEnrollment", mock.Anything, mock.IsType([]*corev1.Pod{})).Once().Return(nil)

	handlers := setupHandlersWithFakeDataplane(ctx, client, fs)

	// The sandbox was rebuilt under the same pod: same UID, same annotation, new IP.
	rebuiltOldPod := pod.DeepCopy()
	rebuiltOldPod.Status.PodIP = "11.1.1.11"

	assert.NoError(t, handlers.reconcile(controllers.Event{
		Event: controllers.EventUpdate,
		Old:   rebuiltOldPod,
		New:   pod,
	}))

	fs.AssertExpectations(t)
}

// A replaced sandbox does not always come with a new pod IP: OVN-Kubernetes (OpenShift)
// hands the recreated sandbox the same address, and a kubelet that keeps running never
// clears status.podIPs. The recreated containers are the observable: their IDs change.
// The informer must still ask the dataplane to re-check the pod's namespace; the ipset
// entry is untouched since the IPs did not change.
func TestInformerEnrolledPodEnrollmentReconciledWhenSandboxReplacedSameIP(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test",
			Namespace:   "test",
			Annotations: map[string]string{annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled},
		},
		Spec: corev1.PodSpec{NodeName: NodeName},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "app", ContainerID: "cri-o://replacement"},
			},
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns, pod)
	fs := &fakeServer{}
	fs.On("ReconcileEnrollment", mock.Anything, mock.IsType([]*corev1.Pod{})).Once().Return(nil)

	handlers := setupHandlersWithFakeDataplane(ctx, client, fs)

	// Same UID, same annotation, same IP: only the container ID differs.
	rebuiltOldPod := pod.DeepCopy()
	rebuiltOldPod.Status.ContainerStatuses[0].ContainerID = "cri-o://original"

	assert.NoError(t, handlers.reconcile(controllers.Event{
		Event: controllers.EventUpdate,
		Old:   rebuiltOldPod,
		New:   pod,
	}))

	fs.AssertExpectations(t)
}

// A status update that changes neither the pod IPs nor any container ID (pod conditions,
// readiness flips, etc.) must not trigger dataplane work for an enrolled pod.
func TestInformerEnrolledPodUnrelatedStatusUpdateNoDataplaneCalls(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test",
			Namespace:   "test",
			Annotations: map[string]string{annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled},
		},
		Spec: corev1.PodSpec{NodeName: NodeName},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "app", ContainerID: "cri-o://unchanged"},
			},
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns, pod)
	fs := &fakeServer{}

	handlers := setupHandlersWithFakeDataplane(ctx, client, fs)

	conditionOldPod := pod.DeepCopy()
	conditionOldPod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}

	assert.NoError(t, handlers.reconcile(controllers.Event{
		Event: controllers.EventUpdate,
		Old:   conditionOldPod,
		New:   pod,
	}))

	fs.AssertExpectations(t)
}

// A container ID appearing where none was recorded is an ordinary container start: it
// happens for every container of every pod that comes up, and the enrollment check behind
// ReconcileEnrollment walks /proc, so it must not fire for those.
func TestInformerEnrolledPodContainerStartNoDataplaneCalls(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test",
			Namespace:   "test",
			Annotations: map[string]string{annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled},
		},
		Spec: corev1.PodSpec{NodeName: NodeName},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
			InitContainerStatuses: []corev1.ContainerStatus{
				{Name: "init", ContainerID: "cri-o://init-done"},
			},
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "app", ContainerID: "cri-o://app-started"},
			},
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns, pod)
	fs := &fakeServer{}

	handlers := setupHandlersWithFakeDataplane(ctx, client, fs)

	// The init container had run already; the app container's ID just got recorded.
	startingOldPod := pod.DeepCopy()
	startingOldPod.Status.ContainerStatuses[0].ContainerID = ""

	assert.NoError(t, handlers.reconcile(controllers.Event{
		Event: controllers.EventUpdate,
		Old:   startingOldPod,
		New:   pod,
	}))

	fs.AssertExpectations(t)
}

// A recreate is not always one update: the kubelet may first report the container with no
// ID and only later the replacement. The first half - a recorded ID gone - must already
// trigger the check, because the second half looks like an ordinary container start.
func TestInformerEnrolledPodEnrollmentReconciledWhenContainerIDRemoved(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test",
			Namespace:   "test",
			Annotations: map[string]string{annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled},
		},
		Spec: corev1.PodSpec{NodeName: NodeName},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "app", ContainerID: ""},
			},
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns, pod)
	fs := &fakeServer{}
	fs.On("ReconcileEnrollment", mock.Anything, mock.IsType([]*corev1.Pod{})).Once().Return(nil)

	handlers := setupHandlersWithFakeDataplane(ctx, client, fs)

	removedOldPod := pod.DeepCopy()
	removedOldPod.Status.ContainerStatuses[0].ContainerID = "cri-o://original"

	assert.NoError(t, handlers.reconcile(controllers.Event{
		Event: controllers.EventUpdate,
		Old:   removedOldPod,
		New:   pod,
	}))

	fs.AssertExpectations(t)
}

// The second half of a two-update recreate: the kubelet already reported the container
// with no ID (the check run then found no namespace to compare against, see the previous
// test), and now reports the replacement. With a restart on record this is a recreate,
// not a first start, and the check must run again - this time against the new namespace.
func TestInformerEnrolledPodEnrollmentReconciledWhenContainerIDReturnsAfterRestart(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test",
			Namespace:   "test",
			Annotations: map[string]string{annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled},
		},
		Spec: corev1.PodSpec{NodeName: NodeName},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "app", ContainerID: "cri-o://replacement", RestartCount: 1},
			},
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns, pod)
	fs := &fakeServer{}
	fs.On("ReconcileEnrollment", mock.Anything, mock.IsType([]*corev1.Pod{})).Once().Return(nil)

	handlers := setupHandlersWithFakeDataplane(ctx, client, fs)

	waitingOldPod := pod.DeepCopy()
	waitingOldPod.Status.ContainerStatuses[0].ContainerID = ""

	assert.NoError(t, handlers.reconcile(controllers.Event{
		Event: controllers.EventUpdate,
		Old:   waitingOldPod,
		New:   pod,
	}))

	fs.AssertExpectations(t)
}

// The periodic enrollment check covers every enrolled pod on the node that should stay enrolled:
// a pod opted out of the mesh may still carry the annotation right after its removal. A failed
// check is left to the next one rather than retried by the queue.
func TestInformerEnrollmentCheckReconcilesEnrolledPods(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	enrolled := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "enrolled",
			Namespace:   "test",
			Annotations: map[string]string{annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled},
		},
		Spec:   corev1.PodSpec{NodeName: NodeName},
		Status: corev1.PodStatus{PodIP: "11.1.1.12"},
	}
	notEnrolled := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "not-enrolled",
			Namespace: "test",
		},
		Spec:   corev1.PodSpec{NodeName: NodeName},
		Status: corev1.PodStatus{PodIP: "11.1.1.13"},
	}
	optedOut := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "opted-out",
			Namespace:   "test",
			Labels:      map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeNone},
			Annotations: map[string]string{annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled},
		},
		Spec:   corev1.PodSpec{NodeName: NodeName},
		Status: corev1.PodStatus{PodIP: "11.1.1.14"},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns, enrolled, notEnrolled, optedOut)
	fs := &fakeServer{}
	fs.On("ReconcileEnrollment", mock.Anything, mock.MatchedBy(func(pods []*corev1.Pod) bool {
		return len(pods) == 1 && pods[0].Name == enrolled.Name
	})).Once().Return(errors.New("ztunnel not connected"))

	handlers := setupHandlersWithFakeDataplane(ctx, client, fs)

	assert.NoError(t, handlers.reconcile(enrollmentCheck{}))
	fs.AssertExpectations(t)
}

// An update that does not change an enrolled pod's IPs (e.g. a readiness/condition change)
// must not re-assert the ipset, to avoid a redundant syscall on every unrelated update.
func TestInformerEnrolledPodProbeIPSetNotReassertedWhenIPUnchanged(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test",
			Namespace:   "test",
			Annotations: map[string]string{annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled},
		},
		Spec:   corev1.PodSpec{NodeName: NodeName},
		Status: corev1.PodStatus{PodIP: "11.1.1.12"},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns, pod)
	// No SyncHostProbeIPSet expectation: fakeServer.Called would fail the test if it were
	// invoked for an IP-unchanged update.
	fs := &fakeServer{}

	handlers := setupHandlersWithFakeDataplane(ctx, client, fs)

	// Same IP as the cached pod, only an unrelated status field differs.
	oldPod := pod.DeepCopy()
	oldPod.Status.Phase = corev1.PodRunning

	assert.NoError(t, handlers.reconcile(controllers.Event{
		Event: controllers.EventUpdate,
		Old:   oldPod,
		New:   pod,
	}))

	fs.AssertExpectations(t)
}

func TestInformerExistingPodNotAddedWhenNsExcluded(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "excluded-ns",
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "excluded-ns"}}
	client := kube.NewFakeClient(ns, pod)
	fs := &fakeServer{}

	_, mt := populateClientAndWaitForInformerWithExcludes(ctx, t, client, fs, 2, 1, []string{"excluded-ns"})

	// Label the namespace for ambient — the pod should NOT be added because the namespace is excluded
	labelsPatch := []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":"%s"}}}`,
		label.IoIstioDataplaneMode.Name, constants.DataplaneModeAmbient))
	_, err := client.Kube().CoreV1().Namespaces().Patch(ctx, ns.Name,
		types.MergePatchType, labelsPatch, metav1.PatchOptions{})
	assert.NoError(t, err)

	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(3))

	assertPodNotAnnotated(t, client, pod)

	// AddPodToMesh should never be called
	fs.AssertExpectations(t)
}

func TestInformerEnrolledPodRemovedWhenNsExcluded(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Simulate upgrade: pod was previously enrolled (has the redirection annotation)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "excluded-ns",
			Annotations: map[string]string{
				annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled,
			},
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "excluded-ns",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}
	client := kube.NewFakeClient(ns, pod)
	fs := &fakeServer{}

	// The agent should detect the enrolled pod in an excluded namespace and remove it
	fs.On("RemovePodFromMesh", ctx, mock.Anything, false).Once().Return(nil)

	_, mt := populateClientAndWaitForInformerWithExcludes(ctx, t, client, fs, 2, 2, []string{"excluded-ns"})

	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.AtLeast(2))

	assertPodNotAnnotated(t, client, pod)

	fs.AssertExpectations(t)
}

func TestInformerPodInNonExcludedNsStillAdded(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "normal-ns",
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "normal-ns"}}
	client := kube.NewFakeClient(ns, pod)
	fs := &fakeServer{}

	fs.On("AddPodToMesh", ctx, mock.IsType(pod), util.GetPodIPsIfPresent(pod), "").Once().Return(nil)

	// Exclude a different namespace — should not affect "normal-ns"
	_, mt := populateClientAndWaitForInformerWithExcludes(ctx, t, client, fs, 2, 1, []string{"excluded-ns"})

	labelsPatch := []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":"%s"}}}`,
		label.IoIstioDataplaneMode.Name, constants.DataplaneModeAmbient))
	_, err := client.Kube().CoreV1().Namespaces().Patch(ctx, ns.Name,
		types.MergePatchType, labelsPatch, metav1.PatchOptions{})
	assert.NoError(t, err)

	mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(4))

	assertPodAnnotated(t, client, pod)

	fs.AssertExpectations(t)
}

func TestInformerPodDeleteInExcludedNsHandledIfEnrolled(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Pod was previously enrolled and is now being deleted
	fakePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "excluded-ns",
			Annotations: map[string]string{
				annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled,
			},
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "excluded-ns",
			Labels: map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient},
		},
	}

	client := kube.NewFakeClient(ns)

	fs := &fakeServer{}

	// Even though the namespace is excluded, cleanup for an enrolled pod on delete should still happen
	fs.On("RemovePodFromMesh",
		ctx,
		mock.Anything,
		true,
	).Once().Return(nil)

	handlers, mt := populateClientAndWaitForInformerWithExcludes(ctx, t, client, fs, 1, 0, []string{"excluded-ns"})

	fakeEvent := controllers.Event{
		Event: controllers.EventDelete,
		Old:   fakePod,
		New:   nil,
	}
	handlers.reconcile(fakeEvent)

	mt.Assert(EventTotals.Name(), map[string]string{"type": "delete"}, monitortest.Exactly(1))

	fs.AssertExpectations(t)
}

func TestInformerPodDeleteHandledIfNamespaceGone(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Enrolled pod deleted together with its namespace, so the namespace is no longer in the cache
	fakePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "gone-ns",
			Annotations: map[string]string{
				annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled,
			},
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}

	client := kube.NewFakeClient()

	fs := &fakeServer{}

	fs.On("RemovePodFromMesh",
		ctx,
		mock.Anything,
		true,
	).Once().Return(nil)

	handlers, mt := populateClientAndWaitForInformer(ctx, t, client, fs, 0, 0)

	fakeEvent := controllers.Event{
		Event: controllers.EventDelete,
		Old:   fakePod,
		New:   nil,
	}
	handlers.reconcile(fakeEvent)

	mt.Assert(EventTotals.Name(), map[string]string{"type": "delete"}, monitortest.Exactly(1))

	fs.AssertExpectations(t)
}

func TestInformerLabeledPodInExcludedNsNotEnrolled(t *testing.T) {
	setupLogging()
	NodeName = "testnode"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Pod was previously enrolled and is now being deleted
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "excluded-ns",
			Annotations: map[string]string{
				label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient,
			},
		},
		Spec: corev1.PodSpec{
			NodeName: NodeName,
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "excluded-ns"}}
	client := kube.NewFakeClient(ns, pod)

	fs := &fakeServer{}

	populateClientAndWaitForInformerWithExcludes(ctx, t, client, fs, 2, 1, []string{"excluded-ns"})

	assertPodNotAnnotated(t, client, pod)

	// None of our remove or add mocks should have been called
	fs.AssertExpectations(t)
}

func assertPodAnnotated(t *testing.T, client kube.Client, pod *corev1.Pod) {
	retry.UntilOrFail(t, func() bool {
		p, err := client.Kube().CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return p.Annotations[annotation.AmbientRedirection.Name] == constants.AmbientRedirectionEnabled
	}, retry.Timeout(5*time.Second), retry.Delay(50*time.Millisecond), retry.Message("Pod not annotated"))
}

func assertPodAnnotatedPending(t *testing.T, client kube.Client, pod *corev1.Pod) {
	retry.UntilOrFail(t, func() bool {
		p, err := client.Kube().CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return p.Annotations[annotation.AmbientRedirection.Name] == constants.AmbientRedirectionPending
	}, retry.Timeout(5*time.Second), retry.Delay(50*time.Millisecond), retry.Message("Pod not annotated with pending status"))
}

func assertPodNotAnnotated(t *testing.T, client kube.Client, pod *corev1.Pod) {
	retry.UntilOrFail(t, func() bool {
		p, err := client.Kube().CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return p.Annotations[annotation.AmbientRedirection.Name] != constants.AmbientRedirectionEnabled
	}, retry.Timeout(5*time.Second), retry.Delay(50*time.Millisecond), retry.Message("Pod annotated"))
}

// nolint: lll
func populateClientAndWaitForInformer(ctx context.Context, t *testing.T, client kube.Client, fs *fakeServer, expectAddEvents, expectUpdateEvents int) (*InformerHandlers, *monitortest.MetricsTest) {
	return populateClientAndWaitForInformerWithExcludes(ctx, t, client, fs, expectAddEvents, expectUpdateEvents, nil)
}

// nolint: lll
func populateClientAndWaitForInformerWithExcludes(ctx context.Context, t *testing.T, client kube.Client, fs *fakeServer, expectAddEvents, expectUpdateEvents int, excludeNamespaces []string) (*InformerHandlers, *monitortest.MetricsTest) {
	mt := monitortest.New(t)

	server := getFakeDP(fs, client.Kube())

	handlers := setupHandlers(ctx, client, server, "istio-system", defaultAmbientSelector, excludeNamespaces)
	client.RunAndWait(ctx.Done())
	handlers.Start()

	// Unfortunately mt asserts cannot assert on 0 events (which makes a certain amount of sense)
	if expectAddEvents > 0 {
		mt.Assert(EventTotals.Name(), map[string]string{"type": "add"}, monitortest.Exactly(float64(expectAddEvents)))
	}
	if expectUpdateEvents > 0 {
		mt.Assert(EventTotals.Name(), map[string]string{"type": "update"}, monitortest.Exactly(float64(expectUpdateEvents)))
	}

	return handlers, mt
}
