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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/cenkalti/backoff/v4"

	set "istio.io/istio/cni/pkg/addressset"
	"istio.io/istio/cni/pkg/config"
	pconstants "istio.io/istio/cni/pkg/constants"
	"istio.io/istio/cni/pkg/iptables"
	"istio.io/istio/cni/pkg/routing"
	"istio.io/istio/cni/pkg/trafficmanager"
	"istio.io/istio/cni/pkg/util"
	"istio.io/istio/pkg/kube"
	dep "istio.io/istio/tools/istio-iptables/pkg/dependencies"
)

func initMeshDataplane(client kube.Client, args AmbientArgs) (_ *meshDataplane, retErr error) {
	cgroupPath, err := config.NormalizeKubeletCgroupPath(args.KubeletCgroup)
	if err != nil {
		return nil, err
	}
	// Without the host procfs, cgroup lookups would silently resolve against the
	// agent's private cgroup namespace and never find kubelet.
	if cgroupPath != "" && !util.HostProcfsMounted() {
		return nil, fmt.Errorf("kubelet cgroup matching requires the host procfs mounted at %s",
			filepath.Join(pconstants.HostMountsPath, "proc"))
	}
	var probeRoutes *routing.HostProbeRoutes
	probeRoutesRequired, err := routing.HostProbeRoutesRequired(args.CNIAgentRunDir, EnableHostProbeLocalRoute)
	if err != nil {
		return nil, fmt.Errorf("error initializing host probe local routing: %w", err)
	}
	if probeRoutesRequired {
		if err := util.RunAsHost(func() error {
			var err error
			probeRoutes, err = routing.ConfigureHostProbeRoutes(args.CNIAgentRunDir, HostProbeSNATIP, HostProbeSNATIPV6,
				EnableHostProbeLocalRoute, args.EnableIPv6)
			return err
		}); err != nil {
			return nil, fmt.Errorf("error initializing host probe local routing: %w", err)
		}
	}
	defer func() {
		if retErr != nil && probeRoutes != nil {
			retErr = errors.Join(retErr, util.RunAsHost(func() error {
				return probeRoutes.Rollback()
			}))
		}
	}()

	// Linux specific startup operations
	hostCfg := &config.AmbientConfig{
		RedirectDNS:            args.DNSCapture,
		EnableIPv6:             args.EnableIPv6,
		HostProbeSNATAddress:   HostProbeSNATIP,
		HostProbeV6SNATAddress: HostProbeSNATIPV6,
		KubeletCgroup:          cgroupPath,
	}

	podCfg := &config.AmbientConfig{
		RedirectDNS:            args.DNSCapture,
		EnableIPv6:             args.EnableIPv6,
		HostProbeSNATAddress:   HostProbeSNATIP,
		HostProbeV6SNATAddress: HostProbeSNATIPV6,
		Reconcile:              args.ReconcilePodRulesOnStartup,
	}

	useNftables := args.NativeNftables

	// To support safe migration from iptables to nftables backend, detect if the host already has any iptable artifacts.
	if useNftables {
		log.Info("Native nftables is configured, checking for iptables artifacts...")
		iptablesDetected, err := detectIptablesArtifacts(args.EnableIPv6)

		if iptablesDetected {
			// Override nftables configuration and continue with iptables backend
			log.Warnf("iptables artifacts detected (IPsets exist). " +
				"Overriding nftables configuration and continuing with iptables backend. " +
				"To complete migration to nftables, reboot the node.")
			useNftables = false
		} else {
			if err != nil {
				// Error while detecting the artifacts. Default to nftables (as requested) for a fail-safe behavior.
				log.Warnf("iptables artifacts could not be detected (%v). "+
					"Proceeding with nftables backend as configured.", err)
			} else {
				log.Info("iptables artifacts not found, proceeding with nftables backend")
			}
		}
	}

	// Native nftables uses `nft --json` for set membership; fall back to
	// iptables if the bundled nft was built without libjansson.
	if useNftables {
		jsonOK, err := detectNftJSONSupport()
		switch {
		case err != nil:
			log.Warnf("nft JSON support could not be probed (%v). "+
				"Proceeding with nftables backend as configured.", err)
		case !jsonOK:
			log.Warn("nft binary built without libjansson; falling back to iptables backend.")
			useNftables = false
		default:
			log.Debug("nft JSON support confirmed, proceeding with nftables backend")
		}
	}

	if cgroupPath != "" && useNftables {
		return nil, fmt.Errorf("kubelet cgroup matching is not yet supported with native nftables")
	}

	log.Infof("creating host addressSet manager in the node netns")
	setManager, err := createHostNetworkAddrSetManager(useNftables, hostCfg.EnableIPv6)
	if err != nil {
		return nil, fmt.Errorf("error initializing host addressSet manager: %w", err)
	}

	podNsMap := newPodNetnsCache(openNetnsInRoot(pconstants.HostMountsPath))
	ztunnelServer, err := newZtunnelServer(args.ServerSocket, podNsMap, defaultZTunnelKeepAliveCheckInterval)
	if err != nil {
		return nil, fmt.Errorf("error initializing the ztunnel server: %w", err)
	}

	hostTrafficManager, podTrafficManager, err := trafficmanager.NewTrafficRuleManager(&trafficmanager.TrafficRuleManagerConfig{
		NativeNftables: useNftables,
		HostConfig:     hostCfg,
		PodConfig:      podCfg,
		HostDeps:       realDependenciesHost(args.ForceIptablesBinary),
		PodDeps:        realDependenciesInpod(UseScopedIptablesLegacyLocking, args.ForceIptablesBinary),
		NlDeps:         iptables.RealNlDeps(),
	})
	if err != nil {
		return nil, fmt.Errorf("error creating traffic managers: %w", err)
	}

	var cgroupReconciler *kubeletCgroupReconciler
	if cgroupPath != "" {
		cgroupReconciler, err = newKubeletCgroupReconciler(util.HostCgroupRoot(), cgroupPath,
			hostTrafficManager.CreateHostRulesForHealthChecks)
		if err != nil {
			return nil, err
		}
	}

	err = backoff.Retry(func() error {
		if cgroupReconciler != nil {
			return cgroupReconciler.Reconcile()
		}
		if !useNftables {
			// The nftables implementation will automatically flush any pre-existing chains when programming
			// the rules, so we skip the DeleteHostRules for nftables backend.

			// Not infallible, this can silently fail so we should retry it as well
			hostTrafficManager.DeleteHostRules()
		}

		// Create hostprobe rules now, in the host netns
		if innerErr := hostTrafficManager.CreateHostRulesForHealthChecks(); innerErr != nil {
			log.Debugf("CreateHostRulesForHealthCheck inner loop received error: %v", innerErr)
			return innerErr
		}
		return nil
	}, backoff.WithMaxRetries(backoff.NewConstantBackOff(2*time.Second), 10))
	if err != nil {
		return nil, fmt.Errorf("error initializing the host rules for health checks, final retry error was: %w", err)
	}

	podNetns, err := NewPodNetnsProcFinder(os.DirFS(filepath.Join(pconstants.HostMountsPath, "proc")))
	if err != nil {
		return nil, err
	}
	netServer := newNetServer(ztunnelServer, podNsMap, podTrafficManager, podNetns)

	return &meshDataplane{
		kubeClient:         client.Kube(),
		netServer:          netServer,
		hostTrafficManager: hostTrafficManager,
		hostAddrSet:        setManager,
		hostProbeRoutes:    probeRoutes,
		cgroupReconciler:   cgroupReconciler,
	}, nil
}

// createHostNetworkAddrSetManager creates a host network addressSet manager. This is designed to be called from the host netns.
// Note that if the set already exists by name, Create will not return an error.
//
// We will unconditionally flush our set before use here, so it shouldn't matter.
func createHostNetworkAddrSetManager(useNftables bool, isV6 bool) (set.AddressSetManager, error) {
	var setManager set.AddressSetManager
	runErr := util.RunAsHost(func() error {
		var err error
		setManager, err = set.New(useNftables, isV6)
		if err != nil {
			return err
		}
		setManager.Flush()
		return nil
	})
	return setManager, runErr
}

func realDependenciesHost(forceIptablesBinary string) *dep.RealDependencies {
	return &dep.RealDependencies{
		UsePodScopedXtablesLock: false,
		NetworkNamespace:        "",
		ForceIptablesBinary:     forceIptablesBinary,
	}
}

func realDependenciesInpod(useScopedLocks bool, forceIptablesBinary string) *dep.RealDependencies {
	return &dep.RealDependencies{
		UsePodScopedXtablesLock: useScopedLocks,
		NetworkNamespace:        "",
		ForceIptablesBinary:     forceIptablesBinary,
	}
}
