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

package model

import (
	"fmt"
	"math/rand"
	"net/netip"
	"testing"

	"github.com/cespare/xxhash/v2"

	meshconfig "istio.io/api/mesh/v1alpha1"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/mesh/meshwatcher"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/util/sets"
)

const (
	testV4ClusterIP = "10.96.0.50"
	testV6ClusterIP = "fd00:10:96::50"
)

// remoteService returns a Kubernetes Service in namespace "ns" that only exists in the given clusters. Its
// DefaultAddress is the first address of the first cluster, as it is for a merged Service.
func remoteService(name string, vips ...[]string) *Service {
	s := &Service{
		Hostname:   host.Name(name + ".ns.svc.cluster.local"),
		Attributes: ServiceAttributes{Name: name, Namespace: "ns"},
	}
	if len(vips) > 0 {
		s.ClusterVIPs.Addresses = map[cluster.ID][]string{}
		s.DefaultAddress = vips[0][0]
	}
	for i, addresses := range vips {
		s.ClusterVIPs.Addresses[cluster.ID(fmt.Sprintf("remote-%d", i))] = addresses
	}
	return s
}

func enableCrossFamilyAddresses(t test.Failer, v4Prefix, v6Prefix string) {
	test.SetForTest(t, &features.EnableCrossFamilyServiceAddress, true)
	test.SetForTest(t, &features.CrossFamilyServiceAddressIPv4Prefix, v4Prefix)
	test.SetForTest(t, &features.CrossFamilyServiceAddressIPv6Prefix, v6Prefix)
}

// standIns runs the allocator over a copy of the list and returns the stand-in address of each Service by name.
func standIns(services ...*Service) map[string]string {
	list := append([]*Service{}, services...)
	allocateCrossFamilyAddresses(list)
	out := make(map[string]string, len(list))
	for _, s := range list {
		out[s.Attributes.Name] = s.CrossFamilyAddress
	}
	return out
}

// homeAddress is the address a Service gets when nothing else wants it.
func homeAddress(t test.Failer, prefix string, s *Service) string {
	t.Helper()
	addr, ok := newCrossFamilyAddressAllocator(netip.MustParsePrefix(prefix)).allocate(s.Key())
	if !ok {
		t.Fatalf("no home address for %s in %s", s.Key(), prefix)
	}
	return addr.String()
}

// collidingServices returns n Services that only have IPv6 ClusterIPs and whose home address in prefix is the
// same, ordered by key.
func collidingServices(t test.Failer, prefix string, n int) []*Service {
	t.Helper()
	p := netip.MustParsePrefix(prefix)
	size := uint64(1) << (p.Addr().BitLen() - p.Bits())
	byHome := map[uint64][]*Service{}
	for i := 0; i < 10000; i++ {
		s := remoteService(fmt.Sprintf("svc-%05d", i), []string{testV6ClusterIP})
		home := xxhash.Sum64String(s.Key()) % size
		byHome[home] = append(byHome[home], s)
		// Stay away from the ends of the prefix so that the test does not depend on wrap-around.
		if len(byHome[home]) == n && home > 0 && home+uint64(n) < size {
			return byHome[home]
		}
	}
	t.Fatalf("could not find %d colliding Services in %s", n, prefix)
	return nil
}

func TestAllocateCrossFamilyAddresses(t *testing.T) {
	const v4Prefix, v6Prefix = "244.0.0.0/6", "2001:2:0:f0f1::/64"

	t.Run("disabled by default", func(t *testing.T) {
		assert.Equal(t, features.EnableCrossFamilyServiceAddress, false)
		svc := remoteService("v6-only", []string{testV6ClusterIP})
		list := []*Service{svc}
		allocateCrossFamilyAddresses(list)
		assert.Equal(t, list[0] == svc, true)
		assert.Equal(t, svc.CrossFamilyAddress, "")
	})

	t.Run("which Services get a stand-in", func(t *testing.T) {
		enableCrossFamilyAddresses(t, v4Prefix, v6Prefix)
		v6Only := remoteService("v6-only", []string{testV6ClusterIP})
		v4Only := remoteService("v4-only", []string{testV4ClusterIP})
		v6InTwoClusters := remoteService("v6-twice", []string{testV6ClusterIP}, []string{"fd00:20:96::50"})
		dualStack := remoteService("dual-stack", []string{testV4ClusterIP, testV6ClusterIP})
		// IPv4 in one cluster and IPv6 in another: every proxy has a real address to use.
		bothFamilies := remoteService("both-families", []string{testV6ClusterIP}, []string{testV4ClusterIP})
		headless := remoteService("headless", []string{constants.UnspecifiedIP})
		headlessV6 := remoteService("headless-v6", []string{constants.UnspecifiedIPv6})
		// A ServiceEntry: it has no ClusterVIPs, and its address is used whatever the proxy's IP family.
		serviceEntry := &Service{
			Hostname:       "example.com",
			DefaultAddress: testV6ClusterIP,
			Attributes:     ServiceAttributes{Name: "service-entry", Namespace: "ns"},
		}
		autoAllocated := &Service{
			Hostname:                 "auto.example.com",
			DefaultAddress:           constants.UnspecifiedIP,
			AutoAllocatedIPv4Address: "240.240.0.1",
			AutoAllocatedIPv6Address: "2001:2::1",
			Attributes:               ServiceAttributes{Name: "auto-allocated", Namespace: "ns"},
		}
		all := []*Service{v6Only, v4Only, v6InTwoClusters, dualStack, bothFamilies, headless, headlessV6, serviceEntry, autoAllocated}
		list := append([]*Service{}, all...)
		allocateCrossFamilyAddresses(list)

		for i, s := range list {
			name := s.Attributes.Name
			standIn := s.CrossFamilyAddress
			switch name {
			case "v6-only", "v6-twice":
				if addr, err := netip.ParseAddr(standIn); err != nil || !netip.MustParsePrefix(v4Prefix).Contains(addr) {
					t.Errorf("%s: expected a stand-in in %s, got %q", name, v4Prefix, standIn)
				}
				assert.Equal(t, standIn, homeAddress(t, v4Prefix, s))
			case "v4-only":
				if addr, err := netip.ParseAddr(standIn); err != nil || !netip.MustParsePrefix(v6Prefix).Contains(addr) {
					t.Errorf("%s: expected a stand-in in %s, got %q", name, v6Prefix, standIn)
				}
				assert.Equal(t, standIn, homeAddress(t, v6Prefix, s))
			default:
				if standIn != "" {
					t.Errorf("%s: expected no stand-in, got %q", name, standIn)
				}
				// Services that need nothing are passed through as they are.
				if s != all[i] {
					t.Errorf("%s: Service was copied although it did not change", name)
				}
			}
		}

		// Services are shared with the registries, so the originals must stay as they were.
		for _, s := range all {
			if s.CrossFamilyAddress != "" {
				t.Errorf("%s: the Service passed in was modified", s.Attributes.Name)
			}
		}
		assert.Equal(t, list[0].CrossFamilyAddress != list[2].CrossFamilyAddress, true)
	})

	t.Run("does not depend on the order of the Service list", func(t *testing.T) {
		// A small prefix, so that many Services do not get their home address.
		enableCrossFamilyAddresses(t, "10.255.8.0/24", "fd00:ffff::/120")
		var services []*Service
		for i := 0; i < 100; i++ {
			services = append(services,
				remoteService(fmt.Sprintf("v6-%d", i), []string{testV6ClusterIP}),
				remoteService(fmt.Sprintf("v4-%d", i), []string{testV4ClusterIP}))
		}
		want := standIns(services...)
		seen := map[string]string{}
		for name, standIn := range want {
			if standIn == "" {
				t.Fatalf("%s got no stand-in", name)
			}
			if other, f := seen[standIn]; f {
				t.Fatalf("%s and %s share stand-in %s", name, other, standIn)
			}
			seen[standIn] = name
		}
		// nolint: gosec
		// Test only code
		r := rand.New(rand.NewSource(1))
		for i := 0; i < 5; i++ {
			r.Shuffle(len(services), func(a, b int) { services[a], services[b] = services[b], services[a] })
			assert.Equal(t, standIns(services...), want)
		}
	})

	t.Run("a taken home address moves the Service to the next free one", func(t *testing.T) {
		const prefix = "10.255.8.0/24"
		enableCrossFamilyAddresses(t, prefix, "")
		svcs := collidingServices(t, prefix, 3)
		first, second, third := svcs[0], svcs[1], svcs[2]
		home := netip.MustParseAddr(homeAddress(t, prefix, first))
		assert.Equal(t, homeAddress(t, prefix, second), home.String())
		next := home.Next()
		afterNext := next.Next()

		// The Service with the lowest key keeps the home address, whatever the order of the list.
		assert.Equal(t, standIns(third, second, first), map[string]string{
			first.Attributes.Name:  home.String(),
			second.Attributes.Name: next.String(),
			third.Attributes.Name:  afterNext.String(),
		})
		// Without the Service that held it, the next one in line gets the home address.
		assert.Equal(t, standIns(third, second), map[string]string{
			second.Attributes.Name: home.String(),
			third.Attributes.Name:  next.String(),
		})
		assert.Equal(t, standIns(third), map[string]string{third.Attributes.Name: home.String()})
	})

	t.Run("a full prefix leaves the remaining Services without a stand-in", func(t *testing.T) {
		// 10.255.8.4 to 10.255.8.7.
		enableCrossFamilyAddresses(t, "10.255.8.4/30", "")
		var services []*Service
		for i := 0; i < 6; i++ {
			services = append(services, remoteService(fmt.Sprintf("svc-%d", i), []string{testV6ClusterIP}))
		}
		got := standIns(services...)
		used := map[string]struct{}{}
		without := 0
		for _, standIn := range got {
			if standIn == "" {
				without++
				continue
			}
			used[standIn] = struct{}{}
		}
		assert.Equal(t, len(used), 4)
		assert.Equal(t, without, 2)
		// The Services that come first by key are the ones that are served.
		for i := 0; i < 4; i++ {
			if got[fmt.Sprintf("svc-%d", i)] == "" {
				t.Errorf("svc-%d should have a stand-in", i)
			}
		}
	})

	t.Run("every address in the prefix can be handed out", func(t *testing.T) {
		enableCrossFamilyAddresses(t, "10.255.8.0/32", "fd00:ffff::/128")
		v6Only := remoteService("v6-only", []string{testV6ClusterIP})
		v4Only := remoteService("v4-only", []string{testV4ClusterIP})
		assert.Equal(t, standIns(v6Only, v4Only), map[string]string{"v6-only": "10.255.8.0", "v4-only": "fd00:ffff::"})
	})

	t.Run("prefix settings", func(t *testing.T) {
		v6Only := remoteService("v6-only", []string{testV6ClusterIP})
		v4Only := remoteService("v4-only", []string{testV4ClusterIP})
		cases := []struct {
			name               string
			v4Prefix, v6Prefix string
			wantV4, wantV6     bool
			wantErr            bool
		}{
			{name: "defaults", v4Prefix: v4Prefix, v6Prefix: v6Prefix, wantV4: true, wantV6: true},
			{name: "host bits set", v4Prefix: "244.1.2.3/6", v6Prefix: "2001:2:0:f0f1::1/64", wantV4: true, wantV6: true},
			{name: "empty disables a family", v4Prefix: "", v6Prefix: v6Prefix, wantV6: true},
			{name: "both empty", v4Prefix: "", v6Prefix: ""},
			// An invalid setting stops istiod from starting, see ValidateCrossFamilyAddressPrefixes.
			{name: "not a prefix", v4Prefix: "244.0.0.0", v6Prefix: v6Prefix, wantErr: true},
			{name: "wrong family", v4Prefix: v4Prefix, v6Prefix: v4Prefix, wantErr: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				enableCrossFamilyAddresses(t, tc.v4Prefix, tc.v6Prefix)
				assert.Equal(t, ValidateCrossFamilyAddressPrefixes() != nil, tc.wantErr)
				got := standIns(v6Only, v4Only)
				assert.Equal(t, got["v6-only"] != "", tc.wantV4)
				assert.Equal(t, got["v4-only"] != "", tc.wantV6)
			})
		}
	})
}

func TestCrossFamilyAddressAllocator(t *testing.T) {
	inPrefix := func(t *testing.T, prefix string, key string) netip.Addr {
		t.Helper()
		p := netip.MustParsePrefix(prefix)
		addr, ok := newCrossFamilyAddressAllocator(p).allocate(key)
		if !ok || !p.Contains(addr) {
			t.Fatalf("expected an address in %s, got %v (ok=%v)", prefix, addr, ok)
		}
		return addr
	}

	t.Run("stays inside the prefix", func(t *testing.T) {
		for _, prefix := range []string{
			"244.0.0.0/6", "10.0.0.0/8", "10.255.8.16/28", "0.0.0.0/0",
			"2001:2:0:f0f1::/64", "2001:2::/48", "fd00::/8", "fd00:ffff::/112", "::/0",
		} {
			for i := 0; i < 200; i++ {
				inPrefix(t, prefix, fmt.Sprintf("ns/svc-%d", i))
			}
		}
	})

	t.Run("is a function of the key", func(t *testing.T) {
		a := inPrefix(t, "244.0.0.0/6", "ns/a.ns.svc.cluster.local")
		assert.Equal(t, inPrefix(t, "244.0.0.0/6", "ns/a.ns.svc.cluster.local") == a, true)
		assert.Equal(t, inPrefix(t, "244.0.0.0/6", "ns/b.ns.svc.cluster.local") != a, true)
	})

	t.Run("wraps around at the end of the prefix", func(t *testing.T) {
		// 10.255.8.16 to 10.255.8.19, all in use except the first.
		p := netip.MustParsePrefix("10.255.8.16/30")
		for i := 0; i < 50; i++ {
			a := newCrossFamilyAddressAllocator(p)
			a.used.InsertAll(1, 2, 3)
			addr, ok := a.allocate(fmt.Sprintf("ns/svc-%d", i))
			assert.Equal(t, ok, true)
			assert.Equal(t, addr.String(), "10.255.8.16")
			_, ok = a.allocate("ns/one-too-many")
			assert.Equal(t, ok, false)
		}
	})

	t.Run("never hands out an address twice", func(t *testing.T) {
		for _, prefix := range []string{"10.255.0.0/22", "fd00:ffff::/118"} {
			p := netip.MustParsePrefix(prefix)
			a := newCrossFamilyAddressAllocator(p)
			seen := sets.New[netip.Addr]()
			// 1024 addresses: the last allocations have to search almost the whole prefix.
			for i := 0; i < 1024; i++ {
				addr, ok := a.allocate(fmt.Sprintf("ns/svc-%d", i))
				if !ok || !p.Contains(addr) {
					t.Fatalf("%s: allocation %d failed: %v", prefix, i, addr)
				}
				if seen.InsertContains(addr) {
					t.Fatalf("%s: %v handed out twice", prefix, addr)
				}
			}
			if _, ok := a.allocate("ns/one-too-many"); ok {
				t.Fatalf("%s: allocated from a full prefix", prefix)
			}
		}
	})
}

func TestCrossFamilyAddressForProxy(t *testing.T) {
	const v4StandIn, v6StandIn = "244.1.2.3", "2001:2:0:f0f1::1234"
	v6Only := remoteService("v6-only", []string{testV6ClusterIP})
	v6Only.CrossFamilyAddress = v4StandIn
	v4Only := remoteService("v4-only", []string{testV4ClusterIP})
	v4Only.CrossFamilyAddress = v6StandIn

	cases := []struct {
		name        string
		service     *Service
		ipMode      IPMode
		clusterID   cluster.ID
		disabled    bool
		noDNS       bool
		wantAll     []string
		wantAddress string
	}{
		{
			name:        "IPv4 proxy, IPv6 Service",
			service:     v6Only,
			ipMode:      IPv4,
			wantAll:     []string{v4StandIn},
			wantAddress: v4StandIn,
		},
		{
			name:        "IPv6 proxy, IPv4 Service",
			service:     v4Only,
			ipMode:      IPv6,
			wantAll:     []string{v6StandIn},
			wantAddress: v6StandIn,
		},
		{
			name:        "proxy in the same family uses the real ClusterIP",
			service:     v6Only,
			ipMode:      IPv6,
			wantAll:     []string{testV6ClusterIP},
			wantAddress: testV6ClusterIP,
		},
		{
			name:        "dual-stack proxy uses the real ClusterIP",
			service:     v6Only,
			ipMode:      Dual,
			wantAll:     []string{testV6ClusterIP},
			wantAddress: testV6ClusterIP,
		},
		{
			// Without DNS capture the application could never learn the stand-in.
			name:        "no DNS capture",
			service:     v6Only,
			ipMode:      IPv4,
			noDNS:       true,
			wantAll:     nil,
			wantAddress: testV6ClusterIP,
		},
		{
			name:        "feature disabled",
			service:     v6Only,
			ipMode:      IPv4,
			disabled:    true,
			wantAll:     nil,
			wantAddress: testV6ClusterIP,
		},
		{
			name: "Service without a stand-in",
			service: func() *Service {
				s := v6Only.ShallowCopy()
				s.CrossFamilyAddress = ""
				return s
			}(),
			ipMode:      IPv4,
			wantAll:     nil,
			wantAddress: testV6ClusterIP,
		},
		{
			// The stand-in is for proxies whose own cluster does not have the Service.
			name: "ClusterIP in the proxy's own cluster wins",
			service: func() *Service {
				s := v6Only.DeepCopy()
				s.ClusterVIPs.Addresses["local"] = []string{"10.1.0.7"}
				return s
			}(),
			ipMode:      IPv4,
			clusterID:   "local",
			wantAll:     []string{"10.1.0.7"},
			wantAddress: "10.1.0.7",
		},
		{
			// The DefaultAddress is only one of the remote ClusterIPs. Another cluster, or the other address
			// of a dual-stack Service, may have what the proxy needs.
			name: "real ClusterIP from another cluster is preferred over a stand-in",
			service: func() *Service {
				s := remoteService("mixed", []string{testV6ClusterIP}, []string{"10.2.0.9"}, []string{"10.3.0.9"})
				s.CrossFamilyAddress = v4StandIn
				return s
			}(),
			ipMode:      IPv4,
			wantAll:     []string{"10.2.0.9"},
			wantAddress: "10.2.0.9",
		},
		{
			name:        "second address of a dual-stack remote Service",
			service:     remoteService("dual", []string{testV4ClusterIP, testV6ClusterIP}),
			ipMode:      IPv6,
			noDNS:       true,
			wantAll:     []string{testV6ClusterIP},
			wantAddress: testV6ClusterIP,
		},
		{
			name: "headless Service is left alone",
			service: func() *Service {
				s := remoteService("headless", []string{constants.UnspecifiedIP}, []string{testV6ClusterIP})
				s.CrossFamilyAddress = v6StandIn
				return s
			}(),
			ipMode:      IPv6,
			wantAll:     nil,
			wantAddress: constants.UnspecifiedIP,
		},
		{
			// A ServiceEntry address is used as it is, whatever its family.
			name:        "ServiceEntry with an address",
			service:     &Service{Hostname: "example.com", DefaultAddress: testV6ClusterIP, CrossFamilyAddress: v4StandIn},
			ipMode:      IPv4,
			wantAll:     []string{testV6ClusterIP},
			wantAddress: testV6ClusterIP,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			test.SetForTest(t, &features.EnableCrossFamilyServiceAddress, !tc.disabled)
			clusterID := tc.clusterID
			if clusterID == "" {
				clusterID = "local"
			}
			proxy := &Proxy{
				Type:     SidecarProxy,
				ipMode:   tc.ipMode,
				Metadata: &NodeMetadata{ClusterID: clusterID, DNSCapture: StringBool(!tc.noDNS)},
			}
			assert.Equal(t, tc.service.GetAllAddressesForProxy(proxy), tc.wantAll)
			assert.Equal(t, tc.service.GetAddressForProxy(proxy), tc.wantAddress)
			assert.Equal(t, tc.service.GetExtraAddressesForProxy(proxy), nil)
		})
	}

	t.Run("nil proxy", func(t *testing.T) {
		test.SetForTest(t, &features.EnableCrossFamilyServiceAddress, true)
		assert.Equal(t, v6Only.crossFamilyFallbackForProxy(nil), "")
	})
}

// TestCrossFamilyAddressNeedsAutoallocation verifies that DNS capture alone does not give a proxy a stand-in:
// its DNS only hands out addresses that istiod allocated when address auto-allocation is on, either in
// istiod (PILOT_ENABLE_IP_AUTOALLOCATE) or on the proxy (ISTIO_META_DNS_AUTO_ALLOCATE).
func TestCrossFamilyAddressNeedsAutoallocation(t *testing.T) {
	const standIn = "244.1.2.3"
	v6Only := remoteService("v6-only", []string{testV6ClusterIP})
	v6Only.CrossFamilyAddress = standIn

	cases := []struct {
		name               string
		istiodAutoallocate bool
		proxyAutoallocate  bool
		wantAll            []string
		wantAddress        string
	}{
		{name: "istiod", istiodAutoallocate: true, wantAll: []string{standIn}, wantAddress: standIn},
		{name: "proxy", proxyAutoallocate: true, wantAll: []string{standIn}, wantAddress: standIn},
		{name: "neither", wantAll: nil, wantAddress: testV6ClusterIP},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			test.SetForTest(t, &features.EnableCrossFamilyServiceAddress, true)
			test.SetForTest(t, &features.EnableIPAutoallocate, tc.istiodAutoallocate)
			proxy := &Proxy{
				Type:   SidecarProxy,
				ipMode: IPv4,
				Metadata: &NodeMetadata{
					ClusterID:       "local",
					DNSCapture:      true,
					DNSAutoAllocate: StringBool(tc.proxyAutoallocate),
				},
			}
			assert.Equal(t, v6Only.GetAllAddressesForProxy(proxy), tc.wantAll)
			assert.Equal(t, v6Only.GetAddressForProxy(proxy), tc.wantAddress)
		})
	}
}

func TestCrossFamilyAddressInPushContext(t *testing.T) {
	const v4Prefix = "244.0.0.0/6"
	v6Only := remoteService("v6-only", []string{testV6ClusterIP})
	local := &Service{
		Hostname:       "local.ns.svc.cluster.local",
		DefaultAddress: "10.1.0.7",
		ClusterVIPs:    AddressMap{Addresses: map[cluster.ID][]string{"local": {"10.1.0.7"}}},
		Attributes:     ServiceAttributes{Name: "local", Namespace: "ns"},
	}
	want := homeAddress(t, v4Prefix, v6Only)

	build := func() *PushContext {
		env := NewEnvironment()
		env.Watcher = meshwatcher.NewTestWatcher(&meshconfig.MeshConfig{RootNamespace: "istio-system"})
		env.ServiceDiscovery = &localServiceDiscovery{services: []*Service{local, v6Only}}
		ps := NewPushContext()
		ps.Mesh = env.Mesh()
		ps.initDefaultExportMaps()
		ps.initServiceRegistry(env, nil)
		return ps
	}
	lookup := func(ps *PushContext, s *Service) *Service {
		return ps.ServiceIndex.HostnameAndNamespace[s.Hostname][s.Attributes.Namespace]
	}
	proxy := &Proxy{
		Type:            SidecarProxy,
		ipMode:          IPv4,
		ConfigNamespace: "ns",
		Metadata:        &NodeMetadata{ClusterID: "local", DNSCapture: true},
	}

	t.Run("enabled", func(t *testing.T) {
		enableCrossFamilyAddresses(t, v4Prefix, "")
		ps := build()
		got := lookup(ps, v6Only)
		assert.Equal(t, got.CrossFamilyAddress, want)
		assert.Equal(t, got.GetAllAddressesForProxy(proxy), []string{want})
		assert.Equal(t, got.GetAddressForProxy(proxy), want)
		// Every view of the Service in the push context carries the stand-in.
		for _, s := range ps.servicesExportedToNamespace("ns") {
			if s.Hostname == v6Only.Hostname {
				assert.Equal(t, s.CrossFamilyAddress, want)
			}
		}
		// The registry's Service is shared and must not change.
		assert.Equal(t, v6Only.CrossFamilyAddress, "")
		assert.Equal(t, got != v6Only, true)
		assert.Equal(t, lookup(ps, local) == local, true)
		assert.Equal(t, lookup(ps, local).GetAllAddressesForProxy(proxy), []string{"10.1.0.7"})
	})

	t.Run("disabled", func(t *testing.T) {
		ps := build()
		got := lookup(ps, v6Only)
		assert.Equal(t, got == v6Only, true)
		assert.Equal(t, got.CrossFamilyAddress, "")
		assert.Equal(t, got.GetAllAddressesForProxy(proxy), nil)
	})
}

func TestMarkCrossFamilyAddressChanges(t *testing.T) {
	const prefix = "10.255.8.0/24"
	svcs := collidingServices(t, prefix, 3)
	first, second, third := svcs[0], svcs[1], svcs[2]
	// A Service that gets a stand-in the others never touch: at the far end of the prefix from theirs.
	var bystander *Service
	home := netip.MustParseAddr(homeAddress(t, prefix, first)).As4()[3]
	for i := 0; bystander == nil; i++ {
		s := remoteService(fmt.Sprintf("bystander-%d", i), []string{testV6ClusterIP})
		if d := int(netip.MustParseAddr(homeAddress(t, prefix, s)).As4()[3]) - int(home); d < -64 || d > 64 {
			bystander = s
		}
	}
	unchanged := &Service{
		Hostname:       "local.ns.svc.cluster.local",
		DefaultAddress: "10.1.0.7",
		ClusterVIPs:    AddressMap{Addresses: map[cluster.ID][]string{"local": {"10.1.0.7"}}},
		Attributes:     ServiceAttributes{Name: "local", Namespace: "ns"},
	}

	index := func(services ...*Service) map[host.Name]map[string]*Service {
		list := append([]*Service{}, services...)
		allocateCrossFamilyAddresses(list)
		out := map[host.Name]map[string]*Service{}
		for _, s := range list {
			out[s.Hostname] = map[string]*Service{s.Attributes.Namespace: s}
		}
		return out
	}
	key := func(s *Service) ConfigKey {
		return ConfigKey{Kind: kind.ServiceEntry, Name: string(s.Hostname), Namespace: s.Attributes.Namespace}
	}

	t.Run("a Service that takes another's address", func(t *testing.T) {
		enableCrossFamilyAddresses(t, prefix, "")
		before := index(second, third, bystander, unchanged)
		after := index(first, second, third, bystander, unchanged)
		// Only the new Service is reported by the registry.
		updated := sets.New(key(first))
		markCrossFamilyAddressChanges(before, after, updated)
		assert.Equal(t, updated, sets.New(key(first), key(second), key(third)))
	})

	t.Run("a Service that frees another's address", func(t *testing.T) {
		enableCrossFamilyAddresses(t, prefix, "")
		before := index(first, second, third, bystander, unchanged)
		after := index(second, third, bystander, unchanged)
		updated := sets.New(key(first))
		markCrossFamilyAddressChanges(before, after, updated)
		assert.Equal(t, updated, sets.New(key(first), key(second), key(third)))
	})

	t.Run("nothing moved", func(t *testing.T) {
		enableCrossFamilyAddresses(t, prefix, "")
		before := index(first, bystander)
		after := index(first, bystander, unchanged)
		updated := sets.New(key(unchanged))
		markCrossFamilyAddressChanges(before, after, updated)
		assert.Equal(t, updated, sets.New(key(unchanged)))
	})

	t.Run("disabled", func(t *testing.T) {
		enableCrossFamilyAddresses(t, prefix, "")
		before := index(second, third)
		after := index(first, second, third)
		test.SetForTest(t, &features.EnableCrossFamilyServiceAddress, false)
		updated := sets.New(key(first))
		markCrossFamilyAddressChanges(before, after, updated)
		assert.Equal(t, updated, sets.New(key(first)))
		// A full push has no set to add to.
		markCrossFamilyAddressChanges(before, after, nil)
	})
}

// TestCrossFamilyAddressChangeInPushContext verifies that an incremental push reports a Service whose stand-in
// moved, even though the registry only reported the Service that took its address.
func TestCrossFamilyAddressChangeInPushContext(t *testing.T) {
	enableCrossFamilyAddresses(t, "10.255.8.1/32", "")
	// The prefix has a single address: the Service that comes first by key gets it.
	holder := remoteService("b-holder", []string{testV6ClusterIP})
	taker := remoteService("a-taker", []string{"fd00:10:96::51"})

	env := NewEnvironment()
	env.Watcher = meshwatcher.NewTestWatcher(&meshconfig.MeshConfig{RootNamespace: "istio-system"})
	store := NewFakeStore()
	env.ConfigStore = store
	env.VirtualServiceController = NewVirtualServiceController(store, VSControllerOptions{KrtDebugger: krt.GlobalDebugHandler}, env.Watcher)
	stop := test.NewStop(t)
	go store.Run(stop)
	go env.VirtualServiceController.Run(stop)
	kube.WaitForCacheSync("test", stop, store.HasSynced, env.VirtualServiceController.HasSynced)
	discovery := &localServiceDiscovery{services: []*Service{holder}}
	env.ServiceDiscovery = discovery
	env.Init()

	lookup := func(ps *PushContext, s *Service) *Service {
		return ps.ServiceIndex.HostnameAndNamespace[s.Hostname][s.Attributes.Namespace]
	}
	key := func(s *Service) ConfigKey {
		return ConfigKey{Kind: kind.ServiceEntry, Name: string(s.Hostname), Namespace: s.Attributes.Namespace}
	}

	old := NewPushContext()
	old.InitContext(env, nil, nil)
	assert.Equal(t, lookup(old, holder).CrossFamilyAddress, "10.255.8.1")

	// Another Service turns up and takes the address. Only that Service is reported by the registry.
	discovery.services = []*Service{holder, taker}
	req := &PushRequest{ConfigsUpdated: sets.New(key(taker))}
	push := NewPushContext()
	push.InitContext(env, old, req)

	assert.Equal(t, lookup(push, taker).CrossFamilyAddress, "10.255.8.1")
	assert.Equal(t, lookup(push, holder).CrossFamilyAddress, "")
	// The Service that lost its stand-in is refreshed too, so that no proxy or cache keeps the old address.
	assert.Equal(t, req.ConfigsUpdated, sets.New(key(taker), key(holder)))
}

func TestCrossFamilyAddressServiceEquals(t *testing.T) {
	a := remoteService("v6-only", []string{testV6ClusterIP})
	b := a.DeepCopy()
	assert.Equal(t, a.Equals(b), true)
	b.CrossFamilyAddress = "244.1.2.3"
	assert.Equal(t, a.Equals(b), false)
	assert.Equal(t, b.DeepCopy().CrossFamilyAddress, "244.1.2.3")
	assert.Equal(t, b.ShallowCopy().CrossFamilyAddress, "244.1.2.3")
}
