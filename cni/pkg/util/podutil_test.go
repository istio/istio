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

package util

import (
	"encoding/json"
	"net/netip"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"istio.io/api/annotation"
	"istio.io/api/label"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test/util/assert"
)

var defaultAmbientSelector = compileDefaultSelectors()

func TestAnnotateEnrolledPod(t *testing.T) {
	for _, tt := range []struct {
		name        string
		ips         []netip.Addr
		conditions  []corev1.PodCondition
		wantMessage string
		sandboxID   string
	}{
		{
			name:        "dual stack selects first IP per family",
			ips:         []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("10.0.0.2"), netip.MustParseAddr("fd00::1")},
			conditions:  []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}},
			wantMessage: "10.0.0.1,fd00::1;sandbox=abc123",
			sandboxID:   "abc123",
		},
		{
			name:        "single stack",
			ips:         []netip.Addr{netip.MustParseAddr("10.0.0.1")},
			conditions:  []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}},
			wantMessage: "10.0.0.1",
		},
		{
			name:        "re-enrollment replaces condition",
			ips:         []netip.Addr{netip.MustParseAddr("10.0.0.1")},
			conditions:  []corev1.PodCondition{{Type: constants.AmbientPodIPsCondition, Status: corev1.ConditionTrue, Message: "10.0.0.9;sandbox=old1"}},
			wantMessage: "10.0.0.1;sandbox=new1",
			sandboxID:   "new1",
		},
		{
			name:       "no IPs preserves ambient condition",
			conditions: []corev1.PodCondition{{Type: constants.AmbientPodIPsCondition, Status: corev1.ConditionTrue, Message: "10.0.0.9"}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "n", UID: "uid"}, Status: corev1.PodStatus{Conditions: tt.conditions}}
			client := kube.NewFakeClient(pod).Kube().(*fake.Clientset)
			var patchBody string
			client.PrependReactor("patch", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
				patchBody = string(action.(clienttesting.PatchAction).GetPatch())
				return false, nil, nil
			})
			if err := AnnotateEnrolledPod(t.Context(), client, &pod.ObjectMeta, tt.ips, tt.sandboxID); err != nil {
				t.Fatal(err)
			}
			if len(tt.ips) > 0 {
				var body struct {
					Metadata metav1.ObjectMeta `json:"metadata"`
				}
				assert.NoError(t, json.Unmarshal([]byte(patchBody), &body))
				assert.Equal(t, body.Metadata.UID, types.UID("uid"))
			}
			got, err := client.CoreV1().Pods("n").Get(t.Context(), "p", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got.Annotations[annotation.AmbientRedirection.Name] != constants.AmbientRedirectionEnabled {
				t.Fatalf("unexpected annotations: %+v", got.Annotations)
			}
			if tt.wantMessage != "" {
				want := []corev1.PodCondition{{
					Type:    constants.AmbientPodIPsCondition,
					Status:  corev1.ConditionTrue,
					Reason:  constants.AmbientPodIPsConditionReason,
					Message: tt.wantMessage,
				}}
				// Enrollment replaces any earlier PodIPs condition and keeps the others.
				want = append(want, slices.Filter(tt.conditions, func(c corev1.PodCondition) bool { return c.Type != constants.AmbientPodIPsCondition })...)
				assert.Equal(t, got.Status.Conditions[0].LastTransitionTime.IsZero(), false)
				got.Status.Conditions[0].LastTransitionTime = metav1.Time{}
				assert.Equal(t, got.Status.Conditions, want)
			} else {
				assert.Equal(t, got.Status.Conditions, tt.conditions)
			}
		})
	}
}

func TestAnnotateUnenrollPodRemovesCondition(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "p", Namespace: "n",
			Annotations: map[string]string{annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled},
		},
		Status: corev1.PodStatus{
			PodIP: "10.0.0.1",
			Conditions: []corev1.PodCondition{
				{Type: constants.AmbientPodIPsCondition},
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}
	client := kube.NewFakeClient(pod).Kube().(*fake.Clientset)
	if err := AnnotateUnenrollPod(client, &pod.ObjectMeta); err != nil {
		t.Fatal(err)
	}
	got, err := client.CoreV1().Pods("n").Get(t.Context(), "p", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, annotationExists := got.Annotations[annotation.AmbientRedirection.Name]
	assert.Equal(t, annotationExists, false)
	assert.Equal(t, got.Status.PodIP, "10.0.0.1")
	assert.Equal(t, len(got.Status.Conditions), 1)
	assert.Equal(t, got.Status.Conditions[0].Type, corev1.PodReady)
}

func compileDefaultSelectors() *CompiledEnablementSelectors {
	compiled, err := NewCompiledEnablementSelectors([]EnablementSelector{
		{
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient,
				},
			},
		},
		{
			NamespaceSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient,
				},
			},
			PodSelector: metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      label.IoIstioDataplaneMode.Name,
						Operator: metav1.LabelSelectorOpNotIn,
						Values:   []string{constants.DataplaneModeNone},
					},
				},
			},
		},
	})
	if err != nil {
		panic(err)
	}
	return compiled
}

func TestGetPodIPIfPodIPPresent(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: corev1.PodSpec{
			NodeName: "derp",
		},
		Status: corev1.PodStatus{
			PodIP: "11.1.1.12",
		},
	}

	podIPs := GetPodIPsIfPresent(pod)
	assert.Equal(t, len(podIPs), 1)
}

func TestGetPodIPsIfPodIPPresent(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: corev1.PodSpec{
			NodeName: "derp",
		},
		Status: corev1.PodStatus{
			PodIP:  "2.2.2.2",
			PodIPs: []corev1.PodIP{{IP: "2.2.2.2"}, {IP: "3.3.3.3"}},
		},
	}

	podIPs := GetPodIPsIfPresent(pod)
	assert.Equal(t, len(podIPs), 2)
}

func TestGetPodIPsIfNoPodIPPresent(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: corev1.PodSpec{
			NodeName: "derp",
		},
		Status: corev1.PodStatus{},
	}

	podIPs := GetPodIPsIfPresent(pod)
	assert.Equal(t, len(podIPs), 0)
}

func TestGetPodIPsIfPresentSkipsInvalidIPs(t *testing.T) {
	tests := []struct {
		name   string
		status corev1.PodStatus
		want   []netip.Addr
	}{
		{
			name: "invalid PodIPs entry",
			status: corev1.PodStatus{
				PodIPs: []corev1.PodIP{{IP: "not-an-ip"}, {IP: "2.2.2.2"}},
			},
			want: []netip.Addr{netip.MustParseAddr("2.2.2.2")},
		},
		{
			name: "invalid legacy PodIP",
			status: corev1.PodStatus{
				PodIP: "not-an-ip",
			},
			want: nil,
		},
		{
			name: "mixed IPv4 and IPv6 entries",
			status: corev1.PodStatus{
				PodIPs: []corev1.PodIP{{IP: "2.2.2.2"}, {IP: "2001:db8::invalid"}, {IP: "2001:db8::1"}},
			},
			want: []netip.Addr{netip.MustParseAddr("2.2.2.2"), netip.MustParseAddr("2001:db8::1")},
		},
		{
			name: "all PodIPs invalid",
			status: corev1.PodStatus{
				PodIPs: []corev1.PodIP{{IP: ""}, {IP: "not-an-ip"}},
			},
		},
		{
			name: "PodIPs still preferred over legacy PodIP",
			status: corev1.PodStatus{
				PodIP:  "2.2.2.2",
				PodIPs: []corev1.PodIP{{IP: "not-an-ip"}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "test",
				},
				Status: tt.status,
			}

			if got := GetPodIPsIfPresent(pod); !slices.Equal(got, tt.want) {
				t.Fatalf("GetPodIPsIfPresent() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestEnablementSelectorMatches(t *testing.T) {
	var (
		ambientEnabledLabel     = map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient}
		ambientDisabledLabel    = map[string]string{label.IoIstioDataplaneMode.Name: constants.DataplaneModeNone}
		sidecarStatusAnnotation = map[string]string{annotation.SidecarStatus.Name: "test"}

		namespaceWithAmbientEnabledLabel = &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "test",
				Labels: ambientEnabledLabel,
			},
		}

		unlabelledNamespace = &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test",
			},
		}

		podWithAmbientEnabledLabel = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: "test",
				Labels:    ambientEnabledLabel,
			},
		}

		unlabelledPod = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: "test",
			},
		}

		podWithSidecar = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test",
				Namespace:   "test",
				Annotations: sidecarStatusAnnotation,
			},
		}

		podWithAmbientDisabledLabel = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: "test",
				Labels:    ambientDisabledLabel,
			},
		}

		podWithSidecarAndAmbientEnabledLabel = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test",
				Namespace:   "test",
				Labels:      ambientEnabledLabel,
				Annotations: sidecarStatusAnnotation,
			},
		}

		hostNetworkPod = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: "test",
			},
			Spec: corev1.PodSpec{
				HostNetwork: true,
			},
		}

		hostNetworkPodWithAmbientEnabledLabel = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: "test",
				Labels:    ambientEnabledLabel,
			},
			Spec: corev1.PodSpec{
				HostNetwork: true,
			},
		}
	)

	type args struct {
		namespace *corev1.Namespace
		pod       *corev1.Pod
	}
	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			name: "ambient mode enabled for namespace",
			args: args{
				namespace: namespaceWithAmbientEnabledLabel,
				pod:       unlabelledPod,
			},
			want: true,
		},
		{
			name: "ambient mode enabled for pod",
			args: args{
				namespace: unlabelledNamespace,
				pod:       podWithAmbientEnabledLabel,
			},
			want: true,
		},
		{
			name: "ambient mode enabled for both namespace and pod",
			args: args{
				namespace: namespaceWithAmbientEnabledLabel,
				pod:       podWithAmbientEnabledLabel,
			},
			want: true,
		},
		{
			name: "ambient mode enabled for neither namespace nor pod",
			args: args{
				namespace: unlabelledNamespace,
				pod:       unlabelledPod,
			},
			want: false,
		},
		{
			name: "pod has sidecar and namespace has ambient enabled",
			args: args{
				namespace: namespaceWithAmbientEnabledLabel,
				pod:       podWithSidecar,
			},
			want: false,
		},
		{
			name: "pod has label to disable ambient redirection",
			args: args{
				namespace: namespaceWithAmbientEnabledLabel,
				pod:       podWithAmbientDisabledLabel,
			},
			want: false,
		},
		{
			name: "pod has sidecar, pod has ambient mode label",
			args: args{
				namespace: unlabelledNamespace,
				pod:       podWithSidecarAndAmbientEnabledLabel,
			},
			want: false,
		},
		{
			name: "hostNetwork pod in ambient-enabled namespace",
			args: args{
				namespace: namespaceWithAmbientEnabledLabel,
				pod:       hostNetworkPod,
			},
			want: false,
		},
		{
			name: "hostNetwork pod with ambient mode label",
			args: args{
				namespace: unlabelledNamespace,
				pod:       hostNetworkPodWithAmbientEnabledLabel,
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := defaultAmbientSelector.Matches(tt.args.pod, tt.args.namespace.Labels); got != tt.want {
				t.Errorf("Matches() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSplitExcludeNamespaces(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{name: "empty string", input: "", want: []string{}},
		{name: "string of spaces", input: "  ", want: []string{}},
		{name: "single namespace", input: "kube-system", want: []string{"kube-system"}},
		{name: "single namespace with spaces", input: " kube-system ", want: []string{"kube-system"}},
		{name: "two namespaces", input: "kube-system,istio-system", want: []string{"kube-system", "istio-system"}},
		{name: "two namespaces with spaces", input: " kube-system , istio-system ", want: []string{"kube-system", "istio-system"}},
		{name: "trailing comma", input: "kube-system,", want: []string{"kube-system"}},
		{name: "leading comma", input: ",kube-system", want: []string{"kube-system"}},
		{name: "embedded empty", input: "kube-system,,istio-system", want: []string{"kube-system", "istio-system"}},
		{name: "only commas", input: ",,", want: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := SplitExcludeNamespaces(tt.input)
			assert.Equal(t, got, tt.want)
		})
	}
}

func TestEnablementFromString(t *testing.T) {
	tests := []struct {
		name string
		args string
	}{
		{
			name: "empty",
			args: "",
		},
		{
			name: "default",
			args: "- podSelector:\n    matchLabels:\n      istio.io/dataplane-mode: ambient\n- podSelector:\n    matchExpressions:\n    - { key: istio.io/dataplane-mode, operator: NotIn, values: [none] }\n  namespaceSelector:\n    matchLabels:\n      istio.io/dataplane-mode: ambient", //nolint:all
		},
		{
			name: "namespace only",
			args: "- namespaceSelector:\n    matchLabels:\n      istio.io/dataplane-mode: ambient",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			selectors := []EnablementSelector{}
			if err := yaml.Unmarshal([]byte(tt.args), &selectors); err != nil {
				t.Fatalf("failed to parse ambient enablement selector: %v", err)
			}
			_, err := NewCompiledEnablementSelectors(selectors)
			if err != nil {
				t.Errorf("failed to instantiate ambient enablement selector: %v", err)
			}
			// if the selector compiles, the test passes
		})
	}
}
