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
	"net/netip"
	"strings"

	"istio.io/istio/cni/pkg/util"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/env"
	"istio.io/istio/pkg/util/sets"
)

var (
	PodNamespace                   = env.RegisterStringVar("POD_NAMESPACE", "", "pod's namespace").Get()
	SystemNamespace                = env.RegisterStringVar("SYSTEM_NAMESPACE", constants.IstioSystemNamespace, "istio system namespace").Get()
	PodName                        = env.RegisterStringVar("POD_NAME", "", "").Get()
	NodeName                       = env.RegisterStringVar("NODE_NAME", "", "").Get()
	Revision                       = env.RegisterStringVar("REVISION", "", "").Get()
	HostProbeSNATIP                = netip.MustParseAddr(env.RegisterStringVar("HOST_PROBE_SNAT_IP", DefaultHostProbeSNATIP, "").Get())
	HostProbeSNATIPV6              = netip.MustParseAddr(env.RegisterStringVar("HOST_PROBE_SNAT_IPV6", DefaultHostProbeSNATIPV6, "").Get())
	UseScopedIptablesLegacyLocking = env.RegisterBoolVar("AMBIENT_USE_SCOPED_XTABLES_LOCKING", true, "").Get()
	EnableAWSBranchENIProbe        = env.RegisterBoolVar("AMBIENT_ENABLE_AWS_BRANCH_ENI_PROBE", true,
		"If true, detect AWS VPC CNI branch ENI pods and add ip rules to route probe traffic via veth").Get()
	EnableHostProbeLocalRoute = env.RegisterBoolVar("AMBIENT_ENABLE_HOST_PROBE_LOCAL_ROUTE", false,
		"If true, install local host probe SNAT routes for CNIs that return local destinations to host netfilter").Get()
	ReconcileEnrollmentInterval = env.RegisterDurationVar("AMBIENT_RECONCILE_ENROLLMENT_INTERVAL", 0,
		"If greater than 0, periodically check that pods enrolled in ambient mesh still run in the network namespace "+
			"this agent enrolled, and re-enroll the ones that do not. Disabled by default").Get()

	// KataRuntimeClassNames is the set of RuntimeClass names for which the CNI
	// should install the "kata mode" iptables rules (pod IP forwarded into a
	// guest VM over a tap interface, not locally bound in the pod netns).
	// Comma-separated list; empty (the default) disables kata-mode detection
	// entirely, preserving pre-existing behavior for all pods.
	KataRuntimeClassNames = parseKataRuntimeClassNames(env.RegisterStringVar(
		"EXPERIMENTAL_KATA_RUNTIMECLASS_NAMES", "",
		"Comma-separated list of RuntimeClass names that should be treated as "+
			"kata-containers pods. These pods MUST be running with `l3forwarding` as their internetworking model.").Get())
)

func parseKataRuntimeClassNames(v string) sets.String {
	out := sets.New[string]()
	if v == "" {
		return out
	}
	for _, name := range strings.Split(v, ",") {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			out.Insert(trimmed)
		}
	}
	return out
}

const (
	// to reliably identify kubelet healthprobes from inside the pod (versus standard kube-proxy traffic,
	// since the IP is normally the same), we SNAT identified host probes in the host netns to a fixed
	// APIPA/"link-local" IP.
	//
	// It doesn't matter what this IP is, so long as it's not routable and doesn't collide with anything else.
	//
	// IPv6 probes use a unique-local address as their SNAT marker.
	DefaultHostProbeSNATIP   = "169.254.7.127"
	DefaultHostProbeSNATIPV6 = "fd16:9254:7127:1337:ffff:ffff:ffff:ffff"
)

type AmbientArgs struct {
	CNIAgentRunDir             string
	SystemNamespace            string
	Revision                   string
	KubeConfig                 string
	ServerSocket               string
	EnablementSelector         *util.CompiledEnablementSelectors
	ExcludeNamespaces          []string
	DNSCapture                 bool
	EnableIPv6                 bool
	ReconcilePodRulesOnStartup bool
	NativeNftables             bool
	ForceIptablesBinary        string
	KubeletCgroup              string
}
