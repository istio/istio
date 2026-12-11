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
	"encoding/binary"
	"fmt"
	"net/netip"
	"strings"

	"github.com/cespare/xxhash/v2"

	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config/constants"
	"istio.io/istio/pkg/config/host"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/util/sets"
)

// Cross-family stand-in addresses
//
// A single-stack proxy can only use a Service VIP in its own IP family. In a mesh that mixes IPv4 and IPv6
// clusters, a Kubernetes Service that only exists in clusters of the other family has no address the proxy
// can use: it drops out of the proxy's DNS name table and gets no usable TCP listener.
//
// When PILOT_ENABLE_CROSS_FAMILY_SERVICE_ADDRESS is set, such a proxy is first given a real ClusterIP of its
// own family from another cluster, if the Service has one (see crossFamilyFallbackForProxy). Failing that, the
// Service gets a stand-in address in the family it is missing. Like an auto-allocated ServiceEntry address,
// the stand-in never leaves the pod: the proxy's DNS hands it to the application, and traffic to it is
// matched to the Service's listener. It is therefore only used by proxies that consume auto-allocated
// addresses (see nodeUsesAutoallocatedIPs).
//
// Stand-ins are not stored. Each istiod works them out whenever its Service list changes: a Service hashes
// to a home address in the configured prefix, and if that is taken, the next free address is used. Services
// are placed in order of their key, so istiods that see the same Services arrive at the same addresses.
// A Service whose home address is wanted by another can therefore move when the set of Services changes;
// markCrossFamilyAddressChanges reports it as updated when that happens.

// allocateCrossFamilyAddresses sets CrossFamilyAddress on every Service that needs a stand-in address. A
// Service that is given one is replaced in the slice by a copy, since Services are shared with the registries.
func allocateCrossFamilyAddresses(services []*Service) {
	if !features.EnableCrossFamilyServiceAddress {
		return
	}
	v4Prefix, v6Prefix, err := crossFamilyAddressPrefixes()
	if err != nil {
		return
	}

	type candidate struct {
		index int
		key   string
		ipv4  bool
	}
	var candidates []candidate
	for i, s := range services {
		if !hasClusterIP(s) {
			continue
		}
		hasV4, hasV6 := serviceIPFamilies(s)
		switch {
		case hasV6 && !hasV4 && v4Prefix.IsValid():
			candidates = append(candidates, candidate{index: i, key: s.Key(), ipv4: true})
		case hasV4 && !hasV6 && v6Prefix.IsValid():
			candidates = append(candidates, candidate{index: i, key: s.Key(), ipv4: false})
		}
	}
	if len(candidates) == 0 {
		return
	}

	// The order decides who keeps their home address when two Services want the same one, so it must not
	// depend on anything that can differ between istiods, such as the order of the Service list.
	slices.SortStableFunc(candidates, func(a, b candidate) int {
		return strings.Compare(a.key, b.key)
	})

	// A candidate's family always has a valid prefix, so the allocator it needs is never nil.
	var v4Allocator, v6Allocator *crossFamilyAddressAllocator
	if v4Prefix.IsValid() {
		v4Allocator = newCrossFamilyAddressAllocator(v4Prefix)
	}
	if v6Prefix.IsValid() {
		v6Allocator = newCrossFamilyAddressAllocator(v6Prefix)
	}

	unallocated := 0
	for _, c := range candidates {
		allocator := v6Allocator
		if c.ipv4 {
			allocator = v4Allocator
		}
		addr, ok := allocator.allocate(c.key)
		if !ok {
			unallocated++
			continue
		}
		cpy := services[c.index].ShallowCopy()
		cpy.CrossFamilyAddress = addr.String()
		services[c.index] = cpy
	}
	if unallocated > 0 {
		log.Warnf("cross-family address: no free address for %d of %d Services; "+
			"PILOT_CROSS_FAMILY_SERVICE_ADDRESS_IPV4_PREFIX (%v) or PILOT_CROSS_FAMILY_SERVICE_ADDRESS_IPV6_PREFIX (%v) is too small",
			unallocated, len(candidates), v4Prefix, v6Prefix)
	}
}

// markCrossFamilyAddressChanges adds every Service whose stand-in address differs between two service indexes to
// configsUpdated. A stand-in can change without its Service changing, when another Service takes or frees
// its address. Proxies that use the Service, and anything cached for it, would otherwise keep the old address.
func markCrossFamilyAddressChanges(previous, current map[host.Name]map[string]*Service, configsUpdated sets.Set[ConfigKey]) {
	if !features.EnableCrossFamilyServiceAddress || configsUpdated == nil {
		return
	}
	for hostname, byNamespace := range current {
		for namespace, s := range byNamespace {
			var before string
			if old := previous[hostname][namespace]; old != nil {
				before = old.CrossFamilyAddress
			}
			if s.CrossFamilyAddress != before {
				configsUpdated.Insert(ConfigKey{Kind: kind.ServiceEntry, Name: string(hostname), Namespace: namespace})
			}
		}
	}
}

// hasClusterIP reports whether s is a Kubernetes Service with a ClusterIP. Only Kubernetes Services have
// ClusterVIPs, and 0.0.0.0 marks a headless (or ExternalName) Service, which has no address to stand in for.
func hasClusterIP(s *Service) bool {
	return s.ClusterVIPs.Len() > 0 && s.DefaultAddress != constants.UnspecifiedIP
}

// serviceIPFamilies reports which IP families a Service has a ClusterIP in, across all clusters.
func serviceIPFamilies(s *Service) (hasV4, hasV6 bool) {
	for _, addresses := range s.ClusterVIPs.GetAddresses() {
		for _, a := range addresses {
			addr, err := netip.ParseAddr(a)
			if err != nil || addr.IsUnspecified() {
				continue
			}
			hasV4 = hasV4 || addr.Is4()
			hasV6 = hasV6 || addr.Is6()
		}
	}
	return hasV4, hasV6
}

// crossFamilyAddressAllocator hands out stand-in addresses from one prefix.
type crossFamilyAddressAllocator struct {
	// base is the first address of the prefix.
	base netip.Addr
	// mask covers the host bits of the prefix, at most the low 32: plenty for a larger prefix.
	mask uint32
	// used holds the offsets from base that are taken.
	used sets.Set[uint32]
}

func newCrossFamilyAddressAllocator(prefix netip.Prefix) *crossFamilyAddressAllocator {
	hostBits := min(prefix.Addr().BitLen()-prefix.Bits(), 32)
	return &crossFamilyAddressAllocator{
		base: prefix.Masked().Addr(),
		mask: uint32(uint64(1)<<hostBits - 1),
		used: sets.New[uint32](),
	}
}

// allocate returns the first free address at or after the one key hashes to, and marks it as used. It
// returns false when the prefix has no free address left.
func (a *crossFamilyAddressAllocator) allocate(key string) (netip.Addr, bool) {
	if uint64(a.used.Len()) > uint64(a.mask) {
		return netip.Addr{}, false
	}
	offset := uint32(xxhash.Sum64String(key)) & a.mask
	for a.used.Contains(offset) {
		offset = (offset + 1) & a.mask
	}
	a.used.Insert(offset)
	return a.addressAt(offset), true
}

// addressAt returns the address offset addresses after the start of the prefix. The host bits of the
// masked base are zero, so offset can be OR-ed into them.
func (a *crossFamilyAddressAllocator) addressAt(offset uint32) netip.Addr {
	b := a.base.As16()
	binary.BigEndian.PutUint32(b[12:], binary.BigEndian.Uint32(b[12:])|offset)
	if a.base.Is4() {
		return netip.AddrFrom4([4]byte(b[12:]))
	}
	return netip.AddrFrom16(b)
}

// crossFamilyFallbackForProxy returns the address a proxy should use for a Kubernetes Service that has no
// ClusterIP the proxy can use in its own cluster, and whose DefaultAddress (the ClusterIP in some other
// cluster) is in an IP family the proxy does not support. It returns "" if there is no such address, or if
// the Service is not in that situation.
//
// A real ClusterIP of the right family from another cluster is preferred. Like a usable DefaultAddress, it
// is given to any proxy, whether or not it has DNS capture. Failing that, the Service's stand-in address is
// used if the proxy can consume one.
func (s *Service) crossFamilyFallbackForProxy(node *Proxy) string {
	if !features.EnableCrossFamilyServiceAddress || node == nil || !hasClusterIP(s) {
		return ""
	}
	supportsV4, supportsV6 := node.SupportsIPv4(), node.SupportsIPv6()
	usable := func(address string) bool {
		addr, err := netip.ParseAddr(address)
		if err != nil || addr.IsUnspecified() {
			return false
		}
		return (supportsV4 && addr.Is4()) || (supportsV6 && addr.Is6())
	}
	if usable(s.DefaultAddress) {
		return ""
	}

	// Pick from the cluster with the lowest ID so that the choice is stable.
	var best string
	var bestCluster cluster.ID
	for c, addresses := range s.ClusterVIPs.GetAddresses() {
		if best != "" && c >= bestCluster {
			continue
		}
		for _, a := range addresses {
			if usable(a) {
				best, bestCluster = a, c
				break
			}
		}
	}
	if best != "" {
		return best
	}

	if s.CrossFamilyAddress != "" && nodeUsesAutoallocatedIPs(node) && usable(s.CrossFamilyAddress) {
		return s.CrossFamilyAddress
	}
	return ""
}

// ValidateCrossFamilyAddressPrefixes checks the stand-in prefix settings, so that istiod refuses to start
// with invalid ones.
func ValidateCrossFamilyAddressPrefixes() error {
	_, _, err := crossFamilyAddressPrefixes()
	return err
}

// crossFamilyAddressPrefixes returns the prefixes stand-in addresses are taken from. An empty setting gives
// the zero Prefix, which turns stand-ins off for that IP family.
func crossFamilyAddressPrefixes() (ipv4, ipv6 netip.Prefix, err error) {
	if ipv4, err = parseCrossFamilyAddressPrefix(features.CrossFamilyServiceAddressIPv4Prefix, true); err != nil {
		return netip.Prefix{}, netip.Prefix{}, fmt.Errorf("invalid PILOT_CROSS_FAMILY_SERVICE_ADDRESS_IPV4_PREFIX: %v", err)
	}
	if ipv6, err = parseCrossFamilyAddressPrefix(features.CrossFamilyServiceAddressIPv6Prefix, false); err != nil {
		return netip.Prefix{}, netip.Prefix{}, fmt.Errorf("invalid PILOT_CROSS_FAMILY_SERVICE_ADDRESS_IPV6_PREFIX: %v", err)
	}
	return ipv4, ipv6, nil
}

func parseCrossFamilyAddressPrefix(raw string, ipv4 bool) (netip.Prefix, error) {
	if raw == "" {
		return netip.Prefix{}, nil
	}
	prefix, err := netip.ParsePrefix(raw)
	if err != nil {
		return netip.Prefix{}, err
	}
	if prefix.Addr().Is4() != ipv4 {
		return netip.Prefix{}, fmt.Errorf("%q is in the wrong IP family", raw)
	}
	return prefix.Masked(), nil
}
