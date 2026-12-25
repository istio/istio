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

package gatewaycommon

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.uber.org/atomic"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubeVersion "k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	k8s "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"

	"istio.io/api/annotation"
	"istio.io/api/label"
	istioio_networking_v1beta1 "istio.io/api/networking/v1beta1"
	istio_type_v1beta1 "istio.io/api/type/v1beta1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/test/util"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/mesh"
	"istio.io/istio/pkg/config/mesh/meshwatcher"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/schema/gvr"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/kube/inject"
	"istio.io/istio/pkg/kube/kclient"
	"istio.io/istio/pkg/kube/kclient/clienttest"
	"istio.io/istio/pkg/kube/kubetypes"
	istiolog "istio.io/istio/pkg/log"
	"istio.io/istio/pkg/ptr"
	"istio.io/istio/pkg/revisions"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/env"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/file"
	"istio.io/istio/pkg/test/util/retry"
)

var (
	copyLabelsAnnotationsEnabled  = true
	copyLabelsAnnotationsDisabled = false

	timestampRegex = regexp.MustCompile(`lastTransitionTime:.*`)
)

func init() {
	features.EnableAlphaGatewayAPI = true
	features.EnableAmbientWaypoints = true
	features.EnableAmbientMultiNetwork = true
	features.EnableAgentgateway = true
	// Recompute with ambient and agw enabled
	ClassInfos = GetClassInfos()
	BuiltinGatewayClasses = GetAllClasses()
}

func TestConfigureIstioGateway(t *testing.T) {
	discoveryNamespacesFilter := buildFilter("default")
	defaultNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	customClass := &k8s.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: "custom",
		},
		Spec: k8s.GatewayClassSpec{
			ControllerName: k8s.GatewayController(features.ManagedGatewayController),
		},
	}
	upgradeDeployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-upgrade",
			Namespace: "default",
			Labels: map[string]string{
				"gateway.istio.io/managed": "istio.io-mesh-controller",
				"istio.io/gateway-name":    "test-upgrade",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"gateway.networking.k8s.io/gateway-name": "test-upgrade",
					"istio.io/gateway-name":                  "test-upgrade",
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"gateway.istio.io/managed":               "istio.io-mesh-controller",
						"gateway.networking.k8s.io/gateway-name": "test-upgrade",
						"istio.io/gateway-name":                  "test-upgrade",
						"istio.io/dataplane-mode":                "none",
						"service.istio.io/canonical-name":        "test-upgrade",
						"service.istio.io/canonical-revision":    "latest",
						"sidecar.istio.io/inject":                "false",
						"topology.istio.io/network":              "network-1",
					},
				},
			},
		},
	}

	defaultObjects := []runtime.Object{defaultNamespace}
	store := model.NewFakeStore()
	if _, err := store.Create(config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.ProxyConfig,
			Name:             "test",
			Namespace:        "default",
		},
		Spec: &istioio_networking_v1beta1.ProxyConfig{
			Selector: &istio_type_v1beta1.WorkloadSelector{
				MatchLabels: map[string]string{
					label.IoK8sNetworkingGatewayGatewayName.Name: "default",
				},
			},
			Image: &istioio_networking_v1beta1.ProxyImage{
				ImageType: "distroless",
			},
		},
	}); err != nil {
		t.Fatalf("failed to create ProxyConfigs: %s", err)
	}
	proxyConfig := model.GetProxyConfigs(store, mesh.DefaultMeshConfig())
	tests := []struct {
		name                     string
		gw                       k8s.Gateway
		objects                  []runtime.Object
		pcs                      *model.ProxyConfigs
		values                   string
		discoveryNamespaceFilter kubetypes.DynamicObjectFilter
		ignore                   bool
		copyLabelsAnnotations    *bool
		enableQUICListeners      bool
	}{
		{
			name: "simple",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "default",
					Namespace:   "default",
					Labels:      map[string]string{"should": "see"},
					Annotations: map[string]string{"should": "see"},
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
				},
			},
			objects:                  defaultObjects,
			discoveryNamespaceFilter: discoveryNamespacesFilter,
		},
		{
			name: "simple",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "default",
					Namespace: "default",
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
				},
			},
			objects:                  defaultObjects,
			discoveryNamespaceFilter: buildFilter("not-default"),
			ignore:                   true,
		},
		{
			name: "manual-sa",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "default",
					Namespace:   "default",
					Annotations: map[string]string{annotation.GatewayServiceAccount.Name: "custom-sa"},
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
				},
			},
			objects:                  defaultObjects,
			discoveryNamespaceFilter: discoveryNamespacesFilter,
		},
		{
			name: "manual-ip",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "default",
					Namespace:   "default",
					Annotations: map[string]string{annotation.GatewayNameOverride.Name: "default"},
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					Addresses: []k8s.GatewaySpecAddress{{
						Type:  func() *k8s.AddressType { x := k8s.IPAddressType; return &x }(),
						Value: "1.2.3.4",
					}},
				},
			},
			objects:                  defaultObjects,
			discoveryNamespaceFilter: discoveryNamespacesFilter,
		},
		{
			name: "cluster-ip",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "default",
					Namespace: "default",
					Annotations: map[string]string{
						"networking.istio.io/service-type":  string(corev1.ServiceTypeClusterIP),
						annotation.GatewayNameOverride.Name: "default",
					},
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					Listeners: []k8s.Listener{{
						Name:     "http",
						Port:     k8s.PortNumber(80),
						Protocol: k8s.HTTPProtocolType,
					}},
				},
			},
			objects:                  defaultObjects,
			discoveryNamespaceFilter: discoveryNamespacesFilter,
		},
		{
			name: "multinetwork",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "default",
					Namespace:   "default",
					Labels:      map[string]string{label.TopologyNetwork.Name: "network-1"},
					Annotations: map[string]string{annotation.GatewayNameOverride.Name: "default"},
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					Listeners: []k8s.Listener{{
						Name:     "http",
						Port:     k8s.PortNumber(80),
						Protocol: k8s.HTTPProtocolType,
					}},
				},
			},
			objects:                  defaultObjects,
			discoveryNamespaceFilter: discoveryNamespacesFilter,
		},
		{
			name: "quic-disabled",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "default",
					Namespace: "default",
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					Listeners: []k8s.Listener{{
						Name:     "https",
						Port:     k8s.PortNumber(443),
						Protocol: k8s.HTTPSProtocolType,
					}},
				},
			},
			objects:                  defaultObjects,
			discoveryNamespaceFilter: discoveryNamespacesFilter,
		},
		{
			name: "quic-enabled",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "default",
					Namespace: "default",
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					Listeners: []k8s.Listener{{
						Name:     "https",
						Port:     k8s.PortNumber(443),
						Protocol: k8s.HTTPSProtocolType,
					}},
				},
			},
			objects:                  defaultObjects,
			discoveryNamespaceFilter: discoveryNamespacesFilter,
			enableQUICListeners:      true,
		},
		{
			name: "waypoint",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "namespace",
					Namespace: "default",
					Labels: map[string]string{
						label.TopologyNetwork.Name: "network-1", // explicitly set network won't be overwritten
					},
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: constants.WaypointGatewayClassName,
					Listeners: []k8s.Listener{{
						Name:     "mesh",
						Port:     k8s.PortNumber(15008),
						Protocol: "ALL",
					}},
				},
			},
			objects: defaultObjects,
			values: `global:
  hub: test
  tag: test
  network: network-2`,
		},
		{
			name: "waypoint-resources-null",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "namespace",
					Namespace: "default",
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: constants.WaypointGatewayClassName,
					Listeners: []k8s.Listener{{
						Name:     "mesh",
						Port:     k8s.PortNumber(15008),
						Protocol: "ALL",
					}},
				},
			},
			objects: defaultObjects,
			values: `global:
  waypoint:
    resources:
      limits:
        cpu: null
        memory: 500Mi
      requests:
        cpu: null
        memory: 150Mi`,
		},
		{
			name: "agentgateway-waypoint",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "namespace",
					Namespace: "default",
					Labels: map[string]string{
						label.TopologyNetwork.Name: "network-1", // explicitly set network won't be overwritten
					},
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: constants.AgentgatewayWaypointClassName,
					Listeners: []k8s.Listener{{
						Name:     "mesh",
						Port:     k8s.PortNumber(15008),
						Protocol: "ALL",
					}},
				},
			},
			objects: defaultObjects,
			values: `global:
  hub: test
  tag: test
  network: network-2`,
		},
		{
			name: "agentgateway-waypoint-resources-null",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "namespace",
					Namespace: "default",
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: constants.AgentgatewayWaypointClassName,
					Listeners: []k8s.Listener{{
						Name:     "mesh",
						Port:     k8s.PortNumber(15008),
						Protocol: "ALL",
					}},
				},
			},
			objects: defaultObjects,
			values: `global:
  waypoint:
    resources:
      limits:
        cpu: null
        memory: 500Mi
      requests:
        cpu: null
        memory: 150Mi`,
		},
		{
			name: "agentgateway",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "namespace",
					Namespace: "default",
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: constants.AgentgatewayClassName,
					Listeners: []k8s.Listener{{
						Name:     "http",
						Port:     k8s.PortNumber(80),
						Protocol: k8s.HTTPProtocolType,
					}},
				},
			},
			objects: defaultObjects,
		},
		{
			name: "agentgateway-resources-null",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "namespace",
					Namespace: "default",
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: constants.AgentgatewayClassName,
					Listeners: []k8s.Listener{{
						Name:     "http",
						Port:     k8s.PortNumber(80),
						Protocol: k8s.HTTPProtocolType,
					}},
				},
			},
			objects: defaultObjects,
			values: `global:
  proxy:
    resources:
      limits:
        cpu: null
        memory: 500Mi
      requests:
        cpu: null
        memory: 150Mi`,
		},
		{
			name: "kube-gateway-resources-null",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "default",
					Namespace: "default",
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
				},
			},
			objects: defaultObjects,
			values: `global:
  proxy:
    resources:
      limits:
        cpu: null
        memory: 500Mi
      requests:
        cpu: null
        memory: 150Mi`,
		},
		{
			name: "waypoint-no-network-label",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "namespace",
					Namespace: "default",
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: constants.WaypointGatewayClassName,
					Listeners: []k8s.Listener{{
						Name:     "mesh",
						Port:     k8s.PortNumber(15008),
						Protocol: "ALL",
					}},
				},
			},
			objects: defaultObjects,
			values: `global:
  hub: test
  tag: test
  network: network-1`,
		},
		{
			name: "istio-east-west",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "eastwestgateway",
					Namespace: "istio-system",
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: constants.EastWestGatewayClassName,
					Listeners: []k8s.Listener{{
						Name:     "mesh",
						Port:     k8s.PortNumber(15008),
						Protocol: "ALL",
						TLS: &k8s.ListenerTLSConfig{
							Mode: ptr.Of(k8s.TLSModeTerminate),
							Options: map[k8s.AnnotationKey]k8s.AnnotationValue{
								GatewayTLSTerminateModeKey: "ISTIO_MUTUAL",
							},
						},
					}},
				},
			},
			objects: defaultObjects,
			values: `global:
  hub: test
  tag: test
  network: network-1`,
		},
		{
			name: "proxy-config-crd",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "default",
					Namespace: "default",
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
				},
			},
			objects: defaultObjects,
			pcs:     proxyConfig,
		},
		{
			name: "custom-class",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "default",
					Namespace: "default",
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(customClass.Name),
				},
			},
			objects: defaultObjects,
		},
		{
			name: "infrastructure-labels-annotations",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "default",
					Namespace:   "default",
					Labels:      map[string]string{"should-not": "see"},
					Annotations: map[string]string{"should-not": "see"},
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					Infrastructure: &k8s.GatewayInfrastructure{
						Labels:      map[k8s.LabelKey]k8s.LabelValue{"foo": "bar", "gateway.networking.k8s.io/ignore": "true"},
						Annotations: map[k8s.AnnotationKey]k8s.AnnotationValue{"fizz": "buzz", "gateway.networking.k8s.io/ignore": "true"},
					},
				},
			},
			objects: defaultObjects,
		},
		{
			name: "kube-gateway-ambient-redirect",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "default",
					Namespace: "default",
					// TODO why are we setting this on gateways?
					Labels: map[string]string{
						label.IoIstioDataplaneMode.Name: constants.DataplaneModeAmbient,
					},
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
				},
			},
			objects: defaultObjects,
		},
		{
			name: "kube-gateway-ambient-redirect-infra",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "default",
					Namespace: "default",
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					Infrastructure: &k8s.GatewayInfrastructure{
						Labels: map[k8s.LabelKey]k8s.LabelValue{
							k8s.LabelKey(label.IoIstioDataplaneMode.Name): constants.DataplaneModeAmbient,
						},
					},
				},
			},
			objects: defaultObjects,
		},
		{
			name: "istio-upgrade-to-1.24",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-upgrade",
					Namespace: "default",
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: constants.WaypointGatewayClassName,
					Listeners: []k8s.Listener{{
						Name:     "mesh",
						Port:     k8s.PortNumber(15008),
						Protocol: "ALL",
					}},
				},
			},
			objects: defaultObjects,
			values: `global:
  hub: test
  tag: test
  network: network-1`,
		},
		{
			name: "customizations",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "namespace",
					Namespace: "default",
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					Infrastructure: &k8s.GatewayInfrastructure{
						Labels: map[k8s.LabelKey]k8s.LabelValue{"foo": "bar"},
						ParametersRef: &k8s.LocalParametersReference{
							Group: "",
							Kind:  "ConfigMap",
							Name:  "gw-options",
						},
					},
				},
			},
			objects: append(slices.Clone(defaultObjects), &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "gw-options", Namespace: "default"},
				Data: map[string]string{
					"podDisruptionBudget": `
spec:
  minAvailable: 1`,
					"horizontalPodAutoscaler": `
spec:
  minReplicas: 2
  maxReplicas: 2`,
					"deployment": `
metadata:
  annotations:
    cm-annotation: cm-annotation-value
spec:
  replicas: 4
  template:
    spec:
      containers:
      - name: istio-proxy
        resources:
          requests:
            cpu: 222m`,
				},
			}),
			values: ``,
		},
		{
			name: "illegal_customizations",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "namespace",
					Namespace: "default",
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					Infrastructure: &k8s.GatewayInfrastructure{
						Labels: map[k8s.LabelKey]k8s.LabelValue{"foo": "bar"},
						ParametersRef: &k8s.LocalParametersReference{
							Group: "",
							Kind:  "ConfigMap",
							Name:  "gw-options",
						},
					},
				},
			},
			objects: append(slices.Clone(defaultObjects), &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "gw-options", Namespace: "default"},
				Data: map[string]string{
					"deployment": `
metadata:
  name: not-allowed`,
				},
			}),
			values: ``,
		},
		{
			name: "copy-labels-annotations-disabled-infra-set",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "default",
					Namespace:   "default",
					Labels:      map[string]string{"should-not": "see"},
					Annotations: map[string]string{"should-not": "see"},
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					Infrastructure: &k8s.GatewayInfrastructure{
						Labels:      map[k8s.LabelKey]k8s.LabelValue{"should": "see-infra-label"},
						Annotations: map[k8s.AnnotationKey]k8s.AnnotationValue{"should": "see-infra-annotation"},
					},
				},
			},
			objects:               defaultObjects,
			copyLabelsAnnotations: &copyLabelsAnnotationsDisabled,
		},
		{
			name: "copy-labels-annotations-disabled-infra-nil",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "default",
					Namespace:   "default",
					Labels:      map[string]string{"should-not": "see"},
					Annotations: map[string]string{"should-not": "see"},
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
				},
			},
			objects:               defaultObjects,
			copyLabelsAnnotations: &copyLabelsAnnotationsDisabled,
		},
		{
			name: "copy-labels-annotations-enabled-infra-nil",
			gw: k8s.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "default",
					Namespace:   "default",
					Labels:      map[string]string{"should": "see"},
					Annotations: map[string]string{"should": "see"},
				},
				Spec: k8s.GatewaySpec{
					GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
				},
			},
			objects:               defaultObjects,
			copyLabelsAnnotations: &copyLabelsAnnotationsEnabled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.copyLabelsAnnotations != nil {
				test.SetForTest(t, &features.EnableGatewayAPICopyLabelsAnnotations, *tt.copyLabelsAnnotations)
			}
			if tt.enableQUICListeners {
				test.SetForTest(t, &features.EnableQUICListeners, tt.enableQUICListeners)
			}
			buf := &bytes.Buffer{}
			client := kube.NewFakeClient(tt.objects...)
			kube.SetObjectFilter(client, tt.discoveryNamespaceFilter)
			client.Kube().Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &kubeVersion.Info{Major: "1", Minor: "28"}
			kclient.NewWriteClient[*k8s.GatewayClass](client).Create(customClass)
			kclient.NewWriteClient[*k8s.Gateway](client).Create(tt.gw.DeepCopy())
			kclient.NewWriteClient[*appsv1.Deployment](client).Create(upgradeDeployment)
			stop := test.NewStop(t)
			env := newTestEnv()
			env.PushContext().ProxyConfigs = tt.pcs
			env.PushContext().InitDone.Store(true)
			tw := revisions.NewTagWatcher(client, "", "istio-system")
			go tw.Run(stop)
			d := NewDeploymentController(client, cluster.ID(features.ClusterName), env, testInjectionConfig(t, tt.values), func(fn func()) {
			}, tw, "", "")
			d.patcher = func(gvr schema.GroupVersionResource, name string, namespace string, data []byte, subresources ...string) error {
				b, err := yaml.JSONToYAML(data)
				if err != nil {
					return err
				}
				buf.Write(b)
				buf.WriteString("---\n")
				return nil
			}
			client.RunAndWait(stop)
			go d.Run(stop)
			kube.WaitForCacheSync("test", stop, d.queue.HasSynced)

			if tt.ignore {
				assert.Equal(t, buf.String(), "")
			} else {
				resp := timestampRegex.ReplaceAll(buf.Bytes(), []byte("lastTransitionTime: fake"))
				testdataDir := filepath.Join("testdata", "deployment")
				if util.Refresh() {
					if err := os.WriteFile(filepath.Join(testdataDir, tt.name+".yaml"), resp, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				util.CompareContent(t, resp, filepath.Join(testdataDir, tt.name+".yaml"))
			}
			// ensure we didn't mutate the object
			if !tt.ignore {
				assert.Equal(t, d.gateways.Get(tt.gw.Name, tt.gw.Namespace), &tt.gw)
			}
		})
	}
}

func TestMeshGatewayReconciliation(t *testing.T) {
	c := kube.NewFakeClient(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "default",
		},
	})
	tw := revisions.NewTagWatcher(c, "default", "istio-system")

	// not using the new helper becase
	// we need to explicitly modify this
	// later in the thread
	env := model.NewEnvironment()
	m := mesh.DefaultMeshConfig()
	watch := meshwatcher.NewTestWatcher(m)
	env.Watcher = watch
	d := NewDeploymentController(c, "", env, testInjectionConfig(t, ""), func(fn func()) {}, tw, "", "")

	reconciles := atomic.NewInt32(0)
	wantReconcile := int32(0)
	expectReconciled := func() {
		t.Helper()
		wantReconcile++
		assert.EventuallyEqual(t, reconciles.Load, wantReconcile, retry.Timeout(time.Second*5), retry.Message("no reconciliation"))
	}

	writes := make(chan string, 2)
	d.patcher = func(g schema.GroupVersionResource, name string, namespace string, data []byte, subresources ...string) error {
		if g == gvr.Service {
			reconciles.Inc()
		}
		if g == gvr.KubernetesGateway {
			b, err := yaml.JSONToYAML(data)
			if err != nil {
				return err
			}
			writes <- string(b)
		}
		return nil
	}

	stop := test.NewStop(t)
	gws := clienttest.Wrap(t, d.gateways)
	env.PushContext().InitDone.Store(true)
	go tw.Run(stop)
	go d.Run(stop)
	c.RunAndWait(stop)
	kube.WaitForCacheSync("test", stop, d.queue.HasSynced)

	// create the initial gateway for the deployment controller
	// to reconcile when the meshconfig changes
	defaultGateway := &k8s.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gw",
			Namespace: "default",
		},
		Spec: k8s.GatewaySpec{
			GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
		},
	}
	gws.Create(defaultGateway)
	assert.Equal(t, assert.ChannelHasItem(t, writes), buildPatch())
	expectReconciled()
	assert.ChannelIsEmpty(t, writes)

	// modify the meshconfig to trigger a reprocess of the gateways
	m.DefaultConfig.Image = &istioio_networking_v1beta1.ProxyImage{ImageType: "distroless"}
	watch.Set(m)

	// confirm the gateway is reconciled
	assert.ChannelHasItem(t, writes)
	expectReconciled()
	assert.ChannelIsEmpty(t, writes)
}

func buildFilter(allowedNamespace string) kubetypes.DynamicObjectFilter {
	return kubetypes.NewStaticObjectFilter(func(obj any) bool {
		if ns, ok := obj.(string); ok {
			return ns == allowedNamespace
		}
		object := controllers.ExtractObject(obj)
		if object == nil {
			return false
		}
		ns := object.GetNamespace()
		if _, ok := object.(*corev1.Namespace); ok {
			ns = object.GetName()
		}
		return ns == allowedNamespace
	})
}

func TestVersionManagement(t *testing.T) {
	log.SetOutputLevel(istiolog.DebugLevel)
	writes := make(chan string, 10)
	c := kube.NewFakeClient(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "default",
		},
	})
	tw := revisions.NewTagWatcher(c, "default", "istio-system")
	env := newTestEnv()
	d := NewDeploymentController(c, "", env, testInjectionConfig(t, ""), func(fn func()) {}, tw, "", "")
	reconciles := atomic.NewInt32(0)
	wantReconcile := int32(0)
	expectReconciled := func() {
		t.Helper()
		wantReconcile++
		assert.EventuallyEqual(t, reconciles.Load, wantReconcile, retry.Timeout(time.Second*5), retry.Message("no reconciliation"))
	}

	d.patcher = func(g schema.GroupVersionResource, name string, namespace string, data []byte, subresources ...string) error {
		if g == gvr.Service {
			reconciles.Inc()
		}
		if g == gvr.KubernetesGateway {
			b, err := yaml.JSONToYAML(data)
			if err != nil {
				return err
			}
			writes <- string(b)
		}
		return nil
	}
	stop := test.NewStop(t)
	gws := clienttest.Wrap(t, d.gateways)
	env.PushContext().InitDone.Store(true)
	go tw.Run(stop)
	go d.Run(stop)
	c.RunAndWait(stop)
	kube.WaitForCacheSync("test", stop, d.queue.HasSynced)
	// Create a gateway, we should mark our ownership
	defaultGateway := &k8s.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gw",
			Namespace: "default",
		},
		Spec: k8s.GatewaySpec{
			GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
		},
	}
	gws.Create(defaultGateway)
	assert.Equal(t, assert.ChannelHasItem(t, writes), buildPatch())
	expectReconciled()
	assert.ChannelIsEmpty(t, writes)
	// Test fake doesn't actual do Apply, so manually do this
	defaultGateway.Annotations = map[string]string{ControllerVersionAnnotation: fmt.Sprint(ControllerVersion)}
	gws.Update(defaultGateway)
	expectReconciled()
	// We shouldn't write in response to our write.
	assert.ChannelIsEmpty(t, writes)

	defaultGateway.Annotations["foo"] = "bar"
	gws.Update(defaultGateway)
	expectReconciled()
	// We should not be updating the version, its already set. Setting it introduces a possible race condition
	// since we use SSA so there is no conflict checks.
	assert.ChannelIsEmpty(t, writes)

	// Somehow the annotation is removed - it should be added back
	defaultGateway.Annotations = map[string]string{}
	gws.Update(defaultGateway)
	expectReconciled()
	assert.Equal(t, assert.ChannelHasItem(t, writes), buildPatch())
	assert.ChannelIsEmpty(t, writes)
	// Test fake doesn't actual do Apply, so manually do this
	defaultGateway.Annotations = map[string]string{ControllerVersionAnnotation: fmt.Sprint(ControllerVersion)}
	gws.Update(defaultGateway)
	expectReconciled()
	// We shouldn't write in response to our write.
	assert.ChannelIsEmpty(t, writes)

	// Somehow the annotation is set to an older version - it should be added back
	defaultGateway.Annotations = map[string]string{ControllerVersionAnnotation: fmt.Sprint(1)}
	gws.Update(defaultGateway)
	expectReconciled()
	assert.Equal(t, assert.ChannelHasItem(t, writes), buildPatch())
	assert.ChannelIsEmpty(t, writes)
	// Test fake doesn't actual do Apply, so manually do this
	defaultGateway.Annotations = map[string]string{ControllerVersionAnnotation: fmt.Sprint(ControllerVersion)}
	gws.Update(defaultGateway)
	expectReconciled()
	// We shouldn't write in response to our write.
	assert.ChannelIsEmpty(t, writes)

	// Somehow the annotation is set to an new version - we should do nothing
	defaultGateway.Annotations = map[string]string{ControllerVersionAnnotation: fmt.Sprint(10)}
	gws.Update(defaultGateway)
	assert.ChannelIsEmpty(t, writes)
	// Do not expect reconcile
	assert.Equal(t, reconciles.Load(), wantReconcile)
}

func TestHandlerEnqueueFunction(t *testing.T) {
	defaultNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	defaultGatewayClass := &k8s.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: features.GatewayAPIDefaultGatewayClass,
		},
		Spec: k8s.GatewayClassSpec{
			ControllerName: k8s.GatewayController(features.ManagedGatewayController),
		},
	}

	defaultObjects := []runtime.Object{defaultNamespace, defaultGatewayClass}
	discoveryNamespaceFilter := buildFilter(defaultNamespace.GetName())

	tests := []struct {
		name       string
		event      controllers.Event
		reconciles int32
		objects    []runtime.Object
	}{
		{
			name: "add event",
			event: controllers.Event{
				Event: controllers.EventAdd,
				New: &k8s.Gateway{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "new-add",
						Namespace:   defaultNamespace.GetName(),
						Labels:      map[string]string{"should": "see"},
						Annotations: map[string]string{"should": "see"},
					},
					Spec: k8s.GatewaySpec{
						GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					},
				},
			},
			reconciles: int32(1),
			objects:    defaultObjects,
		},
		{
			name: "delete event",
			event: controllers.Event{
				Event: controllers.EventDelete,
				Old: &k8s.Gateway{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "old-delete",
						Namespace:   defaultNamespace.GetName(),
						Labels:      map[string]string{"should": "see"},
						Annotations: map[string]string{"should": "see"},
					},
					Spec: k8s.GatewaySpec{
						GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					},
				},
			},
			reconciles: int32(1),
			objects:    defaultObjects,
		},
		{
			name: "update event change annotation",
			event: controllers.Event{
				Event: controllers.EventUpdate,
				New: &k8s.Gateway{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "update-1",
						Namespace:   defaultNamespace.GetName(),
						Labels:      map[string]string{"should": "see"},
						Annotations: map[string]string{"should": "see-new"},
					},
					Spec: k8s.GatewaySpec{
						GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					},
					Status: k8s.GatewayStatus{
						Listeners: []k8s.ListenerStatus{
							{
								AttachedRoutes: 100,
							},
						},
					},
				},
				Old: &k8s.Gateway{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "update-1",
						Namespace:   defaultNamespace.GetName(),
						Labels:      map[string]string{"should": "see"},
						Annotations: map[string]string{"should": "see"},
					},
					Spec: k8s.GatewaySpec{
						GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					},
					Status: k8s.GatewayStatus{
						Listeners: []k8s.ListenerStatus{
							{
								AttachedRoutes: 1,
							},
						},
					},
				},
			},
			reconciles: int32(1),
			objects:    defaultObjects,
		},
		{
			name: "update event change label",
			event: controllers.Event{
				Event: controllers.EventUpdate,
				New: &k8s.Gateway{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "update-2",
						Namespace:   defaultNamespace.GetName(),
						Labels:      map[string]string{"should": "see-new"},
						Annotations: map[string]string{"should": "see"},
					},
					Spec: k8s.GatewaySpec{
						GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					},
					Status: k8s.GatewayStatus{
						Listeners: []k8s.ListenerStatus{
							{
								AttachedRoutes: 100,
							},
						},
					},
				},
				Old: &k8s.Gateway{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "update-2",
						Namespace:   defaultNamespace.GetName(),
						Labels:      map[string]string{"should": "see"},
						Annotations: map[string]string{"should": "see"},
					},
					Spec: k8s.GatewaySpec{
						GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					},
					Status: k8s.GatewayStatus{
						Listeners: []k8s.ListenerStatus{
							{
								AttachedRoutes: 1,
							},
						},
					},
				},
			},
			reconciles: int32(1),
			objects:    defaultObjects,
		},
		{
			name: "update event change gateway spec",
			event: controllers.Event{
				Event: controllers.EventUpdate,
				New: &k8s.Gateway{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "update-3",
						Namespace:   defaultNamespace.GetName(),
						Labels:      map[string]string{"should": "see"},
						Annotations: map[string]string{"should": "see"},
						Generation:  1,
					},
					Spec: k8s.GatewaySpec{
						GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					},
					Status: k8s.GatewayStatus{
						Listeners: []k8s.ListenerStatus{
							{
								AttachedRoutes: 100,
							},
						},
					},
				},
				Old: &k8s.Gateway{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "update-3",
						Namespace:   defaultNamespace.GetName(),
						Labels:      map[string]string{"should": "see"},
						Annotations: map[string]string{"should": "see"},
						Generation:  0,
					},
					Spec: k8s.GatewaySpec{
						GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					},
					Status: k8s.GatewayStatus{
						Listeners: []k8s.ListenerStatus{
							{
								AttachedRoutes: 1,
							},
						},
					},
				},
			},
			reconciles: int32(1),
			objects:    defaultObjects,
		},
		{
			name: "update event no change gateway spec",
			event: controllers.Event{
				Event: controllers.EventUpdate,
				New: &k8s.Gateway{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "update-4",
						Namespace:   defaultNamespace.GetName(),
						Labels:      map[string]string{"should": "see"},
						Annotations: map[string]string{"should": "see"},
						Generation:  0,
					},
					Spec: k8s.GatewaySpec{
						GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					},
					Status: k8s.GatewayStatus{
						Listeners: []k8s.ListenerStatus{
							{
								AttachedRoutes: 100,
							},
						},
					},
				},
				Old: &k8s.Gateway{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "update-4",
						Namespace:   defaultNamespace.GetName(),
						Labels:      map[string]string{"should": "see"},
						Annotations: map[string]string{"should": "see"},
						Generation:  0,
					},
					Spec: k8s.GatewaySpec{
						GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
					},
					Status: k8s.GatewayStatus{
						Listeners: []k8s.ListenerStatus{
							{
								AttachedRoutes: 1,
							},
						},
					},
				},
			},
			reconciles: int32(0),
			objects:    defaultObjects,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reconciles := atomic.NewInt32(0)
			reconcileDone := make(chan struct{}, 1) // Channel to signal reconciliation completion

			dummyReconcile := func(types.NamespacedName) error {
				reconciles.Inc()
				// Signal that reconciliation is complete
				select {
				case reconcileDone <- struct{}{}:
				default:
				}
				return nil
			}

			dummyWebHookInjectFn := func() inject.WebhookConfig {
				return inject.WebhookConfig{}
			}
			stop := test.NewStop(t)

			// Don't include the old object in initial objects - we'll create it during the test
			client := kube.NewFakeClient(tt.objects...)
			kube.SetObjectFilter(client, discoveryNamespaceFilter)
			client.Kube().Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &kubeVersion.Info{Major: "1", Minor: "28"}

			tw := revisions.NewTagWatcher(client, "", "istio-system")
			env := newTestEnv()
			go tw.Run(stop)

			d := NewDeploymentController(client, cluster.ID(features.ClusterName), env, dummyWebHookInjectFn, func(fn func()) {
			}, tw, "", "")
			d.queue.ShutDownEarly()
			client.RunAndWait(stop)
			d.queue = controllers.NewQueue("fake gateway queue",
				controllers.WithReconciler(dummyReconcile))
			go d.queue.Run(stop)
			kube.WaitForCacheSync("test", stop, d.queue.HasSynced, d.gateways.HasSynced, tw.HasSynced)

			switch tt.event.Event {
			case controllers.EventAdd:
				gw := tt.event.New.(*k8s.Gateway)
				kclient.NewWriteClient[*k8s.Gateway](client).Create(gw.DeepCopy())
			case controllers.EventDelete:
				// For delete events, first create the gateway, then delete it
				gw := tt.event.Old.(*k8s.Gateway)
				kclient.NewWriteClient[*k8s.Gateway](client).Create(gw.DeepCopy())
				kube.WaitForCacheSync("test", stop, d.queue.HasSynced)
				// Wait for the create event reconciliation to complete
				<-reconcileDone
				// Reset counter after create, so we only count the delete event
				reconciles.Store(0)
				kclient.NewWriteClient[*k8s.Gateway](client).Delete(gw.Name, gw.Namespace)
			case controllers.EventUpdate:
				// For update events, first create the old gateway, then update it
				newGw := tt.event.New.(*k8s.Gateway)
				oldGw := tt.event.Old.(*k8s.Gateway)
				kclient.NewWriteClient[*k8s.Gateway](client).Create(oldGw.DeepCopy())
				kube.WaitForCacheSync("test", stop, d.queue.HasSynced)
				// Wait for the create event reconciliation to complete
				<-reconcileDone
				// Reset counter after create, so we only count the update event
				reconciles.Store(0)
				kclient.NewWriteClient[*k8s.Gateway](client).Update(newGw.DeepCopy())
			}
			kube.WaitForCacheSync("test", stop, d.queue.HasSynced)

			// Tie the assertion to the in-band reconcile signal rather than a
			// wall-clock retry. EventuallyEqual depended on a 5s budget for the
			// reconcile worker to drain the queue, which is racy on slower
			// runners. For non-zero cases, block on reconcileDone (the same
			// channel the prep-Create/Delete already uses above) then check
			// the count once. For zero cases, use Consistently to confirm no
			// spurious reconcile is enqueued.
			if tt.reconciles == 0 {
				assert.Consistently(t, reconciles.Load, int32(0))
			} else {
				<-reconcileDone
				assert.Equal(t, reconciles.Load(), tt.reconciles)
			}
		})
	}
}

func testInjectionConfig(t test.Failer, values string) func() inject.WebhookConfig {
	var vc inject.ValuesConfig
	var err error
	if values != "" {
		vc, err = inject.NewValuesConfig(values)
		if err != nil {
			t.Fatal(err)
		}
	} else {
		vc, err = inject.NewValuesConfig(`
global:
  hub: test
  tag: test`)
		if err != nil {
			t.Fatal(err)
		}

	}
	tmpl, err := inject.ParseTemplates(map[string]string{
		"kube-gateway": file.AsStringOrFail(t, filepath.Join(env.IstioSrc, "manifests/charts/istio-control/istio-discovery/files/kube-gateway.yaml")),
		"waypoint":     file.AsStringOrFail(t, filepath.Join(env.IstioSrc, "manifests/charts/istio-control/istio-discovery/files/waypoint.yaml")),
		"agentgateway": file.AsStringOrFail(t, filepath.Join(env.IstioSrc, "manifests/charts/istio-control/istio-discovery/files/agentgateway.yaml")),
		"agentgateway-waypoint": file.AsStringOrFail(t, filepath.Join(
			env.IstioSrc,
			"manifests/charts/istio-control/istio-discovery/files/agentgateway-waypoint.yaml",
		)),
	})
	if err != nil {
		t.Fatal(err)
	}
	injConfig := func() inject.WebhookConfig {
		return inject.WebhookConfig{
			Templates:  tmpl,
			Values:     vc,
			MeshConfig: mesh.DefaultMeshConfig(),
		}
	}
	return injConfig
}

// buildPatch used to accept a version
// but lint flagged that ControllerVersion
// was always used so the function has been
// adjusted to hardcode ControllerVersion
func buildPatch() string {
	return fmt.Sprintf(`apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  annotations:
    gateway.istio.io/controller-version: "%d"
`, ControllerVersion)
}

func newTestEnv() *model.Environment {
	env := model.NewEnvironment()
	env.Watcher = meshwatcher.NewTestWatcher(mesh.DefaultMeshConfig())

	return env
}

func TestGatewayReconcileContinuesWhenVersionWriteFails(t *testing.T) {
	c := kube.NewFakeClient(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
	})
	tw := revisions.NewTagWatcher(c, "default", "istio-system")
	env := newTestEnv()
	d := NewDeploymentController(c, "", env, testInjectionConfig(t, ""), func(fn func()) {}, tw, "", "")
	deploymentsApplied := atomic.NewInt32(0)
	servicesApplied := atomic.NewInt32(0)
	d.patcher = func(g schema.GroupVersionResource, name string, namespace string, data []byte, subresources ...string) error {
		if g == gvr.KubernetesGateway {
			return fmt.Errorf("name must be provided")
		}
		if g == gvr.Deployment {
			deploymentsApplied.Inc()
		}
		if g == gvr.Service {
			servicesApplied.Inc()
		}
		return nil
	}
	stop := test.NewStop(t)
	gws := clienttest.Wrap(t, d.gateways)
	env.PushContext().InitDone.Store(true)
	go tw.Run(stop)
	go d.Run(stop)
	c.RunAndWait(stop)
	kube.WaitForCacheSync("test", stop, d.queue.HasSynced)
	gws.Create(&k8s.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"},
		Spec: k8s.GatewaySpec{
			GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
		},
	})
	assert.EventuallyEqual(t, func() bool {
		return deploymentsApplied.Load() > 0 && servicesApplied.Load() > 0
	}, true, retry.Timeout(time.Second*10),
		retry.Message("gateway Deployment and Service were not applied after version annotation write failed"))
}

func TestPruneUnrenderedResources(t *testing.T) {
	meta := func(name string, managed bool, owner types.UID) metav1.ObjectMeta {
		m := metav1.ObjectMeta{
			Name:            name,
			Namespace:       "default",
			OwnerReferences: []metav1.OwnerReference{{Name: "gw", UID: owner}},
		}
		if managed {
			m.Labels = map[string]string{label.GatewayManaged.Name: "istio.io-gateway-controller"}
		}
		return m
	}
	c := kube.NewFakeClient(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}},
		&appsv1.Deployment{ObjectMeta: meta("stale", true, "gw-uid")},
		&corev1.Service{ObjectMeta: meta("stale", true, "gw-uid")},
		&corev1.ServiceAccount{ObjectMeta: meta("stale", true, "gw-uid")},
		&autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: meta("stale", true, "gw-uid")},
		&policyv1.PodDisruptionBudget{ObjectMeta: meta("stale", true, "gw-uid")},
		// Rendered name, but the HPA and PDB need an overlay to be rendered.
		&appsv1.Deployment{ObjectMeta: meta("gw-istio", true, "gw-uid"), Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{}}},
		&corev1.Service{ObjectMeta: meta("gw-istio", true, "gw-uid")},
		&corev1.ServiceAccount{ObjectMeta: meta("gw-istio", true, "gw-uid")},
		&autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: meta("gw-istio", true, "gw-uid")},
		&policyv1.PodDisruptionBudget{ObjectMeta: meta("gw-istio", true, "gw-uid")},
		&appsv1.Deployment{ObjectMeta: meta("user", false, "gw-uid")},
		&corev1.Service{ObjectMeta: meta("other-owner", true, "other-uid")},
	)
	tw := revisions.NewTagWatcher(c, "default", "istio-system")
	env := newTestEnv()
	d := NewDeploymentController(c, "", env, testInjectionConfig(t, ""), func(fn func()) {}, tw, "", "")
	d.patcher = func(schema.GroupVersionResource, string, string, []byte, ...string) error {
		return nil
	}
	stop := test.NewStop(t)
	gws := clienttest.Wrap(t, d.gateways)
	env.PushContext().InitDone.Store(true)
	go tw.Run(stop)
	go d.Run(stop)
	c.RunAndWait(stop)
	kube.WaitForCacheSync("test", stop, d.queue.HasSynced)
	gws.Create(&k8s.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default", UID: "gw-uid"},
		Spec: k8s.GatewaySpec{
			GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
		},
	})

	exists := func(r schema.GroupVersionResource, name string) bool {
		return d.clients[r].Get(name, "default") != nil
	}
	for _, r := range []schema.GroupVersionResource{
		gvr.Deployment, gvr.Service, gvr.ServiceAccount, gvr.HorizontalPodAutoscaler, gvr.PodDisruptionBudget,
	} {
		assert.EventuallyEqual(t, func() bool { return exists(r, "stale") }, false,
			retry.Timeout(time.Second*5), retry.Message(r.Resource))
	}
	assert.EventuallyEqual(t, func() bool {
		return exists(gvr.HorizontalPodAutoscaler, "gw-istio") || exists(gvr.PodDisruptionBudget, "gw-istio")
	}, false, retry.Timeout(time.Second*5))
	assert.Equal(t, exists(gvr.Deployment, "gw-istio"), true)
	assert.Equal(t, exists(gvr.Service, "gw-istio"), true)
	assert.Equal(t, exists(gvr.ServiceAccount, "gw-istio"), true)
	assert.Equal(t, exists(gvr.Deployment, "user"), true)
	assert.Equal(t, exists(gvr.Service, "other-owner"), true)
}

func TestApplySafeguards(t *testing.T) {
	// Create a minimal DeploymentController just to test the apply() method safeguards
	// We mock out everything the apply() method needs beyond the safeguard checks
	c := kube.NewFakeClient()
	stop := test.NewStop(t)
	c.RunAndWait(stop)
	d := &DeploymentController{
		clients:     map[schema.GroupVersionResource]ResourceClient{},
		deployments: kclient.New[*appsv1.Deployment](c),
		patcher: func(gvr schema.GroupVersionResource, name string, namespace string, data []byte, subresources ...string) error {
			return nil // mock patcher
		},
	}

	tests := []struct {
		name          string
		yml           string
		input         TemplateInput
		expectError   bool
		errorContains string
	}{
		{
			name: "valid deployment",
			yml: `apiVersion: apps/v1
kind: Deployment
metadata:
  name: test-gateway
  namespace: default`,
			input: TemplateInput{
				Gateway:        &k8s.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}},
				DeploymentName: "test-gateway",
				ServiceAccount: "test-gateway",
			},
			expectError: false,
		},
		{
			name: "valid service",
			yml: `apiVersion: v1
kind: Service
metadata:
  name: test-gateway
  namespace: default`,
			input: TemplateInput{
				Gateway:        &k8s.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}},
				DeploymentName: "test-gateway",
				ServiceAccount: "test-gateway",
			},
			expectError: false,
		},
		{
			name: "valid custom service account",
			yml: `apiVersion: v1
kind: ServiceAccount
metadata:
  name: custom-sa
  namespace: default`,
			input: TemplateInput{
				Gateway:        &k8s.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}},
				DeploymentName: "test-gateway",
				ServiceAccount: "custom-sa",
			},
			expectError: false,
		},
		{
			name: "invalid kind - pod not allowed",
			yml: `apiVersion: v1
kind: Pod
metadata:
  name: test-gateway
  namespace: default`,
			input: TemplateInput{
				Gateway:        &k8s.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}},
				DeploymentName: "test-gateway",
				ServiceAccount: "test-gateway",
			},
			expectError:   true,
			errorContains: "unexpected object kind",
		},
		{
			name: "invalid kind - configmap not allowed",
			yml: `apiVersion: v1
kind: ConfigMap
metadata:
  name: test-gateway
  namespace: default`,
			input: TemplateInput{
				Gateway:        &k8s.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}},
				DeploymentName: "test-gateway",
				ServiceAccount: "test-gateway",
			},
			expectError:   true,
			errorContains: "unexpected object kind",
		},
		{
			name: "wrong namespace",
			yml: `apiVersion: apps/v1
kind: Deployment
metadata:
  name: test-gateway
  namespace: wrong-namespace`,
			input: TemplateInput{
				Gateway:        &k8s.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}},
				DeploymentName: "test-gateway",
				ServiceAccount: "test-gateway",
			},
			expectError:   true,
			errorContains: "does not match gateway namespace",
		},
		{
			name: "wrong name - doesn't match expected",
			yml: `apiVersion: apps/v1
kind: Deployment
metadata:
  name: malicious-deployment
  namespace: default`,
			input: TemplateInput{
				Gateway:        &k8s.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}},
				DeploymentName: "test-gateway",
				ServiceAccount: "test-gateway",
			},
			expectError:   true,
			errorContains: "does not match expected pattern",
		},
		{
			name: "valid with suffix matching gateway name prefix",
			yml: `apiVersion: v1
kind: Service
metadata:
  name: test-gateway-istio
  namespace: default`,
			input: TemplateInput{
				Gateway:        &k8s.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "test-gateway", Namespace: "default"}},
				DeploymentName: "test-gateway-istio",
				ServiceAccount: "test-gateway-istio",
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := d.apply("test-controller", tt.yml, tt.input)
			if tt.expectError {
				if err == nil {
					t.Errorf("expected error but got nil")
				} else if tt.errorContains != "" && !strings.Contains(err.Error(), tt.errorContains) {
					t.Errorf("error %q does not contain %q", err.Error(), tt.errorContains)
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
			}
		})
	}
}

// TestApplyOwnershipConflict verifies that a Gateway cannot take over managed resources that belong to another
// Gateway in the same namespace, e.g. by pointing the name-override or service-account annotations at them.
func TestApplyOwnershipConflict(t *testing.T) {
	managedMeta := func(name, owner string, ownerRef bool) metav1.ObjectMeta {
		m := metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels:    map[string]string{label.GatewayManaged.Name: "istio.io-gateway-controller"},
		}
		if owner != "" {
			m.Labels[label.IoK8sNetworkingGatewayGatewayName.Name] = owner
		}
		if ownerRef {
			m.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: gvk.KubernetesGateway.GroupVersion(),
				Kind:       gvk.KubernetesGateway.Kind,
				Name:       owner,
				UID:        types.UID(owner + "-old-uid"),
			}}
		}
		return m
	}
	deployment := func(m metav1.ObjectMeta) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: m, Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{label.IoK8sNetworkingGatewayGatewayName.Name: m.Name}},
		}}
	}
	c := kube.NewFakeClient(
		deployment(managedMeta("victim-istio", "victim", true)),
		&corev1.Service{ObjectMeta: managedMeta("victim-istio", "victim", true)},
		&corev1.ServiceAccount{ObjectMeta: managedMeta("victim-istio", "victim", true)},
		// Managed ServiceAccount without an ownerReference; ownership is determined by the gateway-name label
		&corev1.ServiceAccount{ObjectMeta: managedMeta("legacy-sa", "victim", false)},
		// User-created ServiceAccount, e.g. shared by several Gateways through the service-account annotation
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "shared-sa", Namespace: "default"}},
		// Managed, but with no owner information at all; can still be adopted
		deployment(managedMeta("orphan-istio", "", false)),
		deployment(metav1.ObjectMeta{Name: "unmanaged-istio", Namespace: "default"}),
	)
	deployments := kclient.New[*appsv1.Deployment](c)
	services := kclient.New[*corev1.Service](c)
	serviceAccounts := kclient.New[*corev1.ServiceAccount](c)
	stop := test.NewStop(t)
	c.RunAndWait(stop)

	var patched []string
	d := &DeploymentController{
		clients: map[schema.GroupVersionResource]Getter{
			gvr.Deployment:     NewUntypedWrapper(deployments),
			gvr.Service:        NewUntypedWrapper(services),
			gvr.ServiceAccount: NewUntypedWrapper(serviceAccounts),
		},
		deployments: deployments,
		patcher: func(g schema.GroupVersionResource, name string, namespace string, data []byte, subresources ...string) error {
			patched = append(patched, g.Resource+"/"+name)
			return nil
		},
	}

	input := func(gw, deploymentName, serviceAccount string) TemplateInput {
		return TemplateInput{
			Gateway:        &k8s.Gateway{ObjectMeta: metav1.ObjectMeta{Name: gw, Namespace: "default", UID: types.UID(gw + "-new-uid")}},
			DeploymentName: deploymentName,
			ServiceAccount: serviceAccount,
		}
	}
	obj := func(apiVersion, kind, name string) string {
		return fmt.Sprintf("apiVersion: %s\nkind: %s\nmetadata:\n  name: %s\n  namespace: default\n", apiVersion, kind, name)
	}

	tests := []struct {
		name          string
		yml           string
		input         TemplateInput
		errorContains string
		expectPatch   bool
	}{
		{
			name:          "name-override pointing at another gateway's deployment",
			yml:           obj("apps/v1", "Deployment", "victim-istio"),
			input:         input("attacker", "victim-istio", "attacker-istio"),
			errorContains: `deployments default/victim-istio is already managed by Gateway "victim"`,
		},
		{
			name:          "name-override pointing at another gateway's service",
			yml:           obj("v1", "Service", "victim-istio"),
			input:         input("attacker", "victim-istio", "attacker-istio"),
			errorContains: `services default/victim-istio is already managed by Gateway "victim"`,
		},
		{
			name:          "service-account pointing at another gateway's service account",
			yml:           obj("v1", "ServiceAccount", "victim-istio"),
			input:         input("attacker", "attacker-istio", "victim-istio"),
			errorContains: `serviceaccounts default/victim-istio is already managed by Gateway "victim"`,
		},
		{
			name:          "service-account pointing at another gateway's service account without ownerReference",
			yml:           obj("v1", "ServiceAccount", "legacy-sa"),
			input:         input("attacker", "attacker-istio", "legacy-sa"),
			errorContains: `serviceaccounts default/legacy-sa is already managed by Gateway "victim"`,
		},
		{
			name:  "service-account pointing at a user-created service account is left untouched",
			yml:   obj("v1", "ServiceAccount", "shared-sa"),
			input: input("attacker", "attacker-istio", "shared-sa"),
		},
		{
			name:        "owning gateway can update its deployment",
			yml:         obj("apps/v1", "Deployment", "victim-istio"),
			input:       input("victim", "victim-istio", "victim-istio"),
			expectPatch: true,
		},
		{
			name:        "recreated gateway (new UID, same name) can update its service account",
			yml:         obj("v1", "ServiceAccount", "victim-istio"),
			input:       input("victim", "victim-istio", "victim-istio"),
			expectPatch: true,
		},
		{
			name:        "owning gateway can update its service account without ownerReference",
			yml:         obj("v1", "ServiceAccount", "legacy-sa"),
			input:       input("victim", "victim-istio", "legacy-sa"),
			expectPatch: true,
		},
		{
			name:        "managed resource without owner information can be adopted",
			yml:         obj("apps/v1", "Deployment", "orphan-istio"),
			input:       input("attacker", "orphan-istio", "attacker-istio"),
			expectPatch: true,
		},
		{
			name:  "unmanaged resource is never touched",
			yml:   obj("apps/v1", "Deployment", "unmanaged-istio"),
			input: input("attacker", "unmanaged-istio", "attacker-istio"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			patched = nil
			err := d.apply("test-controller", tt.yml, tt.input)
			if tt.errorContains != "" {
				assert.Error(t, err)
				if !strings.Contains(err.Error(), tt.errorContains) {
					t.Fatalf("error %q does not contain %q", err.Error(), tt.errorContains)
				}
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, len(patched) == 1, tt.expectPatch)
		})
	}
}

// TestServiceAccountConflictBlocksDeployment verifies that a Gateway whose service-account annotation selects another
// Gateway's managed ServiceAccount is not deployed at all, so its pods cannot run with the other Gateway's identity.
func TestServiceAccountConflictBlocksDeployment(t *testing.T) {
	victimSA := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Name:      "victim-istio",
		Namespace: "default",
		Labels: map[string]string{
			label.GatewayManaged.Name:                    "istio.io-gateway-controller",
			label.IoK8sNetworkingGatewayGatewayName.Name: "victim",
		},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: gvk.KubernetesGateway.GroupVersion(),
			Kind:       gvk.KubernetesGateway.Kind,
			Name:       "victim",
			UID:        "victim-uid",
		}},
	}}
	gw := &k8s.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "attacker",
			Namespace:   "default",
			Annotations: map[string]string{annotation.GatewayServiceAccount.Name: "victim-istio"},
		},
		Spec: k8s.GatewaySpec{
			GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
		},
	}
	client := kube.NewFakeClient(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}, victimSA)
	client.Kube().Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &kubeVersion.Info{Major: "1", Minor: "28"}
	kclient.NewWriteClient[*k8s.Gateway](client).Create(gw)
	stop := test.NewStop(t)
	env := newTestEnv()
	env.PushContext().InitDone.Store(true)
	tw := revisions.NewTagWatcher(client, "", "istio-system")
	go tw.Run(stop)
	d := NewDeploymentController(client, cluster.ID(features.ClusterName), env, testInjectionConfig(t, ""), func(fn func()) {
	}, tw, "", "")
	var patched []string
	d.patcher = func(g schema.GroupVersionResource, name string, namespace string, data []byte, subresources ...string) error {
		patched = append(patched, g.Resource+"/"+name)
		return nil
	}
	client.RunAndWait(stop)

	err := d.Reconcile(types.NamespacedName{Name: gw.Name, Namespace: gw.Namespace})
	if err == nil || !strings.Contains(err.Error(), `serviceaccounts default/victim-istio is already managed by Gateway "victim"`) {
		t.Fatalf("expected service account ownership conflict, got %v", err)
	}
	// Only the Gateway's own controller-version annotation may be written; no ServiceAccount, Deployment or Service.
	for _, p := range patched {
		if p != "gateways/attacker" {
			t.Errorf("unexpected write %q after service account ownership conflict", p)
		}
	}
}

// TestDeploymentControllerWaitsForPushContext verifies that the deployment
// controller's queue does not start processing until PushContext is ready.
func TestDeploymentControllerWaitsForPushContext(t *testing.T) {
	c := kube.NewFakeClient(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
	})
	tw := revisions.NewTagWatcher(c, "default", "istio-system")

	// Create an environment where PushContext is NOT initialized to simulate
	// a startup race (i.e., informers sync before PushContext is ready)
	env := model.NewEnvironment()
	env.Watcher = meshwatcher.NewTestWatcher(mesh.DefaultMeshConfig())

	d := NewDeploymentController(c, "", env, testInjectionConfig(t, ""), func(fn func()) {}, tw, "", "")

	reconciles := atomic.NewInt32(0)
	d.patcher = func(g schema.GroupVersionResource, name string, namespace string, data []byte, subresources ...string) error {
		if g == gvr.Service {
			reconciles.Inc()
		}
		return nil
	}

	stop := test.NewStop(t)
	gws := clienttest.Wrap(t, d.gateways)

	go tw.Run(stop)
	// d.Run() enters WaitForCacheSync, which blocks because PushContextReady()
	// returns false. queue.Run() is therefore not called yet.
	go d.Run(stop)
	// RunAndWait starts the fake client's reflectors and returns once all
	// informer caches are synced. After this returns, d.Run() is still blocked
	// on PushContextReady(), so no queue processing has started.
	c.RunAndWait(stop)

	// Create a Gateway while PushContext is not ready. The informer event handler
	// enqueues the work item into the queue's internal buffer, but queue.Run()
	// has not been called, so no reconciliation can occur.
	gws.Create(&k8s.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"},
		Spec: k8s.GatewaySpec{
			GatewayClassName: k8s.ObjectName(features.GatewayAPIDefaultGatewayClass),
		},
	})

	// Since queue.Run() has not been called, reconciliation will not happen.
	assert.Equal(t, reconciles.Load(), int32(0))

	// Mark PushContext as ready. WaitForCacheSync in d.Run() will now detect all
	// conditions satisfied, return, and call queue.Run(). The queued Gateway will
	// then be processed, invoking the reconciliation method.
	env.PushContext().InitDone.Store(true)

	assert.EventuallyEqual(t, func() bool { return reconciles.Load() >= 1 }, true,
		retry.Timeout(time.Second*5),
		retry.Message("expected reconciliation after PushContext became ready, but none occurred"))
}

// TestExtractServicePortsUniqueNames proves listener names that sanitize to the same Service port
// name still produce unique port names. ListenerName allows periods and 253 characters; Service
// port names allow neither, so "web.a"/"web-a" or names differing only past character 63 collide
// after sanitizing. Duplicate port names make the entire Service invalid, so one colliding listener
// blocks every unpublished port on the Gateway.
func TestExtractServicePortsUniqueNames(t *testing.T) {
	long := strings.Repeat("a", 63)
	gw := k8s.Gateway{
		Spec: k8s.GatewaySpec{
			Listeners: []k8s.Listener{
				{Name: "web.a", Port: 80, Protocol: k8s.HTTPProtocolType},
				{Name: "web-a", Port: 81, Protocol: k8s.HTTPProtocolType},
				{Name: k8s.SectionName(long + "-first"), Port: 82, Protocol: k8s.HTTPProtocolType},
				{Name: k8s.SectionName(long + "-second"), Port: 83, Protocol: k8s.HTTPProtocolType},
			},
		},
	}
	ports := extractServicePorts(gw, nil)
	seen := map[string]int32{}
	for _, p := range ports {
		if prev, ok := seen[p.Name]; ok {
			t.Fatalf("duplicate Service port name %q for ports %d and %d; a Service with duplicate port names is rejected entirely", p.Name, prev, p.Port)
		}
		if len(p.Name) > 63 {
			t.Fatalf("port name %q exceeds 63 characters", p.Name)
		}
		seen[p.Name] = p.Port
	}
	if len(ports) != 5 { // status-port + 4 listeners
		t.Fatalf("expected 5 ports, got %d", len(ports))
	}
}

func TestExtractServicePortsStableAcrossListenerSetOrder(t *testing.T) {
	cases := []struct {
		name string
		a, b k8s.Listener
	}{
		{
			name: "different names, same port",
			a:    k8s.Listener{Name: "a-host", Port: 443, Protocol: k8s.HTTPSProtocolType},
			b:    k8s.Listener{Name: "b-host", Port: 443, Protocol: k8s.HTTPSProtocolType},
		},
		{
			name: "same name, different ports",
			a:    k8s.Listener{Name: "web", Port: 80, Protocol: k8s.HTTPSProtocolType},
			b:    k8s.Listener{Name: "web", Port: 443, Protocol: k8s.HTTPSProtocolType},
		},
		{
			name: "same name and port, different protocols",
			a:    k8s.Listener{Name: "web", Port: 443, Protocol: k8s.HTTPProtocolType},
			b:    k8s.Listener{Name: "web", Port: 443, Protocol: k8s.HTTPSProtocolType},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			gw := k8s.Gateway{}
			first := extractServicePorts(gw, []k8s.Listener{tt.a, tt.b})
			second := extractServicePorts(gw, []k8s.Listener{tt.b, tt.a})
			if !reflect.DeepEqual(first, second) {
				t.Fatalf("ports depend on listener set order: %v vs %v", first, second)
			}
		})
	}
}
