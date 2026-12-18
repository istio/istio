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

package plugin

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"

	"istio.io/api/annotation"
	"istio.io/api/label"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/sets"
)

const (
	testPodName          = "testPod"
	testNSName           = "testNS"
	testSandboxDirectory = "/tmp"
	invalidVersion       = "0.1.0"
	preVersion           = "0.2.0"
)

var mockConfTmpl = `{
    "cniVersion": "%s",
	"name": "istio-plugin-sample-test",
	"type": "sample",
    "capabilities": {
        "testCapability": false
    },
    "ipam": {
        "type": "testIPAM"
    },
    "dns": {
        "nameservers": ["testNameServer"],
        "domain": "testDomain",
        "search": ["testSearch"],
        "options": ["testOption"]
    },
    "prevResult": {
        "cniversion": "%s",
        "interfaces": [
            {
                "name": "%s",
                "sandbox": "%s"
            }
        ],
        "ips": [
            {
                "version": "4",
                "address": "10.0.0.2/24",
                "gateway": "10.0.0.1",
                "interface": 0
            }
        ],
        "routes": []

    },
    "plugin_log_level": "debug",
    "cni_agent_run_dir": "%s",
    "ambient_enabled": %t,
	"enable_ambient_detection_retry": %t,
	"enablement_selectors": [
		{
			"podSelector": {
				"matchLabels": {
					"istio.io/dataplane-mode": "ambient"
				}
			}
        },
		{
			"podSelector": {
				"matchExpressions": [
					{
						"key": "istio.io/dataplane-mode",
						"operator": "NotIn",
						"values": ["none"]
					}
				]
			},
			"namespaceSelector": {
				"matchLabels": {
					"istio.io/dataplane-mode": "ambient"
				}
			}
		}
	],
	"exclude_namespaces": ["testExcludeNS"],
    "kubernetes": {
        "k8s_api_root": "APIRoot",
        "kubeconfig": "testK8sConfig",
		"intercept_type": "%s"
    }
}`

type mockInterceptRuleMgr struct {
	lastRedirect []*Redirect
}

func buildMockConfWithRetryOption(ambientEnabled bool, enableAmbientDetectionRetry bool) string {
	return fmt.Sprintf(
		mockConfTmpl,
		"1.0.0",
		"1.0.0",
		"eth0",
		testSandboxDirectory,
		"", // unused here
		ambientEnabled,
		enableAmbientDetectionRetry,
		"mock",
	)
}

func buildMockConf(ambientEnabled bool) string {
	return buildMockConfWithRetryOption(ambientEnabled, false)
}

func buildFakePodAndNSForClient() (*corev1.Pod, *corev1.Namespace) {
	proxy := corev1.Container{Name: "mockContainer"}
	app := corev1.Container{Name: "foo-init"}
	fakePod := &corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "core/v1",
			Kind:       "Pod",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        testPodName,
			Namespace:   testNSName,
			Annotations: map[string]string{},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{app, proxy},
		},
	}

	fakeNS := &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "core/v1",
			Kind:       "Namespace",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      testNSName,
			Namespace: "",
			Labels:    map[string]string{},
		},
	}

	return fakePod, fakeNS
}

func (mrdir *mockInterceptRuleMgr) Program(podName, netns string, redirect *Redirect) error {
	mrdir.lastRedirect = append(mrdir.lastRedirect, redirect)
	return nil
}

// returns the test server URL and a dispose func for the test server
func setupCNIEventClientWithMockServer(serverErr bool) func() bool {
	cniAddServerCalled := false

	testServer := httptest.NewServer(http.HandlerFunc(func(res http.ResponseWriter, req *http.Request) {
		cniAddServerCalled = true
		if serverErr {
			res.WriteHeader(http.StatusInternalServerError)
			res.Write([]byte("server not happy"))
			return
		}
		res.WriteHeader(http.StatusOK)
		res.Write([]byte("server happy"))
	}))

	// replace the global CNI client with mock
	newCNIClient = func(address, path string) CNIEventClient {
		c := http.DefaultClient

		eventC := CNIEventClient{
			client: c,
			url:    testServer.URL + path,
		}
		return eventC
	}

	return func() bool {
		testServer.Close()
		return cniAddServerCalled
	}
}

func buildCmdArgs(stdinData, podName, podNamespace string) *skel.CmdArgs {
	return &skel.CmdArgs{
		ContainerID: "testContainerID",
		Netns:       testSandboxDirectory,
		IfName:      "eth0",
		Args:        fmt.Sprintf("K8S_POD_NAMESPACE=%s;K8S_POD_NAME=%s", podNamespace, podName),
		Path:        "/tmp",
		StdinData:   []byte(stdinData),
	}
}

func testCmdAddExpectFail(t *testing.T, stdinData string, objects ...runtime.Object) *mockInterceptRuleMgr {
	args := buildCmdArgs(stdinData, testPodName, testNSName)

	conf, err := parseConfig(args.StdinData)
	if err != nil {
		t.Fatalf("config parse failed with error: %v", err)
	}

	// Create a kube client
	client := kube.NewFakeClient(objects...)

	mockRedir := &mockInterceptRuleMgr{}
	err = doAddRun(args, conf, client.Kube(), mockRedir)
	if err == nil {
		t.Fatal("expected to fail, but did not!")
	}

	return mockRedir
}

func testDoAddRun(t *testing.T, stdinData, nsName string, objects ...runtime.Object) *mockInterceptRuleMgr {
	args := buildCmdArgs(stdinData, testPodName, nsName)

	conf, err := parseConfig(args.StdinData)
	if err != nil {
		t.Fatalf("config parse failed with error: %v", err)
	}

	// Create a kube client
	client := kube.NewFakeClient(objects...)

	mockRedir := &mockInterceptRuleMgr{}
	err = doAddRun(args, conf, client.Kube(), mockRedir)
	if err != nil {
		t.Fatalf("failed with error: %v", err)
	}

	return mockRedir
}

func TestIsAmbientPod(t *testing.T) {
	cniConf := buildMockConfWithRetryOption(true, true)
	pod, ns := buildFakePodAndNSForClient()
	ns.ObjectMeta.Labels = map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient}

	args := buildCmdArgs(cniConf, testPodName, ns.Name)

	conf, err := parseConfig(args.StdinData)
	if err != nil {
		t.Fatalf("config parse failed with error: %v", err)
	}

	podGVR, _ := gvk.ToGVR(gvk.Pod)
	nsGVR, _ := gvk.ToGVR(gvk.Namespace)
	// Fail first 3 attempts to get pod/namespace, then succeed
	client := kube.NewFakeClientWithNFailures(3, sets.New(podGVR, nsGVR), pod, ns)

	isAmbient, err := isAmbientPod(client.Kube(), pod.Name, pod.Namespace, conf.EnablementSelectors, conf.EnableAmbientDetectionRetry)
	assert.NoError(t, err)
	assert.Equal(t, true, isAmbient, "expected pod to be ambient")

	// Fail all attempts to get pod/namespace
	podRetrievalMaxRetries = 5
	client = kube.NewFakeClientWithNFailures(podRetrievalMaxRetries+1, sets.New(podGVR, nsGVR), pod, ns)

	_, err = isAmbientPod(client.Kube(), pod.Name, pod.Namespace, conf.EnablementSelectors, conf.EnableAmbientDetectionRetry)
	assert.Error(t, err)
}

func TestCmdAddAmbientEnabledOnNS(t *testing.T) {
	serverClose := setupCNIEventClientWithMockServer(false)

	cniConf := buildMockConf(true)

	pod, ns := buildFakePodAndNSForClient()
	ns.ObjectMeta.Labels = map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient}

	testDoAddRun(t, cniConf, testNSName, pod, ns)

	wasCalled := serverClose()
	// Pod in namespace with enabled ambient label, should be added to mesh
	assert.Equal(t, wasCalled, true)
}

func TestCmdAddAmbientEnabledOnNSServerFails(t *testing.T) {
	serverClose := setupCNIEventClientWithMockServer(true)

	cniConf := buildMockConf(true)

	pod, ns := buildFakePodAndNSForClient()
	ns.ObjectMeta.Labels = map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient}

	testCmdAddExpectFail(t, cniConf, pod, ns)

	wasCalled := serverClose()
	// server called, but errored
	assert.Equal(t, wasCalled, true)
}

func TestCmdAddPodWithProxySidecarAmbientEnabledNS(t *testing.T) {
	serverClose := setupCNIEventClientWithMockServer(false)

	cniConf := buildMockConf(true)

	pod, ns := buildFakePodAndNSForClient()

	proxy := corev1.Container{Name: "istio-proxy"}
	app := corev1.Container{Name: "app"}

	pod.Spec.Containers = []corev1.Container{app, proxy}
	pod.ObjectMeta.Annotations = map[string]string{annotation.SidecarStatus.Name: "true"}
	ns.ObjectMeta.Labels = map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient}

	testDoAddRun(t, cniConf, testNSName, pod, ns)

	wasCalled := serverClose()
	// Pod has sidecar annotation from injector, should not be added to mesh
	assert.Equal(t, wasCalled, false)
}

func TestCmdAddPodWithGenericSidecar(t *testing.T) {
	serverClose := setupCNIEventClientWithMockServer(false)

	cniConf := buildMockConf(true)

	pod, ns := buildFakePodAndNSForClient()

	proxy := corev1.Container{Name: "istio-proxy"}
	app := corev1.Container{Name: "app"}

	pod.Spec.Containers = []corev1.Container{app, proxy}
	ns.ObjectMeta.Labels = map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient}

	testDoAddRun(t, cniConf, testNSName, pod, ns)

	wasCalled := serverClose()
	// Pod should be added to ambient mesh
	assert.Equal(t, wasCalled, true)
}

func TestCmdAddPodDisabledLabel(t *testing.T) {
	serverClose := setupCNIEventClientWithMockServer(false)

	cniConf := buildMockConf(true)

	pod, ns := buildFakePodAndNSForClient()

	app := corev1.Container{Name: "app"}
	ns.ObjectMeta.Labels = map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient}
	pod.ObjectMeta.Labels = map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeNone}
	pod.Spec.Containers = []corev1.Container{app}

	testDoAddRun(t, cniConf, testNSName, pod, ns)

	wasCalled := serverClose()
	// Pod has an explicit opt-out label, should not be added to ambient mesh
	assert.Equal(t, wasCalled, false)
}

func TestCmdAddPodEnabledNamespaceDisabled(t *testing.T) {
	serverClose := setupCNIEventClientWithMockServer(false)

	cniConf := buildMockConf(true)

	pod, ns := buildFakePodAndNSForClient()

	app := corev1.Container{Name: "app"}
	pod.ObjectMeta.Labels = map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient}
	pod.Spec.Containers = []corev1.Container{app}

	testDoAddRun(t, cniConf, testNSName, pod, ns)

	wasCalled := serverClose()
	assert.Equal(t, wasCalled, true)
}

func TestCmdAddPodInExcludedNamespace(t *testing.T) {
	serverClose := setupCNIEventClientWithMockServer(false)

	cniConf := buildMockConf(true)

	excludedNS := "testExcludeNS"
	pod, ns := buildFakePodAndNSForClient()

	app := corev1.Container{Name: "app"}
	ns.ObjectMeta.Name = excludedNS
	ns.ObjectMeta.Labels = map[string]string{label.IoIstioDataplaneMode.Name: constants.AmbientRedirectionEnabled}

	pod.ObjectMeta.Namespace = excludedNS
	pod.Spec.Containers = []corev1.Container{app}

	testDoAddRun(t, cniConf, excludedNS, pod, ns)

	wasCalled := serverClose()
	// If the pod is being added to a namespace that is explicitly excluded by plugin config denylist
	// it should never be added, even if the namespace has the annotation
	assert.Equal(t, wasCalled, false)
}

func TestCmdAdd(t *testing.T) {
	pod, ns := buildFakePodAndNSForClient()
	testDoAddRun(t, buildMockConf(true), testNSName, pod, ns)
}

func TestOtherSandboxOwnsCondition(t *testing.T) {
	for _, tt := range []struct {
		name        string
		message     string
		containerID string
		netns       string
		want        bool
	}{
		{name: "owner differs and no netns", message: "10.0.0.2;sandbox=owner1", containerID: "owner2", want: true},
		{name: "owner differs and netns present", message: "10.0.0.2;sandbox=owner1", containerID: "owner2", netns: "/proc/1/ns/net"},
		{name: "owner matches", message: "10.0.0.2;sandbox=owner1", containerID: "owner1"},
		{name: "empty suffix", message: "10.0.0.2;sandbox=", containerID: "owner2"},
		{name: "invalid suffix", message: "10.0.0.2;sandbox=not-valid!", containerID: "owner2"},
		{name: "no suffix", message: "10.0.0.2", containerID: "owner2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, otherSandboxOwnsCondition(tt.message, tt.containerID, tt.netns), tt.want)
		})
	}
}

func TestCmdDeleteSkipsWithoutClient(t *testing.T) {
	for _, tt := range []struct {
		name      string
		podName   string
		namespace string
		uid       string
		disabled  bool
	}{
		{name: "empty UID", podName: testPodName, namespace: testNSName},
		{name: "ambient disabled", podName: testPodName, namespace: testNSName, uid: "old", disabled: true},
		{name: "excluded namespace", podName: testPodName, namespace: "testExcludeNS", uid: "old"},
		// The mock config's pod_namespace is empty, so a pod in the empty namespace with this prefix is the CNI pod.
		{name: "CNI pod", podName: "istio-cni-node-abcde", namespace: "", uid: "old"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			test.SetForTest(t, &newK8sClient, func(Config) (kubernetes.Interface, error) {
				t.Fatal("Kubernetes client should not be constructed")
				return nil, nil
			})
			args := buildCmdArgs(buildMockConf(!tt.disabled), tt.podName, tt.namespace)
			if tt.uid != "" {
				args.Args += ";K8S_POD_UID=" + tt.uid
			}
			assert.NoError(t, CmdDelete(args))
		})
	}
}

func TestCmdDelete(t *testing.T) {
	for _, tt := range []struct {
		name        string
		phase       corev1.PodPhase
		message     string
		uid         string
		missing     bool
		noNetns     bool
		containerID string
		wantPatch   bool
	}{
		{name: "Pending", phase: corev1.PodPending, message: "10.0.0.2", uid: "old", wantPatch: true},
		// DEL after a node reboot carries no netns and must still withdraw.
		{name: "Pending without netns", phase: corev1.PodPending, message: "10.0.0.2", uid: "old", noNetns: true, wantPatch: true},
		{name: "other sandbox GC DEL", phase: corev1.PodPending, message: "10.0.0.2;sandbox=owner1", uid: "old", noNetns: true, containerID: "owner2"},
		{name: "Running pod", phase: corev1.PodRunning, message: "10.0.0.2", uid: "old"},
		{name: "UID mismatch", phase: corev1.PodPending, message: "10.0.0.2", uid: "replacement"},
		{name: "missing pod", uid: "old", missing: true},
		{name: "no condition", phase: corev1.PodPending, uid: "old"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			name, ns := testPodName, testNSName
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: "old", ResourceVersion: "42"},
				Status:     corev1.PodStatus{Phase: tt.phase, Conditions: []corev1.PodCondition{{Type: corev1.PodReady}}},
			}
			if tt.message != "" {
				pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
					Type: constants.AmbientPodIPsCondition, Message: tt.message,
				})
			}
			var client *fake.Clientset
			if tt.missing {
				client = kube.NewFakeClient().Kube().(*fake.Clientset)
			} else {
				client = kube.NewFakeClient(pod).Kube().(*fake.Clientset)
			}
			patches := 0
			client.PrependReactor("patch", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
				patches++
				patch := a.(clienttesting.PatchAction)
				assert.Equal(t, patch.GetSubresource(), "status")
				assert.Equal(t, patch.GetPatchType(), k8stypes.StrategicMergePatchType)
				var body struct {
					Metadata metav1.ObjectMeta `json:"metadata"`
				}
				assert.NoError(t, json.Unmarshal(patch.GetPatch(), &body))
				assert.Equal(t, body.Metadata.UID, k8stypes.UID(tt.uid))
				assert.Equal(t, body.Metadata.ResourceVersion, "42")
				return false, nil, nil
			})
			clients := 0
			test.SetForTest(t, &newK8sClient, func(Config) (kubernetes.Interface, error) {
				clients++
				return client, nil
			})
			conf := buildMockConf(true)
			args := buildCmdArgs(conf, name, ns)
			args.ContainerID = tt.containerID
			if tt.noNetns {
				args.Netns = ""
			}
			if tt.uid != "" {
				args.Args += ";K8S_POD_UID=" + tt.uid
			}
			assert.NoError(t, CmdDelete(args))
			assert.Equal(t, clients, 1)
			wantPatches := 0
			if tt.wantPatch {
				wantPatches = 1
			}
			assert.Equal(t, patches, wantPatches)
			if !tt.missing {
				got, err := client.CoreV1().Pods(ns).Get(t.Context(), name, metav1.GetOptions{})
				assert.NoError(t, err)
				want := pod.Status.Conditions
				if tt.wantPatch {
					want = want[:1]
				}
				assert.Equal(t, got.Status.Conditions, want)
			}
		})
	}
}

func TestCmdDeleteGetError(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPodName, Namespace: testNSName, UID: "old", ResourceVersion: "42"},
		Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
			Type: constants.AmbientPodIPsCondition, Message: "10.0.0.2",
		}}},
	}
	client := kube.NewFakeClient(pod).Kube().(*fake.Clientset)
	client.PrependReactor("get", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(fmt.Errorf("temporary API failure"))
	})
	test.SetForTest(t, &newK8sClient, func(Config) (kubernetes.Interface, error) {
		return client, nil
	})
	args := buildCmdArgs(buildMockConf(true), testPodName, testNSName)
	args.Args += ";K8S_POD_UID=old"
	assert.NoError(t, CmdDelete(args))
	for _, action := range client.Actions() {
		assert.Equal(t, action.GetVerb() == "patch", false)
	}
}

func TestCmdDeleteRetriesConflict(t *testing.T) {
	for _, tt := range []struct {
		name                string
		conditionAfterRetry string
		wantPatches         int
	}{
		{name: "withdraw after conflict", conditionAfterRetry: "10.0.0.2", wantPatches: 2},
		{name: "keep newer sandbox after conflict", conditionAfterRetry: "10.0.0.3;sandbox=owner2", wantPatches: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: testPodName, Namespace: testNSName, UID: "old", ResourceVersion: "42"},
				Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
					Type: constants.AmbientPodIPsCondition, Message: "10.0.0.2",
				}}},
			}
			client := kube.NewFakeClient(pod).Kube().(*fake.Clientset)
			gets, patches := 0, 0
			client.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
				gets++
				if gets == 2 {
					updated := pod.DeepCopy()
					updated.ResourceVersion = "44"
					updated.Status.Conditions[0].Message = tt.conditionAfterRetry
					return true, updated, nil
				}
				return false, nil, nil
			})
			patchVersions := []string{}
			client.PrependReactor("patch", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
				patches++
				var body struct {
					Metadata metav1.ObjectMeta `json:"metadata"`
				}
				assert.NoError(t, json.Unmarshal(a.(clienttesting.PatchAction).GetPatch(), &body))
				patchVersions = append(patchVersions, body.Metadata.ResourceVersion)
				if patches == 1 {
					return true, nil, apierrors.NewConflict(corev1.Resource("pods"), testPodName, fmt.Errorf("stale resource version"))
				}
				return false, nil, nil
			})
			test.SetForTest(t, &newK8sClient, func(Config) (kubernetes.Interface, error) { return client, nil })
			args := buildCmdArgs(buildMockConf(true), testPodName, testNSName)
			args.Args += ";K8S_POD_UID=old"
			args.Netns = ""
			args.ContainerID = "owner1"
			assert.NoError(t, CmdDelete(args))
			assert.Equal(t, gets, 2)
			assert.Equal(t, patches, tt.wantPatches)
			wantVersions := []string{"42"}
			if tt.wantPatches == 2 {
				wantVersions = append(wantVersions, "44")
			}
			assert.Equal(t, patchVersions, wantVersions)
		})
	}
}

func TestCmdDeleteDeadline(t *testing.T) {
	test.SetForTest(t, &cmdDeleteTimeout, 200*time.Millisecond)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPodName, Namespace: testNSName, UID: "old", ResourceVersion: "42"},
		Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
			Type: constants.AmbientPodIPsCondition, Message: "10.0.0.2",
		}}},
	}
	for _, stall := range []string{http.MethodGet, http.MethodPatch} {
		t.Run(stall, func(t *testing.T) {
			requests := make(chan string, 2)
			release := make(chan struct{})
			defer close(release)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests <- r.Method
				_, _ = io.Copy(io.Discard, r.Body)
				if r.Method == stall {
					select {
					case <-r.Context().Done():
					case <-release:
					case <-time.After(30 * time.Second):
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(pod)
			}))
			t.Cleanup(server.Close)
			client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
			assert.NoError(t, err)
			test.SetForTest(t, &newK8sClient, func(Config) (kubernetes.Interface, error) { return client, nil })
			args := buildCmdArgs(buildMockConf(true), testPodName, testNSName)
			args.Args += ";K8S_POD_UID=old"
			started := time.Now()
			assert.NoError(t, CmdDelete(args))
			if elapsed := time.Since(started); elapsed < cmdDeleteTimeout || elapsed > 3*time.Second {
				t.Errorf("DEL took %s; want between %s and 3s", elapsed, cmdDeleteTimeout)
			}
			methods := []string{http.MethodGet}
			if stall == http.MethodPatch {
				methods = append(methods, http.MethodPatch)
			}
			for _, method := range methods {
				assert.Equal(t, assert.ChannelHasItem(t, requests), method)
			}
		})
	}
}

// TestCmdAddCNIPodSkipsK8sClient verifies that the istio-cni node agent pod itself is
// detected and skipped before a kube client is created, in both ambient and sidecar mode.
// Otherwise the CNI pod deadlocks waiting on a kubeconfig it has not written yet (for
// example after a node reboot). The mock kubeconfig does not exist, so reaching
// newK8sClient would surface an error; an early return proves the deadlock is avoided.
func TestCmdAddCNIPodSkipsK8sClient(t *testing.T) {
	for _, ambientEnabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("ambient=%t", ambientEnabled), func(t *testing.T) {
			// conf.PodNamespace is empty in the mock conf, so a pod in the empty namespace
			// whose name has the istio-cni-node- prefix is treated as the CNI pod itself.
			args := buildCmdArgs(buildMockConf(ambientEnabled), "istio-cni-node-abcde", "")
			if err := CmdAdd(args); err != nil {
				t.Fatalf("expected the CNI pod to be skipped without creating a kube client, got error: %v", err)
			}
		})
	}
}

// TestIsCNIPod covers the identity check on its own. It is called both on the normal
// path for every ADD and from the degraded failsafe, so it must stay a pure predicate
// and leave the logging level to the caller.
func TestIsCNIPod(t *testing.T) {
	conf := &Config{PodNamespace: "istio-system"}
	cases := []struct {
		name     string
		podName  string
		podNS    string
		expected bool
	}{
		{"agent pod in the conf namespace", "istio-cni-node-abcde", "istio-system", true},
		{"agent pod in another namespace", "istio-cni-node-abcde", "default", false},
		{"workload pod in the conf namespace", "productpage-v1-abcde", "istio-system", false},
		{"workload pod in another namespace", "productpage-v1-abcde", "default", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			k8sArgs := K8sArgs{}
			k8sArgs.K8S_POD_NAME = types.UnmarshallableString(c.podName)
			k8sArgs.K8S_POD_NAMESPACE = types.UnmarshallableString(c.podNS)
			if got := isCNIPod(conf, &k8sArgs); got != c.expected {
				t.Fatalf("isCNIPod = %t, want %t", got, c.expected)
			}
		})
	}
}

func TestCmdAddTwoContainersWithLabel(t *testing.T) {
	pod, ns := buildFakePodAndNSForClient()
	pod.Spec.Containers[0].Name = "mockContainer"
	pod.Spec.Containers[1].Name = "istio-proxy"
	pod.ObjectMeta.Labels = map[string]string{label.SidecarInject.Name: "false"}

	testDoAddRun(t, buildMockConf(true), testNSName, pod, ns)
}

func TestCmdAddTwoContainers(t *testing.T) {
	pod, ns := buildFakePodAndNSForClient()

	pod.Spec.Containers[0].Name = "mockContainer"
	pod.Spec.Containers[1].Name = "istio-proxy"
	pod.ObjectMeta.Annotations[sidecarStatusKey] = "true"

	mockIntercept := testDoAddRun(t, buildMockConf(false), testNSName, pod, ns)

	if len(mockIntercept.lastRedirect) == 0 {
		t.Fatal("expected nsenterFunc to be called")
	}
	r := mockIntercept.lastRedirect[len(mockIntercept.lastRedirect)-1]
	if r.includeInboundPorts != "*" {
		t.Fatalf("expect includeInboundPorts has value '*' set by istio, actual %v", r.includeInboundPorts)
	}
}

func TestCmdAddTwoContainersWithStarInboundPort(t *testing.T) {
	pod, ns := buildFakePodAndNSForClient()

	pod.Spec.Containers[0].Name = "mockContainer"
	pod.Spec.Containers[1].Name = "istio-proxy"
	pod.ObjectMeta.Annotations[sidecarStatusKey] = "true"
	pod.ObjectMeta.Annotations[includeInboundPortsKey] = "*"

	mockIntercept := testDoAddRun(t, buildMockConf(true), testNSName, pod, ns)

	if len(mockIntercept.lastRedirect) != 1 {
		t.Fatal("expected nsenterFunc to be called")
	}
	r := mockIntercept.lastRedirect[len(mockIntercept.lastRedirect)-1]
	if r.includeInboundPorts != "*" {
		t.Fatalf("expect includeInboundPorts is '*', actual %v", r.includeInboundPorts)
	}
}

func TestCmdAddTwoContainersWithEmptyInboundPort(t *testing.T) {
	pod, ns := buildFakePodAndNSForClient()

	pod.Spec.Containers[0].Name = "mockContainer"
	pod.Spec.Containers[1].Name = "istio-proxy"
	pod.ObjectMeta.Annotations[sidecarStatusKey] = "true"
	pod.ObjectMeta.Annotations[includeInboundPortsKey] = ""

	mockIntercept := testDoAddRun(t, buildMockConf(true), testNSName, pod, ns)

	if len(mockIntercept.lastRedirect) != 1 {
		t.Fatal("expected nsenterFunc to be called")
	}
	r := mockIntercept.lastRedirect[len(mockIntercept.lastRedirect)-1]
	if r.includeInboundPorts != "" {
		t.Fatalf("expect includeInboundPorts is \"\", actual %v", r.includeInboundPorts)
	}
}

func TestCmdAddTwoContainersWithEmptyExcludeInboundPort(t *testing.T) {
	pod, ns := buildFakePodAndNSForClient()
	pod.Spec.Containers[0].Name = "mockContainer"
	pod.Spec.Containers[1].Name = "istio-proxy"
	pod.ObjectMeta.Annotations[sidecarStatusKey] = "true"
	pod.ObjectMeta.Annotations[excludeInboundPortsKey] = ""

	mockIntercept := testDoAddRun(t, buildMockConf(true), testNSName, pod, ns)

	if len(mockIntercept.lastRedirect) != 1 {
		t.Fatal("expected nsenterFunc to be called")
	}
	r := mockIntercept.lastRedirect[len(mockIntercept.lastRedirect)-1]
	if r.excludeInboundPorts != "15020,15021,15090" {
		t.Fatalf("expect excludeInboundPorts is \"15090\", actual %v", r.excludeInboundPorts)
	}
}

func TestCmdAddTwoContainersWithExplictExcludeInboundPort(t *testing.T) {
	pod, ns := buildFakePodAndNSForClient()
	pod.Spec.Containers[0].Name = "mockContainer"
	pod.Spec.Containers[1].Name = "istio-proxy"
	pod.ObjectMeta.Annotations[sidecarStatusKey] = "true"
	pod.ObjectMeta.Annotations[excludeInboundPortsKey] = "3306"

	mockIntercept := testDoAddRun(t, buildMockConf(true), testNSName, pod, ns)

	if len(mockIntercept.lastRedirect) == 0 {
		t.Fatal("expected nsenterFunc to be called")
	}
	r := mockIntercept.lastRedirect[len(mockIntercept.lastRedirect)-1]
	if r.excludeInboundPorts != "3306,15020,15021,15090" {
		t.Fatalf("expect excludeInboundPorts is \"3306,15090\", actual %v", r.excludeInboundPorts)
	}
}

func TestCmdAddTwoContainersWithoutSideCar(t *testing.T) {
	pod, ns := buildFakePodAndNSForClient()
	pod.Spec.Containers[0].Name = "mockContainer"
	pod.Spec.Containers[1].Name = "istio-proxy"

	mockIntercept := testDoAddRun(t, buildMockConf(true), testNSName, pod, ns)

	if len(mockIntercept.lastRedirect) != 0 {
		t.Fatal("Didn't Expect nsenterFunc to be called because this pod does not contain a sidecar")
	}
}

func TestCmdAddExcludePod(t *testing.T) {
	pod, ns := buildFakePodAndNSForClient()

	mockIntercept := testDoAddRun(t, buildMockConf(true), "testExcludeNS", pod, ns)
	if len(mockIntercept.lastRedirect) != 0 {
		t.Fatal("failed to exclude pod")
	}
}

func TestCmdAddExcludePodWithIstioInitContainer(t *testing.T) {
	pod, ns := buildFakePodAndNSForClient()
	pod.ObjectMeta.Annotations[sidecarStatusKey] = "true"
	pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "istio-init"})

	mockIntercept := testDoAddRun(t, buildMockConf(true), testNSName, pod, ns)

	if len(mockIntercept.lastRedirect) != 0 {
		t.Fatal("failed to exclude pod")
	}
}

func TestCmdAddExcludePodWithEnvoyDisableEnv(t *testing.T) {
	pod, ns := buildFakePodAndNSForClient()
	pod.ObjectMeta.Annotations[sidecarStatusKey] = "true"
	pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{
		Name: "istio-init",
		Env:  []corev1.EnvVar{{Name: "DISABLE_ENVOY", Value: "true"}},
	})

	mockIntercept := testDoAddRun(t, buildMockConf(true), testNSName, pod, ns)

	if len(mockIntercept.lastRedirect) != 0 {
		t.Fatal("failed to exclude pod")
	}
}

func TestCmdAddNoPrevResult(t *testing.T) {
	confNoPrevResult := `{
    "cniVersion": "1.0.0",
	"name": "istio-plugin-sample-test",
	"type": "sample",
    "runtimeconfig": {
         "sampleconfig": []
    },
    "loglevel": "debug",
	"ambient_enabled": %t,
	"enablement_selectors": [
		{
			"podSelector": {
				"matchLabels": {
					"istio.io/dataplane-mode": "ambient"
				}
			}
        },
		{
			"podSelector": {
				"matchExpressions": [
					{
						"key": "istio.io/dataplane-mode",
						"operator": "NotIn",
						"values": ["none"]
					}
				]
			},
			"namespaceSelector": {
				"matchLabels": {
					"istio.io/dataplane-mode": "ambient"
				}
			}
		}
	],
    "kubernetes": {
        "k8sapiroot": "APIRoot",
        "kubeconfig": "testK8sConfig",
        "nodename": "testNodeName",
        "excludenamespaces": "testNS",
        "cnibindir": "/testDirectory"
    }
    }`

	pod, ns := buildFakePodAndNSForClient()
	testDoAddRun(t, fmt.Sprintf(confNoPrevResult, false), testNSName, pod, ns)
	testDoAddRun(t, fmt.Sprintf(confNoPrevResult, true), testNSName, pod, ns)
}

func TestCmdAddEnableDualStack(t *testing.T) {
	pod, ns := buildFakePodAndNSForClient()
	pod.ObjectMeta.Annotations[sidecarStatusKey] = "true"
	pod.Spec.Containers = []corev1.Container{
		{
			Name: "istio-proxy",
			Env:  []corev1.EnvVar{{Name: "ISTIO_DUAL_STACK", Value: "true"}},
		}, {Name: "mockContainer"},
	}

	mockIntercept := testDoAddRun(t, buildMockConf(true), testNSName, pod, ns)

	if len(mockIntercept.lastRedirect) == 0 {
		t.Fatal("expected nsenterFunc to be called")
	}
	r := mockIntercept.lastRedirect[len(mockIntercept.lastRedirect)-1]
	if !r.dualStack {
		t.Fatalf("expect dualStack is true, actual %v", r.dualStack)
	}
}

func Test_dedupPorts(t *testing.T) {
	type args struct {
		ports []string
	}
	tests := []struct {
		name string
		args args
		want []string
	}{
		{
			name: "No duplicates",
			args: args{ports: []string{"1234", "2345"}},
			want: []string{"1234", "2345"},
		},
		{
			name: "Sequential Duplicates",
			args: args{ports: []string{"1234", "1234", "2345", "2345"}},
			want: []string{"1234", "2345"},
		},
		{
			name: "Mixed Duplicates",
			args: args{ports: []string{"1234", "2345", "1234", "2345"}},
			want: []string{"1234", "2345"},
		},
		{
			name: "Empty",
			args: args{ports: []string{}},
			want: []string{},
		},
		{
			name: "Non-parseable",
			args: args{ports: []string{"abcd", "2345", "abcd"}},
			want: []string{"abcd", "2345"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := dedupPorts(tt.args.ports); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("dedupPorts() = %v, want %v", got, tt.want)
			}
		})
	}
}
