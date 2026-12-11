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

package multicluster

import (
	"crypto/sha256"
	"fmt"
	"sync"

	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/log"
	"istio.io/istio/pkg/ptr"
)

// NestedCollectionIndexByCluster indexes a collection built by NestedCollectionFromLocalAndRemote or
// NestedManyCollectionsFromLocalAndRemote by the cluster generation each inner collection was built for.
//
// The key is the cluster generation and not just the cluster ID. A per-cluster transformation that
// depends on another per-cluster collection looks it up with the generation of the view it was handed:
//
//	waypointsByCluster.FetchOne(ctx, c.Key())
//
// and so only gets the collection built for the same generation of the cluster. After a credential
// rotation the nested collection may briefly still hold the previous generation's collection, which
// is fed by informers that are about to be stopped; that one is filed under the previous generation's
// key and is not returned. The lookup then reports nothing, and the transformation is recomputed once
// the collection for its own generation shows up.
//
// Use FetchOne only when each generation has at most one collection, as with
// NestedCollectionFromLocalAndRemote. With NestedManyCollectionsFromLocalAndRemote, use Fetch to
// track dependencies or Lookup for a direct read, since multiple collections can share a key.
//
// The index reads the generation from each collection's metadata (see ClusterCollections.Metadata)
// and panics if the metadata is missing or invalid. Local collections are indexed under
// Controller.ConfigCluster().Key().
func NestedCollectionIndexByCluster[T any](
	collection krt.Collection[krt.Collection[T]],
) krt.Index[ClusterGeneration, krt.Collection[T]] {
	return krt.NewIndex(collection, "cluster", func(col krt.Collection[T]) []ClusterGeneration {
		generation, ok := clusterGenerationFromMetadata(col.Metadata())
		if !ok {
			panic(fmt.Sprintf("NestedCollectionIndexByCluster: collection %q has missing or invalid cluster generation metadata. "+
				"Build it with krt.WithMetadata(c.Metadata()).", krt.GetKey(col)))
		}
		return []ClusterGeneration{generation}
	})
}

// assertClusterMetadata panics unless every collection carries the metadata of the cluster generation it was
// returned for. Without it the collection could not be told apart from the one built for another
// generation of the same cluster; see NestedCollectionIndexByCluster.
func assertClusterMetadata[T any](c *Cluster, name string, cols []krt.Collection[T]) {
	for _, col := range cols {
		generation, ok := clusterGenerationFromMetadata(col.Metadata())
		if !ok {
			panic(fmt.Sprintf("%s: collection %q returned for cluster %s has no cluster generation metadata; "+
				"build it with krt.WithMetadata(c.Metadata())", name, krt.GetKey(col), c.ID))
		}
		if generation != c.generation() {
			panic(fmt.Sprintf("%s: collection %q returned for cluster %s was built for another generation (%v)",
				name, krt.GetKey(col), c.ID, generation))
		}
	}
}

// NestedCollectionFromLocalAndRemote builds a collection of collections that merges
// a local collection with per-cluster remote collections derived from the Controller's clusters
// collection.
//
// See NestedManyCollectionsFromLocalAndRemote for the contract clusterToCollection must honor.
func NestedCollectionFromLocalAndRemote[T any](
	ctrl *Controller,
	localCollection krt.Collection[T],
	clusterToCollection krt.TransformationSingle[ClusterCollections, krt.Collection[T]],
	name string,
	opts krt.OptionsBuilder,
) krt.Collection[krt.Collection[T]] {
	return NestedManyCollectionsFromLocalAndRemote(
		ctrl,
		[]krt.Collection[T]{localCollection},
		func(ctx krt.HandlerContext, c ClusterCollections) []krt.Collection[T] {
			col := clusterToCollection(ctx, c)
			if col == nil {
				return nil
			}
			return []krt.Collection[T]{*col}
		},
		name,
		opts,
	)
}

// NestedManyCollectionsFromLocalAndRemote builds a collection of collections that merges
// multiple local collections with per-cluster remote collections derived from the Controller's
// clusters collection. This is a generalization of NestedCollectionFromLocalAndRemote for
// cases where each cluster produces multiple collections instead of one.
//
// clusterToCollections is called once per cluster generation — a cluster whose credentials rotate is
// a new generation and is rebuilt from scratch. It receives a ClusterCollections view rather than the
// *Cluster, and it must:
//   - build every collection it returns with krt.WithMetadata(c.Metadata()), which records the cluster
//     generation the collection belongs to. Returning a collection without it panics;
//   - build every collection it returns with krt.WithStop(c.GetStop()), so the handler registrations
//     it makes on the cluster's informer-backed collections are released when the cluster goes away.
//     Using a process-wide stop channel instead leaks the registration, the informers and the cluster
//     itself;
//   - return nil if it cannot build the collections yet (for example a krt.Fetch, through
//     NestedCollectionIndexByCluster, on another per-cluster collection that has not been computed yet).
//     Until the transformation is recomputed, a new cluster is omitted and an updated one keeps its
//     previous generation's collections;
//   - not retain the ClusterCollections, or the collections it returns, past the call.
//
// The returned collections are cached per (cluster ID, kubeconfig SHA) so that unrelated recomputes
// of the clusters collection do not rebuild them, and they are dropped from the cache when the
// cluster is deleted.
func NestedManyCollectionsFromLocalAndRemote[T any](
	ctrl *Controller,
	localCollections []krt.Collection[T],
	clusterToCollections func(krt.HandlerContext, ClusterCollections) []krt.Collection[T],
	name string,
	opts krt.OptionsBuilder,
) krt.Collection[krt.Collection[T]] {
	clustersCollection := ctrl.clusters
	assertClusterMetadata(ctrl.configCluster, "Local"+name, localCollections)
	// The local collections are fixed for the lifetime of the process, so a static container is enough.
	localContainer := krt.NewStaticCollection(
		nil,
		localCollections,
		opts.WithName("Local"+name)...,
	)
	cache := &collectionCacheByClusterMany[T]{
		collections: make(map[cluster.ID]clusterCollections[T]),
	}
	clustersCollection.Register(func(e krt.Event[*Cluster]) {
		if e.Event != controllers.EventDelete {
			return
		}
		old := ptr.Flatten(e.Old)
		if !cache.Remove(old.ID) {
			log.Debugf("clusterID %s doesn't exist in cache %v. Removal is a no-op", old.ID, cache)
		}
	})
	// TODO: the transformation function here could actually race with the cluster deletion above.
	remoteCollections := krt.NewManyCollection(clustersCollection, func(ctx krt.HandlerContext, c *Cluster) []krt.Collection[T] {
		// Cache is keyed on the kubeconfig SHA and not just the cluster ID because a credential rotation
		// replaces the *Cluster with a new client, new informers and a new stop channel.
		// The previous generation is stopped once the new one syncs. Reusing
		// its collections would leave us serving a snapshot frozen at rotation time, from informers that
		// are no longer running.
		if existing := cache.Get(c.ID, c.kubeConfigSha); existing != nil {
			return existing
		}
		cols := clusterToCollections(ctx, ClusterCollections{cluster: c})
		if cols == nil {
			log.Warnf("no collections for %s returned for cluster %v", name, c.ID)
			// Keep serving the previous generation, if any, rather than dropping the cluster's contents.
			return cache.Latest(c.ID)
		}
		assertClusterMetadata(c, name, cols)
		cache.Insert(c.ID, c.kubeConfigSha, cols)
		return cols
	}, opts.WithName("Remote"+name)...)

	// Return a joined collection for local and remote collections, this ensures that cluster updates swap collections atomically.
	// We don't need to check if the inner collections are syncced, downstream consumers (like NestedJoin collections) will do this.
	return krt.JoinCollection(
		[]krt.Collection[krt.Collection[T]]{localContainer, remoteCollections},
		opts.With(krt.WithName("Global"+name), krt.WithJoinUnchecked())...,
	)
}

// clusterCollections holds the krt collections built for one generation of a cluster. The kubeconfig
// SHA identifies the generation: it is what changes when a cluster's credentials are rotated, and it is
// what Cluster.Equals compares.
type clusterCollections[T any] struct {
	kubeConfigSha [sha256.Size]byte
	collections   []krt.Collection[T]
}

// collectionCacheByClusterMany is a thread-safe cache of slices of krt collections keyed by cluster ID
// and generation.
type collectionCacheByClusterMany[T any] struct {
	collections map[cluster.ID]clusterCollections[T]
	sync.RWMutex
}

// Get returns the cached collections for the cluster, but only if they were built for the requested
// generation. A generation mismatch reports a miss so the caller rebuilds.
func (c *collectionCacheByClusterMany[T]) Get(clusterID cluster.ID, kubeConfigSha [sha256.Size]byte) []krt.Collection[T] {
	c.RLock()
	defer c.RUnlock()
	existing, ok := c.collections[clusterID]
	if !ok || existing.kubeConfigSha != kubeConfigSha {
		return nil
	}
	return existing.collections
}

// Latest returns the most recently cached collections for the cluster, regardless of generation.
func (c *collectionCacheByClusterMany[T]) Latest(clusterID cluster.ID) []krt.Collection[T] {
	c.RLock()
	defer c.RUnlock()
	return c.collections[clusterID].collections
}

func (c *collectionCacheByClusterMany[T]) Insert(clusterID cluster.ID, kubeConfigSha [sha256.Size]byte, cols []krt.Collection[T]) {
	c.Lock()
	defer c.Unlock()
	c.collections[clusterID] = clusterCollections[T]{
		kubeConfigSha: kubeConfigSha,
		collections:   cols,
	}
}

func (c *collectionCacheByClusterMany[T]) Remove(clusterID cluster.ID) bool {
	c.Lock()
	defer c.Unlock()
	if _, exists := c.collections[clusterID]; !exists {
		return false
	}
	delete(c.collections, clusterID)
	return true
}
