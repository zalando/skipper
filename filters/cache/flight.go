package cache

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/zalando/skipper/filters"
)

// Flights coalesce concurrent misses without the cache fetching anything
// itself. On a cold miss the first request per key (the leader) registers a
// flight and goes through the proxy like any other request: all filters, load
// balancing, TLS, timeouts and metrics apply, and Response() stores the result.
// The other requests (followers) wait for the flight to end and then read
// storage again, so a follower never receives the leader's in-memory response.

const (
	stateBagFlight        = "cache:flight"          // *flightHandle, parked by the leader
	stateBagFlightAttempt = "cache:flight-attempt"  // int, follower wake-ups so far
	stateBagFlightGaveUp  = "cache:flight-gave-up"  // bool, proceed to the proxy without joining a flight
	stateBagFlightStale   = "cache:flight-stale-ok" // bool, the flight ended with an origin error covered by the stored copy

	maxFlightAttempts    = 3
	defaultFlightMaxWait = 5 * time.Second
)

type flightOutcome int

const (
	flightAborted     flightOutcome = iota // error, 5xx, disconnect: nothing useful stored; followers may retry as leader
	flightStored                           // entry stored
	flightStaleServed                      // origin error replaced by the stored copy; followers are served that copy
	flightUncacheable                      // healthy response that is not storable; followers go to the proxy concurrently
)

type flight struct {
	done    chan struct{}
	started time.Time
	outcome flightOutcome // written before close(done)
}

type flightMap struct {
	mu      sync.Mutex
	m       map[string]*flight
	maxWait time.Duration
}

func newFlightMap(maxWait time.Duration) *flightMap {
	if maxWait <= 0 {
		maxWait = defaultFlightMaxWait
	}
	return &flightMap{m: make(map[string]*flight), maxWait: maxWait}
}

// join returns the live flight for key, or registers a new one and reports
// leader=true. A flight older than 2*maxWait is considered leaked and replaced.
func (fm *flightMap) join(key string) (fl *flight, leader bool) {
	fm.mu.Lock()
	defer fm.mu.Unlock()
	if fl, ok := fm.m[key]; ok && time.Since(fl.started) < 2*fm.maxWait {
		return fl, false
	}
	fl = &flight{done: make(chan struct{}), started: time.Now()}
	fm.m[key] = fl
	return fl, true
}

type flightHandle struct {
	fm   *flightMap
	key  string
	fl   *flight
	once sync.Once
}

// release is idempotent. The entry must already be stored when it is called,
// so that a follower that wakes up finds it.
func (h *flightHandle) release(o flightOutcome) {
	h.once.Do(func() {
		h.fm.mu.Lock()
		if h.fm.m[h.key] == h.fl {
			delete(h.fm.m, h.key)
		}
		h.fm.mu.Unlock()
		h.fl.outcome = o
		close(h.fl.done)
	})
}

// lead parks the flight handle in the state bag and returns without serving,
// so the proxy fetches from the backend and Response() stores and releases.
func (f *cacheFilter) lead(ctx filters.FilterContext, key string, fl *flight) {
	h := &flightHandle{fm: f.flights, key: key, fl: fl}
	ctx.StateBag()[stateBagFlight] = h
	// When the proxy exits with an error (backend unreachable, circuit breaker
	// open) cache() gets Response() with the response that the proxy built
	// (HandleErrorResponse), which is never stored. When there is no response at
	// all (panic in a request filter), net/http cancels the request context when
	// ServeHTTP returns, which releases the flight so that followers do not wait
	// for it. release is idempotent: on the normal path Response() has already
	// released it.
	context.AfterFunc(ctx.Request().Context(), func() { h.release(flightAborted) })
	// The origin response is stored for everybody: do not let one client's
	// validators turn it into a body-less 304.
	ctx.Request().Header.Del("If-None-Match")
	ctx.Request().Header.Del("If-Modified-Since")
}

// flightMiss handles a miss: the first request per key leads and goes through
// the proxy, the others wait for its flight, bounded by the max wait and by
// their own request context, and then read storage again. When the wait times
// out and stored is the expired entry for the key, the follower is served it
// (STALE) instead of going to the backend; stored is nil on a cold miss.
func (f *cacheFilter) flightMiss(ctx filters.FilterContext, key string, stored *Entry, reqDir requestCacheDirectives) {
	if ctx.Request().Method != http.MethodGet {
		return
	}
	bag := ctx.StateBag()
	if gaveUp, _ := bag[stateBagFlightGaveUp].(bool); gaveUp {
		return
	}
	attempts, _ := bag[stateBagFlightAttempt].(int)
	fl, leader := f.flights.join(key)
	if leader {
		if attempts > 0 {
			f.metrics.IncCounter("cache.flight_takeover")
		}
		f.lead(ctx, key, fl)
		return
	}
	bag[stateBagFlightAttempt] = attempts + 1

	start := time.Now()
	timer := time.NewTimer(f.flights.maxWait)
	defer timer.Stop()
	select {
	case <-fl.done:
		f.metrics.MeasureSince("cache.flight_wait_duration", start)
	case <-ctx.Request().Context().Done():
		return // client gone; the proxy will fail the request
	case <-timer.C:
		bag[stateBagFlightGaveUp] = true
		f.metrics.IncCounter("cache.flight_wait_timeout")
		if stored != nil && f.serveStored(ctx, stored, reqDir) {
			f.metrics.IncCounter("cache.flight_wait_stale")
		}
		return
	}
	switch fl.outcome {
	case flightStaleServed:
		bag[stateBagFlightStale] = true
	case flightAborted:
		// Retry as the next leader, a bounded number of times.
		if attempts+1 >= maxFlightAttempts {
			bag[stateBagFlightGaveUp] = true
		}
	default:
		bag[stateBagFlightGaveUp] = true
	}
	f.Request(ctx) // read storage again: serve the hit, or lead, or proceed
}

// canStandInForError reports whether the entry can be served in place of an
// origin error (RFC 5861 §4): it is not itself an error, its own headers allow
// serving it stale, and it expired no longer ago than the stale-if-error
// window. The client's max-stale does not apply: the origin failed.
func (f *cacheFilter) canStandInForError(e *Entry) bool {
	return f.staleIfError > 0 && e.StatusCode < http.StatusInternalServerError &&
		time.Since(e.CreatedAt)-e.TTL <= f.staleIfError && staleAllowed(e)
}

// staleIfErrorEntry returns the stored entry for key if it can stand in for an
// origin error. The entry is read again from storage: the flight leader's
// request found it expired, and the origin response has not replaced it.
func (f *cacheFilter) staleIfErrorEntry(ctx filters.FilterContext, key string) *Entry {
	if f.staleIfError <= 0 || ctx.Request().Method != http.MethodGet {
		return nil
	}
	st, err := f.storage.GetSilent(ctx.Request().Context(), key)
	if err != nil || st == nil || !f.canStandInForError(st) {
		return nil
	}
	return st
}

// replaceWithStale turns rsp, an origin or proxy error, into the stored copy.
func (f *cacheFilter) replaceWithStale(rsp *http.Response, st *Entry) {
	if rsp.Body != nil {
		rsp.Body.Close()
	}
	rsp.StatusCode = st.StatusCode
	rsp.Header = st.Header.Clone()
	rsp.Header.Set(cacheStatusHeader, cacheStatusStale)
	setAgeHeader(rsp, st, time.Now())
	rsp.Body = io.NopCloser(bytes.NewReader(st.Payload))
	rsp.ContentLength = int64(len(st.Payload))
	f.metrics.IncCounter("cache.stale_if_error")
}

// originUnavailable reports whether a proxy-built error means that the origin
// could not be reached or did not answer in time: 502 (connection refused or
// failed), 503 (circuit breaker open) and 504 (timeout). Other codes, such as
// 499, 4xx and 500, are not substituted.
func originUnavailable(code int) bool {
	return code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
}

// failureStatus reports the origin statuses that must not replace a last-good
// entry.
func failureStatus(status int) bool {
	switch status {
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// lastGood reports whether e is a stored response worth keeping over a failure.
func lastGood(e *Entry) bool {
	return e != nil && e.StatusCode < http.StatusInternalServerError
}

// bodyTruncated reports whether the body is shorter or longer than the
// Content-Length that the origin announced.
func bodyTruncated(h http.Header, body []byte) bool {
	cl := h.Get("Content-Length")
	if cl == "" {
		return false
	}
	n, err := strconv.ParseInt(cl, 10, 64)
	return err != nil || n < 0 || int64(len(body)) != n
}

// HandleErrorResponse opts in to Response() when the proxy exits with an
// error, so that a stored copy can stand in for an unavailable origin and the
// flight is released. Responses built by the proxy are never stored.
func (f *cacheFilter) HandleErrorResponse() bool { return true }
