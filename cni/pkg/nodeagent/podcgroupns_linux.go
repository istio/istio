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
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"path"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"unicode"

	"github.com/vishvananda/netlink"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"istio.io/istio/cni/pkg/util"
	"istio.io/istio/pkg/util/sets"
)

func GetStat(fi fs.FileInfo) (*syscall.Stat_t, error) {
	if stat, ok := fi.Sys().(*syscall.Stat_t); ok {
		return stat, nil
	}
	return nil, fmt.Errorf("unable to stat %s", fi.Name())
}

// Gets the `starttime` field from `/proc/<pid>/stat`.
// Note that this value is ticks since boot, and is not wallclock time
func GetStarttime(proc fs.FS, pidDir fs.DirEntry) (uint64, error) {
	statFile, err := proc.Open(path.Join(pidDir.Name(), "stat"))
	if err != nil {
		return 0, err
	}
	defer statFile.Close()

	data, err := io.ReadAll(statFile)
	if err != nil {
		return 0, err
	}

	lastParen := bytes.LastIndex(data, []byte(")"))
	if lastParen == -1 {
		return 0, fmt.Errorf("invalid stat format")
	}

	fields := bytes.Fields(data[lastParen+1:])
	if len(fields) < 20 {
		return 0, fmt.Errorf("not enough fields in stat")
	}

	return strconv.ParseUint(string(fields[19]), 10, 64)
}

func (p *PodNetnsProcFinder) FindNetnsForPods(pods map[types.UID]*corev1.Pod) (PodToNetns, error) {
	/*
		for each process, find its netns inode,
		if we already seen the inode, skip it
		if we haven't seen the inode, check the process cgroup and see if we
		can extract a pod uid from it.
		if we can, open the netns, and save a map of uid->netns-fd
	*/

	podUIDNetns := make(PodToNetns)
	selectedNetnsHasMultipleIface := make(map[string]bool)
	netnsObserved := sets.New[uint64]()

	entries, err := fs.ReadDir(p.proc, ".")
	if err != nil {
		return nil, err
	}

	for _, entry := range entries {
		// we can't break here because we need to close all the netns we opened
		// plus we want to return whatever we can to the user.
		res, err := p.processEntry(p.proc, netnsObserved, pods, entry)
		if err != nil {
			log.Debugf("error processing entry: %s %v", entry.Name(), err)
			continue
		}
		if res == nil {
			continue
		}

		pod := pods[res.uid]
		isKata := pod.Spec.RuntimeClassName != nil && KataRuntimeClassNames.Contains(*pod.Spec.RuntimeClassName)

		// Check if we found another procfs entry for this UID already
		// if we did, and it's older than this one, continue.
		// Otherwise replace it with the one we just found
		existingNetns, exists := podUIDNetns[string(res.uid)]
		if exists && !isKata {
			log.Warnf("found more than one netns for the same pod: %s, will use oldest process netns", res.uid)
			if existingNetns.Netns.OwnerProcStarttime() < res.netns.OwnerProcStarttime() {
				// the existing entry wins; close the netns opened for this candidate
				res.netns.Close()
				continue
			}
			// this candidate wins; close the netns of the entry it replaces
			existingNetns.Netns.Close()
		}

		if isKata {
			// Kata helper processes can share the pod cgroup while using private netns;
			// prefer the namespace with more network interfaces as that's usually the
			// pod netns
			candidateHasMultifaceIface := netnsHasMultipleInterfaces(res.netns)

			if exists {
				log.Warnf("found more than one netns for kata pod: %s", res.uid)
				existingHasMultipleIface := selectedNetnsHasMultipleIface[string(res.uid)]
				if existingHasMultipleIface != candidateHasMultifaceIface {
					if existingHasMultipleIface {
						res.netns.Close()
						continue
					}
				} else if existingNetns.Netns.OwnerProcStarttime() < res.netns.OwnerProcStarttime() {
					res.netns.Close()
					continue
				}
				existingNetns.Netns.Close()
			}
			selectedNetnsHasMultipleIface[string(res.uid)] = candidateHasMultifaceIface
		}

		workload := WorkloadInfo{
			Workload: podToWorkload(pods[res.uid]),
			Netns:    res.netns,
		}
		podUIDNetns[string(res.uid)] = workload

	}
	return podUIDNetns, nil
}

func netnsHasMultipleInterfaces(netns NetnsFd) bool {
	hasPodInterfaces := false
	if err := NetnsDo(netns, func() error {
		links, err := netlink.LinkList()
		if err != nil {
			return err
		}
		hasPodInterfaces = len(links) > 1
		return nil
	}); err != nil {
		log.Debugf("failed checking network namespace interfaces: %v", err)
	}
	return hasPodInterfaces
}

func (p *PodNetnsProcFinder) processEntry(
	proc fs.FS,
	netnsObserved sets.Set[uint64],
	pods map[types.UID]*corev1.Pod,
	entry fs.DirEntry,
) (*PodNetnsEntry, error) {
	log := log.WithLabels("PID", entry.Name())

	if !isProcess(entry) {
		return nil, nil
	}

	netnsName := path.Join(entry.Name(), "ns", "net")
	fi, err := fs.Stat(proc, netnsName)
	if err != nil {
		return nil, err
	}

	// Check the starttime of the proc in question,
	// in case there are multiple procs with different netnamespaces
	// in the same pod - we want the oldest in all cases.
	ownerProcStarttime, err := GetStarttime(proc, entry)
	if err != nil {
		return nil, err
	}

	entryNetnsStat, err := GetStat(fi)
	if err != nil {
		return nil, err
	}

	// Now that we've stat'ed the PID netns, capture it in logging context from here out
	log = log.WithLabels("PID netns inode", entryNetnsStat.Ino, "PID netns dev", entryNetnsStat.Dev)

	// It is possible (but unlikely, see https://github.com/istio/istio/issues/55139) that we may get a pod netns
	// that is == the hostnetns. This might lead to us breaking the host, so ignore everything that looks like
	// the host netns.
	if host := p.isHostNetns(entryNetnsStat.Ino, entryNetnsStat.Dev); host {
		log.Debugf("netns: ignoring host netns")
		return nil, nil
	}

	if _, ok := netnsObserved[entryNetnsStat.Ino]; ok {
		log.Debug("netns already processed. skipping")
		return nil, nil
	}

	cgroup, err := proc.Open(path.Join(entry.Name(), "cgroup"))
	if err != nil {
		return nil, nil
	}
	defer cgroup.Close()

	var cgroupData bytes.Buffer
	_, err = io.Copy(&cgroupData, cgroup)
	if err != nil {
		return nil, nil
	}

	uid, _, err := GetPodUIDAndContainerID(cgroupData)
	if err != nil {
		return nil, err
	}
	pod, desired := pods[uid]
	if !desired {
		return nil, nil
	}

	netnsFile, err := proc.Open(netnsName)
	if err != nil {
		return nil, err
	}
	fd, err := GetFd(netnsFile)
	if err != nil {
		netnsFile.Close()
		return nil, err
	}

	// The cgroup ties the process to a pod, not the netns — a foreign process may be
	// transiting another pod's netns. Accept the pairing only if the netns holds one of
	// the pod's IPs. Rejected netns are not marked observed, so the netns' rightful pod,
	// scanned later, can still claim it.
	netns := &NetnsWithFd{
		netns:              netnsFile,
		fd:                 fd,
		inode:              entryNetnsStat.Ino,
		ownerProcStarttime: ownerProcStarttime,
	}
	podIPs := util.GetPodIPsIfPresent(pod)
	if len(podIPs) == 0 {
		log.Debugf("pod %s/%s has no IPs yet; cannot verify netns ownership, not enrolling on this scan", pod.Namespace, pod.Name)
		netns.Close()
		return nil, nil
	}
	owned, err := p.netnsPodIPChecker(netns, podIPs)
	if err != nil {
		log.Warnf("could not verify netns ownership for pod %s/%s: %v", pod.Namespace, pod.Name, err)
	} else if !owned {
		log.Warnf("netns does not contain any IP of pod %s/%s; refusing the pairing, "+
			"a foreign process may be transiting another pod's netns", pod.Namespace, pod.Name)
	}
	if err != nil || !owned {
		netns.Close()
		return nil, nil
	}

	netnsObserved[entryNetnsStat.Ino] = struct{}{}
	log.Debugf("found pod to netns: %s", uid)

	return &PodNetnsEntry{uid: uid, netns: netns}, nil
}

func isProcess(entry fs.DirEntry) bool {
	// check if it is a directory
	if !entry.IsDir() {
		return false
	}

	// check if it is a number
	if strings.IndexFunc(entry.Name(), isNotNumber) != -1 {
		return false
	}
	return true
}

func GetFd(f fs.File) (uintptr, error) {
	if fdable, ok := f.(interface{ Fd() uintptr }); ok {
		return fdable.Fd(), nil
	}

	return 0, fmt.Errorf("unable to get fd")
}

/// mostly copy pasted from spire below:

// regexes listed here have to exclusively match a cgroup path
// the regexes must include two named groups "poduid" and "containerid"
// if the regex needs to exclude certain substrings, the "mustnotmatch" group can be used
// nolint: lll
var cgroupREs = []*regexp.Regexp{
	// the regex used to parse out the pod UID and container ID from a
	// cgroup name. It assumes that any ".scope" suffix has been trimmed off
	// beforehand.  CAUTION: we used to verify that the pod and container id were
	// descendants of a kubepods directory, however, as of Kubernetes 1.21, cgroups
	// namespaces are in use and therefore we can no longer discern if that is the
	// case from within SPIRE agent container (since the container itself is
	// namespaced). As such, the regex has been relaxed to simply find the pod UID
	// followed by the container ID with allowances for arbitrary punctuation, and
	// container runtime prefixes, etc.
	regexp.MustCompile(`` +
		// "pod"-prefixed Pod UID (with punctuation separated groups) followed by punctuation
		`[[:punct:]]pod(?P<poduid>[[:xdigit:]]{8}[[:punct:]]?[[:xdigit:]]{4}[[:punct:]]?[[:xdigit:]]{4}[[:punct:]]?[[:xdigit:]]{4}[[:punct:]]?[[:xdigit:]]{12})[[:punct:]]` +
		// zero or more punctuation separated "segments" (e.g. "docker-")
		`(?:[[:^punct:]]+[[:punct:]])*` +
		// non-punctuation end of string, i.e., the container ID
		`(?P<containerid>[[:^punct:]]+)$`),

	// This regex applies for container runtimes, that won't put the PodUID into
	// the cgroup name.
	// Currently only cri-o in combination with kubeedge is known for this abnormally.
	regexp.MustCompile(`` +
		// intentionally empty poduid group
		`(?P<poduid>)` +
		// mustnotmatch group: cgroup path must not include a poduid
		`(?P<mustnotmatch>pod[[:xdigit:]]{8}[[:punct:]]?[[:xdigit:]]{4}[[:punct:]]?[[:xdigit:]]{4}[[:punct:]]?[[:xdigit:]]{4}[[:punct:]]?[[:xdigit:]]{12}[[:punct:]])?` +
		// /crio-
		`(?:[[:^punct:]]*/*)*crio[[:punct:]]` +
		// non-punctuation end of string, i.e., the container ID
		`(?P<containerid>[[:^punct:]]+)$`),
}

func reSubMatchMap(r *regexp.Regexp, str string) map[string]string {
	match := r.FindStringSubmatch(str)
	if match == nil {
		return nil
	}
	subMatchMap := make(map[string]string)
	for i, name := range r.SubexpNames() {
		if i != 0 {
			subMatchMap[name] = match[i]
		}
	}
	return subMatchMap
}

func isValidCGroupPathMatches(matches map[string]string) bool {
	if matches == nil {
		return false
	}
	if matches["mustnotmatch"] != "" {
		return false
	}
	return true
}

// nolint: lll
func getPodUIDAndContainerIDFromCGroupPath(cgroupPath string) (types.UID, string, bool) {
	// We are only interested in kube pods entries, for example:
	// - /kubepods/burstable/pod2c48913c-b29f-11e7-9350-020968147796/9bca8d63d5fa610783847915bcff0ecac1273e5b4bed3f6fa1b07350e0135961
	// - /docker/8d461fa5765781bcf5f7eb192f101bc3103d4b932e26236f43feecfa20664f96/kubepods/besteffort/poddaa5c7ee-3484-4533-af39-3591564fd03e/aff34703e5e1f89443e9a1bffcc80f43f74d4808a2dd22c8f88c08547b323934
	// - /kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod2c48913c-b29f-11e7-9350-020968147796.slice/docker-9bca8d63d5fa610783847915bcff0ecac1273e5b4bed3f6fa1b07350e0135961.scope
	// - /kubepods-besteffort-pod72f7f152_440c_66ac_9084_e0fc1d8a910c.slice:cri-containerd:b2a102854b4969b2ce98dc329c86b4fb2b06e4ad2cc8da9d8a7578c9cd2004a2"
	// - /../../pod2c48913c-b29f-11e7-9350-020968147796/9bca8d63d5fa610783847915bcff0ecac1273e5b4bed3f6fa1b07350e0135961
	// - 0::/../crio-45490e76e0878aaa4d9808f7d2eefba37f093c3efbba9838b6d8ab804d9bd814.scope
	// First trim off any .scope suffix. This allows for a cleaner regex since
	// we don't have to muck with greediness. TrimSuffix is no-copy so this
	// is cheap.
	cgroupPath = strings.TrimSuffix(cgroupPath, ".scope")

	var matchResults map[string]string
	for _, regex := range cgroupREs {
		matches := reSubMatchMap(regex, cgroupPath)
		if isValidCGroupPathMatches(matches) {
			if matchResults != nil {
				return "", "", false
			}
			matchResults = matches
		}
	}

	if matchResults != nil {
		var podUID types.UID
		if matchResults["poduid"] != "" {
			podUID = canonicalizePodUID(matchResults["poduid"])
		}
		return podUID, matchResults["containerid"], true
	}
	return "", "", false
}

// canonicalizePodUID converts a Pod UID, as represented in a cgroup path, into
// a canonical form. Practically this means that we convert any punctuation to
// dashes, which is how the UID is represented within Kubernetes.
func canonicalizePodUID(uid string) types.UID {
	return types.UID(strings.Map(func(r rune) rune {
		if unicode.IsPunct(r) {
			r = '-'
		}
		return r
	}, uid))
}

// Cgroup represents a linux cgroup.
type Cgroup struct {
	HierarchyID    string
	ControllerList string
	GroupPath      string
}

// GetCGroups returns a slice of cgroups for pid using fs for filesystem calls.
//
// The expected cgroup format is "hierarchy-ID:controller-list:cgroup-path", and
// this function will return an error if every cgroup does not meet that format.
//
// For more information, see:
//   - http://man7.org/linux/man-pages/man7/cgroups.7.html
//   - https://www.kernel.org/doc/Documentation/cgroup-v2.txt
func GetCgroups(procCgroupData bytes.Buffer) ([]Cgroup, error) {
	reader := bytes.NewReader(procCgroupData.Bytes())
	var cgroups []Cgroup
	scanner := bufio.NewScanner(reader)

	for scanner.Scan() {
		token := scanner.Text()
		substrings := strings.SplitN(token, ":", 3)
		if len(substrings) < 3 {
			return nil, fmt.Errorf("cgroup entry contains %v colons, but expected at least 2 colons: %q", len(substrings), token)
		}
		cgroups = append(cgroups, Cgroup{
			HierarchyID:    substrings[0],
			ControllerList: substrings[1],
			GroupPath:      substrings[2],
		})
	}

	if err := scanner.Err(); err != nil {
		return nil, err
	}

	return cgroups, nil
}

func GetPodUIDAndContainerID(procCgroupData bytes.Buffer) (types.UID, string, error) {
	cgroups, err := GetCgroups(procCgroupData)
	if err != nil {
		return "", "", fmt.Errorf("unable to obtain cgroups: %v", err)
	}

	return getPodUIDAndContainerIDFromCGroups(cgroups)
}

func getPodUIDAndContainerIDFromCGroups(cgroups []Cgroup) (types.UID, string, error) {
	var podUID types.UID
	var containerID string
	for _, cgroup := range cgroups {
		candidatePodUID, candidateContainerID, ok := getPodUIDAndContainerIDFromCGroupPath(cgroup.GroupPath)
		switch {
		case !ok:
			// Cgroup did not contain a container ID.
			continue
		case containerID == "":
			// This is the first container ID found so far.
			podUID = candidatePodUID
			containerID = candidateContainerID
		case containerID != candidateContainerID:
			// More than one container ID found in the cgroups.
			return "", "", fmt.Errorf("multiple container IDs found in cgroups (%s, %s)",
				containerID, candidateContainerID)
		case podUID != candidatePodUID:
			// More than one pod UID found in the cgroups.
			return "", "", fmt.Errorf("multiple pod UIDs found in cgroups (%s, %s)",
				podUID, candidatePodUID)
		}
	}

	return podUID, containerID, nil
}

type PodNetnsProcFinder struct {
	proc          fs.FS
	hostNetnsStat *syscall.Stat_t
	// netnsPodIPChecker reports whether an interface inside ns carries one of podIPs.
	// Overridable in tests; production is netnsContainsAnyPodIP, which enters the netns.
	netnsPodIPChecker func(ns Netns, podIPs []netip.Addr) (bool, error)
	// netnsStat returns the stat of an open netns. Overridable in tests; production is fstatNetns.
	netnsStat func(ns Netns) (*syscall.Stat_t, error)
}

func NewPodNetnsProcFinder(proc fs.FS) (*PodNetnsProcFinder, error) {
	hostNetnsStat, err := statHostNetns(proc)
	if err != nil {
		return nil, err
	}

	return &PodNetnsProcFinder{
		proc:              proc,
		hostNetnsStat:     hostNetnsStat,
		netnsPodIPChecker: netnsContainsAnyPodIP,
		netnsStat:         fstatNetns,
	}, nil
}

// CheckPodNetns applies the procfs scan's rules to a netns that the CNI plugin gives us:
// it must not be the host netns, and an interface inside it must carry one of podIPs.
// If podIPs is empty (a CNI result without IPs, e.g. a non-chained plugin), only the
// host netns check runs. The event socket only accepts root, so this weaker check only
// serves a root caller, and it keeps such setups working.
func (p *PodNetnsProcFinder) CheckPodNetns(ns Netns, podIPs []netip.Addr) error {
	stat, err := p.netnsStat(ns)
	if err != nil {
		return fmt.Errorf("failed to stat the netns: %w", err)
	}
	if p.isHostNetns(stat.Ino, stat.Dev) {
		return errors.New("netns is the host netns")
	}
	if len(podIPs) == 0 {
		return nil
	}
	owned, err := p.netnsPodIPChecker(ns, podIPs)
	if err != nil {
		return fmt.Errorf("failed to check the netns for the pod IPs: %w", err)
	}
	if !owned {
		return fmt.Errorf("netns does not hold any of the pod IPs %v", podIPs)
	}
	return nil
}

// fstatNetns returns the stat of the open netns file.
func fstatNetns(ns Netns) (*syscall.Stat_t, error) {
	stat := &syscall.Stat_t{}
	if err := syscall.Fstat(int(ns.Fd()), stat); err != nil {
		return nil, err
	}
	return stat, nil
}

// netnsContainsAnyPodIP enters ns and reports whether any interface inside it carries one
// of podIPs. Mirrors the repair controller's ownership test (cni/pkg/repair/netns_linux.go),
// reimplemented because that helper is unexported, single-IP, and errors on no-match.
func netnsContainsAnyPodIP(ns Netns, podIPs []netip.Addr) (bool, error) {
	var match bool
	err := NetnsDo(ns, func() error {
		addrs, err := net.InterfaceAddrs()
		if err != nil {
			return err
		}
		match = interfaceAddrsContainAny(addrs, podIPs)
		return nil
	})
	return match, err
}

// interfaceAddrsContainAny reports whether any interface address in addrs equals one of
// podIPs. Addresses are compared unmapped so a v4-in-v6 form matches its v4 equivalent.
func interfaceAddrsContainAny(addrs []net.Addr, podIPs []netip.Addr) bool {
	for _, addr := range addrs {
		ipNet, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		ifAddr, ok := netip.AddrFromSlice(ipNet.IP)
		if !ok {
			continue
		}
		ifAddr = ifAddr.Unmap()
		for _, podIP := range podIPs {
			if ifAddr == podIP.Unmap() {
				return true
			}
		}
	}
	return false
}

func statHostNetns(proc fs.FS) (*syscall.Stat_t, error) {
	hf, err := fs.Stat(proc, path.Join("1", "ns", "net"))
	if err != nil {
		return nil, err
	}

	hStat, err := GetStat(hf)
	if err != nil {
		return nil, err
	}
	return hStat, nil
}

func (p *PodNetnsProcFinder) isHostNetns(foundIno, foundDev uint64) bool {
	if p.hostNetnsStat.Ino == foundIno && p.hostNetnsStat.Dev == foundDev {
		return true
	}
	return false
}
