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
	"reflect"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	. "github.com/onsi/gomega"
	"go.uber.org/atomic"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
	"k8s.io/apimachinery/pkg/types"

	extensions "istio.io/api/extensions/v1alpha1"
	"istio.io/api/label"
	meshconfig "istio.io/api/mesh/v1alpha1"
	networking "istio.io/api/networking/v1alpha3"
	securityBeta "istio.io/api/security/v1beta1"
	selectorpb "istio.io/api/type/v1beta1"
	"istio.io/istio/pilot/pkg/features"
	istionetworking "istio.io/istio/pilot/pkg/networking"
	"istio.io/istio/pilot/pkg/serviceregistry/provider"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/labels"
	"istio.io/istio/pkg/config/mesh"
	"istio.io/istio/pkg/config/mesh/meshwatcher"
	"istio.io/istio/pkg/config/protocol"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/config/visibility"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/maps"
	"istio.io/istio/pkg/model"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/protomarshal"
	"istio.io/istio/pkg/util/sets"
	"istio.io/istio/pkg/workloadapi"
)

func TestMergeUpdateRequest(t *testing.T) {
	push0 := &PushContext{}
	// trivially different push contexts just for testing
	push1 := &PushContext{ProxyStatus: make(map[string]map[string]ProxyPushStatus)}
	olderPush, newerPush := NewPushContext(), NewPushContext()
	olderPush.PushVersion, newerPush.PushVersion = "older", "newer"

	var t0 time.Time
	t1 := t0.Add(time.Minute)

	cases := []struct {
		name   string
		left   *PushRequest
		right  *PushRequest
		merged PushRequest
	}{
		{
			"left nil",
			nil,
			&PushRequest{Forced: true},
			PushRequest{Forced: true},
		},
		{
			"right nil",
			&PushRequest{Forced: true},
			nil,
			PushRequest{Forced: true},
		},
		{
			"simple merge",
			&PushRequest{
				Push:  push0,
				Start: t0,
				ConfigsUpdated: sets.Set[ConfigKey]{
					{Kind: kind.Kind(1), Namespace: "ns1"}: {},
				},
				Reason: NewReasonStats(ServiceUpdate, ServiceUpdate),
				Forced: true,
			},
			&PushRequest{
				Push:  push1,
				Start: t1,
				ConfigsUpdated: sets.Set[ConfigKey]{
					{Kind: kind.Kind(2), Namespace: "ns2"}: {},
				},
				Reason: NewReasonStats(EndpointUpdate),
				Forced: false,
			},
			PushRequest{
				Push:  push1,
				Start: t0,
				ConfigsUpdated: sets.Set[ConfigKey]{
					{Kind: kind.Kind(1), Namespace: "ns1"}: {},
					{Kind: kind.Kind(2), Namespace: "ns2"}: {},
				},
				Reason: NewReasonStats(ServiceUpdate, ServiceUpdate, EndpointUpdate),
				Forced: true,
			},
		},
		{
			"keep newer push context",
			&PushRequest{Push: newerPush},
			&PushRequest{Push: olderPush},
			PushRequest{Push: newerPush},
		},
		{
			"keep push context when other has none",
			&PushRequest{Push: push0},
			&PushRequest{},
			PushRequest{Push: push0},
		},
		{
			"skip config type merge: one empty",
			&PushRequest{ConfigsUpdated: nil, Forced: true},
			&PushRequest{ConfigsUpdated: sets.Set[ConfigKey]{{
				Kind: kind.Kind(2),
			}: {}}},
			PushRequest{ConfigsUpdated: sets.Set[ConfigKey]{{
				Kind: kind.Kind(2),
			}: {}}, Reason: nil, Forced: true},
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.left.CopyMerge(tt.right)
			if !reflect.DeepEqual(&tt.merged, got) {
				t.Fatalf("expected %v, got %v", &tt.merged, got)
			}
			got = tt.left.Merge(tt.right)
			if !reflect.DeepEqual(&tt.merged, got) {
				t.Fatalf("expected %v, got %v", &tt.merged, got)
			}
		})
	}
}

func TestConcurrentMerge(t *testing.T) {
	reqA := &PushRequest{Reason: make(ReasonStats)}
	reqB := &PushRequest{Reason: NewReasonStats(ServiceUpdate, ProxyUpdate)}
	for i := 0; i < 50; i++ {
		go func() {
			reqA.CopyMerge(reqB)
		}()
	}
	if reqA.Reason.Count() != 0 {
		t.Fatalf("reqA modified: %v", reqA.Reason)
	}
	if reqB.Reason.Count() != 2 {
		t.Fatalf("reqB modified: %v", reqB.Reason)
	}
}

func TestEnvoyFilters(t *testing.T) {
	envoyFilters := []*EnvoyFilterWrapper{
		convertToEnvoyFilterWrapper(&config.Config{
			Meta: config.Meta{
				Name:      "ef1",
				Namespace: "test-ns",
			},
			Spec: &networking.EnvoyFilter{
				WorkloadSelector: &networking.WorkloadSelector{
					Labels: map[string]string{"app": "v1"},
				},
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						ApplyTo: networking.EnvoyFilter_LISTENER,
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{
								ProxyVersion: "1\\.4.*",
							},
						},
						// we don't care about the patch content in this test, but it must be non-nil
						Patch: &networking.EnvoyFilter_Patch{},
					},
				},
			},
		}),
		convertToEnvoyFilterWrapper(&config.Config{
			Meta: config.Meta{
				Name:      "ef2",
				Namespace: "test-ns",
			},
			Spec: &networking.EnvoyFilter{
				WorkloadSelector: &networking.WorkloadSelector{
					Labels: map[string]string{"app": "v1"},
				},
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						ApplyTo: networking.EnvoyFilter_CLUSTER,
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{
								ProxyVersion: "1\\.4.*",
							},
						},
						// we don't care about the patch content in this test, but it must be non-nil
						Patch: &networking.EnvoyFilter_Patch{},
					},
				},
			},
		}),
		convertToEnvoyFilterWrapper(&config.Config{
			Meta: config.Meta{
				Name:      "ef-with-target-ref",
				Namespace: "test-ns",
			},
			Spec: &networking.EnvoyFilter{
				TargetRefs: []*selectorpb.PolicyTargetReference{
					{
						Group: "gateway.networking.k8s.io",
						Kind:  "Gateway",
						Name:  "gateway-1",
					},
				},
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						ApplyTo: networking.EnvoyFilter_CLUSTER,
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{
								ProxyVersion: "1\\.4.*",
							},
						},
						// we don't care about the patch content in this test, but it must be non-nil
						Patch: &networking.EnvoyFilter_Patch{},
					},
				},
			},
		}),
		convertToEnvoyFilterWrapper(&config.Config{
			Meta: config.Meta{
				Name:      "ef-for-waypoint",
				Namespace: "test-ns",
			},
			Spec: &networking.EnvoyFilter{
				TargetRefs: []*selectorpb.PolicyTargetReference{
					{
						Group: "gateway.networking.k8s.io",
						Kind:  "Gateway",
						Name:  "waypoint",
					},
				},
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						ApplyTo: networking.EnvoyFilter_CLUSTER,
						// we don't care about the patch content in this test, but it must be non-nil
						Patch: &networking.EnvoyFilter_Patch{},
					},
				},
			},
		}),
	}

	rootEnvoyFilters := []*EnvoyFilterWrapper{
		convertToEnvoyFilterWrapper(&config.Config{
			Meta: config.Meta{
				Name:      "ef-gatewayclass-root",
				Namespace: "istio-system",
			},
			Spec: &networking.EnvoyFilter{
				TargetRefs: []*selectorpb.PolicyTargetReference{
					{
						Group: "gateway.networking.k8s.io",
						Kind:  "GatewayClass",
						Name:  "istio-waypoint",
					},
				},
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						ApplyTo: networking.EnvoyFilter_HTTP_FILTER,
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{
								ProxyVersion: "1\\.4.*",
							},
						},
						// we don't care about the patch content in this test, but it must be non-nil
						Patch: &networking.EnvoyFilter_Patch{},
					},
				},
			},
		}),
	}

	push := &PushContext{
		Mesh: &meshconfig.MeshConfig{
			RootNamespace: "istio-system",
		},
		envoyFiltersByNamespace: map[string][]*EnvoyFilterWrapper{
			"istio-system": append(envoyFilters, rootEnvoyFilters...),
			"test-ns":      envoyFilters,
		},
	}

	if !push.HasEnvoyFilters("ef1", "test-ns") {
		t.Errorf("Check presence of EnvoyFilter ef1 at test-ns got false, want true")
	}
	if push.HasEnvoyFilters("ef3", "test-ns") {
		t.Errorf("Check presence of EnvoyFilter ef3 at test-ns got true, want false")
	}

	cases := []struct {
		name                      string
		proxy                     *Proxy
		expectedListenerPatches   int
		expectedClusterPatches    int
		expectedHTTPFilterPatches int
	}{
		{
			name: "proxy matches two envoyfilters",
			proxy: &Proxy{
				Labels:          map[string]string{"app": "v1"},
				Metadata:        &NodeMetadata{IstioVersion: "1.4.0", Labels: map[string]string{"app": "v1"}},
				ConfigNamespace: "test-ns",
			},
			expectedListenerPatches:   2,
			expectedClusterPatches:    2,
			expectedHTTPFilterPatches: 0,
		},
		{
			name: "proxy in root namespace matches an envoyfilter",
			proxy: &Proxy{
				Labels:          map[string]string{"app": "v1"},
				Metadata:        &NodeMetadata{IstioVersion: "1.4.0", Labels: map[string]string{"app": "v1"}},
				ConfigNamespace: "istio-system",
			},
			expectedListenerPatches:   1,
			expectedClusterPatches:    1,
			expectedHTTPFilterPatches: 0,
		},
		{
			name: "proxy matches no envoyfilter",
			proxy: &Proxy{
				Labels:          map[string]string{"app": "v2"},
				Metadata:        &NodeMetadata{IstioVersion: "1.4.0", Labels: map[string]string{"app": "v2"}},
				ConfigNamespace: "test-ns",
			},
			expectedListenerPatches:   0,
			expectedClusterPatches:    0,
			expectedHTTPFilterPatches: 0,
		},
		{
			name: "proxy matches envoyfilter in root ns",
			proxy: &Proxy{
				Labels:          map[string]string{"app": "v1"},
				Metadata:        &NodeMetadata{IstioVersion: "1.4.0", Labels: map[string]string{"app": "v1"}},
				ConfigNamespace: "test-n2",
			},
			expectedListenerPatches:   1,
			expectedClusterPatches:    1,
			expectedHTTPFilterPatches: 0,
		},
		{
			name: "proxy version matches no envoyfilters",
			proxy: &Proxy{
				Labels:          map[string]string{"app": "v1"},
				Metadata:        &NodeMetadata{IstioVersion: "1.3.0", Labels: map[string]string{"app": "v1"}},
				ConfigNamespace: "test-ns",
			},
			expectedListenerPatches:   0,
			expectedClusterPatches:    0,
			expectedHTTPFilterPatches: 0,
		},
		{
			name: "proxy matched target ref",
			proxy: &Proxy{
				Labels:          map[string]string{"gateway.networking.k8s.io/gateway-name": "gateway-1"},
				Metadata:        &NodeMetadata{IstioVersion: "1.4.0", Labels: map[string]string{"app": "v1"}},
				ConfigNamespace: "test-ns",
			},
			expectedListenerPatches:   0,
			expectedClusterPatches:    2,
			expectedHTTPFilterPatches: 0,
		},
		{
			name: "waypoint matched",
			proxy: &Proxy{
				Type:            model.Waypoint,
				Labels:          map[string]string{"gateway.networking.k8s.io/gateway-name": "waypoint"},
				Metadata:        &NodeMetadata{IstioVersion: "1.4.0", Labels: map[string]string{"app": "v1"}},
				ConfigNamespace: "test-ns",
			},
			expectedListenerPatches:   0,
			expectedClusterPatches:    2,
			expectedHTTPFilterPatches: 1,
		},
		{
			name: "waypoint matched gatewayclass in root namespace",
			proxy: &Proxy{
				Type:            model.Waypoint,
				Labels:          map[string]string{"gateway.networking.k8s.io/gateway-name": "istio-waypoint"},
				Metadata:        &NodeMetadata{IstioVersion: "1.4.0"},
				ConfigNamespace: "test-ns",
			},
			expectedListenerPatches:   0,
			expectedClusterPatches:    0,
			expectedHTTPFilterPatches: 1,
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			filter := push.EnvoyFilters(tt.proxy)
			if filter == nil {
				if tt.expectedClusterPatches != 0 || tt.expectedListenerPatches != 0 || tt.expectedHTTPFilterPatches != 0 {
					t.Errorf("Got no envoy filter")
				}
				return
			}
			if len(filter.Patches[networking.EnvoyFilter_CLUSTER]) != tt.expectedClusterPatches {
				t.Errorf("Expect %d envoy filter cluster patches, but got %d", tt.expectedClusterPatches, len(filter.Patches[networking.EnvoyFilter_CLUSTER]))
			}
			if len(filter.Patches[networking.EnvoyFilter_LISTENER]) != tt.expectedListenerPatches {
				t.Errorf("Expect %d envoy filter listener patches, but got %d", tt.expectedListenerPatches, len(filter.Patches[networking.EnvoyFilter_LISTENER]))
			}
			if len(filter.Patches[networking.EnvoyFilter_HTTP_FILTER]) != tt.expectedHTTPFilterPatches {
				t.Errorf("Expect %d envoy filter http filter patches, but got %d", tt.expectedHTTPFilterPatches, len(filter.Patches[networking.EnvoyFilter_HTTP_FILTER]))
			}
		})
	}
}

func TestEnvoyFilterOrder(t *testing.T) {
	env := &Environment{}
	store := NewFakeStore()
	go store.Run(test.NewStop(t))

	ctime := time.Now()

	envoyFilters := []config.Config{
		{
			Meta: config.Meta{Name: "default-priority", Namespace: "testns-1", GroupVersionKind: gvk.EnvoyFilter},
			Spec: &networking.EnvoyFilter{
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
		{
			Meta: config.Meta{Name: "default-priority", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter},
			Spec: &networking.EnvoyFilter{
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
		{
			Meta: config.Meta{Name: "b-medium-priority", Namespace: "testns-1", GroupVersionKind: gvk.EnvoyFilter, CreationTimestamp: ctime},
			Spec: &networking.EnvoyFilter{
				Priority: 10,
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
		{
			Meta: config.Meta{Name: "a-medium-priority", Namespace: "testns-1", GroupVersionKind: gvk.EnvoyFilter, CreationTimestamp: ctime},
			Spec: &networking.EnvoyFilter{
				Priority: 10,
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
		{
			Meta: config.Meta{Name: "b-medium-priority", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter, CreationTimestamp: ctime},
			Spec: &networking.EnvoyFilter{
				Priority: 10,
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
		{
			Meta: config.Meta{Name: "a-medium-priority", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter, CreationTimestamp: ctime},
			Spec: &networking.EnvoyFilter{
				Priority: 10,
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
		{
			Meta: config.Meta{Name: "a-low-priority", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter, CreationTimestamp: time.Now()},
			Spec: &networking.EnvoyFilter{
				Priority: 20,
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
		{
			Meta: config.Meta{Name: "b-low-priority", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter, CreationTimestamp: ctime},
			Spec: &networking.EnvoyFilter{
				Priority: 20,
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
		{
			Meta: config.Meta{Name: "high-priority", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter},
			Spec: &networking.EnvoyFilter{
				Priority: -1,
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
		{
			Meta: config.Meta{Name: "super-high-priority", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter},
			Spec: &networking.EnvoyFilter{
				Priority: -10,
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
	}

	expectedns := []string{
		"testns/super-high-priority", "testns/high-priority", "testns/default-priority", "testns/a-medium-priority",
		"testns/b-medium-priority", "testns/b-low-priority", "testns/a-low-priority",
	}

	expectedns1 := []string{"testns-1/default-priority", "testns-1/a-medium-priority", "testns-1/b-medium-priority"}

	for _, cfg := range envoyFilters {
		_, _ = store.Create(cfg)
	}
	env.ConfigStore = store
	m := mesh.DefaultMeshConfig()
	env.Watcher = meshwatcher.NewTestWatcher(m)
	env.Init()

	// Init a new push context
	pc := NewPushContext()
	pc.initEnvoyFilters(env, nil, nil)
	gotns := make([]string, 0)
	for _, filter := range pc.envoyFiltersByNamespace["testns"] {
		gotns = append(gotns, filter.Keys()...)
	}
	gotns1 := make([]string, 0)
	for _, filter := range pc.envoyFiltersByNamespace["testns-1"] {
		gotns1 = append(gotns1, filter.Keys()...)
	}
	if !reflect.DeepEqual(expectedns, gotns) {
		t.Errorf("Envoy filters are not ordered as expected. expected: %v got: %v", expectedns, gotns)
	}
	if !reflect.DeepEqual(expectedns1, gotns1) {
		t.Errorf("Envoy filters are not ordered as expected. expected: %v got: %v", expectedns1, gotns1)
	}
}

func buildPatchStruct(config string) *structpb.Struct {
	val := &structpb.Struct{}
	_ = protomarshal.UnmarshalString(config, val)
	return val
}

func TestEnvoyFilterOrderAcrossNamespaces(t *testing.T) {
	env := &Environment{}
	store := NewFakeStore()
	go store.Run(test.NewStop(t))

	proxy := &Proxy{
		Metadata:        &NodeMetadata{IstioVersion: "foobar"},
		Labels:          map[string]string{"app": "v1"},
		ConfigNamespace: "test-ns",
	}

	envoyFilters := []config.Config{
		{
			Meta: config.Meta{Name: "filter-1", Namespace: "test-ns", GroupVersionKind: gvk.EnvoyFilter},
			Spec: &networking.EnvoyFilter{
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						ApplyTo: networking.EnvoyFilter_HTTP_FILTER,
						Patch: &networking.EnvoyFilter_Patch{
							Operation: networking.EnvoyFilter_Patch_INSERT_BEFORE,
							Value:     buildPatchStruct(`{"name": "filter-1"}`),
						},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
				Priority: -5,
			},
		},
		{
			Meta: config.Meta{Name: "filter-2", Namespace: "istio-system", GroupVersionKind: gvk.EnvoyFilter},
			Spec: &networking.EnvoyFilter{
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						ApplyTo: networking.EnvoyFilter_HTTP_FILTER,
						Patch: &networking.EnvoyFilter_Patch{
							Operation: networking.EnvoyFilter_Patch_INSERT_BEFORE,
							Value:     buildPatchStruct(`{"name": "filter-2"}`),
						},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
				Priority: -1,
			},
		},
	}

	expectedFilterOrder := []string{"test-ns/filter-1", "istio-system/filter-2"}
	for _, cfg := range envoyFilters {
		_, _ = store.Create(cfg)
	}
	env.ConfigStore = store
	m := mesh.DefaultMeshConfig()
	m.RootNamespace = "istio-system"
	env.Watcher = meshwatcher.NewTestWatcher(m)
	env.Init()

	// Init a new push context
	pc := NewPushContext()
	pc.Mesh = m
	pc.initEnvoyFilters(env, nil, nil)
	got := make([]string, 0)
	efs := pc.EnvoyFilters(proxy)
	for _, filter := range efs.Patches[networking.EnvoyFilter_HTTP_FILTER] {
		got = append(got, filter.Namespace+"/"+filter.Name)
	}
	if !slices.Equal(expectedFilterOrder, got) {
		t.Errorf("Envoy filters are not ordered as expected. expected: %v got: %v", expectedFilterOrder, got)
	}
}

func TestEnvoyFilterUpdate(t *testing.T) {
	ctime := time.Now()

	initialEnvoyFilters := []config.Config{
		{
			Meta: config.Meta{Name: "default-priority", Namespace: "testns-1", GroupVersionKind: gvk.EnvoyFilter},
			Spec: &networking.EnvoyFilter{
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
		{
			Meta: config.Meta{Name: "default-priority", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter},
			Spec: &networking.EnvoyFilter{
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
		{
			Meta: config.Meta{Name: "b-medium-priority", Namespace: "testns-1", GroupVersionKind: gvk.EnvoyFilter, CreationTimestamp: ctime},
			Spec: &networking.EnvoyFilter{
				Priority: 10,
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
		{
			Meta: config.Meta{Name: "a-medium-priority", Namespace: "testns-1", GroupVersionKind: gvk.EnvoyFilter, CreationTimestamp: ctime},
			Spec: &networking.EnvoyFilter{
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
		{
			Meta: config.Meta{Name: "b-medium-priority", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter, CreationTimestamp: ctime},
			Spec: &networking.EnvoyFilter{
				Priority: 10,
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
		{
			Meta: config.Meta{Name: "a-medium-priority", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter, CreationTimestamp: ctime},
			Spec: &networking.EnvoyFilter{
				Priority: 10,
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
		{
			Meta: config.Meta{Name: "a-low-priority", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter, CreationTimestamp: time.Now()},
			Spec: &networking.EnvoyFilter{
				Priority: 20,
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
		{
			Meta: config.Meta{Name: "b-low-priority", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter, CreationTimestamp: ctime},
			Spec: &networking.EnvoyFilter{
				Priority: 20,
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
		{
			Meta: config.Meta{Name: "high-priority", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter},
			Spec: &networking.EnvoyFilter{
				Priority: -1,
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
		{
			Meta: config.Meta{Name: "super-high-priority", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter},
			Spec: &networking.EnvoyFilter{
				Priority: -10,
				ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
					{
						Patch: &networking.EnvoyFilter_Patch{},
						Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
							Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobar`},
						},
					},
				},
			},
		},
	}

	cases := []struct {
		name    string
		creates []config.Config
		updates []config.Config
		deletes []ConfigKey
	}{
		{
			name: "create one",
			creates: []config.Config{
				{
					Meta: config.Meta{Name: "default-priority-2", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter},
					Spec: &networking.EnvoyFilter{
						ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
							{
								Patch: &networking.EnvoyFilter_Patch{},
								Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
									Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobaz`},
								},
							},
						},
					},
				},
			},
			updates: []config.Config{},
			deletes: []ConfigKey{},
		},
		{
			name:    "update one",
			creates: []config.Config{},
			updates: []config.Config{
				{
					Meta: config.Meta{Name: "default-priority", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter},
					Spec: &networking.EnvoyFilter{
						ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
							{
								Patch: &networking.EnvoyFilter_Patch{},
								Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
									Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobaz`},
								},
							},
						},
					},
				},
			},
			deletes: []ConfigKey{},
		},
		{
			name:    "delete one",
			creates: []config.Config{},
			updates: []config.Config{},
			deletes: []ConfigKey{{Kind: kind.EnvoyFilter, Name: "default-priority", Namespace: "testns"}},
		},
		{
			name: "create and delete one same namespace",
			creates: []config.Config{
				{
					Meta: config.Meta{Name: "default-priority-2", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter},
					Spec: &networking.EnvoyFilter{
						ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
							{
								Patch: &networking.EnvoyFilter_Patch{},
								Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
									Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobaz`},
								},
							},
						},
					},
				},
			},
			updates: []config.Config{},
			deletes: []ConfigKey{{Kind: kind.EnvoyFilter, Name: "default-priority", Namespace: "testns"}},
		},
		{
			name: "create and delete one different namespace",
			creates: []config.Config{
				{
					Meta: config.Meta{Name: "default-priority-2", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter},
					Spec: &networking.EnvoyFilter{
						ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
							{
								Patch: &networking.EnvoyFilter_Patch{},
								Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
									Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobaz`},
								},
							},
						},
					},
				},
			},
			updates: []config.Config{},
			deletes: []ConfigKey{{Kind: kind.EnvoyFilter, Name: "default-priority", Namespace: "testns-1"}},
		},
		{
			name: "create, update delete",
			creates: []config.Config{
				{
					Meta: config.Meta{Name: "default-priority-2", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter},
					Spec: &networking.EnvoyFilter{
						ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
							{
								Patch: &networking.EnvoyFilter_Patch{},
								Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
									Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobaz`},
								},
							},
						},
					},
				},
				{
					Meta: config.Meta{Name: "default-priority-3", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter},
					Spec: &networking.EnvoyFilter{
						ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
							{
								Patch: &networking.EnvoyFilter_Patch{},
								Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
									Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobaz`},
								},
							},
						},
					},
				},
			},
			updates: []config.Config{
				{
					Meta: config.Meta{Name: "default-priority", Namespace: "testns", GroupVersionKind: gvk.EnvoyFilter},
					Spec: &networking.EnvoyFilter{
						ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
							{
								Patch: &networking.EnvoyFilter_Patch{},
								Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
									Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobaz`},
								},
							},
						},
					},
				},
				{
					Meta: config.Meta{Name: "default-priority", Namespace: "testns-1", GroupVersionKind: gvk.EnvoyFilter},
					Spec: &networking.EnvoyFilter{
						ConfigPatches: []*networking.EnvoyFilter_EnvoyConfigObjectPatch{
							{
								Patch: &networking.EnvoyFilter_Patch{},
								Match: &networking.EnvoyFilter_EnvoyConfigObjectMatch{
									Proxy: &networking.EnvoyFilter_ProxyMatch{ProxyVersion: `foobaz`},
								},
							},
						},
					},
				},
			},
			deletes: []ConfigKey{{Kind: kind.EnvoyFilter, Name: "b-medium-priority", Namespace: "testns-1"}},
		},
		{
			name:    "delete entire namespace",
			creates: []config.Config{},
			updates: []config.Config{},
			deletes: []ConfigKey{
				{Kind: kind.EnvoyFilter, Name: "default-priority", Namespace: "testns-1"},
				{Kind: kind.EnvoyFilter, Name: "b-medium-priority", Namespace: "testns-1"},
				{Kind: kind.EnvoyFilter, Name: "a-medium-priority", Namespace: "testns-1"},
			},
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			env := &Environment{}
			store := NewFakeStore()
			go store.Run(test.NewStop(t))
			for _, cfg := range initialEnvoyFilters {
				_, _ = store.Create(cfg)
			}
			env.ConfigStore = store
			m := mesh.DefaultMeshConfig()
			env.Watcher = meshwatcher.NewTestWatcher(m)
			env.Init()

			// Init a new push context
			pc1 := NewPushContext()
			pc1.initEnvoyFilters(env, nil, nil)

			// Update store with incoming changes
			creates := map[ConfigKey]config.Config{}
			for _, cfg := range tt.creates {
				if _, err := store.Create(cfg); err != nil {
					t.Errorf("Error creating config %s/%s", cfg.Namespace, cfg.Name)
				}
				creates[ConfigKey{Name: cfg.Name, Namespace: cfg.Namespace, Kind: kind.EnvoyFilter}] = cfg
			}
			updates := map[ConfigKey]config.Config{}
			for _, cfg := range tt.updates {
				if _, err := store.Update(cfg); err != nil {
					t.Errorf("Error updating config %s/%s", cfg.Namespace, cfg.Name)
				}
				updates[ConfigKey{Name: cfg.Name, Namespace: cfg.Namespace, Kind: kind.EnvoyFilter}] = cfg
			}
			deletes := sets.Set[ConfigKey]{}
			for _, key := range tt.deletes {
				store.Delete(gvk.EnvoyFilter, key.Name, key.Namespace, nil)
				deletes.Insert(key)
			}

			createSet := sets.New(maps.Keys(creates)...)
			updateSet := sets.New(maps.Keys(updates)...)
			changes := deletes.Union(createSet).Union(updateSet)
			changedKeys := sets.New(slices.Map(changes.UnsortedList(), func(key ConfigKey) types.NamespacedName {
				return types.NamespacedName{Namespace: key.Namespace, Name: key.Name}
			})...)

			pc2 := NewPushContext()
			pc2.initEnvoyFilters(env, changedKeys, pc1.envoyFiltersByNamespace)

			total2 := 0
			for ns, envoyFilters := range pc2.envoyFiltersByNamespace {
				total2 += len(envoyFilters)
				for _, ef := range envoyFilters {
					key := ConfigKey{Kind: kind.EnvoyFilter, Namespace: ns, Name: ef.Name}
					previousVersion := slices.FindFunc(pc1.envoyFiltersByNamespace[ns], func(e *EnvoyFilterWrapper) bool {
						return e.Name == ef.Name
					})
					switch {
					// Newly created Envoy filter.
					case createSet.Contains(key):
						cfg := creates[key]
						// If the filter is newly created, it should not have a previous version.
						if previousVersion != nil {
							t.Errorf("Created Envoy filter %s/%s already existed", ns, ef.Name)
						}
						// Validate that the generated filter is the same as the one created.
						if !reflect.DeepEqual(ef, convertToEnvoyFilterWrapper(&cfg)) {
							t.Errorf("Unexpected envoy filter generated %s/%s", ns, ef.Name)
						}
					// Updated Envoy filter.
					case updateSet.Contains(key):
						cfg := updates[key]
						// If the filter is updated, it should have a previous version.
						if previousVersion == nil {
							t.Errorf("Updated Envoy filter %s/%s did not exist", ns, ef.Name)
						} else if reflect.DeepEqual(*previousVersion, ef) {
							// Validate that the generated filter is different from the previous version.
							t.Errorf("Envoy filter %s/%s was not updated", ns, ef.Name)
						}
						// Validate that the generated filter is the same as the one updated.
						if !reflect.DeepEqual(ef, convertToEnvoyFilterWrapper(&cfg)) {
							t.Errorf("Unexpected envoy filter generated %s/%s", ns, ef.Name)
						}
					// Deleted Envoy filter.
					case deletes.Contains(key):
						t.Errorf("Found deleted EnvoyFilter %s/%s", ns, ef.Name)
					// Unchanged Envoy filter.
					default:
						if previousVersion == nil {
							t.Errorf("Unchanged EnvoyFilter was not previously found %s/%s", ns, ef.Name)
						} else {
							if *previousVersion != ef {
								// Validate that Unchanged filter is not regenerated when config optimization is enabled.
								t.Errorf("Unchanged EnvoyFilter is different from original %s/%s", ns, ef.Name)
							}
							if !reflect.DeepEqual(*previousVersion, ef) {
								t.Errorf("Envoy filter %s/%s has unexpected change", ns, ef.Name)
							}
						}
					}
				}
			}

			total1 := 0
			// Validate that empty namespace is deleted when all filters in that namespace are deleted.
			for ns, envoyFilters := range pc1.envoyFiltersByNamespace {
				total1 += len(envoyFilters)
				deleted := 0
				for _, ef := range envoyFilters {
					key := ConfigKey{Kind: kind.EnvoyFilter, Namespace: ns, Name: ef.Name}
					if deletes.Contains(key) {
						deleted++
					}
				}

				if deleted == len(envoyFilters) {
					if _, ok := pc2.envoyFiltersByNamespace[ns]; ok {
						t.Errorf("Empty Namespace %s was not deleted", ns)
					}
				}
			}

			if total2 != total1+len(tt.creates)-len(tt.deletes) {
				t.Errorf("Expected %d envoy filters, found %d", total1+len(tt.creates)-len(tt.deletes), total2)
			}
		})
	}
}

func TestTrafficExtensions(t *testing.T) {
	env := &Environment{}
	store := NewFakeStore()
	go store.Run(test.NewStop(t))

	trafficExtensions := map[string]config.Config{
		"invalid-type": {
			Meta: config.Meta{Name: "invalid-type", Namespace: constants.IstioSystemNamespace, GroupVersionKind: gvk.TrafficExtension},
			Spec: &networking.DestinationRule{},
		},
		"both-wasm-and-lua": {
			Meta: config.Meta{Name: "both-wasm-and-lua", Namespace: constants.IstioSystemNamespace, GroupVersionKind: gvk.TrafficExtension},
			Spec: &extensions.TrafficExtension{
				Phase:    extensions.TrafficExtension_AUTHN,
				Priority: &wrapperspb.Int32Value{Value: 5},
				// Note: oneof FilterConfig cannot hold both Wasm and Lua; use empty URL to test invalid config rejection
				FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
					Url: "", // Empty URL makes this invalid and should be rejected
				}},
			},
		},
		"authn-lua-low-prio-all": {
			Meta: config.Meta{Name: "authn-lua-low-prio-all", Namespace: "testns-1", GroupVersionKind: gvk.TrafficExtension},
			Spec: &extensions.TrafficExtension{
				Phase:    extensions.TrafficExtension_AUTHN,
				Priority: &wrapperspb.Int32Value{Value: 10},
				FilterConfig: &extensions.TrafficExtension_Lua{Lua: &extensions.LuaConfig{
					InlineCode: "function envoy_on_request(request_handle) end",
				}},
			},
		},
		"authn-wasm-low-prio-all": {
			Meta: config.Meta{Name: "authn-wasm-low-prio-all", Namespace: "testns-1", GroupVersionKind: gvk.TrafficExtension},
			Spec: &extensions.TrafficExtension{
				Phase:    extensions.TrafficExtension_AUTHN,
				Priority: &wrapperspb.Int32Value{Value: 10},
				FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
					Url: "file:///etc/istio/filters/authn.wasm",
					PluginConfig: &structpb.Struct{
						Fields: map[string]*structpb.Value{
							"test": {
								Kind: &structpb.Value_StringValue{StringValue: "test"},
							},
						},
					},
					Sha256: "f2ca1bb6c7e907d06dafe4687e579fce76b37e4e93b7605022da52e6ccc26fd2",
				}},
			},
		},
		"authn-wasm-low-prio-all-network": {
			Meta: config.Meta{Name: "authn-wasm-low-prio-all-network", Namespace: "testns-1", GroupVersionKind: gvk.TrafficExtension},
			Spec: &extensions.TrafficExtension{
				Phase:    extensions.TrafficExtension_AUTHN,
				Priority: &wrapperspb.Int32Value{Value: 10},
				FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
					Type:   extensions.PluginType_NETWORK,
					Url:    "file:///etc/istio/filters/authn.wasm",
					Sha256: "f2ca1bb6c7e907d06dafe4687e579fce76b37e4e93b7605022da52e6ccc26fd2",
				}},
			},
		},
		"global-authn-lua-low-prio-ingress": {
			Meta: config.Meta{Name: "global-authn-lua-low-prio-ingress", Namespace: constants.IstioSystemNamespace, GroupVersionKind: gvk.TrafficExtension},
			Spec: &extensions.TrafficExtension{
				Phase:    extensions.TrafficExtension_AUTHN,
				Priority: &wrapperspb.Int32Value{Value: 5},
				Selector: &selectorpb.WorkloadSelector{
					MatchLabels: map[string]string{
						"istio": "ingressgateway",
					},
				},
				FilterConfig: &extensions.TrafficExtension_Lua{Lua: &extensions.LuaConfig{
					InlineCode: "function envoy_on_request(request_handle) end",
				}},
			},
		},
		"authn-lua-med-prio-all": {
			Meta: config.Meta{Name: "authn-lua-med-prio-all", Namespace: "testns-1", GroupVersionKind: gvk.TrafficExtension},
			Spec: &extensions.TrafficExtension{
				Phase:    extensions.TrafficExtension_AUTHN,
				Priority: &wrapperspb.Int32Value{Value: 50},
				FilterConfig: &extensions.TrafficExtension_Lua{Lua: &extensions.LuaConfig{
					InlineCode: "function envoy_on_request(request_handle) end",
				}},
			},
		},
		"global-authn-wasm-high-prio-app": {
			Meta: config.Meta{Name: "global-authn-wasm-high-prio-app", Namespace: constants.IstioSystemNamespace, GroupVersionKind: gvk.TrafficExtension},
			Spec: &extensions.TrafficExtension{
				Phase:    extensions.TrafficExtension_AUTHN,
				Priority: &wrapperspb.Int32Value{Value: 1000},
				Selector: &selectorpb.WorkloadSelector{
					MatchLabels: map[string]string{
						"app": "productpage",
					},
				},
				Match: []*extensions.TrafficSelector{
					{
						Mode:  selectorpb.WorkloadMode_SERVER,
						Ports: []*selectorpb.PortSelector{{Number: 1234}},
					},
				},
				FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
					Url: "oci://example.com/filter:v1",
				}},
			},
		},
		"global-authz-lua-med-prio-app": {
			Meta: config.Meta{Name: "global-authz-lua-med-prio-app", Namespace: constants.IstioSystemNamespace, GroupVersionKind: gvk.TrafficExtension},
			Spec: &extensions.TrafficExtension{
				Phase:    extensions.TrafficExtension_AUTHZ,
				Priority: &wrapperspb.Int32Value{Value: 50},
				Selector: &selectorpb.WorkloadSelector{
					MatchLabels: map[string]string{
						"app": "productpage",
					},
				},
				Match: []*extensions.TrafficSelector{
					{
						Mode:  selectorpb.WorkloadMode_SERVER,
						Ports: []*selectorpb.PortSelector{{Number: 1235}},
					},
				},
				FilterConfig: &extensions.TrafficExtension_Lua{Lua: &extensions.LuaConfig{
					InlineCode: "function envoy_on_request(request_handle) end",
				}},
			},
		},
		"authz-wasm-high-prio-ingress": {
			Meta: config.Meta{Name: "authz-wasm-high-prio-ingress", Namespace: "testns-2", GroupVersionKind: gvk.TrafficExtension},
			Spec: &extensions.TrafficExtension{
				Phase:    extensions.TrafficExtension_AUTHZ,
				Priority: &wrapperspb.Int32Value{Value: 1000},
				FilterConfig: &extensions.TrafficExtension_Wasm{Wasm: &extensions.WasmConfig{
					Url: "oci://example.com/authz:v1",
				}},
			},
		},
	}

	testCases := []struct {
		name               string
		node               *Proxy
		listenerInfo       ListenerInfo
		chainType          FilterChainType
		expectedExtensions map[extensions.TrafficExtension_ExecutionPhase][]*TrafficExtensionWrapper
	}{
		{
			name: "nomatch",
			node: &Proxy{
				ConfigNamespace: "other",
				Metadata:        &NodeMetadata{},
			},
			listenerInfo:       ListenerInfo{},
			chainType:          FilterChainTypeHTTP,
			expectedExtensions: map[extensions.TrafficExtension_ExecutionPhase][]*TrafficExtensionWrapper{},
		},
		{
			name: "ingress",
			node: &Proxy{
				ConfigNamespace: "other",
				Labels: map[string]string{
					"istio": "ingressgateway",
				},
				Metadata: &NodeMetadata{
					Labels: map[string]string{
						"istio": "ingressgateway",
					},
				},
			},
			listenerInfo: ListenerInfo{},
			chainType:    FilterChainTypeHTTP,
			expectedExtensions: map[extensions.TrafficExtension_ExecutionPhase][]*TrafficExtensionWrapper{
				extensions.TrafficExtension_AUTHN: {
					convertToTrafficExtensionWrapper(trafficExtensions["global-authn-lua-low-prio-ingress"]),
				},
			},
		},
		{
			name: "ingress-testns-1",
			node: &Proxy{
				ConfigNamespace: "testns-1",
				Labels: map[string]string{
					"istio": "ingressgateway",
				},
				Metadata: &NodeMetadata{
					Labels: map[string]string{
						"istio": "ingressgateway",
					},
				},
			},
			listenerInfo: ListenerInfo{},
			chainType:    FilterChainTypeHTTP,
			expectedExtensions: map[extensions.TrafficExtension_ExecutionPhase][]*TrafficExtensionWrapper{
				extensions.TrafficExtension_AUTHN: {
					convertToTrafficExtensionWrapper(trafficExtensions["authn-lua-med-prio-all"]),
					convertToTrafficExtensionWrapper(trafficExtensions["authn-lua-low-prio-all"]),
					convertToTrafficExtensionWrapper(trafficExtensions["authn-wasm-low-prio-all"]),
					convertToTrafficExtensionWrapper(trafficExtensions["global-authn-lua-low-prio-ingress"]),
				},
			},
		},
		{
			name: "ingress-testns-1-network",
			node: &Proxy{
				ConfigNamespace: "testns-1",
				Labels: map[string]string{
					"istio": "ingressgateway",
				},
				Metadata: &NodeMetadata{
					Labels: map[string]string{
						"istio": "ingressgateway",
					},
				},
			},
			listenerInfo: ListenerInfo{},
			chainType:    FilterChainTypeNetwork,
			expectedExtensions: map[extensions.TrafficExtension_ExecutionPhase][]*TrafficExtensionWrapper{
				extensions.TrafficExtension_AUTHN: {
					convertToTrafficExtensionWrapper(trafficExtensions["authn-wasm-low-prio-all-network"]),
				},
			},
		},
		{
			name: "ingress-testns-1-any",
			node: &Proxy{
				ConfigNamespace: "testns-1",
				Labels: map[string]string{
					"istio": "ingressgateway",
				},
				Metadata: &NodeMetadata{
					Labels: map[string]string{
						"istio": "ingressgateway",
					},
				},
			},
			listenerInfo: ListenerInfo{},
			chainType:    FilterChainTypeAny,
			expectedExtensions: map[extensions.TrafficExtension_ExecutionPhase][]*TrafficExtensionWrapper{
				extensions.TrafficExtension_AUTHN: {
					convertToTrafficExtensionWrapper(trafficExtensions["authn-lua-med-prio-all"]),
					convertToTrafficExtensionWrapper(trafficExtensions["authn-lua-low-prio-all"]),
					convertToTrafficExtensionWrapper(trafficExtensions["authn-wasm-low-prio-all"]),
					convertToTrafficExtensionWrapper(trafficExtensions["authn-wasm-low-prio-all-network"]),
					convertToTrafficExtensionWrapper(trafficExtensions["global-authn-lua-low-prio-ingress"]),
				},
			},
		},
		{
			name: "testns-2",
			node: &Proxy{
				ConfigNamespace: "testns-2",
				Labels: map[string]string{
					"app": "productpage",
				},
				Metadata: &NodeMetadata{
					Labels: map[string]string{
						"app": "productpage",
					},
				},
			},
			listenerInfo: ListenerInfo{},
			chainType:    FilterChainTypeHTTP,
			expectedExtensions: map[extensions.TrafficExtension_ExecutionPhase][]*TrafficExtensionWrapper{
				extensions.TrafficExtension_AUTHN: {
					convertToTrafficExtensionWrapper(trafficExtensions["global-authn-wasm-high-prio-app"]),
				},
				extensions.TrafficExtension_AUTHZ: {
					convertToTrafficExtensionWrapper(trafficExtensions["authz-wasm-high-prio-ingress"]),
					convertToTrafficExtensionWrapper(trafficExtensions["global-authz-lua-med-prio-app"]),
				},
			},
		},
		{
			// Detailed tests regarding TrafficSelector are in extension_test.go
			// Just test the integrity here.
			// This testcase is identical with "testns-2", but `listenerInfo` is specified.
			// 1. `global-authn-wasm-high-prio-app` matched, because it has a port matching clause with "1234"
			// 2. `authz-wasm-high-prio-ingress` matched, because it does not have any `match` clause
			// 3. `global-authz-lua-med-prio-app` not matched, because it has a port matching clause with "1235"
			name: "testns-2-with-port-match",
			node: &Proxy{
				ConfigNamespace: "testns-2",
				Labels: map[string]string{
					"app": "productpage",
				},
				Metadata: &NodeMetadata{
					Labels: map[string]string{
						"app": "productpage",
					},
				},
			},
			listenerInfo: ListenerInfo{
				Port:  1234,
				Class: istionetworking.ListenerClassSidecarInbound,
			},
			chainType: FilterChainTypeHTTP,
			expectedExtensions: map[extensions.TrafficExtension_ExecutionPhase][]*TrafficExtensionWrapper{
				extensions.TrafficExtension_AUTHN: {
					convertToTrafficExtensionWrapper(trafficExtensions["global-authn-wasm-high-prio-app"]),
				},
				extensions.TrafficExtension_AUTHZ: {
					convertToTrafficExtensionWrapper(trafficExtensions["authz-wasm-high-prio-ingress"]),
				},
			},
		},
	}

	for _, config := range trafficExtensions {
		store.Create(config)
	}
	env.ConfigStore = store
	m := mesh.DefaultMeshConfig()
	env.Watcher = meshwatcher.NewTestWatcher(m)
	env.Init()

	// Init a new push context
	pc := NewPushContext()
	pc.Mesh = m
	pc.initTrafficExtensions(env)

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := pc.TrafficExtensionsByListenerInfo(tc.node, tc.listenerInfo, tc.chainType)
			if !reflect.DeepEqual(tc.expectedExtensions, result) {
				t.Errorf("TrafficExtensions did not match expectations\n\ngot: %v\n\nexpected: %v", result, tc.expectedExtensions)
			}
		})
	}
}

func TestServiceIndex(t *testing.T) {
	g := NewWithT(t)
	env := NewEnvironment()
	configController := NewFakeStore()
	env.ConfigStore = configController
	env.ServiceDiscovery = &localServiceDiscovery{
		services: []*Service{
			{
				Hostname: "svc-unset",
				Ports:    allPorts,
				Attributes: ServiceAttributes{
					Namespace: "test1",
				},
			},
			{
				Hostname: "svc-public",
				Ports:    allPorts,
				Attributes: ServiceAttributes{
					Namespace: "test1",
					ExportTo:  sets.New(visibility.Public),
				},
			},
			{
				Hostname: "svc-private",
				Ports:    allPorts,
				Attributes: ServiceAttributes{
					Namespace: "test1",
					ExportTo:  sets.New(visibility.Private),
				},
			},
			{
				Hostname: "svc-none",
				Ports:    allPorts,
				Attributes: ServiceAttributes{
					Namespace: "test1",
					ExportTo:  sets.New(visibility.None),
				},
			},
			{
				Hostname: "svc-namespace",
				Ports:    allPorts,
				Attributes: ServiceAttributes{
					Namespace: "test1",
					ExportTo:  sets.New(visibility.Instance("namespace")),
				},
			},
		},
		serviceInstances: []*ServiceInstance{
			{
				Endpoint: &IstioEndpoint{
					Addresses:    []string{"192.168.1.2"},
					EndpointPort: 8000,
					TLSMode:      DisabledTLSModeLabel,
				},
			},
			{
				Endpoint: &IstioEndpoint{
					Addresses:    []string{"192.168.1.3", "2001:1::3"},
					EndpointPort: 8000,
					TLSMode:      DisabledTLSModeLabel,
				},
			},
		},
	}
	m := mesh.DefaultMeshConfig()
	env.Watcher = meshwatcher.NewTestWatcher(m)
	stop := test.NewStop(t)
	env.VirtualServiceController = NewVirtualServiceController(
		configController,
		VSControllerOptions{KrtDebugger: krt.GlobalDebugHandler},
		env.Watcher,
	)
	go configController.Run(stop)
	go env.VirtualServiceController.Run(stop)
	kube.WaitForCacheSync("test", stop, configController.HasSynced)
	kube.WaitForCacheSync("test", stop, env.VirtualServiceController.HasSynced)
	env.Init()

	// Init a new push context
	pc := NewPushContext()
	pc.InitContext(env, nil, nil)
	si := pc.ServiceIndex

	// Should have all 5 services
	g.Expect(si.instancesByPort).To(HaveLen(5))
	g.Expect(si.HostnameAndNamespace).To(HaveLen(5))

	// Should have exported and private services in the right namespaces
	g.Expect(si.exportedToNamespace).To(HaveLen(2))
	g.Expect(serviceNames(si.exportedToNamespace["namespace"])).To(Equal([]string{"svc-namespace"}))
	g.Expect(serviceNames(si.exportedToNamespace["test1"])).To(Equal([]string{"svc-private"}))

	g.Expect(serviceNames(si.public)).To(Equal([]string{"svc-public", "svc-unset"}))
}

// TestServiceIndexDefaultServiceExportTo verifies that meshConfig.defaultServiceExportTo entries
// that name specific namespaces (e.g. [".", "bar"]) are honored for services that do not
// set their own exportTo: such services stay private to their own namespace AND are exported to the
// additional namespaces listed in the default.
func TestServiceIndexDefaultServiceExportTo(t *testing.T) {
	g := NewWithT(t)
	env := NewEnvironment()
	configController := NewFakeStore()
	env.ConfigStore = configController
	env.ServiceDiscovery = &localServiceDiscovery{
		services: []*Service{
			{
				Hostname: "svc-unset-1",
				Ports:    allPorts,
				Attributes: ServiceAttributes{
					Namespace: "test1",
				},
			},
			{
				Hostname: "svc-unset-2",
				Ports:    allPorts,
				Attributes: ServiceAttributes{
					Namespace: "test2",
				},
			},
			{
				// A service that already lives in the default target namespace must not be
				// duplicated by the additional-namespace export.
				Hostname: "svc-bar-ns",
				Ports:    allPorts,
				Attributes: ServiceAttributes{
					Namespace: "bar",
				},
			},
			{
				// An explicit exportTo still takes precedence over the default.
				Hostname: "svc-public",
				Ports:    allPorts,
				Attributes: ServiceAttributes{
					Namespace: "test1",
					ExportTo:  sets.New(visibility.Public),
				},
			},
		},
		serviceInstances: []*ServiceInstance{
			{
				Endpoint: &IstioEndpoint{
					Addresses:    []string{"192.168.1.2"},
					EndpointPort: 8000,
					TLSMode:      DisabledTLSModeLabel,
				},
			},
		},
	}
	m := mesh.DefaultMeshConfig()
	m.DefaultServiceExportTo = []string{".", "bar"}
	env.Watcher = meshwatcher.NewTestWatcher(m)
	stop := test.NewStop(t)
	env.VirtualServiceController = NewVirtualServiceController(
		configController,
		VSControllerOptions{KrtDebugger: krt.GlobalDebugHandler},
		env.Watcher,
	)
	go configController.Run(stop)
	go env.VirtualServiceController.Run(stop)
	kube.WaitForCacheSync("test", stop, configController.HasSynced)
	kube.WaitForCacheSync("test", stop, env.VirtualServiceController.HasSynced)
	env.Init()

	pc := NewPushContext()
	pc.InitContext(env, nil, nil)
	si := pc.ServiceIndex

	// Default-private services are exported to their own namespace.
	g.Expect(serviceNames(si.exportedToNamespace["test1"])).To(Equal([]string{"svc-unset-1"}))
	g.Expect(serviceNames(si.exportedToNamespace["test2"])).To(Equal([]string{"svc-unset-2"}))

	// All default-private services are additionally exported to the bar namespace, and the
	// service already living in bar appears exactly once (no duplicate from the export loop).
	g.Expect(serviceNames(si.exportedToNamespace["bar"])).
		To(Equal([]string{"svc-bar-ns", "svc-unset-1", "svc-unset-2"}))

	// Services with an explicit exportTo are unaffected by the default.
	g.Expect(serviceNames(si.public)).To(Equal([]string{"svc-public"}))

	// All services are counted in the total service count.
	g.Expect(pc.GetTotalServiceCount()).To(Equal(4))
}

func TestIsServiceVisible(t *testing.T) {
	targetNamespace := "foo"
	cases := []struct {
		name        string
		pushContext *PushContext
		service     *Service
		expect      bool
	}{
		{
			name: "service whose namespace is foo has no exportTo map with global private",
			pushContext: &PushContext{
				exportToDefaults: exportToDefaults{
					service: sets.New(visibility.Private),
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace: "foo",
				},
			},
			expect: true,
		},
		{
			name: "service whose namespace is bar has no exportTo map with global private",
			pushContext: &PushContext{
				exportToDefaults: exportToDefaults{
					service: sets.New(visibility.Private),
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace: "bar",
				},
			},
			expect: false,
		},
		{
			name: "service whose namespace is bar has no exportTo map with global public",
			pushContext: &PushContext{
				exportToDefaults: exportToDefaults{
					service: sets.New(visibility.Public),
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace: "bar",
				},
			},
			expect: true,
		},
		{
			name:        "service whose namespace is foo has exportTo map with private",
			pushContext: &PushContext{},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace: "foo",
					ExportTo:  sets.New(visibility.Private),
				},
			},
			expect: true,
		},
		{
			name:        "service whose namespace is bar has exportTo map with private",
			pushContext: &PushContext{},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace: "bar",
					ExportTo:  sets.New(visibility.Private),
				},
			},
			expect: false,
		},
		{
			name:        "service whose namespace is bar has exportTo map with public",
			pushContext: &PushContext{},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace: "bar",
					ExportTo:  sets.New(visibility.Public),
				},
			},
			expect: true,
		},
		{
			name:        "service whose namespace is bar has exportTo map with specific namespace foo",
			pushContext: &PushContext{},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace: "bar",
					ExportTo:  sets.New(visibility.Instance("foo")),
				},
			},
			expect: true,
		},
		{
			name:        "service whose namespace is bar has exportTo map with specific namespace baz",
			pushContext: &PushContext{},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace: "bar",
					ExportTo:  sets.New(visibility.Instance("baz")),
				},
			},
			expect: false,
		},
		{
			name:        "service visible to none",
			pushContext: &PushContext{},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace: "bar",
					ExportTo:  sets.New(visibility.None),
				},
			},
			expect: false,
		},
		{
			name:        "service has both public visibility and none visibility",
			pushContext: &PushContext{},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace: "bar",
					ExportTo: sets.New(
						visibility.Public,
						visibility.None,
					),
				},
			},
			expect: true,
		},
		{
			name:        "service has both none visibility and private visibility",
			pushContext: &PushContext{},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace: "bar",
					ExportTo: sets.New(
						visibility.Private,
						visibility.None,
					),
				},
			},
			expect: false,
		},
		{
			name: "service whose namespace is bar has no exportTo map with global private and target namespace foo",
			pushContext: &PushContext{
				exportToDefaults: exportToDefaults{
					service: sets.New(visibility.Private, visibility.Instance("foo")),
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace: "bar",
				},
			},
			expect: true,
		},
		{
			name: "service whose namespace is bar has no exportTo map with global private and unrelated target namespace",
			pushContext: &PushContext{
				exportToDefaults: exportToDefaults{
					service: sets.New(visibility.Private, visibility.Instance("baz")),
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace: "bar",
				},
			},
			expect: false,
		},
		{
			name: "service whose namespace is foo has no exportTo map with global private and unrelated target namespace",
			pushContext: &PushContext{
				exportToDefaults: exportToDefaults{
					service: sets.New(visibility.Private, visibility.Instance("baz")),
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace: "foo",
				},
			},
			expect: true,
		},
		// --- serviceEntryVisibility applyToSidecars ceiling (PushContext.serviceExportTo) ---
		{
			name: "applyToSidecars: NAMESPACE service in foo is visible in its own namespace",
			pushContext: &PushContext{
				Mesh: &meshconfig.MeshConfig{
					ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: true},
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace:  "foo",
					ExportTo:   sets.New(visibility.Public),
					Visibility: ServiceVisibilityNamespace,
				},
			},
			expect: true,
		},
		{
			name: "applyToSidecars: NAMESPACE service in bar with exportTo=* is clamped, not visible in foo",
			pushContext: &PushContext{
				Mesh: &meshconfig.MeshConfig{
					ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: true},
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace:  "bar",
					ExportTo:   sets.New(visibility.Public),
					Visibility: ServiceVisibilityNamespace,
				},
			},
			expect: false,
		},
		{
			name: "applyToSidecars: PUBLIC service in bar keeps exportTo=* (visible cross-namespace in foo)",
			pushContext: &PushContext{
				Mesh: &meshconfig.MeshConfig{
					ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: true},
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace:  "bar",
					ExportTo:   sets.New(visibility.Public),
					Visibility: ServiceVisibilityPublic,
				},
			},
			expect: true,
		},
		{
			name: "applyToSidecars: NONE service is not visible even in its own namespace",
			pushContext: &PushContext{
				Mesh: &meshconfig.MeshConfig{
					ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: true},
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace:  "foo",
					ExportTo:   sets.New(visibility.Public),
					Visibility: ServiceVisibilityNone,
				},
			},
			expect: false,
		},
		{
			name: "applyToSidecars: explicit exportTo=~ stays None under NAMESPACE visibility",
			pushContext: &PushContext{
				Mesh: &meshconfig.MeshConfig{
					ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: true},
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace:  "foo",
					ExportTo:   sets.New(visibility.None),
					Visibility: ServiceVisibilityNamespace,
				},
			},
			expect: false,
		},
		{
			name: "applyToSidecars: explicit exportTo=~ stays None even under PUBLIC visibility",
			pushContext: &PushContext{
				Mesh: &meshconfig.MeshConfig{
					ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: true},
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace:  "foo",
					ExportTo:   sets.New(visibility.None),
					Visibility: ServiceVisibilityPublic,
				},
			},
			expect: false,
		},
		{
			name: "applyToSidecars: exportTo=<own ns literal> under NAMESPACE stays visible in own namespace",
			pushContext: &PushContext{
				Mesh: &meshconfig.MeshConfig{
					ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: true},
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace:  "foo",
					ExportTo:   sets.New(visibility.Instance("foo")),
					Visibility: ServiceVisibilityNamespace,
				},
			},
			expect: true,
		},
		{
			name: "applyToSidecars: exportTo=<own ns literal> under PUBLIC stays visible in own namespace",
			pushContext: &PushContext{
				Mesh: &meshconfig.MeshConfig{
					ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: true},
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace:  "foo",
					ExportTo:   sets.New(visibility.Instance("foo")),
					Visibility: ServiceVisibilityPublic,
				},
			},
			expect: true,
		},
		{
			name: "applyToSidecars: NONE visibility hides service despite exportTo=.",
			pushContext: &PushContext{
				Mesh: &meshconfig.MeshConfig{
					ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: true},
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace:  "foo",
					ExportTo:   sets.New(visibility.Private),
					Visibility: ServiceVisibilityNone,
				},
			},
			expect: false,
		},
		{
			// [*,~] resolves to public (* wins over ~), so it is clamped, not short-circuited by the ~.
			name: "applyToSidecars: exportTo=[*,~] in foo is clamped to own namespace (visible in foo)",
			pushContext: &PushContext{
				Mesh: &meshconfig.MeshConfig{
					ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: true},
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace:  "foo",
					ExportTo:   sets.New(visibility.Public, visibility.None),
					Visibility: ServiceVisibilityNamespace,
				},
			},
			expect: true,
		},
		{
			name: "applyToSidecars: exportTo=[*,~] in bar is clamped, not visible cross-namespace in foo",
			pushContext: &PushContext{
				Mesh: &meshconfig.MeshConfig{
					ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: true},
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace:  "bar",
					ExportTo:   sets.New(visibility.Public, visibility.None),
					Visibility: ServiceVisibilityNamespace,
				},
			},
			expect: false,
		},
		{
			name: "applyToSidecars: exportTo=. under NAMESPACE stays visible in own namespace",
			pushContext: &PushContext{
				Mesh: &meshconfig.MeshConfig{
					ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: true},
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace:  "foo",
					ExportTo:   sets.New(visibility.Private),
					Visibility: ServiceVisibilityNamespace,
				},
			},
			expect: true,
		},
		{
			name: "applyToSidecars: exportTo=<other ns> under NAMESPACE is None (disjoint intersection)",
			pushContext: &PushContext{
				Mesh: &meshconfig.MeshConfig{
					ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: true},
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace:  "foo",
					ExportTo:   sets.New(visibility.Instance("baz")),
					Visibility: ServiceVisibilityNamespace,
				},
			},
			expect: false,
		},
		{
			name: "applyToSidecars: exportTo=[foo,baz] in foo stays visible in own namespace under NAMESPACE",
			pushContext: &PushContext{
				Mesh: &meshconfig.MeshConfig{
					ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: true},
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace:  "foo",
					ExportTo:   sets.New(visibility.Instance("foo"), visibility.Instance("baz")),
					Visibility: ServiceVisibilityNamespace,
				},
			},
			expect: true,
		},
		{
			name: "applyToSidecars: exportTo=[foo,baz] in baz - NAMESPACE clamps away the cross-namespace foo grant",
			pushContext: &PushContext{
				Mesh: &meshconfig.MeshConfig{
					ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: true},
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace:  "baz",
					ExportTo:   sets.New(visibility.Instance("foo"), visibility.Instance("baz")),
					Visibility: ServiceVisibilityNamespace,
				},
			},
			expect: false,
		},
		{
			name: "applyToSidecars: exportTo=[foo] in baz - NAMESPACE strips the explicit foo grant",
			pushContext: &PushContext{
				Mesh: &meshconfig.MeshConfig{
					ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: true},
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace:  "baz",
					ExportTo:   sets.New(visibility.Instance("foo")),
					Visibility: ServiceVisibilityNamespace,
				},
			},
			expect: false,
		},
		{
			name: "applyToSidecars: exportTo=[baz] (own ns) in baz is namespace-local, not visible in foo",
			pushContext: &PushContext{
				Mesh: &meshconfig.MeshConfig{
					ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: true},
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace:  "baz",
					ExportTo:   sets.New(visibility.Instance("baz")),
					Visibility: ServiceVisibilityNamespace,
				},
			},
			expect: false,
		},
		{
			name: "applyToSidecars disabled: NAMESPACE visibility is ignored, exportTo=* governs",
			pushContext: &PushContext{
				Mesh: &meshconfig.MeshConfig{
					ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: false},
				},
			},
			service: &Service{
				Attributes: ServiceAttributes{
					Namespace:  "bar",
					ExportTo:   sets.New(visibility.Public),
					Visibility: ServiceVisibilityNamespace,
				},
			},
			expect: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			isVisible := c.pushContext.IsServiceVisible(c.service, targetNamespace)

			g := NewWithT(t)
			g.Expect(isVisible).To(Equal(c.expect))
		})
	}
}

// TestServiceExportToNeverWidens asserts the ceiling invariant of serviceExportTo across its whole
// input space: the clamp only ever narrows. Two properties, checked for every combination:
//
//  1. Never broader than declared: the effective set is not reachable in any namespace the declared
//     exportTo is not.
//  2. Never exceeds the visibility clamp (when applyToSidecars): NONE is reachable nowhere, NAMESPACE
//     only in the service's own namespace.
func TestServiceExportToNeverWidens(t *testing.T) {
	// reachable mirrors IsServiceVisible's interpretation of an exportTo set for a target namespace.
	reachable := func(set sets.Set[visibility.Instance], target, ownNs string) bool {
		return set.Contains(visibility.Public) ||
			(set.Contains(visibility.Private) && target == ownNs) ||
			set.Contains(visibility.Instance(target))
	}

	// Atoms spanning every distinct exportTo value the clamp branches on: the three symbolic scopes,
	// own-namespace (as serviceNamespaces vary over "foo"/"baz"), another mesh namespace, and an
	// unrelated one. The invariants must hold for any declared set (many are invalid configs that
	// validation rejects), so enumerate every non-empty subset rather than hand-picking forms.
	baseSet := []visibility.Instance{
		visibility.Public,
		visibility.Private,
		visibility.None,
		visibility.Instance("foo"),
		visibility.Instance("baz"),
		visibility.Instance("qux"),
	}
	// Every non-empty subset of baseSet: start with the empty set and, for each atom, add it to a copy
	// of every subset already collected (doubling the collection each round).
	exportToForms := []sets.Set[visibility.Instance]{sets.New[visibility.Instance]()}
	for _, atom := range baseSet {
		n := len(exportToForms) // freeze before appending this round
		for i := 0; i < n; i++ {
			withAtom := exportToForms[i].Copy()
			withAtom.Insert(atom)
			exportToForms = append(exportToForms, withAtom)
		}
	}
	exportToForms = exportToForms[1:] // drop the empty set: it selects the mesh default, not a clamp of the declared set
	visibilities := map[string]ServiceVisibility{
		"PUBLIC":    ServiceVisibilityPublic,
		"NAMESPACE": ServiceVisibilityNamespace,
		"NONE":      ServiceVisibilityNone,
	}
	serviceNamespaces := []string{"foo", "baz"}
	clientNamespaces := []string{"foo", "baz", "qux"}

	for _, apply := range []bool{true, false} {
		for visName, vis := range visibilities {
			for _, serviceNs := range serviceNamespaces {
				for _, declared := range exportToForms {
					ps := &PushContext{
						Mesh: &meshconfig.MeshConfig{
							ServiceEntryVisibility: &meshconfig.ServiceEntryVisibility{ApplyToSidecars: apply},
						},
					}
					svc := &Service{Attributes: ServiceAttributes{
						Namespace:  serviceNs,
						ExportTo:   declared.Copy(),
						Visibility: vis,
					}}
					effective := ps.serviceExportTo(svc)
					for _, clientNs := range clientNamespaces {
						// Invariant 1: never reachable where the declared exportTo is not.
						if reachable(effective, clientNs, serviceNs) && !reachable(declared, clientNs, serviceNs) {
							t.Errorf("widened past declared: apply=%v vis=%s serviceNs=%s client=%s: declared=%v effective=%v",
								apply, visName, serviceNs, clientNs, sets.SortedList(declared), sets.SortedList(effective))
						}
						if !apply {
							continue
						}
						// Invariant 2: with applyToSidecars, never exceed the visibility clamp.
						switch vis {
						case ServiceVisibilityNone:
							if reachable(effective, clientNs, serviceNs) {
								t.Errorf("NONE visibility reachable: serviceNs=%s clientNs=%s: declared=%v effective=%v",
									serviceNs, clientNs, sets.SortedList(declared), sets.SortedList(effective))
							}
						case ServiceVisibilityNamespace:
							if reachable(effective, clientNs, serviceNs) && clientNs != serviceNs {
								t.Errorf("NAMESPACE visibility reachable outside own namespace: serviceNs=%s clientNs=%s: declared=%v effective=%v",
									serviceNs, clientNs, sets.SortedList(declared), sets.SortedList(effective))
							}
						}
					}
				}
			}
		}
	}
}

func serviceNames(svcs []*Service) []string {
	var s []string
	for _, ss := range svcs {
		s = append(s, string(ss.Hostname))
	}
	sort.Strings(s)
	return s
}

func TestInitPushContext(t *testing.T) {
	env := NewEnvironment()
	m := mesh.DefaultMeshConfig()
	env.Watcher = meshwatcher.NewTestWatcher(m)
	fakeStore := NewFakeStore()
	var controller ConfigStoreController = fakeStore
	_, _ = controller.Create(config.Config{
		Meta: config.Meta{
			Name:             "rule1",
			Namespace:        "test1",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &networking.VirtualService{
			Hosts:    []string{"rule1.com"},
			ExportTo: []string{".", "ns1"},
		},
	})
	_, _ = controller.Create(config.Config{
		Meta: config.Meta{
			Name:             "rule1",
			Namespace:        "test1",
			GroupVersionKind: gvk.DestinationRule,
		},
		Spec: &networking.DestinationRule{
			ExportTo: []string{".", "ns1"},
		},
	})
	_, _ = controller.Create(config.Config{
		Meta: config.Meta{
			Name:             "default",
			Namespace:        "istio-system",
			GroupVersionKind: gvk.Sidecar,
		},
		Spec: &networking.Sidecar{
			Egress: []*networking.IstioEgressListener{
				{Hosts: []string{"test1/*"}},
			},
		},
	})

	env.VirtualServiceController = NewVirtualServiceController(
		controller,
		VSControllerOptions{KrtDebugger: krt.GlobalDebugHandler},
		env.Watcher,
	)

	stop := test.NewStop(t)
	go controller.Run(stop)
	go env.VirtualServiceController.Run(stop)
	kube.WaitForCacheSync("test", stop, controller.HasSynced)
	kube.WaitForCacheSync("test", stop, env.VirtualServiceController.HasSynced)

	env.ConfigStore = controller
	env.ServiceDiscovery = &localServiceDiscovery{
		services: []*Service{
			{
				Hostname: "svc1",
				Ports:    allPorts,
				Attributes: ServiceAttributes{
					Namespace: "test1",
				},
			},
			{
				Hostname: "svc2",
				Ports:    allPorts,
				Attributes: ServiceAttributes{
					Namespace: "test1",
					ExportTo:  sets.New(visibility.Public),
				},
			},
		},
		serviceInstances: []*ServiceInstance{
			{
				Endpoint: &IstioEndpoint{
					Addresses:    []string{"192.168.1.2"},
					EndpointPort: 8000,
					TLSMode:      DisabledTLSModeLabel,
				},
			},
			{
				Endpoint: &IstioEndpoint{
					Addresses:    []string{"192.168.1.3", "2001:1::3"},
					EndpointPort: 8000,
					TLSMode:      DisabledTLSModeLabel,
				},
			},
		},
	}
	env.Init()

	// Init a new push context
	old := NewPushContext()
	old.InitContext(env, nil, nil)

	for _, sidecars := range old.sidecarIndex.sidecarsByNamespace {
		for _, sidecar := range sidecars {
			sidecar.initialize(old)
		}
	}

	// Create a new one, copying from the old one
	// Pass a ConfigsUpdated otherwise we would just copy it directly
	newPush := NewPushContext()
	newPush.InitContext(env, old, &PushRequest{
		ConfigsUpdated: sets.Set[ConfigKey]{
			{Kind: kind.Secret}: {},
		},
	})

	for _, sidecars := range newPush.sidecarIndex.sidecarsByNamespace {
		for _, sidecar := range sidecars {
			sidecar.initialize(newPush)
		}
	}

	// Check to ensure the update is identical to the old one
	// There is probably a better way to do this.
	diff := cmp.Diff(
		old, newPush,
		// Allow looking into exported fields for parts of push context
		cmp.AllowUnexported(PushContext{}, exportToDefaults{}, serviceIndex{}, virtualServiceIndex{},
			destinationRuleIndex{}, gatewayIndex{}, consolidatedDestRules{}, IstioEgressListenerWrapper{}, SidecarScope{},
			AuthenticationPolicies{}, AuthorizationPolicies{}, NetworkManager{}, sidecarIndex{}, Telemetries{}, ProxyConfigs{}, ConsolidatedDestRule{},
			ClusterLocalHosts{}),
		// These are not feasible/worth comparing
		cmpopts.IgnoreTypes(sync.RWMutex{}, localServiceDiscovery{}, FakeStore{}, atomic.Bool{}, sync.Mutex{}, &sync.Once{}),
		cmpopts.IgnoreUnexported(IstioEndpoint{}),
		cmpopts.IgnoreFields(PushContext{}, "seq"),
		cmpopts.IgnoreInterfaces(struct{ mesh.Holder }{}),
		protocmp.Transform(),
	)
	if diff != "" {
		t.Fatalf("Push context had a diff after update: %v", diff)
	}
}

func TestGatewayAndWaypointSidecarScopes(t *testing.T) {
	meshVirtualService := &config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "mesh-route",
			Namespace:        "default",
		},
		Spec: &networking.VirtualService{Hosts: []string{"example.com"}},
	}
	for _, order := range [][]NodeType{
		{Router, Waypoint, SidecarProxy},
		{Waypoint, Router, SidecarProxy},
		{SidecarProxy, Router, Waypoint},
		{SidecarProxy, Waypoint, Router},
		{Router, SidecarProxy, Waypoint},
		{Waypoint, SidecarProxy, Router},
	} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			ps := NewPushContext()
			ps.Mesh = mesh.DefaultMeshConfig()
			ps.virtualServiceIndex.publicByGateway[constants.IstioMeshGateway] = []*config.Config{meshVirtualService}
			scopes := make(map[NodeType]*SidecarScope)
			for _, nodeType := range order {
				proxy := &Proxy{Type: nodeType, ConfigNamespace: "default"}
				scope := ps.getSidecarScope(proxy, nil)
				scopes[nodeType] = scope
				switch nodeType {
				case Router:
					assert.Equal(t, len(scope.EgressListeners), 0)
				case Waypoint:
					assert.Equal(t, len(scope.EgressListeners), 1)
					assert.Equal(t, scope.EgressListeners[0].VirtualServices(), []*config.Config{meshVirtualService})
				}
				assert.Equal(t, ps.getSidecarScope(proxy, nil) == scope, true)
			}
			assert.Equal(t, scopes[Router] == scopes[Waypoint], false)
			assert.Equal(t, scopes[SidecarProxy] == scopes[Router], false)
			assert.Equal(t, scopes[Waypoint] == scopes[SidecarProxy], false)
		})
	}
}

func TestGatewaySpecificSidecarScopes(t *testing.T) {
	ps := NewPushContext()
	ps.Mesh = mesh.DefaultMeshConfig()
	service := &Service{Hostname: "backend.example.com", Attributes: ServiceAttributes{Namespace: "backend"}}
	ps.ServiceIndex.public = []*Service{service}
	a := &config.Config{Meta: config.Meta{Name: "a", Namespace: "routes"}, Spec: &networking.VirtualService{}}
	b := &config.Config{Meta: config.Meta{Name: "b", Namespace: "routes"}, Spec: &networking.VirtualService{}}
	private := &config.Config{Meta: config.Meta{Name: "private", Namespace: "proxy"}, Spec: &networking.VirtualService{}}
	meshRoute := &config.Config{Meta: config.Meta{Name: "mesh", Namespace: "proxy"}, Spec: &networking.VirtualService{}}
	ps.virtualServiceIndex.publicByGateway["gateways/a"] = []*config.Config{a}
	ps.virtualServiceIndex.publicByGateway["gateways/b"] = []*config.Config{b}
	ps.virtualServiceIndex.publicByGateway[constants.IstioMeshGateway] = []*config.Config{meshRoute}
	ps.virtualServiceIndex.privateByNamespaceAndGateway[types.NamespacedName{Namespace: "proxy", Name: "gateways/a"}] = []*config.Config{private}
	proxy := func(proxyType NodeType, namespace string, gateways ...string) *Proxy {
		names := sets.SortedList(sets.New(gateways...))
		p := &Proxy{Type: proxyType, ConfigNamespace: namespace, MergedGateway: &MergedGateway{
			GatewayNames: names, GatewayScopeKey: NewGatewayScopeKey(proxyType, namespace, names),
		}}
		if proxyType == Waypoint {
			p.Labels = map[string]string{label.GatewayManaged.Name: constants.ManagedGatewayEastWestControllerLabel}
		}
		p.SetSidecarScope(ps)
		return p
	}
	pa := proxy(Router, "proxy", "gateways/a")
	pb := proxy(Router, "proxy", "gateways/b")
	pab := proxy(Router, "proxy", "gateways/a", "gateways/b")
	assert.Equal(t, pab.SidecarScope == proxy(Router, "proxy", "gateways/b", "gateways/a", "gateways/a").SidecarScope, true)
	assert.Equal(t, pa.SidecarScope == pb.SidecarScope, false)
	assert.Equal(t, pa.SidecarScope.GatewayVirtualServices("gateways/a"), []*config.Config{private, a})
	assert.Equal(t, pab.SidecarScope.GatewayVirtualServices("gateways/b"), []*config.Config{b})
	assert.Equal(t, len(pa.SidecarScope.EgressListeners), 0)
	otherNamespace := proxy(Router, "other", "gateways/a")
	assert.Equal(t, otherNamespace.SidecarScope.GatewayVirtualServices("gateways/a"), []*config.Config{a})
	assert.Equal(t, otherNamespace.SidecarScope == pa.SidecarScope, false)

	// Ambient east-west gateways layer the same gateway VirtualServices on the waypoint scope, which
	// keeps the mesh VirtualServices, so the proxy type separates their scopes from router scopes.
	ew := proxy(Waypoint, "proxy", "gateways/a")
	assert.Equal(t, ew.SidecarScope == pa.SidecarScope, false)
	assert.Equal(t, ew.SidecarScope == proxy(Waypoint, "proxy", "gateways/a").SidecarScope, true)
	assert.Equal(t, ew.SidecarScope.GatewayVirtualServices("gateways/a"), []*config.Config{private, a})
	assert.Equal(t, ew.SidecarScope.EgressListeners[0].VirtualServices(), []*config.Config{meshRoute})
	waypointBase := ps.sidecarIndex.sidecarsForGatewaysByGatewayScope[GatewayScopeKey{ProxyType: Waypoint, Namespace: "proxy"}]
	assert.Equal(t, ew.SidecarScope == waypointBase, false)
	assert.Equal(t, proxy(Waypoint, "proxy").SidecarScope == waypointBase, true)
	plainWaypoint := &Proxy{Type: Waypoint, ConfigNamespace: "proxy"}
	plainWaypoint.SetSidecarScope(ps)
	assert.Equal(t, plainWaypoint.SidecarScope == waypointBase, true)
	// A waypoint that is not an east-west gateway keeps the namespace scope even with a merged
	// gateway, matching the label checks that gate gateway generation for waypoints.
	meshWaypoint := &Proxy{
		Type: Waypoint, ConfigNamespace: "proxy", MergedGateway: &MergedGateway{
			GatewayNames: []string{"gateways/a"}, GatewayScopeKey: NewGatewayScopeKey(Waypoint, "proxy", []string{"gateways/a"}),
		},
		Labels: map[string]string{label.GatewayManaged.Name: constants.ManagedGatewayMeshControllerLabel},
	}
	meshWaypoint.SetSidecarScope(ps)
	assert.Equal(t, meshWaypoint.SidecarScope == waypointBase, true)

	serviceKey := ConfigKey{Kind: kind.ServiceEntry, Name: string(service.Hostname), Namespace: "backend"}
	for _, p := range []*Proxy{pa, pb, pab, ew} {
		assert.Equal(t, p.SidecarScope.GetService(service.Hostname), service)
		assert.Equal(t, p.SidecarScope.DependsOnConfig(serviceKey, ps.Mesh.RootNamespace), true)
	}
	// Gateway scopes depend on the VirtualServices bound to their gateways on top of the dependencies
	// shared with the namespace scope, which stay in the shared set only.
	keyA := ConfigKey{Kind: kind.VirtualService, Name: "a", Namespace: "routes"}
	keyB := ConfigKey{Kind: kind.VirtualService, Name: "b", Namespace: "routes"}
	keyPrivate := ConfigKey{Kind: kind.VirtualService, Name: "private", Namespace: "proxy"}
	assert.Equal(t, pab.SidecarScope.gatewayConfigDependencies.Contains(serviceKey.HashCode()), false)
	assert.Equal(t, pa.SidecarScope.DependsOnConfig(keyA, ps.Mesh.RootNamespace), true)
	assert.Equal(t, pa.SidecarScope.DependsOnConfig(keyPrivate, ps.Mesh.RootNamespace), true)
	assert.Equal(t, pa.SidecarScope.DependsOnConfig(keyB, ps.Mesh.RootNamespace), false)
	assert.Equal(t, pb.SidecarScope.DependsOnConfig(keyA, ps.Mesh.RootNamespace), false)
	assert.Equal(t, pb.SidecarScope.DependsOnConfig(keyB, ps.Mesh.RootNamespace), true)
	assert.Equal(t, pab.SidecarScope.DependsOnConfig(keyA, ps.Mesh.RootNamespace), true)
	assert.Equal(t, pab.SidecarScope.DependsOnConfig(keyB, ps.Mesh.RootNamespace), true)
	assert.Equal(t, ew.SidecarScope.DependsOnConfig(keyA, ps.Mesh.RootNamespace), true)
	assert.Equal(t, otherNamespace.SidecarScope.DependsOnConfig(keyPrivate, ps.Mesh.RootNamespace), false)
	base := proxy(Router, "proxy")
	assert.Equal(t, base.SidecarScope.DependsOnConfig(keyA, ps.Mesh.RootNamespace), false)
	assert.Equal(t, meshWaypoint.SidecarScope.DependsOnConfig(keyA, ps.Mesh.RootNamespace), false)
	assert.Equal(t, len(ps.sidecarIndex.sidecarsForGatewaysByGatewayScope) > 0, true)
}

func TestGatewaySpecificSidecarScopeReuse(t *testing.T) {
	for _, tt := range []struct {
		changedKind kind.Kind
		rebuilt     bool
	}{
		// Gateway changes do not touch the VirtualService index, so gateway scopes stay valid and are
		// reused like the namespace scopes they derive from.
		{kind.Gateway, false},
		{kind.Secret, false},
		{kind.AuthorizationPolicy, false},
		{kind.Sidecar, false},
		{kind.DestinationRule, true},
	} {
		t.Run(tt.changedKind.String(), func(t *testing.T) {
			old := NewPushContext()
			old.Mesh = mesh.DefaultMeshConfig()
			names := []string{"gateways/a"}
			router := &Proxy{Type: Router, ConfigNamespace: "proxy", MergedGateway: &MergedGateway{
				GatewayNames: names, GatewayScopeKey: NewGatewayScopeKey(Router, "proxy", names),
			}}
			eastWest := &Proxy{
				Type: Waypoint, ConfigNamespace: "proxy", MergedGateway: &MergedGateway{
					GatewayNames: names, GatewayScopeKey: NewGatewayScopeKey(Waypoint, "proxy", names),
				},
				Labels: map[string]string{label.GatewayManaged.Name: constants.ManagedGatewayEastWestControllerLabel},
			}
			proxies := []*Proxy{router, eastWest}
			oldScopes := make([]*SidecarScope, len(proxies))
			for i, p := range proxies {
				oldScopes[i] = old.getSidecarScope(p, nil)
			}
			// Each proxy type caches its namespace scope and its gateway scope.
			assert.Equal(t, len(old.sidecarIndex.sidecarsForGatewaysByGatewayScope), 4)
			routerBaseKey := GatewayScopeKey{ProxyType: Router, Namespace: "proxy"}
			waypointBaseKey := GatewayScopeKey{ProxyType: Waypoint, Namespace: "proxy"}
			routerBase := old.sidecarIndex.sidecarsForGatewaysByGatewayScope[routerBaseKey]
			waypointBase := old.sidecarIndex.sidecarsForGatewaysByGatewayScope[waypointBaseKey]

			current := NewPushContext()
			current.Mesh = old.Mesh
			store := NewFakeStore()
			go store.Run(test.NewStop(t))
			current.updateContext(&Environment{ConfigStore: store}, old, &PushRequest{
				ConfigsUpdated: sets.New(ConfigKey{Kind: tt.changedKind, Name: "a", Namespace: "gateways"}),
			})
			assert.Equal(t, current.sidecarIndex.sidecarsForGatewaysByGatewayScope[routerBaseKey] == routerBase, !tt.rebuilt)
			assert.Equal(t, current.sidecarIndex.sidecarsForGatewaysByGatewayScope[waypointBaseKey] == waypointBase, !tt.rebuilt)
			wantCached := 4
			if tt.rebuilt {
				wantCached = 0
			}
			assert.Equal(t, len(current.sidecarIndex.sidecarsForGatewaysByGatewayScope), wantCached)
			for i, p := range proxies {
				assert.Equal(t, current.getSidecarScope(p, nil) == oldScopes[i], !tt.rebuilt)
				// The previous PushContext keeps serving the scopes it already handed out.
				assert.Equal(t, old.getSidecarScope(p, nil) == oldScopes[i], true)
			}
			assert.Equal(t, len(current.sidecarIndex.sidecarsForGatewaysByGatewayScope), 4)
			assert.Equal(t, len(old.sidecarIndex.sidecarsForGatewaysByGatewayScope), 4)
		})
	}
}

func TestIncrementalSidecarScopeUpdate(t *testing.T) {
	stop := test.NewStop(t)
	store := NewFakeStore()
	env := NewEnvironment()
	env.ConfigStore = store
	env.ServiceDiscovery = &localServiceDiscovery{}
	env.Watcher = meshwatcher.NewTestWatcher(mesh.DefaultMeshConfig())
	env.Init()
	env.VirtualServiceController = NewVirtualServiceController(store, VSControllerOptions{}, env.Watcher)
	go store.Run(stop)
	go env.VirtualServiceController.Run(stop)
	kube.WaitForCacheSync("test", stop, store.HasSynced, env.VirtualServiceController.HasSynced)

	sc := func(ns, name string, selector map[string]string, hosts ...string) config.Config {
		spec := &networking.Sidecar{
			Egress: []*networking.IstioEgressListener{{Hosts: hosts}},
		}
		if selector != nil {
			spec.WorkloadSelector = &networking.WorkloadSelector{Labels: selector}
		}
		return config.Config{
			Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Namespace: ns, Name: name},
			Spec: spec,
		}
	}

	rootNS := env.Mesh().RootNamespace
	_, err := store.Create(sc(rootNS, "root-default", nil, "./*"))
	assert.NoError(t, err)
	_, err = store.Create(sc(rootNS, "root-app", map[string]string{"app": "root"}, "./*"))
	assert.NoError(t, err)
	_, err = store.Create(sc("ns-a", "sc-a1", map[string]string{"app": "a1"}, "./*"))
	assert.NoError(t, err)
	_, err = store.Create(sc("ns-a", "sc-a2", map[string]string{"app": "a2"}, "./*"))
	assert.NoError(t, err)
	_, err = store.Create(sc("ns-b", "sc-b", nil, "./*"))
	assert.NoError(t, err)

	push1 := NewPushContext()
	push1.InitContext(env, nil, nil)

	proxyA1 := &Proxy{Type: SidecarProxy, ConfigNamespace: "ns-a", Labels: map[string]string{"app": "a1"}}
	proxyA2 := &Proxy{Type: SidecarProxy, ConfigNamespace: "ns-a", Labels: map[string]string{"app": "a2"}}
	proxyB := &Proxy{Type: SidecarProxy, ConfigNamespace: "ns-b"}
	proxyC := &Proxy{Type: SidecarProxy, ConfigNamespace: "ns-c"}
	gateway := &Proxy{Type: Router, ConfigNamespace: "ns-a"}

	scopeA1 := push1.getSidecarScope(proxyA1, proxyA1.Labels)
	scopeA2 := push1.getSidecarScope(proxyA2, proxyA2.Labels)
	scopeB := push1.getSidecarScope(proxyB, nil)
	scopeC := push1.getSidecarScope(proxyC, nil)
	scopeGW := push1.getSidecarScope(gateway, nil)
	assert.Equal(t, scopeC.Name, "root-default")
	assert.Equal(t, push1.IsRootDefaultSidecar(ConfigKey{Kind: kind.Sidecar, Namespace: rootNS, Name: "root-default"}), true)
	assert.Equal(t, push1.IsRootDefaultSidecar(ConfigKey{Kind: kind.EnvoyFilter, Namespace: rootNS, Name: "root-default"}), false)

	// Update sc-a1 in ns-a: only sc-a1 is rebuilt; sc-a2, ns-b, root fallback, and gateway scopes are reused.
	_, err = store.Update(sc("ns-a", "sc-a1", map[string]string{"app": "a1"}, "*/*"))
	assert.NoError(t, err)
	push2 := NewPushContext()
	push2.InitContext(env, push1, &PushRequest{
		ConfigsUpdated: sets.New(ConfigKey{Kind: kind.Sidecar, Namespace: "ns-a", Name: "sc-a1"}),
	})
	assert.Equal(t, push2.getSidecarScope(proxyA1, proxyA1.Labels) != scopeA1, true)
	assert.Equal(t, push2.getSidecarScope(proxyA2, proxyA2.Labels) == scopeA2, true)
	assert.Equal(t, push2.getSidecarScope(proxyB, nil) == scopeB, true)
	assert.Equal(t, push2.getSidecarScope(proxyC, nil) == scopeC, true)
	assert.Equal(t, push2.getSidecarScope(gateway, nil) == scopeGW, true)

	// Delete the last Sidecar in ns-b: ns-b falls back to root-default while other scopes stay reused.
	assert.NoError(t, store.Delete(gvk.Sidecar, "sc-b", "ns-b", nil))
	push3 := NewPushContext()
	push3.InitContext(env, push2, &PushRequest{
		ConfigsUpdated: sets.New(ConfigKey{Kind: kind.Sidecar, Namespace: "ns-b", Name: "sc-b"}),
	})
	assert.Equal(t, push3.getSidecarScope(proxyB, nil).Name, "root-default")
	assert.Equal(t, push3.getSidecarScope(proxyA2, proxyA2.Labels) == scopeA2, true)
	assert.Equal(t, push3.getSidecarScope(proxyC, nil) == scopeC, true)
	assert.Equal(t, push3.getSidecarScope(gateway, nil) == scopeGW, true)

	// Updating a workload-selected Sidecar in root namespace preserves meshRootSidecarsByNamespace.
	_, err = store.Update(sc(rootNS, "root-app", map[string]string{"app": "root"}, "*/*"))
	assert.NoError(t, err)
	push4 := NewPushContext()
	push4.InitContext(env, push3, &PushRequest{
		ConfigsUpdated: sets.New(ConfigKey{Kind: kind.Sidecar, Namespace: rootNS, Name: "root-app"}),
	})
	assert.Equal(t, push4.getSidecarScope(proxyC, nil) == scopeC, true)
	assert.Equal(t, push4.getSidecarScope(gateway, nil) == scopeGW, true)

	// Deleting root-default clears meshRootSidecarConfig and meshRootSidecarsByNamespace.
	assert.NoError(t, store.Delete(gvk.Sidecar, "root-default", rootNS, nil))
	push5 := NewPushContext()
	push5.InitContext(env, push4, &PushRequest{
		ConfigsUpdated: sets.New(ConfigKey{Kind: kind.Sidecar, Namespace: rootNS, Name: "root-default"}),
	})
	assert.Equal(t, push5.sidecarIndex.meshRootSidecarConfig == nil, true)
	assert.Equal(t, push5.getSidecarScope(proxyC, nil).Name, defaultSidecar)
	assert.Equal(t, push5.getSidecarScope(proxyA2, proxyA2.Labels) == scopeA2, true)
	assert.Equal(t, push5.getSidecarScope(gateway, nil) == scopeGW, true)

	// Creating the first selectorless root Sidecar overrides cached defaultSidecarsByNamespace entries.
	_, err = store.Create(sc(rootNS, "root-default", nil, "./*"))
	assert.NoError(t, err)
	push6 := NewPushContext()
	push6.InitContext(env, push5, &PushRequest{
		ConfigsUpdated: sets.New(ConfigKey{Kind: kind.Sidecar, Namespace: rootNS, Name: "root-default"}),
	})
	assert.Equal(t, push6.sidecarIndex.meshRootSidecarConfig != nil, true)
	assert.Equal(t, push6.getSidecarScope(proxyC, nil).Name, "root-default")
	assert.Equal(t, push6.getSidecarScope(proxyA2, proxyA2.Labels) == scopeA2, true)
	assert.Equal(t, push6.getSidecarScope(gateway, nil) == scopeGW, true)
}

func BenchmarkInitContextSidecarUpdate(b *testing.B) {
	for _, numNS := range []int{100, 500} {
		b.Run(fmt.Sprintf("namespaces=%d", numNS), func(b *testing.B) {
			stop := test.NewStop(b)
			store := NewFakeStore()
			env := NewEnvironment()
			env.ConfigStore = store
			services := make([]*Service, 0, numNS*5)
			proxies := make([]*Proxy, 0, numNS)
			for i := range numNS {
				ns := fmt.Sprintf("ns-%d", i)
				proxies = append(proxies, &Proxy{Type: SidecarProxy, ConfigNamespace: ns})
				for j := range 5 {
					services = append(services, &Service{
						Hostname: host.Name(fmt.Sprintf("svc-%d.%s.svc.cluster.local", j, ns)),
						Attributes: ServiceAttributes{
							Name:      fmt.Sprintf("svc-%d", j),
							Namespace: ns,
						},
						Ports: PortList{{Name: "http", Port: 80, Protocol: protocol.HTTP}},
					})
				}
				_, err := store.Create(config.Config{
					Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Namespace: ns, Name: "default"},
					Spec: &networking.Sidecar{
						Egress: []*networking.IstioEgressListener{{Hosts: []string{"./*"}}},
					},
				})
				if err != nil {
					b.Fatal(err)
				}
			}
			env.ServiceDiscovery = &localServiceDiscovery{services: services}
			env.Watcher = meshwatcher.NewTestWatcher(mesh.DefaultMeshConfig())
			env.Init()
			env.VirtualServiceController = NewVirtualServiceController(store, VSControllerOptions{}, env.Watcher)
			go store.Run(stop)
			go env.VirtualServiceController.Run(stop)
			kube.WaitForCacheSync("bench", stop, store.HasSynced, env.VirtualServiceController.HasSynced)

			basePush := NewPushContext()
			basePush.InitContext(env, nil, nil)
			for _, p := range proxies {
				basePush.getSidecarScope(p, nil)
			}

			req := &PushRequest{
				ConfigsUpdated: sets.New(ConfigKey{Kind: kind.Sidecar, Namespace: "ns-0", Name: "default"}),
			}

			b.Run("InitContext", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					ps := NewPushContext()
					ps.InitContext(env, basePush, req)
				}
			})

			b.Run("InitContext+ResolveScopes", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					ps := NewPushContext()
					ps.InitContext(env, basePush, req)
					for _, p := range proxies {
						ps.getSidecarScope(p, nil)
					}
				}
			})
		})
	}
}

func TestSidecarScope(t *testing.T) {
	test.SetForTest(t, &features.ConvertSidecarScopeConcurrency, 10)
	ps := NewPushContext()
	env := &Environment{Watcher: meshwatcher.NewTestWatcher(&meshconfig.MeshConfig{RootNamespace: "istio-system"})}
	ps.Mesh = env.Mesh()
	ps.ServiceIndex.HostnameAndNamespace["svc1.default.cluster.local"] = map[string]*Service{"default": nil}
	ps.ServiceIndex.HostnameAndNamespace["svc2.nosidecar.cluster.local"] = map[string]*Service{"nosidecar": nil}
	ps.ServiceIndex.HostnameAndNamespace["svc3.istio-system.cluster.local"] = map[string]*Service{"istio-system": nil}

	configStore := NewFakeStore()
	go configStore.Run(test.NewStop(t))
	sidecarWithWorkloadSelector := &networking.Sidecar{
		WorkloadSelector: &networking.WorkloadSelector{
			Labels: map[string]string{"app": "foo"},
		},
		Egress: []*networking.IstioEgressListener{
			{
				Hosts: []string{"default/*"},
			},
		},
		OutboundTrafficPolicy: &networking.OutboundTrafficPolicy{},
	}
	sidecarWithoutWorkloadSelector := &networking.Sidecar{
		Egress: []*networking.IstioEgressListener{
			{
				Hosts: []string{"default/*"},
			},
		},
		OutboundTrafficPolicy: &networking.OutboundTrafficPolicy{},
	}
	configWithWorkloadSelector := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.Sidecar,
			Name:             "foo",
			Namespace:        "default",
		},
		Spec: sidecarWithWorkloadSelector,
	}
	rootConfig := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.Sidecar,
			Name:             "global",
			Namespace:        constants.IstioSystemNamespace,
		},
		Spec: sidecarWithoutWorkloadSelector,
	}
	_, _ = configStore.Create(configWithWorkloadSelector)
	_, _ = configStore.Create(rootConfig)

	env.ConfigStore = configStore
	ps.initSidecarScopes(env)
	cases := []struct {
		proxy    *Proxy
		labels   labels.Instance
		sidecar  string
		describe string
	}{
		{
			proxy:    &Proxy{Type: SidecarProxy, ConfigNamespace: "default"},
			labels:   labels.Instance{"app": "foo"},
			sidecar:  "default/foo",
			describe: "match local sidecar",
		},
		{
			proxy:    &Proxy{Type: SidecarProxy, ConfigNamespace: "default"},
			labels:   labels.Instance{"app": "bar"},
			sidecar:  "default/global",
			describe: "no match local sidecar",
		},
		{
			proxy:    &Proxy{Type: SidecarProxy, ConfigNamespace: "nosidecar"},
			labels:   labels.Instance{"app": "bar"},
			sidecar:  "nosidecar/global",
			describe: "no sidecar",
		},
		{
			proxy:    &Proxy{Type: Router, ConfigNamespace: "istio-system"},
			labels:   labels.Instance{"app": "istio-gateway"},
			sidecar:  "istio-system/default-sidecar",
			describe: "gateway sidecar scope",
		},
	}
	for _, c := range cases {
		t.Run(c.describe, func(t *testing.T) {
			scope := ps.getSidecarScope(c.proxy, c.labels)
			if c.sidecar != scopeToSidecar(scope) {
				t.Errorf("should get sidecar %s but got %s", c.sidecar, scopeToSidecar(scope))
			}
		})
	}
}

func TestRootSidecarScopePropagation(t *testing.T) {
	rootNS := "istio-system"
	defaultNS := "default"
	otherNS := "foo"

	verifyServices := func(sidecarScopeEnabled bool, desc string, ns string, push *PushContext) {
		t.Run(desc, func(t *testing.T) {
			scScope := push.getSidecarScope(&Proxy{Type: SidecarProxy, ConfigNamespace: ns}, nil)
			services := scScope.Services()
			numSvc := 0
			svcList := []string{}
			for _, service := range services {
				svcName := service.Attributes.Name
				svcNS := service.Attributes.Namespace
				if svcNS != ns && svcNS != rootNS {
					numSvc++
				}
				svcList = append(svcList, fmt.Sprintf("%v.%v.cluster.local", svcName, svcNS))
			}
			if sidecarScopeEnabled && numSvc > 0 {
				t.Fatalf("For namespace:%v, should not see services from other ns. Instead got these services: %v", ns, svcList)
			}
		})
	}

	env := NewEnvironment()
	m := mesh.DefaultMeshConfig()
	env.Watcher = meshwatcher.NewTestWatcher(m)
	configStore := NewFakeStore()
	virtualServiceController := NewVirtualServiceController(
		configStore,
		VSControllerOptions{KrtDebugger: krt.GlobalDebugHandler},
		env.Watcher,
	)

	env.ServiceDiscovery = &localServiceDiscovery{
		services: []*Service{
			{
				Hostname: "svc1",
				Ports:    allPorts,
				Attributes: ServiceAttributes{
					Name:      "svc1",
					Namespace: defaultNS,
				},
			},
			{
				Hostname: "svc2",
				Ports:    allPorts,
				Attributes: ServiceAttributes{
					Name:      "svc2",
					Namespace: otherNS,
				},
			},
			{
				Hostname: "svc3",
				Ports:    allPorts,
				Attributes: ServiceAttributes{
					Name:      "svc3",
					Namespace: otherNS,
				},
			},
			{
				Hostname: "svc4",
				Ports:    allPorts,
				Attributes: ServiceAttributes{
					Name:      "svc4",
					Namespace: rootNS,
				},
			},
		},
	}
	env.Init()
	globalSidecar := &networking.Sidecar{
		Egress: []*networking.IstioEgressListener{
			{
				Hosts: []string{"./*", fmt.Sprintf("%v/*", rootNS)},
			},
		},
		OutboundTrafficPolicy: &networking.OutboundTrafficPolicy{},
	}
	rootConfig := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.Sidecar,
			Name:             "global",
			Namespace:        constants.IstioSystemNamespace,
		},
		Spec: globalSidecar,
	}

	_, _ = configStore.Create(rootConfig)
	env.ConfigStore = configStore
	env.VirtualServiceController = virtualServiceController
	stop := test.NewStop(t)
	go configStore.Run(stop)
	go virtualServiceController.Run(stop)
	kube.WaitForCacheSync("test", stop, configStore.HasSynced)
	kube.WaitForCacheSync("test", stop, virtualServiceController.HasSynced)

	testDesc := "Testing root SidecarScope for ns:%v enabled when %v is called."
	when := "createNewContext"
	newPush := NewPushContext()
	newPush.Mesh = env.Mesh()
	newPush.InitContext(env, nil, nil)
	verifyServices(true, fmt.Sprintf(testDesc, otherNS, when), otherNS, newPush)
	verifyServices(true, fmt.Sprintf(testDesc, defaultNS, when), defaultNS, newPush)

	oldPush := newPush
	newPush = NewPushContext()
	newPush.Mesh = env.Mesh()
	svcName := "svc6.foo.cluster.local"
	newPush.InitContext(env, oldPush, &PushRequest{
		ConfigsUpdated: sets.Set[ConfigKey]{
			{Kind: kind.Service, Name: svcName, Namespace: "foo"}: {},
		},
		Reason: nil,
	})
	when = "updateContext(with no changes)"
	verifyServices(true, fmt.Sprintf(testDesc, otherNS, when), otherNS, newPush)
	verifyServices(true, fmt.Sprintf(testDesc, defaultNS, when), defaultNS, newPush)
}

func TestBestEffortInferServiceMTLSMode(t *testing.T) {
	const partialNS string = "partial"
	const wholeNS string = "whole"
	ps := NewPushContext()
	env := &Environment{Watcher: meshwatcher.NewTestWatcher(&meshconfig.MeshConfig{RootNamespace: "istio-system"})}
	sd := &localServiceDiscovery{}
	env.ServiceDiscovery = sd
	ps.Mesh = env.Mesh()

	configStore := NewFakeStore()
	go configStore.Run(test.NewStop(t))

	// Add beta policies
	_, _ = configStore.Create(*createTestPeerAuthenticationResource("default", wholeNS, time.Now(), nil, securityBeta.PeerAuthentication_MutualTLS_STRICT))
	// workload level beta policy.
	_, _ = configStore.Create(*createTestPeerAuthenticationResource("workload-beta-policy", partialNS, time.Now(), &selectorpb.WorkloadSelector{
		MatchLabels: map[string]string{
			"app":     "httpbin",
			"version": "v1",
		},
	}, securityBeta.PeerAuthentication_MutualTLS_DISABLE))

	env.ConfigStore = configStore
	ps.initAuthnPolicies(env)

	instancePlainText := &ServiceInstance{
		Endpoint: &IstioEndpoint{
			Addresses:    []string{"192.168.1.2"},
			EndpointPort: 1000000,
			TLSMode:      DisabledTLSModeLabel,
		},
	}

	cases := []struct {
		name              string
		serviceNamespace  string
		servicePort       int
		serviceResolution Resolution
		serviceInstances  []*ServiceInstance
		wanted            MutualTLSMode
	}{
		{
			name:              "from namespace policy",
			serviceNamespace:  wholeNS,
			servicePort:       80,
			serviceResolution: ClientSideLB,
			wanted:            MTLSStrict,
		},
		{
			name:              "from mesh default",
			serviceNamespace:  partialNS,
			servicePort:       80,
			serviceResolution: ClientSideLB,
			wanted:            MTLSPermissive,
		},
		{
			name:              "headless service with no instances found yet",
			serviceNamespace:  partialNS,
			servicePort:       80,
			serviceResolution: Passthrough,
			wanted:            MTLSDisable,
		},
		{
			name:              "headless service with instances",
			serviceNamespace:  partialNS,
			servicePort:       80,
			serviceResolution: Passthrough,
			serviceInstances:  []*ServiceInstance{instancePlainText},
			wanted:            MTLSDisable,
		},
	}

	serviceName := host.Name("some-service")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service := &Service{
				Hostname:   host.Name(fmt.Sprintf("%s.%s.svc.cluster.local", serviceName, tc.serviceNamespace)),
				Resolution: tc.serviceResolution,
				Attributes: ServiceAttributes{Namespace: tc.serviceNamespace},
			}
			// Intentionally use the externalService with the same name and namespace for test, though
			// these attributes don't matter.
			externalService := &Service{
				Hostname:     host.Name(fmt.Sprintf("%s.%s.svc.cluster.local", serviceName, tc.serviceNamespace)),
				Resolution:   tc.serviceResolution,
				Attributes:   ServiceAttributes{Namespace: tc.serviceNamespace},
				MeshExternal: true,
			}

			sd.serviceInstances = tc.serviceInstances
			port := &Port{
				Port: tc.servicePort,
			}
			if got := ps.BestEffortInferServiceMTLSMode(ps.AuthnPolicies, nil, service, port); got != tc.wanted {
				t.Fatalf("want %s, but got %s", tc.wanted, got)
			}
			if got := ps.BestEffortInferServiceMTLSMode(ps.AuthnPolicies, nil, externalService, port); got != MTLSUnknown {
				t.Fatalf("MTLS mode for external service should always be %s, but got %s", MTLSUnknown, got)
			}
		})
	}
}

func scopeToSidecar(scope *SidecarScope) string {
	if scope == nil {
		return ""
	}
	return scope.Namespace + "/" + scope.Name
}

func TestSetDestinationRuleWithWorkloadSelector(t *testing.T) {
	now := time.Now()
	ps := NewPushContext()
	ps.Mesh = &meshconfig.MeshConfig{RootNamespace: "istio-system"}
	testhost := "httpbin.org"
	app1DestinationRule := config.Config{
		Meta: config.Meta{
			Name:              "nsRule1",
			Namespace:         "test",
			CreationTimestamp: now,
		},
		Spec: &networking.DestinationRule{
			Host:     testhost,
			ExportTo: []string{"test2", "."},
			WorkloadSelector: &selectorpb.WorkloadSelector{
				MatchLabels: map[string]string{"app": "app1"},
			},
			TrafficPolicy: &networking.TrafficPolicy{
				ConnectionPool: &networking.ConnectionPoolSettings{
					Tcp: &networking.ConnectionPoolSettings_TCPSettings{
						ConnectTimeout: &durationpb.Duration{Seconds: 1},
						MaxConnections: 111,
					},
				},
				Tls: &networking.ClientTLSSettings{
					Mode:              networking.ClientTLSSettings_MUTUAL,
					ClientCertificate: "/etc/certs/myclientcert.pem",
					PrivateKey:        "/etc/certs/client_private_key.pem",
					CaCertificates:    "/etc/certs/rootcacerts.pem",
				},
			},
		},
	}
	app2DestinationRule := config.Config{
		Meta: config.Meta{
			Name:              "nsRule2",
			Namespace:         "test",
			CreationTimestamp: now.Add(time.Second),
		},
		Spec: &networking.DestinationRule{
			Host:     testhost,
			ExportTo: []string{"test2", "."},
			WorkloadSelector: &selectorpb.WorkloadSelector{
				MatchLabels: map[string]string{"app": "app2"},
			},
			TrafficPolicy: &networking.TrafficPolicy{
				ConnectionPool: &networking.ConnectionPoolSettings{
					Http: &networking.ConnectionPoolSettings_HTTPSettings{
						MaxRetries: 33,
					},
					Tcp: &networking.ConnectionPoolSettings_TCPSettings{
						ConnectTimeout: &durationpb.Duration{Seconds: 33},
					},
				},
				OutlierDetection: &networking.OutlierDetection{
					Consecutive_5XxErrors: &wrapperspb.UInt32Value{Value: 3},
				},
				Tls: &networking.ClientTLSSettings{
					Mode: networking.ClientTLSSettings_SIMPLE,
				},
			},
		},
	}
	app3DestinationRule := config.Config{
		Meta: config.Meta{
			Name:              "nsRule3",
			Namespace:         "test",
			CreationTimestamp: now.Add(time.Second),
		},
		Spec: &networking.DestinationRule{
			Host:     testhost,
			ExportTo: []string{"test2", "."},
			WorkloadSelector: &selectorpb.WorkloadSelector{
				MatchLabels: map[string]string{"app": "app2"},
			},
			TrafficPolicy: &networking.TrafficPolicy{
				ConnectionPool: &networking.ConnectionPoolSettings{
					Http: &networking.ConnectionPoolSettings_HTTPSettings{
						MaxRetries: 33,
					},
					Tcp: &networking.ConnectionPoolSettings_TCPSettings{
						ConnectTimeout: &durationpb.Duration{Seconds: 33},
					},
				},
				OutlierDetection: &networking.OutlierDetection{
					Consecutive_5XxErrors: &wrapperspb.UInt32Value{Value: 3},
				},
				Tls: &networking.ClientTLSSettings{
					Mode: networking.ClientTLSSettings_SIMPLE,
				},
			},
		},
	}
	namespaceDestinationRule := config.Config{
		Meta: config.Meta{
			Name:              "nsRule4",
			Namespace:         "test",
			CreationTimestamp: now.Add(-time.Second),
		},
		Spec: &networking.DestinationRule{
			Host:     testhost,
			ExportTo: []string{".", "test2"},
			TrafficPolicy: &networking.TrafficPolicy{
				ConnectionPool: &networking.ConnectionPoolSettings{
					Http: &networking.ConnectionPoolSettings_HTTPSettings{
						MaxRetries: 33,
					},
					Tcp: &networking.ConnectionPoolSettings_TCPSettings{
						ConnectTimeout: &durationpb.Duration{Seconds: 33},
					},
				},
				OutlierDetection: &networking.OutlierDetection{
					Consecutive_5XxErrors: &wrapperspb.UInt32Value{Value: 3},
				},
				Tls: &networking.ClientTLSSettings{
					Mode: networking.ClientTLSSettings_SIMPLE,
				},
			},
		},
	}
	testCases := []struct {
		name                   string
		proxyNs                string
		serviceNs              string
		serviceHostname        string
		expectedDrCount        int
		expectedDrName         []string
		expectedNamespacedFrom map[string][]types.NamespacedName
	}{
		{
			name:            "return list of DRs for specific host",
			proxyNs:         "test",
			serviceNs:       "test",
			serviceHostname: testhost,
			expectedDrCount: 3,
			expectedDrName:  []string{app1DestinationRule.Meta.Name, app2DestinationRule.Meta.Name, namespaceDestinationRule.Meta.Name},
			expectedNamespacedFrom: map[string][]types.NamespacedName{
				app1DestinationRule.Meta.Name:      {app1DestinationRule.NamespacedName(), namespaceDestinationRule.NamespacedName()},
				app2DestinationRule.Meta.Name:      {app2DestinationRule.NamespacedName(), app3DestinationRule.NamespacedName(), namespaceDestinationRule.NamespacedName()},
				namespaceDestinationRule.Meta.Name: {namespaceDestinationRule.NamespacedName()},
			},
		},
		{
			name:                   "workload specific DR should not be exported",
			proxyNs:                "test2",
			serviceNs:              "test",
			serviceHostname:        testhost,
			expectedDrCount:        1,
			expectedDrName:         []string{namespaceDestinationRule.Meta.Name},
			expectedNamespacedFrom: map[string][]types.NamespacedName{},
		},
		{
			name:            "rules with same workloadselector should be merged",
			proxyNs:         "test",
			serviceNs:       "test",
			serviceHostname: testhost,
			expectedDrCount: 3,
			expectedDrName:  []string{app1DestinationRule.Meta.Name, app2DestinationRule.Meta.Name, namespaceDestinationRule.Meta.Name},
			expectedNamespacedFrom: map[string][]types.NamespacedName{
				app1DestinationRule.Meta.Name:      {app1DestinationRule.NamespacedName(), namespaceDestinationRule.NamespacedName()},
				app2DestinationRule.Meta.Name:      {app2DestinationRule.NamespacedName(), app3DestinationRule.NamespacedName(), namespaceDestinationRule.NamespacedName()},
				namespaceDestinationRule.Meta.Name: {namespaceDestinationRule.NamespacedName()},
			},
		},
	}

	ps.setDestinationRules([]config.Config{app1DestinationRule, app2DestinationRule, app3DestinationRule, namespaceDestinationRule})

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			drList := ps.destinationRule(tt.proxyNs,
				&Service{
					Hostname: host.Name(tt.serviceHostname),
					Attributes: ServiceAttributes{
						Namespace: tt.serviceNs,
					},
				})
			if len(drList) != tt.expectedDrCount {
				t.Errorf("expected %d destinationRules for host %v got %v", tt.expectedDrCount, tt.serviceHostname, drList)
			}
			for i, dr := range drList {
				if dr.rule.Name != tt.expectedDrName[i] {
					t.Errorf("destinationRuleName expected %v got %v", tt.expectedDrName[i], dr.rule.Name)
				}
			}
			testLocal := ps.destinationRuleIndex.namespaceLocal[tt.proxyNs]
			if testLocal != nil {
				destRules := testLocal.specificDestRules
				for _, dr := range destRules[host.Name(testhost)] {

					// Check if the 'from' values match the expectedFrom map
					expectedFrom := tt.expectedNamespacedFrom[dr.rule.Meta.Name]
					if !reflect.DeepEqual(dr.from, expectedFrom) {
						t.Errorf("Unexpected 'from' value for destination rule %s. Got: %v, Expected: %v", dr.rule.NamespacedName(), dr.from, expectedFrom)
					}
				}
			}
		})
	}
}

func TestSetDestinationRuleMerging(t *testing.T) {
	ps := NewPushContext()
	ps.exportToDefaults.destinationRule = sets.New(visibility.Public)
	testhost := "httpbin.org"
	destinationRuleNamespace1 := config.Config{
		Meta: config.Meta{
			Name:      "rule1",
			Namespace: "test",
		},
		Spec: &networking.DestinationRule{
			Host: testhost,
			Subsets: []*networking.Subset{
				{
					Name: "subset1",
				},
				{
					Name: "subset2",
				},
			},
		},
	}
	destinationRuleNamespace2 := config.Config{
		Meta: config.Meta{
			Name:      "rule2",
			Namespace: "test",
		},
		Spec: &networking.DestinationRule{
			Host: testhost,
			Subsets: []*networking.Subset{
				{
					Name: "subset3",
				},
				{
					Name: "subset4",
				},
			},
		},
	}
	destinationRuleNamespace3 := config.Config{
		Meta: config.Meta{
			Name:      "rule3",
			Namespace: "test",
		},
		Spec: &networking.DestinationRule{
			Host:     testhost,
			ExportTo: []string{"istio-system"},
			Subsets: []*networking.Subset{
				{
					Name: "subset5",
				},
				{
					Name: "subset6",
				},
			},
		},
	}

	expectedDestRules := []types.NamespacedName{
		{Namespace: "test", Name: "rule1"},
		{Namespace: "test", Name: "rule2"},
	}
	publicExpectedDestRules := []types.NamespacedName{
		{Namespace: "test", Name: "rule1"},
		{Namespace: "test", Name: "rule2"},
	}
	ps.setDestinationRules([]config.Config{destinationRuleNamespace1, destinationRuleNamespace2, destinationRuleNamespace3})
	private := ps.destinationRuleIndex.namespaceLocal["test"].specificDestRules[host.Name(testhost)]
	public := ps.destinationRuleIndex.exportedByNamespace["test"].specificDestRules[host.Name(testhost)]
	assert.Equal(t, len(private), 1)
	assert.Equal(t, len(public), 2)
	subsetsLocal := private[0].rule.Spec.(*networking.DestinationRule).Subsets
	subsetsExport := public[0].rule.Spec.(*networking.DestinationRule).Subsets
	assert.Equal(t, private[0].from, expectedDestRules)
	assert.Equal(t, public[0].from, publicExpectedDestRules)
	if len(subsetsLocal) != 4 {
		t.Errorf("want %d, but got %d", 4, len(subsetsLocal))
	}
	if len(subsetsExport) != 4 {
		t.Errorf("want %d, but got %d", 6, len(subsetsExport))
	}

	expectedDestRules = []types.NamespacedName{
		{Namespace: "test", Name: "rule3"},
	}
	subsetsExport = public[1].rule.Spec.(*networking.DestinationRule).Subsets
	assert.Equal(t, public[1].from, expectedDestRules)
	if len(subsetsExport) != 2 {
		t.Errorf("want %d, but got %d", 2, len(subsetsExport))
	}
	if !public[1].exportTo.Contains("istio-system") {
		t.Errorf("want %s, but got %v", "istio-system", public[1].exportTo)
	}
}

func TestSetDestinationRuleBackendPolicyMerging(t *testing.T) {
	testhost := "backend.test.svc.cluster.local"
	userLb := &networking.LoadBalancerSettings{
		LbPolicy: &networking.LoadBalancerSettings_Simple{Simple: networking.LoadBalancerSettings_ROUND_ROBIN},
	}
	userConnPool := &networking.ConnectionPoolSettings{
		Tcp: &networking.ConnectionPoolSettings_TCPSettings{MaxConnections: 7},
	}
	// TLS and RetryBudget are set by both the user rule and the backend policy; the user values must win.
	userTLS := &networking.ClientTLSSettings{Mode: networking.ClientTLSSettings_MUTUAL}
	userRetryBudget := &networking.TrafficPolicy_RetryBudget{MinRetryConcurrency: 5}
	backendLb := &networking.LoadBalancerSettings{
		LbPolicy: &networking.LoadBalancerSettings_Simple{Simple: networking.LoadBalancerSettings_LEAST_REQUEST},
	}
	backendTLS := &networking.ClientTLSSettings{Mode: networking.ClientTLSSettings_SIMPLE}
	backendRetryBudget := &networking.TrafficPolicy_RetryBudget{MinRetryConcurrency: 10}
	// OutlierDetection is set only by the backend policy, so it should fill in.
	backendOutlier := &networking.OutlierDetection{Consecutive_5XxErrors: &wrapperspb.UInt32Value{Value: 3}}

	userRule := config.Config{
		Meta: config.Meta{Name: "user-dr", Namespace: "test", CreationTimestamp: time.Unix(2, 0)},
		Spec: &networking.DestinationRule{
			Host: testhost,
			TrafficPolicy: &networking.TrafficPolicy{
				LoadBalancer:   userLb,
				ConnectionPool: userConnPool,
				Tls:            userTLS,
				RetryBudget:    userRetryBudget,
			},
			Subsets: []*networking.Subset{{Name: "v1"}},
		},
	}
	backendRule := config.Config{
		Meta: config.Meta{
			Name:        "backend.test~istio-gateway",
			Namespace:   "test",
			Annotations: map[string]string{constants.InternalParentNames: "XBackendTrafficPolicy/policy.test"},
		},
		Spec: &networking.DestinationRule{
			Host: testhost,
			TrafficPolicy: &networking.TrafficPolicy{
				LoadBalancer:     backendLb,
				Tls:              backendTLS,
				RetryBudget:      backendRetryBudget,
				OutlierDetection: backendOutlier,
			},
		},
	}

	// The user DestinationRule fields must win over the backend policy regardless of which one
	// was created first, and the backend policy fills in the fields the user rule leaves unset.
	cases := []struct {
		name      string
		backendTS time.Time
	}{
		{name: "backend created first", backendTS: time.Unix(1, 0)},
		{name: "backend created last", backendTS: time.Unix(3, 0)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ps := NewPushContext()
			ps.exportToDefaults.destinationRule = sets.New(visibility.Public)
			backend := backendRule.DeepCopy()
			backend.CreationTimestamp = tc.backendTS
			ps.setDestinationRules([]config.Config{userRule, backend})

			merged := ps.destinationRuleIndex.namespaceLocal["test"].specificDestRules[host.Name(testhost)]
			assert.Equal(t, len(merged), 1)
			tp := merged[0].rule.Spec.(*networking.DestinationRule).TrafficPolicy
			// user fields win, including where both set the same field (Tls, RetryBudget)
			assert.Equal(t, tp.LoadBalancer, userLb)
			assert.Equal(t, tp.ConnectionPool, userConnPool)
			assert.Equal(t, tp.Tls, userTLS)
			assert.Equal(t, tp.RetryBudget, userRetryBudget)
			// backend fills the gaps the user rule leaves unset
			assert.Equal(t, tp.OutlierDetection, backendOutlier)
			// user subsets carry through
			assert.Equal(t, len(merged[0].rule.Spec.(*networking.DestinationRule).Subsets), 1)
		})
	}
}

// TestSetDestinationRuleDoesNotMutateSpec ensures the short host is resolved on a copy, as the spec is shared
// with the config store (and so with other readers such as the in-cluster analyzer). Specs whose host needs no
// resolving are indexed as is, without a copy.
func TestSetDestinationRuleDoesNotMutateSpec(t *testing.T) {
	cases := []struct {
		name     string
		host     string
		domain   string
		wantKey  host.Name
		wildcard bool
		wantCopy bool
	}{
		{name: "short host", host: "sample-app", domain: "example.test", wantKey: "sample-app.demo.svc.example.test", wantCopy: true},
		{name: "short host, empty domain", host: "sample-app", wantKey: "sample-app.demo", wantCopy: true},
		{name: "fqdn", host: "sample-app.demo.svc.example.test", domain: "example.test", wantKey: "sample-app.demo.svc.example.test"},
		{name: "wildcard", host: "*.example.test", domain: "example.test", wantKey: "*.example.test", wildcard: true},
		{name: "wildcard all", host: "*", domain: "example.test", wantKey: "*", wildcard: true},
		{name: "ip", host: "10.0.0.1", domain: "example.test", wantKey: "10.0.0.1"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			ps := NewPushContext()
			ps.Mesh = &meshconfig.MeshConfig{RootNamespace: "istio-system"}
			spec := &networking.DestinationRule{Host: tt.host, Subsets: []*networking.Subset{{Name: "v1"}}}
			ps.setDestinationRules([]config.Config{{
				Meta: config.Meta{Name: "rule", Namespace: "demo", Domain: tt.domain},
				Spec: spec,
			}})

			assert.Equal(t, spec.Host, tt.host)
			local := ps.destinationRuleIndex.namespaceLocal["demo"]
			rules := local.specificDestRules
			if tt.wildcard {
				rules = local.wildcardDestRules
			}
			got := rules[tt.wantKey]
			assert.Equal(t, len(got), 1)
			indexed := got[0].rule.Spec.(*networking.DestinationRule)
			assert.Equal(t, indexed.Host, string(tt.wantKey))
			assert.Equal(t, indexed != spec, tt.wantCopy)
		})
	}

	t.Run("merge", func(t *testing.T) {
		ps := NewPushContext()
		ps.Mesh = &meshconfig.MeshConfig{RootNamespace: "istio-system"}
		specs := []*networking.DestinationRule{
			{Host: "sample-app", Subsets: []*networking.Subset{{Name: "v1"}}},
			{Host: "sample-app", Subsets: []*networking.Subset{{Name: "v2"}}},
		}
		ps.setDestinationRules([]config.Config{
			{Meta: config.Meta{Name: "a", Namespace: "demo", Domain: "example.test"}, Spec: specs[0]},
			{Meta: config.Meta{Name: "b", Namespace: "demo", Domain: "example.test"}, Spec: specs[1]},
		})

		merged := ps.destinationRuleIndex.namespaceLocal["demo"].specificDestRules["sample-app.demo.svc.example.test"]
		assert.Equal(t, len(merged), 1)
		assert.Equal(t, len(merged[0].rule.Spec.(*networking.DestinationRule).Subsets), 2)
		for _, s := range specs {
			assert.Equal(t, s.Host, "sample-app")
			assert.Equal(t, len(s.Subsets), 1)
		}
	})
}

func TestSetDestinationRuleWithExportTo(t *testing.T) {
	ps := NewPushContext()
	ps.Mesh = &meshconfig.MeshConfig{RootNamespace: "istio-system"}
	testhost := "httpbin.org"
	appHost := "foo.app.org"
	wildcardHost1 := "*.org"
	wildcardHost2 := "*.app.org"
	destinationRuleNamespace1 := config.Config{
		Meta: config.Meta{
			Name:      "rule1",
			Namespace: "test1",
		},
		Spec: &networking.DestinationRule{
			Host:     testhost,
			ExportTo: []string{".", "ns1"},
			Subsets: []*networking.Subset{
				{
					Name: "subset1",
				},
				{
					Name: "subset2",
				},
			},
		},
	}
	destinationRuleNamespace2 := config.Config{
		Meta: config.Meta{
			Name:      "rule2",
			Namespace: "test2",
		},
		Spec: &networking.DestinationRule{
			Host:     testhost,
			ExportTo: []string{"test2", "ns1", "test1", "newNS"},
			Subsets: []*networking.Subset{
				{
					Name: "subset3",
				},
				{
					Name: "subset4",
				},
			},
		},
	}
	destinationRuleNamespace3 := config.Config{
		Meta: config.Meta{
			Name:      "rule3",
			Namespace: "test3",
		},
		Spec: &networking.DestinationRule{
			Host:     testhost,
			ExportTo: []string{"test1", "test2", "*"},
			Subsets: []*networking.Subset{
				{
					Name: "subset5",
				},
				{
					Name: "subset6",
				},
			},
		},
	}
	destinationRuleNamespace4Local := config.Config{
		Meta: config.Meta{
			Name:      "rule4-local",
			Namespace: "test4",
		},
		Spec: &networking.DestinationRule{
			Host:     testhost,
			ExportTo: []string{"test4"},
			Subsets: []*networking.Subset{
				{
					Name: "subset15",
				},
				{
					Name: "subset16",
				},
			},
		},
	}
	destinationRuleRootNamespace := config.Config{
		Meta: config.Meta{
			Name:      "rule4",
			Namespace: "istio-system",
		},
		Spec: &networking.DestinationRule{
			Host: testhost,
			Subsets: []*networking.Subset{
				{
					Name: "subset7",
				},
				{
					Name: "subset8",
				},
			},
		},
	}
	destinationRuleRootNamespaceLocal := config.Config{
		Meta: config.Meta{
			Name:      "rule1",
			Namespace: "istio-system",
		},
		Spec: &networking.DestinationRule{
			Host:     testhost,
			ExportTo: []string{"."},
			Subsets: []*networking.Subset{
				{
					Name: "subset9",
				},
				{
					Name: "subset10",
				},
			},
		},
	}
	destinationRuleRootNamespaceLocalWithWildcardHost1 := config.Config{
		Meta: config.Meta{
			Name:      "rule2",
			Namespace: "istio-system",
		},
		Spec: &networking.DestinationRule{
			Host:     wildcardHost1,
			ExportTo: []string{"."},
			Subsets: []*networking.Subset{
				{
					Name: "subset11",
				},
				{
					Name: "subset12",
				},
			},
		},
	}
	destinationRuleRootNamespaceLocalWithWildcardHost2 := config.Config{
		Meta: config.Meta{
			Name:      "rule3",
			Namespace: "istio-system",
		},
		Spec: &networking.DestinationRule{
			Host:     wildcardHost2,
			ExportTo: []string{"."},
			Subsets: []*networking.Subset{
				{
					Name: "subset13",
				},
				{
					Name: "subset14",
				},
			},
		},
	}

	destinationRule5ExportToRootNamespace := config.Config{
		Meta: config.Meta{
			Name:      "rule5",
			Namespace: "test5",
		},
		Spec: &networking.DestinationRule{
			Host:     "api.test.com",
			ExportTo: []string{"istio-system"},
			Subsets: []*networking.Subset{
				{
					Name: "subset5-0",
				},
				{
					Name: "subset5-1",
				},
			},
		},
	}

	destinationRule6ExportToRootNamespace := config.Config{
		Meta: config.Meta{
			Name:      "rule6",
			Namespace: "test6",
		},
		Spec: &networking.DestinationRule{
			Host:     "api.test.com",
			ExportTo: []string{"istio-system"},
			Subsets: []*networking.Subset{
				{
					Name: "subset6-0",
				},
				{
					Name: "subset6-1",
				},
			},
		},
	}
	ps.setDestinationRules([]config.Config{
		destinationRuleNamespace1, destinationRuleNamespace2,
		destinationRuleNamespace3, destinationRuleNamespace4Local,
		destinationRuleRootNamespace, destinationRuleRootNamespaceLocal,
		destinationRuleRootNamespaceLocalWithWildcardHost1, destinationRuleRootNamespaceLocalWithWildcardHost2,
		destinationRule5ExportToRootNamespace, destinationRule6ExportToRootNamespace,
	})
	cases := []struct {
		proxyNs     string
		serviceNs   string
		host        string
		wantSubsets []string
	}{
		{
			proxyNs:     "test1",
			serviceNs:   "test1",
			host:        testhost,
			wantSubsets: []string{"subset1", "subset2"},
		},
		{
			proxyNs:     "test1",
			serviceNs:   "test2",
			host:        testhost,
			wantSubsets: []string{"subset1", "subset2"},
		},
		{
			proxyNs:     "test2",
			serviceNs:   "test1",
			host:        testhost,
			wantSubsets: []string{"subset3", "subset4"},
		},
		{
			proxyNs:     "newNS",
			serviceNs:   "test2",
			host:        testhost,
			wantSubsets: []string{"subset3", "subset4"},
		},
		{
			proxyNs:     "test3",
			serviceNs:   "test1",
			host:        testhost,
			wantSubsets: []string{"subset5", "subset6"},
		},
		{
			proxyNs:     "test5",
			serviceNs:   "test4",
			host:        testhost,
			wantSubsets: []string{"subset7", "subset8"},
		},
		{
			proxyNs:     "ns1",
			serviceNs:   "test1",
			host:        testhost,
			wantSubsets: []string{"subset1", "subset2"},
		},
		{
			proxyNs:     "ns1",
			serviceNs:   "random",
			host:        testhost,
			wantSubsets: []string{"subset7", "subset8"},
		},
		{
			proxyNs:     "random",
			serviceNs:   "random",
			host:        testhost,
			wantSubsets: []string{"subset7", "subset8"},
		},
		{
			proxyNs:     "test3",
			serviceNs:   "random",
			host:        testhost,
			wantSubsets: []string{"subset5", "subset6"},
		},
		{
			proxyNs:     "istio-system",
			serviceNs:   "random",
			host:        testhost,
			wantSubsets: []string{"subset9", "subset10"},
		},
		{
			proxyNs:     "istio-system",
			serviceNs:   "istio-system",
			host:        testhost,
			wantSubsets: []string{"subset9", "subset10"},
		},
		{
			proxyNs:     "istio-system",
			serviceNs:   "istio-system",
			host:        appHost,
			wantSubsets: []string{"subset13", "subset14"},
		},
		// dr in the svc ns takes effect on proxy in root ns
		{
			proxyNs:     "istio-system",
			serviceNs:   "test5",
			host:        "api.test.com",
			wantSubsets: []string{"subset5-0", "subset5-1"},
		},
		// dr in the svc ns takes effect on proxy in root ns
		{
			proxyNs:     "istio-system",
			serviceNs:   "test6",
			host:        "api.test.com",
			wantSubsets: []string{"subset6-0", "subset6-1"},
		},
		// both svc and dr namespace is not equal to proxy ns, the dr will not take effect on the proxy
		{
			proxyNs:     "istio-system",
			serviceNs:   "test7",
			host:        "api.test.com",
			wantSubsets: nil,
		},
	}
	for _, tt := range cases {
		t.Run(fmt.Sprintf("%s-%s", tt.proxyNs, tt.serviceNs), func(t *testing.T) {
			out := ps.destinationRule(tt.proxyNs,
				&Service{
					Hostname: host.Name(tt.host),
					Attributes: ServiceAttributes{
						Namespace: tt.serviceNs,
					},
				})
			if tt.wantSubsets == nil {
				if len(out) != 0 {
					t.Fatalf("proxy in %s namespace: unexpected dr found %+v", tt.proxyNs, out)
				}
				return
			}

			if len(out) == 0 {
				t.Fatalf("proxy in %s namespace: dest rule is nil, expected subsets %+v", tt.proxyNs, tt.wantSubsets)
			}
			destRuleConfig := out[0]
			destRule := destRuleConfig.rule.Spec.(*networking.DestinationRule)
			var gotSubsets []string
			for _, ss := range destRule.Subsets {
				gotSubsets = append(gotSubsets, ss.Name)
			}
			if !reflect.DeepEqual(gotSubsets, tt.wantSubsets) {
				t.Fatalf("want %+v, got %+v", tt.wantSubsets, gotSubsets)
			}
		})
	}
}

func TestVirtualServiceWithExportTo(t *testing.T) {
	ps := NewPushContext()
	env := &Environment{Watcher: meshwatcher.NewTestWatcher(&meshconfig.MeshConfig{RootNamespace: "zzz"})}
	ps.Mesh = env.Mesh()
	fakeStore := NewFakeStore()
	var controller ConfigStoreController = fakeStore
	gatewayName := "default/gateway"

	rule1 := config.Config{
		Meta: config.Meta{
			Name:             "rule1",
			Namespace:        "test1",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &networking.VirtualService{
			Hosts:    []string{"rule1.com"},
			ExportTo: []string{".", "ns1"},
		},
	}
	rule2 := config.Config{
		Meta: config.Meta{
			Name:             "rule2",
			Namespace:        "test2",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &networking.VirtualService{
			Hosts:    []string{"rule2.com"},
			ExportTo: []string{"test2", "ns1", "test1"},
		},
	}
	rule2Gw := config.Config{
		Meta: config.Meta{
			Name:             "rule2Gw",
			Namespace:        "test2",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &networking.VirtualService{
			Gateways: []string{gatewayName, constants.IstioMeshGateway},
			Hosts:    []string{"rule2gw.com"},
			ExportTo: []string{"test2", "ns1", "test1"},
		},
	}
	rule3 := config.Config{
		Meta: config.Meta{
			Name:             "rule3",
			Namespace:        "test3",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &networking.VirtualService{
			Gateways: []string{constants.IstioMeshGateway},
			Hosts:    []string{"rule3.com"},
			ExportTo: []string{"test1", "test2", "*"},
		},
	}
	rule3Gw := config.Config{
		Meta: config.Meta{
			Name:             "rule3Gw",
			Namespace:        "test3",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &networking.VirtualService{
			Gateways: []string{gatewayName},
			Hosts:    []string{"rule3gw.com"},
			ExportTo: []string{"test1", "test2", "*"},
		},
	}
	rootNS := config.Config{
		Meta: config.Meta{
			Name:             "zzz",
			Namespace:        "zzz",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &networking.VirtualService{
			Hosts: []string{"rootNS.com"},
		},
	}

	for _, c := range []config.Config{rule1, rule2, rule3, rule2Gw, rule3Gw, rootNS} {
		if _, err := controller.Create(c); err != nil {
			t.Fatalf("could not create %v", c.Name)
		}
	}

	env.VirtualServiceController = NewVirtualServiceController(
		controller,
		VSControllerOptions{KrtDebugger: krt.GlobalDebugHandler},
		env.Watcher,
	)

	stop := test.NewStop(t)
	go controller.Run(stop)
	go env.VirtualServiceController.Run(stop)
	kube.WaitForCacheSync("test", stop, controller.HasSynced)
	kube.WaitForCacheSync("test", stop, env.VirtualServiceController.HasSynced)

	env.ConfigStore = controller
	ps.initDefaultExportMaps()
	ps.initVirtualServices(env)

	cases := []struct {
		proxyNs   string
		gateway   string
		wantHosts []string
	}{
		{
			proxyNs:   "test1",
			wantHosts: []string{"rule1.com", "rule2.com", "rule2gw.com", "rule3.com", "rootNS.com"},
			gateway:   constants.IstioMeshGateway,
		},
		{
			proxyNs:   "test2",
			wantHosts: []string{"rule2.com", "rule2gw.com", "rule3.com", "rootNS.com"},
			gateway:   constants.IstioMeshGateway,
		},
		{
			proxyNs:   "ns1",
			wantHosts: []string{"rule1.com", "rule2.com", "rule2gw.com", "rule3.com", "rootNS.com"},
			gateway:   constants.IstioMeshGateway,
		},
		{
			proxyNs:   "random",
			wantHosts: []string{"rule3.com", "rootNS.com"},
			gateway:   constants.IstioMeshGateway,
		},
		{
			proxyNs:   "test1",
			wantHosts: []string{"rule2gw.com", "rule3gw.com"},
			gateway:   gatewayName,
		},
		{
			proxyNs:   "test2",
			wantHosts: []string{"rule2gw.com", "rule3gw.com"},
			gateway:   gatewayName,
		},
		{
			proxyNs:   "ns1",
			wantHosts: []string{"rule2gw.com", "rule3gw.com"},
			gateway:   gatewayName,
		},
		{
			proxyNs:   "random",
			wantHosts: []string{"rule3gw.com"},
			gateway:   gatewayName,
		},
	}
	for _, tt := range cases {
		t.Run(fmt.Sprintf("%s-%s", tt.proxyNs, tt.gateway), func(t *testing.T) {
			rules := ps.virtualServicesForGateway(tt.proxyNs, tt.gateway)
			gotHosts := make([]string, 0)
			for _, r := range rules {
				vs := r.Spec.(*networking.VirtualService)
				gotHosts = append(gotHosts, vs.Hosts...)
			}
			if !reflect.DeepEqual(gotHosts, tt.wantHosts) {
				t.Errorf("want %+v, got %+v", tt.wantHosts, gotHosts)
			}
		})
	}
}

// TestVirtualServiceWithDefaultExportTo verifies that meshConfig.defaultVirtualServiceExportTo entries
// that name specific namespaces (e.g. [".", "ns1"]) are honored for virtual services that do not set
// their own exportTo: such virtual services stay private to their own namespace AND are exported to the
// additional namespaces listed in the default. It also asserts no duplicate entry is produced for the
// virtual service's own namespace.
func TestVirtualServiceWithDefaultExportTo(t *testing.T) {
	ps := NewPushContext()
	m := &meshconfig.MeshConfig{
		RootNamespace:                 "zzz",
		DefaultVirtualServiceExportTo: []string{".", "ns1"},
	}
	env := &Environment{Watcher: meshwatcher.NewTestWatcher(m)}
	ps.Mesh = env.Mesh()
	fakeStore := NewFakeStore()
	var controller ConfigStoreController = fakeStore
	gatewayName := "default/gateway"

	// Mesh-gateway virtual service with no exportTo in namespace test1 -> default [".", "ns1"] applies.
	meshRule1 := config.Config{
		Meta: config.Meta{Name: "mesh-rule1", Namespace: "test1", GroupVersionKind: gvk.VirtualService},
		Spec: &networking.VirtualService{Hosts: []string{"mesh-rule1.com"}},
	}
	// Mesh-gateway virtual service with no exportTo in namespace test2.
	meshRule2 := config.Config{
		Meta: config.Meta{Name: "mesh-rule2", Namespace: "test2", GroupVersionKind: gvk.VirtualService},
		Spec: &networking.VirtualService{Hosts: []string{"mesh-rule2.com"}},
	}
	// Gateway-scoped virtual service with no exportTo in namespace test1.
	gwRule := config.Config{
		Meta: config.Meta{Name: "gw-rule", Namespace: "test1", GroupVersionKind: gvk.VirtualService},
		Spec: &networking.VirtualService{Gateways: []string{gatewayName}, Hosts: []string{"gw-rule.com"}},
	}

	for _, c := range []config.Config{meshRule1, meshRule2, gwRule} {
		if _, err := controller.Create(c); err != nil {
			t.Fatalf("could not create %v", c.Name)
		}
	}

	env.VirtualServiceController = NewVirtualServiceController(
		controller,
		VSControllerOptions{KrtDebugger: krt.GlobalDebugHandler},
		env.Watcher,
	)

	stop := test.NewStop(t)
	go controller.Run(stop)
	go env.VirtualServiceController.Run(stop)
	kube.WaitForCacheSync("test", stop, controller.HasSynced)
	kube.WaitForCacheSync("test", stop, env.VirtualServiceController.HasSynced)

	env.ConfigStore = controller
	ps.initDefaultExportMaps()
	ps.initVirtualServices(env)

	cases := []struct {
		name      string
		proxyNs   string
		gateway   string
		wantHosts []string
	}{
		{
			name:      "own namespace sees private default virtual service exactly once",
			proxyNs:   "test1",
			gateway:   constants.IstioMeshGateway,
			wantHosts: []string{"mesh-rule1.com"},
		},
		{
			name:      "additional default namespace sees virtual services exported from all namespaces",
			proxyNs:   "ns1",
			gateway:   constants.IstioMeshGateway,
			wantHosts: []string{"mesh-rule1.com", "mesh-rule2.com"},
		},
		{
			name:      "unrelated namespace only sees its own private default virtual service",
			proxyNs:   "test2",
			gateway:   constants.IstioMeshGateway,
			wantHosts: []string{"mesh-rule2.com"},
		},
		{
			name:      "unrelated namespace sees no default-private virtual services",
			proxyNs:   "random",
			gateway:   constants.IstioMeshGateway,
			wantHosts: []string{},
		},
		{
			name:      "gateway-scoped virtual service visible to its own namespace exactly once",
			proxyNs:   "test1",
			gateway:   gatewayName,
			wantHosts: []string{"gw-rule.com"},
		},
		{
			name:      "gateway-scoped virtual service exported to additional default namespace",
			proxyNs:   "ns1",
			gateway:   gatewayName,
			wantHosts: []string{"gw-rule.com"},
		},
		{
			name:      "gateway-scoped virtual service not visible to unrelated namespace",
			proxyNs:   "random",
			gateway:   gatewayName,
			wantHosts: []string{},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			rules := ps.virtualServicesForGateway(tt.proxyNs, tt.gateway)
			gotHosts := make([]string, 0)
			for _, r := range rules {
				vs := r.Spec.(*networking.VirtualService)
				gotHosts = append(gotHosts, vs.Hosts...)
			}
			if !reflect.DeepEqual(gotHosts, tt.wantHosts) {
				t.Errorf("want %+v, got %+v", tt.wantHosts, gotHosts)
			}
		})
	}
}

func TestInitVirtualService(t *testing.T) {
	testCase := func(legacy bool, ns1GatewayExpectedDestinations, ns5GatewayExpectedDestinations sets.String) {
		test.SetForTest(t, &features.FilterGatewayClusterConfig, true)
		test.SetForTest(t, &features.ScopeGatewayToNamespace, legacy)
		ps := NewPushContext()
		env := &Environment{Watcher: meshwatcher.NewTestWatcher(&meshconfig.MeshConfig{RootNamespace: "istio-system"})}
		ps.Mesh = env.Mesh()
		fakeStore := NewFakeStore()
		var controller ConfigStoreController = fakeStore

		gatewayName := "ns1/gateway"
		root := config.Config{
			Meta: config.Meta{
				GroupVersionKind: gvk.VirtualService,
				Name:             "root",
				Namespace:        "ns1",
			},
			Spec: &networking.VirtualService{
				ExportTo: []string{"*"},
				Hosts:    []string{"*.org"},
				Gateways: []string{"gateway"},
				Http: []*networking.HTTPRoute{
					{
						Match: []*networking.HTTPMatchRequest{
							{
								Uri: &networking.StringMatch{
									MatchType: &networking.StringMatch_Prefix{Prefix: "/productpage"},
								},
							},
							{
								Uri: &networking.StringMatch{
									MatchType: &networking.StringMatch_Exact{Exact: "/login"},
								},
							},
						},
						Delegate: &networking.Delegate{
							Name:      "delegate",
							Namespace: "ns2",
						},
					},
				},
			},
		}
		delegate := config.Config{
			Meta: config.Meta{
				GroupVersionKind: gvk.VirtualService,
				Name:             "delegate",
				Namespace:        "ns2",
			},
			Spec: &networking.VirtualService{
				ExportTo: []string{"*"},
				Hosts:    []string{},
				Gateways: []string{gatewayName},
				Http: []*networking.HTTPRoute{
					{
						Route: []*networking.HTTPRouteDestination{
							{
								Destination: &networking.Destination{
									Host: "delegate",
									Port: &networking.PortSelector{
										Number: 80,
									},
								},
							},
						},
					},
				},
			},
		}
		public := config.Config{
			Meta: config.Meta{
				GroupVersionKind: gvk.VirtualService,
				Name:             "public",
				Namespace:        "ns3",
			},
			Spec: &networking.VirtualService{
				Hosts:    []string{"*.org"},
				Gateways: []string{gatewayName},
				Http: []*networking.HTTPRoute{
					{
						Route: []*networking.HTTPRouteDestination{
							{
								Destination: &networking.Destination{
									Host: "public",
									Port: &networking.PortSelector{
										Number: 80,
									},
								},
							},
						},
					},
				},
			},
		}
		private := config.Config{
			Meta: config.Meta{
				GroupVersionKind: gvk.VirtualService,
				Name:             "private",
				Namespace:        "ns1",
			},
			Spec: &networking.VirtualService{
				ExportTo: []string{".", "ns2"},
				Hosts:    []string{"*.org"},
				Gateways: []string{gatewayName},
				Http: []*networking.HTTPRoute{
					{
						Route: []*networking.HTTPRouteDestination{
							{
								Destination: &networking.Destination{
									Host: "private",
									Port: &networking.PortSelector{
										Number: 80,
									},
								},
							},
						},
					},
				},
			},
		}
		invisible := config.Config{
			Meta: config.Meta{
				GroupVersionKind: gvk.VirtualService,
				Name:             "invisible",
				Namespace:        "ns5",
			},
			Spec: &networking.VirtualService{
				Hosts:    []string{"*.org"},
				Gateways: []string{"gateway", "mesh"},
				Http: []*networking.HTTPRoute{
					{
						Route: []*networking.HTTPRouteDestination{
							{
								Destination: &networking.Destination{
									Host: "invisible",
									Port: &networking.PortSelector{
										Number: 80,
									},
								},
							},
						},
					},
				},
			},
		}

		sourceNamespaceMatch := config.Config{
			Meta: config.Meta{
				GroupVersionKind: gvk.VirtualService,
				Name:             "matchNs1FromDifferentNamespace",
				Namespace:        "ns5",
			},
			Spec: &networking.VirtualService{
				Hosts:    []string{"*.org"},
				Gateways: []string{gatewayName},
				Http: []*networking.HTTPRoute{
					{
						Match: []*networking.HTTPMatchRequest{
							{
								SourceNamespace: "ns1",
							},
						},
						Route: []*networking.HTTPRouteDestination{
							{
								Destination: &networking.Destination{
									Host: "match-ns1",
									Port: &networking.PortSelector{
										Number: 80,
									},
								},
							},
						},
					},
				},
			},
		}

		sourceNamespaceMatchWithoutGatewayNamespace := config.Config{
			Meta: config.Meta{
				GroupVersionKind: gvk.VirtualService,
				Name:             "matchNs1-without-explicit-gateway-namespace",
				Namespace:        "ns1",
			},
			Spec: &networking.VirtualService{
				ExportTo: []string{".", "ns3"},
				Hosts:    []string{"*.org"},
				Gateways: []string{"gateway"},
				Http: []*networking.HTTPRoute{
					{
						Match: []*networking.HTTPMatchRequest{
							{
								SourceNamespace: "ns1",
							},
						},
						Route: []*networking.HTTPRouteDestination{
							{
								Destination: &networking.Destination{
									Host: "match-ns1",
									Port: &networking.PortSelector{
										Number: 80,
									},
								},
							},
						},
					},
				},
			},
		}
		sourceNamespaceNotMatch := config.Config{
			Meta: config.Meta{
				GroupVersionKind: gvk.VirtualService,
				Name:             "matchNs7",
				Namespace:        "ns7",
			},
			Spec: &networking.VirtualService{
				Hosts:    []string{"*.org"},
				Gateways: []string{gatewayName},
				Http: []*networking.HTTPRoute{
					{
						Match: []*networking.HTTPMatchRequest{
							{
								SourceNamespace: "ns7",
							},
						},
						Route: []*networking.HTTPRouteDestination{
							{
								Destination: &networking.Destination{
									Host: "match-ns7",
									Port: &networking.PortSelector{
										Number: 80,
									},
								},
							},
						},
					},
				},
			},
		}
		for _, c := range []config.Config{
			root,
			delegate,
			public,
			private,
			invisible,
			sourceNamespaceMatch,
			sourceNamespaceMatchWithoutGatewayNamespace,
			sourceNamespaceNotMatch,
		} {
			if _, err := controller.Create(c); err != nil {
				t.Fatalf("could not create %v", c.Name)
			}
		}

		env.VirtualServiceController = NewVirtualServiceController(
			controller,
			VSControllerOptions{KrtDebugger: krt.GlobalDebugHandler},
			env.Watcher,
		)

		stop := test.NewStop(t)
		go controller.Run(stop)
		go env.VirtualServiceController.Run(stop)
		kube.WaitForCacheSync("test", stop, controller.HasSynced)
		kube.WaitForCacheSync("test", stop, env.VirtualServiceController.HasSynced)

		env.ConfigStore = controller
		ps.initDefaultExportMaps()
		ps.initVirtualServices(env)

		t.Run("resolve shortname", func(t *testing.T) {
			rules := ps.virtualServicesForGateway("ns1", gatewayName)
			if len(rules) != 6 {
				t.Fatalf("wanted 6 virtualservice for gateway %s, actually got %d", gatewayName, len(rules))
			}
			gotHTTPHosts := make([]string, 0)
			for _, r := range rules {
				vs := r.Spec.(*networking.VirtualService)
				for _, route := range vs.GetHttp() {
					for _, dst := range route.Route {
						gotHTTPHosts = append(gotHTTPHosts, dst.Destination.Host)
					}
				}
			}
			if !reflect.DeepEqual(gotHTTPHosts, []string{"match-ns1.ns1", "private.ns1", "match-ns1.ns5", "match-ns7.ns7", "public.ns3", "delegate.ns2"}) {
				t.Errorf("got %+v", gotHTTPHosts)
			}
		})

		t.Run("destinations by gateway", func(t *testing.T) {
			got := ps.virtualServiceIndex.destinationsByGateway
			want := map[string]sets.String{
				gatewayName:   ns1GatewayExpectedDestinations,
				"ns5/gateway": ns5GatewayExpectedDestinations,
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("destinationsByGateway: got %+v, want: %+v", got, want)
			}
		})
	}

	testCase(
		false,
		sets.New("delegate.ns2", "public.ns3", "private.ns1", "match-ns1.ns5", "match-ns1.ns1", "match-ns7.ns7"),
		sets.New("invisible.ns5"),
	)
	testCase(
		true,
		sets.New("delegate.ns2", "public.ns3", "private.ns1", "match-ns1.ns5", "match-ns1.ns1"),
		sets.New("invisible.ns5"),
	)
}

func TestServiceWithExportTo(t *testing.T) {
	ps := NewPushContext()
	env := NewEnvironment()
	env.Watcher = meshwatcher.NewTestWatcher(&meshconfig.MeshConfig{RootNamespace: "zzz"})
	ps.Mesh = env.Mesh()

	svc1 := &Service{
		Hostname: "svc1",
		Attributes: ServiceAttributes{
			Namespace: "test1",
			ExportTo:  sets.New(visibility.Private, visibility.Instance("ns1")),
		},
	}
	svc2 := &Service{
		Hostname: "svc2",
		Attributes: ServiceAttributes{
			Namespace: "test2",
			ExportTo: sets.New(
				visibility.Instance("test1"),
				visibility.Instance("ns1"),
				visibility.Instance("test2"),
			),
		},
	}
	svc3 := &Service{
		Hostname: "svc3",
		Attributes: ServiceAttributes{
			Namespace: "test3",
			ExportTo: sets.New(
				visibility.Instance("test1"),
				visibility.Public,
				visibility.Instance("test2"),
			),
		},
	}
	svc4 := &Service{
		Hostname: "svc4",
		Attributes: ServiceAttributes{
			Namespace:       "test4",
			ServiceRegistry: provider.External,
		},
	}
	svc4_1 := &Service{
		Hostname: "svc4",
		Attributes: ServiceAttributes{
			Namespace:       "test4",
			ServiceRegistry: provider.External,
		},
	}
	// kubernetes service will override non kubernetes
	svc4_2 := &Service{
		Hostname: "svc4",
		Attributes: ServiceAttributes{
			Namespace:       "test4",
			ServiceRegistry: provider.Kubernetes,
		},
	}
	env.ServiceDiscovery = &localServiceDiscovery{
		services: []*Service{svc1, svc2, svc3, svc4, svc4_1, svc4_2},
	}
	ps.initDefaultExportMaps()
	ps.initServiceRegistry(env, nil)
	assert.Equal(t, ps.ServiceIndex.HostnameAndNamespace[svc4.Hostname][svc4.Attributes.Namespace].Attributes.ServiceRegistry, provider.Kubernetes)
	cases := []struct {
		proxyNs   string
		wantHosts []string
	}{
		{
			proxyNs:   "test1",
			wantHosts: []string{"svc1", "svc2", "svc3", "svc4", "svc4", "svc4"},
		},
		{
			proxyNs:   "test2",
			wantHosts: []string{"svc2", "svc3", "svc4", "svc4", "svc4"},
		},
		{
			proxyNs:   "ns1",
			wantHosts: []string{"svc1", "svc2", "svc3", "svc4", "svc4", "svc4"},
		},
		{
			proxyNs:   "random",
			wantHosts: []string{"svc3", "svc4", "svc4", "svc4"},
		},
	}
	for _, tt := range cases {
		services := ps.servicesExportedToNamespace(tt.proxyNs)
		gotHosts := make([]string, 0)
		for _, r := range services {
			gotHosts = append(gotHosts, string(r.Hostname))
		}
		if !reflect.DeepEqual(gotHosts, tt.wantHosts) {
			t.Errorf("proxy in %s namespace: want %+v, got %+v", tt.proxyNs, tt.wantHosts, gotHosts)
		}
	}
}

func TestInstancesByPort(t *testing.T) {
	ps := NewPushContext()
	env := NewEnvironment()
	env.Watcher = meshwatcher.NewTestWatcher(&meshconfig.MeshConfig{RootNamespace: "zzz"})
	ps.Mesh = env.Mesh()

	// Test the Service Entry merge with same host with different generates
	// correct instances by port.
	svc5_1 := &Service{
		Hostname: "svc5",
		Attributes: ServiceAttributes{
			Namespace:       "test5",
			ServiceRegistry: provider.External,
			ExportTo: sets.New(
				visibility.Instance("test5"),
			),
		},
		Ports:      port7000,
		Resolution: DNSLB,
	}
	svc5_2 := &Service{
		Hostname: "svc5",
		Attributes: ServiceAttributes{
			Namespace:       "test5",
			ServiceRegistry: provider.External,
			ExportTo: sets.New(
				visibility.Instance("test5"),
			),
		},
		Ports:      port8000,
		Resolution: DNSLB,
	}

	env.ServiceDiscovery = &localServiceDiscovery{
		services: []*Service{svc5_1, svc5_2},
	}

	env.EndpointIndex.shardsBySvc = map[string]map[string]*EndpointShards{
		svc5_1.Hostname.String(): {
			svc5_1.Attributes.Namespace: {
				Shards: map[ShardKey][]*IstioEndpoint{
					{Cluster: "Kubernetes", Provider: provider.External}: {
						&IstioEndpoint{
							Addresses:       []string{"1.1.1.1"},
							EndpointPort:    7000,
							ServicePortName: "uds",
						},
						&IstioEndpoint{
							Addresses:       []string{"1.1.1.2", "2001:1::2"},
							EndpointPort:    8000,
							ServicePortName: "uds",
						},
					},
				},
			},
		},
	}

	ps.initServiceRegistry(env, nil)
	instancesByPort := ps.ServiceIndex.instancesByPort[svc5_1.Key()]
	assert.Equal(t, len(instancesByPort), 2)
}

func TestGetHostsFromMeshConfig(t *testing.T) {
	ps := NewPushContext()
	env := NewEnvironment()
	env.Watcher = meshwatcher.NewTestWatcher(&meshconfig.MeshConfig{
		RootNamespace: "istio-system",
		ExtensionProviders: []*meshconfig.MeshConfig_ExtensionProvider{
			{
				Name: "otel",
				Provider: &meshconfig.MeshConfig_ExtensionProvider_EnvoyOtelAls{
					EnvoyOtelAls: &meshconfig.MeshConfig_ExtensionProvider_EnvoyOpenTelemetryLogProvider{
						Service: "otel.foo.svc.cluster.local",
						Port:    9811,
					},
				},
			},
			{
				Name: "otel-ns-scoped",
				Provider: &meshconfig.MeshConfig_ExtensionProvider_EnvoyOtelAls{
					EnvoyOtelAls: &meshconfig.MeshConfig_ExtensionProvider_EnvoyOpenTelemetryLogProvider{
						Service: "bar/otel.example.com",
						Port:    9811,
					},
				},
			},
			{
				Name: "otel-missing-ns-scoped",
				Provider: &meshconfig.MeshConfig_ExtensionProvider_EnvoyOtelAls{
					EnvoyOtelAls: &meshconfig.MeshConfig_ExtensionProvider_EnvoyOpenTelemetryLogProvider{
						Service: "wrong-ns/otel-wrong.example.com",
						Port:    9811,
					},
				},
			},
		},
		DefaultProviders: &meshconfig.MeshConfig_DefaultProviders{
			AccessLogging: []string{"otel"},
		},
	})
	ps.Mesh = env.Mesh()
	fakeStore := NewFakeStore()
	var controller ConfigStoreController = fakeStore
	gatewayName := "ns1/gateway"

	vs1 := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "vs1",
			Namespace:        "ns1",
		},
		Spec: &networking.VirtualService{
			Hosts:    []string{"*.org"},
			Gateways: []string{"gateway"},
			Http: []*networking.HTTPRoute{
				{
					Match: []*networking.HTTPMatchRequest{
						{
							Uri: &networking.StringMatch{
								MatchType: &networking.StringMatch_Prefix{Prefix: "/productpage"},
							},
						},
						{
							Uri: &networking.StringMatch{
								MatchType: &networking.StringMatch_Exact{Exact: "/login"},
							},
						},
					},
					Delegate: &networking.Delegate{
						Name:      "vs2",
						Namespace: "ns2",
					},
				},
			},
		},
	}
	vs2 := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.VirtualService,
			Name:             "vs2",
			Namespace:        "ns2",
		},
		Spec: &networking.VirtualService{
			Hosts:    []string{},
			Gateways: []string{gatewayName},
			Http: []*networking.HTTPRoute{
				{
					Route: []*networking.HTTPRouteDestination{},
				},
			},
		},
	}
	ef := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.EnvoyFilter,
			Annotations:      map[string]string{"envoyfilter.istio.io/referenced-services": "envoyfilter.example.com,ratelimiting/grls.ratelimiting.svc.cluster.local"},
			Name:             "ef",
			Namespace:        "istio-system",
		},
		Spec: &networking.EnvoyFilter{},
	}

	for _, c := range []config.Config{vs1, vs2, ef} {
		if _, err := controller.Create(c); err != nil {
			t.Fatalf("could not create %v", c.Name)
		}
	}

	env.VirtualServiceController = NewVirtualServiceController(
		controller,
		VSControllerOptions{KrtDebugger: krt.GlobalDebugHandler},
		env.Watcher,
	)

	stop := test.NewStop(t)
	go controller.Run(stop)
	go env.VirtualServiceController.Run(stop)
	kube.WaitForCacheSync("test", stop, controller.HasSynced)
	kube.WaitForCacheSync("test", stop, env.VirtualServiceController.HasSynced)

	env.ConfigStore = controller
	test.SetForTest(t, &features.FilterGatewayClusterConfig, true)
	ps.initTelemetry(env)
	ps.initDefaultExportMaps()
	ps.initVirtualServices(env)
	env.ServiceDiscovery = &localServiceDiscovery{
		services: []*Service{
			{
				Hostname:   "otel.foo.svc.cluster.local",
				Attributes: ServiceAttributes{Namespace: "foo"},
			},
			{
				Hostname:   "otel.example.com",
				Attributes: ServiceAttributes{Namespace: "bar"},
			},
			{
				Hostname:   "otel-wrong.example.com",
				Attributes: ServiceAttributes{Namespace: "some-ns"},
			},
			{
				Hostname:   "envoyfilter.example.com",
				Attributes: ServiceAttributes{Namespace: "some-ns"},
			},
			{
				Hostname:   "grls.ratelimiting.svc.cluster.local",
				Attributes: ServiceAttributes{Namespace: "ratelimiting"},
			},
		},
	}
	ps.initDefaultExportMaps()
	ps.initEnvoyFilters(env, nil, nil)
	ps.initServiceRegistry(env, nil)
	proxy := &Proxy{Type: Router}
	proxy.SetGatewaysForProxy(ps)
	proxy.SetSidecarScope(ps)
	patches := ps.EnvoyFilters(proxy)
	got := sets.New(slices.Map(ps.GatewayServices(proxy, patches), func(e *Service) string {
		return e.Hostname.String()
	})...)
	// Should match 2 of the 3 providers; one has a mismatched namespace though
	assert.Equal(t, got, sets.New("otel.foo.svc.cluster.local", "otel.example.com", "envoyfilter.example.com", "grls.ratelimiting.svc.cluster.local"))
}

func TestWellKnownProvidersCount(t *testing.T) {
	msg := &meshconfig.MeshConfig_ExtensionProvider{}
	pb := msg.ProtoReflect()
	md := pb.Descriptor()

	found := sets.New[string]()
	for i := 0; i < md.Oneofs().Get(0).Fields().Len(); i++ {
		found.Insert(string(md.Oneofs().Get(0).Fields().Get(i).Name()))
	}
	// If this fails, there is a provider added that we have not handled.
	// DO NOT JUST
	assert.Equal(t, found, wellknownProviders)
}

// TestGetHostsFromMeshConfigExhaustiveness exhaustiveness check of `getHostsFromMeshConfig`
// Once some one add a new `Provider` in api, we should update `wellknownProviders` and
// implements of `getHostsFromMeshConfig`
func TestGetHostsFromMeshConfigExhaustiveness(t *testing.T) {
	AssertProvidersHandled(addHostsFromMeshConfigProvidersHandled)
	unexpectedProviders := make([]string, 0)
	msg := &meshconfig.MeshConfig_ExtensionProvider{}
	pb := msg.ProtoReflect()
	md := pb.Descriptor()

	// We only consider ones with `service` field
	wellknownProviders := wellknownProviders.Copy().DeleteAll("prometheus", "stackdriver", "envoy_file_access_log")
	of := md.Oneofs().Get(0)
	for i := 0; i < of.Fields().Len(); i++ {
		o := of.Fields().Get(i)
		if o.Message().Fields().ByName("service") != nil {
			n := string(o.Name())
			if _, ok := wellknownProviders[n]; ok {
				delete(wellknownProviders, n)
			} else {
				unexpectedProviders = append(unexpectedProviders, n)
			}
		}
	}

	if len(wellknownProviders) != 0 || len(unexpectedProviders) != 0 {
		t.Errorf("unexpected provider not implemented in getHostsFromMeshConfig: %v, %v", wellknownProviders, unexpectedProviders)
		t.Fail()
	}
}

var _ ServiceDiscovery = &localServiceDiscovery{}

// localServiceDiscovery is an in-memory ServiceDiscovery with mock services
type localServiceDiscovery struct {
	services         []*Service
	serviceInstances []*ServiceInstance

	NetworkGatewaysHandler
}

var _ ServiceDiscovery = &localServiceDiscovery{}

func (l *localServiceDiscovery) Services() []*Service {
	return l.services
}

func (l *localServiceDiscovery) GetService(host.Name) *Service {
	panic("implement me")
}

func (l *localServiceDiscovery) GetProxyServiceTargets(*Proxy) []ServiceTarget {
	panic("implement me")
}

func (l *localServiceDiscovery) GetProxyWorkloadLabels(*Proxy) labels.Instance {
	panic("implement me")
}

func (l *localServiceDiscovery) GetIstioServiceAccounts(*Service) []string {
	return nil
}

func (l *localServiceDiscovery) NetworkGateways() []NetworkGateway {
	// TODO implement fromRegistry logic from kube controller if needed
	return nil
}

func (l *localServiceDiscovery) MCSServices() []MCSServiceInfo {
	return nil
}

func TestResolveServiceAliases(t *testing.T) {
	type service struct {
		Name         host.Name
		Aliases      host.Names
		ExternalName string
	}
	tests := []struct {
		name   string
		input  []service
		output []service
	}{
		{
			name:   "no aliases",
			input:  []service{{Name: "test"}},
			output: []service{{Name: "test"}},
		},
		{
			name: "simple alias",
			input: []service{
				{Name: "concrete"},
				{Name: "alias", ExternalName: "concrete"},
			},
			output: []service{
				{Name: "concrete", Aliases: host.Names{"alias"}},
				{Name: "alias", ExternalName: "concrete"},
			},
		},
		{
			name: "multiple alias",
			input: []service{
				{Name: "concrete"},
				{Name: "alias1", ExternalName: "concrete"},
				{Name: "alias2", ExternalName: "concrete"},
			},
			output: []service{
				{Name: "concrete", Aliases: host.Names{"alias1", "alias2"}},
				{Name: "alias1", ExternalName: "concrete"},
				{Name: "alias2", ExternalName: "concrete"},
			},
		},
		{
			name: "chained alias",
			input: []service{
				{Name: "concrete"},
				{Name: "alias1", ExternalName: "alias2"},
				{Name: "alias2", ExternalName: "concrete"},
			},
			output: []service{
				{Name: "concrete", Aliases: host.Names{"alias1", "alias2"}},
				{Name: "alias1", ExternalName: "alias2"},
				{Name: "alias2", ExternalName: "concrete"},
			},
		},
		{
			name: "looping alias",
			input: []service{
				{Name: "alias1", ExternalName: "alias2"},
				{Name: "alias2", ExternalName: "alias1"},
			},
			output: []service{
				{Name: "alias1", ExternalName: "alias2"},
				{Name: "alias2", ExternalName: "alias1"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inps := slices.Map(tt.input, func(e service) *Service {
				resolution := ClientSideLB
				if e.ExternalName != "" {
					resolution = Alias
				}
				return &Service{
					Resolution: resolution,
					Attributes: ServiceAttributes{
						K8sAttributes: K8sAttributes{ExternalName: e.ExternalName},
					},
					Hostname: e.Name,
				}
			})
			resolveServiceAliases(inps, nil)
			out := slices.Map(inps, func(e *Service) service {
				return service{
					Name: e.Hostname,
					Aliases: slices.Map(e.Attributes.Aliases, func(e NamespacedHostname) host.Name {
						return e.Hostname
					}),
					ExternalName: e.Attributes.K8sAttributes.ExternalName,
				}
			})
			assert.Equal(t, tt.output, out)
		})
	}
}

func TestKubernetesGatewayParent(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		want        types.NamespacedName
	}{
		{
			name: "Gateway",
			annotations: map[string]string{
				constants.InternalParentNames: "Gateway/shared/http.gateway-ns",
			},
			want: types.NamespacedName{Namespace: "gateway-ns", Name: "shared"},
		},
		{
			name: "ListenerSet",
			annotations: map[string]string{
				constants.InternalParentNames:   "ListenerSet/shared-listeners/http.listeners-ns",
				constants.InternalGatewayParent: "gateway-ns/shared",
			},
			want: types.NamespacedName{Namespace: "gateway-ns", Name: "shared"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Config{Meta: config.Meta{
				Name:        "shared~istio-autogenerated-k8s-gateway~http",
				Namespace:   "gateway-ns",
				Annotations: tt.annotations,
			}}
			got, found := kubernetesGatewayParent(cfg)
			assert.Equal(t, true, found)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestHasPassthroughDestinationRule(t *testing.T) {
	passthrough := &networking.TrafficPolicy{LoadBalancer: &networking.LoadBalancerSettings{
		LbPolicy: &networking.LoadBalancerSettings_Simple{Simple: networking.LoadBalancerSettings_PASSTHROUGH},
	}}
	roundRobin := &networking.TrafficPolicy{LoadBalancer: &networking.LoadBalancerSettings{
		LbPolicy: &networking.LoadBalancerSettings_Simple{Simple: networking.LoadBalancerSettings_ROUND_ROBIN},
	}}
	ps := NewPushContext()
	ps.SetDestinationRulesForTesting([]config.Config{
		{
			Meta: config.Meta{GroupVersionKind: gvk.DestinationRule, Name: "wildcard", Namespace: "ns1"},
			Spec: &networking.DestinationRule{Host: "*.ns1.svc.cluster.local", TrafficPolicy: passthrough},
		},
		{
			Meta: config.Meta{GroupVersionKind: gvk.DestinationRule, Name: "subset", Namespace: "ns2"},
			Spec: &networking.DestinationRule{
				Host:    "a.ns2.svc.cluster.local",
				Subsets: []*networking.Subset{{Name: "v1", TrafficPolicy: passthrough}},
			},
		},
		{
			Meta: config.Meta{GroupVersionKind: gvk.DestinationRule, Name: "rr", Namespace: "ns2"},
			Spec: &networking.DestinationRule{Host: "b.ns2.svc.cluster.local", TrafficPolicy: roundRobin},
		},
	})
	for h, want := range map[host.Name]bool{
		"a.ns1.svc.cluster.local": true,
		"a.ns2.svc.cluster.local": true,
		"b.ns2.svc.cluster.local": false,
		"c.ns2.svc.cluster.local": false,
	} {
		if got := ps.HasPassthroughDestinationRule(h); got != want {
			t.Errorf("HasPassthroughDestinationRule(%s) = %v, want %v", h, got, want)
		}
	}
}

type waypointServicesIndex struct {
	NoopAmbientIndexes
	byHostname map[string][]*ServiceInfo
}

func (w waypointServicesIndex) ServicesForWaypoint(key WaypointKey) []*ServiceInfo {
	var out []*ServiceInfo
	for _, h := range key.Hostnames {
		out = append(out, w.byHostname[h]...)
	}
	return out
}

func TestWaypointSidecarScopeOnlyHoldsAttachedServices(t *testing.T) {
	ps := NewPushContext()
	ps.Mesh = mesh.DefaultMeshConfig()
	newSvc := func(name, ns string) *Service {
		return &Service{
			Hostname:   host.Name(name + "." + ns + ".svc.cluster.local"),
			Attributes: ServiceAttributes{Name: name, Namespace: ns},
		}
	}
	attached := newSvc("attached", "team-a")
	routedTo := newSvc("routed-to", "team-b")
	unrelated := newSvc("unrelated", "team-c")
	otherWaypointSvc := newSvc("other", "team-b")
	waypointSvc := newSvc("waypoint", "team-a")
	all := []*Service{attached, routedTo, unrelated, otherWaypointSvc, waypointSvc}
	ps.ServiceIndex.public = all
	for _, s := range all {
		ps.ServiceIndex.HostnameAndNamespace[s.Hostname] = map[string]*Service{s.Attributes.Namespace: s}
	}
	ps.virtualServiceIndex.referencedDestinations[attached.Hostname.String()] = sets.New(routedTo.Hostname.String())
	ps.ambientIndex = waypointServicesIndex{byHostname: map[string][]*ServiceInfo{
		waypointSvc.Hostname.String(): {{Service: &workloadapi.Service{Namespace: "team-a", Hostname: attached.Hostname.String()}}},
	}}

	proxy := &Proxy{
		Type:            Waypoint,
		ConfigNamespace: "team-a",
		ServiceTargets:  []ServiceTarget{{Service: waypointSvc}},
		Metadata:        &NodeMetadata{},
	}
	proxy.SetSidecarScope(ps)

	got := sets.New[host.Name]()
	for _, s := range proxy.SidecarScope.Services() {
		got.Insert(s.Hostname)
	}
	assert.Equal(t, got, sets.New(attached.Hostname, routedTo.Hostname, waypointSvc.Hostname))

	// A set of referenced services that differs from the cached scope's must not reuse it.
	ps.Mesh.ExtensionProviders = []*meshconfig.MeshConfig_ExtensionProvider{{
		Name: "authz",
		Provider: &meshconfig.MeshConfig_ExtensionProvider_EnvoyExtAuthzGrpc{
			EnvoyExtAuthzGrpc: &meshconfig.MeshConfig_ExtensionProvider_EnvoyExternalAuthorizationGrpcProvider{
				Service: unrelated.Hostname.String(),
			},
		},
	}}
	proxy2 := &Proxy{
		Type:            Waypoint,
		ConfigNamespace: "team-a",
		ServiceTargets:  []ServiceTarget{{Service: waypointSvc}},
		Metadata:        &NodeMetadata{},
	}
	proxy2.SetSidecarScope(ps)
	got = sets.New[host.Name]()
	for _, s := range proxy2.SidecarScope.Services() {
		got.Insert(s.Hostname)
	}
	assert.Equal(t, got, sets.New(attached.Hostname, routedTo.Hostname, waypointSvc.Hostname, unrelated.Hostname))
	assert.Equal(t, proxy.SidecarScope == proxy2.SidecarScope, false)

	test.SetForTest(t, &features.FilterWaypointConfig, false)
	proxy3 := &Proxy{
		Type:            Waypoint,
		ConfigNamespace: "team-a",
		ServiceTargets:  []ServiceTarget{{Service: waypointSvc}},
		Metadata:        &NodeMetadata{},
	}
	proxy3.SetSidecarScope(ps)
	assert.Equal(t, len(proxy3.SidecarScope.Services()), len(all))
}

func TestReferencedDestinationsMatchesWildcardHosts(t *testing.T) {
	ps := NewPushContext()
	idx := &ps.virtualServiceIndex
	idx.referencedDestinations["a.team-a.svc.cluster.local"] = sets.New("exact")
	idx.referencedDestinations["*.team-a.svc.cluster.local"] = sets.New("wild")
	idx.referencedDestinations["*.team-b.svc.cluster.local"] = sets.New("other")
	idx.referencedWildcards = []string{"*.team-a.svc.cluster.local", "*.team-b.svc.cluster.local"}

	assert.Equal(t, ps.ReferencedDestinations("a.team-a.svc.cluster.local"), sets.New("exact", "wild"))
	assert.Equal(t, ps.ReferencedDestinations("b.team-a.svc.cluster.local"), sets.New("wild"))
	assert.Equal(t, ps.ReferencedDestinations("c.team-c.svc.cluster.local"), sets.String(nil))
	assert.Equal(t, idx.referencedDestinations["a.team-a.svc.cluster.local"], sets.New("exact"))
}

// Unresolved scopes reused by incremental Sidecar updates must not keep the PushContext that created them alive.
func TestIncrementalSidecarScopeUpdateReleasesOldPushContexts(t *testing.T) {
	stop := test.NewStop(t)
	store := NewFakeStore()
	env := NewEnvironment()
	env.ConfigStore = store
	env.ServiceDiscovery = &localServiceDiscovery{}
	env.Watcher = meshwatcher.NewTestWatcher(mesh.DefaultMeshConfig())
	env.Init()
	env.VirtualServiceController = NewVirtualServiceController(store, VSControllerOptions{}, env.Watcher)
	go store.Run(stop)
	go env.VirtualServiceController.Run(stop)
	kube.WaitForCacheSync("test", stop, store.HasSynced, env.VirtualServiceController.HasSynced)
	sc := func(name string, hosts ...string) config.Config {
		return config.Config{
			Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Namespace: "ns-" + name, Name: name},
			Spec: &networking.Sidecar{Egress: []*networking.IstioEgressListener{{Hosts: hosts}}},
		}
	}
	for _, n := range []string{"a", "b"} {
		if _, err := store.Create(sc(n, "./*")); err != nil {
			t.Fatal(err)
		}
	}
	push := NewPushContext()
	push.InitContext(env, nil, nil)
	var refs []weak.Pointer[PushContext]
	for i := range 100 {
		refs = append(refs, weak.Make(push))
		n := []string{"a", "b"}[i%2]
		hosts := []string{"./*", "*/*"}[i%2]
		if _, err := store.Update(sc(n, hosts)); err != nil {
			t.Fatal(err)
		}
		next := NewPushContext()
		next.InitContext(env, push, &PushRequest{ConfigsUpdated: sets.New(ConfigKey{Kind: kind.Sidecar, Namespace: "ns-" + n, Name: n})})
		push = next
	}
	//revive:disable-next-line:call-to-gc Collect unreachable PushContexts so weak pointers to them are cleared
	runtime.GC()
	retained := 0
	for _, r := range refs[1:] {
		if r.Value() != nil {
			retained++
		}
	}
	runtime.KeepAlive(push)
	assert.Equal(t, retained, 0)
}

// A reused scope must not keep a stale spec when the store already has a newer one whose event is pending,
// since ordering uses the stored spec and matching uses the scope's spec.
func TestIncrementalSidecarScopeUpdateStaleUnchangedSidecar(t *testing.T) {
	stop := test.NewStop(t)
	store := NewFakeStore()
	env := NewEnvironment()
	env.ConfigStore = store
	env.ServiceDiscovery = &localServiceDiscovery{}
	env.Watcher = meshwatcher.NewTestWatcher(mesh.DefaultMeshConfig())
	env.Init()
	env.VirtualServiceController = NewVirtualServiceController(store, VSControllerOptions{}, env.Watcher)
	go store.Run(stop)
	go env.VirtualServiceController.Run(stop)
	kube.WaitForCacheSync("test", stop, store.HasSynced, env.VirtualServiceController.HasSynced)

	now := time.Now()
	sc := func(name string, created time.Time, selector map[string]string, hosts ...string) config.Config {
		spec := &networking.Sidecar{Egress: []*networking.IstioEgressListener{{Hosts: hosts}}}
		if selector != nil {
			spec.WorkloadSelector = &networking.WorkloadSelector{Labels: selector}
		}
		return config.Config{
			Meta: config.Meta{GroupVersionKind: gvk.Sidecar, Namespace: "ns", Name: name, CreationTimestamp: created},
			Spec: spec,
		}
	}
	_, err := store.Create(sc("b", now, nil, "./*"))
	assert.NoError(t, err)
	_, err = store.Create(sc("a", now.Add(time.Minute), map[string]string{"app": "foo"}, "./*"))
	assert.NoError(t, err)
	push1 := NewPushContext()
	push1.InitContext(env, nil, nil)
	foo := &Proxy{Type: SidecarProxy, ConfigNamespace: "ns", Labels: map[string]string{"app": "foo"}}
	assert.Equal(t, push1.getSidecarScope(foo, foo.Labels).Name, "a")

	// Both updates are in the store, but only a's event is in this push.
	_, err = store.Update(sc("b", now, map[string]string{"app": "bar"}, "./*"))
	assert.NoError(t, err)
	_, err = store.Update(sc("a", now.Add(time.Minute), map[string]string{"app": "foo"}, "*/*"))
	assert.NoError(t, err)
	push2 := NewPushContext()
	push2.InitContext(env, push1, &PushRequest{
		ConfigsUpdated: sets.New(ConfigKey{Kind: kind.Sidecar, Namespace: "ns", Name: "a"}),
	})
	assert.Equal(t, push2.getSidecarScope(foo, foo.Labels).Name, "a")

	push3 := NewPushContext()
	push3.InitContext(env, push2, &PushRequest{
		ConfigsUpdated: sets.New(ConfigKey{Kind: kind.Sidecar, Namespace: "ns", Name: "b"}),
	})
	assert.Equal(t, push3.getSidecarScope(foo, foo.Labels).Name, "a")
}
