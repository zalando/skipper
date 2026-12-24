package cache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/metrics"
	skpnet "github.com/zalando/skipper/net"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/singleflight"
)

const (
	Name       = filters.CacheName
	filterName = Name

	// State bag keys.
	stateBagKey         = "cache:key"
	stateBagBaseKey     = "cache:base-key"
	stateBagRequestTime = "cache:request-time"
	stateBagNoStore     = "cache:no-store"

	// revalidateHeader is set on background revalidation requests so the cache
	// filter skips the cache lookup and lets the response populate a fresh entry.
	revalidateHeader = "X-Cache-Revalidate"

	// X-Cache-Status header values.
	cacheStatusHeader = "X-Cache-Status"
	cacheStatusHit    = "HIT"
	cacheStatusMiss   = "MISS"
	cacheStatusStale  = "STALE"

	// revalQueueSize is the capacity of the shared revalidation job queue.
	// Sized to absorb short bursts; jobs are dropped (with reval_dropped metric)
	// if the worker cannot keep up.
	revalQueueSize = 256
)

// Options configures the cache filter.
type Options struct {
	MaxBytes   int64            // maximum number of bytes the in-process LRU (L1) is allowed to hold across all cached entries
	ListenAddr string           // Skipper's own address; revalidation requests loop back through it so the full filter chain runs
	NetOpts    skpnet.Options   // HTTP client options for background worker that re-fetches stale entries from origin
	L2Client   L2Client         // optional L2 cache; nil = in-process LRU only
	IsNoL2Err  func(error) bool // returns true if no L2Client error
	L1TTL      time.Duration    // max TTL for write-through L1 warming; 0 = write-around
	Metrics    metrics.Metrics  // nil defaults to metrics.Default

	// FlightMaxWait bounds how long a follower waits for a flight; 0 = 5s.
	FlightMaxWait time.Duration
}

// filterCacheKey identifies a unique cache filter configuration for registry lookup.
// Routes with identical configuration share the same cacheFilter instance.
type filterCacheKey struct {
	ttl          time.Duration
	errorTTL     time.Duration
	staleIfError time.Duration
	keyHeaders   string // canonical: sorted, comma-joined
	rfcMode      bool
}

type cacheSpec struct {
	maxBytes   int64
	listenAddr string
	client     *skpnet.Client
	storage    Storage     // shared across all filter instances
	lruStorage *LRUStorage // always non-nil; direct reference to L1, even when storage is L2Storage
	metrics    metrics.Metrics
	revalJobs  chan revalJob
	ctx        context.Context
	cancel     context.CancelFunc
	bgWg       sync.WaitGroup
	closeOnce  sync.Once
	muFilter   sync.Mutex
	filters    map[filterCacheKey]*cacheFilter
	flights    *flightMap
}

// statusCodeClass buckets an HTTP status code for the cache.result_total
// code_class label.
func statusCodeClass(code int) string {
	switch {
	case code >= 200 && code < 300:
		return "2xx"
	case code >= 400 && code < 500:
		return "4xx"
	case code >= 500 && code < 600:
		return "5xx"
	default:
		return "other"
	}
}

// NewCacheFilter returns a Spec for the cache() filter. maxBytes is the
// in-memory storage budget for the shared LRU cache backing all filter
// instances created from this Spec.
// listenAddr is Skipper's own listener address (e.g. ":9090"); revalidation
// requests are sent back through Skipper so the full filter chain runs.
//
// Route usage (RFC mode — upstream Cache-Control is fully authoritative):
//
//	-> cache() -> "https://example.org"
//
// Route usage (force mode — operator TTL is authoritative, upstream directives ignored):
//
//	-> cache("5m", "15s", "30s") -> "https://example.org"
//
// Combining force mode with stale-if-error:
//
//	-> cache("5m", "15s", "30s", "60s") -> "https://example.org"
func NewCacheFilter(opts Options) filters.Spec {
	if opts.Metrics == nil {
		opts.Metrics = metrics.Default
	}

	m := opts.Metrics
	lru := NewLRUStorage(opts.MaxBytes, func() {
		m.IncCounter("cache.lru_eviction")
	}, m)

	var store Storage = lru
	if opts.L2Client != nil {
		store = NewL2Storage(opts.L2Client, lru, m, opts.L1TTL, opts.IsNoL2Err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	spec := &cacheSpec{
		maxBytes:   opts.MaxBytes,
		listenAddr: opts.ListenAddr,
		client:     skpnet.NewClient(opts.NetOpts),
		storage:    store,
		lruStorage: lru,
		metrics:    m,
		revalJobs:  make(chan revalJob, revalQueueSize),
		ctx:        ctx,
		cancel:     cancel,
		filters:    make(map[filterCacheKey]*cacheFilter),
	}

	spec.flights = newFlightMap(opts.FlightMaxWait)

	// Start shared background goroutines (one worker + one scraper for all filter instances)
	spec.bgWg.Add(2)
	go spec.revalidationWorker()
	go spec.updateMetrics()

	return spec
}

func (s *cacheSpec) Name() string { return filterName }

// Close shuts down the background revalidation worker and metrics scraper.
// Safe to call multiple times.
func (s *cacheSpec) Close() error {
	s.closeOnce.Do(func() {
		s.cancel() // signals both goroutines to stop via ctx.Done()
		s.bgWg.Wait()
		s.client.Close() // tear down transport after all in-flight revalidation fetches complete
	})
	return nil
}

func (s *cacheSpec) CreateFilter(args []any) (filters.Filter, error) {
	// Valid arg counts:
	//   0, 1           → RFC mode: cache() or cache(keyHeaders)
	//   2, 3, 4        → force mode: ttl, errorTTL[, staleIfError[, keyHeaders]]
	var (
		rfcMode                     bool
		ttl, errorTTL, staleIfError time.Duration
		keyHeaders                  []string
		err                         error
	)
	switch {
	case len(args) <= 1:
		rfcMode = true
		keyHeaders, err = parseRFCModeArgs(args)
	case len(args) >= 2 && len(args) <= 4:
		var fc forceModeConfig
		fc, err = parseForceModeArgs(args)
		ttl, errorTTL, staleIfError, keyHeaders = fc.ttl, fc.errorTTL, fc.staleIfError, fc.keyHeaders
	default:
		err = fmt.Errorf("cache: expected 0, 1, or 2-4 args (RFC: [keyHeaders]; force: ttl, errorTTL[, staleIfError[, keyHeaders]]), got %d: %w%s", len(args), filters.ErrInvalidFilterParameters, swrWindowRemovedHint)
	}
	if err != nil {
		return nil, err
	}

	sort.Strings(keyHeaders) // canonical order for registry key
	fk := filterCacheKey{
		ttl:          ttl,
		errorTTL:     errorTTL,
		staleIfError: staleIfError,
		keyHeaders:   strings.Join(keyHeaders, ","),
		rfcMode:      rfcMode,
	}

	s.muFilter.Lock()
	defer s.muFilter.Unlock()
	if cf, ok := s.filters[fk]; ok {
		return cf, nil
	}

	cf := &cacheFilter{
		storage:      s.storage,
		lruStorage:   s.lruStorage,
		listenAddr:   s.listenAddr,
		ttl:          ttl,
		errorTTL:     errorTTL,
		staleIfError: staleIfError,
		rfcMode:      rfcMode,
		metrics:      s.metrics,
		keyHeaders:   keyHeaders,
		revalJobs:    s.revalJobs, // use spec-level shared channel
		ctx:          s.ctx,       // cancelled when spec shuts down
		flights:      s.flights,
	}

	cf.fetch = s.client.Do
	s.filters[fk] = cf
	return cf, nil
}

// parseRFCModeArgs handles cache() and cache(keyHeaders) — 0 or 1 argument.
// RFC mode has no other configurable knobs: upstream Cache-Control is
// authoritative.
func parseRFCModeArgs(args []any) ([]string, error) {
	if len(args) == 0 {
		return nil, nil
	}
	raw, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("cache: arg 0 (keyHeaders): expected string, got %T: %w", args[0], filters.ErrInvalidFilterParameters)
	}
	return canonicalKeyHeaders(raw), nil
}

// forceModeConfig holds the parsed arguments for force mode.
type forceModeConfig struct {
	ttl, errorTTL, staleIfError time.Duration
	keyHeaders                  []string
}

// swrWindowRemovedHint explains the force-mode signature change. The
// swrWindow argument that used to be the third one was removed.
const swrWindowRemovedHint = ": the swrWindow argument was removed, force mode is now cache(ttl, errorTTL[, staleIfError[, keyHeaders]])"

// parseForceModeArgs handles cache(ttl, errorTTL[, staleIfError[, keyHeaders]])
// — 2 to 4 arguments. Force mode: operator-supplied values are authoritative;
// upstream Cache-Control freshness directives are ignored.
func parseForceModeArgs(args []any) (c forceModeConfig, err error) {
	c.ttl, err = toDuration(args[0])
	if err != nil {
		return forceModeConfig{}, fmt.Errorf("cache: arg 0 (ttl): %v: %w", err, filters.ErrInvalidFilterParameters)
	}

	c.errorTTL, err = toDuration(args[1])
	if err != nil {
		return forceModeConfig{}, fmt.Errorf("cache: arg 1 (errorTTL): %v: %w", err, filters.ErrInvalidFilterParameters)
	}

	if len(args) >= 3 {
		c.staleIfError, err = toDurationAllowZero(args[2])
		if err != nil {
			return forceModeConfig{}, fmt.Errorf("cache: arg 2 (staleIfError): %v: %w", err, filters.ErrInvalidFilterParameters)
		}
	}

	if len(args) == 4 {
		raw, ok := args[3].(string)
		if !ok {
			return forceModeConfig{}, fmt.Errorf("cache: arg 3 (keyHeaders): expected string, got %T: %w", args[3], filters.ErrInvalidFilterParameters)
		}
		// In the old form the fourth argument was staleIfError. A duration is
		// not a header name, so this is a route written for the old
		// signature: refuse it rather than use its values shifted by one.
		if _, err := time.ParseDuration(raw); err == nil {
			return forceModeConfig{}, fmt.Errorf("cache: arg 3 (keyHeaders): %q is a duration: %w%s", raw, filters.ErrInvalidFilterParameters, swrWindowRemovedHint)
		}
		c.keyHeaders = canonicalKeyHeaders(raw)
	}

	return c, nil
}

// canonicalKeyHeaders splits a comma-separated header-name list into
// canonical form. Shared by RFC-mode (1-arg) and force-mode (5-arg) keyHeaders
// parsing — the only part of arg parsing that's genuinely common to both modes.
func canonicalKeyHeaders(raw string) []string {
	var keyHeaders []string
	for h := range strings.SplitSeq(raw, ",") {
		if name := strings.TrimSpace(h); name != "" {
			keyHeaders = append(keyHeaders, http.CanonicalHeaderKey(name))
		}
	}
	return keyHeaders
}

// revalidationWorker is the single background goroutine (spec-level, shared across
// all filter instances) that processes revalidation jobs sequentially. It calls
// the per-instance doRevalidate method to respect each route's configuration.
func (s *cacheSpec) revalidationWorker() {
	defer s.bgWg.Done()
	for {
		select {
		case job := <-s.revalJobs:
			if job.filter != nil {
				s.metrics.MeasureSince("cache.reval_wait_duration", job.enqueuedAt)
				start := time.Now()
				job.filter.doRevalidate(job.key, job.req, job.backendURL, job.outgoingHost)
				s.metrics.MeasureSince("cache.reval_duration", start)
			}
		case <-s.ctx.Done():
			return
		}
	}
}

const lruBytesScrapeInterval = 10 * time.Second

// updateMetrics periodically updates the lru_bytes gauge so it stays current
// even when no evictions occur. It's spec-level and shared across all filter instances.
func (s *cacheSpec) updateMetrics() {
	defer s.bgWg.Done()
	ticker := time.NewTicker(lruBytesScrapeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.metrics.UpdateGauge("cache.lru_bytes", float64(s.lruStorage.lru.Bytes()))
			s.metrics.UpdateGauge("cache.reval_queue_depth", float64(len(s.revalJobs)))
		case <-s.ctx.Done():
			return
		}
	}
}

type revalJob struct {
	key          string
	req          *http.Request // cloned via Request.Clone
	backendURL   string        // non-empty: dial here directly instead of looping through listenAddr
	outgoingHost string        // Host header to send with backendURL; see revalidationDispatch
	filter       *cacheFilter  // instance whose doRevalidate to call
	enqueuedAt   time.Time     // wall-clock time the job entered the queue; used to measure wait time
}

// cacheFilter does not implement filters.FilterCloser. The routing layer calls
// Close() on every FilterCloser when a route is invalidated; because all
// goroutines and shared resources are owned by cacheSpec, closing them here
// would be destructive. Lifecycle is managed exclusively by cacheSpec.Close().
type cacheFilter struct {
	storage      Storage
	lruStorage   *LRUStorage // always non-nil; direct reference to L1, even when storage is L2Storage
	listenAddr   string
	ttl          time.Duration
	errorTTL     time.Duration
	staleIfError time.Duration
	keyHeaders   []string // request headers folded into the base cache key

	// rfcMode true: upstream Cache-Control is authoritative (cache()).
	// false: operator ttl/errorTTL are authoritative (force mode).
	rfcMode   bool
	revalSF   singleflight.Group // coalesces concurrent background revalidations per key
	revalJobs chan revalJob      // shared background revalidation queue from cacheSpec
	ctx       context.Context    // cancelled when cacheSpec shuts down
	fetch     func(*http.Request) (*http.Response, error)
	metrics   metrics.Metrics
	flights   *flightMap // see flight.go
}

// tagSpan sets cache_status and (when >= 0) cache_ttl_remaining_ms
// on the active OpenTelemetry span. No-op when no span is present.
func tagSpan(ctx filters.FilterContext, status string, ttlRemainingMs int64) {
	span := trace.SpanFromContext(ctx.Request().Context())
	if !span.SpanContext().IsValid() {
		return
	}
	span.SetAttributes(attribute.String("cache_status", status))
	if ttlRemainingMs >= 0 {
		span.SetAttributes(attribute.Int64("cache_ttl_remaining_ms", ttlRemainingMs))
	}
}

// updateLRUBytesGauge records the current per-route L1 (LRU) footprint. It
// reads f.lruStorage directly rather than f.storage, since f.storage may be
// an *L2Storage wrapping L1 — f.lruStorage is always a direct, non-nil
// reference to L1 regardless of whether L2 is configured for this route.
// Called once per request outcome (hit/miss/stale) so the gauge stays
// accurate under any traffic mix, not just hit-heavy routes.
func (f *cacheFilter) updateLRUBytesGauge(ctx filters.FilterContext) {
	if p, ok := f.metrics.(interface{ SetCacheLRUBytes(string, float64) }); ok {
		p.SetCacheLRUBytes(ctx.RouteId(), float64(f.lruStorage.lru.Bytes()))
	}
}

// Request checks the cache. On a hit it calls ctx.Serve() to short-circuit the
// backend roundtrip. An expired entry is a miss, see flightMiss. On a miss it
// stores the computed key in the state bag so Response() can populate the
// cache.
func (f *cacheFilter) Request(ctx filters.FilterContext) {
	behavior := behaviorFor(ctx.Request().Method)
	if behavior == methodBypass {
		return
	}

	// Key is built from the already-filtered request: mutations by earlier filters
	// (e.g. header stripping by auth) are intentionally reflected in the cache key.
	baseKey := cacheKey(ctx.RouteId(), ctx.Request(), f.keyHeaders)
	key := baseKey
	// GetSilent: this is an internal plumbing lookup, not a real cache decision —
	// it must not count toward hit/l1_hit/l2_hit/l2_miss/l2_get_error on every request.
	if sentinel, _ := f.storage.GetSilent(ctx.Request().Context(), "vary:"+baseKey); sentinel != nil && len(sentinel.VaryHeaders) > 0 {
		key = varyKey(baseKey, ctx.Request(), sentinel.VaryHeaders)
	}
	ctx.StateBag()[stateBagKey] = key
	ctx.StateBag()[stateBagBaseKey] = baseKey
	ctx.StateBag()[stateBagRequestTime] = time.Now()

	// Invalidating methods skip the cache lookup; Response() will invalidate using the key above.
	if behavior == methodInvalidate {
		return
	}

	// Revalidation requests bypass the cache lookup so Response() can store a
	// fresh entry. Strip the header so it never reaches the upstream.
	if ctx.Request().Header.Get(revalidateHeader) != "" {
		ctx.Request().Header.Del(revalidateHeader)
		return
	}

	reqDir := parseRequestCacheControl(ctx.Request().Header)
	var entry *Entry
	var err error
	if reqDir.onlyIfCached {
		entry, err = f.storage.Get(ctx.Request().Context(), key)
		if err != nil || entry == nil || !entry.IsUsable(time.Now()) {
			ctx.Serve(&http.Response{
				StatusCode: http.StatusGatewayTimeout,
				Header:     http.Header{cacheStatusHeader: {cacheStatusMiss}},
				Body:       http.NoBody,
			})
			return
		}
	} else if reqDir.noCache || reqDir.noStore {
		if reqDir.noStore {
			ctx.StateBag()[stateBagNoStore] = true
		}
		return
	} else {
		if ctx.Request().Context().Err() != nil {
			return
		}
		entry, err = f.storage.Get(ctx.Request().Context(), key)
	}
	if err != nil || entry == nil {
		// Cold miss: fall through to the proxy, which applies the filters written
		// after cache() and the backend handling. Response() stores the result.
		// Concurrent misses on the same key wait for the leader's flight.
		f.flightMiss(ctx, key, nil, reqDir)
		return
	}

	// An expired entry is a miss: the first request refreshes it through the
	// proxy, concurrent ones wait for it and, if the wait times out, are served
	// the stored copy (see flightMiss). With only-if-cached the stored copy is
	// served right away, the origin must not be contacted.
	if time.Now().After(entry.CreatedAt.Add(entry.TTL)) {
		if reqDir.onlyIfCached {
			if !f.serveStored(ctx, entry, reqDir) {
				ctx.Serve(&http.Response{
					StatusCode: http.StatusGatewayTimeout,
					Header:     http.Header{cacheStatusHeader: {cacheStatusMiss}},
					Body:       http.NoBody,
				})
			}
			return
		}
		// A client that accepts stale responses (max-stale) gets the stored copy.
		if reqDir.maxStale >= 0 && f.serveStored(ctx, entry, reqDir) {
			return
		}
		// The flight this request waited for ended with an origin error that the
		// stored copy covered: serve that copy instead of asking the origin again.
		if covered, _ := ctx.StateBag()[stateBagFlightStale].(bool); covered && f.canStandInForError(entry) {
			f.serveStale(ctx, entry, "cache.stale_if_error")
			return
		}
		f.flightMiss(ctx, key, entry, reqDir)
		return
	}

	// RFC 9111 §5.2.1 min-fresh.
	if reqDir.minFresh >= 0 {
		elapsed := time.Since(entry.CreatedAt)
		remaining := entry.TTL - elapsed
		if remaining < time.Duration(reqDir.minFresh)*time.Second {
			return
		}
	}

	rsp := &http.Response{
		StatusCode: entry.StatusCode,
		Header:     entry.Header.Clone(),
		Body:       io.NopCloser(bytes.NewReader(entry.Payload)),
	}
	rsp.Header.Set(cacheStatusHeader, cacheStatusHit)
	tagSpan(ctx, cacheStatusHit, max(0, entry.TTL-time.Since(entry.CreatedAt)).Milliseconds())
	setAgeHeader(rsp, entry, time.Now())
	f.metrics.IncCounter("cache.hit")
	if p, ok := f.metrics.(interface{ IncCacheResult(string, string) }); ok {
		p.IncCacheResult("hit", statusCodeClass(entry.StatusCode))
	}
	f.updateLRUBytesGauge(ctx)
	method := ctx.Request().Method
	if behaviorFor(method) == methodCacheable && evaluateConditionals(ctx.Request(), entry) {
		notModified := &http.Response{
			StatusCode: http.StatusNotModified,
			Header:     rsp.Header.Clone(),
			Body:       http.NoBody,
			Request:    ctx.Request(), // link response to originating request per net/http convention
		}
		ctx.Serve(notModified)
		return
	}
	ctx.Serve(headBodyOmitted(method, rsp))
}

// staleAllowed reports whether the entry's own response headers allow it to be
// served after it expired: not with must-revalidate, proxy-revalidate, no-cache
// or s-maxage (RFC 9111 §4.2.4, §5.2.2).
func staleAllowed(entry *Entry) bool {
	d := parseCacheControl(entry.Header)
	return !(d.mustRevalidate || d.proxyRevalidate || d.noCache || d.sMaxAge >= 0)
}

// serveStored serves an expired entry labelled STALE, without any refresh. It
// reports false, and serves nothing, when the entry must not be served stale:
// the response forbids it or the client's max-stale does not allow it.
func (f *cacheFilter) serveStored(ctx filters.FilterContext, entry *Entry, reqDir requestCacheDirectives) bool {
	if !staleAllowed(entry) {
		return false
	}
	// RFC 9111 §5.2.1 max-stale.
	if reqDir.maxStale >= 0 {
		staleness := time.Since(entry.CreatedAt) - entry.TTL
		if staleness > time.Duration(reqDir.maxStale)*time.Second {
			return false
		}
	}
	f.serveStale(ctx, entry, "cache.stale")
	return true
}

// serveStale serves the expired entry labelled STALE and counts it as counter.
func (f *cacheFilter) serveStale(ctx filters.FilterContext, entry *Entry, counter string) {
	now := time.Now()
	rsp := &http.Response{
		StatusCode: entry.StatusCode,
		Header:     entry.Header.Clone(),
		Body:       io.NopCloser(bytes.NewReader(entry.Payload)),
	}
	rsp.Header.Set(cacheStatusHeader, cacheStatusStale)
	tagSpan(ctx, cacheStatusStale, -1)
	setAgeHeader(rsp, entry, now)
	f.metrics.IncCounter(counter)
	if counter == "cache.stale" {
		if p, ok := f.metrics.(interface{ IncCacheResult(string, string) }); ok {
			p.IncCacheResult("stale", statusCodeClass(entry.StatusCode))
		}
	}
	f.updateLRUBytesGauge(ctx)
	method := ctx.Request().Method
	if behaviorFor(method) == methodCacheable && evaluateConditionals(ctx.Request(), entry) {
		ctx.Serve(&http.Response{
			StatusCode: http.StatusNotModified,
			Header:     rsp.Header.Clone(),
			Body:       http.NoBody,
			Request:    ctx.Request(), // link response to originating request per net/http convention
		})
		return
	}
	ctx.Serve(headBodyOmitted(method, rsp))
}

// Checks if this response can be persisted, or handed to a party
// that isn't the one who fetched it - background revalidation
// triggered by someone else's request
func (f *cacheFilter) storeDecision(req *http.Request, statusCode int, header http.Header, d cacheDirectives) (ttl time.Duration, store bool) {
	// Only a GET fetch carries the full representation for this key; a HEAD
	// response is body-less and must never replace or seed the GET entry.
	if req.Method != http.MethodGet {
		return 0, false
	}
	// A 304 has no body: it can confirm a stored entry but never replace it.
	if statusCode == http.StatusNotModified {
		return 0, false
	}
	// RFC mode only: no-store and private are semantic blockers (RFC 9111 §5.2.2).
	if f.rfcMode && (d.noStore || d.private) {
		return 0, false
	}
	ttl, store = f.resolveTTL(statusCode, header, d)
	if !store {
		return 0, false
	}
	// RFC 9111 §3.5, unconditional (not mode-gated) — unless Authorization is
	// already folded into the key (keyHeaders), in which case every request on
	// this key already shares the same credential.
	if req.Header.Get("Authorization") != "" && !slices.Contains(f.keyHeaders, "Authorization") && !d.public && !d.mustRevalidate {
		return 0, false
	}
	return ttl, true
}

// Response stores the upstream response in the cache, freshens HEAD entries,
// and invalidates on unsafe methods.
func (f *cacheFilter) Response(ctx filters.FilterContext) {
	rsp := ctx.Response()
	if rsp == nil {
		// The proxy exited with an error before there was a response, for
		// example on a panic in a request filter. A flight, if any, is
		// released when the request context ends.
		return
	}
	h, _ := ctx.StateBag()[stateBagFlight].(*flightHandle)
	gaveUp, _ := ctx.StateBag()[stateBagFlightGaveUp].(bool)
	stored, staleServed := false, false
	if h != nil {
		// Deferred so that the entry is in storage before any follower wakes up.
		defer func() {
			switch {
			case stored:
				h.release(flightStored)
			case staleServed:
				h.release(flightStaleServed)
			case rsp.StatusCode < http.StatusInternalServerError && ctx.Request().Context().Err() == nil:
				h.release(flightUncacheable) // healthy but not storable: followers must not queue behind it
			default:
				h.release(flightAborted)
			}
		}()
	}
	key, _ := ctx.StateBag()[stateBagKey].(string)
	if key == "" {
		return
	}

	// RFC 9111 §4.3.5: HEAD 200 freshens the stored GET entry's headers.
	// This block runs before ctx.Served() so freshening happens even when
	// Request() already served the HEAD from cache.
	if ctx.Request().Method == http.MethodHead && rsp.StatusCode == http.StatusOK {
		if stored, err := f.storage.Get(ctx.Request().Context(), key); err == nil && stored != nil {
			for k, vv := range rsp.Header {
				if bodyRelatedHeaders[k] {
					continue
				}
				stored.Header[k] = vv
			}
			if etag := rsp.Header.Get("ETag"); etag != "" {
				stored.ETag = etag
			}
			if lm := rsp.Header.Get("Last-Modified"); lm != "" {
				stored.LastModified = lm
			}
			if err := f.storage.Set(ctx.Request().Context(), key, stored); err != nil {
				log.WithError(err).Warn("cache: Set failed (HEAD freshen)")
			}
		}
		return
	}

	// Hit or stale path: already served from cache in Request(); nothing to do.
	if ctx.Served() {
		return
	}

	// RFC 9111 §4.4: invalidate cached entry on successful unsafe method.
	// Also invalidate same-origin Location/Content-Location URIs.
	if behaviorFor(ctx.Request().Method) == methodInvalidate && rsp.StatusCode < 400 {
		if err := f.storage.Delete(ctx.Request().Context(), key); err != nil {
			log.WithError(err).Warn("cache: Delete failed (unsafe method invalidation)")
		}
		if err := f.storage.Delete(ctx.Request().Context(), "vary:"+key); err != nil {
			log.WithError(err).Warn("cache: Delete failed (vary sentinel invalidation)")
		}
		for _, hdrName := range []string{"Location", "Content-Location"} {
			if loc := rsp.Header.Get(hdrName); loc != "" && sameOrigin(ctx.Request(), loc) {
				if locKey := cacheKeyForURL(ctx.RouteId(), ctx.Request(), loc, f.keyHeaders); locKey != "" {
					if err := f.storage.Delete(ctx.Request().Context(), locKey); err != nil {
						log.WithError(err).Warn("cache: Delete failed (Location invalidation)")
					}
					if err := f.storage.Delete(ctx.Request().Context(), "vary:"+locKey); err != nil {
						log.WithError(err).Warn("cache: Delete failed (vary sentinel for Location)")
					}
				}
			}
		}
		return
	}

	// The proxy exited with an error and built the response itself (backend
	// unreachable, timeout, circuit breaker open, ...): responses from a backend
	// carry their Request, and the proxy's makeErrorResponse leaves it nil. That
	// is load-bearing here: if the proxy ever sets it, error responses would be
	// stored. Never store it. If the origin is unavailable and a stored copy can
	// stand in for it, serve that instead.
	if rsp.Request == nil {
		f.metrics.IncCounter("cache.proxy_error_skipped")
		if (h != nil || gaveUp) && originUnavailable(rsp.StatusCode) {
			if st := f.staleIfErrorEntry(ctx, key); st != nil {
				f.replaceWithStale(rsp, st)
				staleServed = true
			}
		}
		return
	}

	// RFC 5861 §4: an origin 5xx seen by a flight leader (or by a follower that
	// stopped waiting) is replaced by the stored copy while it can stand in for
	// an error, and does not overwrite that copy.
	if (h != nil || gaveUp) && rsp.StatusCode >= http.StatusInternalServerError {
		if st := f.staleIfErrorEntry(ctx, key); st != nil {
			f.replaceWithStale(rsp, st)
			staleServed = true
			return
		}
	}

	if ctx.StateBag()[stateBagNoStore] == true {
		rsp.Header.Set(cacheStatusHeader, cacheStatusMiss)
		tagSpan(ctx, cacheStatusMiss, -1)
		f.recordMiss(rsp)
		return
	}

	rsp.Header.Set(cacheStatusHeader, cacheStatusMiss)
	tagSpan(ctx, cacheStatusMiss, -1)
	f.recordMiss(rsp)

	// Vary: * means every response is unique — never cache.
	varyHeader := rsp.Header.Get("Vary")
	if varyHeader == "*" {
		return
	}

	directives := parseCacheControl(rsp.Header)
	ttl, shouldStore := f.storeDecision(ctx.Request(), rsp.StatusCode, rsp.Header, directives)
	if !shouldStore {
		return
	}
	swr := f.resolveSWR(rsp.StatusCode, directives)

	body, err := io.ReadAll(rsp.Body)
	if err != nil {
		log.WithFields(log.Fields{
			"method": ctx.Request().Method,
			"url":    ctx.Request().URL.String(),
		}).WithError(err).Warn("cache: failed to read response body, skipping cache storage")
		return
	}

	rsp.Body = io.NopCloser(bytes.NewReader(body))

	// Keep the last-good entry: a failure (500, 502, 503, 504) or a truncated
	// body does not overwrite it, so its age is not reset either.
	if bodyTruncated(rsp.Header, body) {
		return // never store a body that is shorter than announced
	}
	if failureStatus(rsp.StatusCode) {
		if st, err := f.storage.GetSilent(ctx.Request().Context(), key); err == nil && lastGood(st) {
			return
		}
	}

	baseKey, _ := ctx.StateBag()[stateBagBaseKey].(string)
	if baseKey == "" {
		baseKey = key
	}
	varyNames := parseVaryNames(varyHeader)
	storeKey := key
	if len(varyNames) > 0 {
		storeKey = varyKey(baseKey, ctx.Request(), varyNames)
		sentinel := &Entry{
			CreatedAt:            time.Now(),
			TTL:                  ttl,
			StaleWhileRevalidate: swr,
			VaryHeaders:          varyNames,
		}
		if err := f.storage.Set(ctx.Request().Context(), "vary:"+baseKey, sentinel); err != nil {
			log.WithError(err).Warn("cache: Set failed (vary sentinel)")
		}
	}

	responseTime := time.Now()
	var requestTime time.Time
	if rt, ok := ctx.StateBag()[stateBagRequestTime].(time.Time); ok {
		requestTime = rt
	} else {
		requestTime = responseTime
	}
	cia := correctedInitialAge(requestTime, responseTime, rsp.Header)
	storedHeader := rsp.Header.Clone()
	stripHopByHop(storedHeader)
	entry := &Entry{
		StatusCode:           rsp.StatusCode,
		Header:               storedHeader,
		Payload:              body,
		CreatedAt:            responseTime,
		TTL:                  ttl,
		StaleWhileRevalidate: swr,
		StaleIfError:         f.staleIfError,
		ETag:                 rsp.Header.Get("ETag"),
		LastModified:         rsp.Header.Get("Last-Modified"),
		VaryHeaders:          varyNames,
		CorrectedInitialAge:  cia,
		ResponseTime:         responseTime,
	}
	if err := f.storage.Set(ctx.Request().Context(), storeKey, entry); err != nil {
		log.WithError(err).Warn("cache: Set failed (response store)")
	} else {
		stored = true
	}
	f.updateLRUBytesGauge(ctx)
}

func (f *cacheFilter) recordMiss(rsp *http.Response) {
	f.metrics.IncCounter("cache.miss")
	if p, ok := f.metrics.(interface{ IncCacheResult(string, string) }); ok {
		p.IncCacheResult("miss", statusCodeClass(rsp.StatusCode))
	}
}

// revalidationDispatch decides how background revalidation should reach the
// origin: directly at the route's resolved backend when safe (force mode,
// static network backend — ctx.BackendUrl() non-empty), or via self-loopback
// through skipper's own listener otherwise (RFC mode, or a load-balanced /
// dynamic backend with no single resolvable URL — BackendUrl() is empty for
// both per its own doc comment).
//
// The two branches deliberately use different request objects. Direct
// dispatch uses ctx.Request() — already transformed by earlier filters
// (modPath, setRequestHeader, ...) into exactly what should be sent to the
// backend. Using the pre-filter request here would be wrong: it would send
// the client-facing path/host straight to the backend, bypassing whatever
// those filters did. The self-loopback fallback still needs revalidationRequest
// (ctx.OriginalRequest(), falling back to ctx.Request()) because it has to
// re-match a route, which requires the pre-mutation path.
//
// outgoingHost is the Host header to send with the direct-dispatch request —
// ctx.OutgoingHost() (the same value the main proxy pipeline would use for this
// route), not the client-facing Host that ctx.Request() still carries. It is
// empty for self-loopback, which must keep the client-facing Host to re-match
// a route on re-entry.
//
// Note: RFC mode always uses self-loopback, never direct dispatch, even when
// ctx.BackendUrl() is non-empty. A Response()-filter positioned after cache()
// could rewrite Cache-Control; only the self-loopback path re-runs the full
// filter chain and sees that rewritten value before doRevalidate reads it for
// TTL and stale-while-revalidate purposes (resolveTTL, resolveSWR). Direct
// dispatch would read the pre-rewrite upstream headers instead.
func revalidationDispatch(ctx filters.FilterContext, rfcMode bool) (req *http.Request, backendURL string, outgoingHost string) {
	if !rfcMode {
		if b := ctx.BackendUrl(); b != "" {
			return ctx.Request(), b, ctx.OutgoingHost()
		}
	}
	return revalidationRequest(ctx), "", ""
}

// revalidationRequest returns the request to replay for background revalidation.
// It must be ctx.OriginalRequest(), not ctx.Request(): by the time this filter's
// Request() runs, earlier filters (e.g. modPath stripping a path prefix before
// forwarding) may have already mutated ctx.Request() in place. doRevalidate loops
// the request back through skipper's own listener so the full filter chain reruns
// on it; replaying the already-mutated request can no longer match the route that
// produced that mutation, so revalidation permanently fails with a routing error
// and a stale entry (e.g. a cached error) never gets refreshed.
// ctx.OriginalRequest() can be nil per its interface contract, so fall back to
// ctx.Request() rather than passing nil into enqueueRevalidation.
func revalidationRequest(ctx filters.FilterContext) *http.Request {
	if orig := ctx.OriginalRequest(); orig != nil {
		return orig
	}
	return ctx.Request()
}

// enqueueRevalidation sends a revalidation job to the background worker.
// The request is cloned in the calling goroutine before orig is released.
// backendURL and outgoingHost, when non-empty, tell doRevalidate to dispatch
// directly to that backend using that Host header instead of looping back
// through skipper's own listener (see revalidationDispatch).
// If the queue is full the job is dropped and reval_dropped is incremented.
// The closure captures f.doRevalidate so the spec-level worker respects this route's config.
func (f *cacheFilter) enqueueRevalidation(key string, orig *http.Request, backendURL, outgoingHost string) {
	cloned := orig.Clone(context.Background())
	job := revalJob{
		key:          key,
		req:          cloned,
		backendURL:   backendURL,
		outgoingHost: outgoingHost,
		filter:       f,
		enqueuedAt:   time.Now(),
	}
	select {
	case f.revalJobs <- job:
	case <-f.ctx.Done():
		f.metrics.IncCounter("cache.reval_dropped")
	default:
		f.metrics.IncCounter("cache.reval_dropped")
	}
}

// doRevalidate revalidates key against the upstream. It sends a conditional
// request (If-None-Match / If-Modified-Since) when the stored entry carries
// validators; a 304 response reuses the stored payload and merges new headers.
// backendURL, when non-empty, is dialed directly using outgoingHost as the
// Host header, bypassing skipper's proxy pipeline (force mode, static backend
// only) - so it's invisible to MeasureBackend* metrics and the access log;
// cache.reval_backend_dispatch is incremented instead. Otherwise the request
// loops back through skipper's own listener (f.listenAddr), which is counted
// normally.
func (f *cacheFilter) doRevalidate(key string, req *http.Request, backendURL, outgoingHost string) {
	f.revalSF.Do(key, func() (any, error) { //nolint:errcheck
		if backendURL != "" {
			u, err := url.Parse(backendURL)
			if err != nil {
				f.metrics.IncCounter("cache.reval_error")
				log.WithFields(log.Fields{
					"backendURL": backendURL,
				}).WithError(err).Warn("cache: invalid backend URL for direct revalidation dispatch")
				return nil, nil
			}
			req.URL.Scheme, req.URL.Host = u.Scheme, u.Host
			// req.Host, not just req.URL.Host: net/http sends req.Host verbatim as
			// the wire Host header when set, falling back to req.URL.Host only when
			// empty. Left untouched, req.Host would still carry the client-facing
			// Host from ctx.Request() (populated by the HTTP server on the original
			// inbound request), so the real backend would see the client's Host
			// instead of the one skipper's own proxy pipeline would send for this
			// route (ctx.OutgoingHost(), applied here via outgoingHost).
			req.Host = outgoingHost
			f.metrics.IncCounter("cache.reval_backend_dispatch")
		} else {
			// revalidateHeader only matters for self-loopback: it tells this
			// filter's own Request() to skip the cache lookup when the request
			// re-enters skipper. Direct dispatch never re-enters skipper, so
			// setting it there would just leak an internal header to the real
			// origin.
			req.Header.Set(revalidateHeader, "1")
			req.URL.Scheme, req.URL.Host = "http", f.listenAddr
		}
		req.RequestURI = ""

		if stored, err := f.storage.Get(context.Background(), key); err == nil && stored != nil {
			if stored.ETag != "" {
				req.Header.Set("If-None-Match", stored.ETag)
			}
			if stored.LastModified != "" {
				req.Header.Set("If-Modified-Since", stored.LastModified)
			}
		}

		requestTime := time.Now()
		resp, err := f.fetch(req)
		if err != nil {
			f.metrics.IncCounter("cache.reval_error")
			log.WithFields(log.Fields{
				"url": req.URL.String(),
			}).WithError(err).Warn("cache: background revalidation fetch failed")
			return nil, nil
		}
		responseTime := time.Now()
		defer resp.Body.Close()

		var body []byte
		var responseHeader http.Header
		var statusCode int

		if resp.StatusCode == http.StatusNotModified {
			// Reuse stored payload and merge any updated headers from 304.
			if stored, serr := f.storage.Get(context.Background(), key); serr == nil && stored != nil {
				body = stored.Payload
				responseHeader = stored.Header.Clone()
				mergeHeaders := resp.Header.Clone()
				stripHopByHop(mergeHeaders)
				for k, vv := range mergeHeaders {
					responseHeader[k] = vv
				}
			} else {
				log.WithField("key", key).Debug("cache: revalidation received 304 but entry was evicted, skipping refresh")
				return nil, nil
			}
			statusCode = http.StatusOK
		} else {
			var rerr error
			body, rerr = io.ReadAll(resp.Body)
			if rerr != nil {
				f.metrics.IncCounter("cache.reval_error")
				log.WithFields(log.Fields{
					"url": req.URL.String(),
				}).WithError(rerr).Warn("cache: failed to read response body during background revalidation")
				return nil, nil
			}
			responseHeader = resp.Header.Clone()
			stripHopByHop(responseHeader)
			statusCode = resp.StatusCode
		}

		directives := parseCacheControl(responseHeader)
		ttl, shouldStore := f.storeDecision(req, statusCode, responseHeader, directives)
		if !shouldStore {
			return nil, nil
		}

		cia := correctedInitialAge(requestTime, responseTime, responseHeader)
		entry := &Entry{
			StatusCode:           statusCode,
			Header:               responseHeader,
			Payload:              body,
			CreatedAt:            responseTime,
			TTL:                  ttl,
			StaleWhileRevalidate: f.resolveSWR(statusCode, directives),
			StaleIfError:         f.staleIfError,
			ETag:                 responseHeader.Get("ETag"),
			LastModified:         responseHeader.Get("Last-Modified"),
			CorrectedInitialAge:  cia,
			ResponseTime:         responseTime,
		}
		if err := f.storage.Set(context.Background(), key, entry); err != nil {
			log.WithError(err).Warn("cache: Set failed (background revalidation)")
		}
		return nil, nil
	})
}

func (f *cacheFilter) ttlForStatus(status int) time.Duration {
	switch {
	case status == http.StatusOK:
		return f.ttl
	case status == http.StatusNotFound || (status >= 500 && status < 600):
		return f.errorTTL
	default:
		return 0
	}
}

// resolveTTL decides the TTL to use for a stored entry.
//
// Force mode (rfcMode==false): operator ttl/errorTTL is authoritative; upstream
// freshness directives are ignored. Semantic blockers (no-store, private) are
// ignored too — callers must gate those in RFC mode only.
//
// RFC mode (rfcMode==true): upstream Cache-Control drives TTL per RFC 9111.
// Heuristic freshness (§4.2.2) applies when no explicit directive is present.
//
// Returns (ttl, store) where store==false means the response must not be cached
// (only possible in RFC mode when no directive and heuristic yields nothing).
func (f *cacheFilter) resolveTTL(statusCode int, header http.Header, directives cacheDirectives) (ttl time.Duration, store bool) {
	if !f.rfcMode {
		// no-cache: store with TTL=0 so ETag/Last-Modified survive for conditional revalidation.
		if directives.noCache {
			return 0, true
		}
		baseTTL := f.ttlForStatus(statusCode)
		return baseTTL, baseTTL > 0
	}

	if directives.noCache {
		return 0, true
	}
	hasExplicitDirective := directives.maxAge >= 0 || directives.sMaxAge >= 0 || header.Get("Expires") != ""
	if !hasExplicitDirective {
		if h := heuristicTTL(header, directives, time.Now()); h > 0 {
			return h, true
		}
		return 0, false
	}
	// s-maxage takes precedence over max-age (RFC 9111 §5.2.2.10), then Expires.
	if directives.sMaxAge >= 0 {
		ttl = time.Duration(directives.sMaxAge) * time.Second
	} else if directives.maxAge >= 0 {
		ttl = time.Duration(directives.maxAge) * time.Second
	} else {
		ttl = capTTLByExpires(0, header, directives) // 0 = uncapped
	}
	// Store even when TTL=0 (expired/invalid Expires or max-age=0) so
	// ETag/Last-Modified are preserved for conditional revalidation (§5.2.2.4).
	return ttl, true
}

// resolveSWR decides the stale-while-revalidate window for a stored entry.
//
// Force mode (rfcMode==false): there is no window. An expired entry is a miss
// and is kept only for staleIfError.
//
// RFC mode (rfcMode==true): honors the response's stale-while-revalidate
// directive (RFC 5861 §3) when present; otherwise there is no SWR window.
func (f *cacheFilter) resolveSWR(statusCode int, directives cacheDirectives) time.Duration {
	if statusCode != http.StatusOK {
		return 0
	}
	if !f.rfcMode {
		return 0
	}
	if directives.staleWhileRevalidate >= 0 {
		return time.Duration(directives.staleWhileRevalidate) * time.Second
	}
	return 0
}

// cacheKey builds a deterministic cache key from the route ID and request.
// routeID is included so entries from different routes never collide when all
// routes share the same LRUStorage instance.
// SHA-256 is used for uniform distribution and to satisfy the lru.go requirement
// that keys passed to ShardedByteLRU are pre-hashed by the caller.
// keyHeaders is an optional list of request header names whose values are folded
// into the key, allowing per-header cache isolation (e.g. "Authorization").
func cacheKey(routeID string, r *http.Request, keyHeaders []string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\n%s://%s%s?%s", routeID, r.URL.Scheme, r.Host, r.URL.Path, r.URL.RawQuery)
	for _, name := range keyHeaders {
		fmt.Fprintf(h, "\n%s: %s", name, r.Header.Get(name))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// parseHTTPTime parses an HTTP date per RFC 9111 §4.2.
// Rejects dates with non-GMT zone abbreviations that http.ParseTime would silently
// accept with a wrong offset (RFC 850 format only; RFC 1123 already rejects non-GMT).
func parseHTTPTime(s string) (time.Time, error) {
	t, err := http.ParseTime(s)
	if err != nil {
		return time.Time{}, err
	}
	name, offset := t.Zone()
	if offset != 0 || (name != "UTC" && name != "GMT") {
		return time.Time{}, fmt.Errorf("cache: non-GMT date %q rejected", s)
	}
	return t, nil
}

// correctedInitialAge computes the corrected_initial_age per RFC 9111 §4.2.3.
// It is called once at cache-entry-creation time and stored in Entry.CorrectedInitialAge.
func correctedInitialAge(requestTime, responseTime time.Time, rspHeader http.Header) time.Duration {
	var apparentAge time.Duration
	if dateStr := rspHeader.Get("Date"); dateStr != "" {
		if dateVal, err := parseHTTPTime(dateStr); err == nil {
			if diff := responseTime.Sub(dateVal); diff > 0 {
				apparentAge = diff
			}
		}
	}
	var ageValue time.Duration
	if ageStr := rspHeader.Get("Age"); ageStr != "" {
		if v, err := strconv.ParseInt(ageStr, 10, 64); err == nil && v >= 0 {
			ageValue = time.Duration(v) * time.Second
		}
	}
	responseDelay := max(responseTime.Sub(requestTime), 0)
	correctedAgeValue := ageValue + responseDelay
	if correctedAgeValue > apparentAge {
		return correctedAgeValue
	}
	return apparentAge
}

// setAgeHeader computes and sets the Age header per RFC 9111 §4.2.3.
// For new entries (ResponseTime set), uses precise corrected_initial_age formula.
// For legacy entries (ResponseTime zero), falls back to the elapsed-time formula.
func setAgeHeader(rsp *http.Response, entry *Entry, now time.Time) {
	var age int64
	if !entry.ResponseTime.IsZero() {
		// RFC 9111 §4.2.3 precise formula.
		residentTime := max(now.Sub(entry.ResponseTime), 0)
		secs := max(int64((entry.CorrectedInitialAge + residentTime).Seconds()), 0)
		age = secs
	} else {
		elapsed := max(int64(now.Sub(entry.CreatedAt).Seconds()), 0)
		if existing := rsp.Header.Get("Age"); existing != "" {
			if v, err := strconv.ParseInt(existing, 10, 64); err == nil {
				elapsed += v
			}
		}
		age = elapsed
	}
	rsp.Header.Set("Age", strconv.FormatInt(age, 10))
}

// evaluateConditionals checks client If-None-Match / If-Modified-Since against
// a cached entry per RFC 9111 §4.3.2 / RFC 9110 §13. Returns true when the
// client condition is "not modified" (cache should respond 304).
// Only call for cacheable methods (GET, HEAD).
func evaluateConditionals(req *http.Request, entry *Entry) bool {
	if inm := req.Header.Get("If-None-Match"); inm != "" {
		return matchesETag(inm, entry.ETag)
	}
	if ims := req.Header.Get("If-Modified-Since"); ims != "" && entry.LastModified != "" {
		imsTime, err := parseHTTPTime(ims)
		if err != nil {
			return false
		}
		lmTime, err := parseHTTPTime(entry.LastModified)
		if err != nil {
			return false
		}
		return !lmTime.After(imsTime)
	}
	return false
}

// matchesETag reports whether the If-None-Match header value matches etag
// using weak comparison per RFC 9110 §8.8.3.2.
func matchesETag(ifNoneMatch, etag string) bool {
	if etag == "" {
		return false
	}
	if ifNoneMatch == "*" {
		return true
	}
	normalise := func(e string) string {
		return strings.TrimPrefix(strings.TrimSpace(e), "W/")
	}
	normEtag := normalise(etag)
	for token := range strings.SplitSeq(ifNoneMatch, ",") {
		if normalise(token) == normEtag {
			return true
		}
	}
	return false
}

// heuristicTTL returns a heuristic freshness lifetime per RFC 9111 §4.2.2:
// ttl = 0.1 * (Date - Last-Modified). Returns 0 when any explicit freshness
// directive is present, when Last-Modified is absent, or when inapplicable.
func heuristicTTL(header http.Header, d cacheDirectives, now time.Time) time.Duration {
	if d.maxAge >= 0 || d.sMaxAge >= 0 || header.Get("Expires") != "" {
		return 0
	}
	lmStr := header.Get("Last-Modified")
	if lmStr == "" {
		return 0
	}
	lm, err := parseHTTPTime(lmStr)
	if err != nil {
		return 0
	}
	ref := now
	if dateStr := header.Get("Date"); dateStr != "" {
		if t, err := parseHTTPTime(dateStr); err == nil {
			ref = t
		}
	}
	age := ref.Sub(lm)
	if age <= 0 {
		return 0
	}
	return time.Duration(float64(age) * 0.1)
}

func capTTLByExpires(ttl time.Duration, header http.Header, d cacheDirectives) time.Duration {
	if d.maxAge >= 0 || d.sMaxAge >= 0 {
		return ttl // RFC 9111 §5.3: Expires ignored when max-age or s-maxage present
	}
	exp := header.Get("Expires")
	if exp == "" {
		return ttl
	}
	t, err := parseHTTPTime(exp)
	if err != nil {
		return 0 // RFC 9111 §5.3: invalid date (incl. "0") = already expired
	}
	remaining := time.Until(t)
	if remaining <= 0 {
		return 0
	}
	if ttl == 0 || remaining < ttl { // ttl==0 means uncapped (pure RFC mode)
		return remaining
	}
	return ttl
}

type methodBehavior int

const (
	methodBypass methodBehavior = iota
	methodCacheable
	methodInvalidate
)

// behaviorFor classifies method per RFC 9111 §3 (only GET and HEAD are
// cacheable) and §4.4 (unsafe methods invalidate the cached entry).
func behaviorFor(method string) methodBehavior {
	switch method {
	case http.MethodGet, http.MethodHead:
		return methodCacheable
	case http.MethodPut, http.MethodPost, http.MethodDelete, http.MethodPatch:
		return methodInvalidate
	}
	return methodBypass
}

// headBodyOmitted returns rsp with an empty body when method is HEAD.
// RFC 9110 §9.3.2: HEAD responses must not include a message body.
func headBodyOmitted(method string, rsp *http.Response) *http.Response {
	if method != http.MethodHead {
		return rsp
	}
	out := *rsp
	out.Body = http.NoBody
	out.ContentLength = 0
	return &out
}

// bodyRelatedHeaders are omitted when freshening a GET entry from a HEAD response
// (RFC 9111 §4.3.5). These headers describe the body and are meaningless from HEAD.
var bodyRelatedHeaders = map[string]bool{
	"Content-Length":    true,
	"Content-Range":     true,
	"Transfer-Encoding": true,
}

// hopByHopHeaders are never stored in a cache entry per RFC 9111 §3.1 / RFC 9110 §7.6.1.
var hopByHopHeaders = map[string]bool{
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Te":                  true,
	"Trailer":             true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
}

// stripHopByHop removes hop-by-hop headers from h in-place.
// Also removes any header named in the Connection value per RFC 9110 §7.6.1.
func stripHopByHop(h http.Header) {
	for _, name := range h.Values("Connection") {
		for field := range strings.SplitSeq(name, ",") {
			h.Del(strings.TrimSpace(field))
		}
	}
	for name := range hopByHopHeaders {
		h.Del(name)
	}
}

func parseVaryNames(varyHeader string) []string {
	if varyHeader == "" {
		return nil
	}
	var names []string
	for p := range strings.SplitSeq(varyHeader, ",") {
		if name := strings.TrimSpace(p); name != "" {
			names = append(names, http.CanonicalHeaderKey(name))
		}
	}
	return names
}

func varyKey(base string, r *http.Request, varyHeaders []string) string {
	if len(varyHeaders) == 0 {
		return base
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s", base)
	for _, name := range varyHeaders {
		fmt.Fprintf(h, "\n%s: %s", name, r.Header.Get(name))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func toDuration(v any) (time.Duration, error) {
	s, ok := v.(string)
	if !ok {
		return 0, fmt.Errorf("expected string, got %T", v)
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	if d <= 0 {
		return 0, fmt.Errorf("duration must be positive, got %v", d)
	}
	return d, nil
}

// toDurationAllowZero is like toDuration but also accepts zero.
func toDurationAllowZero(v any) (time.Duration, error) {
	s, ok := v.(string)
	if !ok {
		return 0, fmt.Errorf("expected string, got %T", v)
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, fmt.Errorf("duration must not be negative, got %v", d)
	}
	return d, nil
}

// sameOrigin reports whether rawTarget is same-origin as base.
// Relative URIs (no host) are always treated as same-origin.
func sameOrigin(base *http.Request, rawTarget string) bool {
	u, err := url.Parse(rawTarget)
	if err != nil || u.Host == "" {
		return true
	}
	return u.Scheme == base.URL.Scheme && u.Host == base.URL.Host
}

// cacheKeyForURL builds the cache key for rawTarget resolved against base.
// routeID must match the routeID used when the entry was originally stored.
// Returns "" if rawTarget cannot be parsed.
func cacheKeyForURL(routeID string, base *http.Request, rawTarget string, keyHeaders []string) string {
	u, err := url.Parse(rawTarget)
	if err != nil {
		return ""
	}
	if u.Host == "" {
		host := base.Host
		if host == "" {
			host = base.URL.Host
		}
		u.Host = host
		u.Scheme = base.URL.Scheme
	}
	// Synthesise a minimal *http.Request so we can reuse cacheKey.
	synthetic := &http.Request{URL: u, Host: u.Host, Header: base.Header}
	return cacheKey(routeID, synthetic, keyHeaders)
}
