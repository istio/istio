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

package pluginlistener

import (
	"fmt"
	"net"

	"golang.org/x/sys/unix"
)

// peerUID returns the uid of the process on the other end of c.
func peerUID(c *net.UnixConn) (uint32, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, fmt.Errorf("failed to read peer credentials: %v", credErr)
	}
	return cred.Uid, nil
}

// requireRootPeer accepts only connections from uid 0. The container runtime runs CNI
// plugins as root.
//
// SO_PEERCRED reports the uid as seen from the agent's user namespace. The agent must run
// in the host user namespace (the chart does: it runs as root and needs host privileges),
// or host root would show up as the overflow uid and be rejected.
func requireRootPeer(c *net.UnixConn) error {
	uid, err := peerUID(c)
	if err != nil {
		return err
	}
	return rootUIDOnly(uid)
}

// rootUIDOnly returns an error unless uid is 0.
func rootUIDOnly(uid uint32) error {
	if uid != 0 {
		return fmt.Errorf("peer uid %d is not root", uid)
	}
	return nil
}
