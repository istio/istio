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
	"sort"
	"strconv"
	"sync"
	"time"

	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/google/uuid"
	"go.uber.org/atomic"
	"golang.org/x/time/rate"
	"google.golang.org/grpc"

	"istio.io/istio/pilot/pkg/autoregistration"
	"istio.io/istio/pilot/pkg/features"
	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/networking/core/envoyfilter"
	"istio.io/istio/pkg/cluster"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/kube/krt"
	istiolog "istio.io/istio/pkg/log"
	"istio.io/istio/pkg/maps"
	"istio.io/istio/pkg/monitoring"
	"istio.io/istio/pkg/security"
	"istio.io/istio/pkg/slices"
)

var periodicRefreshMetrics = 10 * time.Second

type DebounceOptions struct {
	// DebounceAfter is the delay added to events to wait
	// after a registry/config event for debouncing.
	// This will delay the push by at least this interval, plus
	// the time getting subsequent events. If no change is
	// detected the push will happen, otherwise we'll keep
	// delaying until things settle.
	DebounceAfter time.Duration

	// debounceMax is the maximum time to wait for events
	// while debouncing. Defaults to 10 seconds. If events keep
	// showing up with no break for this time, we'll trigger a push.
	debounceMax time.Duration

	// enableEDSDebounce indicates whether EDS pushes should be debounced.
	enableEDSDebounce bool

	// enableWDSDebounce indicates whether WDS pushes should be debounced.
	enableWDSDebounce bool
}

func (o DebounceOptions) shouldDebounce(req *model.PushRequest) bool {
	if req.Forced || len(req.ConfigsUpdated) == 0 {
		return true
	}
	for cfg := range req.ConfigsUpdated {
		switch cfg.Kind {
		case kind.Endpoints:
			if o.enableEDSDebounce {
				return true
			}
		case kind.Address:
			if o.enableWDSDebounce {
				return true
			}
		default:
			return true
		}
	}
	// Every updated kind permits bypassing debounce.
	return false
}

// DiscoveryServer is Pilot's gRPC implementation for Envoy's xds APIs
type DiscoveryServer struct {
	// Env is the model environment.
	Env *model.Environment

	// Generators allow customizing the generated config, based on the client metadata.
	// Key is the generator type - will match the Generator metadata to set the per-connection
	// default generator, or the combination of Generator metadata and TypeUrl to select a
	// different generator for a type.
	// Normal istio clients use the default generator - will not be impacted by this.
	Generators map[string]model.XdsResourceGenerator

	// Collections holds the KRT based collections when agentgateway is enabled
	Collections map[string]CollectionGenerator

	// ProxyNeedsPush is a function that determines whether a push can be completely skipped. Individual generators
	// may also choose to not send any updates.
	ProxyNeedsPush func(proxy *model.Proxy, req *model.PushRequest) (*model.PushRequest, bool)

	// concurrentPushLimit is a semaphore that limits the amount of concurrent XDS pushes.
	concurrentPushLimit chan struct{}
	// RequestRateLimit limits the number of new XDS requests allowed. This helps prevent thundering hurd of incoming requests.
	RequestRateLimit *rate.Limiter

	// InboundUpdates describes the number of configuration updates the discovery server has received
	InboundUpdates *atomic.Int64
	// CommittedUpdates describes the number of configuration updates the discovery server has
	// received, process, and stored in the push context. If this number is less than InboundUpdates,
	// there are updates we have not yet processed.
	// Note: This does not mean that all proxies have received these configurations; it is strictly
	// the push context, which means that the next push to a proxy will receive this configuration.
	CommittedUpdates *atomic.Int64

	// pushChannel is the buffer used for debouncing.
	// after debouncing the pushRequest will be sent to pushQueue
	pushChannel chan *model.PushRequest

	// pushQueue is the buffer that used after debounce and before the real xds push.
	pushQueue *PushQueue

	// pushMu makes "read or publish the global push context, drop the cache, stamp Start, enqueue to all
	// connections" atomic. Without it, concurrent pushes (un-debounced EDS/WDS, ProxyUpdate, debug push-all) and
	// connection setup can interleave with a full push, so a connection sees push contexts out of order, or a
	// request pairs an old context with a Start newer than the cache clear. The XDS cache accepts that write, and
	// since EDS/CDS cache keys don't cover DestinationRule subsets, output from a stale SidecarScope poisons
	// a key shared by all proxies.
	//
	// Only this bookkeeping runs under it; InitContext, logging, metrics and per-proxy generation do not. It is
	// taken at entry points only (pushAll, AdsPushAll, ProxyUpdate, registerConnection), never nested, and nothing
	// under it blocks on a channel. Lock order: pushMu -> cache / Env / adsClients / pushQueue locks.
	pushMu sync.Mutex

	// debugHandlers is the list of all the supported debug handlers.
	debugHandlers map[string]string

	// adsClients tracks active gRPC channels by primary proxy IP and connection ID.
	adsClients      map[string]map[string]*Connection
	numAdsClients   int
	adsClientsMutex sync.RWMutex

	// Authenticators for XDS requests. Should be same/subset of the CA authenticators.
	Authenticators []security.Authenticator

	WorkloadEntryController *autoregistration.Controller

	// serverReady indicates caches have been synced up and server is ready to process requests.
	serverReady atomic.Bool

	DebounceOptions DebounceOptions

	// Cache for XDS resources
	Cache model.XdsCache

	// JwtKeyResolver holds a reference to the JWT key resolver instance.
	JwtKeyResolver *model.JwksResolver

	// ListRemoteClusters collects debug information about other clusters this istiod reads from.
	ListRemoteClusters func() []cluster.DebugInfo

	// ClusterAliases are alias names for cluster. When a proxy connects with a cluster ID
	// and if it has a different alias we should use that a cluster ID for proxy.
	ClusterAliases map[cluster.ID]cluster.ID

	// pushVersion stores the numeric push version. This should be accessed via NextVersion()
	pushVersion atomic.Uint64

	// DiscoveryStartTime is the time since the binary started
	DiscoveryStartTime time.Time

	krtDebugger *krt.DebugHandler

	// registrations is the list of collection registrations for agentgateway, used to initialize the Collections map.
	registrations []CollectionRegistration
}

// NewDiscoveryServer creates DiscoveryServer that sources data from Pilot's internal mesh data structures
func NewDiscoveryServer(env *model.Environment, clusterAliases map[string]string, debugger *krt.DebugHandler) *DiscoveryServer {
	out := &DiscoveryServer{
		Env:                 env,
		Generators:          map[string]model.XdsResourceGenerator{},
		ProxyNeedsPush:      DefaultProxyNeedsPush,
		concurrentPushLimit: make(chan struct{}, features.PushThrottle),
		RequestRateLimit:    rate.NewLimiter(rate.Limit(features.RequestLimit), 1),
		InboundUpdates:      atomic.NewInt64(0),
		CommittedUpdates:    atomic.NewInt64(0),
		pushChannel:         make(chan *model.PushRequest, 10),
		pushQueue:           NewPushQueue(),
		debugHandlers:       map[string]string{},
		adsClients:          map[string]map[string]*Connection{},
		krtDebugger:         debugger,
		DebounceOptions: DebounceOptions{
			DebounceAfter:     features.DebounceAfter,
			debounceMax:       features.DebounceMax,
			enableEDSDebounce: features.EnableEDSDebounce,
			enableWDSDebounce: features.EnableWDSDebounce,
		},
		Cache:              env.Cache,
		DiscoveryStartTime: processStartTime,
	}

	out.ClusterAliases = make(map[cluster.ID]cluster.ID)
	for alias := range clusterAliases {
		out.ClusterAliases[cluster.ID(alias)] = cluster.ID(clusterAliases[alias])
	}

	out.initJwksResolver()

	return out
}

func (s *DiscoveryServer) InitCollections(reg ...Registration) {
	if s.Collections != nil {
		log.Debug("skipping collection initialization since Collections is already set")
		return
	}
	s.Collections = make(map[string]CollectionGenerator)
	for _, r := range reg {
		s.registrations = append(s.registrations, r(s.Collections, s.pushChannel))
	}
}

// initJwkResolver initializes the JWT key resolver to be used.
func (s *DiscoveryServer) initJwksResolver() {
	if s.JwtKeyResolver != nil {
		s.closeJwksResolver()
	}
	s.JwtKeyResolver = model.NewJwksResolver(
		model.JwtPubKeyEvictionDuration, model.JwtPubKeyRefreshInterval,
		model.JwtPubKeyRefreshIntervalOnFailure, model.JwtPubKeyRetryInterval,
	)

	// Flush cached discovery responses when detecting jwt public key change.
	s.JwtKeyResolver.PushFunc = func() {
		s.ConfigUpdate(&model.PushRequest{Reason: model.NewReasonStats(model.UnknownTrigger), Forced: true})
	}
}

// closeJwksResolver shuts down the JWT key resolver used.
func (s *DiscoveryServer) closeJwksResolver() {
	if s.JwtKeyResolver != nil {
		s.JwtKeyResolver.Close()
	}
}

// Register adds the ADS handler to the grpc server
func (s *DiscoveryServer) Register(rpcs *grpc.Server) {
	// Register v3 server
	discovery.RegisterAggregatedDiscoveryServiceServer(rpcs, s)
}

var processStartTime = time.Now()

// CachesSynced is called when caches have been synced so that server can accept connections.
func (s *DiscoveryServer) CachesSynced() {
	log.Infof("All caches have been synced up in %v, marking server ready", time.Since(s.DiscoveryStartTime))
	s.serverReady.Store(true)
}

func (s *DiscoveryServer) IsServerReady() bool {
	if features.EnableAgentgateway {
		for _, r := range s.registrations {
			if !r.HasSynced() {
				return false
			}
		}
	}
	return s.serverReady.Load()
}

func (s *DiscoveryServer) Start(stopCh <-chan struct{}) {
	go s.WorkloadEntryController.Run(stopCh)
	go s.handleUpdates(stopCh)
	go s.periodicRefreshMetrics(stopCh)
	go s.sendPushes(stopCh)
	go s.Cache.Run(stopCh)

	if features.EnableAgentgateway {
		for _, reg := range s.registrations {
			go reg.Start(stopCh)
		}
	}
}

// Push metrics are updated periodically (10s default)
func (s *DiscoveryServer) periodicRefreshMetrics(stopCh <-chan struct{}) {
	ticker := time.NewTicker(periodicRefreshMetrics)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			push := s.globalPushContext()
			model.LastPushMutex.Lock()
			if model.LastPushStatus != push {
				model.LastPushStatus = push
				push.UpdateMetrics()
				out, _ := model.LastPushStatus.StatusJSON()
				if string(out) != "{}" {
					log.Infof("Push Status: %s", string(out))
				}
			}
			model.LastPushMutex.Unlock()
		case <-stopCh:
			return
		}
	}
}

// dropCacheForRequest clears the cache in response to a push request
func (s *DiscoveryServer) dropCacheForRequest(req *model.PushRequest) {
	// If we don't know what updated, cannot safely cache. Clear the whole cache
	if req.Forced {
		s.Cache.ClearAll()
	} else {
		// Otherwise, just clear the updated configs
		s.Cache.Clear(req.ConfigsUpdated)
	}
}

// dropUnreferencedCredentialPush reports whether req only updates Secrets and ConfigMaps that no connected proxy
// references, so the push can be dropped. In that case it clears the cache entries of the updated configs, which
// would otherwise happen as part of the push. It runs once per debounced push, not per informer event.
func (s *DiscoveryServer) dropUnreferencedCredentialPush(req *model.PushRequest) bool {
	// Debounce merges requests, so a request that also carries address or waypoint updates must not be dropped.
	if req.Forced || len(req.ConfigsUpdated) == 0 || len(req.AddressesUpdated) > 0 || len(req.WaypointsUpdated) > 0 {
		return false
	}
	for key := range req.ConfigsUpdated {
		if key.Kind != kind.Secret && key.Kind != kind.ConfigMap {
			return false
		}
	}
	// Clear before checking proxies, so a racing subscription is either pushed or generated from fresh data.
	s.dropCacheForRequest(req)
	push := s.globalPushContext()
	for _, con := range s.AllClients() {
		if con.proxy == nil {
			return false
		}
		for key := range req.ConfigsUpdated {
			if proxyDependentOnConfig(con.proxy, key, push) {
				return false
			}
		}
	}
	skippedCredentialPushes.Increment()
	if log.DebugEnabled() {
		log.Debugf("dropping push for %v: not referenced by any connected proxy", configsUpdated(req))
	}
	return true
}

// Push is called to push changes on config updates using ADS. When
// initializePushContext is false will reuse the current push context
// instead of initializing a new one.
func (s *DiscoveryServer) Push(req *model.PushRequest, initializePushContext bool) {
	if features.ScopedCredentialPushes && s.dropUnreferencedCredentialPush(req) {
		return
	}
	if !initializePushContext {
		s.pushCurrent(req)
		return
	}

	// Reset the status during the push.
	oldPushContext := s.globalPushContext()
	if oldPushContext != nil {
		oldPushContext.OnConfigChange()
		// Push the previous push Envoy metrics.
		envoyfilter.RecordMetrics()
	}
	// PushContext is reset after a config change. Previous status is
	// saved.
	t0 := time.Now()
	versionLocal := s.NextVersion()
	push := s.initPushContext(req, oldPushContext, versionLocal)
	initContextTime := time.Since(t0)
	log.Debugf("InitContext %v for push took %s", versionLocal, initContextTime)
	pushContextInitTime.Record(initContextTime.Seconds())

	s.pushAndPublish(req, push)
}

// pushAndPublish publishes next as the global push context and sends req to every connection. The cache clear,
// publish, req.Start and enqueue loop all run under pushMu, which keeps each connection's queue order equal to push
// context order and (req.Push, req.Start) consistent with the clear. Logging and metrics stay outside the lock.
func (s *DiscoveryServer) pushAndPublish(req *model.PushRequest, next *model.PushContext) {
	s.pushMu.Lock()
	// Clear before publishing, then stamp Start (in startPushLocked): a cache write stamped before the clear is
	// dropped, and anything stamped after it is built from the new context.
	s.dropCacheForRequest(req)
	s.Env.SetPushContext(next)
	req.Push = next
	s.startPushLocked(req)
	s.pushMu.Unlock()

	s.recordPush(req)
}

// pushCurrent sends req to every connection using the current global push context, under pushMu like
// pushAndPublish, without publishing a new one.
func (s *DiscoveryServer) pushCurrent(req *model.PushRequest) {
	s.pushMu.Lock()
	s.dropCacheForRequest(req)
	req.Push = s.globalPushContext()
	s.startPushLocked(req)
	s.pushMu.Unlock()

	s.recordPush(req)
}

func nonce(noncePrefix string) string {
	return noncePrefix + uuid.New().String()
}

// Returns the global push context. This should be used with caution; generally the proxy-specific
// PushContext should be used to get the current state in the context of a single proxy. This should
// only be used for "global" lookups, such as initiating a new push to all proxies.
func (s *DiscoveryServer) globalPushContext() *model.PushContext {
	return s.Env.PushContext()
}

var pushLog = istiolog.RegisterScope("push", "logs details about why Istio is triggering a push")

// ConfigUpdate implements ConfigUpdater interface, used to request pushes.
func (s *DiscoveryServer) ConfigUpdate(req *model.PushRequest) {
	if features.EnableUnsafeAssertions {
		if model.HasConfigsOfKind(req.ConfigsUpdated, kind.Service) {
			panic("assertion failed kind.Service can not be set in ConfigKey")
		}
	}
	if model.HasConfigsOfKind(req.ConfigsUpdated, kind.Address) {
		// This is a bit like clearing EDS cache on EndpointShard update. Because Address
		// types are fetched dynamically, they are not part of the same protections, so we need to clear
		// the cache.
		s.Cache.ClearAll()
	}
	inboundConfigUpdates.Increment()
	s.InboundUpdates.Inc()
	if pushLog.DebugEnabled() && !model.OnlyHasConfigsOfKind(req.ConfigsUpdated, kind.Endpoints) {
		configs := slices.Sort(slices.Map(req.ConfigsUpdated.UnsortedList(), model.ConfigKey.String))
		reasons := maps.Keys(req.Reason)
		pushLog.Debugf("push triggered configs=%v reasons=%v", configs, reasons)
	}
	s.pushChannel <- req
}

// Debouncing and push request happens in a separate thread, it uses locks
// and we want to avoid complications, ConfigUpdate may already hold other locks.
// handleUpdates processes events from pushChannel
// It ensures that at minimum minQuiet time has elapsed since the last event before processing it.
// It also ensures that at most maxDelay is elapsed between receiving an event and processing it.
func (s *DiscoveryServer) handleUpdates(stopCh <-chan struct{}) {
	debounce(s.pushChannel, stopCh, s.DebounceOptions, s.Push, s.CommittedUpdates)
}

// The debounce helper function is implemented to enable mocking
func debounce(
	ch chan *model.PushRequest, stopCh <-chan struct{}, opts DebounceOptions,
	pushFn func(req *model.PushRequest, initializePushContext bool), updateSent *atomic.Int64,
) {
	var timeChan <-chan time.Time
	var startDebounce time.Time
	var lastConfigUpdateTime time.Time

	pushCounter := 0
	debouncedEvents := 0

	// Keeps track of the push requests. If updates are debounce they will be merged.
	var req *model.PushRequest

	free := true
	freeCh := make(chan struct{}, 1)

	push := func(req *model.PushRequest, debouncedEvents int, startDebounce time.Time) {
		pushFn(req, true)
		updateSent.Add(int64(debouncedEvents))
		debounceTime.Record(time.Since(startDebounce).Seconds())
		freeCh <- struct{}{}
	}

	pushWorker := func() {
		eventDelay := time.Since(startDebounce)
		quietTime := time.Since(lastConfigUpdateTime)
		// it has been too long or quiet enough
		if eventDelay >= opts.debounceMax || quietTime >= opts.DebounceAfter {
			if req != nil {
				pushCounter++
				if req.ConfigsUpdated == nil {
					log.Infof("Push debounce stable[%d] %d for reason %s: %v since last change, %v since last push, forced=%v",
						pushCounter, debouncedEvents, reasonsUpdated(req),
						quietTime, eventDelay, req.Forced)
				} else {
					log.Infof("Push debounce stable[%d] %d for config %s: %v since last change, %v since last push, forced=%v",
						pushCounter, debouncedEvents, configsUpdated(req),
						quietTime, eventDelay, req.Forced)
				}
				free = false
				go push(req, debouncedEvents, startDebounce)
				req = nil
				debouncedEvents = 0
			}
		} else {
			timeChan = time.After(opts.DebounceAfter - quietTime)
		}
	}

	// Un-debounced EDS/WDS pushes bypass the debounce timer, but at most one push per lane is in flight at a time.
	// Events arriving while a push is running are merged into a single pending request, which is pushed as soon
	// as the running push completes. Endpoints-only requests have their own lane so they are never merged with
	// Address requests, which would lose EDS-only optimizations (skipping computeProxyState, partial EDS pushes).
	edsLane := newFastLane("eds")
	wdsLane := newFastLane("wds")

	startFast := func(l *fastLane) {
		if !l.free || l.req == nil {
			return
		}
		l.free = false
		req, events := l.req, l.events
		l.req, l.events = nil, 0
		l.eventsPerPush.Record(float64(events))
		if events > 1 {
			log.Debugf("Push bypassing debounce (%s) with %d merged events for config %s", l.name, events, configsUpdated(req))
		}
		go func() {
			pushFn(req, false)
			updateSent.Add(int64(events))
			l.freeCh <- struct{}{}
		}()
	}

	for {
		select {
		case <-freeCh:
			free = true
			pushWorker()
		case <-edsLane.freeCh:
			edsLane.free = true
			startFast(edsLane)
		case <-wdsLane.freeCh:
			wdsLane.free = true
			startFast(wdsLane)
		case r := <-ch:
			// If reason is not set, record it as an unknown reason
			if len(r.Reason) == 0 {
				r.Reason = model.NewReasonStats(model.UnknownTrigger)
			}
			if !opts.shouldDebounce(r) {
				// Trigger EDS and/or WDS pushes immediately, reusing the current push context.
				// If a push is already in flight on this lane, merge into the pending request instead.
				l := edsLane
				if model.HasConfigsOfKind(r.ConfigsUpdated, kind.Address) {
					l = wdsLane
				}
				l.req = l.req.Merge(r)
				l.events++
				startFast(l)
				continue
			}

			lastConfigUpdateTime = time.Now()
			if debouncedEvents == 0 {
				timeChan = time.After(opts.DebounceAfter)
				startDebounce = lastConfigUpdateTime
			}
			debouncedEvents++

			req = req.Merge(r)
		case <-timeChan:
			if free {
				pushWorker()
			}
		case <-stopCh:
			return
		}
	}
}

// fastLane tracks un-debounced pushes of one kind (EDS or WDS). It is only accessed from the debounce goroutine,
// except for freeCh, which the push goroutine signals when it completes.
type fastLane struct {
	name string
	// req is the pending request, merged from all events received while a push was in flight.
	req *model.PushRequest
	// events is the number of events merged into req.
	events int
	// free is true when no push is in flight on this lane.
	free bool
	// freeCh is signaled when the in-flight push completes. Buffered so the push goroutine never blocks.
	freeCh chan struct{}
	// eventsPerPush records how many events each push carried.
	eventsPerPush monitoring.Metric
}

func newFastLane(name string) *fastLane {
	return &fastLane{
		name:          name,
		free:          true,
		freeCh:        make(chan struct{}, 1),
		eventsPerPush: debounceBypassEvents.With(typeTag.Value(name)),
	}
}

func configsUpdated(req *model.PushRequest) string {
	configs := ""
	for key := range req.ConfigsUpdated {
		configs += key.String()
		break
	}
	if len(req.ConfigsUpdated) > 1 {
		more := " and " + strconv.Itoa(len(req.ConfigsUpdated)-1) + " more configs"
		configs += more
	}
	return configs
}

func reasonsUpdated(req *model.PushRequest) string {
	var (
		reason0, reason1            model.TriggerReason
		reason0Cnt, reason1Cnt, idx int
	)
	for r, cnt := range req.Reason {
		if idx == 0 {
			reason0, reason0Cnt = r, cnt
		} else if idx == 1 {
			reason1, reason1Cnt = r, cnt
		} else {
			break
		}
		idx++
	}

	switch len(req.Reason) {
	case 0:
		return "unknown"
	case 1:
		return fmt.Sprintf("%s:%d", reason0, reason0Cnt)
	case 2:
		return fmt.Sprintf("%s:%d and %s:%d", reason0, reason0Cnt, reason1, reason1Cnt)
	default:
		return fmt.Sprintf("%s:%d and %d(%d) more reasons", reason0, reason0Cnt, len(req.Reason)-1,
			req.Reason.Count()-reason0Cnt)
	}
}

func doSendPushes(stopCh <-chan struct{}, semaphore chan struct{}, queue *PushQueue) {
	for {
		select {
		case <-stopCh:
			return
		default:
			// We can send to it until it is full, then it will block until a pushes finishes and reads from it.
			// This limits the number of pushes that can happen concurrently
			semaphore <- struct{}{}

			// Get the next proxy to push. This will block if there are no updates required.
			client, push, shuttingdown := queue.Dequeue()
			if shuttingdown {
				return
			}
			recordPushTriggers(push.Reason)
			// Signals that a push is done by reading from the semaphore, allowing another send on it.
			doneFunc := func() {
				queue.MarkDone(client)
				<-semaphore
			}

			proxiesQueueTime.Record(time.Since(push.Start).Seconds())
			var closed <-chan struct{}
			if client.deltaStream != nil {
				closed = client.deltaStream.Context().Done()
			} else {
				closed = client.StreamDone()
			}
			go func() {
				pushEv := &Event{
					pushRequest: push,
					done:        doneFunc,
				}

				select {
				case client.PushCh() <- pushEv:
					return
				case <-closed: // grpc stream was closed
					doneFunc()
					log.Infof("Client closed connection %v", client.ID())
				case <-stopCh: // unblock goroutines already in-flight so outer loop can unblock and select on stopCh to exit
					doneFunc()
					log.Infof("Push to client %v aborted due to server shutdown", client.ID())
				}
			}()
		}
	}
}

// initPushContext creates and initializes a push context. It does not publish it: pushAndPublish does that, together
// with the cache clear and the enqueue, under pushMu. Note: while this
// method is technically thread safe (there are no data races), it should not be called in parallel;
// if it is, then we may start two push context creations (say A, and B), but then write them in
// reverse order, leaving us with a final version of A, which may be incomplete.
func (s *DiscoveryServer) initPushContext(req *model.PushRequest, oldPushContext *model.PushContext, version string) *model.PushContext {
	push := model.NewPushContext()
	push.PushVersion = version
	push.JwtKeyResolver = s.JwtKeyResolver
	push.InitContext(s.Env, oldPushContext, req)
	return push
}

func (s *DiscoveryServer) sendPushes(stopCh <-chan struct{}) {
	doSendPushes(stopCh, s.concurrentPushLimit, s.pushQueue)
}

// Shutdown shuts down DiscoveryServer components.
func (s *DiscoveryServer) Shutdown() {
	s.closeJwksResolver()
	s.pushQueue.ShutDown()
}

// Clients returns all currently connected clients. This method can be safely called concurrently,
// but care should be taken with the underlying objects (ie model.Proxy) to ensure proper locking.
// This method returns only fully initialized connections; for all connections, use AllClients
func (s *DiscoveryServer) Clients() []*Connection {
	return s.clients(false)
}

// SortedClients returns all currently connected clients in an ordered manner.
// Sorting order priority is as follows: ClusterID, Namespace, ID.
func (s *DiscoveryServer) SortedClients() []*Connection {
	clients := s.Clients()
	sort.Slice(clients, func(i, j int) bool {
		if clients[i].proxy.GetClusterID().String() < clients[j].proxy.GetClusterID().String() {
			return true
		}
		if clients[i].proxy.GetNamespace() < clients[j].proxy.GetNamespace() {
			return true
		}
		return clients[i].proxy.GetID() < clients[j].proxy.GetID()
	})
	return clients
}

// AllClients returns all connected clients, per Clients, but additionally includes uninitialized connections
// Warning: callers must take care not to rely on the con.proxy field being set
func (s *DiscoveryServer) AllClients() []*Connection {
	return s.clients(true)
}

func (s *DiscoveryServer) clients(includeUninitialized bool) []*Connection {
	s.adsClientsMutex.RLock()
	defer s.adsClientsMutex.RUnlock()
	clients := make([]*Connection, 0, s.numAdsClients)
	for _, connections := range s.adsClients {
		for _, con := range connections {
			if !includeUninitialized {
				select {
				case <-con.InitializedCh():
				default:
					continue
				}
			}
			clients = append(clients, con)
		}
	}
	return clients
}

func (s *DiscoveryServer) WaitForRequestLimit(ctx context.Context) error {
	if s.RequestRateLimit.Limit() == 0 {
		// Allow opt out when rate limiting is set to 0qps
		return nil
	}
	// Give a bit of time for queue to clear out, but if not fail fast. Client will connect to another
	// instance in best case, or retry with backoff.
	wait, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return s.RequestRateLimit.Wait(wait)
}

func (s *DiscoveryServer) NextVersion() string {
	return time.Now().Format(time.RFC3339) + "/" + strconv.FormatUint(s.pushVersion.Inc(), 10)
}
