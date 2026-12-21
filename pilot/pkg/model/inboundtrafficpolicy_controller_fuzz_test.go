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
	"sort"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	meta "istio.io/api/meta/v1alpha1"
	api "istio.io/api/networking/v1alpha1"
	selectorpb "istio.io/api/type/v1beta1"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
)

func FuzzInboundTrafficPolicyController(f *testing.F) {
	// Each batch starts with an operation count minus one, followed by triples
	// containing operation, policy slot, and value.
	f.Add([]byte{0, 0, 0, 0, 0, 1, 0, 0})             // Delete the last policy.
	f.Add([]byte{1, 0, 1, 0, 0, 0, 0})                // Equal timestamps, reverse name order.
	f.Add([]byte{1, 0, 0, 0, 0, 1, 1, 0, 3, 0, 3})    // Reorder an existing namespace.
	f.Add([]byte{2, 0, 0, 0, 0, 3, 0, 0, 6, 0})       // Same name across namespaces.
	f.Add([]byte{0, 0, 0, 0, 0, 4, 0, 1, 0, 4, 0, 2}) // Status-only updates.
	f.Add([]byte{0, 1, 0, 0})                         // Delete a missing policy.
	f.Fuzz(func(t *testing.T, data []byte) {
		data = data[:min(len(data), 16*13)]
		controller, store := setupInboundTrafficPolicyController(t)
		processed := make(chan struct{}, 1)
		// Reset emits one input batch. The namespace transform publishes all of that
		// batch's outputs before notifying handlers. A marker in a separate namespace
		// therefore also acknowledges batches whose other outputs were suppressed.
		registration := controller.namespaces.RegisterBatch(func(events []krt.Event[*inboundTrafficPolicyNamespace]) {
			for _, event := range events {
				if event.New != nil && (*event.New).Namespace == "fuzz-barrier" {
					processed <- struct{}{}
				}
			}
		}, false)
		t.Cleanup(registration.UnregisterHandler)
		if !registration.WaitUntilSynced(test.NewStop(t)) {
			t.Fatal("batch observer did not sync")
		}

		state := map[string]config.Config{}
		previous := map[string][]config.Config{}
		var history []struct {
			snapshot *InboundTrafficPolicies
			contents map[string][]config.Config
		}
		for cursor, batch := 0, 0; cursor < len(data) && batch < 16; batch++ {
			count := int(data[cursor]%4) + 1
			cursor++
			for operation := 0; operation < count && cursor+3 <= len(data); operation++ {
				op, slot, value := data[cursor]%5, data[cursor+1]%9, data[cursor+2]
				cursor += 3
				namespace := []string{"root", "apps", "other"}[slot/3]
				name := []string{"a", "b", "c"}[slot%3]
				key := namespace + "/" + name
				cfg, exists := state[key]
				// Never mutate an object already handed to the store or an older snapshot.
				cfg = cfg.DeepCopy()
				switch op {
				case 0:
					cfg = inboundPolicy(namespace, name, &api.InboundTrafficPolicy{})
					cfg.CreationTimestamp = time.Unix(int64(value%4), 0)
					cfg.Status = &meta.IstioStatus{}
					if value%2 != 0 {
						cfg.Spec = &api.InboundTrafficPolicy{Http: &api.HTTPSettings{}}
					}
				case 1:
					delete(state, key)
					continue
				case 2:
					if !exists {
						continue
					}
					cfg.Spec.(*api.InboundTrafficPolicy).Selector = nil
					if value%3 != 0 {
						cfg.Spec.(*api.InboundTrafficPolicy).Selector = &selectorpb.WorkloadSelector{
							MatchLabels: map[string]string{"app": []string{"a", "b"}[value%2]},
						}
					}
				case 3:
					if !exists {
						continue
					}
					cfg.CreationTimestamp = time.Unix(int64(value%4), 0)
				case 4:
					if !exists {
						continue
					}
					cfg.Status = &meta.IstioStatus{ObservedGeneration: int64(value)}
				}
				state[key] = cfg
			}
			marker := inboundPolicy("fuzz-barrier", "marker", &api.InboundTrafficPolicy{})
			marker.CreationTimestamp = time.Unix(int64(batch+1), 0)
			marker.Status = &meta.IstioStatus{}
			state["fuzz-barrier/marker"] = marker
			var inputs []config.Config
			expected := map[string][]config.Config{}
			for _, cfg := range state {
				inputs = append(inputs, cfg)
				expected[cfg.Namespace] = append(expected[cfg.Namespace], cfg)
			}
			// This reference ordering does not call the controller's sorting helper.
			for _, policies := range expected {
				sort.Slice(policies, func(i, j int) bool {
					if !policies[i].CreationTimestamp.Equal(policies[j].CreationTimestamp) {
						return policies[i].CreationTimestamp.Before(policies[j].CreationTimestamp)
					}
					return policies[i].Name < policies[j].Name
				})
			}
			oldGroups := map[string]*inboundTrafficPolicyNamespace{}
			for _, group := range controller.namespaces.List() {
				oldGroups[group.Namespace] = group
			}
			store.store[gvk.InboundTrafficPolicy].collection.Reset(inputs)
			select {
			case <-processed:
			case <-time.After(5 * time.Second):
				t.Fatalf("batch %d did not finish; input %x", batch, data)
			}
			t.Logf("batch %d, input %x", batch, data)
			snapshot := controller.Snapshot("root")
			// Suppressed status writes need not be reflected in a generation snapshot.
			semanticContents := func(groups map[string][]config.Config) map[string][]config.Config {
				result := copyInboundPolicyFuzzSnapshot(groups)
				for _, policies := range result {
					for i := range policies {
						policies[i].Status = nil
					}
				}
				return result
			}
			assert.Equal(t, semanticContents(snapshot.byNamespace), semanticContents(expected))
			for namespace, group := range oldGroups {
				unchanged := slices.EqualFunc(previous[namespace], expected[namespace], func(a, b config.Config) bool {
					return a.Name == b.Name && a.Namespace == b.Namespace &&
						a.CreationTimestamp.Equal(b.CreationTimestamp) && proto.Equal(a.Spec.(*api.InboundTrafficPolicy), b.Spec.(*api.InboundTrafficPolicy))
				})
				if unchanged {
					current := controller.namespaces.GetKey(namespace)
					if current == nil || *current != group {
						t.Fatalf("unchanged namespace %s was republished", namespace)
					}
				}
			}
			for _, old := range history {
				assert.Equal(t, old.snapshot.byNamespace, old.contents)
			}
			history = append(history, struct {
				snapshot *InboundTrafficPolicies
				contents map[string][]config.Config
			}{snapshot, copyInboundPolicyFuzzSnapshot(snapshot.byNamespace)})
			previous = expected
		}
	})
}

func copyInboundPolicyFuzzSnapshot(groups map[string][]config.Config) map[string][]config.Config {
	result := make(map[string][]config.Config, len(groups))
	for namespace, policies := range groups {
		result[namespace] = make([]config.Config, len(policies))
		for i, cfg := range policies {
			result[namespace][i] = cfg.DeepCopy()
		}
	}
	return result
}
