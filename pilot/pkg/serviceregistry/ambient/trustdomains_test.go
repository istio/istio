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

package ambient

import (
	"context"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	meshconfig "istio.io/api/mesh/v1alpha1"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config/mesh/meshwatcher"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/kube/multicluster"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
)

func TestInvalidRemoteMeshFallsBackToLocal(t *testing.T) {
	client := kube.NewFakeClient()
	t.Cleanup(client.Shutdown)
	stop := test.NewStop(t)
	watcher := meshwatcher.NewTestWatcher(&meshconfig.MeshConfig{TrustDomain: "local.example"})
	builder := testingBuildClientsFromConfig(t)
	mc := multicluster.NewController(multicluster.ControllerOptions{
		Client: client, ClusterID: testC, SystemNamespace: systemNS, MeshConfig: watcher,
		ClientBuilder: func(config []byte, id cluster.ID, overrides ...func(*rest.Config)) (kube.Client, error) {
			remote, err := builder(config, id, overrides...)
			if err != nil {
				return nil, err
			}
			_, err = remote.Kube().CoreV1().ConfigMaps(systemNS).Create(context.Background(), &v1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "istio", Namespace: systemNS},
				Data:       map[string]string{"mesh": "trustDomain: [invalid"},
			}, metav1.CreateOptions{})
			return remote, err
		},
	})
	assert.NoError(t, mc.Run(stop))
	client.RunAndWait(stop)
	_, err := client.Kube().CoreV1().Secrets(secretNamespace).Create(context.Background(),
		makeSecret(secretNamespace, "preexisting-invalid", clusterCredential{"preexisting-invalid-cluster", []byte("fake-config")}), metav1.CreateOptions{})
	assert.NoError(t, err)
	assert.EventuallyEqual(t, mc.HasSynced, true)
	assert.EventuallyEqual(t, func() bool {
		clusters := mc.ListRemoteClusters()
		if len(clusters) != 2 {
			return false
		}
		for _, c := range clusters {
			if c.SyncStatus != "synced" {
				return false
			}
		}
		return true
	}, true)

	localSource := krt.NewStatic(&meshwatcher.MeshConfigResource{MeshConfig: watcher.Mesh()}, true, krt.WithStop(stop))
	configs := buildGlobalTrustDomainCollections(mc, meshwatcher.ConfigAdapter(localSource),
		Options{ClusterID: testC, SystemNamespace: systemNS}, krt.NewOptionsBuilder(stop, "", nil))
	resolved := krt.NewSingleton(func(ctx krt.HandlerContext) *string {
		td := configs.FetchTrustDomain(ctx, "preexisting-invalid-cluster")
		return &td
	}, krt.WithStop(stop))
	assert.EventuallyEqual(t, configs.ClusterTrustDomains.HasSynced, true)
	assert.EventuallyEqual(t, resolved.Get, ptr.Of("local.example"))
}
