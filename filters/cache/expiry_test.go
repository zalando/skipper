package cache

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// expiryOrigin answers the first request immediately and every later one after
// delay, with the body "v<call number>".
func expiryOrigin(t *testing.T, delay time.Duration) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var n atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := n.Add(1)
		if c > 1 {
			time.Sleep(delay)
		}
		w.Header().Set("Cache-Control", "public, max-age=60")
		fmt.Fprintf(w, "v%d", c)
	}))
	t.Cleanup(s.Close)
	return s, &n
}

const (
	expiryTTL = 200 * time.Millisecond
	// ttl 200ms, errorTTL, stale-if-error 30s (retention)
	expiryArgsSWR = `cache("200ms", "10s", "30s")`
)

func expiryPrime(t *testing.T, e *flightEnv, url string) {
	t.Helper()
	r := flightGet(&http.Client{}, url)
	if r.status != 200 || r.body != "v1" || r.cache != "MISS" {
		t.Fatalf("prime: %+v", r)
	}
	time.Sleep(expiryTTL + 100*time.Millisecond) // expire
}

func statusOf(r flightResult) string { return r.cache + "/" + r.body }

// The origin is slow but healthy: one request refreshes, the followers wait the
// bound and are then served the stored copy, labelled STALE.
func TestExpiry_SlowOrigin_FollowersWaitBoundThenStoredCopy(t *testing.T) {
	const bound = 400 * time.Millisecond
	o, calls := expiryOrigin(t, 2*time.Second)
	e := newFlightProxy(t, Options{FlightMaxWait: bound}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, expiryArgsSWR, o.URL))
	url := e.proxy.URL + "/x"
	expiryPrime(t, e, url)

	res := flightBurst(10, url, nil)
	got := flightCountBy(res, statusOf)
	t.Logf("distribution: %v", got)
	if got["STALE/v1"] != 9 || got["MISS/v2"] != 1 {
		t.Fatalf("want 9 followers STALE/v1 and 1 leader MISS/v2, got %v", got)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("origin calls = %d, want 2 (prime + one refresh)", n)
	}
	maxF := flightMaxLatency(res, func(r flightResult) bool { return r.cache == "STALE" })
	minF := time.Hour
	for _, r := range res {
		if r.cache == "STALE" && r.latency < minF {
			minF = r.latency
		}
	}
	if minF < bound-100*time.Millisecond || maxF > bound+500*time.Millisecond {
		t.Fatalf("followers must wait about the bound %v, waited %v..%v", bound, minF, maxF)
	}
	e.requireNoOpenFlights(t)
}

// Healthy fast origin: followers get the leader's fresh stored result, even
// though the cache() swr argument is non-zero: nobody gets stale while the
// refresh is in flight.
func TestExpiry_FastOrigin_FollowersGetFreshResult(t *testing.T) {
	o, calls := expiryOrigin(t, 100*time.Millisecond)
	e := newFlightProxy(t, Options{FlightMaxWait: 3 * time.Second}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, expiryArgsSWR, o.URL))
	url := e.proxy.URL + "/x"
	expiryPrime(t, e, url)

	res := flightBurst(10, url, nil)
	got := flightCountBy(res, statusOf)
	t.Logf("distribution: %v", got)
	if got["MISS/v2"] != 1 || got["HIT/v2"] != 9 {
		t.Fatalf("want 1 leader MISS/v2 and 9 followers HIT/v2, got %v", got)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("origin calls = %d, want 2", n)
	}
	e.requireNoOpenFlights(t)
}

// A non-zero swr argument does not make a request that arrives while the leader
// is fetching get a stale copy before the bound.
func TestExpiry_SWRArgumentIgnored(t *testing.T) {
	const bound = 600 * time.Millisecond
	o, _ := expiryOrigin(t, 2*time.Second)
	e := newFlightProxy(t, Options{FlightMaxWait: bound}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, expiryArgsSWR, o.URL))
	url := e.proxy.URL + "/x"
	expiryPrime(t, e, url)

	go flightGet(&http.Client{}, url) // leader
	time.Sleep(100 * time.Millisecond)
	r := flightGet(&http.Client{}, url)
	if r.cache != "STALE" || r.body != "v1" {
		t.Fatalf("want the stored copy after the bound, got %+v", r)
	}
	if r.latency < bound-150*time.Millisecond {
		t.Fatalf("stale copy served after %v, before the bound %v", r.latency, bound)
	}
	time.Sleep(2 * time.Second)
	e.requireNoOpenFlights(t)
}

// Cold miss, nothing stored, slow origin: a follower whose wait times out goes
// to the backend itself.
func TestExpiry_NoStoredCopy_TimeoutGoesToBackend(t *testing.T) {
	o, calls := flightOrigin(t, 1200*time.Millisecond, flightOK("slow"))
	e := newFlightProxy(t, Options{FlightMaxWait: 300 * time.Millisecond}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, expiryArgsSWR, o.URL))
	url := e.proxy.URL + "/x"
	go flightGet(&http.Client{}, url) // leader
	time.Sleep(100 * time.Millisecond)
	r := flightGet(&http.Client{}, url)
	if r.status != 200 || r.body != "slow" || r.cache == "STALE" {
		t.Fatalf("%+v", r)
	}
	if calls.Load() < 2 {
		t.Fatalf("calls=%d, want the follower to go to the origin", calls.Load())
	}
	time.Sleep(1500 * time.Millisecond)
	e.requireNoOpenFlights(t)
}

// Every expiry costs exactly one origin call, and nobody is served stale when
// the origin is healthy.
func TestExpiry_RepeatedExpiries_OneOriginCallEach(t *testing.T) {
	o, calls := expiryOrigin(t, 100*time.Millisecond)
	e := newFlightProxy(t, Options{FlightMaxWait: 3 * time.Second}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, expiryArgsSWR, o.URL))
	url := e.proxy.URL + "/x"
	expiryPrime(t, e, url)
	for i := 2; i <= 4; i++ {
		res := flightBurst(8, url, nil)
		got := flightCountBy(res, statusOf)
		want := fmt.Sprintf("v%d", i)
		if got["MISS/"+want] != 1 || got["HIT/"+want] != 7 {
			t.Fatalf("expiry %d: got %v", i, got)
		}
		if n := calls.Load(); n != int64(i) {
			t.Fatalf("expiry %d: origin calls = %d, want %d", i, n, i)
		}
		time.Sleep(expiryTTL + 100*time.Millisecond)
	}
	e.requireNoOpenFlights(t)
}

// The cache sends no requests of its own: an expired entry that nobody asks for
// is not refreshed in the background, and the request that finds it expired is
// the only one that reaches the origin.
func TestExpiry_NoBackgroundRefresh(t *testing.T) {
	o, calls := expiryOrigin(t, 0)
	e := newFlightProxy(t, Options{}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, expiryArgsSWR, o.URL))
	url := e.proxy.URL + "/x"
	expiryPrime(t, e, url)
	time.Sleep(time.Second)
	if n := calls.Load(); n != 1 {
		t.Fatalf("origin calls = %d, want 1: an expired entry must not be refreshed in the background", n)
	}
	if r := flightGet(&http.Client{}, url); r.cache != "MISS" || r.body != "v2" {
		t.Fatalf("%+v", r)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("origin calls = %d, want 2", n)
	}
	e.requireNoOpenFlights(t)
}
