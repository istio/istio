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

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	uatomic "go.uber.org/atomic"
	"golang.org/x/time/rate"
	"google.golang.org/grpc"

	"istio.io/istio/pilot/pkg/model"
	v3 "istio.io/istio/pilot/pkg/xds/v3"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/monitoring/monitortest"
	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
	"istio.io/istio/pkg/util/sets"
	"istio.io/istio/tests/util/leak"
)

func TestWaitForRequestLimitMetric(t *testing.T) {
	mt := monitortest.New(t)

	// A positive limit with zero burst rejects immediately, which is the same error path as a
	// full token bucket timing out the one-second wait.
	rejected := &DiscoveryServer{RequestRateLimit: rate.NewLimiter(1, 0)}
	if err := rejected.WaitForRequestLimit(context.Background()); err == nil {
		t.Fatal("expected the rate limiter to reject the stream")
	}
	mt.Assert(xdsRequestRateLimitExceeded.Name(), nil, monitortest.Exactly(1))

	// An infinite limiter admits the stream and must not count it as a rejection.
	admitted := &DiscoveryServer{RequestRateLimit: rate.NewLimiter(rate.Inf, 1)}
	if err := admitted.WaitForRequestLimit(context.Background()); err != nil {
		t.Fatal(err)
	}
	mt.Assert(xdsRequestRateLimitExceeded.Name(), nil, monitortest.Exactly(1))

	// A zero limit opts out of rate limiting.
	disabled := &DiscoveryServer{RequestRateLimit: rate.NewLimiter(0, 1)}
	if err := disabled.WaitForRequestLimit(context.Background()); err != nil {
		t.Fatal(err)
	}
	mt.Assert(xdsRequestRateLimitExceeded.Name(), nil, monitortest.Exactly(1))
}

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

// TestProxySelfDiscoveryWarned checks the flag that makes the warning about zone-aware load
// balancing without proxy self-discovery a warning once per connection.
func TestProxySelfDiscoveryWarned(t *testing.T) {
	s := &DiscoveryServer{}
	node := &core.Node{Id: "router~10.0.0.1~gateway.istio-system~istio-system.svc.cluster.local"}
	proxy, err := s.initProxyMetadata(node)
	assert.NoError(t, err)
	// A proxy that connects again gets a new Proxy with its own flag, so it is warned again.
	reconnected, err := s.initProxyMetadata(node)
	assert.NoError(t, err)
	assert.Equal(t, proxy.SelfDiscoveryWarned != nil, true)
	assert.Equal(t, reconnected.SelfDiscoveryWarned != nil, true)
	assert.Equal(t, proxy.SelfDiscoveryWarned != reconnected.SelfDiscoveryWarned, true)

	// A debug endpoint builds clusters for a copy of the Proxy. The copy is for the same connection,
	// so it must have the same flag, or each debug request would log the warning again.
	assert.Equal(t, cloneProxy(proxy).SelfDiscoveryWarned == proxy.SelfDiscoveryWarned, true)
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
				expect(0, 1)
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

// blockingClearCache blocks the first Clear or ClearAll, which pushAndPublish and pushCurrent make under pushMu, to
// hold a push mid-critical-section.
type blockingClearCache struct {
	model.XdsCache
	blocked atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (c *blockingClearCache) block() {
	if c.blocked.CompareAndSwap(false, true) {
		close(c.entered)
		<-c.release
	}
}

func (c *blockingClearCache) Clear(configs sets.Set[model.ConfigKey]) {
	c.block()
	c.XdsCache.Clear(configs)
}

func (c *blockingClearCache) ClearAll() {
	c.block()
	c.XdsCache.ClearAll()
}

type blockedPush struct {
	s     *DiscoveryServer
	oldPC *model.PushContext
	newPC *model.PushContext
	conns []*Connection
	done  chan struct{}

	entered <-chan struct{}
	release func()
}

// newBlockedPush returns a server with three registered connections on oldPC. The first cache clear blocks.
func newBlockedPush(t *testing.T) *blockedPush {
	t.Helper()
	env := model.NewEnvironment()
	oldPC := model.NewPushContext()
	oldPC.InitDone.Store(true)
	env.SetPushContext(oldPC)
	s := NewDiscoveryServer(env, nil, nil)
	t.Cleanup(s.Shutdown)
	cache := &blockingClearCache{XdsCache: s.Cache, entered: make(chan struct{}), release: make(chan struct{})}
	s.Cache = cache

	conns := createProxies(3)
	for i, c := range conns {
		c.proxy = &model.Proxy{
			Metadata:        &model.NodeMetadata{ClusterID: "c1"},
			IPAddresses:     []string{fmt.Sprintf("10.0.0.%d", i)},
			LastPushContext: oldPC,
		}
		c.MarkInitialized()
		s.addCon(c)
	}

	newPC := model.NewPushContext()
	newPC.InitDone.Store(true)
	var once sync.Once
	p := &blockedPush{
		s: s, oldPC: oldPC, newPC: newPC, conns: conns, done: make(chan struct{}), entered: cache.entered,
		release: func() { once.Do(func() { close(cache.release) }) },
	}
	// Always unblock the push, so a failing test doesn't leak its goroutine.
	t.Cleanup(p.release)
	return p
}

// startBlockedPush starts a full push that publishes newPC and stops inside its critical section, with the
// connections still on oldPC.
func startBlockedPush(t *testing.T) *blockedPush {
	t.Helper()
	p := newBlockedPush(t)
	p.blockIn(t, func() {
		p.s.pushAndPublish(&model.PushRequest{
			ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.DestinationRule, Name: "dr", Namespace: "default"}),
		}, p.newPC)
	})
	return p
}

// blockIn runs f, which must stop in its first cache clear, and waits until it has.
func (p *blockedPush) blockIn(t *testing.T, f func()) {
	t.Helper()
	go func() {
		defer close(p.done)
		f()
	}()
	waitDone(t, p.entered)
}

// finish lets the blocked push complete.
func (p *blockedPush) finish(t *testing.T) {
	t.Helper()
	p.release()
	waitDone(t, p.done)
}

// assertWaits runs f and checks it does not complete, or queue anything, while the blocked push is in its critical
// section. A miss only weakens the check; it can't cause a false failure. Returns a channel closed when f completes.
func (p *blockedPush) assertWaits(t *testing.T, name string, f func()) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
		t.Fatalf("%s completed while a push was in its critical section; it must wait for the push to finish", name)
	case <-time.After(100 * time.Millisecond):
	}
	if n := p.s.pushQueue.Pending(); n != 0 {
		t.Fatalf("%s: %d connections were queued before the blocked push; queue order must follow push context order", name, n)
	}
	return done
}

func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out")
	}
}

// Push triggers must not be queued ahead of an in-flight full push, otherwise a proxy still on the old
// SidecarScope would serve and cache output built from the old DestinationRule.
func TestPushTriggersWaitForFullPush(t *testing.T) {
	triggers := map[string]func(s *DiscoveryServer){
		"EDS push": func(s *DiscoveryServer) {
			s.Push(&model.PushRequest{
				ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Endpoints, Name: "svc", Namespace: "default"}),
			}, false)
		},
		"WDS push": func(s *DiscoveryServer) {
			s.Push(&model.PushRequest{
				ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.Address, Name: "addr", Namespace: "default"}),
			}, false)
		},
		"ProxyUpdate":    func(s *DiscoveryServer) { s.ProxyUpdate("c1", "10.0.0.0") },
		"debug push-all": func(s *DiscoveryServer) { AdsPushAll(s) },
	}
	for name, trigger := range triggers {
		t.Run(name, func(t *testing.T) {
			p := startBlockedPush(t)
			done := p.assertWaits(t, name, func() { trigger(p.s) })
			p.finish(t)
			waitDone(t, done)
			for range p.conns {
				_, req, _ := p.s.pushQueue.Dequeue()
				if req.Push != p.newPC {
					t.Fatalf("got push context %p, want the new one %p", req.Push, p.newPC)
				}
			}
		})
	}
}

// The reverse interleaving: a forced request that already read the old push context and is stalled before
// enqueueing must keep a full push from publishing and queueing the new context ahead of it. Otherwise the stalled
// request could land after it and hand a proxy the old context once the new one is already being processed.
func TestFullPushWaitsForStalledOldContextPush(t *testing.T) {
	p := newBlockedPush(t)
	p.blockIn(t, func() {
		p.s.Push(&model.PushRequest{Forced: true, Reason: model.NewReasonStats(model.DebugTrigger)}, false)
	})
	done := p.assertWaits(t, "full push", func() {
		p.s.pushAndPublish(&model.PushRequest{
			ConfigsUpdated: sets.New(model.ConfigKey{Kind: kind.DestinationRule, Name: "dr", Namespace: "default"}),
		}, p.newPC)
	})
	if got := p.s.globalPushContext(); got != p.oldPC {
		t.Fatalf("full push published %p while an old-context push was in flight, want %p", got, p.oldPC)
	}
	p.finish(t)
	waitDone(t, done)
	// The two requests are merged per connection, in order: the surviving request must carry the new context.
	for range p.conns {
		_, req, _ := p.s.pushQueue.Dequeue()
		if req.Push != p.newPC || !req.Forced {
			t.Fatalf("got forced=%v push context %p, want forced on the new one %p", req.Forced, req.Push, p.newPC)
		}
	}
}

// A connection registering during a full push must not start on the old context and miss the push.
func TestRegisterConnectionWaitsForFullPush(t *testing.T) {
	p := startBlockedPush(t)
	con := createProxies(1)[0]
	con.SetID("late")
	con.proxy = &model.Proxy{
		Metadata:    &model.NodeMetadata{},
		IPAddresses: []string{"10.0.0.3"},
	}
	done := p.assertWaits(t, "registerConnection", func() { p.s.registerConnection(con) })
	p.finish(t)
	waitDone(t, done)
	if con.proxy.LastPushContext != p.newPC {
		t.Fatalf("connection started on %p, want the new push context %p", con.proxy.LastPushContext, p.newPC)
	}
}

// cacheEntry is a minimal EDS cache entry.
type cacheEntry struct{ key uint64 }

func (e cacheEntry) Type() string                         { return model.EDSType }
func (e cacheEntry) Key() any                             { return e.key }
func (e cacheEntry) DependentConfigs() []model.ConfigHash { return nil }
func (e cacheEntry) Cacheable() bool                      { return true }

// cacheWritingGenerator tries to write its output to the XDS cache the way real generators do.
type cacheWritingGenerator struct {
	cache model.XdsCache
	entry cacheEntry
	calls int
}

func (g *cacheWritingGenerator) Generate(
	_ *model.Proxy, _ *model.WatchedResource, req *model.PushRequest,
) (model.Resources, model.XdsLogDetails, error) {
	g.calls++
	res := &discovery.Resource{Name: "r"}
	g.cache.Add(g.entry, req, res)
	return model.Resources{res}, model.DefaultXdsLogDetails, nil
}

// Debug config dumps must not write to the shared XDS cache: the proxy may lag the global push context.
func TestDebugDumpDoesNotWriteCache(t *testing.T) {
	dumps := map[string]func(s *DiscoveryServer, conn *Connection){
		"getConfigDumpByResourceType": func(s *DiscoveryServer, conn *Connection) {
			s.getConfigDumpByResourceType(conn, nil, []string{v3.EndpointType})
		},
		"connectionConfigDump": func(s *DiscoveryServer, conn *Connection) {
			if _, err := s.connectionConfigDump(conn, true); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, dump := range dumps {
		t.Run(name, func(t *testing.T) {
			s := NewDiscoveryServer(model.NewEnvironment(), nil, nil)
			t.Cleanup(s.Shutdown)
			gen := &cacheWritingGenerator{cache: s.Cache, entry: cacheEntry{key: 1}}
			s.Generators[v3.EndpointType] = gen
			conn := createProxies(1)[0]
			conn.proxy = &model.Proxy{
				Metadata:         &model.NodeMetadata{},
				LastPushContext:  model.NewPushContext(),
				WatchedResources: map[string]*model.WatchedResource{v3.EndpointType: {TypeUrl: v3.EndpointType}},
			}

			// Control: the generator does write when the request carries a Start.
			_, _, _ = gen.Generate(conn.proxy, nil, &model.PushRequest{Start: time.Now()})
			if s.Cache.Get(gen.entry) == nil {
				t.Fatal("test setup: the generator did not write to the cache for a request with Start")
			}
			s.Cache.ClearAll()
			gen.calls = 0

			dump(s, conn)
			if gen.calls != 1 {
				t.Fatalf("the dump called the generator %d times, want 1", gen.calls)
			}
			if s.Cache.Get(gen.entry) != nil {
				t.Fatal("the config dump wrote to the XDS cache")
			}
		})
	}
}
