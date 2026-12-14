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

package nftables

import (
	"bytes"
	"context"
	"net/netip"
	"os/exec"
	"sync"
	"testing"

	// Create a new network namespace. This will have the 'lo' interface ready but nothing else.
	_ "github.com/howardjohn/unshare-go/netns"
	// Create a new user namespace. This will map the current UID/GID to 0.
	"github.com/howardjohn/unshare-go/userns"
	"sigs.k8s.io/knftables"

	"istio.io/istio/cni/pkg/config"
	"istio.io/istio/cni/pkg/iptables"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test/util/assert"
	dep "istio.io/istio/tools/istio-iptables/pkg/dependencies"
	"istio.io/istio/tools/istio-nftables/pkg/builder"
)

func dumpRuleset(t *testing.T) string {
	t.Helper()
	cmd := exec.Command("nft", "list", "ruleset")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		t.Fatalf("Failed to dump nftables ruleset: %v\nStderr: %s", err, stderr.String())
	}
	return stdout.String()
}

func createHostsideProbeNftSets(t *testing.T) func() {
	t.Helper()

	setManager, err := NewHostSetManager(config.ProbeIPSet, true)
	if err != nil {
		t.Fatalf("Failed to create host set manager: %v", err)
	}

	return func() {
		_ = setManager.DestroySet()
	}
}

func TestPodIdempotentEquivalentRerun(t *testing.T) {
	setup(t)
	commonCases := GetCommonInPodTestCases()
	for _, tt := range commonCases {
		t.Run(tt.name, func(t *testing.T) {
			cfg := constructTestConfig()
			tt.config(cfg)

			nftProviderVar = func(_ knftables.Family, _ string) (builder.NftablesAPI, error) {
				return builder.NewNftImpl("", "")
			}

			deps := &dep.RealDependencies{}
			_, nftConfiguratorPod, err := NewNftablesConfigurator(cfg, cfg, deps, deps, iptables.EmptyNlDeps())
			assert.NoError(t, err)
			_, err = nftConfiguratorPod.AppendInpodRules(tt.podOverrides)
			if err != nil {
				t.Fatalf("failed to configure nftables rules in the pod network namespace: %v", err)
			}

			defer func() {
				assert.NoError(t, nftConfiguratorPod.DeleteInpodRules(log, tt.podOverrides))
			}()

			firstPassDump := dumpRuleset(t)
			if firstPassDump == "" {
				t.Fatalf("First pass configuration resulted in an empty nftables ruleset dump")
			}

			_, nftConfiguratorPod, err = NewNftablesConfigurator(cfg, cfg, deps, deps, iptables.EmptyNlDeps())
			assert.NoError(t, err)
			_, err = nftConfiguratorPod.AppendInpodRules(tt.podOverrides)
			if err != nil {
				t.Fatalf("failed to configure nftables rules in the pod network namespace: %v", err)
			}

			secondPassDump := dumpRuleset(t)
			if secondPassDump == "" {
				t.Fatalf("Second pass configuration resulted in an empty nftables ruleset dump")
			}

			// The ruleset should be identical, despite the rerun
			assert.Equal(t, firstPassDump, secondPassDump, "nftables ruleset should be identical after a second run")
		})
	}
}

func TestHostIdempotentEquivalentRerun(t *testing.T) {
	setup(t)

	t.Run("hostprobe", func(t *testing.T) {
		cfg := constructTestConfig()

		// Set up the provider function to interact with the real system's nftables
		originalNftProvider := nftProviderVar
		nftProviderVar = func(family knftables.Family, table string) (builder.NftablesAPI, error) {
			return builder.NewNftImpl(family, table)
		}

		// Lets mock the kubelet UID provider for e2e tests
		originalKubeletProvider := kubeletUIDProvider
		kubeletUIDProvider = func(procPath string) (string, error) {
			return "1000", nil
		}

		defer func() {
			nftProviderVar = originalNftProvider
			kubeletUIDProvider = originalKubeletProvider
		}()

		// Create the probe IP sets that host rules expect to exist
		cleanupSets := createHostsideProbeNftSets(t)
		defer cleanupSets()

		deps := &dep.RealDependencies{}
		nftConfiguratorHost, _, err := NewNftablesConfigurator(cfg, cfg, deps, deps, iptables.EmptyNlDeps())
		assert.NoError(t, err)
		err = nftConfiguratorHost.CreateHostRulesForHealthChecks()
		if err != nil {
			t.Fatalf("failed to configure host side nftables rules: %v", err)
		}

		defer func() {
			nftConfiguratorHost.DeleteHostRules()
		}()

		firstPassDump := dumpRuleset(t)
		if firstPassDump == "" {
			t.Fatalf("First pass configuration resulted in an empty nftables ruleset nftDump")
		}

		nftConfiguratorHost, _, err = NewNftablesConfigurator(cfg, cfg, deps, deps, iptables.EmptyNlDeps())
		assert.NoError(t, err)
		err = nftConfiguratorHost.CreateHostRulesForHealthChecks()
		if err != nil {
			t.Fatalf("failed to configure nftables rules in the host side: %v", err)
		}

		secondPassDump := dumpRuleset(t)
		if secondPassDump == "" {
			t.Fatalf("Second pass configuration resulted in an empty nftables ruleset nftDump")
		}

		// The ruleset should be identical, despite the rerun
		assert.Equal(t, firstPassDump, secondPassDump, "nftables ruleset should be identical after a second run")
	})
}

var initialized = &sync.Once{}

func TestHostSetReplaceUpdatesComment(t *testing.T) {
	setup(t)

	originalNftProvider := nftProviderVar
	nftProviderVar = func(family knftables.Family, table string) (builder.NftablesAPI, error) {
		return builder.NewNftImpl(family, table)
	}
	defer func() {
		nftProviderVar = originalNftProvider
	}()

	setManager, err := NewHostSetManager(config.ProbeIPSet, true)
	assert.NoError(t, err)
	defer func() {
		_ = setManager.DestroySet()
	}()

	for _, ip := range []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("fd00::1")} {
		t.Run(ip.String(), func(t *testing.T) {
			// The IP is first added for pod A, and then reused by pod B before pod A's entry is removed.
			assert.NoError(t, setManager.AddIP(ip, 0, "uid-A", true))
			assert.NoError(t, setManager.AddIP(ip, 0, "uid-B", true))

			// Removing pod A must not remove the entry that now belongs to pod B.
			assert.NoError(t, setManager.ClearEntriesWithComment("uid-A"))
			entries, err := setManager.ListEntriesByIP()
			assert.NoError(t, err)
			assert.Equal(t, slices.Map(entries, netip.Addr.String), []string{ip.String()})

			assert.NoError(t, setManager.ClearEntriesWithComment("uid-B"))
			entries, err = setManager.ListEntriesByIP()
			assert.NoError(t, err)
			assert.Equal(t, len(entries), 0)
		})
	}
}

// TestHostSetsUserdataCompat covers istio/istio#58492: before this fix, the
// probe sets were created through the nft binary, which persists userdata on
// the set in the kernel (the set comment; nft 1.1.2 and newer also store key
// type information there). Host nft binaries older than 1.1.4 segfault
// parsing that userdata on any `nft list ruleset`, so on hosts shipping such
// a binary (RHCOS 9.4/9.6 on OpenShift 4.18-4.21) the node's own agents, like
// ovnkube-node, crash-loop once Istio has written its table. The sets are now
// created over netlink with no userdata, and initialization recreates sets
// that a previous Istio version already poisoned.
//
// The cross-version segfault itself needs two nft binaries and cannot run
// here; what is asserted instead is the exact on-kernel marker that decides
// it: NFTA_SET_USERDATA present (before) versus absent (after).
func TestHostSetsUserdataCompat(t *testing.T) {
	setup(t)

	originalNftProvider := nftProviderVar
	nftProviderVar = func(family knftables.Family, table string) (builder.NftablesAPI, error) {
		return builder.NewNftImpl(family, table)
	}
	defer func() {
		nftProviderVar = originalNftProvider
	}()

	v4Set := config.ProbeIPSet + "-v4"

	// Before: create the probe set exactly like the previous implementation
	// did, through the nft binary with a set-level comment.
	nft, err := builder.NewNftImpl(knftables.InetFamily, AmbientNatTable)
	assert.NoError(t, err)
	tx := nft.NewTransaction()
	tx.Add(&knftables.Table{})
	tx.Add(&knftables.Set{
		Name:    v4Set,
		Type:    "ipv4_addr",
		Comment: knftables.PtrTo("UUID of the pods that are part of ambient mesh"),
	})
	assert.NoError(t, nft.Run(context.TODO(), tx))

	userdata, err := setsUserdata(AmbientNatTable)
	assert.NoError(t, err)
	if len(userdata[v4Set]) == 0 {
		t.Fatalf("nft-binary-created set carries no userdata; expected the poisoned state old host nft binaries crash on")
	}

	// After: initialization detects the poisoned set, recreates the table, and
	// the resulting sets carry no userdata at all.
	setManager, err := NewHostSetManager(config.ProbeIPSet, true)
	assert.NoError(t, err)
	defer func() {
		_ = setManager.DestroySet()
	}()

	userdata, err = setsUserdata(AmbientNatTable)
	assert.NoError(t, err)
	for _, set := range []string{v4Set, config.ProbeIPSet + "-v6"} {
		if ud, ok := userdata[set]; !ok {
			t.Errorf("set %s missing after recreation", set)
		} else if len(ud) > 0 {
			t.Errorf("set %s still carries userdata %x after recreation", set, ud)
		}
	}

	// The nft binary must still interoperate with the netlink-created sets:
	// element reconciliation with comments and ruleset listing both work.
	ip := netip.MustParseAddr("10.0.0.2")
	assert.NoError(t, setManager.AddIP(ip, 0, "uid-compat", true))
	entries, err := setManager.ListEntriesByIP()
	assert.NoError(t, err)
	assert.Equal(t, slices.Map(entries, netip.Addr.String), []string{ip.String()})
	assert.NoError(t, setManager.ClearEntriesWithComment("uid-compat"))
	if nftDump := dumpRuleset(t); nftDump == "" {
		t.Fatal("nft could not list the ruleset with netlink-created sets")
	}
}

func setup(t *testing.T) {
	initialized.Do(func() {
		// Setup group namespace so nftables skgid conditions will work
		assert.NoError(t, userns.WriteGroupMap(map[uint32]uint32{userns.OriginalGID(): 0}))
		// Istio nftables expects to find a non-localhost IP in some interface
		assert.NoError(t, exec.Command("ip", "addr", "add", "240.240.240.240/32", "dev", "lo").Run())
	})
}
