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
	"os"
	"path/filepath"
	"testing"

	"github.com/containernetworking/plugins/pkg/ns"
	_ "github.com/howardjohn/unshare-go/netns"
	_ "github.com/howardjohn/unshare-go/userns"
	"golang.org/x/sys/unix"

	pconstants "istio.io/istio/cni/pkg/constants"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
)

func TestRunInNamespaces(t *testing.T) {
	target, err := ns.TempNetNS()
	assert.NoError(t, err)
	defer target.Close()
	before, err := os.Stat("/proc/thread-self/ns/net")
	assert.NoError(t, err)
	expected, err := os.Stat(target.Path())
	assert.NoError(t, err)
	sentinel := errors.New("callback failed")
	for _, callbackError := range []error{nil, sentinel} {
		err = runInNamespaces([]namespaceTarget{{"net", target.Path(), unix.CLONE_NEWNET}}, func() error {
			actual, e := os.Stat("/proc/thread-self/ns/net")
			if e != nil {
				return e
			}
			if !os.SameFile(actual, expected) {
				return errors.New("callback ran in wrong namespace")
			}
			return callbackError
		})
		assert.Equal(t, errors.Is(err, sentinel), callbackError != nil)
		if callbackError == nil {
			assert.NoError(t, err)
		}
		after, e := os.Stat("/proc/thread-self/ns/net")
		assert.NoError(t, e)
		assert.Equal(t, os.SameFile(before, after), true)
	}
}

func TestRunInNamespacesPartialFailure(t *testing.T) {
	target, err := ns.TempNetNS()
	assert.NoError(t, err)
	defer target.Close()
	called := false
	err = runInNamespaces([]namespaceTarget{
		{"net", target.Path(), unix.CLONE_NEWNET},
		{"cgroup", "/does-not-exist", unix.CLONE_NEWCGROUP},
	}, func() error { called = true; return nil })
	assert.Error(t, err)
	assert.Equal(t, called, false)
}

func TestHostCgroupSelection(t *testing.T) {
	original := pconstants.HostMountsPath
	t.Cleanup(func() { pconstants.HostMountsPath = original })
	pconstants.HostMountsPath = t.TempDir()

	// Without the host procfs, fall back to the agent's own namespace and mount.
	assert.Equal(t, HostProcfsMounted(), false)
	assert.Equal(t, HostCgroupNSPath(), pconstants.SelfCgroupNSPath)
	assert.Equal(t, HostCgroupRoot(), "/sys/fs/cgroup")

	// With it, always target the host, independent of ALLOW_SWITCH_TO_HOST_NS
	// (which is unset when the agent shares the host network namespace).
	assert.NoError(t, os.Mkdir(filepath.Join(pconstants.HostMountsPath, "proc"), 0o755))
	assert.Equal(t, HostProcfsMounted(), true)
	assert.Equal(t, HostCgroupNSPath(), filepath.Join(pconstants.HostMountsPath, "proc/1/ns/cgroup"))
	assert.Equal(t, HostCgroupRoot(), filepath.Join(pconstants.HostMountsPath, "proc/1/root/sys/fs/cgroup"))
}

func TestHostNamespaces(t *testing.T) {
	for _, tc := range []struct {
		name    string
		netPath string
		want    []string
	}{
		// /proc/self names the main thread's netns, which need not be the caller's.
		{"shared host network", pconstants.SelfNetNSPath, []string{"cgroup"}},
		{"own network", "/host/proc/1/ns/net", []string{"net", "cgroup"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			test.SetForTest(t, &pconstants.HostNetNSPath, tc.netPath)
			var got []string
			for _, target := range hostNamespaces() {
				got = append(got, target.name)
			}
			assert.Equal(t, got, tc.want)
		})
	}
}
