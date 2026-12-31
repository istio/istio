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
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"istio.io/api/annotation"
	set "istio.io/istio/cni/pkg/addressset"
	pconstants "istio.io/istio/cni/pkg/constants"
	"istio.io/istio/cni/pkg/ipset"
	"istio.io/istio/cni/pkg/routing"
	"istio.io/istio/cni/pkg/trafficmanager"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
)

func TestInitMeshDataplaneHostProbeRouteGating(t *testing.T) {
	test.SetForTest(t, &pconstants.HostNetNSPath, filepath.Join(t.TempDir(), "missing-netns"))
	_, hostErr := createHostNetworkAddrSetManager(false, false)
	assert.Error(t, hostErr)

	for _, tt := range []struct {
		name      string
		enabled   bool
		stateFile string
	}{
		{name: "disabled"},
		{name: "enabled", enabled: true},
		{name: "cleanup", stateFile: "host-probe-routes"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			test.SetForTest(t, &EnableHostProbeLocalRoute, tt.enabled)
			dir := t.TempDir()
			if tt.stateFile != "" {
				assert.NoError(t, os.WriteFile(filepath.Join(dir, tt.stateFile), []byte("{"), 0o600))
			}
			_, err := initMeshDataplane(nil, AmbientArgs{CNIAgentRunDir: dir})
			assert.Error(t, err)
			prefix := "error initializing host probe local routing: "
			if !tt.enabled && tt.stateFile == "" {
				// Neither probe configuration nor empty rollback may enter host netns.
				prefix = "error initializing host addressSet manager: "
			}
			assert.Equal(t, err.Error(), prefix+hostErr.Error())
		})
	}
}

func TestMeshDataplaneStopHostProbeRoutes(t *testing.T) {
	for _, skipCleanup := range []bool{false, true} {
		name := "cleanup"
		if skipCleanup {
			name = "safe-upgrade"
		}
		t.Run(name, func(t *testing.T) {
			setup(t)
			dir := t.TempDir()
			ipv4, ipv6 := netip.MustParseAddr("169.254.240.1"), netip.MustParseAddr("fd16::1")
			routes, err := routing.ConfigureHostProbeRoutes(dir, ipv4, ipv6, true, true)
			assert.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, routes.Close(true)) })

			deps := ipset.FakeNLDeps()
			if !skipCleanup {
				deps.On("flush", "probe-v4").Return(nil).Once()
				deps.On("destroySet", "probe-v4").Return(nil).Once()
			}
			dp := &meshDataplane{
				netServer:          &fakeServer{},
				hostTrafficManager: &trafficmanager.IptablesTrafficManager{},
				hostAddrSet:        set.NewIPSetWrapper(ipset.IPSet{V4Name: "probe-v4", Deps: deps}),
				hostProbeRoutes:    routes,
			}
			dp.Stop(skipCleanup)
			deps.AssertExpectations(t)

			for _, address := range []netip.Addr{ipv4, ipv6} {
				family := unix.AF_INET
				if address.Is6() {
					family = unix.AF_INET6
				}
				actual, err := netlink.RouteListFiltered(family, &netlink.Route{
					Table: unix.RT_TABLE_LOCAL,
					Dst: &net.IPNet{
						IP: net.IP(address.AsSlice()), Mask: net.CIDRMask(address.BitLen(), address.BitLen()),
					},
				}, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_DST)
				assert.NoError(t, err)
				want := 0
				if skipCleanup {
					want = 1
				}
				assert.Equal(t, len(actual), want)
			}

			// Stop must release the locks so a replacement agent can start.
			next, err := routing.ConfigureHostProbeRoutes(dir, ipv4, ipv6, true, true)
			assert.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, next.Close(true)) })
		})
	}
}

func TestMeshDataplaneAddsAnnotationOnAdd(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
			UID:       types.UID("test"),
		},
	}

	fakeCtx := context.Background()
	fakeClientSet := fake.NewClientset(pod)

	podIP := netip.MustParseAddr("99.9.9.1")
	podIPs := []netip.Addr{podIP}

	server := &fakeServer{}
	server.On("AddPodToMesh",
		fakeCtx,
		pod,
		podIPs,
		"",
		"",
	).Return(nil)

	server.Start(fakeCtx)

	fakeIPSetDeps := ipset.FakeNLDeps()
	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)

	m := getFakeDPWithAddressSet(server, fakeClientSet, setWrapper)
	expectPodAddedToIPSet(fakeIPSetDeps, podIP, pod.ObjectMeta)

	err := m.AddPodToMesh(fakeCtx, pod, podIPs, "", "")
	assert.NoError(t, err)

	fakeIPSetDeps.AssertExpectations(t)

	pod, err = fakeClientSet.CoreV1().Pods("test").Get(fakeCtx, "test", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, len(pod.Annotations), 1)
	assert.Equal(t, pod.Annotations[annotation.AmbientRedirection.Name], constants.AmbientRedirectionEnabled)
	assert.Equal(t, pod.Status.Conditions[0].Reason, constants.AmbientPodIPsConditionReason)
	assert.Equal(t, pod.Status.Conditions[0].LastTransitionTime.IsZero(), false)
	pod.Status.Conditions[0].LastTransitionTime = metav1.Time{}
	assert.Equal(t, pod.Status.Conditions, []corev1.PodCondition{{
		Type: constants.AmbientPodIPsCondition, Status: corev1.ConditionTrue, Reason: constants.AmbientPodIPsConditionReason, Message: "99.9.9.1",
	}})
}

func TestMeshDataplaneAddsAnnotationOnAddWithPartialError(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
			UID:       types.UID("test"),
		},
	}
	server := &fakeServer{}

	podIP := netip.MustParseAddr("99.9.9.1")
	podIPs := []netip.Addr{podIP}
	fakeCtx := context.Background()

	server.On("AddPodToMesh",
		fakeCtx,
		pod,
		podIPs,
		"",
		"",
	).Return(errors.New("some retryable failure"))

	server.Start(fakeCtx)
	fakeClientSet := fake.NewClientset(pod)

	fakeIPSetDeps := ipset.FakeNLDeps()

	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)

	m := getFakeDPWithAddressSet(server, fakeClientSet, setWrapper)

	err := m.AddPodToMesh(fakeCtx, pod, podIPs, "", "")
	assert.Error(t, err)

	// as this is a partial add error we should NOT have added to the ipset
	fakeIPSetDeps.AssertExpectations(t)

	pod, err = fakeClientSet.CoreV1().Pods("test").Get(fakeCtx, "test", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, len(pod.Annotations), 1)
	assert.Equal(t, pod.Annotations[annotation.AmbientRedirection.Name], constants.AmbientRedirectionPending)
}

func TestMeshDataplaneDoesntAnnotateOnAddWithNonretryableError(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
			UID:       types.UID("test"),
		},
	}
	server := &fakeServer{}

	podIP := netip.MustParseAddr("99.9.9.1")
	podIPs := []netip.Addr{podIP}
	fakeCtx := context.Background()

	server.On("AddPodToMesh",
		fakeCtx,
		pod,
		podIPs,
		"",
		"",
	).Return(ErrNonRetryableAdd)

	server.Start(fakeCtx)
	fakeClientSet := fake.NewClientset(pod)

	fakeIPSetDeps := ipset.FakeNLDeps()
	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)

	m := getFakeDPWithAddressSet(server, fakeClientSet, setWrapper)

	err := m.AddPodToMesh(fakeCtx, pod, podIPs, "", "")
	assert.Error(t, err)

	// as this is a partial add error we should NOT have added to the ipset
	fakeIPSetDeps.AssertExpectations(t)

	pod, err = fakeClientSet.CoreV1().Pods("test").Get(fakeCtx, "test", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, len(pod.Annotations), 0)
}

func TestMeshDataplaneRemovePodRemovesAnnotation(t *testing.T) {
	pod := podWithAnnotation()
	fakeCtx := context.Background()

	server := &fakeServer{}
	server.Start(fakeCtx)

	server.On("RemovePodFromMesh",
		fakeCtx,
		pod,
		false,
	).Return(nil)

	fakeClientSet := fake.NewClientset(pod)

	fakeIPSetDeps := ipset.FakeNLDeps()
	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)

	m := getFakeDPWithAddressSet(server, fakeClientSet, setWrapper)
	expectPodRemovedFromIPSet(fakeIPSetDeps, string(pod.ObjectMeta.UID))

	err := m.RemovePodFromMesh(fakeCtx, pod, false)
	assert.NoError(t, err)

	fakeIPSetDeps.AssertExpectations(t)

	pod, err = fakeClientSet.CoreV1().Pods("test").Get(fakeCtx, "test", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, len(pod.Annotations), 0)
}

func TestMeshDataplaneRemovePodErrorDoesntRemoveAnnotation(t *testing.T) {
	pod := podWithAnnotation()
	fakeCtx := context.Background()
	server := &fakeServer{}
	server.Start(fakeCtx)

	server.On("RemovePodFromMesh",
		fakeCtx,
		pod,
		false,
	).Return(errors.New("fake error"))

	fakeClientSet := fake.NewClientset(pod)

	fakeIPSetDeps := ipset.FakeNLDeps()
	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)

	m := getFakeDPWithAddressSet(server, fakeClientSet, setWrapper)
	expectPodRemovedFromIPSet(fakeIPSetDeps, string(pod.ObjectMeta.UID))

	err := m.RemovePodFromMesh(fakeCtx, pod, false)
	assert.Error(t, err)

	fakeIPSetDeps.AssertExpectations(t)

	pod, err = fakeClientSet.CoreV1().Pods("test").Get(fakeCtx, "test", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, pod.Annotations[annotation.AmbientRedirection.Name], constants.AmbientRedirectionEnabled)
}

func TestMeshDataplaneDelPod(t *testing.T) {
	pod := podWithAnnotation()

	fakeCtx := context.Background()
	server := &fakeServer{}
	server.Start(fakeCtx)

	server.On("RemovePodFromMesh",
		fakeCtx,
		pod,
		true,
	).Return(nil)

	fakeClientSet := fake.NewClientset()

	fakeIPSetDeps := ipset.FakeNLDeps()
	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)
	m := getFakeDPWithAddressSet(server, fakeClientSet, setWrapper)
	expectPodRemovedFromIPSet(fakeIPSetDeps, string(pod.ObjectMeta.UID))

	// pod is not in fake client, so if this will try to remove annotation, it will fail.
	err := m.RemovePodFromMesh(fakeCtx, pod, true)

	fakeIPSetDeps.AssertExpectations(t)

	assert.NoError(t, err)
}

func TestMeshDataplaneDelPodErrorDoesntPatchPod(t *testing.T) {
	pod := podWithAnnotation()

	fakeCtx := context.Background()
	server := &fakeServer{}
	server.Start(fakeCtx)

	server.On("RemovePodFromMesh",
		fakeCtx,
		pod,
		true,
	).Return(errors.New("fake error"))

	fakeClientSet := fake.NewClientset()

	fakeIPSetDeps := ipset.FakeNLDeps()
	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)

	m := getFakeDPWithAddressSet(server, fakeClientSet, setWrapper)
	expectPodRemovedFromIPSet(fakeIPSetDeps, string(pod.ObjectMeta.UID))

	// pod is not in fake client, so if this will try to remove annotation, it will fail.
	err := m.RemovePodFromMesh(fakeCtx, pod, true)

	fakeIPSetDeps.AssertExpectations(t)

	assert.Error(t, err)
}

func TestMeshDataplaneAddPodToHostNSIPSets(t *testing.T) {
	pod := buildConvincingPod(false)

	fakeCtx := context.Background()
	server := &fakeServer{}
	server.Start(fakeCtx)
	fakeClientSet := fake.NewClientset()

	fakeIPSetDeps := ipset.FakeNLDeps()
	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)
	m := getFakeDPWithAddressSet(server, fakeClientSet, setWrapper)

	var podUID string = string(pod.ObjectMeta.UID)
	ipProto := uint8(unix.IPPROTO_TCP)

	fakeIPSetDeps.On("addIP",
		"foo-v4",
		netip.MustParseAddr("99.9.9.9"),
		ipProto,
		podUID,
		true,
	).Return(nil)

	fakeIPSetDeps.On("addIP",
		"foo-v4",
		netip.MustParseAddr("2.2.2.2"),
		ipProto,
		podUID,
		true,
	).Return(nil)

	podIPs := []netip.Addr{netip.MustParseAddr("99.9.9.9"), netip.MustParseAddr("2.2.2.2")}
	_, err := m.addPodToHostAddrSet(pod, podIPs)
	assert.NoError(t, err)

	fakeIPSetDeps.AssertExpectations(t)
}

func TestMeshDataplaneAddPodToHostNSIPSetsV6(t *testing.T) {
	pod := buildConvincingPod(true)

	fakeCtx := context.Background()
	server := &fakeServer{}
	server.Start(fakeCtx)
	fakeClientSet := fake.NewClientset()

	fakeIPSetDeps := ipset.FakeNLDeps()
	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", V6Name: "foo-v6", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)
	m := getFakeDPWithAddressSet(server, fakeClientSet, setWrapper)

	var podUID string = string(pod.ObjectMeta.UID)
	ipProto := uint8(unix.IPPROTO_TCP)

	fakeIPSetDeps.On("addIP",
		"foo-v6",
		netip.MustParseAddr("e9ac:1e77:90ca:399f:4d6d:ece2:2f9b:3164"),
		ipProto,
		podUID,
		true,
	).Return(nil)

	fakeIPSetDeps.On("addIP",
		"foo-v6",
		netip.MustParseAddr("e9ac:1e77:90ca:399f:4d6d:ece2:2f9b:3165"),
		ipProto,
		podUID,
		true,
	).Return(nil)

	podIPs := []netip.Addr{netip.MustParseAddr(pod.Status.PodIPs[0].IP), netip.MustParseAddr(pod.Status.PodIPs[1].IP)}
	_, err := m.addPodToHostAddrSet(pod, podIPs)
	assert.NoError(t, err)

	fakeIPSetDeps.AssertExpectations(t)
}

func TestMeshDataplaneAddPodToHostNSIPSetsDualstack(t *testing.T) {
	pod := buildConvincingPod(false)

	fakeCtx := context.Background()
	server := &fakeServer{}
	server.Start(fakeCtx)
	fakeClientSet := fake.NewClientset()

	fakeIPSetDeps := ipset.FakeNLDeps()
	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", V6Name: "foo-v6", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)
	m := getFakeDPWithAddressSet(server, fakeClientSet, setWrapper)

	var podUID string = string(pod.ObjectMeta.UID)
	ipProto := uint8(unix.IPPROTO_TCP)

	fakeIPSetDeps.On("addIP",
		"foo-v6",
		netip.MustParseAddr("e9ac:1e77:90ca:399f:4d6d:ece3:2f9b:3162"),
		ipProto,
		podUID,
		true,
	).Return(nil)

	fakeIPSetDeps.On("addIP",
		"foo-v4",
		netip.MustParseAddr("99.9.9.9"),
		ipProto,
		podUID,
		true,
	).Return(nil)

	podIPs := []netip.Addr{netip.MustParseAddr("e9ac:1e77:90ca:399f:4d6d:ece3:2f9b:3162"), netip.MustParseAddr("99.9.9.9")}
	_, err := m.addPodToHostAddrSet(pod, podIPs)
	assert.NoError(t, err)

	fakeIPSetDeps.AssertExpectations(t)
}

func TestMeshDataplaneAddPodIPToHostNSIPSetsReturnsErrorIfOneFails(t *testing.T) {
	pod := buildConvincingPod(false)

	fakeCtx := context.Background()
	server := &fakeServer{}
	server.Start(fakeCtx)
	fakeClientSet := fake.NewClientset()

	fakeIPSetDeps := ipset.FakeNLDeps()
	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)
	m := getFakeDPWithAddressSet(server, fakeClientSet, setWrapper)

	var podUID string = string(pod.ObjectMeta.UID)
	ipProto := uint8(unix.IPPROTO_TCP)

	fakeIPSetDeps.On("addIP",
		"foo-v4",
		netip.MustParseAddr("99.9.9.9"),
		ipProto,
		podUID,
		true,
	).Return(nil)

	fakeIPSetDeps.On("addIP",
		"foo-v4",
		netip.MustParseAddr("2.2.2.2"),
		ipProto,
		podUID,
		true,
	).Return(errors.New("bwoah"))

	podIPs := []netip.Addr{netip.MustParseAddr("99.9.9.9"), netip.MustParseAddr("2.2.2.2")}
	addedPIPs, err := m.addPodToHostAddrSet(pod, podIPs)
	assert.Error(t, err)
	assert.Equal(t, 1, len(addedPIPs), "only expected one IP to be added")

	fakeIPSetDeps.AssertExpectations(t)
}

func TestMeshDataplaneRemovePodIPFromHostNSIPSets(t *testing.T) {
	pod := buildConvincingPod(false)

	fakeIPSetDeps := ipset.FakeNLDeps()
	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)

	fakeIPSetDeps.On("clearEntriesWithComment",
		"foo-v4",
		string(pod.ObjectMeta.UID),
	).Return(nil)

	dp := &meshDataplane{hostAddrSet: setWrapper}
	err := dp.removePodFromHostAddrSet(pod)
	assert.NoError(t, err)
	fakeIPSetDeps.AssertExpectations(t)
}

func TestMeshDataplaneSyncHostIPSetsPrunesNothingIfNoExtras(t *testing.T) {
	pod := buildConvincingPod(false)

	fakeCtx := context.Background()
	server := &fakeServer{}
	server.Start(fakeCtx)
	fakeClientSet := fake.NewClientset()

	fakeIPSetDeps := ipset.FakeNLDeps()
	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)
	m := getFakeDPWithAddressSet(server, fakeClientSet, setWrapper)

	var podUID string = string(pod.ObjectMeta.UID)
	ipProto := uint8(unix.IPPROTO_TCP)

	// expectations
	fakeIPSetDeps.On("addIP",
		"foo-v4",
		netip.MustParseAddr("3.3.3.3"),
		ipProto,
		podUID,
		true,
	).Return(nil)

	fakeIPSetDeps.On("addIP",
		"foo-v4",
		netip.MustParseAddr("2.2.2.2"),
		ipProto,
		podUID,
		true,
	).Return(nil)

	fakeIPSetDeps.On("listEntriesByIP",
		"foo-v4",
	).Return([]netip.Addr{}, nil)

	err := m.syncHostAddrSets([]*corev1.Pod{pod})
	assert.NoError(t, err)
	fakeIPSetDeps.AssertExpectations(t)
}

func TestMeshDataplaneSyncHostIPSetsIgnoresPodIPAddErrorAndContinues(t *testing.T) {
	pod1 := buildConvincingPod(false)
	pod2 := buildConvincingPod(false)

	pod2.ObjectMeta.SetUID("4455")

	fakeClientSet := fake.NewClientset()

	fakeCtx := context.Background()
	server := &fakeServer{}
	server.Start(fakeCtx)

	fakeIPSetDeps := ipset.FakeNLDeps()
	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)
	m := getFakeDPWithAddressSet(server, fakeClientSet, setWrapper)

	var pod1UID string = string(pod1.ObjectMeta.UID)
	var pod2UID string = string(pod2.ObjectMeta.UID)
	ipProto := uint8(unix.IPPROTO_TCP)

	// First IP of first pod should error, but we should add the rest
	fakeIPSetDeps.On("addIP",
		"foo-v4",
		netip.MustParseAddr("3.3.3.3"),
		ipProto,
		pod1UID,
		true,
	).Return(errors.New("CANNOT ADD"))

	fakeIPSetDeps.On("addIP",
		"foo-v4",
		netip.MustParseAddr("2.2.2.2"),
		ipProto,
		pod1UID,
		true,
	).Return(nil)

	fakeIPSetDeps.On("addIP",
		"foo-v4",
		netip.MustParseAddr("3.3.3.3"),
		ipProto,
		pod2UID,
		true,
	).Return(errors.New("CANNOT ADD"))

	fakeIPSetDeps.On("addIP",
		"foo-v4",
		netip.MustParseAddr("2.2.2.2"),
		ipProto,
		pod2UID,
		true,
	).Return(nil)

	fakeIPSetDeps.On("listEntriesByIP",
		"foo-v4",
	).Return([]netip.Addr{}, nil)

	err := m.syncHostAddrSets([]*corev1.Pod{pod1, pod2})
	assert.NoError(t, err)
	fakeIPSetDeps.AssertExpectations(t)
}

func TestMeshDataplaneSyncHostIPSetsAddsNothingIfPodHasNoIPs(t *testing.T) {
	pod := buildConvincingPod(false)

	pod.Status.PodIP = ""
	pod.Status.PodIPs = []corev1.PodIP{}

	fakeCtx := context.Background()
	server := &fakeServer{}
	server.Start(fakeCtx)
	fakeClientSet := fake.NewClientset()

	fakeIPSetDeps := ipset.FakeNLDeps()
	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)
	m := getFakeDPWithAddressSet(server, fakeClientSet, setWrapper)

	// The pod has no IP, so the snapshot is incomplete and we must NOT prune - pruning
	// against an incomplete snapshot would evict still-enrolled pods. So neither addIP
	// nor listEntriesByIP (the prune) should be called here.
	err := m.syncHostAddrSets([]*corev1.Pod{pod})
	assert.NoError(t, err)
	fakeIPSetDeps.AssertExpectations(t)
}

// TestMeshDataplaneSyncHostIPSetsSkipsPruneIfSnapshotIncomplete asserts that when at least
// one enrolled pod is read without an IP (the cold-cache / post-restart condition), we add
// the pods we can but skip the destructive prune, so pre-existing entries for still-enrolled
// pods are preserved rather than evicted.
func TestMeshDataplaneSyncHostIPSetsSkipsPruneIfSnapshotIncomplete(t *testing.T) {
	withIP := buildConvincingPod(false)
	noIP := buildConvincingPod(false)
	noIP.ObjectMeta.UID = "no-ip-pod-uid"
	noIP.Status.PodIP = ""
	noIP.Status.PodIPs = []corev1.PodIP{}

	podUID := string(withIP.ObjectMeta.UID)
	ipProto := uint8(unix.IPPROTO_TCP)

	fakeCtx := context.Background()
	server := &fakeServer{}
	server.Start(fakeCtx)
	fakeClientSet := fake.NewClientset()

	fakeIPSetDeps := ipset.FakeNLDeps()
	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)
	m := getFakeDPWithAddressSet(server, fakeClientSet, setWrapper)

	// The pod that has IPs is still added.
	fakeIPSetDeps.On("addIP", "foo-v4", netip.MustParseAddr("3.3.3.3"), ipProto, podUID, true).Return(nil)
	fakeIPSetDeps.On("addIP", "foo-v4", netip.MustParseAddr("2.2.2.2"), ipProto, podUID, true).Return(nil)

	// Crucially, listEntriesByIP / clearEntriesWithIP are NOT expected: prune is skipped
	// because the snapshot was incomplete. AssertExpectations fails if prune ran.
	err := m.syncHostAddrSets([]*corev1.Pod{withIP, noIP})
	assert.NoError(t, err)
	fakeIPSetDeps.AssertExpectations(t)
}

func TestMeshDataplaneSyncHostIPSetsPrunesIfExtras(t *testing.T) {
	pod := buildConvincingPod(false)

	var podUID string = string(pod.ObjectMeta.UID)
	ipProto := uint8(unix.IPPROTO_TCP)

	fakeCtx := context.Background()
	server := &fakeServer{}
	server.Start(fakeCtx)
	fakeClientSet := fake.NewClientset()

	fakeIPSetDeps := ipset.FakeNLDeps()
	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)
	m := getFakeDPWithAddressSet(server, fakeClientSet, setWrapper)

	// expectations
	fakeIPSetDeps.On("addIP",
		"foo-v4",
		netip.MustParseAddr("3.3.3.3"),
		ipProto,
		podUID,
		true,
	).Return(nil)

	fakeIPSetDeps.On("addIP",
		"foo-v4",
		netip.MustParseAddr("2.2.2.2"),
		ipProto,
		podUID,
		true,
	).Return(nil)

	// List should return one IP not in our "pod snapshot", which means we prune
	fakeIPSetDeps.On("listEntriesByIP",
		"foo-v4",
	).Return([]netip.Addr{
		netip.MustParseAddr("2.2.2.2"),
		netip.MustParseAddr("6.6.6.6"),
		netip.MustParseAddr("3.3.3.3"),
	}, nil)

	fakeIPSetDeps.On("clearEntriesWithIP",
		"foo-v4",
		netip.MustParseAddr("6.6.6.6"),
	).Return(nil)

	err := m.syncHostAddrSets([]*corev1.Pod{pod})
	assert.NoError(t, err)
	fakeIPSetDeps.AssertExpectations(t)
}

// The enrollment check must not prune the host probe ipset: an add puts a pod's IPs there before the
// informer sees that pod as enrolled, and a prune against the informer's view would evict them.
func TestMeshDataplaneReconcileEnrollmentLeavesHostIPSetAlone(t *testing.T) {
	pod := buildConvincingPod(false)

	fakeCtx := context.Background()
	server := &fakeServer{}
	server.On("ReconcileEnrollment", fakeCtx, []*corev1.Pod{pod}).Return(nil)
	fakeClientSet := fake.NewClientset()

	// No ipset calls are expected: an add, list or clear fails the test.
	fakeIPSetDeps := ipset.FakeNLDeps()
	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)
	m := getFakeDPWithAddressSet(server, fakeClientSet, setWrapper)

	assert.NoError(t, m.ReconcileEnrollment(fakeCtx, []*corev1.Pod{pod}))
	server.AssertExpectations(t)
	fakeIPSetDeps.AssertExpectations(t)
}

func TestMeshDataplaneReconcileEnrollmentAnnotatesPartialReEnrollment(t *testing.T) {
	unacknowledged := podWithAnnotation()
	unacknowledged.Name = "unacknowledged"
	unredirected := podWithAnnotation()
	unredirected.Name = "unredirected"

	fakeCtx := context.Background()
	server := &fakeServer{}
	server.On("ReconcileEnrollment", fakeCtx, []*corev1.Pod{unacknowledged, unredirected}).Return(errors.Join(
		&reEnrollError{pod: unacknowledged, inner: errors.New("ztunnel not connected")},
		&reEnrollError{pod: unredirected, inner: NewErrNonRetryableAdd(errors.New("iptables failed"))},
	))
	fakeClientSet := fake.NewClientset(unacknowledged, unredirected)
	m := getFakeDP(server, fakeClientSet)

	assert.Error(t, m.ReconcileEnrollment(fakeCtx, []*corev1.Pod{unacknowledged, unredirected}))
	server.AssertExpectations(t)

	for name, redirection := range map[string]string{
		unacknowledged.Name: constants.AmbientRedirectionPending,
		unredirected.Name:   constants.AmbientRedirectionEnabled,
	} {
		pod, err := fakeClientSet.CoreV1().Pods("test").Get(fakeCtx, name, metav1.GetOptions{})
		assert.NoError(t, err)
		assert.Equal(t, pod.Annotations[annotation.AmbientRedirection.Name], redirection)
	}
}

func podWithAnnotation() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
			UID:       types.UID("test"),
			Annotations: map[string]string{
				annotation.AmbientRedirection.Name: constants.AmbientRedirectionEnabled,
			},
		},
	}
}

func expectPodAddedToIPSet(ipsetDeps *ipset.MockedIpsetDeps, podIP netip.Addr, podMeta metav1.ObjectMeta) {
	ipsetDeps.On("addIP",
		"foo-v4",
		podIP,
		uint8(unix.IPPROTO_TCP),
		string(podMeta.UID),
		true,
	).Return(nil)
}

func expectPodRemovedFromIPSet(ipsetDeps *ipset.MockedIpsetDeps, podUID string) {
	ipsetDeps.On("clearEntriesWithComment",
		"foo-v4",
		podUID,
	).Return(nil)
}

func getFakeDPWithAddressSet(fs *fakeServer, fakeClient kubernetes.Interface, fakeSet set.AddressSetManager) *meshDataplane {
	return &meshDataplane{
		kubeClient:  fakeClient,
		netServer:   fs,
		hostAddrSet: fakeSet,
	}
}

func getFakeDP(fs *fakeServer, fakeClient kubernetes.Interface) *meshDataplane {
	fakeIPSetDeps := ipset.FakeNLDeps()

	fakeIPSetDeps.On("addIP",
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
	).Return(nil).Maybe()

	fakeIPSetDeps.On("clearEntriesWithComment", mock.Anything, mock.Anything).Return(nil).Maybe()
	ipsetInstance := ipset.IPSet{V4Name: "foo-v4", Prefix: "foo", Deps: fakeIPSetDeps}
	setWrapper := set.NewIPSetWrapper(ipsetInstance)

	return getFakeDPWithAddressSet(fs, fakeClient, setWrapper)
}

type statefulAddrSet struct {
	entries  map[netip.Addr]string
	failAdds int
	cleared  []netip.Addr
}

func (s *statefulAddrSet) AddIP(ip netip.Addr, _ uint8, comment string, _ bool) error {
	if s.failAdds > 0 {
		s.failAdds--
		return errors.New("add failed")
	}
	s.entries[ip] = comment
	return nil
}

func (s *statefulAddrSet) DeleteIP(ip netip.Addr, _ uint8) error {
	delete(s.entries, ip)
	return nil
}

func (s *statefulAddrSet) Flush() error {
	clear(s.entries)
	return nil
}

func (s *statefulAddrSet) DestroySet() error { return nil }

func (s *statefulAddrSet) ClearEntriesWithComment(comment string) error {
	for ip, c := range s.entries {
		if c == comment {
			s.cleared = append(s.cleared, ip)
			delete(s.entries, ip)
		}
	}
	return nil
}

func (s *statefulAddrSet) ClearEntriesWithIP(ip netip.Addr) error {
	delete(s.entries, ip)
	return nil
}

func (s *statefulAddrSet) ClearEntriesWithIPAndComment(ip netip.Addr, comment string) (string, error) {
	if c, ok := s.entries[ip]; ok {
		if c != comment {
			return c, nil
		}
		delete(s.entries, ip)
	}
	return "", nil
}

func (s *statefulAddrSet) ListEntriesByIP() ([]netip.Addr, error) {
	var out []netip.Addr
	for ip := range s.entries {
		out = append(out, ip)
	}
	return out, nil
}

func (s *statefulAddrSet) GetPrefix() string { return "stateful" }

func TestMeshDataplaneRemovePodKeepsIPHeldByAnotherPod(t *testing.T) {
	test.SetForTest(t, &pconstants.HostNetNSPath, pconstants.SelfNetNSPath)

	older := buildConvincingPod(false)
	older.Name, older.UID = "older", "older-uid"
	newer := buildConvincingPod(false)
	newer.Name, newer.UID = "newer", "newer-uid"

	fakeClientSet := fake.NewClientset(older)
	set := &statefulAddrSet{entries: map[netip.Addr]string{}}
	dp := getFakeDPWithAddressSet(&fakeServer{}, fakeClientSet, set)

	sharedIPs := []netip.Addr{netip.MustParseAddr("2.2.2.2"), netip.MustParseAddr("3.3.3.3")}
	_, err := dp.addPodToHostAddrSet(older, sharedIPs)
	assert.NoError(t, err)
	_, err = dp.addPodToHostAddrSet(newer, sharedIPs)
	assert.NoError(t, err)

	assert.NoError(t, dp.removePodFromHostAddrSet(newer))

	for _, ip := range sharedIPs {
		_, ok := set.entries[ip]
		assert.Equal(t, ok, true, "probe exemption for "+ip.String()+" must survive deletion of the other pod holding it")
	}
}

func TestMeshDataplaneRemovePodKeepsLaterAddedIPHeldByAnotherPod(t *testing.T) {
	test.SetForTest(t, &pconstants.HostNetNSPath, pconstants.SelfNetNSPath)

	older := buildConvincingPod(false)
	older.Name, older.UID = "older", "older-uid"
	newer := buildConvincingPod(false)
	newer.Name, newer.UID = "newer", "newer-uid"

	addrs := &statefulAddrSet{entries: map[netip.Addr]string{}}
	dp := getFakeDPWithAddressSet(&fakeServer{}, fake.NewClientset(older), addrs)

	first, second := netip.MustParseAddr("2.2.2.2"), netip.MustParseAddr("3.3.3.3")
	_, err := dp.addPodToHostAddrSet(older, []netip.Addr{first, second})
	assert.NoError(t, err)
	_, err = dp.addPodToHostAddrSet(newer, []netip.Addr{first})
	assert.NoError(t, err)
	// the newer pod's second IP only appears in a later status update
	_, err = dp.addPodToHostAddrSet(newer, []netip.Addr{first, second})
	assert.NoError(t, err)

	newer.Status = corev1.PodStatus{}
	assert.NoError(t, dp.removePodFromHostAddrSet(newer))

	for _, ip := range []netip.Addr{first, second} {
		assert.Equal(t, addrs.entries[ip], "older-uid")
	}
}

func TestMeshDataplaneRemovePodWithThreeHoldersOfOneIP(t *testing.T) {
	ip := netip.MustParseAddr("2.2.2.2")
	cases := []struct {
		name   string
		remove []string
		// owner of the entry after each removal; empty means the entry is gone
		owners []string
	}{
		{"middle, owner, last", []string{"b", "c", "a"}, []string{"c", "a", ""}},
		{"oldest, middle, owner", []string{"a", "b", "c"}, []string{"c", "c", ""}},
		{"owner, then newest remaining", []string{"c", "b", "a"}, []string{"b", "a", ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			test.SetForTest(t, &pconstants.HostNetNSPath, pconstants.SelfNetNSPath)

			pods := map[string]*corev1.Pod{}
			addrs := &statefulAddrSet{entries: map[netip.Addr]string{}}
			dp := getFakeDPWithAddressSet(&fakeServer{}, fake.NewClientset(), addrs)
			for _, name := range []string{"a", "b", "c"} {
				pod := buildConvincingPod(false)
				pod.Name, pod.UID = name, types.UID(name+"-uid")
				pods[name] = pod
				_, err := dp.addPodToHostAddrSet(pod, []netip.Addr{ip})
				assert.NoError(t, err)
			}
			assert.Equal(t, addrs.entries[ip], "c-uid")

			for i, name := range tc.remove {
				assert.NoError(t, dp.removePodFromHostAddrSet(pods[name]))
				want := ""
				if tc.owners[i] != "" {
					want = tc.owners[i] + "-uid"
				}
				assert.Equal(t, addrs.entries[ip], want)
			}
		})
	}
}

func TestMeshDataplaneRemovePodRetriesRestoringSharedIPs(t *testing.T) {
	test.SetForTest(t, &pconstants.HostNetNSPath, pconstants.SelfNetNSPath)

	older := buildConvincingPod(false)
	older.Name, older.UID = "older", "older-uid"
	newer := buildConvincingPod(false)
	newer.Name, newer.UID = "newer", "newer-uid"

	addrs := &statefulAddrSet{entries: map[netip.Addr]string{}}
	dp := getFakeDPWithAddressSet(&fakeServer{}, fake.NewClientset(), addrs)

	sharedIPs := []netip.Addr{netip.MustParseAddr("2.2.2.2"), netip.MustParseAddr("3.3.3.3")}
	_, err := dp.addPodToHostAddrSet(older, sharedIPs)
	assert.NoError(t, err)
	_, err = dp.addPodToHostAddrSet(newer, sharedIPs)
	assert.NoError(t, err)

	addrs.failAdds = 1
	assert.Error(t, dp.removePodFromHostAddrSet(newer))
	assert.NoError(t, dp.removePodFromHostAddrSet(newer))

	// the surviving pod's entries are never removed, even briefly
	assert.Equal(t, len(addrs.cleared), 0)
	for _, ip := range sharedIPs {
		assert.Equal(t, addrs.entries[ip], "older-uid")
	}
}
