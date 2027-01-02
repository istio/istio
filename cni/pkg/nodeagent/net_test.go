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
	"errors"
	"fmt"
	"net/netip"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	"istio.io/api/annotation"
	"istio.io/istio/cni/pkg/config"
	"istio.io/istio/cni/pkg/iptables"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
	"istio.io/istio/tools/istio-iptables/pkg/dependencies"
)

type netTestFixture struct {
	netServer               *NetServer
	podNsMap                *podNetnsCache
	ztunnelServer           *fakeZtunnel
	podIptablesConfigurator *iptables.IptablesConfigurator
	nlDeps                  *fakeIptablesDeps
}

func getTestFixure(ctx context.Context) netTestFixture {
	fakeIptDeps := &dependencies.DependenciesStub{}
	return getTestFixureWithIptablesConfig(ctx, fakeIptDeps, nil, nil)
}

// nolint: lll
func getTestFixureWithIptablesConfig(ctx context.Context, fakeDeps *dependencies.DependenciesStub, hostConfig, podConfig *config.AmbientConfig) netTestFixture {
	podNsMap := newPodNetnsCache(openNsTestOverride)
	nlDeps := &fakeIptablesDeps{}
	_, podIptC, _ := iptables.NewIptablesConfigurator(hostConfig, podConfig, fakeDeps, fakeDeps, nlDeps)

	ztunnelServer := &fakeZtunnel{}

	procFinder, err := NewPodNetnsProcFinder(fakeFs(true))
	if err != nil {
		panic("couldn't create mocked procfinder")
	}
	// the fake fs's netns fds can't be entered; ownership checks are tested separately
	procFinder.netnsPodIPChecker = func(Netns, []netip.Addr) (bool, error) { return true, nil }
	// fake netns fds can't be stat'ed; report the fake inode on the fake fs device.
	// fake netns inodes count up from 1; keep the fake host netns clear of them
	procFinder.netnsStat = func(ns Netns) (*syscall.Stat_t, error) {
		return &syscall.Stat_t{Ino: ns.Inode(), Dev: fakeNetnsDev}, nil
	}
	procFinder.hostNetnsStat = &syscall.Stat_t{Ino: fakeHostNetnsInode, Dev: fakeNetnsDev}

	netServer := newNetServer(ztunnelServer, podNsMap, podIptC, procFinder)

	netServer.netnsRunner = func(fdable NetnsFd, toRun func() error) error {
		return toRun()
	}
	netServer.Start(ctx)
	return netTestFixture{
		netServer:               netServer,
		podNsMap:                podNsMap,
		ztunnelServer:           ztunnelServer,
		podIptablesConfigurator: podIptC,
		nlDeps:                  nlDeps,
	}
}

func buildConvincingPod(v6IP bool) *corev1.Pod {
	app1 := corev1.Container{
		Name: "app1",
		Ports: []corev1.ContainerPort{
			{
				Name:          "foo-port",
				ContainerPort: 8010,
			},
			{
				Name:          "foo-2-port",
				ContainerPort: 8020,
			},
		},
		LivenessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Port: intstr.FromString("foo-2-port"),
				},
			},
		},
		StartupProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Port: intstr.FromInt(7777),
				},
			},
		},
	}

	containers := []corev1.Container{app1}

	var podStatus corev1.PodStatus
	if v6IP {
		podStatus = corev1.PodStatus{
			PodIP:  "e9ac:1e77:90ca:399f:4d6d:ece2:2f9b:3164",
			PodIPs: []corev1.PodIP{{IP: "e9ac:1e77:90ca:399f:4d6d:ece2:2f9b:3164"}, {IP: "e9ac:1e77:90ca:399f:4d6d:ece2:2f9b:3165"}},
		}
	} else {
		podStatus = corev1.PodStatus{
			PodIP:  "2.2.2.2",
			PodIPs: []corev1.PodIP{{IP: "2.2.2.2"}, {IP: "3.3.3.3"}},
		}
	}

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "foo",
			Namespace: "bar",
			UID:       "123",
		},
		Spec: corev1.PodSpec{
			Containers: containers,
		},
		Status: podStatus,
	}
}

func TestServerAddPod(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	netServer := fixture.netServer
	ztunnelServer := fixture.ztunnelServer
	podMeta := metav1.ObjectMeta{
		Name:      "foo",
		Namespace: "bar",
		UID:       "123",
	}
	podIP := netip.MustParseAddr("99.9.9.9")
	podIPs := []netip.Addr{podIP}

	err := netServer.AddPodToMesh(ctx, &corev1.Pod{ObjectMeta: podMeta}, podIPs, "fakenetns")
	assert.NoError(t, err)
	assert.Equal(t, 1, ztunnelServer.addedPods.Load())
}

const (
	// fake netns inode the test fixture treats as the host netns
	fakeHostNetnsInode = 1 << 40
	// device of the fake netns files in the test fixture
	fakeNetnsDev = 3
)

// netnsOpenerWithInodes makes the fixture's netns opener hand out fake netns with the
// given inodes, in order, and returns every netns it opened.
func netnsOpenerWithInodes(fixture netTestFixture, inodes ...uint64) *[]*fakeNs {
	opened := &[]*fakeNs{}
	fixture.podNsMap.openNetns = func(string) (NetnsCloser, error) {
		ns := newFakeNsInode(inc(), inodes[len(*opened)])
		*opened = append(*opened, ns)
		return ns, nil
	}
	return opened
}

func TestServerAddPodChecksNetnsForPodIPs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	opened := netnsOpenerWithInodes(fixture, 7)
	var checkedIPs []netip.Addr
	fixture.netServer.podNs.(*PodNetnsProcFinder).netnsPodIPChecker = func(ns Netns, podIPs []netip.Addr) (bool, error) {
		checkedIPs = podIPs
		return true, nil
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "bar", UID: "123"}}
	podIPs := []netip.Addr{netip.MustParseAddr("99.9.9.9")}

	err := fixture.netServer.AddPodToMesh(ctx, pod, podIPs, "fakenetns")
	assert.NoError(t, err)
	if !slices.Equal(checkedIPs, podIPs) {
		t.Fatalf("netns checked against %v, want %v", checkedIPs, podIPs)
	}
	if fixture.podNsMap.Get("123") != Netns((*opened)[0]) {
		t.Fatal("expected netns 0 in the cache")
	}
	assert.Equal(t, fixture.ztunnelServer.addedPods.Load(), 1)
}

func TestServerAddPodRejectsNetns(t *testing.T) {
	podIP := netip.MustParseAddr("99.9.9.9")
	cases := []struct {
		name    string
		inode   uint64
		podIPs  []netip.Addr
		checker func(Netns, []netip.Addr) (bool, error)
	}{
		{
			name:    "host netns",
			inode:   fakeHostNetnsInode,
			podIPs:  []netip.Addr{podIP},
			checker: func(Netns, []netip.Addr) (bool, error) { return true, nil },
		},
		{
			name:    "netns without the pod IP",
			inode:   7,
			podIPs:  []netip.Addr{podIP},
			checker: func(Netns, []netip.Addr) (bool, error) { return false, nil },
		},
		{
			name:    "netns check fails",
			inode:   7,
			podIPs:  []netip.Addr{podIP},
			checker: func(Netns, []netip.Addr) (bool, error) { return false, errors.New("bad netns") },
		},
		{
			name:    "host netns without pod IPs",
			inode:   fakeHostNetnsInode,
			podIPs:  nil,
			checker: func(Netns, []netip.Addr) (bool, error) { return true, nil },
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			setupLogging()
			fixture := getTestFixure(ctx)
			opened := netnsOpenerWithInodes(fixture, tt.inode)
			fixture.netServer.podNs.(*PodNetnsProcFinder).netnsPodIPChecker = tt.checker
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "bar", UID: "123"}}

			err := fixture.netServer.AddPodToMesh(ctx, pod, tt.podIPs, "fakenetns")
			if !errors.Is(err, ErrNonRetryableAdd) {
				t.Fatalf("expected a nonretryable error, got %v", err)
			}
			// the rejected netns is closed, not cached, and never reaches ztunnel
			assert.Equal(t, len(*opened), 1)
			assert.Equal(t, (*opened)[0].closed.Load(), true)
			if _, ok := fixture.podNsMap.ReadCurrentPodSnapshot()["123"]; ok {
				t.Fatal("expected no cache entry for the pod")
			}
			assert.Equal(t, fixture.ztunnelServer.addedPods.Load(), 0)
		})
	}
}

func TestServerAddPodRejectedNetnsKeepsCachedNetns(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	opened := netnsOpenerWithInodes(fixture, 7, 8)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "bar", UID: "123"}}
	podIPs := []netip.Addr{netip.MustParseAddr("99.9.9.9")}

	err := fixture.netServer.AddPodToMesh(ctx, pod, podIPs, "fakenetns")
	assert.NoError(t, err)

	// a second ADD with a netns that fails the check changes nothing
	fixture.netServer.podNs.(*PodNetnsProcFinder).netnsPodIPChecker = func(Netns, []netip.Addr) (bool, error) {
		return false, nil
	}
	err = fixture.netServer.AddPodToMesh(ctx, pod, podIPs, "othernetns")
	if !errors.Is(err, ErrNonRetryableAdd) {
		t.Fatalf("expected a nonretryable error, got %v", err)
	}
	assert.Equal(t, (*opened)[1].closed.Load(), true)
	assert.Equal(t, (*opened)[0].closed.Load(), false)
	if fixture.podNsMap.Get("123") != Netns((*opened)[0]) {
		t.Fatal("expected netns 0 in the cache")
	}
	assert.Equal(t, fixture.ztunnelServer.addedPods.Load(), 1)
}

// A new sandbox for a running pod gets a new netns. An ADD with a netns that passes the
// check replaces the cached one.
func TestServerAddPodReplacesCachedNetnsAfterCheck(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	opened := netnsOpenerWithInodes(fixture, 7, 8)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "bar", UID: "123"}}

	err := fixture.netServer.AddPodToMesh(ctx, pod, []netip.Addr{netip.MustParseAddr("99.9.9.9")}, "fakenetns")
	assert.NoError(t, err)
	err = fixture.netServer.AddPodToMesh(ctx, pod, []netip.Addr{netip.MustParseAddr("99.9.9.10")}, "newnetns")
	assert.NoError(t, err)
	if fixture.podNsMap.Get("123") != Netns((*opened)[1]) {
		t.Fatal("expected netns 1 in the cache")
	}
	assert.Equal(t, fixture.ztunnelServer.addedPods.Load(), 2)
}

// A CNI result without IPs (e.g. a non-chained plugin) skips the pod IP check, but the
// netns still can't be the host netns (tested in TestServerAddPodRejectsNetns).
func TestServerAddPodWithoutPodIPsSkipsIPCheck(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	opened := netnsOpenerWithInodes(fixture, 7)
	fixture.netServer.podNs.(*PodNetnsProcFinder).netnsPodIPChecker = func(Netns, []netip.Addr) (bool, error) {
		t.Fatal("the pod IP check must not run without pod IPs")
		return false, nil
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "bar", UID: "123"}}

	err := fixture.netServer.AddPodToMesh(ctx, pod, nil, "fakenetns")
	assert.NoError(t, err)
	if fixture.podNsMap.Get("123") != Netns((*opened)[0]) {
		t.Fatal("expected netns 0 in the cache")
	}
	assert.Equal(t, fixture.ztunnelServer.addedPods.Load(), 1)
}

// An entry that the informer (or another request) installs while a CNI ADD is being checked
// must survive when that ADD fails.
func TestServerAddPodFailedCheckKeepsEntryAddedMeanwhile(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	opened := netnsOpenerWithInodes(fixture, 7)
	other := newFakeNsInode(inc(), 8)
	fixture.netServer.podNs.(*PodNetnsProcFinder).netnsPodIPChecker = func(Netns, []netip.Addr) (bool, error) {
		fixture.podNsMap.UpsertPodCacheWithNetns("123", WorkloadInfo{Netns: other})
		return false, nil
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "bar", UID: "123"}}

	err := fixture.netServer.AddPodToMesh(ctx, pod, []netip.Addr{netip.MustParseAddr("99.9.9.9")}, "fakenetns")
	if !errors.Is(err, ErrNonRetryableAdd) {
		t.Fatalf("expected a nonretryable error, got %v", err)
	}
	assert.Equal(t, (*opened)[0].closed.Load(), true)
	if fixture.podNsMap.Get("123") != Netns(other) {
		t.Fatal("expected the netns added during the check to stay in the cache")
	}
	assert.Equal(t, other.closed.Load(), false)
	assert.Equal(t, fixture.ztunnelServer.addedPods.Load(), 0)
}

// buildZtunnelSnapshot adds known pods with no netns yet. A failed CNI ADD must keep that
// entry, so ztunnel still gets a "keep" for the pod.
func TestServerAddPodFailedCheckKeepsEmptyEntry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	netnsOpenerWithInodes(fixture, 7)
	fixture.netServer.podNs.(*PodNetnsProcFinder).netnsPodIPChecker = func(Netns, []netip.Addr) (bool, error) {
		return false, nil
	}
	fixture.podNsMap.Ensure("123")
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "bar", UID: "123"}}

	err := fixture.netServer.AddPodToMesh(ctx, pod, []netip.Addr{netip.MustParseAddr("99.9.9.9")}, "fakenetns")
	if !errors.Is(err, ErrNonRetryableAdd) {
		t.Fatalf("expected a nonretryable error, got %v", err)
	}
	entry, ok := fixture.podNsMap.ReadCurrentPodSnapshot()["123"]
	if !ok {
		t.Fatal("expected the empty entry to stay in the snapshot")
	}
	if entry.Netns != nil {
		t.Fatal("expected the entry to still have no netns")
	}
}

// The netns from a CNI ADD is in the snapshot while its rules are set up, and when ztunnel
// hears about the pod.
func TestServerAddPodPublishesNetnsBeforeZtunnel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	opened := netnsOpenerWithInodes(fixture, 7)
	fixture.netServer.netnsRunner = func(fdable NetnsFd, toRun func() error) error {
		if fixture.podNsMap.Get("123") != Netns((*opened)[0]) {
			t.Fatal("expected the netns in the snapshot during rule setup")
		}
		return toRun()
	}
	published := false
	fixture.ztunnelServer.onPodAdded = func(_ *corev1.Pod, netns Netns) {
		published = fixture.podNsMap.Get("123") == netns
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "bar", UID: "123"}}

	err := fixture.netServer.AddPodToMesh(ctx, pod, []netip.Addr{netip.MustParseAddr("99.9.9.9")}, "fakenetns")
	assert.NoError(t, err)
	assert.Equal(t, published, true)
	if fixture.podNsMap.Get("123") != Netns((*opened)[0]) {
		t.Fatal("expected netns 0 in the cache")
	}
}

// A failed rule setup puts back exactly the entry the ADD replaced.
func TestServerAddPodRuleFailureRestoresPreviousEntry(t *testing.T) {
	ruleErr := errors.New("fake rule error")
	podIPs := []netip.Addr{netip.MustParseAddr("99.9.9.9")}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "bar", UID: "123"}}
	cases := []struct {
		name string
		// setup prepares the snapshot before the failing ADD
		setup func(t *testing.T, ctx context.Context, fixture netTestFixture)
	}{
		{name: "no entry", setup: func(*testing.T, context.Context, netTestFixture) {}},
		{name: "empty entry", setup: func(_ *testing.T, _ context.Context, fixture netTestFixture) {
			fixture.podNsMap.Ensure("123")
		}},
		{name: "older netns", setup: func(t *testing.T, ctx context.Context, fixture netTestFixture) {
			assert.NoError(t, fixture.netServer.AddPodToMesh(ctx, pod, podIPs, "oldnetns"))
		}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			setupLogging()
			fixture := getTestFixure(ctx)
			opened := netnsOpenerWithInodes(fixture, 7, 8)
			tt.setup(t, ctx, fixture)
			before, hadBefore := fixture.podNsMap.ReadCurrentPodSnapshot()["123"]
			fixture.netServer.netnsRunner = func(NetnsFd, func() error) error { return ruleErr }

			err := fixture.netServer.AddPodToMesh(ctx, pod, podIPs, "newnetns")
			if !errors.Is(err, ErrNonRetryableAdd) {
				t.Fatalf("expected a nonretryable error, got %v", err)
			}
			after, hasAfter := fixture.podNsMap.ReadCurrentPodSnapshot()["123"]
			assert.Equal(t, hasAfter, hadBefore)
			if after.Netns != before.Netns || after.Workload != before.Workload {
				t.Fatal("expected the previous entry back in the snapshot")
			}
			if before.Netns != nil {
				assert.Equal(t, (*opened)[0].closed.Load(), false)
			}
		})
	}
}

// If another ADD replaces the entry during rule setup, a failed ADD leaves the replacement.
func TestServerAddPodRuleFailureKeepsReplacement(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	netnsOpenerWithInodes(fixture, 7)
	other := newFakeNsInode(inc(), 8)
	fixture.netServer.netnsRunner = func(NetnsFd, func() error) error {
		fixture.podNsMap.UpsertPodCacheWithNetns("123", WorkloadInfo{Netns: other})
		return errors.New("fake rule error")
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "bar", UID: "123"}}

	err := fixture.netServer.AddPodToMesh(ctx, pod, []netip.Addr{netip.MustParseAddr("99.9.9.9")}, "fakenetns")
	if !errors.Is(err, ErrNonRetryableAdd) {
		t.Fatalf("expected a nonretryable error, got %v", err)
	}
	if fixture.podNsMap.Get("123") != Netns(other) {
		t.Fatal("expected the replacement to stay in the cache")
	}
	assert.Equal(t, other.closed.Load(), false)
	assert.Equal(t, fixture.ztunnelServer.addedPods.Load(), 0)
}

// A pod removed during rule setup stays out of the snapshot, whether the setup then works
// or fails.
func TestServerAddPodRemovedDuringRuleSetup(t *testing.T) {
	for _, ruleErr := range []error{nil, errors.New("fake rule error")} {
		t.Run(fmt.Sprintf("rule error %v", ruleErr), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			setupLogging()
			fixture := getTestFixure(ctx)
			netnsOpenerWithInodes(fixture, 7)
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "bar", UID: "123"}}
			fixture.netServer.netnsRunner = func(NetnsFd, func() error) error {
				assert.NoError(t, fixture.netServer.RemovePodFromMesh(ctx, pod, true))
				return ruleErr
			}

			_ = fixture.netServer.AddPodToMesh(ctx, pod, []netip.Addr{netip.MustParseAddr("99.9.9.9")}, "fakenetns")
			if _, ok := fixture.podNsMap.ReadCurrentPodSnapshot()["123"]; ok {
				t.Fatal("expected the removed pod to stay out of the snapshot")
			}
			assert.Equal(t, fixture.ztunnelServer.deletedPods.Load(), 1)
		})
	}
}

// netnsOpenerByPath makes the fixture's netns opener hand out a fake netns with the inode
// given for each path. It returns the netns opened per path and the number of opens.
func netnsOpenerByPath(fixture netTestFixture, inodes map[string]uint64) (func(path string) *fakeNs, *atomic.Int32) {
	var mu sync.Mutex
	opened := map[string]*fakeNs{}
	opens := &atomic.Int32{}
	fixture.podNsMap.openNetns = func(path string) (NetnsCloser, error) {
		opens.Add(1)
		ns := newFakeNsInode(inc(), inodes[path])
		mu.Lock()
		defer mu.Unlock()
		opened[path] = ns
		return ns, nil
	}
	return func(path string) *fakeNs {
		mu.Lock()
		defer mu.Unlock()
		return opened[path]
	}, opens
}

// blockingNetnsRunner fails rule setup in the netns with inode blockInode after it signals
// entered and waits for release. For any other netns it returns otherErr, or runs the rules
// if otherErr is nil.
func blockingNetnsRunner(blockInode uint64, entered, release chan struct{}, otherErr error) func(NetnsFd, func() error) error {
	return func(fdable NetnsFd, toRun func() error) error {
		if fdable.(Netns).Inode() == blockInode {
			close(entered)
			<-release
			return errors.New("fake rule error")
		}
		if otherErr != nil {
			return otherErr
		}
		return toRun()
	}
}

// A second ADD for the same pod waits until the first one is done, so the first one's undo
// can't race with it. Both fail here, and the pod ends up with its original entry.
func TestServerAddPodSerializesSameUID(t *testing.T) {
	podIPs := []netip.Addr{netip.MustParseAddr("99.9.9.9")}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "bar", UID: "123"}}
	cases := []struct {
		name  string
		setup func(t *testing.T, ctx context.Context, fixture netTestFixture)
	}{
		{name: "no entry", setup: func(*testing.T, context.Context, netTestFixture) {}},
		{name: "empty entry", setup: func(_ *testing.T, _ context.Context, fixture netTestFixture) {
			fixture.podNsMap.Ensure("123")
		}},
		{name: "older netns", setup: func(t *testing.T, ctx context.Context, fixture netTestFixture) {
			assert.NoError(t, fixture.netServer.AddPodToMesh(ctx, pod, podIPs, "old"))
		}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			setupLogging()
			fixture := getTestFixure(ctx)
			opened, opens := netnsOpenerByPath(fixture, map[string]uint64{"old": 6, "a": 7, "b": 8})
			tt.setup(t, ctx, fixture)
			entered, release := make(chan struct{}), make(chan struct{})
			// A blocks in rule setup and then fails; B's rule setup fails too
			fixture.netServer.netnsRunner = blockingNetnsRunner(7, entered, release, errors.New("fake rule error"))
			before, hadBefore := fixture.podNsMap.ReadCurrentPodSnapshot()["123"]

			errA := make(chan error, 1)
			go func() { errA <- fixture.netServer.AddPodToMesh(ctx, pod, podIPs, "a") }()
			<-entered
			opensBefore := opens.Load()
			errB := make(chan error, 1)
			go func() { errB <- fixture.netServer.AddPodToMesh(ctx, pod, podIPs, "b") }()
			// B waits for the lock A holds: it has not opened or cached its netns
			retry.UntilOrFail(t, func() bool { return fixture.netServer.addLocks.refs("123") == 2 }, retry.Timeout(5*time.Second))
			assert.Equal(t, opens.Load(), opensBefore)
			if fixture.podNsMap.Get("123") != Netns(opened("a")) {
				t.Fatal("expected A's netns in the snapshot while A sets up rules")
			}

			close(release)
			for _, ch := range []chan error{errA, errB} {
				if err := <-ch; !errors.Is(err, ErrNonRetryableAdd) {
					t.Fatalf("expected a nonretryable error, got %v", err)
				}
			}
			after, hasAfter := fixture.podNsMap.ReadCurrentPodSnapshot()["123"]
			assert.Equal(t, hasAfter, hadBefore)
			if after.Netns != before.Netns || after.Workload != before.Workload {
				t.Fatal("expected the original entry back in the snapshot")
			}
			assert.Equal(t, fixture.netServer.addLocks.len(), 0)
		})
	}
}

// A remove does not wait for the ADD lock: it takes the entry while the ADD sets up rules.
func TestServerAddPodLockDoesNotBlockRemove(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	netnsOpenerByPath(fixture, map[string]uint64{"a": 7})
	entered, release := make(chan struct{}), make(chan struct{})
	fixture.netServer.netnsRunner = blockingNetnsRunner(7, entered, release, nil)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "bar", UID: "123"}}

	errA := make(chan error, 1)
	go func() {
		errA <- fixture.netServer.AddPodToMesh(ctx, pod, []netip.Addr{netip.MustParseAddr("99.9.9.9")}, "a")
	}()
	<-entered
	assert.NoError(t, fixture.netServer.RemovePodFromMesh(ctx, pod, true))
	if _, ok := fixture.podNsMap.ReadCurrentPodSnapshot()["123"]; ok {
		t.Fatal("expected the remove to take the entry")
	}

	close(release)
	if err := <-errA; !errors.Is(err, ErrNonRetryableAdd) {
		t.Fatalf("expected a nonretryable error, got %v", err)
	}
	if _, ok := fixture.podNsMap.ReadCurrentPodSnapshot()["123"]; ok {
		t.Fatal("expected the removed pod to stay out of the snapshot")
	}
	assert.Equal(t, fixture.netServer.addLocks.len(), 0)
}

// ADDs for different pods do not wait for each other.
func TestServerAddPodDifferentUIDsInParallel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	netnsOpenerByPath(fixture, map[string]uint64{"a": 7, "b": 8})
	entered, release := make(chan struct{}), make(chan struct{})
	fixture.netServer.netnsRunner = blockingNetnsRunner(7, entered, release, nil)
	podIPs := []netip.Addr{netip.MustParseAddr("99.9.9.9")}
	podA := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "bar", UID: "123"}}
	podB := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "bar", UID: "456"}}

	errA := make(chan error, 1)
	go func() { errA <- fixture.netServer.AddPodToMesh(ctx, podA, podIPs, "a") }()
	<-entered
	// B finishes while A still holds its lock
	assert.NoError(t, fixture.netServer.AddPodToMesh(ctx, podB, podIPs, "b"))

	close(release)
	if err := <-errA; !errors.Is(err, ErrNonRetryableAdd) {
		t.Fatalf("expected a nonretryable error, got %v", err)
	}
	assert.Equal(t, fixture.netServer.addLocks.len(), 0)
}

// If the same netns is already cached, a failed ADD leaves it in place.
func TestServerAddPodRuleFailureKeepsSameNetns(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	opened, _ := netnsOpenerByPath(fixture, map[string]uint64{"a": 7, "b": 7})
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "bar", UID: "123"}}
	podIPs := []netip.Addr{netip.MustParseAddr("99.9.9.9")}
	assert.NoError(t, fixture.netServer.AddPodToMesh(ctx, pod, podIPs, "a"))
	fixture.netServer.netnsRunner = func(NetnsFd, func() error) error { return errors.New("fake rule error") }

	err := fixture.netServer.AddPodToMesh(ctx, pod, podIPs, "b")
	if !errors.Is(err, ErrNonRetryableAdd) {
		t.Fatalf("expected a nonretryable error, got %v", err)
	}
	if fixture.podNsMap.Get("123") != Netns(opened("a")) {
		t.Fatal("expected the cached netns to stay")
	}
	assert.Equal(t, opened("a").closed.Load(), false)
	assert.Equal(t, opened("b").closed.Load(), true)
}

// The netns of a failed ADD leaves the snapshot and is closed once it is garbage collected.
func TestServerAddPodRuleFailureClosesNetnsEventually(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	var closed *atomic.Bool
	fixture.podNsMap.openNetns = func(string) (NetnsCloser, error) {
		// keep only the closed flag, so nothing in the test references the netns
		ns := newFakeNsInode(inc(), 7)
		closed = ns.closed
		return ns, nil
	}
	fixture.netServer.netnsRunner = func(NetnsFd, func() error) error { return errors.New("fake rule error") }
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "bar", UID: "123"}}

	err := fixture.netServer.AddPodToMesh(ctx, pod, []netip.Addr{netip.MustParseAddr("99.9.9.9")}, "a")
	if !errors.Is(err, ErrNonRetryableAdd) {
		t.Fatalf("expected a nonretryable error, got %v", err)
	}
	if _, ok := fixture.podNsMap.ReadCurrentPodSnapshot()["123"]; ok {
		t.Fatal("expected no cache entry for the pod")
	}
	//revive:disable-next-line:call-to-gc Just a test that we are cleaning up the netns
	runtime.GC()
	assertNSClosed(t, closed)
}

func TestServerRemovePod(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	netServer := fixture.netServer
	ztunnelServer := fixture.ztunnelServer
	nlDeps := fixture.nlDeps
	pod := buildConvincingPod(false)
	// this is usually called after add. so manually add the pod uid for now
	fakens := newFakeNs(123)
	closed := fakens.closed
	workload := WorkloadInfo{
		Workload: podToWorkload(pod),
		Netns:    fakens,
	}

	fixture.podNsMap.UpsertPodCacheWithNetns(string(pod.UID), workload)
	err := netServer.RemovePodFromMesh(ctx, pod, false)
	assert.NoError(t, err)
	assert.Equal(t, ztunnelServer.deletedPods.Load(), 1)
	assert.Equal(t, nlDeps.DelInpodMarkIPRuleCnt.Load(), 1)
	assert.Equal(t, nlDeps.DelLoopbackRoutesCnt.Load(), 1)
	// make sure the uid was taken from cache and netns closed
	netns := fixture.podNsMap.Take(string(pod.UID))
	assert.Equal(t, nil, netns)

	// run gc to clean up ns:

	//revive:disable-next-line:call-to-gc Just a test that we are cleaning up the netns
	runtime.GC()
	assertNSClosed(t, closed)
}

func TestServerRemovePodAlwaysRemovesIPSetEntryEvenOnFail(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	netServer := fixture.netServer
	ztunnelServer := fixture.ztunnelServer
	nlDeps := fixture.nlDeps
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "foo",
			Namespace: "bar",
			UID:       "123",
		},
		Spec: corev1.PodSpec{ServiceAccountName: "sa"},
	}

	ztunnelServer.delError = errors.New("fake error")
	// this is usually called after add. so manually add the pod uid for now
	fakens := newFakeNs(123)
	closed := fakens.closed
	workload := WorkloadInfo{
		Workload: podToWorkload(pod),
		Netns:    fakens,
	}
	fixture.podNsMap.UpsertPodCacheWithNetns(string(pod.UID), workload)
	err := netServer.RemovePodFromMesh(ctx, pod, false)
	assert.Error(t, err)
	assert.Equal(t, ztunnelServer.deletedPods.Load(), 1)
	assert.Equal(t, nlDeps.DelInpodMarkIPRuleCnt.Load(), 1)
	assert.Equal(t, nlDeps.DelLoopbackRoutesCnt.Load(), 1)
	// make sure the uid was taken from cache and netns closed
	netns := fixture.podNsMap.Take(string(pod.UID))
	assert.Equal(t, nil, netns)

	// run gc to clean up ns:

	//revive:disable-next-line:call-to-gc Just a test that we are cleaning up the netns
	runtime.GC()
	assertNSClosed(t, closed)
}

func TestServerDeletePod(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	netServer := fixture.netServer
	ztunnelServer := fixture.ztunnelServer
	nlDeps := fixture.nlDeps
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "foo",
			Namespace: "bar",
			UID:       "123",
		},
		Spec: corev1.PodSpec{ServiceAccountName: "sa"},
	}

	// this is usually called after add. so manually add the pod uid for now
	fakens := newFakeNs(123)
	closed := fakens.closed
	workload := WorkloadInfo{
		Workload: podToWorkload(pod),
		Netns:    fakens,
	}
	fixture.podNsMap.UpsertPodCacheWithNetns(string(pod.UID), workload)
	err := netServer.RemovePodFromMesh(ctx, pod, true)
	assert.NoError(t, err)
	assert.Equal(t, ztunnelServer.deletedPods.Load(), 1)
	// with delete iptables is not called, as there is no need to delete the iptables rules
	// from a pod that's gone from the cluster.
	assert.Equal(t, nlDeps.DelInpodMarkIPRuleCnt.Load(), 0)
	assert.Equal(t, nlDeps.DelLoopbackRoutesCnt.Load(), 0)
	// make sure the uid was taken from cache and netns closed
	netns := fixture.podNsMap.Take(string(pod.UID))
	assert.Equal(t, nil, netns)
	// run gc to clean up ns:

	//revive:disable-next-line:call-to-gc Just a test that we are cleaning up the netns
	runtime.GC()
	assertNSClosed(t, closed)
}

func TestServerAddPodWithNoNetns(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	netServer := fixture.netServer
	ztunnelServer := fixture.ztunnelServer
	podMeta := metav1.ObjectMeta{
		Name:      "foo",
		Namespace: "bar",
		// this uid exists in the fake filesystem.
		UID: "863b91d4-4b68-4efa-917f-4b560e3e86aa",
	}
	podIP := netip.MustParseAddr("99.9.9.9")
	podIPs := []netip.Addr{podIP}

	pod := &corev1.Pod{
		ObjectMeta: podMeta,
		Status: corev1.PodStatus{
			PodIP:  "99.9.9.9",
			PodIPs: []corev1.PodIP{{IP: "99.9.9.9"}},
		},
	}
	err := netServer.AddPodToMesh(ctx, pod, podIPs, "")
	assert.NoError(t, err)
	assert.Equal(t, ztunnelServer.addedPods.Load(), 1)
}

func TestReturnsRetryableErrorOnZtunnelFail(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	netServer := fixture.netServer
	ztunnelServer := fixture.ztunnelServer

	podMeta := metav1.ObjectMeta{
		Name:      "foo",
		Namespace: "bar",
		UID:       "123",
	}
	ztunnelServer.addError = errors.New("fake error")
	podIP := netip.MustParseAddr("99.9.9.9")
	podIPs := []netip.Addr{podIP}

	err := netServer.AddPodToMesh(ctx, &corev1.Pod{ObjectMeta: podMeta}, podIPs, "faksens")
	assert.Equal(t, ztunnelServer.addedPods.Load(), 1)
	if errors.Is(err, ErrNonRetryableAdd) {
		t.Fatal("expected retryable error")
	}
}

func TestDoesntReturnRetryableErrorOnIptablesFail(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	netServer := fixture.netServer
	ztunnelServer := fixture.ztunnelServer
	nlDeps := fixture.nlDeps
	nlDeps.AddRouteErr = errors.New("fake error")

	podMeta := metav1.ObjectMeta{
		Name:      "foo",
		Namespace: "bar",
		UID:       "123",
	}
	podIP := netip.MustParseAddr("99.9.9.9")
	podIPs := []netip.Addr{podIP}

	err := netServer.AddPodToMesh(ctx, &corev1.Pod{ObjectMeta: podMeta}, podIPs, "faksens")
	// no calls to ztunnel if iptables failed
	assert.Equal(t, ztunnelServer.addedPods.Load(), 0)

	// error is not a retryable error
	if !errors.Is(err, ErrNonRetryableAdd) {
		t.Fatal("expected a nonretryable error")
	}
}

func TestReconcileEnrollmentReEnrollsPodWhoseNetnsWasReplaced(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()

	pod := buildConvincingPod(false)
	podUID := string(pod.UID)

	podNsMap := newPodNetnsCache(openNsTestOverride)
	fakeIptDeps := &dependencies.DependenciesStub{}
	nlDeps := &fakeIptablesDeps{}
	_, podIptC, _ := iptables.NewIptablesConfigurator(nil, nil, fakeIptDeps, fakeIptDeps, nlDeps)
	ztunnelServer := &fakeZtunnel{}
	finder := &fakePodNetnsFinder{inodes: map[types.UID]uint64{pod.UID: 1}}

	netServer := newNetServer(ztunnelServer, podNsMap, podIptC, finder)
	netServer.netnsRunner = func(fdable NetnsFd, toRun func() error) error { return toRun() }
	netServer.Start(ctx)

	podNsMap.UpsertPodCacheWithNetns(podUID, WorkloadInfo{Workload: podToWorkload(pod), Netns: newFakeNsInode(1, 1)})
	assert.NoError(t, netServer.ReconcileEnrollment(ctx, []*corev1.Pod{pod}))
	assert.Equal(t, 0, ztunnelServer.addedPods.Load())

	finder.inodes[pod.UID] = 2
	assert.NoError(t, netServer.ReconcileEnrollment(ctx, []*corev1.Pod{pod}))
	assert.Equal(t, 1, ztunnelServer.addedPods.Load())
	assert.Equal(t, uint64(2), podNsMap.Get(podUID).Inode())

	assert.NoError(t, netServer.ReconcileEnrollment(ctx, []*corev1.Pod{pod}))
	assert.Equal(t, 1, ztunnelServer.addedPods.Load())

	cached := podNsMap.Get(podUID)
	for _, netns := range finder.opened {
		assert.Equal(t, netns != cached, netns.closed.Load())
	}
}

func TestConstructInitialSnap(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)
	netServer := fixture.netServer

	podMeta := metav1.ObjectMeta{
		Name:      "foo",
		Namespace: "bar",
		UID:       types.UID("863b91d4-4b68-4efa-917f-4b560e3e86aa"),
	}
	pod := &corev1.Pod{
		ObjectMeta: podMeta,
		Status: corev1.PodStatus{
			PodIP:  "99.9.9.9",
			PodIPs: []corev1.PodIP{{IP: "99.9.9.9"}},
		},
	}

	err := netServer.ConstructInitialSnapshot([]*corev1.Pod{pod})
	assert.NoError(t, err)
	if fixture.podNsMap.Get("863b91d4-4b68-4efa-917f-4b560e3e86aa") == nil {
		t.Fatal("expected pod to be in cache")
	}
}

func TestConstructInitialSnapDrainsTerminatingPods(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()
	fixture := getTestFixure(ctx)

	running := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "running",
			Namespace: "bar",
			UID:       types.UID("863b91d4-4b68-4efa-917f-4b560e3e86aa"),
		},
		Status: corev1.PodStatus{
			PodIP:  "99.9.9.9",
			PodIPs: []corev1.PodIP{{IP: "99.9.9.9"}},
		},
	}
	terminating := running.DeepCopy()
	terminating.Name = "terminating"
	terminating.UID = types.UID("12345")
	terminating.DeletionTimestamp = &metav1.Time{Time: time.Now()}

	assert.NoError(t, fixture.netServer.ConstructInitialSnapshot([]*corev1.Pod{running, terminating}))
	assert.Equal(t, fixture.ztunnelServer.drained(), []string{"12345"})
}

func TestConstructInitialSnapReconcilesPodsIfIptConfiguratorSupportsReconciliation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()

	podCfg := config.AmbientConfig{
		Reconcile: true,
	}

	fakeDeps := &dependencies.DependenciesStub{}

	fixture := getTestFixureWithIptablesConfig(ctx, fakeDeps, &podCfg, &podCfg)
	netServer := fixture.netServer

	podMeta := metav1.ObjectMeta{
		Name:      "foo",
		Namespace: "bar",
		UID:       types.UID("863b91d4-4b68-4efa-917f-4b560e3e86aa"),
	}
	pod := &corev1.Pod{
		ObjectMeta: podMeta,
		Status: corev1.PodStatus{
			PodIP:  "99.9.9.9",
			PodIPs: []corev1.PodIP{{IP: "99.9.9.9"}},
		},
	}

	err := netServer.ConstructInitialSnapshot([]*corev1.Pod{pod})
	assert.NoError(t, err)

	// If iptables Reconcile is enabled, we should have executed some iptables rule insertions
	// on this pod when constructing the snapshot (since it is a faked pod, it had none to start with)
	assert.Equal(t, (len(fakeDeps.ExecutedAll) != 0), true)

	if fixture.podNsMap.Get("863b91d4-4b68-4efa-917f-4b560e3e86aa") == nil {
		t.Fatal("expected pod to be in cache")
	}
}

func TestConstructInitialSnapDoesNotReconcilePodIfIptablesReconciliationDisabled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()

	podCfg := config.AmbientConfig{
		Reconcile: false,
	}

	fakeDeps := &dependencies.DependenciesStub{}

	fixture := getTestFixureWithIptablesConfig(ctx, fakeDeps, &podCfg, &podCfg)
	netServer := fixture.netServer

	podMeta := metav1.ObjectMeta{
		Name:      "foo",
		Namespace: "bar",
		UID:       types.UID("863b91d4-4b68-4efa-917f-4b560e3e86aa"),
	}
	pod := &corev1.Pod{
		ObjectMeta: podMeta,
		Status: corev1.PodStatus{
			PodIP:  "99.9.9.9",
			PodIPs: []corev1.PodIP{{IP: "99.9.9.9"}},
		},
	}

	err := netServer.ConstructInitialSnapshot([]*corev1.Pod{pod})
	assert.NoError(t, err)

	// If iptables reconciliation is 0, pod rules should not have been touched
	// (since this is a faked pod with 0 rules, it should still have 0 rules)
	assert.Equal(t, len(fakeDeps.ExecutedAll), 0)

	if fixture.podNsMap.Get("863b91d4-4b68-4efa-917f-4b560e3e86aa") == nil {
		t.Fatal("expected pod to be in cache")
	}
}

func TestReconcilePodReturnsErrorIfNoNetnsFound(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()

	podCfg := config.AmbientConfig{
		Reconcile: true,
	}

	fakeDeps := &dependencies.DependenciesStub{}

	fixture := getTestFixureWithIptablesConfig(ctx, fakeDeps, &podCfg, &podCfg)
	netServer := newNetServer(fixture.ztunnelServer, fixture.podNsMap, fixture.podIptablesConfigurator, &NoOpPodNetnsProcFinder{})

	podMeta := metav1.ObjectMeta{
		Name:      "foo",
		Namespace: "bar",
		UID:       types.UID("863b91d4-4b68-4efa-917f-4b560e3e86aa"),
	}
	pod := &corev1.Pod{
		ObjectMeta: podMeta,
		Status: corev1.PodStatus{
			PodIP:  "99.9.9.9",
			PodIPs: []corev1.PodIP{{IP: "99.9.9.9"}},
		},
	}

	// make sure the uid was taken from cache
	fixture.podNsMap.Take(string(pod.UID))

	if fixture.podNsMap.Get("863b91d4-4b68-4efa-917f-4b560e3e86aa") != nil {
		t.Fatal("expected pod to NOT be in cache")
	}

	err := netServer.reconcileExistingPod(pod)
	assert.Error(t, err)
}

func TestReconcilePodReturnsNoErrorIfPodReconciles(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupLogging()

	podCfg := config.AmbientConfig{
		Reconcile: true,
	}

	fakeDeps := &dependencies.DependenciesStub{}

	fixture := getTestFixureWithIptablesConfig(ctx, fakeDeps, nil, &podCfg)
	netServer := fixture.netServer

	podMeta := metav1.ObjectMeta{
		Name:      "foo",
		Namespace: "bar",
		UID:       types.UID("863b91d4-4b68-4efa-917f-4b560e3e86aa"),
	}
	pod := &corev1.Pod{
		ObjectMeta: podMeta,
		Status: corev1.PodStatus{
			PodIP:  "99.9.9.9",
			PodIPs: []corev1.PodIP{{IP: "99.9.9.9"}},
		},
	}

	// Pod is NOT in cache yet, as we haven't added it.
	// But faked cache should find it via fakeProc anyway
	// (depending on tertiary test fake behaviors in tests is bad,
	// this is another reason why we should use testify/mock
	// and explicitly define all expectations for the mock in each test)
	if fixture.podNsMap.Get("863b91d4-4b68-4efa-917f-4b560e3e86aa") != nil {
		t.Fatal("expected pod to NOT be in cache")
	}

	err := netServer.reconcileExistingPod(pod)
	assert.NoError(t, err)

	// If no error, we should have executed some iptables rule insertions
	// on this pod (since it is a faked pod, it had none to start with)
	assert.Equal(t, (len(fakeDeps.ExecutedAll) != 0), true)
}

var overrideTests = map[string]struct {
	in  corev1.Pod
	out config.PodLevelOverrides
}{
	"pod dns override": {
		in: corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test",
				Namespace:   "test",
				UID:         "12345",
				Annotations: map[string]string{annotation.AmbientDnsCapture.Name: "true"},
			},
		},
		out: config.PodLevelOverrides{
			VirtualInterfaces: []string{},
			IngressMode:       false,
			DNSProxy:          config.PodDNSEnabled,
		},
	},

	"no pod dns set": {
		in: corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: "test",
				UID:       "12345",
			},
		},
		out: config.PodLevelOverrides{
			VirtualInterfaces: []string{},
			IngressMode:       false,
			DNSProxy:          config.PodDNSUnset,
		},
	},

	"pod dns disabled": {
		in: corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test",
				Namespace:   "test",
				UID:         "12345",
				Annotations: map[string]string{annotation.AmbientDnsCapture.Name: "false"},
			},
		},
		out: config.PodLevelOverrides{
			VirtualInterfaces: []string{},
			IngressMode:       false,
			DNSProxy:          config.PodDNSDisabled,
		},
	},

	"pod dns disabled, ingress mode enabled, two virt interfaces": {
		in: corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: "test",
				UID:       "12345",
				Annotations: map[string]string{
					annotation.AmbientDnsCapture.Name:               "true",
					annotation.AmbientBypassInboundCapture.Name:     "true",
					annotation.IoIstioRerouteVirtualInterfaces.Name: "en0ps1, en1ps1",
				},
			},
		},
		out: config.PodLevelOverrides{
			VirtualInterfaces: []string{"en0ps1", "en1ps1"},
			IngressMode:       true,
			DNSProxy:          config.PodDNSEnabled,
		},
	},

	"various manglings": {
		in: corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: "test",
				UID:       "12345",
				Annotations: map[string]string{
					annotation.AmbientDnsCapture.Name:               "tweedledum",
					annotation.AmbientBypassInboundCapture.Name:     "tweedledee",
					annotation.IoIstioRerouteVirtualInterfaces.Name: "asd^&&*$&*(#$&*(#&$*())),   ",
				},
			},
		},
		out: config.PodLevelOverrides{
			VirtualInterfaces: []string{"asd^&&*$&*(#$&*(#&$*()))"},
			IngressMode:       false,
			DNSProxy:          config.PodDNSUnset,
		},
	},
}

func TestGetPodLevelOverrides(t *testing.T) {
	for name, test := range overrideTests {
		t.Run(name, func(t *testing.T) {
			res := getPodLevelTrafficOverrides(&test.in)
			assert.Equal(t, res, test.out, fmt.Sprintf("test '%s' failed", name))
		})
	}
}

func TestGetPodLevelOverridesKata(t *testing.T) {
	originalRuntimeClassNames := KataRuntimeClassNames
	KataRuntimeClassNames = parseKataRuntimeClassNames("kata")
	t.Cleanup(func() {
		KataRuntimeClassNames = originalRuntimeClassNames
	})

	runtimeClassName := "kata"
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			RuntimeClassName: &runtimeClassName,
		},
	}

	assert.Equal(t, getPodLevelTrafficOverrides(pod).Kata, true)
}

// for tests that call `runtime.GC()` - we have no control over when the GC is actually scheduled,
// and it is flake-prone to check for closure after calling it, this retries for a bit to make
// sure the netns is closed eventually.
func assertNSClosed(t *testing.T, closed *atomic.Bool) {
	retry.UntilOrFail(t, closed.Load, retry.Timeout(5*time.Second), retry.Delay(20*time.Millisecond), retry.Message("NS not closed"))
}
