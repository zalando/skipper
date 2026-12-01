package cache

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/filters/builtin"
	"github.com/zalando/skipper/metrics/metricstest"
	"github.com/zalando/skipper/proxy/proxytest"
	"github.com/zalando/skipper/routing"
)

const (
	testHeader      = "X-Test"
	testHeaderValue = "yes"
	clientPath      = "/api/items"
	backendPath     = "/items"
	testQuery       = "q=1"

	coldDispatchCounter  = "cache.cold_backend_dispatch"
	revalDispatchCounter = "cache.reval_backend_dispatch"
)

type backendCall struct {
	path       string
	query      string
	header     string
	host       string
	revalidate string
}

type recordingBackend struct {
	*httptest.Server

	mu     sync.Mutex
	calls  []backendCall
	notify chan struct{}
}

func newRecordingBackend(t *testing.T, delay time.Duration) *recordingBackend {
	t.Helper()
	b := &recordingBackend{notify: make(chan struct{}, 64)}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.calls = append(b.calls, backendCall{
			path:       r.URL.Path,
			query:      r.URL.RawQuery,
			header:     r.Header.Get(testHeader),
			host:       r.Host,
			revalidate: r.Header.Get(revalidateHeader),
		})
		b.mu.Unlock()
		select {
		case b.notify <- struct{}{}:
		default:
		}
		// widens the window in which a burst overlaps; the assertions do not depend on it
		time.Sleep(delay)
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Write([]byte("ok"))
	}))
	t.Cleanup(b.Close)
	return b
}

func (b *recordingBackend) host() string {
	return strings.TrimPrefix(b.URL, "http://")
}

func (b *recordingBackend) snapshot() []backendCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]backendCall(nil), b.calls...)
}

func (b *recordingBackend) waitForCalls(t *testing.T, n int) []backendCall {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if calls := b.snapshot(); len(calls) >= n {
			return calls
		}
		select {
		case <-b.notify:
		case <-deadline:
			t.Fatalf("backend saw %d calls, want at least %d", len(b.snapshot()), n)
		}
	}
}

func assertTransformed(t *testing.T, call backendCall, wantHost string) {
	t.Helper()
	if call.path != backendPath || call.query != testQuery || call.header != testHeaderValue {
		t.Errorf("backend saw %s?%s %s=%q, want %s?%s %s=%s", call.path, call.query, testHeader, call.header, backendPath, testQuery, testHeader, testHeaderValue)
	}
	if call.host != wantHost {
		t.Errorf("backend saw Host %q, want %q", call.host, wantHost)
	}
	if call.revalidate != "" {
		t.Errorf("backend saw internal %s=%q header", revalidateHeader, call.revalidate)
	}
}

func assertCounter(t *testing.T, m *metricstest.MockMetrics, name string, want int64) {
	t.Helper()
	m.WithCounters(func(counters map[string]int64) {
		if got := counters[name]; got != want {
			t.Errorf("%s = %d, want %d", name, got, want)
		}
	})
}

func modPathFilter() *eskip.Filter {
	return &eskip.Filter{Name: "modPath", Args: []any{"^/api", ""}}
}

func setHeaderFilter() *eskip.Filter {
	return &eskip.Filter{Name: "setRequestHeader", Args: []any{testHeader, testHeaderValue}}
}

func preserveHostFilter() *eskip.Filter {
	return &eskip.Filter{Name: filters.PreserveHostName, Args: []any{"true"}}
}

func newProxy(t *testing.T, route *eskip.Route, defaults *eskip.DefaultFilters) (*proxytest.TestProxy, *metricstest.MockMetrics) {
	t.Helper()

	m := &metricstest.MockMetrics{}
	spec := NewCacheFilter(Options{MaxBytes: 1 << 20, Metrics: m})
	t.Cleanup(func() { spec.(*cacheSpec).Close() })
	fr := make(filters.Registry)
	fr.Register(spec)
	fr.Register(builtin.NewModPath())
	fr.Register(builtin.NewSetRequestHeader())
	fr.Register(builtin.PreserveHost())
	fr.Register(builtin.NewSetDynamicBackendUrl())

	// Same order as skipper.go: default filters first, the cache preprocessor last.
	var pre []routing.PreProcessor
	if defaults != nil {
		pre = append(pre, defaults)
	}
	pre = append(pre, spec.(*cacheSpec).PreProcessor())

	proxy := proxytest.WithRoutingOptions(fr, routing.Options{PreProcessors: pre}, route)
	t.Cleanup(func() { proxy.Close() })
	return proxy, m
}

func cacheFilterDef(args ...any) *eskip.Filter {
	return &eskip.Filter{Name: filters.CacheName, Args: args}
}

type layout struct {
	name         string
	filters      func(cache *eskip.Filter) []*eskip.Filter
	defaults     *eskip.DefaultFilters
	preserveHost bool
}

// Every layout must make the backend see /items?q=1 with X-Test=yes, wherever
// cache() is written, and the Host the proxy pipeline would send: the
// client-facing one with preserveHost, the backend's otherwise.
var layouts = []layout{
	{
		name: "cache first",
		filters: func(c *eskip.Filter) []*eskip.Filter {
			return []*eskip.Filter{c, modPathFilter(), setHeaderFilter(), preserveHostFilter()}
		},
		preserveHost: true,
	},
	{
		name: "cache last",
		filters: func(c *eskip.Filter) []*eskip.Filter {
			return []*eskip.Filter{modPathFilter(), setHeaderFilter(), preserveHostFilter(), c}
		},
		preserveHost: true,
	},
	{
		name: "default filter appended after cache",
		filters: func(c *eskip.Filter) []*eskip.Filter {
			return []*eskip.Filter{c, modPathFilter()}
		},
		defaults: &eskip.DefaultFilters{Append: []*eskip.Filter{setHeaderFilter()}},
	},
}

func (l layout) newProxy(t *testing.T, backend *recordingBackend, cacheArgs ...any) (*proxytest.TestProxy, *metricstest.MockMetrics) {
	t.Helper()
	return newProxy(t, &eskip.Route{
		Id:      "order",
		Path:    clientPath,
		Filters: l.filters(cacheFilterDef(cacheArgs...)),
		Backend: backend.URL,
	}, l.defaults)
}

func (l layout) wantHost(p *proxytest.TestProxy, b *recordingBackend) string {
	if l.preserveHost {
		return strings.TrimPrefix(p.URL, "http://")
	}
	return b.host()
}

func doGet(t *testing.T, p *proxytest.TestProxy) *http.Response {
	t.Helper()
	rsp, err := p.Client().Get(p.URL + clientPath + "?" + testQuery)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, rsp.Body)
	rsp.Body.Close()
	return rsp
}

func TestProxy_ColdBurst_Direct(t *testing.T) {
	const burst = 10
	for _, l := range layouts {
		t.Run(l.name, func(t *testing.T) {
			backend := newRecordingBackend(t, 50*time.Millisecond)
			proxy, m := l.newProxy(t, backend, "5m", "15s", "30s")

			var wg sync.WaitGroup
			statuses := make(chan int, burst)
			for range burst {
				wg.Add(1)
				go func() {
					defer wg.Done()
					rsp, err := proxy.Client().Get(proxy.URL + clientPath + "?" + testQuery)
					if err != nil {
						t.Error(err)
						return
					}
					io.Copy(io.Discard, rsp.Body)
					rsp.Body.Close()
					statuses <- rsp.StatusCode
				}()
			}
			wg.Wait()
			close(statuses)

			for s := range statuses {
				if s != http.StatusOK {
					t.Errorf("status = %d, want 200", s)
				}
			}
			calls := backend.snapshot()
			if len(calls) != 1 {
				t.Fatalf("backend saw %d calls for a burst of %d, want 1", len(calls), burst)
			}
			assertTransformed(t, calls[0], l.wantHost(proxy, backend))
			assertCounter(t, m, coldDispatchCounter, 1)
		})
	}
}

func TestProxy_Revalidation_Direct(t *testing.T) {
	for _, l := range layouts {
		t.Run(l.name, func(t *testing.T) {
			backend := newRecordingBackend(t, 0)
			proxy, m := l.newProxy(t, backend, "1ms", "15s", "1h")

			doGet(t, proxy)

			deadline := time.Now().Add(5 * time.Second)
			for doGet(t, proxy).Header.Get(cacheStatusHeader) != cacheStatusStale {
				if time.Now().After(deadline) {
					t.Fatal("entry never became stale")
				}
				time.Sleep(5 * time.Millisecond)
			}

			calls := backend.waitForCalls(t, 2)
			assertTransformed(t, calls[1], l.wantHost(proxy, backend))
			assertCounter(t, m, revalDispatchCounter, 1)
		})
	}
}

func TestProxy_DynamicBackend_FallsThroughToProxy(t *testing.T) {
	backend := newRecordingBackend(t, 0)
	proxy, m := newProxy(t, &eskip.Route{
		Id:   "dynamic",
		Path: clientPath,
		Filters: []*eskip.Filter{
			cacheFilterDef("5m", "15s", "30s"),
			modPathFilter(),
			setHeaderFilter(),
			{Name: filters.SetDynamicBackendUrl, Args: []any{backend.URL}},
		},
		BackendType: eskip.DynamicBackend,
	}, nil)

	for range 2 {
		if rsp := doGet(t, proxy); rsp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", rsp.StatusCode)
		}
	}

	calls := backend.snapshot()
	if len(calls) != 1 {
		t.Fatalf("backend saw %d calls, want 1 (the second request must be a cache hit)", len(calls))
	}
	assertTransformed(t, calls[0], backend.host())
	assertCounter(t, m, coldDispatchCounter, 0)
}
