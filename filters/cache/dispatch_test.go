package cache

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/proxy/proxytest"
)

func TestColdFetch_Dispatch(t *testing.T) {
	for _, tt := range []struct {
		name        string
		rfc         bool
		backendURL  string
		outgoing    string
		wantScheme  string
		wantURLHost string
		wantHost    string
		wantURI     string
		wantNoFetch bool
	}{
		{
			name:        "force mode static backend",
			backendURL:  "https://origin.example:8443",
			outgoing:    "origin.example:8443",
			wantScheme:  "https",
			wantURLHost: "origin.example:8443",
			wantHost:    "origin.example:8443",
		},
		{
			name:        "force mode invalid backend URL",
			backendURL:  "http://[::1",
			outgoing:    "origin.example",
			wantNoFetch: true,
		},
		{
			name:        "force mode empty backend URL",
			wantScheme:  "http",
			wantURLHost: "client.example",
			wantHost:    "client.example",
			wantURI:     "/x?q=1",
		},
		{
			name:        "rfc mode ignores backend URL",
			rfc:         true,
			backendURL:  "https://origin.example:8443",
			outgoing:    "origin.example:8443",
			wantScheme:  "http",
			wantURLHost: "client.example",
			wantHost:    "client.example",
			wantURI:     "/x?q=1",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var f *cacheFilter
			if tt.rfc {
				f = newTestFilterRFC(t, time.Minute, 15*time.Second, time.Minute)
			} else {
				f = newTestFilter(t, time.Minute, 15*time.Second, time.Minute)
			}
			var got *http.Request
			f.fetch = func(r *http.Request) (*http.Response, error) {
				got = r
				return upstreamResponseCC(http.StatusOK, "ok", "public, max-age=30"), nil
			}
			ctx := newCtx(http.MethodGet, "http://client.example/x?q=1", "")
			ctx.FRequest.Host = "client.example"
			ctx.FRequest.RequestURI = "/x?q=1"
			ctx.FRequest.Header.Set("Connection", "close")
			ctx.FBackendUrl = tt.backendURL
			ctx.FOutgoingHost = tt.outgoing
			f.Request(ctx)
			if tt.wantNoFetch {
				if got != nil {
					t.Fatalf("cold fetch was called with %s, want no fetch", got.URL)
				}
				return
			}
			if got == nil {
				t.Fatal("cold fetch was not called")
			}
			if got.URL.Scheme != tt.wantScheme || got.URL.Host != tt.wantURLHost {
				t.Fatalf("fetch URL = %s://%s, want %s://%s", got.URL.Scheme, got.URL.Host, tt.wantScheme, tt.wantURLHost)
			}
			if got.Host != tt.wantHost {
				t.Fatalf("fetch Host = %q, want %q", got.Host, tt.wantHost)
			}
			if got.RequestURI != tt.wantURI {
				t.Fatalf("fetch RequestURI = %q, want %q", got.RequestURI, tt.wantURI)
			}
			if got.URL.Path != "/x" || got.URL.RawQuery != "q=1" {
				t.Fatalf("fetch path/query = %s?%s, want /x?q=1", got.URL.Path, got.URL.RawQuery)
			}
			if tt.wantURI == "" && got.Header.Get("Connection") != "" {
				t.Fatal("direct fetch forwarded hop-by-hop Connection")
			}
		})
	}
}

func TestProxy_ForceMode_ColdBurst_OneOriginCall(t *testing.T) {
	var calls atomic.Int64
	var mu sync.Mutex
	var gotHost, gotPath, gotQuery string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		mu.Lock()
		gotHost, gotPath, gotQuery = r.Host, r.URL.Path, r.URL.RawQuery
		mu.Unlock()
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Cache-Control", "public, max-age=60")
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer backend.Close()

	spec := NewCacheFilter(Options{MaxBytes: 1 << 20})
	t.Cleanup(func() { spec.(*cacheSpec).Close() })
	fr := make(filters.Registry)
	fr.Register(spec)
	proxy := proxytest.New(fr, &eskip.Route{
		Id:      "cold-burst",
		Path:    "/items",
		Filters: []*eskip.Filter{{Name: spec.Name(), Args: []any{"5m", "15s", "30s"}}},
		Backend: backend.URL,
	})
	defer proxy.Close()

	client := proxy.Client()
	start := make(chan struct{})
	var wg sync.WaitGroup
	errc := make(chan error, 10)
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rsp, err := client.Get(proxy.URL + "/items?q=1")
			if err != nil {
				errc <- err
				return
			}
			defer rsp.Body.Close()
			if rsp.StatusCode != http.StatusOK {
				errc <- fmt.Errorf("status %d", rsp.StatusCode)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errc)
	for err := range errc {
		t.Error(err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("origin calls = %d, want 1", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotPath != "/items" || gotQuery != "q=1" {
		t.Fatalf("origin saw %s?%s, want /items?q=1", gotPath, gotQuery)
	}
	if gotHost == "" {
		t.Fatal("origin saw empty Host")
	}
}

func TestColdFetch_VaryStar_NotStored(t *testing.T) {
	f := newTestFilter(t, time.Minute, 15*time.Second, time.Minute)
	var calls int
	f.fetch = func(r *http.Request) (*http.Response, error) {
		calls++
		rsp := upstreamResponseCC(http.StatusOK, "ok", "public, max-age=300")
		rsp.Header.Set("Vary", "*")
		return rsp, nil
	}

	for range 2 {
		ctx := newCtx(http.MethodGet, "http://client.example/vary-star", "")
		ctx.FBackendUrl = "https://origin.example"
		ctx.FOutgoingHost = "origin.example"
		f.Request(ctx)
	}

	if calls != 2 {
		t.Fatalf("origin fetches = %d, want 2: a Vary: * cold miss must not be stored", calls)
	}
}
