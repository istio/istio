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
	"context"
	"fmt"
	"sync"
	"time"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	klabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"

	"istio.io/api/label"
	"istio.io/istio/operator/pkg/component"
	"istio.io/istio/operator/pkg/manifest"
	"istio.io/istio/operator/pkg/util"
	"istio.io/istio/operator/pkg/util/clog"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/schema/gvr"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/util/sets"
)

var (
	// ClusterResources are resource types the operator prunes, ordered by which types should be deleted, first to last.
	ClusterResources = []schema.GroupVersionKind{
		gvk.MutatingWebhookConfiguration.Kubernetes(),
		gvk.ValidatingWebhookConfiguration.Kubernetes(),
		{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"},
		{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRoleBinding"},
		// Cannot currently prune CRDs because this will also wipe out user config.
		// {Group: "apiextensions.k8s.io", Version: "v1beta1", Kind: name.CRDStr},
	}
	// ClusterCPResources lists cluster scope resources types which should be deleted during uninstall command.
	ClusterCPResources = []schema.GroupVersionKind{
		gvk.MutatingWebhookConfiguration.Kubernetes(),
		gvk.ValidatingWebhookConfiguration.Kubernetes(),
		{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"},
		{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRoleBinding"},
	}
	// AllClusterResources lists all cluster scope resources types which should be deleted in purge case, including CRD.
	AllClusterResources = append(ClusterResources,
		gvk.CustomResourceDefinition.Kubernetes(),
		schema.GroupVersionKind{Group: "k8s.cni.cncf.io", Version: "v1", Kind: "NetworkAttachmentDefinition"},
	)
)

// NamespacedResources gets specific pruning resources based on the k8s version
func NamespacedResources() []schema.GroupVersionKind {
	res := []schema.GroupVersionKind{
		gvk.Deployment.Kubernetes(),
		gvk.DaemonSet.Kubernetes(),
		gvk.Service.Kubernetes(),
		gvk.ConfigMap.Kubernetes(),
		gvk.Pod.Kubernetes(),
		gvk.Secret.Kubernetes(),
		gvk.ServiceAccount.Kubernetes(),
		{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "RoleBinding"},
		{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "Role"},
		{Group: "policy", Version: "v1", Kind: "PodDisruptionBudget"},
		{Group: "autoscaling", Version: "v2", Kind: "HorizontalPodAutoscaler"},
		gvk.EnvoyFilter.Kubernetes(),
	}
	return res
}

// DeleteObjectsList deletes resources in the order returned by GetPrunedResources.
func DeleteObjectsList(c kube.CLIClient, dryRun bool, log clog.Logger, objectsList []*unstructured.UnstructuredList) error {
	var errs util.Errors
	keepLeases := sets.New[types.NamespacedName]()
	waitForExit := make(map[types.NamespacedName]func() bool)
	for _, ul := range objectsList {
		for _, o := range ul.Items {
			isLease := o.GroupVersionKind() == gvk.Lease.Kubernetes()
			if isLease && !dryRun {
				key := config.NamespacedName(&o)
				exited := waitForExit[key]
				if keepLeases.Contains(key) || exited == nil || !exited() {
					continue
				}
			}
			if err := DeleteResource(c, dryRun, log, &o); err != nil {
				if isLease && (kerrors.IsForbidden(err) || kerrors.IsConflict(err)) {
					log.LogAndErrorf("Warning: could not delete Lease %s: %v", config.NamespacedName(&o), err)
					continue
				}
				// A failed Deployment or RBAC deletion can leave istiod using its locks.
				keepLeases.InsertAll(gatewayLeaseNames(&o)...)
				errs = append(errs, err)
				continue
			}
			if !dryRun && o.GroupVersionKind() == gvk.Deployment.Kubernetes() {
				// Defer the wait until after RBAC removal. Both locks share one
				// wait, and revisions without any locks never have to wait.
				exited := sync.OnceValue(func() bool {
					return waitForIstiodExit(c, log, o.GetNamespace(), o.GetLabels()[label.IoIstioRev.Name])
				})
				for _, key := range gatewayLeaseNames(&o) {
					waitForExit[key] = exited
				}
			}
		}
	}

	return errs.ToError()
}

// Foreground deletion can return while a terminating istiod can still recreate
// a missing Lease. Include terminating Pods until they disappear from the API.
func waitForIstiodExit(c kube.CLIClient, log clog.Logger, namespace, revision string) bool {
	selector := klabels.Set{"app": "istiod", label.IoIstioRev.Name: revision}.String()
	err := wait.PollUntilContextTimeout(context.Background(), time.Second, time.Minute, true, func(ctx context.Context) (bool, error) {
		pods, err := c.PodsForSelector(ctx, namespace, selector)
		if err != nil {
			return false, err
		}
		return len(pods.Items) == 0, nil
	})
	if err != nil {
		log.LogAndErrorf("Warning: skipping Leases for revision %s in %s: waiting for istiod Pods to exit: %v", revision, namespace, err)
		return false
	}
	return true
}

// GetPrunedResources selects resources by owner, revision and component. A purge
// selects all components. Gateway Leases follow their selected istiod Deployments.
func GetPrunedResources(clt kube.CLIClient, iopName, iopNamespace, revision string, includeClusterResources bool, log clog.Logger) (
	[]*unstructured.UnstructuredList, error,
) {
	var usList []*unstructured.UnstructuredList
	labels := make(map[string]string)
	if revision != "" {
		labels[label.IoIstioRev.Name] = revision
	}
	if iopName != "" {
		labels[manifest.OwningResourceName] = iopName
	}
	if iopNamespace != "" {
		labels[manifest.OwningResourceNamespace] = iopNamespace
	}
	selector := klabels.Set(labels).AsSelectorPreValidated()
	resources := NamespacedResources()
	gvkList := append(resources, ClusterCPResources...)
	if includeClusterResources {
		gvkList = append(resources, AllClusterResources...)
	}
	var deployments []unstructured.Unstructured
	for _, kind := range gvkList {
		var result *unstructured.UnstructuredList
		componentRequirement, err := klabels.NewRequirement(manifest.IstioComponentLabel, selection.Exists, nil)
		if err != nil {
			return nil, err
		}
		c, err := clt.DynamicClientFor(kind, nil, "")
		if err != nil {
			return nil, err
		}
		if includeClusterResources {
			s := klabels.NewSelector()
			result, err = c.List(context.Background(), metav1.ListOptions{LabelSelector: s.Add(*componentRequirement).String()})
		} else {
			// do not prune base components or unknown components
			includeCN := []string{
				string(component.PilotComponentName),
				string(component.IngressComponentName),
				string(component.EgressComponentName),
				string(component.CNIComponentName),
				string(component.ZtunnelComponentName),
			}
			includeRequirement, lerr := klabels.NewRequirement(manifest.IstioComponentLabel, selection.In, includeCN)
			if lerr != nil {
				return nil, lerr
			}
			result, err = c.List(context.Background(), metav1.ListOptions{LabelSelector: selector.Add(*includeRequirement, *componentRequirement).String()})
		}
		if controllers.IgnoreNotFound(err) != nil {
			return nil, err
		}
		if result == nil || len(result.Items) == 0 {
			continue
		}
		usList = append(usList, result)
		if kind == gvk.Deployment.Kubernetes() {
			deployments = result.Items
		}
	}
	// Remove locks last, after the Role and RoleBinding that allow istiod to recreate them.
	leases, err := gatewayLeases(clt, deployments, log)
	if err != nil {
		return nil, err
	}
	if len(leases.Items) > 0 {
		usList = append(usList, leases)
	}

	return usList, nil
}

func gatewayLeaseNames(obj *unstructured.Unstructured) []types.NamespacedName {
	labels := obj.GetLabels()
	rev := labels[label.IoIstioRev.Name]
	if labels[manifest.IstioComponentLabel] != string(component.PilotComponentName) || rev == "" || obj.GetNamespace() == "" {
		return nil
	}
	return []types.NamespacedName{
		{Namespace: obj.GetNamespace(), Name: constants.GatewayDeploymentController + "-" + rev},
		{Namespace: obj.GetNamespace(), Name: constants.GatewayStatusController + "-" + rev},
	}
}

// Istiod creates these Leases at runtime without the installer's ownership labels.
// Only look up the exact locks of istiod Deployments selected for removal. A gateway
// can have the same revision as an istiod that is staying in the cluster.
func gatewayLeases(clt kube.CLIClient, deployments []unstructured.Unstructured, log clog.Logger) (*unstructured.UnstructuredList, error) {
	leases := &unstructured.UnstructuredList{}
	seen := sets.New[types.NamespacedName]()
	for _, d := range deployments {
		for _, key := range gatewayLeaseNames(&d) {
			if seen.InsertContains(key) {
				continue
			}
			lease, err := clt.Dynamic().Resource(gvr.Lease).Namespace(key.Namespace).Get(context.Background(), key.Name, metav1.GetOptions{})
			if kerrors.IsNotFound(err) {
				continue
			}
			if kerrors.IsForbidden(err) {
				log.LogAndErrorf("Warning: skipping Lease %s: %v", key, err)
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("getting Lease %s: %w", key, err)
			}
			leases.Items = append(leases.Items, *lease)
		}
	}
	return leases, nil
}

func PrunedResourcesSchemas() []schema.GroupVersionKind {
	return append(NamespacedResources(), ClusterResources...)
}

func DeleteResource(clt kube.CLIClient, dryRun bool, log clog.Logger, obj *unstructured.Unstructured) error {
	name := fmt.Sprintf("%v/%s.%s", obj.GroupVersionKind(), obj.GetName(), obj.GetNamespace())
	if dryRun {
		log.LogAndPrintf("Not pruning object %s because of dry run.", name)
		return nil
	}
	c, err := clt.DynamicClientFor(obj.GroupVersionKind(), obj, "")
	if err != nil {
		return err
	}

	opts := metav1.DeleteOptions{PropagationPolicy: ptr.Of(metav1.DeletePropagationForeground)}
	if obj.GroupVersionKind() == gvk.Lease.Kubernetes() && obj.GetUID() != "" {
		// A lock replaced since the uninstall preview may belong to a new election.
		opts.Preconditions = &metav1.Preconditions{UID: ptr.Of(obj.GetUID())}
	}
	if err := c.Delete(context.TODO(), obj.GetName(), opts); err != nil {
		if !kerrors.IsNotFound(err) {
			return err
		}
		// do not return error if resources are not found
		log.LogAndPrintf("object: %s is not being deleted because it no longer exists", name)
		return nil
	}

	log.LogAndPrintf("  Removed %s.", name)
	return nil
}
