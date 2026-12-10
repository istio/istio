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

package xds

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	uatomic "go.uber.org/atomic"
	"google.golang.org/grpc"

	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
	"istio.io/istio/pkg/util/sets"
	"istio.io/istio/tests/util/leak"
)

func createProxies(n int) []*Connection {
	proxies := make([]*Connection, 0, n)
	for p := 0; p < n; p++ {
		conn := newConnection("", &fakeStream{})
		conn.SetID(fmt.Sprintf("proxy-%v", p))
		proxies = append(proxies, conn)
	}
	return proxies
}

func TestProxyUpdateByIP(t *testing.T) {
	s := NewDiscoveryServer(&model.Environment{}, nil, nil)
	t.Cleanup(s.Shutdown)

	const primaryIP = "10.0.0.1"
	const secondaryIP = "2001:db8::1"
	addClient := func(id string, clusterID cluster.ID, ip string, initialized bool) *Connection {
		con := newConnection("", nil)
		con.SetID(id)
		con.proxy = &model.Proxy{
			ID:          "proxy",
			IPAddresses: []string{ip, secondaryIP},
			Metadata:    &model.NodeMetadata{ClusterID: clusterID},
		}
		s.addCon(con)
		if initialized {
			con.MarkInitialized()
		}
		return con
	}

	first := addClient("proxy-1", "cluster-a", primaryIP, true)
	reconnect := addClient("proxy-2", "cluster-a", primaryIP, false)
	otherCluster := addClient("proxy-3", "cluster-b", primaryIP, true)
	otherIP := addClient("proxy-4", "cluster-a", "10.0.0.2", true)

	assert.Equal(t, s.adsClientCount(), 4)
	assert.Equal(t, len(s.AllClients()), 4)
	assert.Equal(t, len(s.Clients()), 3)

	s.ProxyUpdate("cluster-c", primaryIP)
	s.ProxyUpdate("cluster-a", secondaryIP)
	assert.Equal(t, s.pushQueue.Pending(), 0)

	assertPush := func(clusterID cluster.ID, want *Connection) {
		t.Helper()
		s.ProxyUpdate(clusterID, primaryIP)
		assert.Equal(t, s.pushQueue.Pending(), 1)
		got, _, _ := s.pushQueue.Dequeue()
		assert.Equal(t, got.ID(), want.ID())
		s.pushQueue.MarkDone(got)
	}
	assertPush("cluster-a", first)
	assertPush("cluster-b", otherCluster)

	s.removeCon(first)
	s.ProxyUpdate("cluster-a", primaryIP)
	assert.Equal(t, s.pushQueue.Pending(), 0)
	reconnect.MarkInitialized()
	assertPush("cluster-a", reconnect)

	s.removeCon(reconnect)
	s.removeCon(otherCluster)
	assert.Equal(t, s.adsClientCount(), 1)
	assert.Equal(t, len(s.adsClients), 1)
	s.ProxyUpdate("cluster-a", primaryIP)
	assert.Equal(t, s.pushQueue.Pending(), 0)
	s.removeCon(otherIP)
	assert.Equal(t, s.adsClientCount(), 0)
	assert.Equal(t, len(s.adsClients), 0)
}

func wgDoneOrTimeout(wg *sync.WaitGroup, timeout time.Duration) bool {
	c := make(chan struct{})
	go func() {
		wg.Wait()
		c <- struct{}{}
	}()
	select {
	case <-c:
		return true
	case <-time.After(timeout):
		return false
	}
}

func TestSendPushesManyPushes(t *testing.T) {
	stopCh := make(chan struct{})
	defer close(stopCh)

	semaphore := make(chan struct{}, 2)
	queue := NewPushQueue()
	defer queue.ShutDown()

	proxies := createProxies(5)

	const numPushRounds = 100
	// Each round enqueues one push per proxy; the queue may coalesce them,
	// so track how many individual events each proxy *receives*, not sends.
	var wg sync.WaitGroup
	wg.Add(len(proxies)) // at least one push per proxy is guaranteed

	pushes := make(map[string]int)
	pushesMu := &sync.Mutex{}

	for _, proxy := range proxies {
		// Start receive thread
		go func() {
			first := true
			for {
				select {
				case ev := <-proxy.PushCh():
					p := ev.(*Event)
					p.done()
					pushesMu.Lock()
					pushes[proxy.ID()]++
					pushesMu.Unlock()
					if first {
						wg.Done()
						first = false
					}
				case <-stopCh:
					return
				}
			}
		}()
	}
	go doSendPushes(stopCh, semaphore, queue)

	// Enqueue all pushes without sleeping between rounds.
	for push := 0; push < numPushRounds; push++ {
		for _, proxy := range proxies {
			queue.Enqueue(proxy, &model.PushRequest{Push: &model.PushContext{}, Forced: true})
		}
	}

	// Wait for queue to process all requests
	retry.UntilSuccessOrFail(t, func() error {
		if queue.Pending() > 0 {
			return fmt.Errorf("queue still has %d pending items", queue.Pending())
		}
		return nil
	}, retry.Timeout(5*time.Second))

	// Wait for every proxy to receive at least one push (or timeout).
	if !wgDoneOrTimeout(&wg, 5*time.Second) {
		t.Fatal("timed out waiting for proxies to receive pushes")
	}

	pushesMu.Lock()
	defer pushesMu.Unlock()
	for proxy, numPushes := range pushes {
		if numPushes == 0 {
			t.Fatalf("Proxy %v had 0 pushes", proxy)
		}
	}
}

func TestSendPushesSinglePush(t *testing.T) {
	stopCh := make(chan struct{})
	defer close(stopCh)

	semaphore := make(chan struct{}, 2)
	queue := NewPushQueue()
	defer queue.ShutDown()

	proxies := createProxies(5)

	wg := &sync.WaitGroup{}
	wg.Add(5)

	pushes := make(map[string]int)
	pushesMu := &sync.Mutex{}

	for _, proxy := range proxies {
		// Start receive thread
		go func() {
			for {
				select {
				case ev := <-proxy.PushCh():
					p := ev.(*Event)
					p.done()
					pushesMu.Lock()
					pushes[proxy.ID()]++
					pushesMu.Unlock()
					wg.Done()
				case <-stopCh:
					return
				}
			}
		}()
	}
	go doSendPushes(stopCh, semaphore, queue)

	for _, proxy := range proxies {
		queue.Enqueue(proxy, &model.PushRequest{Push: &model.PushContext{}, Forced: true})
	}

	if !wgDoneOrTimeout(wg, time.Second) {
		t.Fatalf("Expected 5 pushes but got %v", len(pushes))
	}
	expected := map[string]int{
		"proxy-0": 1,
		"proxy-1": 1,
		"proxy-2": 1,
		"proxy-3": 1,
		"proxy-4": 1,
	}
	if !reflect.DeepEqual(expected, pushes) {
		t.Fatalf("Expected pushes %+v, got %+v", expected, pushes)
	}
}

type fakeStream struct {
	grpc.ServerStream
}

func (h *fakeStream) Send(*discovery.DiscoveryResponse) error {
	return nil
}

func (h *fakeStream) Recv() (*discovery.DiscoveryRequest, error) {
	return nil, nil
}

func (h *fakeStream) Context() context.Context {
	return context.Background()
}

func TestDebounce(t *testing.T) {
	// This test tests the timeout and debouncing of config updates
	// If it is flaking, DebounceAfter may need to be increased, or the code refactored to mock time.
	// For now, this seems to work well
	opts := DebounceOptions{
		DebounceAfter:     time.Millisecond * 50,
		debounceMax:       time.Millisecond * 100,
		enableEDSDebounce: false,
	}

	tests := []struct {
		name string
		test func(updateCh chan *model.PushRequest, expect func(partial, full int32))
	}{
		{
			name: "Should not debounce partial pushes",
			test: func(updateCh chan *model.PushRequest, expect func(partial, full int32)) {
				updateCh <- &model.PushRequest{ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Endpoints, Name: "test"})}
				expect(1, 0)
				updateCh <- &model.PushRequest{ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Endpoints, Name: "test"})}
				expect(2, 0)
				updateCh <- &model.PushRequest{ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Endpoints, Name: "test"})}
				expect(3, 0)
				updateCh <- &model.PushRequest{ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Endpoints, Name: "test"})}
				expect(4, 0)
				updateCh <- &model.PushRequest{ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Endpoints, Name: "test"})}
				expect(5, 0)
			},
		},
		{
			name: "Should initialize forced endpoint pushes",
			test: func(updateCh chan *model.PushRequest, expect func(partial, full int32)) {
				updateCh <- &model.PushRequest{
					Forced:         true,
					ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Endpoints, Name: "test"}),
				}
				expect(0, 1)
			},
		},
		{
			name: "Should debounce full pushes",
			test: func(updateCh chan *model.PushRequest, expect func(partial, full int32)) {
				updateCh <- &model.PushRequest{Forced: true}
				expect(0, 0)
			},
		},
		{
			name: "Should send full updates in batches",
			test: func(updateCh chan *model.PushRequest, expect func(partial, full int32)) {
				updateCh <- &model.PushRequest{Forced: true}
				updateCh <- &model.PushRequest{Forced: true}
				expect(0, 1)
			},
		},
		{
			name: "Should send full updates in batches, partial updates immediately",
			test: func(updateCh chan *model.PushRequest, expect func(partial, full int32)) {
				updateCh <- &model.PushRequest{Forced: true}
				updateCh <- &model.PushRequest{Forced: true}
				updateCh <- &model.PushRequest{ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Endpoints, Name: "test"})}
				updateCh <- &model.PushRequest{ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Endpoints, Name: "test"})}
				expect(2, 1)
				updateCh <- &model.PushRequest{ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Endpoints, Name: "test"})}
				expect(3, 1)
			},
		},
		{
			name: "Should force a push after DebounceMax",
			test: func(updateCh chan *model.PushRequest, expect func(partial, full int32)) {
				// Send many requests within debounce window
				updateCh <- &model.PushRequest{Forced: true}
				time.Sleep(opts.DebounceAfter / 2)
				updateCh <- &model.PushRequest{Forced: true}
				time.Sleep(opts.DebounceAfter / 2)
				updateCh <- &model.PushRequest{Forced: true}
				time.Sleep(opts.DebounceAfter / 2)
				updateCh <- &model.PushRequest{Forced: true}
				time.Sleep(opts.DebounceAfter / 2)
				expect(0, 1)
			},
		},
		{
			name: "Should push synchronously after debounce",
			test: func(updateCh chan *model.PushRequest, expect func(partial, full int32)) {
				updateCh <- &model.PushRequest{Forced: true}
				time.Sleep(opts.DebounceAfter + 10*time.Millisecond)
				updateCh <- &model.PushRequest{Forced: true}
				expect(0, 2)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stopCh := make(chan struct{})
			updateCh := make(chan *model.PushRequest)
			pushingCh := make(chan struct{}, 1)
			errCh := make(chan error, 1)

			var partialPushes int32
			var fullPushes int32

			wg := sync.WaitGroup{}

			fakePush := func(req *model.PushRequest, initializePushContext bool) {
				if initializePushContext {
					select {
					case pushingCh <- struct{}{}:
					default:
						errCh <- fmt.Errorf("multiple pushes happen simultaneously")
						return
					}
					atomic.AddInt32(&fullPushes, 1)
					time.Sleep(opts.debounceMax * 2)
					<-pushingCh
				} else {
					if !model.OnlyHasConfigsOfKind(req.ConfigsUpdated, kind.Endpoints) {
						errCh <- fmt.Errorf("push without initialization was not endpoint-only")
						return
					}
					atomic.AddInt32(&partialPushes, 1)
				}
			}
			updateSent := uatomic.NewInt64(0)

			wg.Add(1)
			go func() {
				debounce(updateCh, stopCh, opts, fakePush, updateSent)
				wg.Done()
			}()

			expect := func(expectedPartial, expectedFull int32) {
				t.Helper()
				err := retry.UntilSuccess(func() error {
					select {
					case err := <-errCh:
						t.Error(err)
						return err
					default:
						partial := atomic.LoadInt32(&partialPushes)
						full := atomic.LoadInt32(&fullPushes)
						if partial != expectedPartial || full != expectedFull {
							return fmt.Errorf("got %v full and %v partial, expected %v full and %v partial", full, partial, expectedFull, expectedPartial)
						}
						return nil
					}
				}, retry.Timeout(opts.DebounceAfter*8), retry.Delay(opts.DebounceAfter/2))
				if err != nil {
					t.Error(err)
				}
			}

			// Send updates
			tt.test(updateCh, expect)

			close(stopCh)
			wg.Wait()
		})
	}
}

// fastPushHarness drives debounce() with un-debounced EDS/WDS pushes and a fake pushFn that blocks until released,
// so the coalescing behavior can be tested without relying on timing.
type fastPushHarness struct {
	t          *testing.T
	updateCh   chan *model.PushRequest
	stopCh     chan struct{}
	updateSent *uatomic.Int64
	done       chan struct{}

	// started receives every request passed to pushFn, per lane.
	started map[string]chan *model.PushRequest
	// release unblocks one in-flight push, per lane.
	release map[string]chan struct{}
	// inFlight counts concurrent pushes, per lane.
	inFlight map[string]*atomic.Int32
}

func laneOf(req *model.PushRequest) string {
	if model.HasConfigsOfKind(req.ConfigsUpdated, kind.Address) {
		return "wds"
	}
	return "eds"
}

func newFastPushHarness(t *testing.T) *fastPushHarness {
	h := &fastPushHarness{
		t:          t,
		updateCh:   make(chan *model.PushRequest),
		stopCh:     make(chan struct{}),
		updateSent: uatomic.NewInt64(0),
		done:       make(chan struct{}),
		started:    map[string]chan *model.PushRequest{},
		release:    map[string]chan struct{}{},
		inFlight:   map[string]*atomic.Int32{},
	}
	for _, lane := range []string{"eds", "wds"} {
		h.started[lane] = make(chan *model.PushRequest, 100)
		h.release[lane] = make(chan struct{})
		h.inFlight[lane] = &atomic.Int32{}
	}
	opts := DebounceOptions{
		DebounceAfter:     time.Hour,
		debounceMax:       time.Hour,
		enableEDSDebounce: false,
		enableWDSDebounce: false,
	}
	fakePush := func(req *model.PushRequest, initializePushContext bool) {
		if initializePushContext {
			t.Errorf("unexpected full push: %v", req.ConfigsUpdated)
			return
		}
		lane := laneOf(req)
		if lane == "eds" && !model.OnlyHasConfigsOfKind(req.ConfigsUpdated, kind.Endpoints) {
			t.Errorf("eds push contains non-endpoint configs: %v", req.ConfigsUpdated)
		}
		if n := h.inFlight[lane].Add(1); n > 1 {
			t.Errorf("%d concurrent pushes on lane %s", n, lane)
		}
		h.started[lane] <- req
		<-h.release[lane]
		h.inFlight[lane].Add(-1)
	}
	go func() {
		debounce(h.updateCh, h.stopCh, opts, fakePush, h.updateSent)
		close(h.done)
	}()
	t.Cleanup(h.stop)
	return h
}

func (h *fastPushHarness) send(k kind.Kind, names ...string) {
	cfgs := sets.New[model.ConfigKey]()
	for _, n := range names {
		cfgs.Insert(model.ConfigKey{Kind: k, Name: n})
	}
	h.sendConfigs(cfgs)
}

func (h *fastPushHarness) sendConfigs(cfgs sets.Set[model.ConfigKey]) {
	h.updateCh <- &model.PushRequest{
		ConfigsUpdated: cfgs,
		Reason:         model.NewReasonStats(model.EndpointUpdate),
	}
}

// expectPush waits for the next push on lane to start and returns its request.
func (h *fastPushHarness) expectPush(lane string) *model.PushRequest {
	h.t.Helper()
	select {
	case req := <-h.started[lane]:
		return req
	case <-time.After(10 * time.Second):
		h.t.Fatalf("timed out waiting for %s push", lane)
		return nil
	}
}

// expectNoPush asserts that no push starts on lane within a short wait. Only negative checks use a wait;
// positive checks never rely on timing.
func (h *fastPushHarness) expectNoPush(lane string) {
	h.t.Helper()
	select {
	case req := <-h.started[lane]:
		h.t.Fatalf("unexpected %s push: %v", lane, req.ConfigsUpdated)
	case <-time.After(50 * time.Millisecond):
	}
}

func (h *fastPushHarness) releasePush(lane string) {
	h.t.Helper()
	select {
	case h.release[lane] <- struct{}{}:
	case <-time.After(10 * time.Second):
		h.t.Fatalf("timed out releasing %s push", lane)
	}
}

func (h *fastPushHarness) expectUpdateSent(n int64) {
	h.t.Helper()
	retry.UntilSuccessOrFail(h.t, func() error {
		if got := h.updateSent.Load(); got != n {
			return fmt.Errorf("updateSent = %d, want %d", got, n)
		}
		return nil
	}, retry.Timeout(10*time.Second), retry.Delay(time.Millisecond))
}

func (h *fastPushHarness) stop() {
	select {
	case <-h.stopCh:
		return
	default:
	}
	close(h.stopCh)
	<-h.done
	// Unblock any in-flight pushes so they can exit.
	for _, lane := range []string{"eds", "wds"} {
		close(h.release[lane])
	}
}

func configNames(req *model.PushRequest) sets.String {
	names := sets.New[string]()
	for c := range req.ConfigsUpdated {
		names.Insert(c.Name)
	}
	return names
}

func TestDebounceFastLane(t *testing.T) {
	t.Run("first event pushes immediately", func(t *testing.T) {
		h := newFastPushHarness(t)
		h.send(kind.Endpoints, "a")
		req := h.expectPush("eds")
		assert.Equal(t, configNames(req), sets.New("a"))
		h.releasePush("eds")
		h.expectUpdateSent(1)

		// Once free, the next event also pushes immediately.
		h.send(kind.Endpoints, "b")
		req = h.expectPush("eds")
		assert.Equal(t, configNames(req), sets.New("b"))
		h.releasePush("eds")
		h.expectUpdateSent(2)
	})

	t.Run("events during push are merged into one push", func(t *testing.T) {
		h := newFastPushHarness(t)
		h.send(kind.Endpoints, "first")
		h.expectPush("eds")

		const n = 10
		want := sets.New[string]()
		for i := 0; i < n; i++ {
			name := fmt.Sprintf("ep-%d", i)
			want.Insert(name)
			h.send(kind.Endpoints, name)
		}
		h.expectNoPush("eds")
		h.expectUpdateSent(0)

		h.releasePush("eds")
		req := h.expectPush("eds")
		assert.Equal(t, configNames(req), want)
		assert.Equal(t, req.Reason[model.EndpointUpdate], n)
		h.expectUpdateSent(1)

		h.releasePush("eds")
		h.expectUpdateSent(n + 1)
		h.expectNoPush("eds")
	})

	t.Run("lanes are independent", func(t *testing.T) {
		h := newFastPushHarness(t)
		h.send(kind.Endpoints, "ep-1")
		h.expectPush("eds")

		// A blocked EDS push does not hold back WDS.
		h.send(kind.Address, "addr-1")
		req := h.expectPush("wds")
		assert.Equal(t, configNames(req), sets.New("addr-1"))

		// Pending requests on each lane are not merged with each other.
		h.send(kind.Endpoints, "ep-2")
		h.send(kind.Address, "addr-2")
		// Mixed requests contain an Address, so they go to the WDS lane.
		h.sendConfigs(sets.New(
			model.ConfigKey{Kind: kind.Endpoints, Name: "ep-mixed"},
			model.ConfigKey{Kind: kind.Address, Name: "addr-mixed"},
		))
		h.expectNoPush("eds")
		h.expectNoPush("wds")

		h.releasePush("wds")
		req = h.expectPush("wds")
		assert.Equal(t, configNames(req), sets.New("addr-2", "ep-mixed", "addr-mixed"))
		h.expectNoPush("eds")

		h.releasePush("eds")
		req = h.expectPush("eds")
		assert.Equal(t, configNames(req), sets.New("ep-2"))
		assert.Equal(t, model.OnlyHasConfigsOfKind(req.ConfigsUpdated, kind.Endpoints), true)

		h.releasePush("eds")
		h.releasePush("wds")
		h.expectUpdateSent(5)
	})

	t.Run("no concurrent pushes within a lane under churn", func(t *testing.T) {
		h := newFastPushHarness(t)
		// Release pushes as fast as they start, while events keep arriving. The fake pushFn fails the test if
		// two pushes on one lane overlap.
		const n = 200
		var pushes atomic.Int32
		quit := make(chan struct{})
		releaserDone := make(chan struct{})
		go func() {
			defer close(releaserDone)
			for {
				select {
				case <-h.started["eds"]:
					pushes.Add(1)
					h.release["eds"] <- struct{}{}
				case <-quit:
					return
				}
			}
		}()
		for i := 0; i < n; i++ {
			h.send(kind.Endpoints, fmt.Sprintf("ep-%d", i))
		}
		h.expectUpdateSent(n)
		if p := pushes.Load(); p < 1 || p > n {
			t.Fatalf("unexpected push count %d", p)
		}
		t.Logf("%d events coalesced into %d pushes", n, pushes.Load())
		close(quit)
		<-releaserDone
	})

	t.Run("shutdown with push in flight", func(t *testing.T) {
		leak.Check(t)
		h := newFastPushHarness(t)
		h.send(kind.Endpoints, "a")
		h.expectPush("eds")
		h.send(kind.Address, "b")
		h.expectPush("wds")
		// Pending requests are dropped on shutdown.
		h.send(kind.Endpoints, "c")
		h.send(kind.Address, "d")
		// stop closes stopCh, waits for debounce to return, then releases the in-flight pushes. They must be able
		// to signal completion and exit even though nothing is reading freeCh anymore; leak.Check verifies it.
		h.stop()
		h.expectUpdateSent(2)
	})
}

func TestShouldDebounce(t *testing.T) {
	for _, enableEDS := range []bool{true, false} {
		for _, enableWDS := range []bool{true, false} {
			t.Run(fmt.Sprintf("EDS=%v/WDS=%v", enableEDS, enableWDS), func(t *testing.T) {
				opts := DebounceOptions{
					enableEDSDebounce: enableEDS,
					enableWDSDebounce: enableWDS,
				}
				for _, tt := range []struct {
					name         string
					kinds        []kind.Kind
					forced       bool
					wantDebounce bool
				}{
					{name: "EDS", kinds: []kind.Kind{kind.Endpoints}, wantDebounce: enableEDS},
					{name: "WDS", kinds: []kind.Kind{kind.Address}, wantDebounce: enableWDS},
					{name: "multiple addresses", kinds: []kind.Kind{kind.Address, kind.Address}, wantDebounce: enableWDS},
					{name: "forced EDS", kinds: []kind.Kind{kind.Endpoints}, forced: true, wantDebounce: true},
					{name: "forced WDS", kinds: []kind.Kind{kind.Address}, forced: true, wantDebounce: true},
					{name: "EDS and WDS", kinds: []kind.Kind{kind.Endpoints, kind.Address}, wantDebounce: enableEDS || enableWDS},
					{name: "forced EDS and WDS", kinds: []kind.Kind{kind.Endpoints, kind.Address}, forced: true, wantDebounce: true},
					{name: "EDS and config", kinds: []kind.Kind{kind.Endpoints, kind.ServiceEntry}, wantDebounce: true},
					{name: "WDS and config", kinds: []kind.Kind{kind.Address, kind.ServiceEntry}, wantDebounce: true},
					{name: "EDS and WDS and config", kinds: []kind.Kind{kind.Endpoints, kind.Address, kind.ServiceEntry}, wantDebounce: true},
					{name: "config", kinds: []kind.Kind{kind.ServiceEntry}, wantDebounce: true},
					{name: "no configs", wantDebounce: true},
				} {
					t.Run(tt.name, func(t *testing.T) {
						configs := sets.New[model.ConfigKey]()
						for i, k := range tt.kinds {
							configs.Insert(model.ConfigKey{Kind: k, Name: fmt.Sprintf("test-%d", i)})
						}
						req := &model.PushRequest{ConfigsUpdated: configs, Forced: tt.forced}
						assert.Equal(t, opts.shouldDebounce(req), tt.wantDebounce)
					})
				}
			})
		}
	}
}

func TestPushCanReusePushContext(t *testing.T) {
	env := model.NewEnvironment()
	push := model.NewPushContext()
	push.InitDone.Store(true)
	env.SetPushContext(push)

	server := NewDiscoveryServer(env, nil, nil)
	defer server.Shutdown()
	req := &model.PushRequest{
		ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Endpoints, Name: "test"}),
	}
	server.Push(req, false)

	if got := env.PushContext(); got != push {
		t.Fatal("endpoint-only push replaced the global push context")
	}
	if req.Push != push {
		t.Fatal("endpoint-only push did not use the existing global push context")
	}
}

func BenchmarkPushRequest(b *testing.B) {
	// allTriggers contains all triggers, so we can pick one at random.
	// It is not a big issue if it falls out of sync, as we are just trying to generate test data
	allTriggers := []model.TriggerReason{
		model.EndpointUpdate,
		model.ConfigUpdate,
		model.ServiceUpdate,
		model.ProxyUpdate,
		model.GlobalUpdate,
		model.UnknownTrigger,
		model.DebugTrigger,
		model.SecretTrigger,
		model.NetworksTrigger,
		model.ProxyRequest,
		model.NamespaceUpdate,
	}
	// Number of (simulated) proxies
	proxies := 500
	// Number of (simulated) pushes merged
	pushesMerged := 10
	// Number of configs per push
	configs := 1

	for n := 0; n < b.N; n++ {
		var req *model.PushRequest
		for i := 0; i < pushesMerged; i++ {
			trigger := allTriggers[i%len(allTriggers)]
			nreq := &model.PushRequest{
				ConfigsUpdated: sets.New[model.ConfigKey](),
				Reason:         model.NewReasonStats(trigger),
				Forced:         true,
			}
			for c := 0; c < configs; c++ {
				nreq.ConfigsUpdated.Insert(model.ConfigKey{Kind: kind.ServiceEntry, Name: fmt.Sprintf("%d", c), Namespace: "default"})
			}
			req = req.Merge(nreq)
		}
		for p := 0; p < proxies; p++ {
			recordPushTriggers(req.Reason)
		}
	}
}
