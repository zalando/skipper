package cache

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zalando/skipper/filters"
)

// Stale-if-error on the proxy path. The entry is expired (an expired entry is a
// miss), the cache() swr argument is the minimum (it is ignored), and the stale-if-error window is 10m.
const sieArgs = `cache("200ms", "5s", "1ms", "10m")`

// sieOrigin answers "good" (public, max-age=60) while healthy is true and with
// status after delay otherwise.
func sieOrigin(t *testing.T, healthy *atomic.Bool, status int, delay time.Duration) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	return flightOrigin(t, 0, func(w http.ResponseWriter, r *http.Request, n int64) {
		if healthy.Load() {
			flightOK("good")(w, r, n)
			return
		}
		time.Sleep(delay)
		w.WriteHeader(status)
		fmt.Fprint(w, "origin-error")
	})
}

func siePrime(t *testing.T, e *flightEnv, url string) {
	t.Helper()
	if r := flightGet(&http.Client{}, url); r.status != 200 || r.body != "good" || r.cache != "MISS" {
		t.Fatalf("prime: %+v", r)
	}
	time.Sleep(300 * time.Millisecond) // expired, inside stale-if-error
}

// The entry expired, the leader of the refresh gets an origin 5xx: it is served
// the stored copy, and the 5xx does not overwrite the entry (errorTTL is 5s, so
// an overwritten entry would be served as a HIT 500).
func TestFlight_F_StaleIfError_ProxyPath(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	o, calls := sieOrigin(t, &healthy, http.StatusInternalServerError, 0)
	e := newFlightProxy(t, Options{}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, sieArgs, o.URL))
	siePrime(t, e, e.proxy.URL+"/s")
	healthy.Store(false)

	leader := flightGet(&http.Client{}, e.proxy.URL+"/s")
	if leader.status != 200 || leader.body != "good" || leader.cache != "STALE" {
		t.Fatalf("leader must get the stored copy on origin 5xx: %+v", leader)
	}
	next := flightGet(&http.Client{}, e.proxy.URL+"/s")
	if next.status != 200 || next.body != "good" || next.cache != "STALE" {
		t.Fatalf("origin 5xx overwrote the stored entry: %+v", next)
	}
	if calls.Load() != 3 {
		t.Fatalf("origin calls=%d, want 3 (prime + two refresh attempts)", calls.Load())
	}
	e.requireNoOpenFlights(t)
}

// Main case, the swr argument is ignored: every refresh attempt that fails is answered with
// the stored copy.
func TestFlight_F_StaleIfError_BeyondSWR(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	o, _ := sieOrigin(t, &healthy, http.StatusServiceUnavailable, 0)
	e := newFlightProxy(t, Options{}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, sieArgs, o.URL))
	siePrime(t, e, e.proxy.URL+"/s")
	healthy.Store(false)
	for i := range 3 {
		r := flightGet(&http.Client{}, e.proxy.URL+"/s")
		if r.status != 200 || r.body != "good" || r.cache != "STALE" {
			t.Fatalf("request %d: want stored copy, got %+v", i, r)
		}
	}
	e.requireNoOpenFlights(t)
}

func TestFlight_F_StaleIfError_WindowExpired(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	o, _ := sieOrigin(t, &healthy, http.StatusServiceUnavailable, 0)
	e := newFlightProxy(t, Options{}, nil, fmt.Sprintf(`r: * -> cache("100ms", "5s", "1ms", "200ms") -> "%s";`, o.URL))
	flightGet(&http.Client{}, e.proxy.URL+"/s")
	time.Sleep(600 * time.Millisecond) // past TTL + stale-if-error
	healthy.Store(false)
	if r := flightGet(&http.Client{}, e.proxy.URL+"/s"); r.status != 503 {
		t.Fatalf("outside the stale-if-error window the origin error must pass through: %+v", r)
	}
}

// A burst after expiry against a slow, failing origin: one refresh, and every
// request, followers included, is answered with the stored copy. Followers of a
// flight that ended with the stored copy do not ask the origin again.
func TestFlight_F_StaleIfError_FollowersGetStoredCopy(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	o, calls := sieOrigin(t, &healthy, http.StatusInternalServerError, 400*time.Millisecond)
	e := newFlightProxy(t, Options{}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, sieArgs, o.URL))
	siePrime(t, e, e.proxy.URL+"/s")
	healthy.Store(false)

	res := flightBurst(10, e.proxy.URL+"/s", nil)
	got := flightCountBy(res, statusOf)
	if got["STALE/good"] != 10 {
		t.Fatalf("want 10 x STALE/good, got %v", got)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("origin calls=%d, want 2 (prime + one refresh)", n)
	}
	e.requireNoOpenFlights(t)
}

// A follower that stopped waiting and went to the backend itself is covered too:
// here a client with max-stale=0 does not accept the stored copy while waiting.
func TestFlight_F_StaleIfError_FollowerThatGaveUp(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	o, calls := sieOrigin(t, &healthy, http.StatusBadGateway, 400*time.Millisecond)
	e := newFlightProxy(t, Options{FlightMaxWait: 100 * time.Millisecond}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, sieArgs, o.URL))
	siePrime(t, e, e.proxy.URL+"/s")
	healthy.Store(false)

	go flightGet(&http.Client{}, e.proxy.URL+"/s") // leader
	time.Sleep(50 * time.Millisecond)
	r := flightGet(&http.Client{}, e.proxy.URL+"/s", "Cache-Control", "max-stale=0")
	if r.status != 200 || r.body != "good" || r.cache != "STALE" {
		t.Fatalf("a follower that went to the backend must get the stored copy on 5xx: %+v", r)
	}
	if n := calls.Load(); n != 3 {
		t.Fatalf("origin calls=%d, want 3 (prime, leader, follower that gave up)", n)
	}
	time.Sleep(600 * time.Millisecond)
	e.requireNoOpenFlights(t)
}

// The leader disconnects, a waiting request takes over, the origin fails: the
// new leader and the requests waiting for it get the stored copy.
func TestFlight_F_StaleIfError_AfterTakeover(t *testing.T) {
	o, calls := flightOrigin(t, 0, func(w http.ResponseWriter, r *http.Request, n int64) {
		switch n {
		case 1:
			flightOK("good")(w, r, n)
		case 2:
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		default:
			time.Sleep(100 * time.Millisecond)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	e := newFlightProxy(t, Options{}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, sieArgs, o.URL))
	siePrime(t, e, e.proxy.URL+"/s")

	ctx, cancel := context.WithCancel(context.Background())
	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		req, _ := http.NewRequestWithContext(ctx, "GET", e.proxy.URL+"/s", nil)
		if rsp, err := (&http.Client{Transport: &http.Transport{}}).Do(req); err == nil {
			rsp.Body.Close()
		}
	}()
	time.Sleep(150 * time.Millisecond) // leader is in flight
	resCh := make(chan []flightResult, 1)
	go func() { resCh <- flightBurst(5, e.proxy.URL+"/s", nil) }()
	time.Sleep(150 * time.Millisecond) // followers parked
	cancel()
	<-leaderDone
	for i, r := range <-resCh {
		if r.status != 200 || r.body != "good" || r.cache != "STALE" {
			t.Fatalf("request %d: %+v", i, r)
		}
	}
	if n := calls.Load(); n != 3 {
		t.Fatalf("origin calls=%d, want 3 (prime, aborted leader, one takeover)", n)
	}
	e.requireNoOpenFlights(t)
}

// The stored copy is not served when its own headers forbid serving it stale.
func TestFlight_F_StaleIfError_StaleForbidden(t *testing.T) {
	for _, cc := range []string{"must-revalidate", "proxy-revalidate", "no-cache", "s-maxage=1"} {
		t.Run(cc, func(t *testing.T) {
			o, _ := flightOrigin(t, 0, func(w http.ResponseWriter, r *http.Request, n int64) {
				if n == 1 {
					w.Header().Set("Cache-Control", "public, "+cc)
					fmt.Fprint(w, "good")
					return
				}
				w.WriteHeader(http.StatusInternalServerError)
			})
			e := newFlightProxy(t, Options{}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, sieArgs, o.URL))
			siePrime(t, e, e.proxy.URL+"/s")
			if r := flightGet(&http.Client{}, e.proxy.URL+"/s"); r.status != 500 || r.cache == "STALE" {
				t.Fatalf("%s: origin 5xx must pass through: %+v", cc, r)
			}
		})
	}
}

// A stored 5xx is not a copy to stand in for an origin error.
func TestFlight_F_StaleIfError_StoredErrorNotServed(t *testing.T) {
	o, _ := flightOrigin(t, 0, func(w http.ResponseWriter, r *http.Request, n int64) {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintf(w, "e%d", n)
	})
	e := newFlightProxy(t, Options{}, nil, fmt.Sprintf(`r: * -> cache("200ms", "100ms", "1ms", "10m") -> "%s";`, o.URL))
	flightGet(&http.Client{}, e.proxy.URL+"/s")
	time.Sleep(250 * time.Millisecond)
	if r := flightGet(&http.Client{}, e.proxy.URL+"/s"); r.status != 503 || r.body != "e2" {
		t.Fatalf("%+v", r)
	}
}

// Stale-if-error for errors that the proxy built itself: an unreachable or too
// slow origin is replaced by the stored copy inside the stale-if-error window.
func TestFlight_SIE_ProxyBuiltErrors(t *testing.T) {
	check := func(t *testing.T, e *flightEnv) {
		t.Helper()
		res := flightBurst(10, e.proxy.URL+"/s", nil)
		for i, r := range res {
			if r.err != nil || r.status != http.StatusOK || r.body != "good" || r.cache != "STALE" {
				t.Fatalf("request %d: want 200 STALE good, got %+v", i, r)
			}
		}
		e.requireNoOpenFlights(t)
	}

	t.Run("unreachable", func(t *testing.T) {
		o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "good") }))
		e := newFlightProxy(t, Options{}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, sieArgs, o.URL))
		siePrime(t, e, e.proxy.URL+"/s")
		o.Close()
		check(t, e)
	})

	t.Run("timeout", func(t *testing.T) {
		var hang atomic.Bool
		o, _ := flightOrigin(t, 0, func(w http.ResponseWriter, r *http.Request, n int64) {
			if hang.Load() {
				select {
				case <-r.Context().Done():
				case <-time.After(2 * time.Second):
				}
				return
			}
			fmt.Fprint(w, "good")
		})
		e := newFlightProxy(t, Options{}, nil, fmt.Sprintf(`r: * -> backendTimeout("100ms") -> %s -> "%s";`, sieArgs, o.URL))
		siePrime(t, e, e.proxy.URL+"/s")
		hang.Store(true)
		check(t, e)
	})

	// A proxy-built 500 (here a panic in a filter after cache()) is not an
	// unavailable origin: it is passed on, not replaced by the stored copy.
	t.Run("other codes are not substituted", func(t *testing.T) {
		o, _ := flightOrigin(t, 0, flightOK("good"))
		e := newFlightProxy(t, Options{}, []filters.Spec{panicIfHeaderSpec{}}, fmt.Sprintf(`r: * -> %s -> panicIfHeader() -> "%s";`, sieArgs, o.URL))
		siePrime(t, e, e.proxy.URL+"/s")
		if r := flightGet(&http.Client{}, e.proxy.URL+"/s", "X-Panic", "1"); r.status != http.StatusInternalServerError || r.cache == "STALE" {
			t.Fatalf("proxy-built 500 must pass through: %+v", r)
		}
		e.requireNoOpenFlights(t)
	})
}

type panicIfHeaderSpec struct{}

func (panicIfHeaderSpec) Name() string                               { return "panicIfHeader" }
func (panicIfHeaderSpec) CreateFilter([]any) (filters.Filter, error) { return panicIfHeader{}, nil }

type panicIfHeader struct{}

func (panicIfHeader) Request(ctx filters.FilterContext) {
	if ctx.Request().Header.Get("X-Panic") != "" {
		panic("boom")
	}
}
func (panicIfHeader) Response(filters.FilterContext) {}

// Response() must cope with the proxy exiting before there was a response.
func TestFilter_Response_NilResponse(t *testing.T) {
	f := newTestFilter(t, time.Minute, time.Second, time.Second)
	ctx := newCtx(http.MethodGet, newLocalBackend(t)+"/nil", "")
	f.Request(ctx)
	ctx.FResponse = nil
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("Response() panicked on a nil response: %v", r)
		}
	}()
	f.Response(ctx)
}

// The last-good entry is kept on failure: it is not overwritten and its age is
// not reset.
func TestFailureRetention(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		proxyErr  bool // built by the proxy: no Request on the response
		truncated bool
		want      int
		keep      bool
	}{
		{name: "500", status: http.StatusInternalServerError, keep: true},
		{name: "502", status: http.StatusBadGateway, keep: true},
		{name: "503", status: http.StatusServiceUnavailable, keep: true},
		{name: "504", status: http.StatusGatewayTimeout, keep: true},
		{name: "proxy-built 502", status: http.StatusBadGateway, proxyErr: true, keep: true},
		{name: "proxy-built 504", status: http.StatusGatewayTimeout, proxyErr: true, keep: true},
		{name: "truncated", status: http.StatusOK, truncated: true, keep: true},
		{name: "429", status: http.StatusTooManyRequests, keep: true},
		{name: "404 replaces", status: http.StatusNotFound, keep: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTestFilter(t, time.Millisecond, 15*time.Second, time.Millisecond, time.Minute)
			url := newLocalBackend(t) + "/failure"
			prime := newCtx(http.MethodGet, url, "")
			f.Request(prime)
			prime.FResponse = upstreamResponseCC(http.StatusOK, "good", "public, max-age=60")
			prime.FResponse.Request = &http.Request{}
			f.Response(prime)
			key := prime.StateBag()[stateBagKey].(string)
			before, err := f.storage.Get(context.Background(), key)
			if err != nil || before == nil {
				t.Fatal(err)
			}
			// Expired, inside the stale-if-error window.
			before.CreatedAt = time.Now().Add(-50 * time.Millisecond)
			if err := f.storage.Set(context.Background(), key, before); err != nil {
				t.Fatal(err)
			}

			got := newCtx(http.MethodGet, url, "")
			f.Request(got)
			if got.FServed {
				t.Fatal("an expired entry must not be served by Request()")
			}
			header := http.Header{}
			if tc.truncated {
				header.Set("Content-Length", "10")
			}
			got.FResponse = &http.Response{StatusCode: tc.status, Header: header, Body: io.NopCloser(strings.NewReader("new"))}
			if !tc.proxyErr {
				got.FResponse.Request = &http.Request{}
			}
			f.Response(got)

			after, err := f.storage.Get(context.Background(), key)
			if err != nil || after == nil {
				t.Fatal(err)
			}
			if tc.keep {
				if string(after.Payload) != "good" || !after.CreatedAt.Equal(before.CreatedAt) {
					t.Fatalf("last-good entry changed: body %q created %s", after.Payload, after.CreatedAt)
				}
			} else if string(after.Payload) != "new" {
				t.Fatalf("404 did not replace the stored body, got %q", after.Payload)
			}
		})
	}
}

// A 304 carries no body: it must never replace a stored entry, even in RFC mode
// where it would get a TTL from its Cache-Control.
func TestFailureRetention_304DoesNotReplaceEntry(t *testing.T) {
	f := newTestFilterRFC(t, 0, 0, 0)
	url := newLocalBackend(t) + "/304"
	prime := newCtx(http.MethodGet, url, "")
	f.Request(prime)
	prime.FResponse = upstreamResponseCC(http.StatusOK, "good", "public, max-age=60")
	prime.FResponse.Request = &http.Request{}
	f.Response(prime)

	got := newCtx(http.MethodGet, url, "")
	got.FRequest.Header.Set("Cache-Control", "no-cache") // go to the origin
	f.Request(got)
	got.FResponse = &http.Response{
		Request:    &http.Request{},
		StatusCode: http.StatusNotModified,
		Header:     http.Header{"Cache-Control": {"public, max-age=60"}},
		Body:       http.NoBody,
	}
	f.Response(got)

	key := prime.StateBag()[stateBagKey].(string)
	after, err := f.storage.Get(context.Background(), key)
	if err != nil || after == nil || string(after.Payload) != "good" || after.StatusCode != http.StatusOK {
		t.Fatalf("a 304 replaced the stored entry: %+v, %v", after, err)
	}
}
