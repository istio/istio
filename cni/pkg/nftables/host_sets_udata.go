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
	"errors"
	"fmt"
	"os"

	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

// setsUserdata returns the raw NFTA_SET_USERDATA payload of every set in the
// given inet-family table, keyed by set name; sets without userdata map to
// nil. A missing table yields an empty map. github.com/google/nftables does
// not expose set userdata, so this issues the NFT_MSG_GETSET dump itself.
func setsUserdata(table string) (map[string][]byte, error) {
	conn, err := netlink.Dial(unix.NETLINK_NETFILTER, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to open netfilter netlink socket: %w", err)
	}
	defer conn.Close()

	attrs, err := netlink.MarshalAttributes([]netlink.Attribute{
		{Type: unix.NFTA_SET_TABLE, Data: []byte(table + "\x00")},
	})
	if err != nil {
		return nil, err
	}
	// struct nfgenmsg: family, version, res_id
	data := append([]byte{unix.NFPROTO_INET, unix.NFNETLINK_V0, 0, 0}, attrs...)

	msgs, err := conn.Execute(netlink.Message{
		Header: netlink.Header{
			Type:  netlink.HeaderType((unix.NFNL_SUBSYS_NFTABLES << 8) | unix.NFT_MSG_GETSET),
			Flags: netlink.Request | netlink.Dump,
		},
		Data: data,
	})
	if err != nil {
		// The table does not exist (yet): nothing to report.
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOENT) {
			return map[string][]byte{}, nil
		}
		return nil, fmt.Errorf("failed to list nftables sets of table %s: %w", table, err)
	}

	out := map[string][]byte{}
	for _, m := range msgs {
		if len(m.Data) < 4 {
			continue
		}
		setAttrs, err := netlink.UnmarshalAttributes(m.Data[4:])
		if err != nil {
			return nil, fmt.Errorf("failed to parse set attributes: %w", err)
		}
		var name string
		var userdata []byte
		for _, a := range setAttrs {
			switch a.Type {
			case unix.NFTA_SET_NAME:
				name = string(bytes.TrimRight(a.Data, "\x00"))
			case unix.NFTA_SET_USERDATA:
				userdata = a.Data
			}
		}
		if name != "" {
			out[name] = userdata
		}
	}
	return out, nil
}
