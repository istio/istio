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
	"encoding/json"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	meshconfig "istio.io/api/mesh/v1alpha1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/networking/plugin/authn"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/mesh"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/kube/inject"
	"istio.io/istio/pkg/kube/kclient"
	"istio.io/istio/pkg/util/sets"
	"istio.io/istio/security/pkg/k8s"
)

// TrustDomainsNamespaceConfigMap is the name of the ConfigMap in each namespace storing the trust domains
// peers are accepted from.
var TrustDomainsNamespaceConfigMap = features.TrustDomainsConfigMapName

func trustDomainsConfigMapName(revision string) string {
	return revisionedTrustDomainsResourceName(features.TrustDomainsConfigMapName, revision)
}

func revisionedTrustDomainsResourceName(name, revision string) string {
	if revision == "" || revision == "default" {
		return name
	}
	return name + "-" + revision
}

// anyTrustDomain is written instead of a list when trust domain validation is skipped.
const anyTrustDomain = "*"

// TrustDomainsController writes the trust domains peers are accepted from into a ConfigMap in each namespace,
// for proxies such as ztunnel that are not given the mesh config. Sidecars and waypoints get the same set
// over xDS. Unlike the root certificate, this does not depend on which CA issues certificates, so it runs
// regardless of whether istiod distributes the CA certificate.
type TrustDomainsController struct {
	meshWatcher   mesh.Watcher
	configMapName string

	queue controllers.Queue

	namespaces kclient.Client[*v1.Namespace]
	configmaps kclient.Client[*v1.ConfigMap]

	ignoredNamespaces sets.Set[string]
}

// NewTrustDomainsController returns a controller writing the trust domains accepted according to meshWatcher.
func NewTrustDomainsController(kubeClient kube.Client, meshWatcher mesh.Watcher) *TrustDomainsController {
	return newTrustDomainsController(kubeClient, meshWatcher, TrustDomainsNamespaceConfigMap)
}

func newTrustDomainsController(kubeClient kube.Client, meshWatcher mesh.Watcher, configMapName string) *TrustDomainsController {
	c := &TrustDomainsController{
		meshWatcher:   meshWatcher,
		configMapName: configMapName,
		// kube-system is not skipped to enable deploying ztunnel in that namespace
		ignoredNamespaces: inject.IgnoredNamespaces.Copy().Delete(constants.KubeSystemNamespace),
	}
	c.queue = controllers.NewQueue("trust domains controller",
		controllers.WithReconciler(c.reconcile),
		controllers.WithMaxAttempts(maxRetries))

	c.configmaps = kclient.NewFiltered[*v1.ConfigMap](kubeClient, kclient.Filter{
		FieldSelector: "metadata.name=" + configMapName,
		ObjectFilter:  kubeClient.ObjectFilter(),
	})
	c.namespaces = kclient.NewFiltered[*v1.Namespace](kubeClient, kclient.Filter{
		ObjectFilter: kubeClient.ObjectFilter(),
	})

	c.configmaps.AddEventHandler(controllers.FilteredObjectSpecHandler(c.queue.AddObject, func(o controllers.Object) bool {
		return c.shouldProcessNamespace(o.GetNamespace())
	}))
	c.namespaces.AddEventHandler(controllers.FilteredObjectSpecHandler(c.queue.AddObject, func(o controllers.Object) bool {
		return c.shouldProcessNamespace(o.GetName())
	}))
	return c
}

// Run starts the controller until stop is closed.
func (c *TrustDomainsController) Run(stop <-chan struct{}) {
	if !kube.WaitForCacheSync("trust domains controller", stop, c.namespaces.HasSynced, c.configmaps.HasSynced) {
		c.queue.ShutDownEarly()
		return
	}
	// The trust domains come from the mesh config, so rewrite them in every watched namespace when it changes.
	reg := c.meshWatcher.AddMeshHandler(c.syncAll)
	defer c.meshWatcher.DeleteMeshHandler(reg)
	c.queue.Run(stop)
	controllers.ShutdownAll(c.configmaps, c.namespaces)
}

func (c *TrustDomainsController) shouldProcessNamespace(ns string) bool {
	return !c.ignoredNamespaces.Contains(ns) &&
		(features.InformerWatchNamespace == "" || features.InformerWatchNamespace == ns)
}

func (c *TrustDomainsController) syncAll() {
	for _, ns := range c.namespaces.List("", labels.Everything()) {
		if ns.Status.Phase != v1.NamespaceTerminating && c.shouldProcessNamespace(ns.Name) {
			c.queue.Add(types.NamespacedName{Name: ns.Name})
		}
	}
}

func (c *TrustDomainsController) reconcile(o types.NamespacedName) error {
	ns := o.Namespace
	if ns == "" {
		// For Namespace object, it will not have o.Namespace field set
		ns = o.Name
	}
	if !c.shouldProcessNamespace(ns) {
		return nil
	}
	data, err := trustDomainsData(c.meshWatcher.Mesh())
	if err != nil {
		return err
	}
	return k8s.InsertDataToConfigMap(
		c.configmaps,
		metav1.ObjectMeta{
			Name:      c.configMapName,
			Namespace: ns,
			Labels:    configMapLabel,
		},
		constants.TrustDomainsNamespaceConfigMapDataName,
		data,
	)
}

type trustDomainsConfig struct {
	TrustDomains []string `json:"trustDomains"`
}

// trustDomainsData returns the set sidecars and waypoints validate peers against as JSON. When that validation
// is skipped it contains anyTrustDomain instead, since an empty set means accepting only the proxy's own trust domain.
func trustDomainsData(m *meshconfig.MeshConfig) ([]byte, error) {
	tds := authn.TrustDomainsForValidation(m)
	if features.SkipValidateTrustDomain {
		tds = []string{anyTrustDomain}
	}
	if tds == nil {
		tds = []string{}
	}
	return json.Marshal(trustDomainsConfig{TrustDomains: tds})
}
