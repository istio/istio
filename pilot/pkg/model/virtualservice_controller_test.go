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
	"sync/atomic"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	meshconfig "istio.io/api/mesh/v1alpha1"
	"istio.io/api/networking/v1alpha3"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/constants"
	gatewaykube "istio.io/istio/pkg/config/gateway/kube"
	"istio.io/istio/pkg/config/mesh/meshwatcher"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/visibility"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/sets"
)

func setupControllerWithWatcher(
	t *testing.T,
	defaultExportTo sets.Set[visibility.Instance],
	objs ...config.Config,
) (*VirtualServiceController, meshwatcher.TestWatcher) {
	stop := test.NewStop(t)
	meshHolder := meshwatcher.NewTestWatcher(&meshconfig.MeshConfig{
		DefaultVirtualServiceExportTo: slices.Map(defaultExportTo.UnsortedList(), func(i visibility.Instance) string {
			return string(i)
		}),
	})
	store := NewFakeStore()
	for _, o := range objs {
		store.Create(o)
	}
	controller := NewVirtualServiceController(
		store,
		VSControllerOptions{KrtDebugger: krt.GlobalDebugHandler},
		meshHolder,
	)
	go store.Run(stop)
	go controller.Run(stop)
	kube.WaitForCacheSync("test", stop, store.HasSynced)
	kube.WaitForCacheSync("test", stop, controller.HasSynced)

	return controller, meshHolder
}

func setupController(t *testing.T, defaultExportTo sets.Set[visibility.Instance], objs ...config.Config) *VirtualServiceController {
	c, _ := setupControllerWithWatcher(t, defaultExportTo, objs...)
	return c
}

func dumpOnFailure(t *testing.T, debugger *krt.DebugHandler) {
	t.Cleanup(func() {
		if t.Failed() {
			b, _ := yaml.Marshal(debugger)
			t.Log(string(b))
		}
	})
}

func TestControllerMergeVirtualServices(t *testing.T) {
	independentVs := config.Config{
		Meta: config.Meta{
			Name:             "virtual-service",
			Namespace:        "default",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &v1alpha3.VirtualService{
			Hosts:    []string{"example.org"},
			Gateways: []string{"default/gateway"},
			Http: []*v1alpha3.HTTPRoute{
				{
					Route: []*v1alpha3.HTTPRouteDestination{
						{
							Destination: &v1alpha3.Destination{
								Host: "example.org",
								Port: &v1alpha3.PortSelector{
									Number: 80,
								},
							},
						},
					},
				},
			},
		},
	}

	rootVs := config.Config{
		Meta: config.Meta{
			Name:             "root-vs",
			Namespace:        "istio-system",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &v1alpha3.VirtualService{
			Hosts:    []string{"*.org"},
			Gateways: []string{"istio-system/gateway"},
			Http: []*v1alpha3.HTTPRoute{
				{
					Match: []*v1alpha3.HTTPMatchRequest{
						{
							Uri: &v1alpha3.StringMatch{
								MatchType: &v1alpha3.StringMatch_Prefix{Prefix: "/productpage"},
							},
						},
						{
							Uri: &v1alpha3.StringMatch{
								MatchType: &v1alpha3.StringMatch_Exact{Exact: "/login"},
							},
						},
					},
					Delegate: &v1alpha3.Delegate{
						Name:      "productpage-vs",
						Namespace: "default",
					},
				},
				{
					Route: []*v1alpha3.HTTPRouteDestination{
						{
							Destination: &v1alpha3.Destination{
								Host: "example.org",
								Port: &v1alpha3.PortSelector{
									Number: 80,
								},
							},
						},
					},
				},
			},
		},
	}

	defaultVs := config.Config{
		Meta: config.Meta{
			Name:             "default-vs",
			Namespace:        "default",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &v1alpha3.VirtualService{
			Hosts:    []string{"*.org"},
			Gateways: []string{"default/gateway"},
			Http: []*v1alpha3.HTTPRoute{
				{
					Match: []*v1alpha3.HTTPMatchRequest{
						{
							Uri: &v1alpha3.StringMatch{
								MatchType: &v1alpha3.StringMatch_Prefix{Prefix: "/productpage"},
							},
						},
						{
							Uri: &v1alpha3.StringMatch{
								MatchType: &v1alpha3.StringMatch_Exact{Exact: "/login"},
							},
						},
					},
					Delegate: &v1alpha3.Delegate{
						Name: "productpage-vs",
					},
				},
				{
					Route: []*v1alpha3.HTTPRouteDestination{
						{
							Destination: &v1alpha3.Destination{
								Host: "example.org",
								Port: &v1alpha3.PortSelector{
									Number: 80,
								},
							},
						},
					},
				},
			},
		},
	}

	oneRoot := config.Config{
		Meta: config.Meta{
			Name:             "root-vs",
			Namespace:        "istio-system",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &v1alpha3.VirtualService{
			Hosts:    []string{"*.org"},
			Gateways: []string{"istio-system/gateway"},
			Http: []*v1alpha3.HTTPRoute{
				{
					Route: []*v1alpha3.HTTPRouteDestination{
						{
							Destination: &v1alpha3.Destination{
								Host: "example.org",
								Port: &v1alpha3.PortSelector{
									Number: 80,
								},
							},
						},
					},
				},
			},
		},
	}

	createDelegateVs := func(name, namespace string, exportTo []string) config.Config {
		return config.Config{
			Meta: config.Meta{
				Name:             name,
				Namespace:        namespace,
				GroupVersionKind: gvk.VirtualService,
			},
			Spec: &v1alpha3.VirtualService{
				Hosts:    []string{},
				Gateways: []string{namespace + "/gateway"},
				ExportTo: exportTo,
				Http: []*v1alpha3.HTTPRoute{
					{
						Match: []*v1alpha3.HTTPMatchRequest{
							{
								Uri: &v1alpha3.StringMatch{
									MatchType: &v1alpha3.StringMatch_Prefix{Prefix: "/productpage/v1"},
								},
							},
						},
						Route: []*v1alpha3.HTTPRouteDestination{
							{
								Destination: &v1alpha3.Destination{
									Host: "productpage.org",
									Port: &v1alpha3.PortSelector{
										Number: 80,
									},
									Subset: "v1",
								},
							},
						},
					},
					{
						Match: []*v1alpha3.HTTPMatchRequest{
							{
								Uri: &v1alpha3.StringMatch{
									MatchType: &v1alpha3.StringMatch_Prefix{Prefix: "/productpage/v2"},
								},
							},
						},
						Route: []*v1alpha3.HTTPRouteDestination{
							{
								Destination: &v1alpha3.Destination{
									Host: "productpage.org",
									Port: &v1alpha3.PortSelector{
										Number: 80,
									},
									Subset: "v2",
								},
							},
						},
					},
					{
						Route: []*v1alpha3.HTTPRouteDestination{
							{
								Destination: &v1alpha3.Destination{
									Host: "productpage.org",
									Port: &v1alpha3.PortSelector{
										Number: 80,
									},
									Subset: "v3",
								},
							},
						},
					},
				},
			},
		}
	}

	delegateVs := createDelegateVs("productpage-vs", "default", []string{"istio-system"})
	delegateVsExportedToAll := createDelegateVs("productpage-vs", "default", []string{})

	delegateVsNotExported := config.Config{
		Meta: config.Meta{
			Name:             "productpage-vs",
			Namespace:        "default2",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &v1alpha3.VirtualService{
			Hosts:    []string{},
			Gateways: []string{"default2/gateway"},
			ExportTo: []string{"."},
		},
	}

	mergedVs := config.Config{
		Meta: config.Meta{
			Name:             "root-vs",
			Namespace:        "istio-system",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &v1alpha3.VirtualService{
			Hosts:    []string{"*.org"},
			Gateways: []string{"istio-system/gateway"},
			Http: []*v1alpha3.HTTPRoute{
				{
					Match: []*v1alpha3.HTTPMatchRequest{
						{
							Uri: &v1alpha3.StringMatch{
								MatchType: &v1alpha3.StringMatch_Prefix{Prefix: "/productpage/v1"},
							},
						},
					},
					Route: []*v1alpha3.HTTPRouteDestination{
						{
							Destination: &v1alpha3.Destination{
								Host: "productpage.org",
								Port: &v1alpha3.PortSelector{
									Number: 80,
								},
								Subset: "v1",
							},
						},
					},
				},
				{
					Match: []*v1alpha3.HTTPMatchRequest{
						{
							Uri: &v1alpha3.StringMatch{
								MatchType: &v1alpha3.StringMatch_Prefix{Prefix: "/productpage/v2"},
							},
						},
					},
					Route: []*v1alpha3.HTTPRouteDestination{
						{
							Destination: &v1alpha3.Destination{
								Host: "productpage.org",
								Port: &v1alpha3.PortSelector{
									Number: 80,
								},
								Subset: "v2",
							},
						},
					},
				},
				{
					Match: []*v1alpha3.HTTPMatchRequest{
						{
							Uri: &v1alpha3.StringMatch{
								MatchType: &v1alpha3.StringMatch_Prefix{Prefix: "/productpage"},
							},
						},
						{
							Uri: &v1alpha3.StringMatch{
								MatchType: &v1alpha3.StringMatch_Exact{Exact: "/login"},
							},
						},
					},
					Route: []*v1alpha3.HTTPRouteDestination{
						{
							Destination: &v1alpha3.Destination{
								Host: "productpage.org",
								Port: &v1alpha3.PortSelector{
									Number: 80,
								},
								Subset: "v3",
							},
						},
					},
				},
				{
					Route: []*v1alpha3.HTTPRouteDestination{
						{
							Destination: &v1alpha3.Destination{
								Host: "example.org",
								Port: &v1alpha3.PortSelector{
									Number: 80,
								},
							},
						},
					},
				},
			},
		},
	}

	mergedVsInDefault := mergedVs.DeepCopy()
	mergedVsInDefault.Name = "default-vs"
	mergedVsInDefault.Namespace = "default"
	spec := mergedVsInDefault.Spec.(*v1alpha3.VirtualService)
	spec.Gateways = []string{"default/gateway"}

	// invalid delegate, match condition conflicts with root
	delegateVs2 := config.Config{
		Meta: config.Meta{
			Name:             "productpage-vs",
			Namespace:        "default",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &v1alpha3.VirtualService{
			Hosts:    []string{},
			Gateways: []string{"default/gateway"},
			Http: []*v1alpha3.HTTPRoute{
				{
					Match: []*v1alpha3.HTTPMatchRequest{
						{
							Uri: &v1alpha3.StringMatch{
								MatchType: &v1alpha3.StringMatch_Prefix{Prefix: "/productpage/v1"},
							},
						},
					},
					Route: []*v1alpha3.HTTPRouteDestination{
						{
							Destination: &v1alpha3.Destination{
								Host: "productpage.org",
								Port: &v1alpha3.PortSelector{
									Number: 80,
								},
								Subset: "v1",
							},
						},
					},
				},
				{
					Match: []*v1alpha3.HTTPMatchRequest{
						{
							Uri: &v1alpha3.StringMatch{
								MatchType: &v1alpha3.StringMatch_Prefix{Prefix: "/productpage/v2"},
							},
						},
					},
					Route: []*v1alpha3.HTTPRouteDestination{
						{
							Destination: &v1alpha3.Destination{
								Host: "productpage.org",
								Port: &v1alpha3.PortSelector{
									Number: 80,
								},
								Subset: "v2",
							},
						},
					},
				},
				{
					// mismatch, this route will be ignored
					Match: []*v1alpha3.HTTPMatchRequest{
						{
							Name: "mismatch",
							Uri: &v1alpha3.StringMatch{
								// conflicts with root's HTTPMatchRequest
								MatchType: &v1alpha3.StringMatch_Prefix{Prefix: "/mis-match/path"},
							},
						},
					},
					Route: []*v1alpha3.HTTPRouteDestination{
						{
							Destination: &v1alpha3.Destination{
								Host: "productpage.org",
								Port: &v1alpha3.PortSelector{
									Number: 80,
								},
								Subset: "v3",
							},
						},
					},
				},
			},
		},
	}

	mergedVs2 := config.Config{
		Meta: config.Meta{
			Name:             "root-vs",
			Namespace:        "istio-system",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &v1alpha3.VirtualService{
			Hosts:    []string{"*.org"},
			Gateways: []string{"istio-system/gateway"},
			Http: []*v1alpha3.HTTPRoute{
				{
					Match: []*v1alpha3.HTTPMatchRequest{
						{
							Uri: &v1alpha3.StringMatch{
								MatchType: &v1alpha3.StringMatch_Prefix{Prefix: "/productpage/v1"},
							},
						},
					},
					Route: []*v1alpha3.HTTPRouteDestination{
						{
							Destination: &v1alpha3.Destination{
								Host: "productpage.org",
								Port: &v1alpha3.PortSelector{
									Number: 80,
								},
								Subset: "v1",
							},
						},
					},
				},
				{
					Match: []*v1alpha3.HTTPMatchRequest{
						{
							Uri: &v1alpha3.StringMatch{
								MatchType: &v1alpha3.StringMatch_Prefix{Prefix: "/productpage/v2"},
							},
						},
					},
					Route: []*v1alpha3.HTTPRouteDestination{
						{
							Destination: &v1alpha3.Destination{
								Host: "productpage.org",
								Port: &v1alpha3.PortSelector{
									Number: 80,
								},
								Subset: "v2",
							},
						},
					},
				},
				{
					Route: []*v1alpha3.HTTPRouteDestination{
						{
							Destination: &v1alpha3.Destination{
								Host: "example.org",
								Port: &v1alpha3.PortSelector{
									Number: 80,
								},
							},
						},
					},
				},
			},
		},
	}

	// multiple routes delegate to one single sub VS
	multiRoutes := config.Config{
		Meta: config.Meta{
			Name:             "root-vs",
			Namespace:        "istio-system",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &v1alpha3.VirtualService{
			Hosts:    []string{"*.org"},
			Gateways: []string{"istio-system/gateway"},
			Http: []*v1alpha3.HTTPRoute{
				{
					Match: []*v1alpha3.HTTPMatchRequest{
						{
							Uri: &v1alpha3.StringMatch{
								MatchType: &v1alpha3.StringMatch_Prefix{Prefix: "/productpage"},
							},
						},
					},
					Delegate: &v1alpha3.Delegate{
						Name:      "productpage-vs",
						Namespace: "default",
					},
				},
				{
					Match: []*v1alpha3.HTTPMatchRequest{
						{
							Uri: &v1alpha3.StringMatch{
								MatchType: &v1alpha3.StringMatch_Prefix{Prefix: "/legacy/path"},
							},
						},
					},
					Rewrite: &v1alpha3.HTTPRewrite{
						Uri: "/productpage",
					},
					Delegate: &v1alpha3.Delegate{
						Name:      "productpage-vs",
						Namespace: "default",
					},
				},
			},
		},
	}

	singleDelegate := config.Config{
		Meta: config.Meta{
			Name:             "productpage-vs",
			Namespace:        "default",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &v1alpha3.VirtualService{
			Hosts:    []string{},
			Gateways: []string{"default/gateway"},
			Http: []*v1alpha3.HTTPRoute{
				{
					Route: []*v1alpha3.HTTPRouteDestination{
						{
							Destination: &v1alpha3.Destination{
								Host: "productpage.org",
								Port: &v1alpha3.PortSelector{
									Number: 80,
								},
								Subset: "v1",
							},
						},
					},
				},
			},
		},
	}

	mergedVs3 := config.Config{
		Meta: config.Meta{
			Name:             "root-vs",
			Namespace:        "istio-system",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &v1alpha3.VirtualService{
			Hosts:    []string{"*.org"},
			Gateways: []string{"istio-system/gateway"},
			Http: []*v1alpha3.HTTPRoute{
				{
					Match: []*v1alpha3.HTTPMatchRequest{
						{
							Uri: &v1alpha3.StringMatch{
								MatchType: &v1alpha3.StringMatch_Prefix{Prefix: "/productpage"},
							},
						},
					},
					Route: []*v1alpha3.HTTPRouteDestination{
						{
							Destination: &v1alpha3.Destination{
								Host: "productpage.org",
								Port: &v1alpha3.PortSelector{
									Number: 80,
								},
								Subset: "v1",
							},
						},
					},
				},
				{
					Match: []*v1alpha3.HTTPMatchRequest{
						{
							Uri: &v1alpha3.StringMatch{
								MatchType: &v1alpha3.StringMatch_Prefix{Prefix: "/legacy/path"},
							},
						},
					},
					Rewrite: &v1alpha3.HTTPRewrite{
						Uri: "/productpage",
					},
					Route: []*v1alpha3.HTTPRouteDestination{
						{
							Destination: &v1alpha3.Destination{
								Host: "productpage.org",
								Port: &v1alpha3.PortSelector{
									Number: 80,
								},
								Subset: "v1",
							},
						},
					},
				},
			},
		},
	}

	cases := []struct {
		name                    string
		virtualServices         []config.Config
		expectedVirtualServices []config.Config
		defaultExportTo         sets.Set[visibility.Instance]
	}{
		{
			name:                    "one independent vs",
			virtualServices:         []config.Config{independentVs},
			expectedVirtualServices: []config.Config{independentVs},
			defaultExportTo:         sets.New(visibility.Public),
		},
		{
			name:                    "one root vs",
			virtualServices:         []config.Config{rootVs},
			expectedVirtualServices: []config.Config{oneRoot},
			defaultExportTo:         sets.New(visibility.Public),
		},
		{
			name:                    "one delegate vs",
			virtualServices:         []config.Config{delegateVs},
			expectedVirtualServices: []config.Config{},
			defaultExportTo:         sets.New(visibility.Public),
		},
		{
			name:                    "root and delegate vs",
			virtualServices:         []config.Config{rootVs.DeepCopy(), delegateVs},
			expectedVirtualServices: []config.Config{mergedVs},
			defaultExportTo:         sets.New(visibility.Public),
		},
		{
			name:                    "root and conflicted delegate vs",
			virtualServices:         []config.Config{rootVs.DeepCopy(), delegateVs2},
			expectedVirtualServices: []config.Config{mergedVs2},
			defaultExportTo:         sets.New(visibility.Public),
		},
		{
			name:                    "multiple routes delegate to one",
			virtualServices:         []config.Config{multiRoutes.DeepCopy(), singleDelegate},
			expectedVirtualServices: []config.Config{mergedVs3},
			defaultExportTo:         sets.New(visibility.Public),
		},
		{
			name:                    "root not specify delegate namespace default public",
			virtualServices:         []config.Config{defaultVs.DeepCopy(), delegateVsExportedToAll},
			expectedVirtualServices: []config.Config{mergedVsInDefault},
			defaultExportTo:         sets.New(visibility.Public),
		},
		{
			name:                    "delegate not exported to root vs namespace default public",
			virtualServices:         []config.Config{rootVs, delegateVsNotExported},
			expectedVirtualServices: []config.Config{oneRoot},
			defaultExportTo:         sets.New(visibility.Public),
		},
		{
			name:                    "root not specify delegate namespace default private",
			virtualServices:         []config.Config{defaultVs.DeepCopy(), delegateVsExportedToAll},
			expectedVirtualServices: []config.Config{mergedVsInDefault},
			defaultExportTo:         sets.New(visibility.Private),
		},
		{
			name:                    "delegate not exported to root vs namespace default private",
			virtualServices:         []config.Config{rootVs, delegateVsNotExported},
			expectedVirtualServices: []config.Config{oneRoot},
			defaultExportTo:         sets.New(visibility.Private),
		},
	}

	dumpOnFailure(t, krt.GlobalDebugHandler)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			controller := setupController(t, tc.defaultExportTo, tc.virtualServices...)
			got := slices.Map(controller.MergedVirtualServices(), func(mvs MergedVirtualService) config.Config {
				return *mvs.Config
			})
			assert.Equal(t, got, tc.expectedVirtualServices)
		})
	}

	t.Run("test merge order", func(t *testing.T) {
		root := rootVs.DeepCopy()
		delegate := delegateVs.DeepCopy()
		normal := independentVs.DeepCopy()

		// make sorting results predictable.
		t0 := metav1.Now()
		root.CreationTimestamp = t0.Add(1)
		delegate.CreationTimestamp = t0.Add(2)
		normal.CreationTimestamp = t0.Add(3)

		checkOrder := func(got []config.Config) {
			gotOrder := make([]string, 0, len(got))
			for _, c := range got {
				gotOrder = append(gotOrder, fmt.Sprintf("%s/%s", c.Namespace, c.Name))
			}
			wantOrder := []string{"istio-system/root-vs", "default/virtual-service"}
			assert.Equal(t, gotOrder, wantOrder)
		}

		vses := []config.Config{root, delegate, normal}
		controller1 := setupController(t, sets.New(visibility.Public), vses...)
		got := slices.Map(controller1.MergedVirtualServices(), func(mvs MergedVirtualService) config.Config {
			return *mvs.Config
		})
		checkOrder(got)

		vses = []config.Config{normal, delegate, root}
		controller2 := setupController(t, sets.New(visibility.Public), vses...)
		got = slices.Map(controller2.MergedVirtualServices(), func(mvs MergedVirtualService) config.Config {
			return *mvs.Config
		})
		checkOrder(got)
	})
}

// fakeXDSUpdater counts ConfigUpdate calls for push suppression tests.
type fakeXDSUpdater struct {
	pushCount atomic.Int32
}

func (f *fakeXDSUpdater) ConfigUpdate(*PushRequest)                                 { f.pushCount.Add(1) }
func (f *fakeXDSUpdater) EDSUpdate(ShardKey, string, string, []*IstioEndpoint)      {}
func (f *fakeXDSUpdater) EDSReplace(ShardKey, string, string, []*IstioEndpoint)     {}
func (f *fakeXDSUpdater) EDSCacheUpdate(ShardKey, string, string, []*IstioEndpoint) {}
func (f *fakeXDSUpdater) SvcUpdate(ShardKey, string, string, Event)                 {}
func (f *fakeXDSUpdater) ProxyUpdate(cluster.ID, string)                            {}
func (f *fakeXDSUpdater) RemoveShard(ShardKey)                                      {}
func (f *fakeXDSUpdater) PruneShard(ShardKey, map[string]sets.String)               {}

func setupControllerWithXDS(t *testing.T, xds XDSUpdater, objs ...config.Config) (*VirtualServiceController, *FakeStore) {
	stop := test.NewStop(t)
	meshHolder := meshwatcher.NewTestWatcher(&meshconfig.MeshConfig{})
	store := NewFakeStore()
	for _, o := range objs {
		store.Create(o)
	}
	controller := NewVirtualServiceController(
		store,
		VSControllerOptions{KrtDebugger: krt.GlobalDebugHandler, XDSUpdater: xds},
		meshHolder,
	)
	go store.Run(stop)
	go controller.Run(stop)
	kube.WaitForCacheSync("test", stop, store.HasSynced)
	kube.WaitForCacheSync("test", stop, controller.HasSynced)
	return controller, store
}

func TestMergedVirtualServiceDefaultExportToUpdates(t *testing.T) {
	vs := config.Config{
		Meta: config.Meta{
			Name:             "inherits-default",
			Namespace:        "default",
			GroupVersionKind: gvk.VirtualService,
		},
		Spec: &v1alpha3.VirtualService{
			Hosts: []string{"example.org"},
			Http: []*v1alpha3.HTTPRoute{
				{Route: []*v1alpha3.HTTPRouteDestination{
					{Destination: &v1alpha3.Destination{Host: "example.org"}},
				}},
			},
		},
	}

	controller, meshHolder := setupControllerWithWatcher(t, sets.New(visibility.Public), vs)
	exportTo := func() sets.Set[visibility.Instance] {
		merged := controller.MergedVirtualServices()
		if len(merged) != 1 {
			return nil
		}
		return merged[0].ExportTo
	}
	assert.EventuallyEqual(t, exportTo, sets.New(visibility.Public))

	meshHolder.Set(&meshconfig.MeshConfig{DefaultVirtualServiceExportTo: []string{"."}})
	assert.EventuallyEqual(t, exportTo, sets.New(visibility.Instance("default")))

	meshHolder.Set(&meshconfig.MeshConfig{DefaultVirtualServiceExportTo: []string{"*"}})
	assert.EventuallyEqual(t, exportTo, sets.New(visibility.Public))
}

func TestXDSPushInferencePool(t *testing.T) {
	// The route still points to the same shadow Service when the endpoint picker changes.
	picker := func(host, port string, failOpen bool) map[string]any {
		return map[string]any{
			constants.ConfigExtraPerRouteRuleInferencePoolConfigs: map[string]gatewaykube.InferencePoolRouteRuleConfig{
				"route": {"pool": {FQDN: host, Port: port, FailureModeAllow: failOpen}},
			},
		}
	}
	vs := func(extra map[string]any) *MergedVirtualService {
		return &MergedVirtualService{Config: &config.Config{
			Meta: config.Meta{
				GroupVersionKind: gvk.VirtualService,
				Name:             "test-vs",
				Namespace:        "default",
				Annotations:      map[string]string{constants.InternalRouteSemantics: constants.RouteSemanticsGateway},
			},
			Spec:  &v1alpha3.VirtualService{Hosts: []string{"example.org"}},
			Extra: extra,
		}}
	}
	base := picker("epp", "9002", false)
	for _, tt := range []struct {
		name       string
		prev, curr map[string]any
		wantPushes int32
	}{
		{"port changed", base, picker("epp", "9003", false), 1},
		{"failure mode changed", base, picker("epp", "9002", true), 1},
		{"service changed", base, picker("other", "9002", false), 1},
		{"picker added", nil, base, 1},
		{"picker removed", base, nil, 1},
		{"picker unchanged", base, picker("epp", "9002", false), 0},
		{"no picker", nil, map[string]any{}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			xds := &fakeXDSUpdater{}
			c := &VirtualServiceController{xdsUpdater: xds}
			c.xdsPush([]krt.Event[MergedVirtualService]{
				{Event: controllers.EventUpdate, Old: vs(tt.prev), New: vs(tt.curr)},
			})
			assert.Equal(t, xds.pushCount.Load(), tt.wantPushes)
		})
	}
}

// TestXDSPushSuppression verifies that xdsPush suppresses pushes for metadata-only
// changes (the regression introduced in PR #59435) while still firing for spec changes
// and istio.io label/annotation changes.
func TestXDSPushSuppression(t *testing.T) {
	baseVS := config.Config{
		Meta: config.Meta{
			Name:             "test-vs",
			Namespace:        "default",
			GroupVersionKind: gvk.VirtualService,
			Labels:           map[string]string{"app": "test"},
			Annotations:      map[string]string{"meta.helm.sh/release-name": "my-release"},
		},
		Spec: &v1alpha3.VirtualService{
			Hosts: []string{"example.org"},
			Http: []*v1alpha3.HTTPRoute{
				{Route: []*v1alpha3.HTTPRouteDestination{
					{Destination: &v1alpha3.Destination{Host: "example.org"}},
				}},
			},
		},
	}

	cases := []struct {
		name     string
		update   func(vs config.Config) config.Config
		wantPush bool
	}{
		{
			name: "non-istio annotation change does not push",
			update: func(vs config.Config) config.Config {
				vs.Annotations = map[string]string{
					"meta.helm.sh/release-name":                        "my-release",
					"kubectl.kubernetes.io/last-applied-configuration": `{"new":"value"}`,
				}
				return vs
			},
			wantPush: false,
		},
		{
			name: "non-istio label change does not push",
			update: func(vs config.Config) config.Config {
				vs.Labels = map[string]string{"app": "test", "argocd.argoproj.io/app": "myapp"}
				return vs
			},
			wantPush: false,
		},
		{
			name: "spec change pushes",
			update: func(vs config.Config) config.Config {
				vs.Spec = &v1alpha3.VirtualService{
					Hosts: []string{"example.org", "other.org"},
					Http: []*v1alpha3.HTTPRoute{
						{Route: []*v1alpha3.HTTPRouteDestination{
							{Destination: &v1alpha3.Destination{Host: "example.org"}},
						}},
					},
				}
				return vs
			},
			wantPush: true,
		},
		{
			name: "istio.io annotation change pushes",
			update: func(vs config.Config) config.Config {
				vs.Annotations = map[string]string{
					"meta.helm.sh/release-name":    "my-release",
					"networking.istio.io/exportTo": ".",
				}
				return vs
			},
			wantPush: true,
		},
		{
			name: "istio.io label change pushes",
			update: func(vs config.Config) config.Config {
				vs.Labels = map[string]string{"app": "test", "istio.io/rev": "canary"}
				return vs
			},
			wantPush: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			xds := &fakeXDSUpdater{}
			_, store := setupControllerWithXDS(t, xds, baseVS.DeepCopy())

			// Wait for initial sync pushes to settle, then reset the counter.
			assert.EventuallyEqual(t, xds.pushCount.Load, int32(1))
			xds.pushCount.Store(0)

			updated := tc.update(baseVS.DeepCopy())
			store.Update(updated)

			if tc.wantPush {
				assert.EventuallyEqual(t, xds.pushCount.Load, int32(1))
			} else {
				assert.Consistently(t, xds.pushCount.Load, int32(0))
			}
		})
	}
}

// TestControllerMeshConfigNotReady ensures VirtualServices processed before the mesh config (and the derived
// DefaultExportTo singleton) is available do not crash, and are computed once it becomes available.
func TestControllerMeshConfigNotReady(t *testing.T) {
	stop := test.NewStop(t)
	meshCol := krt.NewStatic[meshwatcher.MeshConfigResource](nil, true)
	store := NewFakeStore()
	for _, vs := range []config.Config{
		{
			Meta: config.Meta{Name: "root", Namespace: "default", GroupVersionKind: gvk.VirtualService},
			Spec: &v1alpha3.VirtualService{
				Hosts: []string{"example.org"},
				Http:  []*v1alpha3.HTTPRoute{{Delegate: &v1alpha3.Delegate{Name: "delegate", Namespace: "default"}}},
			},
		},
		{
			Meta: config.Meta{Name: "delegate", Namespace: "default", GroupVersionKind: gvk.VirtualService},
			Spec: &v1alpha3.VirtualService{
				Http: []*v1alpha3.HTTPRoute{{Route: []*v1alpha3.HTTPRouteDestination{
					{Destination: &v1alpha3.Destination{Host: "example.org"}},
				}}},
			},
		},
	} {
		store.Create(vs)
	}
	controller := NewVirtualServiceController(store, VSControllerOptions{}, meshwatcher.ConfigAdapter(meshCol))
	go store.Run(stop)
	go controller.Run(stop)
	kube.WaitForCacheSync("test", stop, store.HasSynced)
	kube.WaitForCacheSync("test", stop, controller.HasSynced)
	assert.Equal(t, len(controller.MergedVirtualServices()), 0)

	meshCol.Set(&meshwatcher.MeshConfigResource{MeshConfig: &meshconfig.MeshConfig{}})
	assert.EventuallyEqual(t, func() int {
		merged := controller.MergedVirtualServices()
		if len(merged) != 1 {
			return -1
		}
		return len(merged[0].Spec.(*v1alpha3.VirtualService).Http)
	}, 1)
}
