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
	"github.com/zalando/skipper/proxy/proxytest"
	"github.com/zalando/skipper/routing"
)

type backendCall struct {
	path       string
	query      string
	xTest      string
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
			xTest:      r.Header.Get("X-Test"),
			host:       r.Host,
			revalidate: r.Header.Get(revalidateHeader),
		})
		b.mu.Unlock()
		select {
		case b.notify <- struct{}{}:
		default:
		}
		time.Sleep(delay)
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Write([]byte("ok"))
	}))
	t.Cleanup(b.Close)
	return b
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
	if call.path != "/items" || call.query != "q=1" || call.xTest != "yes" {
		t.Errorf("backend saw %s?%s X-Test=%q, want /items?q=1 X-Test=yes", call.path, call.query, call.xTest)
	}
	if call.host != wantHost {
		t.Errorf("backend saw Host %q, want %q", call.host, wantHost)
	}
	if call.revalidate != "" {
		t.Errorf("backend saw internal %s=%q header", revalidateHeader, call.revalidate)
	}
}

func modPathFilter() *eskip.Filter {
	return &eskip.Filter{Name: "modPath", Args: []any{"^/api", ""}}
}

func setHeaderFilter() *eskip.Filter {
	return &eskip.Filter{Name: "setRequestHeader", Args: []any{"X-Test", "yes"}}
}

func preserveHostFilter() *eskip.Filter {
	return &eskip.Filter{Name: filters.PreserveHostName, Args: []any{"true"}}
}

type layout struct {
	name     string
	filters  func(cache *eskip.Filter) []*eskip.Filter
	defaults *eskip.DefaultFilters
}

// Every layout must make the backend see /items?q=1 with X-Test=yes and the
// client-facing Host (preserveHost), wherever cache() is written.
var layouts = []layout{
	{
		name: "cache last",
		filters: func(c *eskip.Filter) []*eskip.Filter {
			return []*eskip.Filter{modPathFilter(), setHeaderFilter(), preserveHostFilter(), c}
		},
	},
	{
		name: "cache first",
		filters: func(c *eskip.Filter) []*eskip.Filter {
			return []*eskip.Filter{c, modPathFilter(), setHeaderFilter(), preserveHostFilter()}
		},
	},
	{
		name: "cache in the middle",
		filters: func(c *eskip.Filter) []*eskip.Filter {
			return []*eskip.Filter{modPathFilter(), c, setHeaderFilter(), preserveHostFilter()}
		},
	},
	{
		name: "default filter appended after cache",
		filters: func(c *eskip.Filter) []*eskip.Filter {
			return []*eskip.Filter{modPathFilter(), preserveHostFilter(), c}
		},
		defaults: &eskip.DefaultFilters{Append: []*eskip.Filter{setHeaderFilter()}},
	},
}

func newOrderProxy(t *testing.T, l layout, backendURL string, cacheArgs ...any) *proxytest.TestProxy {
	t.Helper()

	spec := NewCacheFilter(Options{MaxBytes: 1 << 20})
	t.Cleanup(func() { spec.(*cacheSpec).Close() })
	fr := make(filters.Registry)
	fr.Register(spec)
	fr.Register(builtin.NewModPath())
	fr.Register(builtin.NewSetRequestHeader())
	fr.Register(builtin.PreserveHost())

	// Same order as skipper.go: default filters first, the cache preprocessor last.
	var pre []routing.PreProcessor
	if l.defaults != nil {
		pre = append(pre, l.defaults)
	}
	pre = append(pre, spec.(*cacheSpec).PreProcessor())

	proxy := proxytest.WithRoutingOptions(fr, routing.Options{PreProcessors: pre}, &eskip.Route{
		Id:      "order",
		Path:    "/api/items",
		Filters: l.filters(&eskip.Filter{Name: spec.Name(), Args: cacheArgs}),
		Backend: backendURL,
	})
	t.Cleanup(func() { proxy.Close() })
	return proxy
}

func proxyHost(p *proxytest.TestProxy) string {
	return strings.TrimPrefix(p.URL, "http://")
}

func get(t *testing.T, p *proxytest.TestProxy, path string) *http.Response {
	t.Helper()
	rsp, err := p.Client().Get(p.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, rsp.Body)
	rsp.Body.Close()
	return rsp
}

func TestProxy_ColdFetchSeesRequestFilters(t *testing.T) {
	for _, l := range layouts {
		t.Run(l.name, func(t *testing.T) {
			backend := newRecordingBackend(t, 0)
			proxy := newOrderProxy(t, l, backend.URL, "5m", "15s", "30s")

			if rsp := get(t, proxy, "/api/items?q=1"); rsp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", rsp.StatusCode)
			}

			calls := backend.snapshot()
			if len(calls) != 1 {
				t.Fatalf("backend saw %d calls, want 1", len(calls))
			}
			assertTransformed(t, calls[0], proxyHost(proxy))
		})
	}
}

func TestProxy_ColdBurst_Direct(t *testing.T) {
	const burst = 10
	for _, l := range layouts {
		t.Run(l.name, func(t *testing.T) {
			backend := newRecordingBackend(t, 50*time.Millisecond)
			proxy := newOrderProxy(t, l, backend.URL, "5m", "15s", "30s")

			var wg sync.WaitGroup
			statuses := make(chan int, burst)
			for range burst {
				wg.Add(1)
				go func() {
					defer wg.Done()
					rsp, err := proxy.Client().Get(proxy.URL + "/api/items?q=1")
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
			assertTransformed(t, calls[0], proxyHost(proxy))
		})
	}
}

func TestProxy_Revalidation_SeesRequestFilters(t *testing.T) {
	for _, l := range layouts {
		t.Run(l.name, func(t *testing.T) {
			backend := newRecordingBackend(t, 0)
			proxy := newOrderProxy(t, l, backend.URL, "1ms", "15s", "1h")

			get(t, proxy, "/api/items?q=1")
			backend.waitForCalls(t, 1)

			deadline := time.Now().Add(5 * time.Second)
			for {
				if rsp := get(t, proxy, "/api/items?q=1"); rsp.Header.Get(cacheStatusHeader) == cacheStatusStale {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("entry never became stale")
				}
				time.Sleep(5 * time.Millisecond)
			}

			calls := backend.waitForCalls(t, 2)
			assertTransformed(t, calls[1], proxyHost(proxy))
		})
	}
}

func TestProxy_DynamicBackend_FallsThroughToProxy(t *testing.T) {
	backend := newRecordingBackend(t, 0)

	spec := NewCacheFilter(Options{MaxBytes: 1 << 20})
	t.Cleanup(func() { spec.(*cacheSpec).Close() })
	fr := make(filters.Registry)
	fr.Register(spec)
	fr.Register(builtin.NewModPath())
	fr.Register(builtin.NewSetRequestHeader())
	fr.Register(builtin.NewSetDynamicBackendUrl())

	proxy := proxytest.WithRoutingOptions(fr, routing.Options{PreProcessors: []routing.PreProcessor{spec.(*cacheSpec).PreProcessor()}}, &eskip.Route{
		Id:   "dynamic",
		Path: "/api/items",
		Filters: []*eskip.Filter{
			{Name: spec.Name(), Args: []any{"5m", "15s", "30s"}},
			modPathFilter(),
			setHeaderFilter(),
			{Name: "setDynamicBackendUrl", Args: []any{backend.URL}},
		},
		BackendType: eskip.DynamicBackend,
	})
	t.Cleanup(func() { proxy.Close() })

	for range 2 {
		if rsp := get(t, proxy, "/api/items?q=1"); rsp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", rsp.StatusCode)
		}
	}

	calls := backend.snapshot()
	if len(calls) != 1 {
		t.Fatalf("backend saw %d calls, want 1 (second request must be a cache hit)", len(calls))
	}
	if calls[0].path != "/items" || calls[0].query != "q=1" || calls[0].xTest != "yes" {
		t.Errorf("backend saw %s?%s X-Test=%q, want /items?q=1 X-Test=yes", calls[0].path, calls[0].query, calls[0].xTest)
	}
}
