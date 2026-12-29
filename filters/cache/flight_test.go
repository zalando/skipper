package cache

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valkey-io/valkey-go"
	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/filters/builtin"
	"github.com/zalando/skipper/metrics/metricstest"
	"github.com/zalando/skipper/proxy/proxytest"
)

type flightEnv struct {
	spec  *cacheSpec
	proxy *proxytest.TestProxy
}

// newFlightProxy builds a real proxy; eskipTmpl may use %s for backend URLs.
func newFlightProxy(t *testing.T, opts Options, extra []filters.Spec, eskipSrc string) *flightEnv {
	t.Helper()
	if opts.MaxBytes == 0 {
		opts.MaxBytes = 1 << 20
	}
	spec := NewCacheFilter(opts)
	t.Cleanup(func() { spec.(*cacheSpec).Close() })
	fr := builtin.MakeRegistry()
	fr.Register(spec)
	for _, e := range extra {
		fr.Register(e)
	}
	p := proxytest.New(fr, eskip.MustParse(eskipSrc)...)
	t.Cleanup(func() { p.Close() })
	return &flightEnv{spec: spec.(*cacheSpec), proxy: p}
}

func (e *flightEnv) flightsOpen() int {
	fm := e.spec.flights
	if fm == nil {
		return 0
	}
	fm.mu.Lock()
	defer fm.mu.Unlock()
	return len(fm.m)
}

func (e *flightEnv) requireNoOpenFlights(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for e.flightsOpen() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := e.flightsOpen(); n != 0 {
		t.Fatalf("leaked flights: %d", n)
	}
}

type flightResult struct {
	status  int
	body    string
	cache   string
	latency time.Duration
	err     error
}

func flightGet(c *http.Client, url string, hdr ...string) flightResult {
	start := time.Now()
	req, _ := http.NewRequest("GET", url, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rsp, err := c.Do(req)
	if err != nil {
		return flightResult{err: err, latency: time.Since(start)}
	}
	defer rsp.Body.Close()
	b, _ := io.ReadAll(rsp.Body)
	return flightResult{status: rsp.StatusCode, body: string(b), cache: rsp.Header.Get("X-Cache-Status"), latency: time.Since(start)}
}

func flightBurst(n int, url string, hdrFn func(i int) []string) []flightResult {
	res := make([]flightResult, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := &http.Client{Transport: &http.Transport{}}
			defer c.CloseIdleConnections()
			<-start
			var h []string
			if hdrFn != nil {
				h = hdrFn(i)
			}
			res[i] = flightGet(c, url, h...)
		}()
	}
	close(start)
	wg.Wait()
	return res
}

func flightCountBy(res []flightResult, f func(flightResult) string) map[string]int {
	m := map[string]int{}
	for _, r := range res {
		m[f(r)]++
	}
	return m
}

func flightMaxLatency(res []flightResult, pred func(flightResult) bool) (m time.Duration) {
	for _, r := range res {
		if pred(r) && r.latency > m {
			m = r.latency
		}
	}
	return
}

func flightOrigin(t *testing.T, delay time.Duration, h func(w http.ResponseWriter, r *http.Request, n int64)) (*httptest.Server, *atomic.Int64) {
	var n atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := n.Add(1)
		time.Sleep(delay)
		h(w, r, c)
	}))
	t.Cleanup(s.Close)
	return s, &n
}

func flightOK(body string) func(http.ResponseWriter, *http.Request, int64) {
	return func(w http.ResponseWriter, r *http.Request, _ int64) {
		w.Header().Set("Cache-Control", "public, max-age=60")
		fmt.Fprint(w, body)
	}
}

const forceArgs = `cache("1m", "10s")`

// (a) coalescing.
func TestFlight_A_Coalesce50(t *testing.T) {
	o, calls := flightOrigin(t, 200*time.Millisecond, flightOK(`{"ok":true}`))
	e := newFlightProxy(t, Options{}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, forceArgs, o.URL))
	res := flightBurst(50, e.proxy.URL+"/x?q=1", nil)
	for i, r := range res {
		if r.err != nil || r.status != 200 || r.body != `{"ok":true}` {
			t.Fatalf("req %d: %+v", i, r)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("origin calls = %d, want 1", got)
	}
	t.Logf("cache status distribution: %v; max latency %v", flightCountBy(res, func(r flightResult) string { return r.cache }), flightMaxLatency(res, func(flightResult) bool { return true }))
	e.requireNoOpenFlights(t)
}

// (b) filters after cache() in the eskip source still apply.
func TestFlight_B_FiltersApply(t *testing.T) {
	var mu sync.Mutex
	var host, path string
	o, calls := flightOrigin(t, 50*time.Millisecond, func(w http.ResponseWriter, r *http.Request, _ int64) {
		mu.Lock()
		host, path = r.Host, r.URL.Path
		mu.Unlock()
		w.Header().Set("X-Seen-Token", r.Header.Get("X-Added"))
		w.Header().Set("Cache-Control", "public, max-age=60")
		fmt.Fprint(w, "body")
	})
	e := newFlightProxy(t, Options{}, nil, fmt.Sprintf(
		`r: PathSubtree("/api/contentful/") -> %s -> setRequestHeader("Host", "cdn.contentful.test") -> setRequestHeader("X-Added", "yes") -> modPath("^/api/contentful/", "/spaces/") -> "%s";`, forceArgs, o.URL))
	res := flightBurst(20, e.proxy.URL+"/api/contentful/abc", nil)
	for _, r := range res {
		if r.status != 200 || r.body != "body" {
			t.Fatalf("%+v", r)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if host != "cdn.contentful.test" || path != "/spaces/abc" {
		t.Fatalf("origin saw host=%q path=%q", host, path)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls=%d", calls.Load())
	}
}

// slowSetStorage makes the window between "leader has the response" and
// "entry visible" as wide as possible.
type slowSetStorage struct {
	Storage
	delay   time.Duration
	setDone atomic.Int64
}

func (s *slowSetStorage) Set(ctx context.Context, k string, e *Entry) error {
	time.Sleep(s.delay)
	err := s.Storage.Set(ctx, k, e)
	s.setDone.Add(1)
	return err
}

// (c) store visibility, L1 only and L2 (in-memory stub, write-around so followers must read L2).
func TestFlight_C_StoreVisibility(t *testing.T) {
	for _, tc := range []string{"L1", "L2-write-around"} {
		t.Run(tc, func(t *testing.T) {
			o, calls := flightOrigin(t, 50*time.Millisecond, flightOK("v1"))
			opts := Options{}
			if tc != "L1" {
				opts.L2Client = newStubValkeyClient()
				opts.IsNoL2Err = valkey.IsValkeyNil
			}
			e := newFlightProxy(t, opts, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, forceArgs, o.URL))
			slow := &slowSetStorage{Storage: e.spec.storage, delay: 150 * time.Millisecond}
			e.spec.storage = slow
			for _, cf := range e.spec.filters {
				cf.storage = slow
			}
			res := flightBurst(30, e.proxy.URL+"/vis", nil)
			for _, r := range res {
				if r.status != 200 || r.body != "v1" {
					t.Fatalf("%+v", r)
				}
			}
			if calls.Load() != 1 || slow.setDone.Load() != 1 {
				t.Fatalf("origin calls=%d sets=%d, want 1/1 (a follower missed the leader's Set => visibility race)", calls.Load(), slow.setDone.Load())
			}
			t.Logf("%v", flightCountBy(res, func(r flightResult) string { return r.cache }))
		})
	}
}

// (d) error release.
func TestFlight_D_BackendUnreachable(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	url := dead.URL
	dead.Close()
	e := newFlightProxy(t, Options{}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, forceArgs, url))
	start := time.Now()
	res := flightBurst(20, e.proxy.URL+"/x", nil)
	for _, r := range res {
		if r.err != nil || r.status != http.StatusBadGateway {
			t.Fatalf("%+v", r)
		}
	}
	t.Logf("20 reqs to dead backend finished in %v", time.Since(start))
	e.requireNoOpenFlights(t)
	// proxy-synthesised 502 must not have been cached (errorTTL=10s)
	if r := flightGet(&http.Client{}, e.proxy.URL+"/x"); r.cache == "HIT" || r.cache == "STALE" {
		t.Fatalf("proxy-generated error was cached: %+v", r)
	}
}

func TestFlight_D_Origin5xx(t *testing.T) {
	for _, tc := range []struct {
		name string
		hdr  func(i int) []string
	}{
		{"5xx stored with errorTTL", nil},
		// Authorization (not in key) => 5xx is not storable => flight ends "aborted" => followers retry as leader, bounded
		{"5xx not storable", func(i int) []string { return []string{"Authorization", fmt.Sprintf("t%d", i)} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, calls := flightOrigin(t, 100*time.Millisecond, func(w http.ResponseWriter, r *http.Request, n int64) {
				w.WriteHeader(http.StatusInternalServerError)
			})
			e := newFlightProxy(t, Options{}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, forceArgs, o.URL))
			start := time.Now()
			res := flightBurst(10, e.proxy.URL+"/x", tc.hdr)
			for _, r := range res {
				if r.status != 500 {
					t.Fatalf("%+v", r)
				}
			}
			t.Logf("10 reqs, origin always 500: origin calls=%d elapsed=%v", calls.Load(), time.Since(start))
			e.requireNoOpenFlights(t)
		})
	}
}

func TestFlight_D_LeaderDisconnects(t *testing.T) {
	o, calls := flightOrigin(t, 0, func(w http.ResponseWriter, r *http.Request, n int64) {
		if n == 1 {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
		w.Header().Set("Cache-Control", "public, max-age=60")
		fmt.Fprint(w, "after-takeover")
	})
	e := newFlightProxy(t, Options{}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, forceArgs, o.URL))

	ctx, cancel := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		req, _ := http.NewRequestWithContext(ctx, "GET", e.proxy.URL+"/x", nil)
		rsp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
		if rsp != nil {
			rsp.Body.Close()
		}
		leaderDone <- err
	}()
	time.Sleep(150 * time.Millisecond) // leader is in flight
	resCh := make(chan []flightResult, 1)
	go func() { resCh <- flightBurst(10, e.proxy.URL+"/x", nil) }()
	time.Sleep(150 * time.Millisecond) // followers parked
	cancel()
	<-leaderDone
	res := <-resCh
	for _, r := range res {
		if r.err != nil || r.status != 200 || r.body != "after-takeover" {
			t.Fatalf("%+v", r)
		}
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("origin calls=%d, want 2 (aborted leader + one takeover)", got)
	}
	e.requireNoOpenFlights(t)
}

type panicSpec struct{}

func (panicSpec) Name() string                               { return "panicAfterCache" }
func (panicSpec) CreateFilter([]any) (filters.Filter, error) { return panicFilter{}, nil }

type panicFilter struct{}

func (panicFilter) Request(filters.FilterContext)  { panic("boom") }
func (panicFilter) Response(filters.FilterContext) {}

// A filter placed AFTER cache() (i.e. when the preprocessor did not run) panics.
func TestFlight_D_FilterPanicAfterCache(t *testing.T) {
	o, _ := flightOrigin(t, 0, flightOK("x"))
	e := newFlightProxy(t, Options{}, []filters.Spec{panicSpec{}}, fmt.Sprintf(`r: * -> %s -> panicAfterCache() -> "%s";`, forceArgs, o.URL))
	for range 3 {
		if r := flightGet(&http.Client{}, e.proxy.URL+"/x"); r.status != 500 {
			t.Fatalf("%+v", r)
		}
	}
	e.requireNoOpenFlights(t)
}

// (e) follower bounds.
func TestFlight_E_FollowerContextAndMaxWait(t *testing.T) {
	o, calls := flightOrigin(t, 1500*time.Millisecond, flightOK("slow"))
	e := newFlightProxy(t, Options{FlightMaxWait: 300 * time.Millisecond}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, forceArgs, o.URL))
	go flightGet(&http.Client{}, e.proxy.URL+"/x") // leader
	time.Sleep(100 * time.Millisecond)

	// follower with its own deadline
	c := &http.Client{Timeout: 200 * time.Millisecond}
	start := time.Now()
	r := flightGet(c, e.proxy.URL+"/x")
	if r.err == nil || time.Since(start) > 600*time.Millisecond {
		t.Fatalf("follower should give up at its own deadline: %+v after %v", r, time.Since(start))
	}
	// follower without deadline: proceeds after max wait (300ms) to the proxy => 2nd origin request
	start = time.Now()
	r = flightGet(&http.Client{}, e.proxy.URL+"/x")
	el := time.Since(start)
	if r.status != 200 || r.body != "slow" {
		t.Fatalf("%+v", r)
	}
	t.Logf("max-wait follower: latency %v, origin calls=%d", el, calls.Load())
	if calls.Load() < 2 {
		t.Fatalf("calls=%d, want follower to proceed to origin itself", calls.Load())
	}
	// let everything drain
	time.Sleep(1700 * time.Millisecond)
	e.requireNoOpenFlights(t)
}

func TestFlight_E_Uncacheable_NoSerialisation(t *testing.T) {
	for name, cc := range map[string]struct{ args, hdr, val string }{
		"force+Vary:*":    {forceArgs, "Vary", "*"},
		"rfc+no-store":    {`cache()`, "Cache-Control", "no-store"},
		"rfc+private":     {`cache()`, "Cache-Control", "private, max-age=60"},
		"force+no-store*": {forceArgs, "Vary", "*"},
	} {
		t.Run(name, func(t *testing.T) {
			o, calls := flightOrigin(t, 200*time.Millisecond, func(w http.ResponseWriter, r *http.Request, _ int64) {
				w.Header().Set(cc.hdr, cc.val)
				fmt.Fprint(w, "u")
			})
			e := newFlightProxy(t, Options{}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, cc.args, o.URL))
			start := time.Now()
			res := flightBurst(30, e.proxy.URL+"/x", nil)
			el := time.Since(start)
			for _, r := range res {
				if r.status != 200 || r.body != "u" {
					t.Fatalf("%+v", r)
				}
			}
			t.Logf("30 reqs, origin delay 200ms: elapsed %v, origin calls %d", el, calls.Load())
			if el > 900*time.Millisecond {
				t.Fatalf("followers serialised: %v", el)
			}
			e.requireNoOpenFlights(t)
		})
	}
}

// (g) load-balanced backend: BackendUrl() is empty, no special-casing.
func TestFlight_G_LoadBalanced(t *testing.T) {
	var total atomic.Int64
	mk := func() *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			total.Add(1)
			time.Sleep(200 * time.Millisecond)
			w.Header().Set("Cache-Control", "public, max-age=60")
			fmt.Fprint(w, "lb")
		}))
		t.Cleanup(s.Close)
		return s
	}
	a, b := mk(), mk()
	e := newFlightProxy(t, Options{}, nil, fmt.Sprintf(`r: * -> %s -> <roundRobin, "%s", "%s">;`, forceArgs, a.URL, b.URL))
	res := flightBurst(50, e.proxy.URL+"/lb", nil)
	for _, r := range res {
		if r.status != 200 || r.body != "lb" {
			t.Fatalf("%+v", r)
		}
	}
	if total.Load() != 1 {
		t.Fatalf("origin requests across LB = %d, want 1", total.Load())
	}
}

// Proxy-built error responses (backend timeout 504, connection refused 502)
// reach the proxy's error path. They must never be stored, not even with an
// errorTTL, and must not reach followers as a cache hit.
func TestFlight_NoStoreOfProxyBuiltErrors(t *testing.T) {
	o, calls := flightOrigin(t, 300*time.Millisecond, flightOK("slow"))
	e := newFlightProxy(t, Options{}, nil, fmt.Sprintf(`r: * -> %s -> backendTimeout("50ms") -> "%s";`, forceArgs, o.URL))
	for i := range 3 {
		r := flightGet(&http.Client{}, e.proxy.URL+"/x")
		if r.status != http.StatusGatewayTimeout || r.cache == "HIT" || r.cache == "STALE" {
			t.Fatalf("request %d: want proxy-built 504 that is not cached, got %+v", i, r)
		}
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("origin calls=%d, want 3 (504 must not be stored)", got)
	}
	e.requireNoOpenFlights(t)
}

// A panic in a response filter that runs after cache()'s own Response() must
// not store twice and must not leak the flight.
type panicResponseSpec struct{}

func (panicResponseSpec) Name() string                               { return "panicOnResponse" }
func (panicResponseSpec) CreateFilter([]any) (filters.Filter, error) { return panicRespFilter{}, nil }

type panicRespFilter struct{}

func (panicRespFilter) Request(filters.FilterContext)  {}
func (panicRespFilter) Response(filters.FilterContext) { panic("boom") }

func TestFlight_D_PanicInLaterResponseFilter(t *testing.T) {
	o, calls := flightOrigin(t, 0, flightOK("x"))
	// panicOnResponse is written before cache(), so its Response() runs after cache's.
	e := newFlightProxy(t, Options{}, []filters.Spec{panicResponseSpec{}}, fmt.Sprintf(`r: * -> panicOnResponse() -> %s -> "%s";`, forceArgs, o.URL))
	for range 3 {
		if r := flightGet(&http.Client{}, e.proxy.URL+"/x"); r.status != 500 {
			t.Fatalf("%+v", r)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("origin calls=%d, want 1 (the real response is stored once by Response())", got)
	}
	e.requireNoOpenFlights(t)
}

// The filter opts in to Response() on proxy error exits so that a stored copy
// can stand in for an unavailable origin.
func TestFlight_OptsInToErrorResponse(t *testing.T) {
	spec := NewCacheFilter(Options{MaxBytes: 1 << 20})
	t.Cleanup(func() { spec.(*cacheSpec).Close() })
	f, err := spec.CreateFilter([]any{"1m", "10s", "30s"})
	if err != nil {
		t.Fatal(err)
	}
	h, ok := f.(interface{ HandleErrorResponse() bool })
	if !ok || !h.HandleErrorResponse() {
		t.Fatalf("HandleErrorResponse opt-in = %v (implemented %v), want true", ok && h.HandleErrorResponse(), ok)
	}
}

// Metrics: follower wait duration and takeover count are reported.
func TestFlight_Metrics(t *testing.T) {
	mm := &metricstest.MockMetrics{}
	o, _ := flightOrigin(t, 0, func(w http.ResponseWriter, r *http.Request, n int64) {
		if n == 1 {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
		w.Header().Set("Cache-Control", "public, max-age=60")
		fmt.Fprint(w, "ok")
	})
	e := newFlightProxy(t, Options{Metrics: mm}, nil, fmt.Sprintf(`r: * -> %s -> "%s";`, forceArgs, o.URL))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, _ := http.NewRequestWithContext(ctx, "GET", e.proxy.URL+"/x", nil)
		if rsp, err := (&http.Client{Transport: &http.Transport{}}).Do(req); err == nil {
			rsp.Body.Close()
		}
	}()
	time.Sleep(150 * time.Millisecond)
	resCh := make(chan []flightResult, 1)
	go func() { resCh <- flightBurst(5, e.proxy.URL+"/x", nil) }()
	time.Sleep(150 * time.Millisecond)
	cancel()
	<-done
	<-resCh
	var takeovers int64
	var waits int
	mm.WithCounters(func(c map[string]int64) { takeovers = c["cache.flight_takeover"] })
	mm.WithMeasures(func(m map[string][]time.Duration) { waits = len(m["cache.flight_wait_duration"]) })
	if takeovers != 1 {
		t.Fatalf("cache.flight_takeover=%d, want 1", takeovers)
	}
	if waits < 5 {
		t.Fatalf("cache.flight_wait_duration samples=%d, want at least one per follower (5)", waits)
	}
}
