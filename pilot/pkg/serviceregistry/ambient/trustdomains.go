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

package ambient

import (
	"fmt"

	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/mesh/meshwatcher"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/kube/multicluster"
	"istio.io/istio/pkg/log"
	"istio.io/istio/pkg/ptr"
)

// ClusterTrustDomain is the trust domain workloads in a cluster are issued identities in.
type ClusterTrustDomain struct {
	ClusterID   cluster.ID
	TrustDomain string
}

func (c ClusterTrustDomain) ResourceName() string {
	return c.ClusterID.String()
}

type TrustDomainCollections struct {
	ClusterTrustDomains krt.Collection[ClusterTrustDomain]

	localClusterID cluster.ID
}

// FetchTrustDomain returns the trust domain workloads in the given cluster are issued identities in.
// Clusters we cannot read the mesh config from fall back to the local trust domain, which is correct
// for a mesh using a single trust domain throughout.
func (c TrustDomainCollections) FetchTrustDomain(ctx krt.HandlerContext, id cluster.ID) string {
	if cfg := krt.FetchOne(ctx, c.ClusterTrustDomains, krt.FilterKey(id.String())); cfg != nil {
		return cfg.TrustDomain
	}
	if id != c.localClusterID {
		log.Debugf("no mesh config for cluster %s, using the local trust domain", id)
	}
	if local := krt.FetchOne(ctx, c.ClusterTrustDomains, krt.FilterKey(c.localClusterID.String())); local != nil {
		return local.TrustDomain
	}
	return constants.DefaultClusterLocalDomain
}

func buildGlobalTrustDomainCollections(
	ctrl *multicluster.Controller,
	localMeshConfig meshwatcher.WatcherCollection,
	options Options,
	opts krt.OptionsBuilder,
) TrustDomainCollections {
	GlobalClusterTrustDomains := multicluster.NestedCollectionFromLocalAndRemote(
		ctrl,
		localClusterTrustDomain(localMeshConfig, options, opts, ctrl.ConfigCluster().Metadata()).AsCollection(),
		func(ctx krt.HandlerContext, c multicluster.ClusterCollections) *krt.Collection[ClusterTrustDomain] {
			clusterOpts := krt.NewOptionsBuilder(c.GetStop(), fmt.Sprintf("ambient/mesh[%s]/", c.ID()), opts.Debugger())
			return ptr.Of(krt.NewSingleton(func(ctx krt.HandlerContext) *ClusterTrustDomain {
				mesh := krt.FetchOne(ctx, c.MeshConfig().AsCollection())
				if mesh == nil {
					return nil
				}
				return &ClusterTrustDomain{
					ClusterID:   c.ID(),
					TrustDomain: mesh.TrustDomain,
				}
			}, append(clusterOpts.WithName("ClusterTrustDomain"), krt.WithMetadata(c.Metadata()))...).AsCollection())
		},
		"ClusterTrustDomains",
		opts,
	)

	ClusterTrustDomains := krt.NestedJoinWithMergeCollection(
		GlobalClusterTrustDomains,
		func(configs []ClusterTrustDomain) *ClusterTrustDomain {
			if len(configs) == 0 {
				return nil
			}
			// Keys are cluster IDs, so there is never more than one.
			return &configs[0]
		},
		opts.WithName("MergedClusterTrustDomains")...,
	)

	return TrustDomainCollections{
		ClusterTrustDomains: ClusterTrustDomains,
		localClusterID:      options.ClusterID,
	}
}

func localClusterTrustDomain(
	localMeshConfig meshwatcher.WatcherCollection,
	options Options,
	opts krt.OptionsBuilder,
	metadata krt.Metadata,
) krt.Singleton[ClusterTrustDomain] {
	return krt.NewSingleton(func(ctx krt.HandlerContext) *ClusterTrustDomain {
		mesh := krt.FetchOne(ctx, localMeshConfig.AsCollection())
		if mesh == nil {
			return nil
		}
		return &ClusterTrustDomain{
			ClusterID:   options.ClusterID,
			TrustDomain: mesh.GetTrustDomain(),
		}
	}, append(opts.WithName("LocalClusterTrustDomain"), krt.WithMetadata(metadata))...)
}
