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

package util

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	netns "github.com/containernetworking/plugins/pkg/ns"
	"golang.org/x/sys/unix"

	pconstants "istio.io/istio/cni/pkg/constants"
)

// RunAsHost executes f within the host network namespace.
func RunAsHost(f func() error) error {
	if f == nil {
		return nil
	}
	if pconstants.HostNetNSPath == pconstants.SelfNetNSPath {
		return f()
	}
	return netns.WithNetNSPath(pconstants.HostNetNSPath, func(_ netns.NetNS) error { return f() })
}

// HostCgroupNSPath returns the host's cgroup namespace when the host procfs is
// mounted, and the agent's own cgroup namespace otherwise (e.g. in tests).
//
// Unlike the network namespace, this does not depend on ALLOW_SWITCH_TO_HOST_NS:
// the agent never shares the host cgroup namespace. On cgroup v2 it gets a
// private one even when it shares the host network namespace, which is exactly
// when ALLOW_SWITCH_TO_HOST_NS is unset. The ambient daemonset always mounts the
// host procfs, so use it whenever it is present.
func HostCgroupNSPath() string {
	if !HostProcfsMounted() {
		return pconstants.SelfCgroupNSPath
	}
	return filepath.Join(pconstants.HostMountsPath, "proc/1/ns/cgroup")
}

// HostProcfsMounted reports whether the host procfs is mounted under HostMountsPath.
func HostProcfsMounted() bool {
	info, err := os.Stat(filepath.Join(pconstants.HostMountsPath, "proc"))
	return err == nil && info.IsDir()
}

// HostCgroupRoot returns the host's cgroup mount, including when the agent has
// a private cgroup namespace. The existing host procfs mount provides access to
// the node's mount without changing the agent's mount namespace.
func HostCgroupRoot() string {
	if !HostProcfsMounted() {
		return "/sys/fs/cgroup"
	}
	return filepath.Join(pconstants.HostMountsPath, "proc/1/root/sys/fs/cgroup")
}

// RunAsHostWithCgroup also enters the host cgroup namespace so that kernel
// cgroup path lookups use the same root as HostCgroupRoot.
func RunAsHostWithCgroup(f func() error) error {
	if f == nil {
		return nil
	}
	return runInNamespaces(hostNamespaces(), f)
}

func hostNamespaces() []namespaceTarget {
	targets := []namespaceTarget{{"cgroup", HostCgroupNSPath(), unix.CLONE_NEWCGROUP}}
	// As in RunAsHost: we are already there, and SelfNetNSPath names the main thread's netns,
	// which may be a pod's while that thread is running in it.
	if pconstants.HostNetNSPath != pconstants.SelfNetNSPath {
		targets = append([]namespaceTarget{{"net", pconstants.HostNetNSPath, unix.CLONE_NEWNET}}, targets...)
	}
	return targets
}

type namespaceTarget struct {
	name string
	path string
	kind int
}

func runInNamespaces(targets []namespaceTarget, f func() error) error {
	result := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		// A goroutine that exits while locked retires its OS thread. Only
		// return the thread to the runtime after every namespace is restored.
		result <- func() (err error) {
			type savedNamespace struct {
				file *os.File
				kind int
			}
			var saved []savedNamespace
			defer func() {
				var restoreErr error
				for i := len(saved) - 1; i >= 0; i-- {
					ns := saved[i]
					if e := unix.Setns(int(ns.file.Fd()), ns.kind); e != nil {
						restoreErr = errors.Join(restoreErr, fmt.Errorf("restore namespace: %w", e))
					}
					ns.file.Close()
				}
				if restoreErr == nil {
					runtime.UnlockOSThread()
				}
				err = errors.Join(err, restoreErr)
			}()
			for _, target := range targets {
				original, e := os.Open("/proc/thread-self/ns/" + target.name)
				if e != nil {
					return e
				}
				destination, e := os.Open(target.path)
				if e != nil {
					original.Close()
					return e
				}
				oldInfo, oldErr := original.Stat()
				newInfo, newErr := destination.Stat()
				if oldErr != nil || newErr != nil {
					original.Close()
					destination.Close()
					return errors.Join(oldErr, newErr)
				}
				if os.SameFile(oldInfo, newInfo) {
					original.Close()
					destination.Close()
					continue
				}
				e = unix.Setns(int(destination.Fd()), target.kind)
				destination.Close()
				if e != nil {
					original.Close()
					return fmt.Errorf("enter host %s namespace: %w", target.name, e)
				}
				saved = append(saved, savedNamespace{original, target.kind})
			}
			return f()
		}()
	}()
	return <-result
}
