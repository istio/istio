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

package bootstrap

import (
	"math"
	"os"
	"reflect"
	"regexp"
	"testing"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	. "github.com/onsi/gomega"
	wrappers "google.golang.org/protobuf/types/known/wrapperspb"
	"k8s.io/kubectl/pkg/util/fieldpath"

	"istio.io/api/label"
	"istio.io/api/mesh/v1alpha1"
	"istio.io/istio/pkg/bootstrap/option"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/model"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/version"
)

func TestParseDownwardApi(t *testing.T) {
	cases := []struct {
		name string
		m    map[string]string
	}{
		{
			"empty",
			map[string]string{},
		},
		{
			"single",
			map[string]string{"foo": "bar"},
		},
		{
			"multi",
			map[string]string{
				"app":               "istio-ingressgateway",
				"chart":             "gateways",
				"heritage":          "Tiller",
				"istio":             "ingressgateway",
				"pod-template-hash": "54756dbcf9",
			},
		},
		{
			"multi line",
			map[string]string{
				"config": `foo: bar
other: setting`,
				"istio": "ingressgateway",
			},
		},
		{
			"weird values",
			map[string]string{
				"foo": `a1_-.as1`,
				"bar": `a=b`,
			},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			// Using the function kubernetes actually uses to write this, we do a round trip of
			// map -> file -> map and ensure the input and output are the same
			got, err := ParseDownwardAPI(fieldpath.FormatMap(tt.m))
			if !reflect.DeepEqual(got, tt.m) {
				t.Fatalf("expected %v, got %v with err: %v", tt.m, got, err)
			}
		})
	}
}

func TestGetNodeMetaData(t *testing.T) {
	inputOwner := "test"
	inputWorkloadName := "workload"

	expectOwner := "test"
	expectWorkloadName := "workload"
	expectExitOnZeroActiveConnections := model.StringBool(true)

	t.Setenv(IstioMetaPrefix+"OWNER", inputOwner)
	t.Setenv(IstioMetaPrefix+"WORKLOAD_NAME", inputWorkloadName)

	dir, _ := os.Getwd()
	defer os.Chdir(dir)
	// prepare a pod label file
	tempDir := t.TempDir()
	os.Chdir(tempDir)
	os.MkdirAll("./etc/istio/pod/", os.ModePerm)
	os.WriteFile(constants.PodInfoLabelsPath, []byte(`istio-locality="region.zone.subzone"`), 0o600)

	node, err := GetNodeMetaData(MetadataOptions{
		ID:                          "test",
		Envs:                        os.Environ(),
		ExitOnZeroActiveConnections: true,
	})

	g := NewWithT(t)
	g.Expect(err).Should(BeNil())
	g.Expect(node.Metadata.Owner).To(Equal(expectOwner))
	g.Expect(node.Metadata.WorkloadName).To(Equal(expectWorkloadName))
	g.Expect(node.Metadata.ExitOnZeroActiveConnections).To(Equal(expectExitOnZeroActiveConnections))
	g.Expect(node.RawMetadata["OWNER"]).To(Equal(expectOwner))
	g.Expect(node.RawMetadata["WORKLOAD_NAME"]).To(Equal(expectWorkloadName))
	g.Expect(node.Metadata.Labels[model.LocalityLabel]).To(Equal("region/zone/subzone"))
}

func TestGetNodeMetaDataDeltaNDS(t *testing.T) {
	t.Setenv(IstioMetaPrefix+"DELTA_NDS", "true")
	node, err := GetNodeMetaData(MetadataOptions{ID: "test", Envs: os.Environ()})
	g := NewWithT(t)
	g.Expect(err).Should(BeNil())
	g.Expect(node.Metadata.DeltaNDS).To(Equal(model.StringBool(true)))
}

func TestGetNodeMetaDataSecureMetricsPorts(t *testing.T) {
	node, err := GetNodeMetaData(MetadataOptions{
		ID:                           "test",
		Envs:                         os.Environ(),
		EnvoySecureMetricsPort:       15091,
		EnvoySecureMergedMetricsPort: 15092,
	})

	g := NewWithT(t)
	g.Expect(err).Should(BeNil())
	g.Expect(node.Metadata.EnvoySecureMetricsPort).To(Equal(15091))
	g.Expect(node.Metadata.EnvoySecureMergedMetricsPort).To(Equal(15092))
}

func TestSetIstioVersion(t *testing.T) {
	test.SetForTest(t, &version.Info.Version, "binary")

	testCases := []struct {
		name            string
		meta            *model.BootstrapNodeMetadata
		binaryVersion   string
		expectedVersion string
	}{
		{
			name:            "if IstioVersion is not specified, set it from binary version",
			meta:            &model.BootstrapNodeMetadata{},
			expectedVersion: "binary",
		},
		{
			name: "if IstioVersion is specified, don't set it from binary version",
			meta: &model.BootstrapNodeMetadata{
				NodeMetadata: model.NodeMetadata{
					IstioVersion: "metadata-version",
				},
			},
			expectedVersion: "metadata-version",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ret := SetIstioVersion(tc.meta)
			if ret.IstioVersion != tc.expectedVersion {
				t.Fatalf("SetIstioVersion: expected '%s', got '%s'", tc.expectedVersion, ret.IstioVersion)
			}
		})
	}
}

func TestGetStatOptions(t *testing.T) {
	cases := []struct {
		name            string
		metadataOptions MetadataOptions
		// TODO(ramaraochavali): Add validation for prefix and tags also.
		wantInclusionSuffixes []string
	}{
		{
			name: "with exit on zero connections enabled",
			metadataOptions: MetadataOptions{
				ID:                          "test",
				Envs:                        os.Environ(),
				ProxyConfig:                 &v1alpha1.ProxyConfig{},
				ExitOnZeroActiveConnections: true,
			},
			wantInclusionSuffixes: []string{"rbac.allowed", "rbac.denied", "shadow_allowed", "shadow_denied", "downstream_cx_active"},
		},
		{
			name: "with exit on zero connections disabled",
			metadataOptions: MetadataOptions{
				ID:                          "test",
				Envs:                        os.Environ(),
				ProxyConfig:                 &v1alpha1.ProxyConfig{},
				ExitOnZeroActiveConnections: false,
			},
			wantInclusionSuffixes: []string{"rbac.allowed", "rbac.denied", "shadow_allowed", "shadow_denied"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(tt *testing.T) {
			node, _ := GetNodeMetaData(tc.metadataOptions)
			options := getStatsOptions(node.Metadata, false)
			templateParams, _ := option.NewTemplateParams(options...)
			inclusionSuffixes := templateParams["inclusionSuffix"]
			if !reflect.DeepEqual(inclusionSuffixes, tc.wantInclusionSuffixes) {
				tt.Errorf("unexpected inclusion suffixes. want: %v, got: %v", tc.wantInclusionSuffixes, inclusionSuffixes)
			}
		})
	}
}

func TestGatewayStatsInclusionRegexes(t *testing.T) {
	sidecar := []string{requiredEnvoyStatsMatcherInclusionRegexes}
	gateway := []string{requiredEnvoyStatsMatcherInclusionRegexes, gatewayEnvoyStatsMatcherInclusionRegexes}
	cases := []struct {
		name       string
		nodeType   model.NodeType
		controller string
		want       []string
	}{
		{name: "sidecar", nodeType: model.SidecarProxy, want: sidecar},
		{name: "router", nodeType: model.Router, want: gateway},
		{name: "ambient east-west gateway", nodeType: model.Waypoint, controller: constants.ManagedGatewayEastWestControllerLabel, want: gateway},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node := &model.Node{
				ID: string(tc.nodeType) + "~10.0.0.1~gw.istio-system~istio-system.svc.cluster.local",
				Metadata: &model.BootstrapNodeMetadata{NodeMetadata: model.NodeMetadata{
					Labels:      map[string]string{label.GatewayManaged.Name: tc.controller},
					ProxyConfig: &model.NodeMetaProxyConfig{},
				}},
			}
			templateParams, _ := option.NewTemplateParams(getStatsOptions(node.Metadata, isGatewayNode(node))...)
			if got := templateParams["inclusionRegexps"]; !reflect.DeepEqual(got, tc.want) {
				t.Errorf("unexpected inclusion regexes. want: %v, got: %v", tc.want, got)
			}
		})
	}

}

func TestRequiredEnvoyStatsMatcherInclusionRegexes(t *testing.T) {
	ok, _ := regexp.MatchString(requiredEnvoyStatsMatcherInclusionRegexes, "vhost.default.local:18000.route.routev1.upstream_rq_200")
	if !ok {
		t.Fatal("requiredEnvoyStatsMatcherInclusionRegexes doesn't match the route's stat_prefix")
	}
}

func TestServiceClusterOrDefault(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		metadata *model.BootstrapNodeMetadata
		expected string
	}{
		{
			name:  "non-empty name that is not istio-proxy",
			input: "my-service",
			metadata: &model.BootstrapNodeMetadata{
				NodeMetadata: model.NodeMetadata{
					Namespace: "default",
					Labels:    map[string]string{"app": "test"},
				},
			},
			expected: "my-service",
		},
		{
			name:  "app label takes priority over workload name for backward compatibility",
			input: "",
			metadata: &model.BootstrapNodeMetadata{
				NodeMetadata: model.NodeMetadata{
					Namespace:    "default",
					WorkloadName: "my-workload",
					Labels: map[string]string{
						"app.kubernetes.io/name": "k8s-app",
						"app":                    "legacy-app",
					},
				},
			},
			expected: "legacy-app.default",
		},
		{
			name:  "app label takes priority for backward compatibility",
			input: "",
			metadata: &model.BootstrapNodeMetadata{
				NodeMetadata: model.NodeMetadata{
					Namespace: "default",
					Labels: map[string]string{
						"app.kubernetes.io/name": "k8s-app",
						"app":                    "legacy-app",
					},
				},
			},
			expected: "legacy-app.default",
		},
		{
			name:  "app.kubernetes.io/name used when app not present",
			input: "",
			metadata: &model.BootstrapNodeMetadata{
				NodeMetadata: model.NodeMetadata{
					Namespace: "default",
					Labels: map[string]string{
						"app.kubernetes.io/name": "k8s-app",
					},
				},
			},
			expected: "k8s-app.default",
		},
		{
			name:  "empty name with only app label",
			input: "",
			metadata: &model.BootstrapNodeMetadata{
				NodeMetadata: model.NodeMetadata{
					Namespace: "default",
					Labels:    map[string]string{"app": "legacy-app"},
				},
			},
			expected: "legacy-app.default",
		},
		{
			name:  "canonical service label used as last fallback when no app labels",
			input: "",
			metadata: &model.BootstrapNodeMetadata{
				NodeMetadata: model.NodeMetadata{
					Namespace: "default",
					Labels: map[string]string{
						model.IstioCanonicalServiceLabelName: "canonical-name",
					},
				},
			},
			expected: "canonical-name.default",
		},
		{
			name:  "istio-proxy name falls back to labels first then workload name",
			input: "istio-proxy",
			metadata: &model.BootstrapNodeMetadata{
				NodeMetadata: model.NodeMetadata{
					Namespace:    "default",
					WorkloadName: "my-workload",
					Labels:       map[string]string{"app.kubernetes.io/name": "k8s-app"},
				},
			},
			expected: "k8s-app.default",
		},
		{
			name:  "workload name used when no labels present",
			input: "",
			metadata: &model.BootstrapNodeMetadata{
				NodeMetadata: model.NodeMetadata{
					Namespace:    "default",
					WorkloadName: "my-workload",
				},
			},
			expected: "my-workload.default",
		},
		{
			name:  "istio-proxy name falls back to labels when no workload name",
			input: "istio-proxy",
			metadata: &model.BootstrapNodeMetadata{
				NodeMetadata: model.NodeMetadata{
					Namespace: "default",
					Labels:    map[string]string{"app.kubernetes.io/name": "k8s-app"},
				},
			},
			expected: "k8s-app.default",
		},
		{
			name:  "no labels and no workload name falls back to istio-proxy",
			input: "",
			metadata: &model.BootstrapNodeMetadata{
				NodeMetadata: model.NodeMetadata{
					Namespace: "default",
				},
			},
			expected: "istio-proxy.default",
		},
		{
			name:  "no namespace returns just istio-proxy",
			input: "",
			metadata: &model.BootstrapNodeMetadata{
				NodeMetadata: model.NodeMetadata{},
			},
			expected: "istio-proxy",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := serviceClusterOrDefault(tt.input, tt.metadata)
			if result != tt.expected {
				t.Errorf("serviceClusterOrDefault() = %v, want %v", result, tt.expected)
			}
		})
	}
}

func TestZoneAwareRoutingTemplateParam(t *testing.T) {
	cases := []struct {
		name   string
		envVal string
		want   bool
	}{
		{"disabled", "", false},
		{"enabled", "true", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			envs := os.Environ()
			if tc.envVal != "" {
				envs = append(envs, "ISTIO_META_ENABLE_SELF_DISCOVERY="+tc.envVal)
			}
			node, err := GetNodeMetaData(MetadataOptions{
				ID:          "sidecar~1.2.3.4~foo~bar",
				Envs:        envs,
				ProxyConfig: &v1alpha1.ProxyConfig{},
			})
			if err != nil {
				t.Fatal(err)
			}
			params, err := (Config{Node: node}).toTemplateParams()
			if err != nil {
				t.Fatal(err)
			}
			got, _ := params["enable_self_discovery"].(bool)
			if got != tc.want {
				t.Errorf("enable_self_discovery = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHBONEConnectWaitBootstrapMetadata(t *testing.T) {
	for _, tt := range []struct {
		name     string
		envs     []string
		metadata map[string]string
		want     bool
	}{
		{name: "unset"},
		{name: "environment enabled", envs: []string{"ISTIO_META_ENABLE_HBONE_CONNECT_WAIT=true"}, want: true},
		{name: "environment disabled", envs: []string{"ISTIO_META_ENABLE_HBONE_CONNECT_WAIT=false"}},
		{name: "proxy metadata enabled", metadata: map[string]string{"ISTIO_META_ENABLE_HBONE_CONNECT_WAIT": "true"}, want: true},
		{name: "proxy metadata disabled", metadata: map[string]string{"ISTIO_META_ENABLE_HBONE_CONNECT_WAIT": "false"}},
		{
			name: "environment overrides proxy metadata", envs: []string{"ISTIO_META_ENABLE_HBONE_CONNECT_WAIT=false"},
			metadata: map[string]string{"ISTIO_META_ENABLE_HBONE_CONNECT_WAIT": "true"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			node, err := GetNodeMetaData(MetadataOptions{
				ID:          "sidecar~1.2.3.4~app.default~cluster.local",
				Envs:        tt.envs,
				ProxyConfig: &v1alpha1.ProxyConfig{ProxyMetadata: tt.metadata},
			})
			if err != nil {
				t.Fatal(err)
			}
			if bool(node.Metadata.EnableHBONEConnectWait) != tt.want {
				t.Fatalf("CONNECT wait enabled = %v, want %v", node.Metadata.EnableHBONEConnectWait, tt.want)
			}
			if tt.want && node.RawMetadata["ENABLE_HBONE_CONNECT_WAIT"] != "true" {
				t.Fatal("missing CONNECT wait flag in bootstrap node metadata")
			}
		})
	}
}

func TestGlobalDownstreamConnectionLimitPrecedence(t *testing.T) {
	tests := []struct {
		name     string
		node     *model.Node
		expected int
	}{
		{
			name: "connection_settings takes precedence over metadata",
			node: &model.Node{
				Metadata: &model.BootstrapNodeMetadata{
					NodeMetadata: model.NodeMetadata{
						ProxyConfig: &model.NodeMetaProxyConfig{
							ConnectionSettings: &v1alpha1.ProxyConfig_ConnectionSettings{
								GlobalDownstreamConnectionLimit: &wrappers.Int32Value{Value: 25000},
							},
							ProxyMetadata: map[string]string{
								GlobalDownstreamMaxConnections: "10000",
							},
						},
					},
				},
				Locality: &core.Locality{},
			},
			expected: 25000,
		},
		{
			name: "connection_settings takes precedence over runtime",
			node: &model.Node{
				Metadata: &model.BootstrapNodeMetadata{
					NodeMetadata: model.NodeMetadata{
						ProxyConfig: &model.NodeMetaProxyConfig{
							ConnectionSettings: &v1alpha1.ProxyConfig_ConnectionSettings{
								GlobalDownstreamConnectionLimit: &wrappers.Int32Value{Value: 30000},
							},
							RuntimeValues: map[string]string{
								"overload.global_downstream_max_connections": "5000",
							},
						},
					},
				},
				Locality: &core.Locality{},
			},
			expected: 30000,
		},
		{
			name: "metadata used when connection_settings not set",
			node: &model.Node{
				Metadata: &model.BootstrapNodeMetadata{
					NodeMetadata: model.NodeMetadata{
						ProxyConfig: &model.NodeMetaProxyConfig{
							ProxyMetadata: map[string]string{
								GlobalDownstreamMaxConnections: "10000",
							},
						},
					},
				},
				Locality: &core.Locality{},
			},
			expected: 10000,
		},
		{
			name: "runtime used when nothing else set",
			node: &model.Node{
				Metadata: &model.BootstrapNodeMetadata{
					NodeMetadata: model.NodeMetadata{
						ProxyConfig: &model.NodeMetaProxyConfig{
							RuntimeValues: map[string]string{
								"overload.global_downstream_max_connections": "5000",
							},
						},
					},
				},
				Locality: &core.Locality{},
			},
			expected: 5000,
		},
		{
			name: "default when nothing set",
			node: &model.Node{
				Metadata: &model.BootstrapNodeMetadata{
					NodeMetadata: model.NodeMetadata{
						ProxyConfig: &model.NodeMetaProxyConfig{},
					},
				},
				Locality: &core.Locality{},
			},
			expected: math.MaxInt32,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := getNodeMetadataOptions(tt.node, "")
			params, err := option.NewTemplateParams(opts...)
			if err != nil {
				t.Fatalf("NewTemplateParams failed: %v", err)
			}
			got, ok := params["global_downstream_max_connections"]
			if !ok {
				t.Fatal("global_downstream_max_connections not found in template params")
			}
			if got != tt.expected {
				t.Errorf("global_downstream_max_connections = %v, want %v", got, tt.expected)
			}
		})
	}
}
