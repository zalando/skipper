package cache

import (
	"context"
	"net/http"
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
	stateBagFlight        = "cache:flight"         // *flightHandle, parked by the leader
	stateBagFlightAttempt = "cache:flight-attempt" // int, follower wake-ups so far
	stateBagFlightGaveUp  = "cache:flight-gave-up" // bool, proceed to the proxy without joining a flight

	maxFlightAttempts    = 3
	defaultFlightMaxWait = 5 * time.Second
)

type flightOutcome int

const (
	flightAborted     flightOutcome = iota // error, 5xx, disconnect: nothing useful stored; followers may retry as leader
	flightStored                           // entry stored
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
	// open, panic in a request filter) Response() is not called, because
	// cache() does not opt in to it, so a proxy-built error is never stored.
	// net/http cancels the request context when ServeHTTP returns, which
	// releases the flight so that followers do not wait for it. release is
	// idempotent: on the normal path Response() has already released it.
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
