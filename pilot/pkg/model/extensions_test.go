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

package model

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	wasmextensions "github.com/envoyproxy/go-control-plane/envoy/extensions/wasm/v3"
	"google.golang.org/protobuf/types/known/durationpb"
	"k8s.io/apimachinery/pkg/types"

	extensions "istio.io/api/extensions/v1alpha1"
	meshconfig "istio.io/api/mesh/v1alpha1"
	"istio.io/api/type/v1beta1"
	"istio.io/istio/pilot/pkg/networking"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/test/util/assert"
)

func TestBuildDataSource(t *testing.T) {
	cases := []struct {
		url       string
		urlString string
		sha256    string
		expected  *core.AsyncDataSource
	}{
		{
			url:       "file://fake.wasm",
			urlString: "file://fake.wasm",
			sha256:    "",
			expected: &core.AsyncDataSource{
				Specifier: &core.AsyncDataSource_Local{
					Local: &core.DataSource{
						Specifier: &core.DataSource_Filename{
							Filename: "fake.wasm",
						},
					},
				},
			},
		},
		{
			url:       "oci://ghcr.io/istio/fake-wasm:latest",
			urlString: "oci://ghcr.io/istio/fake-wasm:latest",
			sha256:    "fake-sha256",
			expected: &core.AsyncDataSource{
				Specifier: &core.AsyncDataSource_Remote{
					Remote: &core.RemoteDataSource{
						HttpUri: &core.HttpUri{
							Uri:     "oci://ghcr.io/istio/fake-wasm:latest",
							Timeout: durationpb.New(30 * time.Second),
							HttpUpstreamType: &core.HttpUri_Cluster{
								Cluster: "_",
							},
						},
						Sha256: "fake-sha256",
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run("", func(t *testing.T) {
			u, err := url.Parse(tc.url)
			assert.NoError(t, err)
			got := buildDataSource(u, tc.urlString, tc.sha256)
			assert.Equal(t, tc.expected, got)
		})
	}
}

func TestBuildVMConfig(t *testing.T) {
	cases := []struct {
		desc     string
		vm       *extensions.VmConfig
		policy   extensions.PullPolicy
		expected *wasmextensions.PluginConfig_VmConfig
	}{
		{
			desc:   "Build VMConfig without a base VMConfig",
			vm:     nil,
			policy: extensions.PullPolicy_UNSPECIFIED_POLICY,
			expected: &wasmextensions.PluginConfig_VmConfig{
				VmConfig: &wasmextensions.VmConfig{
					Runtime: defaultRuntime,
					EnvironmentVariables: &wasmextensions.EnvironmentVariables{
						KeyValues: map[string]string{
							WasmSecretEnv:          "secret-name",
							WasmResourceVersionEnv: "dummy-resource-version",
						},
					},
				},
			},
		},
		{
			desc: "Build VMConfig on top of a base VMConfig",
			vm: &extensions.VmConfig{
				Env: []*extensions.EnvVar{
					{
						Name:      "POD_NAME",
						ValueFrom: extensions.EnvValueSource_HOST,
					},
					{
						Name:  "ENV1",
						Value: "VAL1",
					},
				},
			},
			policy: extensions.PullPolicy_UNSPECIFIED_POLICY,
			expected: &wasmextensions.PluginConfig_VmConfig{
				VmConfig: &wasmextensions.VmConfig{
					Runtime: defaultRuntime,
					EnvironmentVariables: &wasmextensions.EnvironmentVariables{
						HostEnvKeys: []string{"POD_NAME"},
						KeyValues: map[string]string{
							"ENV1":                 "VAL1",
							WasmSecretEnv:          "secret-name",
							WasmResourceVersionEnv: "dummy-resource-version",
						},
					},
				},
			},
		},
		{
			desc:   "Build VMConfig with if-not-present pull policy",
			vm:     nil,
			policy: extensions.PullPolicy_IfNotPresent,
			expected: &wasmextensions.PluginConfig_VmConfig{
				VmConfig: &wasmextensions.VmConfig{
					Runtime: defaultRuntime,
					EnvironmentVariables: &wasmextensions.EnvironmentVariables{
						KeyValues: map[string]string{
							WasmSecretEnv:          "secret-name",
							WasmPolicyEnv:          extensions.PullPolicy_name[int32(extensions.PullPolicy_IfNotPresent)],
							WasmResourceVersionEnv: "dummy-resource-version",
						},
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.desc, func(t *testing.T) {
			got := buildVMConfig(nil, "dummy-resource-version",
				"secret-name", tc.policy, tc.vm)
			assert.Equal(t, tc.expected, got)
		})
	}
}

func TestFailurePolicy(t *testing.T) {
	cases := []struct {
		desc  string
		proxy *Proxy
		in    *extensions.TrafficExtension
		out   wasmextensions.FailurePolicy
	}{
		{
			desc: "UNSPECIFIED",
			in: &extensions.TrafficExtension{
				FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
					Url: "file://fake.wasm",
					// FailStrategy not set (zero value) defaults to FAIL_CLOSE, which maps to FAIL_CLOSED
				}},
			},
			out: wasmextensions.FailurePolicy_FAIL_CLOSED,
		},
		{
			desc: "CLOSED",
			in: &extensions.TrafficExtension{
				FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
					Url:          "file://fake.wasm",
					FailStrategy: extensions.FailStrategy_FAIL_CLOSE,
				}},
			},
			out: wasmextensions.FailurePolicy_FAIL_CLOSED,
		},
		{
			desc: "OPEN",
			in: &extensions.TrafficExtension{
				FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
					Url:          "file://fake.wasm",
					FailStrategy: extensions.FailStrategy_FAIL_OPEN,
				}},
			},
			out: wasmextensions.FailurePolicy_FAIL_OPEN,
		},
		{
			desc: "RELOAD",
			in: &extensions.TrafficExtension{
				FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
					Url:          "file://fake.wasm",
					FailStrategy: extensions.FailStrategy_FAIL_RELOAD,
				}},
			},
			out: wasmextensions.FailurePolicy_FAIL_RELOAD,
		},
	}
	for _, tc := range cases {
		t.Run(tc.desc, func(t *testing.T) {
			out := convertToTrafficExtensionWrapper(config.Config{Spec: tc.in})
			if out == nil {
				t.Fatal("must not get nil")
			}
			filter := out.BuildHTTPWasmFilter()
			if filter == nil {
				t.Fatal("filter can not be nil")
			}

			if got := filter.Config.FailurePolicy; got != tc.out {
				t.Errorf("got %v, want %v", got, tc.out)
			}
		})
	}
}

func TestConvertToTrafficExtensionWrapper(t *testing.T) {
	cases := []struct {
		desc       string
		config     config.Config
		wantNil    bool
		wantErrLog string
	}{
		{
			desc: "valid lua config",
			config: config.Config{
				Meta: config.Meta{
					Name:            "test-lua",
					Namespace:       "default",
					ResourceVersion: "v1",
				},
				Spec: &extensions.TrafficExtension{
					FilterConfig: &extensions.TrafficExtension_Lua{Lua: &extensions.LuaConfig{
						InlineCode: "function envoy_on_request(request_handle)\nend",
					}},
				},
			},
			wantNil: false,
		},
		{
			desc: "valid wasm config",
			config: config.Config{
				Meta: config.Meta{
					Name:            "test-wasm",
					Namespace:       "default",
					ResourceVersion: "v1",
				},
				Spec: &extensions.TrafficExtension{
					FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
						Url: "oci://example.com/wasm:latest",
					}},
				},
			},
			wantNil: false,
		},
		{
			desc: "no filter config set",
			config: config.Config{
				Meta: config.Meta{
					Name:      "test-neither",
					Namespace: "default",
				},
				Spec: &extensions.TrafficExtension{},
			},
			wantNil:    true,
			wantErrLog: "none of wasm, lua or dynamicModule is set",
		},
		{
			desc: "lua code empty",
			config: config.Config{
				Meta: config.Meta{
					Name:      "test-empty-lua",
					Namespace: "default",
				},
				Spec: &extensions.TrafficExtension{
					FilterConfig: &extensions.TrafficExtension_Lua{Lua: &extensions.LuaConfig{
						InlineCode: "",
					}},
				},
			},
			wantNil:    true,
			wantErrLog: "inlineCode cannot be empty",
		},
		{
			desc: "lua code too large",
			config: config.Config{
				Meta: config.Meta{
					Name:      "test-large-lua",
					Namespace: "default",
				},
				Spec: &extensions.TrafficExtension{
					FilterConfig: &extensions.TrafficExtension_Lua{Lua: &extensions.LuaConfig{
						InlineCode: string(make([]byte, 65537)),
					}},
				},
			},
			wantNil:    true,
			wantErrLog: "exceeds maximum size",
		},
		{
			desc: "wasm url empty",
			config: config.Config{
				Meta: config.Meta{
					Name:      "test-empty-url",
					Namespace: "default",
				},
				Spec: &extensions.TrafficExtension{
					FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
						Url: "",
					}},
				},
			},
			wantNil:    true,
			wantErrLog: "wasm.url is required",
		},
	}

	for _, tc := range cases {
		t.Run(tc.desc, func(t *testing.T) {
			got := convertToTrafficExtensionWrapper(tc.config)
			if tc.wantNil {
				if got != nil {
					t.Errorf("expected nil, got %+v", got)
				}
			} else {
				if got == nil {
					t.Fatalf("expected non-nil wrapper")
				}
				if got.Name != tc.config.Name {
					t.Errorf("got Name %v, want %v", got.Name, tc.config.Name)
				}
				if got.Namespace != tc.config.Namespace {
					t.Errorf("got Namespace %v, want %v", got.Namespace, tc.config.Namespace)
				}
				expectedResourceName := TrafficExtensionResourceNamePrefix + tc.config.Namespace + "." + tc.config.Name
				if got.ResourceName != expectedResourceName {
					t.Errorf("got ResourceName %v, want %v", got.ResourceName, expectedResourceName)
				}
			}
		})
	}
}

func TestTrafficExtensionWrapper_MatchType(t *testing.T) {
	cases := []struct {
		desc      string
		wrapper   *TrafficExtensionWrapper
		chainType FilterChainType
		want      bool
	}{
		{
			desc: "lua matches HTTP",
			wrapper: &TrafficExtensionWrapper{
				TrafficExtension: &extensions.TrafficExtension{
					FilterConfig: &extensions.TrafficExtension_Lua{Lua: &extensions.LuaConfig{
						InlineCode: "function envoy_on_request() end",
					}},
				},
			},
			chainType: FilterChainTypeHTTP,
			want:      true,
		},
		{
			desc: "lua matches Any",
			wrapper: &TrafficExtensionWrapper{
				TrafficExtension: &extensions.TrafficExtension{
					FilterConfig: &extensions.TrafficExtension_Lua{Lua: &extensions.LuaConfig{
						InlineCode: "function envoy_on_request() end",
					}},
				},
			},
			chainType: FilterChainTypeAny,
			want:      true,
		},
		{
			desc: "lua does not match Network",
			wrapper: &TrafficExtensionWrapper{
				TrafficExtension: &extensions.TrafficExtension{
					FilterConfig: &extensions.TrafficExtension_Lua{Lua: &extensions.LuaConfig{
						InlineCode: "function envoy_on_request() end",
					}},
				},
			},
			chainType: FilterChainTypeNetwork,
			want:      false,
		},
		{
			desc: "wasm HTTP matches HTTP",
			wrapper: &TrafficExtensionWrapper{
				TrafficExtension: &extensions.TrafficExtension{
					FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
						Url:  "oci://test.com/wasm:v1",
						Type: extensions.PluginType_HTTP,
					}},
				},
			},
			chainType: FilterChainTypeHTTP,
			want:      true,
		},
		{
			desc: "wasm Network matches Network",
			wrapper: &TrafficExtensionWrapper{
				TrafficExtension: &extensions.TrafficExtension{
					FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
						Url:  "oci://test.com/wasm:v1",
						Type: extensions.PluginType_NETWORK,
					}},
				},
			},
			chainType: FilterChainTypeNetwork,
			want:      true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.desc, func(t *testing.T) {
			got := tc.wrapper.MatchType(tc.chainType)
			if got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMatchListener(t *testing.T) {
	cases := []struct {
		desc             string
		trafficExtension *TrafficExtensionWrapper
		proxyLabels      map[string]string
		listenerInfo     ListenerInfo
		want             bool
	}{
		{
			desc:             "match and selector are nil",
			trafficExtension: &TrafficExtensionWrapper{TrafficExtension: &extensions.TrafficExtension{Selector: nil, Match: nil}},
			proxyLabels:      map[string]string{"a": "b", "c": "d"},
			listenerInfo: ListenerInfo{
				Port:  1234,
				Class: networking.ListenerClassSidecarInbound,
			},
			want: true,
		},
		{
			desc: "only the workload selector is given",
			trafficExtension: &TrafficExtensionWrapper{TrafficExtension: &extensions.TrafficExtension{
				Selector: &v1beta1.WorkloadSelector{
					MatchLabels: map[string]string{"a": "b"},
				},
				Match: nil,
			}},
			proxyLabels: map[string]string{"a": "b", "c": "d"},
			listenerInfo: ListenerInfo{
				Port:  1234,
				Class: networking.ListenerClassSidecarInbound,
			},
			want: true,
		},
		{
			desc: "mismatched selector",
			trafficExtension: &TrafficExtensionWrapper{TrafficExtension: &extensions.TrafficExtension{
				Selector: &v1beta1.WorkloadSelector{
					MatchLabels: map[string]string{"e": "f"},
				},
				Match: nil,
			}},
			proxyLabels: map[string]string{"a": "b", "c": "d"},
			listenerInfo: ListenerInfo{
				Port:  1234,
				Class: networking.ListenerClassSidecarInbound,
			},
			want: false,
		},
		{
			desc: "default traffic selector value is matched with all the traffics",
			trafficExtension: &TrafficExtensionWrapper{TrafficExtension: &extensions.TrafficExtension{
				Selector: nil,
				Match: []*extensions.TrafficSelector{
					{},
				},
			}},
			proxyLabels: map[string]string{"a": "b", "c": "d"},
			listenerInfo: ListenerInfo{
				Port:  1234,
				Class: networking.ListenerClassSidecarInbound,
			},
			want: true,
		},
		{
			desc: "only workloadMode of the traffic selector is given",
			trafficExtension: &TrafficExtensionWrapper{TrafficExtension: &extensions.TrafficExtension{
				Selector: nil,
				Match: []*extensions.TrafficSelector{
					{
						Mode:  v1beta1.WorkloadMode_SERVER,
						Ports: nil,
					},
				},
			}},
			proxyLabels: map[string]string{"a": "b", "c": "d"},
			listenerInfo: ListenerInfo{
				Port:  1234,
				Class: networking.ListenerClassSidecarInbound,
			},
			want: true,
		},
		{
			desc: "workloadMode of the traffic selector and empty list of ports are given",
			trafficExtension: &TrafficExtensionWrapper{TrafficExtension: &extensions.TrafficExtension{
				Selector: nil,
				Match: []*extensions.TrafficSelector{
					{
						Mode:  v1beta1.WorkloadMode_SERVER,
						Ports: []*v1beta1.PortSelector{},
					},
				},
			}},
			proxyLabels: map[string]string{"a": "b", "c": "d"},
			listenerInfo: ListenerInfo{
				Port:  1234,
				Class: networking.ListenerClassSidecarInbound,
			},
			want: true,
		},
		{
			desc: "workloadMode of the traffic selector and numbered port are given",
			trafficExtension: &TrafficExtensionWrapper{TrafficExtension: &extensions.TrafficExtension{
				Selector: nil,
				Match: []*extensions.TrafficSelector{
					{
						Mode:  v1beta1.WorkloadMode_SERVER,
						Ports: []*v1beta1.PortSelector{{Number: 1234}},
					},
				},
			}},
			proxyLabels: map[string]string{"a": "b", "c": "d"},
			listenerInfo: ListenerInfo{
				Port:  1234,
				Class: networking.ListenerClassSidecarInbound,
			},
			want: true,
		},
		{
			desc: "workloadMode of the traffic selector and mismatched ports are given",
			trafficExtension: &TrafficExtensionWrapper{TrafficExtension: &extensions.TrafficExtension{
				Selector: nil,
				Match: []*extensions.TrafficSelector{
					{
						Mode:  v1beta1.WorkloadMode_SERVER,
						Ports: []*v1beta1.PortSelector{{Number: 1235}},
					},
				},
			}},
			proxyLabels: map[string]string{"a": "b", "c": "d"},
			listenerInfo: ListenerInfo{
				Port:  1234,
				Class: networking.ListenerClassSidecarInbound,
			},
			want: false,
		},
		{
			desc: "traffic selector is matched, but workload selector is not matched",
			trafficExtension: &TrafficExtensionWrapper{TrafficExtension: &extensions.TrafficExtension{
				Selector: &v1beta1.WorkloadSelector{
					MatchLabels: map[string]string{"e": "f"},
				},
				Match: []*extensions.TrafficSelector{
					{
						Mode:  v1beta1.WorkloadMode_SERVER,
						Ports: []*v1beta1.PortSelector{{Number: 1234}},
					},
				},
			}},
			proxyLabels: map[string]string{"a": "b", "c": "d"},
			listenerInfo: ListenerInfo{
				Port:  1234,
				Class: networking.ListenerClassSidecarInbound,
			},
			want: false,
		},
		{
			desc: "outbound traffic is matched with workloadMode CLIENT",
			trafficExtension: &TrafficExtensionWrapper{TrafficExtension: &extensions.TrafficExtension{
				Selector: nil,
				Match: []*extensions.TrafficSelector{
					{
						Mode:  v1beta1.WorkloadMode_CLIENT,
						Ports: []*v1beta1.PortSelector{{Number: 1234}},
					},
				},
			}},
			proxyLabels: map[string]string{"a": "b", "c": "d"},
			listenerInfo: ListenerInfo{
				Port:  1234,
				Class: networking.ListenerClassSidecarOutbound,
			},
			want: true,
		},
		{
			desc: "any traffic is matched with workloadMode CLIENT_AND_SERVER",
			trafficExtension: &TrafficExtensionWrapper{TrafficExtension: &extensions.TrafficExtension{
				Selector: nil,
				Match: []*extensions.TrafficSelector{
					{
						Mode:  v1beta1.WorkloadMode_CLIENT_AND_SERVER,
						Ports: []*v1beta1.PortSelector{{Number: 1234}},
					},
				},
			}},
			proxyLabels: map[string]string{"a": "b", "c": "d"},
			listenerInfo: ListenerInfo{
				Port:  1234,
				Class: networking.ListenerClassUndefined,
			},
			want: true,
		},
		{
			desc: "gateway is matched with workloadMode CLIENT",
			trafficExtension: &TrafficExtensionWrapper{TrafficExtension: &extensions.TrafficExtension{
				Selector: nil,
				Match: []*extensions.TrafficSelector{
					{
						Mode:  v1beta1.WorkloadMode_CLIENT,
						Ports: []*v1beta1.PortSelector{{Number: 1234}},
					},
				},
			}},
			proxyLabels: map[string]string{"a": "b", "c": "d"},
			listenerInfo: ListenerInfo{
				Port:  1234,
				Class: networking.ListenerClassGateway,
			},
			want: true,
		},
		{
			desc: "gateway is not matched with workloadMode SERVER",
			trafficExtension: &TrafficExtensionWrapper{TrafficExtension: &extensions.TrafficExtension{
				Selector: nil,
				Match: []*extensions.TrafficSelector{
					{
						Mode:  v1beta1.WorkloadMode_SERVER,
						Ports: []*v1beta1.PortSelector{{Number: 1234}},
					},
				},
			}},
			proxyLabels: map[string]string{"a": "b", "c": "d"},
			listenerInfo: ListenerInfo{
				Port:  1234,
				Class: networking.ListenerClassGateway,
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.desc, func(t *testing.T) {
			opts := WorkloadPolicyMatcher{
				WorkloadNamespace: "ns",
				WorkloadLabels:    tc.proxyLabels,
				IsWaypoint:        false,
				RootNamespace:     "istio-system",
			}
			got := tc.trafficExtension.MatchListener(opts, tc.listenerInfo)
			if tc.want != got {
				t.Errorf("MatchListener got %v want %v", got, tc.want)
			}
		})
	}
}

func TestDynamicModuleWrapper(t *testing.T) {
	wrap := func(module *extensions.DynamicModuleConfig) *TrafficExtensionWrapper {
		return convertToTrafficExtensionWrapper(config.Config{
			Meta: config.Meta{Name: "native", Namespace: "ns"},
			Spec: &extensions.TrafficExtension{FilterConfig: &extensions.TrafficExtension_DynamicModule{DynamicModule: module}},
		})
	}
	for _, typ := range []extensions.PluginType{extensions.PluginType_HTTP, extensions.PluginType_NETWORK} {
		t.Run(typ.String(), func(t *testing.T) {
			wrapper := wrap(&extensions.DynamicModuleConfig{Url: "oci://registry/native:v1", ImagePullSecret: "pull", Type: typ})
			if wrapper == nil {
				t.Fatal("missing wrapper")
			}
			assert.Equal(t, wrapper.GetDynamicModule().ImagePullSecret, "kubernetes://ns/pull")
			assert.Equal(t, wrapper.MatchType(FilterChainTypeAny), true)
			assert.Equal(t, wrapper.MatchType(FilterChainTypeHTTP), typ == extensions.PluginType_HTTP)
			assert.Equal(t, wrapper.MatchType(FilterChainTypeNetwork), typ == extensions.PluginType_NETWORK)
		})
	}
	for _, url := range []string{"127.0.0.1:5000/native:v1", "localhost:5000/native:v1"} {
		t.Run("schemeless registry with port "+url, func(t *testing.T) {
			wrapper := wrap(&extensions.DynamicModuleConfig{Url: url})
			if wrapper == nil {
				t.Fatal("missing wrapper")
			}
			filter, err := wrapper.BuildHTTPDynamicModuleFilter(nil)
			assert.NoError(t, err)
			assert.Equal(t, filter.GetDynamicModuleConfig().GetModule().GetRemote().GetHttpUri().GetUri(), "oci://"+url)
		})
	}
	t.Run("file with sha256 is discarded", func(t *testing.T) {
		if wrap(&extensions.DynamicModuleConfig{Url: "file:///opt/native.so", Sha256: strings.Repeat("a", 64)}) != nil {
			t.Fatal("expected Pilot to discard a file:// dynamic module with sha256")
		}
		if wrap(&extensions.DynamicModuleConfig{Url: "file:///opt/native.so"}) == nil {
			t.Fatal("expected Pilot to keep a file:// dynamic module without sha256")
		}
	})
	for name, url := range map[string]string{"missing URL": "", "invalid URL": "http://foo\x7fbar"} {
		t.Run(name, func(t *testing.T) {
			if wrap(&extensions.DynamicModuleConfig{Url: url}) != nil {
				t.Fatalf("expected Pilot to discard URL %q", url)
			}
		})
	}
	// Clearing an unresolvable pull secret would make the agent pull with its default credentials,
	// so the extension is discarded instead.
	for _, secret := range []string{"configmap://name", "other-ns/pull", "kubernetes://pull", "Pull"} {
		t.Run("invalid image pull secret "+secret+" is discarded", func(t *testing.T) {
			if wrap(&extensions.DynamicModuleConfig{Url: "oci://registry/native:v1", ImagePullSecret: secret}) != nil {
				t.Fatalf("expected Pilot to discard imagePullSecret %q", secret)
			}
		})
	}
}

// Wasm and dynamic modules must read a schemeless URL with a registry port the same way,
// as the OCI reference that validation accepts.
func TestWasmSchemelessRegistryWithPort(t *testing.T) {
	for _, url := range []string{"localhost:5000/wasm:v1", "127.0.0.1:5000/wasm:v1", "ghcr.io/istio/wasm:v1"} {
		t.Run(url, func(t *testing.T) {
			wrapper := convertToTrafficExtensionWrapper(config.Config{
				Meta: config.Meta{Name: "wasm", Namespace: "ns"},
				Spec: &extensions.TrafficExtension{FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{Url: url}}},
			})
			if wrapper == nil {
				t.Fatal("missing wrapper")
			}
			filter := wrapper.BuildHTTPWasmFilter()
			assert.Equal(t, filter.GetConfig().GetVmConfig().GetCode().GetRemote().GetHttpUri().GetUri(), "oci://"+url)
		})
	}
}

// DynamicModules are only sent to proxies that opted in with ISTIO_META_ENABLE_DYNAMIC_MODULES and run a
// version whose agent converts them. Both the listener (LDS) and ECDS-by-name paths apply the check.
func TestDynamicModuleProxyGate(t *testing.T) {
	dynamicModule := &TrafficExtensionWrapper{Name: "native", Namespace: "ns", TrafficExtension: &extensions.TrafficExtension{
		FilterConfig: &extensions.TrafficExtension_DynamicModule{DynamicModule: &extensions.DynamicModuleConfig{Url: "oci://registry/native:v1"}},
	}}
	wasm := &TrafficExtensionWrapper{Name: "wasm", Namespace: "ns", TrafficExtension: &extensions.TrafficExtension{
		FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{Url: "oci://registry/wasm:v1"}},
	}}
	ps := NewPushContext()
	ps.Mesh = &meshconfig.MeshConfig{RootNamespace: "istio-system"}
	ps.trafficExtensionsByNamespace = map[string][]*TrafficExtensionWrapper{"ns": {dynamicModule, wasm}}
	names := []types.NamespacedName{{Namespace: "ns", Name: "native"}, {Namespace: "ns", Name: "wasm"}}
	supported := &IstioVersion{Major: 1, Minor: 33, Patch: 0}
	for _, tc := range []struct {
		name    string
		version *IstioVersion
		optIn   bool
		want    []string
	}{
		{"not opted in", supported, false, []string{"wasm"}},
		{"not opted in newer proxy", &IstioVersion{Major: 1, Minor: 34, Patch: 1}, false, []string{"wasm"}},
		{"old proxy", &IstioVersion{Major: 1, Minor: 32, Patch: 5}, true, []string{"wasm"}},
		{"supported proxy", supported, true, []string{"native", "wasm"}},
		{"newer proxy", &IstioVersion{Major: 1, Minor: 34, Patch: 1}, true, []string{"native", "wasm"}},
		{"unknown version", ParseIstioVersion(""), true, []string{"wasm"}},
		{"unparseable version", ParseIstioVersion("unknown"), true, []string{"wasm"}},
		{"nil version", nil, true, []string{"wasm"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := &Proxy{ConfigNamespace: "ns", IstioVersion: tc.version, Metadata: &NodeMetadata{EnableDynamicModules: StringBool(tc.optIn)}}
			var byName []string
			for _, f := range ps.TrafficExtensionsByName(proxy, names) {
				byName = append(byName, f.Name)
			}
			assert.Equal(t, byName, tc.want)
			var byListener []string
			for _, f := range ps.TrafficExtensions(proxy)[extensions.TrafficExtension_UNSPECIFIED] {
				byListener = append(byListener, f.Name)
			}
			assert.Equal(t, byListener, tc.want)
		})
	}

	// A proxy in another namespace receives extensions from the root namespace, which applies mesh-wide.
	// The opt-in still applies to it, on both paths.
	crossNamespace := NewPushContext()
	crossNamespace.Mesh = &meshconfig.MeshConfig{RootNamespace: "istio-system"}
	rootDynamicModule, rootWasm := *dynamicModule, *wasm
	rootDynamicModule.Namespace, rootWasm.Namespace = "istio-system", "istio-system"
	crossNamespace.trafficExtensionsByNamespace = map[string][]*TrafficExtensionWrapper{"istio-system": {&rootDynamicModule, &rootWasm}}
	rootNames := []types.NamespacedName{{Namespace: "istio-system", Name: "native"}, {Namespace: "istio-system", Name: "wasm"}}
	for _, optIn := range []bool{false, true} {
		t.Run(fmt.Sprintf("cross namespace opt-in=%t", optIn), func(t *testing.T) {
			want := []string{"wasm"}
			if optIn {
				want = []string{"native", "wasm"}
			}
			proxy := &Proxy{ConfigNamespace: "other", IstioVersion: supported, Metadata: &NodeMetadata{EnableDynamicModules: StringBool(optIn)}}
			var byName []string
			for _, f := range crossNamespace.TrafficExtensionsByName(proxy, rootNames) {
				byName = append(byName, f.Name)
			}
			assert.Equal(t, byName, want)
			var byListener []string
			for _, f := range crossNamespace.TrafficExtensions(proxy)[extensions.TrafficExtension_UNSPECIFIED] {
				byListener = append(byListener, f.Name)
			}
			assert.Equal(t, byListener, want)
		})
	}
}
