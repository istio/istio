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
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"istio.io/api/annotation"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/log"
)

var annotationPendingPatch = []byte(fmt.Sprintf(
	`{"metadata":{"annotations":{"%s":"%s"}}}`,
	annotation.AmbientRedirection.Name,
	constants.AmbientRedirectionPending,
))

// SplitExcludeNamespaces splits a comma-separated namespace string into a slice,
// filtering out empty strings that result from splitting an empty input or consecutive/trailing commas.
func SplitExcludeNamespaces(s string) []string {
	var result []string
	for ns := range strings.SplitSeq(s, ",") {
		ns = strings.TrimSpace(ns)
		if ns != "" {
			result = append(result, ns)
		}
	}
	return result
}

// PodFullyEnrolled reports on whether the pod _has_ actually been fully configured for traffic redirection.
//
// That is, have we annotated it after successfully setting up iptables rules AND sending it to a node proxy instance.
//
// If you just want to know if the pod _should be_ configured for traffic redirection, see CompiledEnablementSelectors.Matches
func PodFullyEnrolled(pod *corev1.Pod) bool {
	if pod != nil {
		return pod.GetAnnotations()[annotation.AmbientRedirection.Name] == constants.AmbientRedirectionEnabled
	}
	return false
}

// PodPartiallyEnrolled reports on whether the pod _has_ already been partially configured
// (e.g. for traffic redirection) but not fully configured.
//
// That is, have we annotated it after setting iptables rules, but have not yet been able to send it to
// a node proxy instance.
//
// Pods like this still need to undergo the removal process (to potentially undo the redirection).
//
// If you just want to know if the pod _should be_ configured for traffic redirection, see CompiledEnablementSelectors.Matches
func PodPartiallyEnrolled(pod *corev1.Pod) bool {
	if pod != nil {
		return pod.GetAnnotations()[annotation.AmbientRedirection.Name] == constants.AmbientRedirectionPending
	}
	return false
}

func podHasSidecar(podAnnotations map[string]string) bool {
	if _, f := podAnnotations[annotation.SidecarStatus.Name]; f {
		return true
	}
	return false
}

func IsZtunnelPod(systemNs string, pod *corev1.Pod) bool {
	return pod.Namespace == systemNs && pod.GetLabels()["app"] == "ztunnel"
}

// firstPerFamily keeps the first IP of each family from the CNI result, the same IPs the pod was
// enrolled with in ztunnel. status.podIPs also holds at most one IP per family.
func firstPerFamily(ips []netip.Addr) []string {
	seen := map[bool]bool{}
	var selected []string
	for _, ip := range ips {
		v6 := ip.Is6()
		if !seen[v6] {
			selected = append(selected, ip.String())
			seen[v6] = true
		}
	}
	return selected
}

func AnnotateEnrolledPod(ctx context.Context, client kubernetes.Interface, pod *metav1.ObjectMeta, podIPs []netip.Addr, sandboxID string) error {
	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`, annotation.AmbientRedirection.Name, constants.AmbientRedirectionEnabled)
	// With IPs, the patch also records them in the condition. Its uid precondition makes the patch
	// fail if a new pod with the same name has replaced this one, so the IPs never land on the wrong pod.
	if len(podIPs) > 0 {
		message := strings.Join(firstPerFamily(podIPs), ",")
		if sandboxID != "" {
			message += constants.AmbientPodIPsSandboxSeparator + sandboxID
		}
		condition, err := json.Marshal(corev1.PodCondition{
			Type:               constants.AmbientPodIPsCondition,
			Status:             corev1.ConditionTrue,
			Reason:             constants.AmbientPodIPsConditionReason,
			Message:            message,
			LastTransitionTime: metav1.Now(),
		})
		if err != nil {
			return err
		}
		patch = fmt.Sprintf(`{"metadata":{"uid":%q,"annotations":{%q:%q}},"status":{"conditions":[%s]}}`,
			pod.UID, annotation.AmbientRedirection.Name, constants.AmbientRedirectionEnabled,
			condition)
	}
	_, err := client.CoreV1().
		Pods(pod.Namespace).
		Patch(
			// ctx bounds the write, so it is abandoned when the CNI request that triggered it gives up.
			ctx,
			pod.Name,
			types.StrategicMergePatchType,
			[]byte(patch),
			metav1.PatchOptions{},
			// Both "pods" and "pods/status" can mutate the metadata. However, pods/status is lower privilege, so we use that instead.
			"status",
		)
	return err
}

func AnnotatePartiallyEnrolledPod(client kubernetes.Interface, pod *metav1.ObjectMeta) error {
	_, err := client.CoreV1().
		Pods(pod.Namespace).
		Patch(
			context.Background(),
			pod.Name,
			types.MergePatchType,
			annotationPendingPatch,
			metav1.PatchOptions{},
			// Both "pods" and "pods/status" can mutate the metadata. However, pods/status is lower privilege, so we use that instead.
			"status",
		)
	return err
}

func AnnotateUnenrollPod(client kubernetes.Interface, pod *metav1.ObjectMeta) error {
	patch := []byte(fmt.Sprintf(`{"metadata":{"annotations":{"%s":null}},"status":{"conditions":%s}}`,
		annotation.AmbientRedirection.Name, PodConditionDeletePatch(constants.AmbientPodIPsCondition)))
	_, err := client.CoreV1().
		Pods(pod.Namespace).
		Patch(
			context.Background(),
			pod.Name,
			types.StrategicMergePatchType,
			patch,
			metav1.PatchOptions{},
			// Both "pods" and "pods/status" can mutate the metadata. However, pods/status is lower privilege, so we use that instead.
			"status",
		)
	if errors.IsNotFound(err) {
		return nil
	}
	return err
}

// PodConditionDeletePatch returns a strategic merge patch fragment that deletes a Pod condition.
func PodConditionDeletePatch(condition corev1.PodConditionType) string {
	return fmt.Sprintf(`[{"type":%q,"$patch":"delete"}]`, condition)
}

// Get any IPs currently assigned to the Pod.
//
// If 'PodIPs' exists, it is preferred (and should be guaranteed to contain the address in 'PodIP'),
// otherwise fallback to 'PodIP'.
//
// Note that very early in the pod's lifecycle (before all the node CNI plugin invocations finish)
// K8S may not have received the pod IPs yet, and may not report the pod as having any.
func GetPodIPsIfPresent(pod *corev1.Pod) []netip.Addr {
	var podIPs []netip.Addr
	if len(pod.Status.PodIPs) != 0 {
		for _, pip := range pod.Status.PodIPs {
			ip, err := netip.ParseAddr(pip.IP)
			if err != nil {
				log.Warnf("failed to parse pod IP %q for pod %s/%s: %v", pip.IP, pod.Namespace, pod.Name, err)
				continue
			}
			podIPs = append(podIPs, ip)
		}
	} else if len(pod.Status.PodIP) != 0 {
		ip, err := netip.ParseAddr(pod.Status.PodIP)
		if err != nil {
			log.Warnf("failed to parse pod IP %q for pod %s/%s: %v", pod.Status.PodIP, pod.Namespace, pod.Name, err)
		} else {
			podIPs = append(podIPs, ip)
		}
	}
	return podIPs
}

// CheckBooleanAnnotation checks for the named boolean-style (as per strcov.ParseBool)
// annotation on the pod. Returns the bool value, and a bool indicating annotation presence
// on the pod.
//
// If the bool value is false, not present, or unparsable, returns a false value.
// If the annotation is not present or unparsable, returns false for presence.
func CheckBooleanAnnotation(pod *corev1.Pod, annotationName string) (bool, bool) {
	val, isPresent := pod.Annotations[annotationName]

	if isPresent {
		var err error
		parsedVal, err := strconv.ParseBool(val)
		if err != nil {
			log.Warnf("annotation %v=%q found, but only boolean values are supported, ignoring", annotationName, val)
			return false, false
		}
		return parsedVal, isPresent
	}

	return false, false
}
