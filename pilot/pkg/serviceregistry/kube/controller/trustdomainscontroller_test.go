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
	"encoding/json"
	"fmt"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	meshconfig "istio.io/api/mesh/v1alpha1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/leaderelection"
	"istio.io/istio/pilot/pkg/server"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/mesh/meshwatcher"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/inject"
	"istio.io/istio/pkg/kube/kclient"
	filter "istio.io/istio/pkg/kube/namespace"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
)

func trustDomainsCM(tds string) map[string]string {
	return map[string]string{constants.TrustDomainsNamespaceConfigMapDataName: tds}
}

func trustDomainsJSON(t *testing.T, tds ...string) string {
	t.Helper()
	data, err := json.Marshal(struct {
		TrustDomains []string `json:"trustDomains"`
	}{TrustDomains: tds})
	assert.NoError(t, err)
	return string(data)
}

func TestTrustDomainsController(t *testing.T) {
	client := kube.NewFakeClient()
	t.Cleanup(client.Shutdown)
	meshWatcher := meshwatcher.NewTestWatcher(&meshconfig.MeshConfig{
		TrustDomain:        "cluster.local",
		TrustDomainAliases: []string{"old.local"},
	})
	stop := test.NewStop(t)
	kube.SetObjectFilter(client, filter.NewDiscoveryNamespacesFilter(kclient.New[*v1.Namespace](client), meshWatcher, stop))
	c := newTrustDomainsController(client, meshWatcher, features.TrustDomainsConfigMapName)
	client.RunAndWait(stop)
	go c.Run(stop)
	retry.UntilOrFail(t, c.queue.HasSynced)

	createNamespace(t, client.Kube(), "foo", nil)
	expectConfigMap(t, c.configmaps, features.TrustDomainsConfigMapName, "foo", trustDomainsCM(trustDomainsJSON(t, "cluster.local", "old.local")))

	// Mesh config changes are written without a restart, including trust domains attached to a CA certificate.
	meshWatcher.Set(&meshconfig.MeshConfig{
		TrustDomain: "cluster.local",
		CaCertificates: []*meshconfig.MeshConfig_CertificateData{
			{TrustDomains: []string{"other.local", "cluster.local"}},
		},
	})
	expectConfigMap(t, c.configmaps, features.TrustDomainsConfigMapName, "foo", trustDomainsCM(trustDomainsJSON(t, "cluster.local", "other.local")))

	// Tampering with the ConfigMap is reverted.
	_, err := client.Kube().CoreV1().ConfigMaps("foo").Update(context.TODO(), &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: features.TrustDomainsConfigMapName, Namespace: "foo", ResourceVersion: "tampered",
		},
		Data: trustDomainsCM(trustDomainsJSON(t, "evil.local")),
	}, metav1.UpdateOptions{})
	assert.NoError(t, err)
	expectConfigMap(t, c.configmaps, features.TrustDomainsConfigMapName, "foo", trustDomainsCM(trustDomainsJSON(t, "cluster.local", "other.local")))

	// Deletion is reverted.
	assert.NoError(t, client.Kube().CoreV1().ConfigMaps("foo").Delete(context.TODO(), features.TrustDomainsConfigMapName, metav1.DeleteOptions{}))
	expectConfigMap(t, c.configmaps, features.TrustDomainsConfigMapName, "foo", trustDomainsCM(trustDomainsJSON(t, "cluster.local", "other.local")))

	for _, ns := range inject.IgnoredNamespaces.Copy().Delete(constants.KubeSystemNamespace).UnsortedList() {
		createNamespace(t, client.Kube(), ns, nil)
		err := retry.Until(func() bool {
			return c.configmaps.Get(features.TrustDomainsConfigMapName, ns) != nil
		}, retry.Timeout(time.Millisecond*25))
		if err == nil {
			t.Fatalf("%s namespace should not have %s configmap", ns, features.TrustDomainsConfigMapName)
		}
	}
}

func TestTrustDomainsControllerWatchNamespace(t *testing.T) {
	test.SetForTest(t, &features.InformerWatchNamespace, "owned")
	outside := &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: features.TrustDomainsConfigMapName, Namespace: "outside-existing"},
		Data:       trustDomainsCM(trustDomainsJSON(t, "external-owner.example")),
	}
	client := kube.NewFakeClient(
		&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "owned"}},
		&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "outside-absent"}},
		&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "outside-existing"}},
		outside,
	)
	t.Cleanup(client.Shutdown)
	watcher := meshwatcher.NewTestWatcher(&meshconfig.MeshConfig{TrustDomain: "local.example"})
	stop := make(chan struct{})
	c := newTrustDomainsController(client, watcher, features.TrustDomainsConfigMapName)
	client.RunAndWait(stop)
	done := make(chan struct{})
	go func() {
		c.Run(stop)
		close(done)
	}()
	shutdown := func() {
		select {
		case <-stop:
		default:
			close(stop)
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("trust domain controller did not stop")
		}
		select {
		case <-c.queue.Closed():
		case <-time.After(5 * time.Second):
			t.Fatal("trust domain queue did not drain")
		}
	}
	t.Cleanup(shutdown)
	expectConfigMap(t, c.configmaps, features.TrustDomainsConfigMapName, "owned", trustDomainsCM(trustDomainsJSON(t, "local.example")))

	watcher.Set(&meshconfig.MeshConfig{
		TrustDomain: "local.example",
		CaCertificates: []*meshconfig.MeshConfig_CertificateData{
			{TrustDomains: []string{"peer.example"}},
		},
	})
	// Reconcile reads from the informer cache, so wait for it between mesh updates.
	expectConfigMap(t, c.configmaps, features.TrustDomainsConfigMapName, "owned",
		trustDomainsCM(trustDomainsJSON(t, "local.example", "peer.example")))
	watcher.Set(&meshconfig.MeshConfig{TrustDomain: "local.example"})
	expectTrustDomainsConfigMap(t, client, "owned", trustDomainsJSON(t, "local.example"))

	// Stale or independently queued Namespace and ConfigMap keys cannot bypass scope.
	assert.NoError(t, c.reconcile(types.NamespacedName{Name: "outside-absent"}))
	assert.NoError(t, c.reconcile(types.NamespacedName{Namespace: "outside-existing", Name: features.TrustDomainsConfigMapName}))
	shutdown()
	for _, action := range client.Kube().(*fake.Clientset).Actions() {
		if action.GetResource().Resource != "configmaps" || action.GetNamespace() == "owned" {
			continue
		}
		switch action.GetVerb() {
		case "create", "update", "patch", "delete":
			t.Errorf("attempted %s of ConfigMap outside watched namespace: %s", action.GetVerb(), action.GetNamespace())
		}
	}
	_, err := client.Kube().CoreV1().ConfigMaps("outside-absent").Get(context.TODO(), features.TrustDomainsConfigMapName, metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("outside namespace ConfigMap must remain absent: %v", err)
	}
	got, err := client.Kube().CoreV1().ConfigMaps("outside-existing").Get(context.TODO(), features.TrustDomainsConfigMapName, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, got.Data, trustDomainsCM(trustDomainsJSON(t, "external-owner.example")))
}

func TestTrustDomainsDataSkipValidation(t *testing.T) {
	mesh := &meshconfig.MeshConfig{TrustDomain: "cluster.local", TrustDomainAliases: []string{"old.local"}}
	data, err := trustDomainsData(mesh)
	assert.NoError(t, err)
	assert.Equal(t, string(data), trustDomainsJSON(t, "cluster.local", "old.local"))

	// Sidecars and waypoints accept any trust domain when validation is skipped; an empty list would instead
	// mean only the proxy's own trust domain.
	test.SetForTest(t, &features.SkipValidateTrustDomain, true)
	data, err = trustDomainsData(mesh)
	assert.NoError(t, err)
	assert.Equal(t, string(data), trustDomainsJSON(t, anyTrustDomain))
}

// The trust domains are needed whichever CA issues certificates, so they are written even when istiod does
// not distribute the CA certificate (external CA, cert-manager, SPIRE, ...).
func TestTrustDomainsWrittenWithoutCADistribution(t *testing.T) {
	test.SetForTest(t, &features.EnableAmbient, true)
	clientset := kube.NewFakeClient()
	stop := test.NewStop(t)
	s := server.New()
	mcc := initController(clientset, stop)
	mockserviceController := newMockserviceController()
	_ = NewMulticluster("pilot-abc-123", Options{
		ClusterID:             cluster.ID("cluster-1"),
		DomainSuffix:          DomainSuffix,
		MeshWatcher:           meshwatcher.NewTestWatcher(&meshconfig.MeshConfig{TrustDomain: "td.local"}),
		MeshNetworksWatcher:   meshwatcher.NewFixedNetworksWatcher(nil),
		MeshServiceController: mockserviceController,
	}, nil, nil, "default", false /* distributeCACert */, nil, s, mcc)
	assert.NoError(t, mcc.Run(stop))
	go mockserviceController.Run(stop)
	clientset.RunAndWait(stop)
	kube.WaitForCacheSync("test", stop, mcc.HasSynced)
	_ = s.Start(stop)

	createNamespace(t, clientset.Kube(), "foo", nil)
	expectTrustDomainsConfigMap(t, clientset, "foo", trustDomainsJSON(t, "td.local"))
}

// waitForTrustDomainsController waits until the trust domains controller started by a Multicluster is writing.
func waitForTrustDomainsController(t *testing.T, client kube.Client) {
	t.Helper()
	createNamespace(t, client.Kube(), "trust-domains-probe", nil)
	expectTrustDomainsConfigMap(t, client, "trust-domains-probe", "")
}

// expectTrustDomainsConfigMap waits for the default ConfigMap in ns; an empty want only waits for it to exist.
func expectTrustDomainsConfigMap(t *testing.T, client kube.Client, ns, want string) {
	t.Helper()
	expectTrustDomainsConfigMapNamed(t, client, ns, features.TrustDomainsConfigMapName, want)
}

func expectTrustDomainsConfigMapNamed(t *testing.T, client kube.Client, ns, name, want string) {
	t.Helper()
	retry.UntilSuccessOrFail(t, func() error {
		cm, err := client.Kube().CoreV1().ConfigMaps(ns).Get(context.TODO(), name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if got := cm.Data[constants.TrustDomainsNamespaceConfigMapDataName]; want != "" && got != want {
			return fmt.Errorf("unexpected trust domains %q, want %q", got, want)
		}
		return nil
	}, retry.Timeout(10*time.Second))
}

func TestTrustDomainsRevisionNames(t *testing.T) {
	for _, tc := range []struct {
		revision string
		suffix   string
	}{
		{revision: "", suffix: ""},
		{revision: "default", suffix: ""},
		{revision: "canary", suffix: "-canary"},
	} {
		t.Run(tc.revision, func(t *testing.T) {
			assert.Equal(t, trustDomainsConfigMapName(tc.revision), features.TrustDomainsConfigMapName+tc.suffix)
			assert.Equal(t,
				revisionedTrustDomainsResourceName(leaderelection.TrustDomainsController, tc.revision),
				leaderelection.TrustDomainsController+tc.suffix,
			)
		})
	}
}

func TestTrustDomainsControllerRevisionIsolation(t *testing.T) {
	client := kube.NewFakeClient(&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "foo"}})
	t.Cleanup(client.Shutdown)
	stop := test.NewStop(t)
	defaultWatcher := meshwatcher.NewTestWatcher(&meshconfig.MeshConfig{TrustDomain: "default.local"})
	canaryWatcher := meshwatcher.NewTestWatcher(&meshconfig.MeshConfig{TrustDomain: "canary.local"})
	defaultController := newTrustDomainsController(client, defaultWatcher, trustDomainsConfigMapName("default"))
	canaryController := newTrustDomainsController(client, canaryWatcher, trustDomainsConfigMapName("canary"))
	client.RunAndWait(stop)
	go defaultController.Run(stop)
	go canaryController.Run(stop)

	expectTrustDomainsConfigMapNamed(t, client, "foo", features.TrustDomainsConfigMapName, trustDomainsJSON(t, "default.local"))
	expectTrustDomainsConfigMapNamed(t, client, "foo", features.TrustDomainsConfigMapName+"-canary", trustDomainsJSON(t, "canary.local"))

	canaryWatcher.Set(&meshconfig.MeshConfig{TrustDomain: "canary.local", TrustDomainAliases: []string{"peer.local"}})
	expectTrustDomainsConfigMapNamed(t, client, "foo", features.TrustDomainsConfigMapName+"-canary",
		trustDomainsJSON(t, "canary.local", "peer.local"))

	cm, err := client.Kube().CoreV1().ConfigMaps("foo").Get(context.TODO(), features.TrustDomainsConfigMapName, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, cm.Data, trustDomainsCM(trustDomainsJSON(t, "default.local")))
}
