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
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"

	corev1 "k8s.io/api/core/v1"

	"istio.io/istio/pkg/maps"
	"istio.io/istio/pkg/zdsapi"
)

var ErrPodNotFound = errors.New("netns not provided, but is needed as pod is not in cache")

type PodNetnsCache interface {
	ReadCurrentPodSnapshot() map[string]WorkloadInfo
}

// Hold a cache of node local pods with their netns
// if we don't know the netns, the pod will still be here with a nil netns.
type podNetnsCache struct {
	openNetns func(nspath string) (NetnsCloser, error)

	currentPodCache map[string]WorkloadInfo
	mu              sync.RWMutex
}

type WorkloadInfo struct {
	Workload *zdsapi.WorkloadInfo
	Netns    NetnsCloser
}

var _ PodNetnsCache = &podNetnsCache{}

func newPodNetnsCache(openNetns func(nspath string) (NetnsCloser, error)) *podNetnsCache {
	return &podNetnsCache{
		openNetns:       openNetns,
		currentPodCache: map[string]WorkloadInfo{},
	}
}

// UpsertPodCache has no production caller; it stays for the tests of the upsert rules.
func (p *podNetnsCache) UpsertPodCache(pod *corev1.Pod, nspath string) (Netns, error) {
	newnetns, err := p.openNetns(nspath)
	if err != nil {
		return nil, err
	}
	wl := WorkloadInfo{
		Workload: podToWorkload(pod),
		Netns:    newnetns,
	}
	return p.UpsertPodCacheWithNetns(string(pod.UID), wl), nil
}

// OpenCheckedNetns opens the netns at nspath without caching it. If check returns an
// error, the netns is closed.
func (p *podNetnsCache) OpenCheckedNetns(nspath string, check func(Netns) error) (NetnsCloser, error) {
	ns, err := p.openNetns(nspath)
	if err != nil {
		return nil, err
	}
	if err := check(ns); err != nil {
		ns.Close()
		return nil, fmt.Errorf("rejected netns %s: %w", nspath, err)
	}
	return ns, nil
}

// Update the cache with the given Netns. If there is already a Netns for the given uid, we return it, and close the one provided.
func (p *podNetnsCache) UpsertPodCacheWithNetns(uid string, workload WorkloadInfo) Netns {
	// lock current snapshot pod map
	p.mu.Lock()
	defer p.mu.Unlock()
	if existing := p.currentPodCache[uid]; existing.Netns != nil {
		if existing.Netns.Inode() == workload.Netns.Inode() {
			workload.Netns.Close()
			// Replace the workload, but keep the old Netns
			p.currentPodCache[uid] = WorkloadInfo{
				Workload: workload.Workload,
				Netns:    existing.Netns,
			}
			// already in cache
			return existing.Netns
		}
		log.Debug("netns inode mismatch, using the new one")
	}

	p.addToCacheUnderLock(uid, workload)
	return workload.Netns
}

// podCacheSwap records what SwapPodNetns replaced, so UndoSwap can put it back.
type podCacheSwap struct {
	uid string
	// ours is the netns SwapPodNetns cached, or nil if the cache kept its own netns.
	ours    NetnsCloser
	prev    WorkloadInfo
	hadPrev bool
}

// SwapPodNetns works like UpsertPodCacheWithNetns, and also returns what it replaced.
// Like there, the cache owns a netns once it is cached: a finalizer closes it when nothing
// references it any more.
func (p *podNetnsCache) SwapPodNetns(uid string, workload WorkloadInfo) (Netns, podCacheSwap) {
	p.mu.Lock()
	defer p.mu.Unlock()
	prev, hadPrev := p.currentPodCache[uid]
	if prev.Netns != nil && prev.Netns.Inode() == workload.Netns.Inode() {
		workload.Netns.Close()
		p.currentPodCache[uid] = WorkloadInfo{Workload: workload.Workload, Netns: prev.Netns}
		return prev.Netns, podCacheSwap{uid: uid}
	}
	p.addToCacheUnderLock(uid, workload)
	return workload.Netns, podCacheSwap{uid: uid, ours: workload.Netns, prev: prev, hadPrev: hadPrev}
}

// UndoSwap puts back the entry that SwapPodNetns replaced, but only if the cache still holds
// the netns that swap cached. If a remove or another add changed the entry since, it leaves
// the cache alone. It reports whether it changed the cache.
func (p *podNetnsCache) UndoSwap(swap podCacheSwap) bool {
	if swap.ours == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if cur, ok := p.currentPodCache[swap.uid]; !ok || cur.Netns != swap.ours {
		return false
	}
	if swap.hadPrev {
		// The previous netns, if any, still has its finalizer from when it was cached.
		p.currentPodCache[swap.uid] = swap.prev
	} else {
		delete(p.currentPodCache, swap.uid)
	}
	return true
}

// Get the netns if it's in the cache
func (p *podNetnsCache) Get(uid string) Netns {
	// lock current snapshot pod map
	p.mu.RLock()
	defer p.mu.RUnlock()
	if info, f := p.currentPodCache[uid]; f {
		return info.Netns
	}
	return nil
}

// make sure uid is in the cache, even if we don't have a netns
func (p *podNetnsCache) Ensure(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.currentPodCache[uid]; !ok {
		p.currentPodCache[uid] = WorkloadInfo{}
	}
}

func (p *podNetnsCache) addToCacheUnderLock(uid string, workload WorkloadInfo) {
	runtime.SetFinalizer(workload.Netns, closeNetns)
	p.currentPodCache[uid] = workload
}

func closeNetns(netns NetnsCloser) {
	netns.Close()
}

func (p *podNetnsCache) ReadCurrentPodSnapshot() map[string]WorkloadInfo {
	p.mu.RLock()
	defer p.mu.RUnlock()
	// snapshot the cache to avoid long locking
	return maps.Clone(p.currentPodCache)
}

// Remove and return the Netns for the given uid
// No need to return NetnsCloser here it will be closed automatically on GC.
// (it may be used in parallel by other parts of the code, so we want it to be used only when not used)
func (p *podNetnsCache) Take(uid string) Netns {
	// lock current pod map
	p.mu.Lock()
	defer p.mu.Unlock()
	if ns, ok := p.currentPodCache[uid]; ok {
		delete(p.currentPodCache, uid)
		// already in cache
		return ns.Netns
	}

	return nil
}

func openNetnsInRoot(hostMountsPath string) func(nspath string) (NetnsCloser, error) {
	return func(nspath string) (NetnsCloser, error) {
		nspathInContainer := filepath.Join(hostMountsPath, nspath)
		ns, err := OpenNetns(nspathInContainer)
		if err != nil {
			err = fmt.Errorf("failed to open netns: %w. Make sure that the netns host path %s is mounted in under %s in the container", err, nspath, hostMountsPath)
			log.Error(err.Error())
		}
		return ns, err
	}
}
