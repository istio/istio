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

package route

import (
	"reflect"
	"testing"
	"time"

	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"

	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/util/sets"
)

func TestClearRDSCacheOnDestinationServiceUpdate(t *testing.T) {
	xdsCache := model.NewXdsCache()
	service := func(namespace string) *model.Service {
		return &model.Service{Hostname: "back.com", Attributes: model.ServiceAttributes{Namespace: namespace}}
	}
	entry := Cache{ListenerPort: 80, DestinationServices: []*model.Service{service("default")}}
	xdsCache.Add(&entry, &model.PushRequest{Start: time.Now()}, &discovery.Resource{Name: "bar"})

	// proxies resolving the destination differently must not share an entry
	for _, other := range []Cache{
		{ListenerPort: 80},
		{ListenerPort: 80, DestinationServices: []*model.Service{service("other")}},
		{ListenerPort: 80, Services: []*model.Service{service("default")}},
	} {
		if xdsCache.Get(&other) != nil {
			t.Fatalf("unexpected cache hit for %+v", other)
		}
	}

	xdsCache.Clear(sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: "back.com", Namespace: "other"}))
	if xdsCache.Get(&entry) == nil {
		t.Fatal("rds cache was cleared by irrelevant service update")
	}
	xdsCache.Clear(sets.New(model.ConfigKey{Kind: kind.ServiceEntry, Name: "back.com", Namespace: "default"}))
	if xdsCache.Get(&entry) != nil {
		t.Fatal("rds cache was not cleared")
	}
}

func TestClearRDSCacheOnVsUpdate(t *testing.T) {
	xdsCache := model.NewXdsCache()
	// root virtual service
	root := config.Config{
		Meta: config.Meta{Name: "root", Namespace: "default"},
		Spec: &networking.VirtualService{
			Http: []*networking.HTTPRoute{
				{
					Name: "route",
					Delegate: &networking.Delegate{
						Namespace: "default",
						Name:      "delegate",
					},
				},
			},
		},
	}
	// rds cache entry
	entry := Cache{
		VirtualServices: []*config.Config{&root},
		ListenerPort:    8080,
	}
	resource := &discovery.Resource{Name: "bar"}

	// add resource to cache
	xdsCache.Add(&entry, &model.PushRequest{Start: time.Now()}, resource)
	if got := xdsCache.Get(&entry); got == nil || !reflect.DeepEqual(got, resource) {
		t.Fatal("rds cache was not updated")
	}

	// clear cache when virtual service is updated
	// this func is called by `dropCacheForRequest` in `initPushContext`
	xdsCache.Clear(sets.New(model.ConfigKey{Kind: kind.VirtualService, Name: "root", Namespace: "default"}))
	if got := xdsCache.Get(&entry); got != nil {
		t.Fatal("rds cache was not cleared")
	}

	// add resource to cache
	xdsCache.Add(&entry, &model.PushRequest{Start: time.Now()}, resource)
	irrelevantVs := model.ConfigKey{Kind: kind.VirtualService, Name: "foo", Namespace: "default"}

	// don't clear cache when irrelevant virtual service is updated
	xdsCache.Clear(sets.New(irrelevantVs))
	if got := xdsCache.Get(&entry); got == nil || !reflect.DeepEqual(got, resource) {
		t.Fatal("rds cache was cleared by irrelevant virtual service update")
	}
}
