package cache

import (
	"net/http"
	"testing"
	"time"

	"github.com/zalando/skipper/filters/filtertest"
	"github.com/zalando/skipper/metrics/metricstest"
)

func newColdCtx(backendURL, outgoingHost string) *filtertest.Context {
	req, _ := http.NewRequest("GET", "http://shop.example/items?q=1", nil)
	req.Host = "shop.example"
	return &filtertest.Context{
		FRequest:      req,
		FBackendUrl:   backendURL,
		FOutgoingHost: outgoingHost,
		FStateBag:     make(map[string]any),
		FMetrics:      &metricstest.MockMetrics{},
	}
}

func TestCacheFilter_ColdFetch_DispatchesDirectlyToBackend(t *testing.T) {
	f := newTestFilter(t, time.Minute, 15*time.Second, time.Minute)

	var gotScheme, gotURLHost, gotWireHost, gotPath, gotQuery, gotRevalidate string
	f.fetch = func(req *http.Request) (*http.Response, error) {
		gotScheme, gotURLHost, gotWireHost = req.URL.Scheme, req.URL.Host, req.Host
		gotPath, gotQuery = req.URL.Path, req.URL.RawQuery
		gotRevalidate = req.Header.Get(revalidateHeader)
		return upstreamResponseCC(http.StatusOK, "ok", "public, max-age=60"), nil
	}

	ctx := newColdCtx("https://origin.example", "origin.example:443")
	f.Request(ctx)

	if !ctx.FServed {
		t.Fatal("expected the cold miss to be served from the fetched response")
	}
	if gotScheme != "https" || gotURLHost != "origin.example" {
		t.Errorf("cold fetch went to %s://%s, want https://origin.example", gotScheme, gotURLHost)
	}
	if gotWireHost != "origin.example:443" {
		t.Errorf("cold fetch wire Host = %q, want ctx.OutgoingHost() %q", gotWireHost, "origin.example:443")
	}
	if gotPath != "/items" || gotQuery != "q=1" {
		t.Errorf("cold fetch path = %s?%s, want /items?q=1", gotPath, gotQuery)
	}
	if gotRevalidate != "" {
		t.Errorf("cold fetch carried internal %s=%q header to the origin", revalidateHeader, gotRevalidate)
	}
}

func TestCacheFilter_ColdFetch_FallsThroughToProxy(t *testing.T) {
	for _, tt := range []struct {
		name       string
		rfc        bool
		backendURL string
	}{
		{name: "no backend URL (load balanced or dynamic backend)", backendURL: ""},
		{name: "invalid backend URL", backendURL: "://invalid"},
		{name: "RFC mode", rfc: true, backendURL: "https://origin.example"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var f *cacheFilter
			if tt.rfc {
				f = newTestFilterRFC(t, 0, 0, 0)
			} else {
				f = newTestFilter(t, time.Minute, 15*time.Second, time.Minute)
			}
			fetched := false
			f.fetch = func(*http.Request) (*http.Response, error) {
				fetched = true
				return upstreamResponseCC(http.StatusOK, "ok", "public, max-age=60"), nil
			}

			ctx := newColdCtx(tt.backendURL, "origin.example:443")
			f.Request(ctx)

			if fetched {
				t.Error("cold fetch was dispatched, want fall through to the proxy")
			}
			if ctx.FServed {
				t.Error("request was served by the cache filter, want fall through to the proxy")
			}
			if _, ok := ctx.StateBag()[stateBagKey]; !ok {
				t.Error("state bag has no cache key, so Response() could not store the proxied response")
			}
		})
	}
}

func TestCacheFilter_ColdFetch_VaryStarNotStored(t *testing.T) {
	f := newTestFilter(t, time.Minute, 15*time.Second, time.Minute)
	calls := 0
	f.fetch = func(*http.Request) (*http.Response, error) {
		calls++
		rsp := upstreamResponseCC(http.StatusOK, "ok", "public, max-age=60")
		rsp.Header.Set("Vary", "*")
		return rsp, nil
	}

	for i := 1; i <= 2; i++ {
		ctx := newColdCtx("https://origin.example", "origin.example:443")
		f.Request(ctx)
		if !ctx.FServed {
			t.Fatalf("request %d: expected the cold miss to be served", i)
		}
		if got := ctx.FResponse.Header.Get(cacheStatusHeader); got != cacheStatusMiss {
			t.Fatalf("request %d: %s = %q, want %s (Vary: * must never be served from the cache)", i, cacheStatusHeader, got, cacheStatusMiss)
		}
	}
	if calls != 2 {
		t.Errorf("origin fetched %d times, want 2: a Vary: * response must not be stored", calls)
	}
}
