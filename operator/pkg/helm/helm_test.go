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

package helm

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/chart/common"
	commonutil "helm.sh/helm/v4/pkg/chart/common/util"
	"helm.sh/helm/v4/pkg/engine"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"istio.io/istio/istioctl/pkg/install/k8sversion"
	"istio.io/istio/manifests"
	"istio.io/istio/operator/pkg/manifest"
	operatortest "istio.io/istio/operator/pkg/test"
	"istio.io/istio/operator/pkg/values"
	tutil "istio.io/istio/pilot/test/util"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/yml"
)

type testCase struct {
	desc        string
	releaseName string
	namespace   string
	chartName   string
	diffSelect  string
	isUpgrade   bool
}

func renderWithOptions(releaseName, namespace, directory string, iop values.Map, isUpgrade bool) ([]manifest.Manifest, error) {
	vals, _ := iop.GetPathMap("spec.values")
	installPackagePath := iop.GetPathString("spec.installPackagePath")
	f := manifests.BuiltinOrDir(installPackagePath)
	path := pathJoin("charts", directory)
	chrt, err := loadChart(f, path)
	if err != nil {
		return nil, fmt.Errorf("load chart: %v", err)
	}

	options := common.ReleaseOptions{
		Name:      releaseName,
		Namespace: namespace,
		IsUpgrade: isUpgrade,
		IsInstall: !isUpgrade,
	}

	caps := *common.DefaultCapabilities
	operatorVersion, _ := common.ParseKubeVersion("1." + strconv.Itoa(k8sversion.MinK8SVersion) + ".0")
	caps.KubeVersion = *operatorVersion

	helmVals, err := commonutil.ToRenderValues(chrt, vals, options, &caps)
	if err != nil {
		return nil, fmt.Errorf("converting values: %v", err)
	}

	files, err := engine.Render(chrt, helmVals)
	if err != nil {
		return nil, err
	}

	keys := make([]string, 0, len(files))
	for k := range files {
		if strings.HasSuffix(k, NotesFileNameSuffix) {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	results := make([]string, 0, len(keys))
	for _, k := range keys {
		results = append(results, yml.SplitString(files[k])...)
	}

	return manifest.Parse(results)
}

func TestRender(t *testing.T) {
	cases := []testCase{
		{
			desc:        "gateway-deployment",
			releaseName: "istio-ingress",
			namespace:   "istio-ingress",
			chartName:   "gateway",
			diffSelect:  "Deployment:*:istio-ingress",
		},
		{
			desc:        "gateway-resource-group-shared",
			releaseName: "istio-ingress",
			namespace:   "istio-ingress",
			chartName:   "gateway",
			diffSelect:  "*:*:*",
		},
		{
			desc:        "gateway-resource-group-workload",
			releaseName: "istio-ingress-us-east-1a",
			namespace:   "istio-ingress",
			chartName:   "gateway",
			diffSelect:  "*:*:*",
		},
		{
			desc:        "gateway-daemonset-update-strategy",
			releaseName: "istio-ingress",
			namespace:   "istio-ingress",
			chartName:   "gateway",
			diffSelect:  "DaemonSet:*:istio-ingress",
		},
		{
			desc:        "gateway-env-var-from",
			releaseName: "istio-ingress",
			namespace:   "istio-ingress",
			chartName:   "gateway",
			diffSelect:  "Deployment:*:istio-ingress",
		},
		{
			desc:        "gateway-additional-containers",
			releaseName: "istio-ingress",
			namespace:   "istio-ingress",
			chartName:   "gateway",
			diffSelect:  "Deployment:*:istio-ingress",
		},
		{
			desc:        "gateway-init-containers",
			releaseName: "istio-ingress",
			namespace:   "istio-ingress",
			chartName:   "gateway",
			diffSelect:  "Deployment:*:istio-ingress",
		},
		{
			desc:        "gateway-service-selector-labels",
			releaseName: "istio-ingress",
			namespace:   "istio-ingress",
			chartName:   "gateway",
			diffSelect:  "Service:*:istio-ingress",
		},
		{
			desc:        "gateway-selector-labels",
			releaseName: "istio-ingress",
			namespace:   "istio-ingress",
			chartName:   "gateway",
			diffSelect:  "Deployment:*:istio-ingress",
		},
		{
			desc:        "gateway-selector-labels-service",
			releaseName: "istio-ingress",
			namespace:   "istio-ingress",
			chartName:   "gateway",
			diffSelect:  "Service:*:istio-ingress",
		},
		{
			desc:        "gateway-selector-labels-override",
			releaseName: "istio-ingress",
			namespace:   "istio-ingress",
			chartName:   "gateway",
			diffSelect:  "Service:*:istio-ingress",
		},
		{
			desc:        "istiod-traffic-distribution",
			releaseName: "istiod",
			namespace:   "istio-system",
			chartName:   "istio-control/istio-discovery",
			diffSelect:  "Service:*:istiod",
		},
		{
			desc:        "istiod-resource-group-shared",
			releaseName: "istio-shared",
			namespace:   "istio-system",
			chartName:   "istio-control/istio-discovery",
			diffSelect: "Deployment:*:*,HorizontalPodAutoscaler:*:*,Service:*:*,PodDisruptionBudget:*:*,ServiceAccount:*:*,Role:*:*,RoleBinding:*:*," +
				"ClusterRole:*,ClusterRoleBinding:*,MutatingWebhookConfiguration:*:*,ValidatingWebhookConfiguration:*:*",
		},
		{
			desc:        "istiod-resource-group-workload",
			releaseName: "istio-us-east-1a",
			namespace:   "istio-system",
			chartName:   "istio-control/istio-discovery",
			diffSelect:  "*:*:*",
		},
		{
			desc:        "istiod-pdb-default",
			releaseName: "istiod",
			namespace:   "istio-system",
			chartName:   "istio-control/istio-discovery",
			diffSelect:  "PodDisruptionBudget:*:istiod",
		},
		{
			desc:        "istiod-pdb-max-unavailable",
			releaseName: "istiod",
			namespace:   "istio-system",
			chartName:   "istio-control/istio-discovery",
			diffSelect:  "PodDisruptionBudget:*:istiod",
		},
		{
			desc:        "istiod-pdb-unhealthy-pod-eviction-policy",
			releaseName: "istiod",
			namespace:   "istio-system",
			chartName:   "istio-control/istio-discovery",
			diffSelect:  "PodDisruptionBudget:*:istiod",
		},
		{
			desc:        "istiod-pdb-2replicas",
			releaseName: "istiod",
			namespace:   "istio-system",
			chartName:   "istio-control/istio-discovery",
			diffSelect:  "PodDisruptionBudget:*:istiod",
		},
		{
			desc:        "istiod-pdb-autoscaleMin2",
			releaseName: "istiod",
			namespace:   "istio-system",
			chartName:   "istio-control/istio-discovery",
			diffSelect:  "PodDisruptionBudget:*:istiod",
		},
		{
			desc:        "gateway-pdb-default",
			releaseName: "istio-ingress",
			namespace:   "istio-ingress",
			chartName:   "gateway",
			diffSelect:  "PodDisruptionBudget:*:istio-ingress",
		},
		{
			desc:        "gateway-pdb-2replicas",
			releaseName: "istio-ingress",
			namespace:   "istio-ingress",
			chartName:   "gateway",
			diffSelect:  "PodDisruptionBudget:*:istio-ingress",
		},
		{
			desc:        "gateway-pdb-autoscaleMin2",
			releaseName: "istio-ingress",
			namespace:   "istio-ingress",
			chartName:   "gateway",
			diffSelect:  "PodDisruptionBudget:*:istio-ingress",
		},
		{
			desc:        "gateway-service-default",
			releaseName: "istio-ingress",
			namespace:   "istio-ingress",
			chartName:   "gateway",
			diffSelect:  "Service:*:istio-ingress",
		},
		{
			desc:        "gateway-network-gateway-default",
			releaseName: "istio-eastwest",
			namespace:   "istio-system",
			chartName:   "gateway",
			diffSelect:  "Service:*:istio-eastwest",
		},
		{
			desc:        "gateway-network-gateway-port-override",
			releaseName: "istio-eastwest",
			namespace:   "istio-system",
			chartName:   "gateway",
			diffSelect:  "Service:*:istio-eastwest",
		},
		{
			desc:        "gateway-network-gateway-networkpolicy",
			releaseName: "istio-eastwest",
			namespace:   "istio-system",
			chartName:   "gateway",
			diffSelect:  "NetworkPolicy:*:istio-eastwest",
		},
		{
			desc:        "gateway-dns-config",
			releaseName: "istio-ingress",
			namespace:   "istio-ingress",
			chartName:   "gateway",
			diffSelect:  "Deployment:*:istio-ingress",
		},
		{
			desc:        "ztunnel-dns-config",
			releaseName: "ztunnel",
			namespace:   "istio-system",
			chartName:   "ztunnel",
			diffSelect:  "DaemonSet:*:ztunnel",
		},
		{
			desc:        "ztunnel-cluster-domain",
			releaseName: "ztunnel",
			namespace:   "istio-system",
			chartName:   "ztunnel",
			diffSelect:  "DaemonSet:*:ztunnel",
		},
		{
			desc:        "ztunnel-cluster-domain-env-override",
			releaseName: "ztunnel",
			namespace:   "istio-system",
			chartName:   "ztunnel",
			diffSelect:  "DaemonSet:*:ztunnel",
		},
		{
			desc:        "ztunnel-cluster-domain-proxy-metadata-override",
			releaseName: "ztunnel",
			namespace:   "istio-system",
			chartName:   "ztunnel",
			diffSelect:  "DaemonSet:*:ztunnel",
		},
		{
			desc:        "ztunnel-digest-tag-variant",
			releaseName: "ztunnel",
			namespace:   "istio-system",
			chartName:   "ztunnel",
			diffSelect:  "DaemonSet:*:ztunnel",
		},
		{
			desc:        "ztunnel-plain-tag-variant",
			releaseName: "ztunnel",
			namespace:   "istio-system",
			chartName:   "ztunnel",
			diffSelect:  "DaemonSet:*:ztunnel",
		},
		{
			desc:        "istiod-webhook-install",
			releaseName: "istiod",
			namespace:   "istio-system",
			chartName:   "istio-control/istio-discovery",
			diffSelect:  "ValidatingWebhookConfiguration:*:istio-validator-istio-system",
		},
		{
			desc:        "istiod-webhook-upgrade",
			releaseName: "istiod",
			namespace:   "istio-system",
			chartName:   "istio-control/istio-discovery",
			diffSelect:  "ValidatingWebhookConfiguration:*:istio-validator-istio-system",
			isUpgrade:   true,
		},
		{
			desc:        "istiod-webhook-failure-policy",
			releaseName: "istiod",
			namespace:   "istio-system",
			chartName:   "istio-control/istio-discovery",
			diffSelect:  "ValidatingWebhookConfiguration:*:istio-validator-istio-system",
		},
		{
			desc:        "istiod-webhook-upgrade-failure-policy",
			releaseName: "istiod",
			namespace:   "istio-system",
			chartName:   "istio-control/istio-discovery",
			diffSelect:  "ValidatingWebhookConfiguration:*:istio-validator-istio-system",
			isUpgrade:   true,
		},
		{
			desc:        "base-webhook-install",
			releaseName: "istio-base",
			namespace:   "istio-system",
			chartName:   "base",
			diffSelect:  "ValidatingWebhookConfiguration:*:istiod-default-validator",
		},
		{
			desc:        "base-webhook-upgrade",
			releaseName: "istio-base",
			namespace:   "istio-system",
			chartName:   "base",
			diffSelect:  "ValidatingWebhookConfiguration:*:istiod-default-validator",
			isUpgrade:   true,
		},
		{
			desc:        "base-webhook-failure-policy",
			releaseName: "istio-base",
			namespace:   "istio-system",
			chartName:   "base",
			diffSelect:  "ValidatingWebhookConfiguration:*:istiod-default-validator",
		},
		{
			desc:        "base-webhook-upgrade-failure-policy",
			releaseName: "istio-base",
			namespace:   "istio-system",
			chartName:   "base",
			diffSelect:  "ValidatingWebhookConfiguration:*:istiod-default-validator",
			isUpgrade:   true,
		},
		{
			desc:        "istiod-webhook-upgrade-ignore",
			releaseName: "istiod",
			namespace:   "istio-system",
			chartName:   "istio-control/istio-discovery",
			diffSelect:  "ValidatingWebhookConfiguration:*:istio-validator-istio-system",
			isUpgrade:   true,
		},
		{
			desc:        "base-webhook-upgrade-ignore",
			releaseName: "istio-base",
			namespace:   "istio-system",
			chartName:   "base",
			diffSelect:  "ValidatingWebhookConfiguration:*:istiod-default-validator",
			isUpgrade:   true,
		},
		{
			desc:        "istiod-webhook-cabundle-policy",
			releaseName: "istiod",
			namespace:   "istio-system",
			chartName:   "istio-control/istio-discovery",
			diffSelect:  "ValidatingWebhookConfiguration:*:istio-validator-istio-system",
		},
		{
			desc:        "base-webhook-cabundle-policy",
			releaseName: "istio-base",
			namespace:   "istio-system",
			chartName:   "base",
			diffSelect:  "ValidatingWebhookConfiguration:*:istiod-default-validator",
		},
		{
			desc:        "default-webhook-failure-policy",
			releaseName: "istiod",
			namespace:   "istio-system",
			chartName:   "default",
			diffSelect:  "ValidatingWebhookConfiguration:*:istiod-default-validator",
		},
		{
			desc:        "default-webhook-upgrade",
			releaseName: "istiod",
			namespace:   "istio-system",
			chartName:   "default",
			diffSelect:  "ValidatingWebhookConfiguration:*:istiod-default-validator",
			isUpgrade:   true,
		},
		{
			desc:        "istiod-waypoint-workload-socket",
			releaseName: "istiod",
			namespace:   "istio-system",
			chartName:   "istio-control/istio-discovery",
			diffSelect:  "ConfigMap:*:istio-sidecar-injector",
		},
	}

	for _, tc := range cases {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			inPath := filepath.Join("testdata", "input", tc.desc+".yaml")
			data, err := os.ReadFile(inPath)
			if err != nil {
				require.NoError(t, err)
			}
			var vals values.Map
			if err := yaml.Unmarshal(data, &vals); err != nil {
				t.Fatalf("error %s: %s", err, inPath)
			}
			m, err := renderWithOptions(tc.releaseName, tc.namespace, tc.chartName, vals, tc.isUpgrade)
			require.NoError(t, err)

			b := strings.Builder{}
			for _, mf := range m {
				b.WriteString(mf.Content)
				b.WriteString("\n---\n") // yaml separator
			}
			got := b.String()
			if len(tc.diffSelect) > 0 {
				got = operatortest.FilterManifest(t, got, tc.diffSelect)
			}

			if len(tc.diffSelect) == 0 {
				t.Skip("skipping test that has no diff select")
			}

			outPath := filepath.Join("testdata", "output", tc.desc+".golden.yaml")
			tutil.RefreshGoldenFile(t, []byte(got), outPath)

			want := string(tutil.ReadFile(t, outPath))
			if got != want {
				t.Fatal(cmp.Diff(got, want))
			}
		})
	}
}

func renderObject(t *testing.T, chart, kind, name string, spec values.Map, out any) {
	t.Helper()
	manifests, err := renderWithOptions("istio", "istio-system", chart, values.Map{"spec": values.Map{"values": spec}}, false)
	assert.NoError(t, err)
	for _, m := range manifests {
		if m.GetKind() == kind && m.GetName() == name {
			assert.NoError(t, yaml.Unmarshal([]byte(m.Content), out))
			return
		}
	}
	t.Fatalf("%s/%s not rendered", kind, name)
}

func TestInjectorValuesCRLConfigMapName(t *testing.T) {
	cm := &corev1.ConfigMap{}
	renderObject(t, "istio-control/istio-discovery", "ConfigMap", "istio-sidecar-injector",
		values.Map{"pilot": values.Map{"crlConfigMapName": "mesh-ca-crl"}}, cm)

	injected := values.Map{}
	assert.NoError(t, yaml.Unmarshal([]byte(cm.Data["values"]), &injected))
	assert.Equal(t, injected.GetPathString("pilot.crlConfigMapName"), "mesh-ca-crl")
}

func TestZtunnelCRLConfigMapName(t *testing.T) {
	cases := []struct {
		name   string
		values values.Map
		want   string
	}{
		{name: "default", values: values.Map{}, want: "istio-ca-crl"},
		{name: "custom", values: values.Map{"peerCaCrl": values.Map{"configMapName": "mesh-ca-crl"}}, want: "mesh-ca-crl"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ds := &appsv1.DaemonSet{}
			renderObject(t, "ztunnel", "DaemonSet", "ztunnel", tc.values, ds)

			got := ""
			for _, v := range ds.Spec.Template.Spec.Volumes {
				if v.Name == "crl-volume" {
					got = v.ConfigMap.Name
				}
			}
			assert.Equal(t, got, tc.want)
		})
	}
}
