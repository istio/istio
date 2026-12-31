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

package nodeagent

import (
	"context"
	"fmt"
	"net/netip"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v4"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"

	"istio.io/istio/cni/pkg/scopes"
	"istio.io/istio/pkg/kube"
)

const defaultZTunnelKeepAliveCheckInterval = 5 * time.Second

var (
	log              = scopes.CNIAgent
	tokenWaitBackoff = time.Second
)

type MeshDataplane interface {
	// MUST be called first, (even before Start()).
	ConstructInitialSnapshot(existingAmbientPods []*corev1.Pod) error
	Start(ctx context.Context)

	// AddPodToMesh enrolls a pod; an empty sandboxID means the CNI sandbox is unknown.
	AddPodToMesh(ctx context.Context, pod *corev1.Pod, podIPs []netip.Addr, netNs, sandboxID string) error
	RemovePodFromMesh(ctx context.Context, pod *corev1.Pod, isDelete bool) error
	// DrainPodInMesh asks ztunnel to drain a terminating pod's inbound connections.
	DrainPodInMesh(ctx context.Context, pod *corev1.Pod) error

	// ReconcileEnrollment checks that each of the given already-enrolled pods still runs in the
	// network namespace this agent enrolled it in, and re-enrolls the ones that do not. A pod keeps
	// its UID when its sandbox is replaced, so such a pod produces no add or delete event, and its
	// redirection rules and its ztunnel proxy stay behind in the network namespace that is already
	// gone. The informer runs it for a pod whose IPs changed, which is the observable side of a
	// replaced sandbox, and periodically for all enrolled pods as the backstop for the drift no pod
	// update reports: a network namespace replaced without a pod IP change, and an add that never
	// reached this agent.
	//
	// The host probe ipset is left alone. Pod adds and removals keep it, and pruning it against the
	// informer's view of enrolled pods would race adds that view has not caught up with yet.
	ReconcileEnrollment(ctx context.Context, ambientPods []*corev1.Pod) error

	// SyncHostProbeIPSet ensures an already-enrolled pod's probe IPs are present in the
	// host probe ipset. It is an idempotent upsert used by the informer to self-heal
	// entries that may have been pruned by a startup snapshot that ran before the pod's
	// IP was observable (e.g. right after a node/kubelet restart).
	SyncHostProbeIPSet(pod *corev1.Pod, podIPs []netip.Addr) error

	Stop(skipCleanup bool)
}

type Server struct {
	ctx        context.Context
	kubeClient kube.Client

	handlers  K8sHandlers
	dataplane MeshDataplane

	isReady *atomic.Value

	cniServerStopFunc func()

	owner agentOwner
}

func NewServer(ctx context.Context, ready *atomic.Value, pluginSocket string, args AmbientArgs) (*Server, error) {
	client, err := buildKubeClient(args.KubeConfig)
	if err != nil {
		return nil, fmt.Errorf("error initializing kube client: %w", err)
	}

	s := &Server{
		ctx:        ctx,
		kubeClient: client,
		isReady:    ready,
	}

	// Claim the node before creating any node state, so an agent that is still shutting
	// down sees that it has been replaced.
	if pluginSocket != "" {
		s.owner = claimAgentOwner(filepath.Dir(pluginSocket), PodName)
	}

	s.dataplane, err = initMeshDataplane(client, args)
	if err != nil {
		return nil, fmt.Errorf("error initializing mesh dataplane: %w", err)
	}

	s.NotReady()
	s.handlers = setupHandlers(s.ctx, s.kubeClient, s.dataplane, args.SystemNamespace, args.EnablementSelector, args.ExcludeNamespaces)

	cniServer := startCniPluginServer(ctx, pluginSocket, s.handlers, s.dataplane)
	err = cniServer.Start()
	if err != nil {
		return nil, fmt.Errorf("error starting cni server: %w", err)
	}
	s.cniServerStopFunc = cniServer.Stop

	return s, nil
}

func (s *Server) Ready() {
	s.isReady.Store(true)
}

func (s *Server) NotReady() {
	s.isReady.Store(false)
}

func (s *Server) Start() {
	log.Info("CNI ambient server starting")
	s.kubeClient.RunAndWait(s.ctx.Done())
	log.Info("CNI ambient server kubeclient started")
	pods := s.handlers.GetActiveAmbientPodSnapshot()
	err := s.dataplane.ConstructInitialSnapshot(pods)
	// Start the informer handlers FIRST, before we snapshot.
	// They will keep the (mutex'd) snapshot cache synced.
	s.handlers.Start()
	if err != nil {
		log.Warnf("failed to construct initial snapshot: %v", err)
	}
	// Start accepting ztunnel connections
	// (and send current snapshot when we get one)
	s.dataplane.Start(s.ctx)
	// Everything (informer handlers, snapshot, zt server) ready to go
	log.Info("CNI ambient server marking ready")
	s.Ready()
}

func (s *Server) Stop(skipCleanup bool) {
	s.cniServerStopFunc()
	s.dataplane.Stop(skipCleanup)
	if !skipCleanup {
		s.owner.release()
	}
}

// Replaced reports whether a newer node agent has started on this node since this one
// did. That happens when this agent's pod is replaced while it is still shutting down,
// for example after a force delete; the node's CNI config, sockets and host rules then
// belong to the new agent.
func (s *Server) Replaced() bool {
	return s.owner.replaced()
}

// ShouldStopCleanup of istio-cni config and binary when upgrading or on node reboot
func (s *Server) ShouldStopCleanup(selfName, selfNamespace string, istioOwnedCNIConfig bool) bool {
	dsName := fmt.Sprintf("%s-node", selfName)
	shouldStopCleanup := false
	var numRetries uint64
	// use different defaults when using an istio owned CNI config file
	if istioOwnedCNIConfig {
		shouldStopCleanup = true
		numRetries = 2
	}
	err := backoff.Retry(
		func() error {
			cniDS, err := s.kubeClient.Kube().AppsV1().DaemonSets(selfNamespace).Get(context.Background(), dsName, metav1.GetOptions{})

			if err == nil && cniDS != nil && cniDS.DeletionTimestamp == nil {
				cniNode, err := s.kubeClient.Kube().CoreV1().Nodes().Get(context.Background(), NodeName, metav1.GetOptions{})
				if err != nil {
					log.Infof("failed to get CNI node %s, retrying: %v", NodeName, err)
					return err
				}

				if cniDS.Spec.Template.Spec.Affinity != nil &&
					cniDS.Spec.Template.Spec.Affinity.NodeAffinity != nil &&
					cniDS.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
					nodeSelector, err := nodeaffinity.NewNodeSelector(cniDS.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution)
					if err != nil {
						log.Infof("failed to build NodeSelector for DaemonSet %s, retrying: %v", dsName, err)
						return err
					}

					if !nodeSelector.Match(cniNode) {
						// If the NodeAffinity of the DaemonSet no longer matches the current Node, this is not an upgrade.
						// We can safely shut down the plugin.
						log.Infof("terminating, and parent DaemonSet %s will not schedule to Node %s due to NodeAffinity rules, shutting down normally", dsName, NodeName)
						shouldStopCleanup = false
						return nil
					}
				}

				log.Infof("terminating, but parent DaemonSet %s is still present, this is an upgrade or a node reboot, leaving plugin in place", dsName)
				shouldStopCleanup = true
				return nil
			}
			if errors.IsNotFound(err) || (cniDS != nil && cniDS.DeletionTimestamp != nil) {
				// If the DaemonSet is gone, or marked for deletion, this is not an upgrade.
				// We can safely shut down the plugin.
				log.Infof("parent DaemonSet %s is not found or marked for deletion, this is not an upgrade, shutting down normally", dsName)
				shouldStopCleanup = false
				return nil
			}
			// IsForbidden is required because during an uninstall, the ServiceAccount and associated RBAC will be deleted concurrently.
			// The service token will usually outlive the permissions which causes the 403 (Forbidden).
			if errors.IsUnauthorized(err) || errors.IsForbidden(err) {
				log.Infof("permission to get parent DaemonSet %s has been revoked manually or due to uninstall, this is not an upgrade, "+
					"shutting down normally", dsName)
				shouldStopCleanup = false
				return nil
			}
			log.Infof("failed to get parent DaemonSet %s, retrying: %v", dsName, err)
			return err
		},
		// Limiting retries to 3 so other shutdown tasks can complete before the graceful shutdown period ends
		backoff.WithMaxRetries(backoff.NewConstantBackOff(tokenWaitBackoff), numRetries))
	if err != nil {
		log.Infof("failed to get parent DaemonSet %s, returning %t: %v", dsName, shouldStopCleanup, err)
	}
	return shouldStopCleanup
}

// buildKubeClient creates the kube client
func buildKubeClient(kubeConfig string) (kube.Client, error) {
	// Used by validation
	kubeRestConfig, err := kube.DefaultRestConfig(kubeConfig, "", func(config *rest.Config) {
		config.QPS = 80
		config.Burst = 160
	})
	if err != nil {
		return nil, fmt.Errorf("failed creating kube config: %v", err)
	}

	client, err := kube.NewClient(kube.NewClientConfigForRestConfig(kubeRestConfig), "")
	if err != nil {
		return nil, fmt.Errorf("failed creating kube client: %v", err)
	}

	return client, nil
}
