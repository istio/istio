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
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/util/sets"
)

// InboundTrafficPolicyController maintains ordered namespace candidates before
// notifying xDS. Selection for a particular proxy or Service happens during generation.
type InboundTrafficPolicyController struct {
	namespaces krt.Collection[*inboundTrafficPolicyNamespace]
	handler    krt.HandlerRegistration
	stop       chan struct{}
}

type InboundTrafficPolicyControllerOptions struct {
	KrtDebugger *krt.DebugHandler
	XDSUpdater  XDSUpdater
}

type inboundTrafficPolicyNamespace struct {
	Namespace string
	Policies  []config.Config
}

func (n *inboundTrafficPolicyNamespace) ResourceName() string {
	return n.Namespace
}

func (n *inboundTrafficPolicyNamespace) Equals(other *inboundTrafficPolicyNamespace) bool {
	if n.Namespace != other.Namespace || len(n.Policies) != len(other.Policies) {
		return false
	}
	for i, policy := range n.Policies {
		previous := other.Policies[i]
		if inboundTrafficPolicyChanged(previous, policy) {
			return false
		}
	}
	return true
}

// Creation time affects tie-breaking. Status and non-Istio metadata do not
// affect policy selection, and must not cause status-write push loops.
func inboundTrafficPolicyChanged(previous, current config.Config) bool {
	if alwaysPush(previous.Meta) || alwaysPush(current.Meta) {
		previous.Status, current.Status = nil, nil
		if previous.Equals(&current) {
			return false
		}
	}
	return previous.Name != current.Name || previous.Namespace != current.Namespace ||
		!previous.CreationTimestamp.Equal(current.CreationTimestamp) || NeedsPush(previous, current)
}

func NewInboundTrafficPolicyController(store ConfigStoreController, options InboundTrafficPolicyControllerOptions) *InboundTrafficPolicyController {
	stop := make(chan struct{})
	opts := krt.NewOptionsBuilder(stop, "inboundtrafficpolicy", options.KrtDebugger)
	policies := store.KrtCollection(gvk.InboundTrafficPolicy)
	if policies == nil {
		panic("InboundTrafficPolicies is nil")
	}
	byNamespace := krt.NewNamespaceIndex(policies).AsCollection(opts.WithName("NamespaceCandidates")...)
	namespaces := krt.NewPointerCollection(byNamespace, func(_ krt.HandlerContext, group krt.IndexObject[string, config.Config]) *inboundTrafficPolicyNamespace {
		// Sorting must not mutate a collection-owned slice or an older snapshot.
		candidates := &inboundTrafficPolicyNamespace{
			Namespace: group.Key,
			Policies:  sortConfigByCreationTime(slices.Clone(group.Objects)),
		}
		return candidates
	}, opts.WithName("OrderedNamespaceCandidates")...)
	c := &InboundTrafficPolicyController{namespaces: namespaces, stop: stop}
	c.handler = namespaces.RegisterBatch(func(events []krt.Event[*inboundTrafficPolicyNamespace]) {
		if options.XDSUpdater == nil {
			return
		}
		changed := sets.New[ConfigKey]()
		for _, event := range events {
			previous := map[string]config.Config{}
			if event.Old != nil {
				for _, policy := range (*event.Old).Policies {
					previous[policy.Name] = policy
				}
			}
			if event.New != nil {
				for _, policy := range (*event.New).Policies {
					old, found := previous[policy.Name]
					if !found || inboundTrafficPolicyChanged(old, policy) {
						changed.Insert(ConfigKey{Kind: kind.InboundTrafficPolicy, Name: policy.Name, Namespace: policy.Namespace})
					}
					delete(previous, policy.Name)
				}
			}
			// Remaining old candidates were deleted; retain their keys to trigger
			// resolution even though they no longer appear in the current collection.
			for _, policy := range previous {
				changed.Insert(ConfigKey{Kind: kind.InboundTrafficPolicy, Name: policy.Name, Namespace: policy.Namespace})
			}
		}
		if len(changed) > 0 {
			options.XDSUpdater.ConfigUpdate(&PushRequest{ConfigsUpdated: changed, Reason: NewReasonStats(ConfigUpdate)})
		}
	}, false)
	return c
}

func (c *InboundTrafficPolicyController) Run(stop <-chan struct{}) {
	<-stop
	close(c.stop)
}

func (c *InboundTrafficPolicyController) HasSynced() bool {
	return c.namespaces.HasSynced() && c.handler.HasSynced()
}

// Snapshot captures a stable view of the derived candidates. Listener generation
// reads these immutable slices, never the live krt collection.
func (c *InboundTrafficPolicyController) Snapshot(rootNamespace string) *InboundTrafficPolicies {
	snapshot := &InboundTrafficPolicies{rootNamespace: rootNamespace, byNamespace: map[string][]config.Config{}}
	for _, namespace := range c.namespaces.List() {
		snapshot.byNamespace[namespace.Namespace] = namespace.Policies
	}
	return snapshot
}
