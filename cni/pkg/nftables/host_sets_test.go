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
	"testing"

	gonft "github.com/google/nftables"
	"github.com/google/nftables/userdata"
	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"

	"istio.io/istio/cni/pkg/config"
	"istio.io/istio/pkg/test/util/assert"
)

// nftMsg returns the nftables message kind of m (NFT_MSG_*), or -1 for
// messages that are not nftables subsystem messages (such as batch markers).
func nftMsg(m netlink.Message) int {
	if uint16(m.Header.Type)>>8 != unix.NFNL_SUBSYS_NFTABLES {
		return -1
	}
	return int(uint16(m.Header.Type) & 0xff)
}

// setUserdataAttr returns the NFTA_SET_USERDATA payload of a NEWSET message,
// or nil when the message carries none.
func setUserdataAttr(t *testing.T, m netlink.Message) []byte {
	t.Helper()
	attrs, err := netlink.UnmarshalAttributes(m.Data[4:])
	assert.NoError(t, err)
	for _, a := range attrs {
		if a.Type == unix.NFTA_SET_USERDATA {
			return a.Data
		}
	}
	return nil
}

// runInitializeSets runs NewHostSetManager with a test-dial netlink connection
// and the given pre-existing set userdata, returning the netlink messages the
// initialization emitted.
func runInitializeSets(t *testing.T, existing map[string][]byte) []netlink.Message {
	t.Helper()

	var captured []netlink.Message
	origConn, origUserdata := newHostSetConn, setsUserdataVar
	t.Cleanup(func() {
		newHostSetConn, setsUserdataVar = origConn, origUserdata
	})
	newHostSetConn = func() (hostSetConn, error) {
		return gonft.New(gonft.WithTestDial(func(req []netlink.Message) ([]netlink.Message, error) {
			captured = append(captured, req...)
			return req, nil
		}))
	}
	setsUserdataVar = func(table string) (map[string][]byte, error) {
		assert.Equal(t, table, AmbientNatTable)
		return existing, nil
	}

	_, err := NewHostSetManager(config.ProbeIPSet, true)
	assert.NoError(t, err)
	return captured
}

// The whole reason the probe sets are created over netlink instead of through
// the nft binary: the nft CLI (since 1.1.2) stores key type information in
// the userdata of every set it creates, and host nft binaries older than
// 1.1.4 segfault parsing it when listing the ruleset (istio/istio#58492). On
// OpenShift 4.18-4.21 that crash-loops ovnkube-node and takes down pod
// networking on the node. Netlink-created sets must carry no userdata at all.
func TestInitializeSetsWritesNoUserdata(t *testing.T) {
	captured := runInitializeSets(t, map[string][]byte{})

	newSets := 0
	for _, m := range captured {
		switch nftMsg(m) {
		case unix.NFT_MSG_DELTABLE:
			t.Errorf("fresh initialization must not delete the table")
		case unix.NFT_MSG_NEWSET:
			newSets++
			if ud := setUserdataAttr(t, m); ud != nil {
				t.Errorf("set creation attached userdata %x; old host nft binaries crash on set userdata", ud)
			}
		}
	}
	assert.Equal(t, newSets, 2)
}

// Nodes that ran a previous Istio version already hold probe sets created by
// the nft binary, with the crash-triggering userdata persisted in the kernel.
// Initialization must detect those and recreate the table, or such nodes stay
// broken after an upgrade until they are drained and rebooted.
func TestInitializeSetsRecreatesPoisonedSets(t *testing.T) {
	// What an upgrade from an older Istio looks like: the previous code set a
	// set-level comment, which the nft binary stores as userdata (newer nft
	// binaries add the key type information on top).
	oldComment := userdata.AppendString(nil, userdata.NFTNL_UDATA_SET_COMMENT,
		"UUID of the pods that are part of ambient mesh")
	captured := runInitializeSets(t, map[string][]byte{
		config.ProbeIPSet + "-v4": oldComment,
	})

	delTable := -1
	firstNewSet := -1
	for i, m := range captured {
		switch nftMsg(m) {
		case unix.NFT_MSG_DELTABLE:
			delTable = i
		case unix.NFT_MSG_NEWSET:
			if firstNewSet == -1 {
				firstNewSet = i
			}
			if ud := setUserdataAttr(t, m); ud != nil {
				t.Errorf("recreated set still carries userdata %x", ud)
			}
		}
	}
	if delTable == -1 {
		t.Fatal("expected the poisoned table to be deleted and recreated")
	}
	if firstNewSet != -1 && firstNewSet < delTable {
		t.Errorf("sets recreated before the poisoned table was deleted")
	}
}
