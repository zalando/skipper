package cache

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/filters"
)

// A cold miss must fall through to the proxy: dispatching a request from inside
// Request() would skip every filter written after cache() and the proxy's own
// backend handling.
func TestColdMiss_FallsThroughWithoutFetching(t *testing.T) {
	for name, mk := range map[string]func(*testing.T, time.Duration, time.Duration, time.Duration, ...time.Duration) *cacheFilter{
		"force mode": newTestFilter,
		"rfc mode":   newTestFilterRFC,
	} {
		t.Run(name, func(t *testing.T) {
			f := mk(t, time.Minute, 15*time.Second, time.Minute)
			fetched := false
			f.fetch = func(*http.Request) (*http.Response, error) {
				fetched = true
				return upstreamResponseCC(http.StatusOK, "ok", "public, max-age=60"), nil
			}

			ctx := newCtx("GET", newLocalBackend(t)+"/spaces/abc/entries/cold", "")
			f.Request(ctx)

			if fetched {
				t.Error("Request() fetched the origin on a cold miss, want fall through to the proxy")
			}
			if ctx.FServed {
				t.Error("Request() served a cold miss, want fall through to the proxy")
			}
			if _, ok := ctx.StateBag()[stateBagKey]; !ok {
				t.Error("state bag has no cache key, so Response() could not store the proxied response")
			}
		})
	}
}

// cache() is written first, before the filter that rewrites the request. The
// cold miss must reach the origin with the header set by the later filter, as
// the proxy would send it without cache(), and the stored response must then be
// served from the cache.
func TestColdMiss_SeesFiltersWrittenAfterCache(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("X-After"))
		mu.Unlock()
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Write([]byte("ok"))
	}))
	t.Cleanup(origin.Close)

	p := newOrderProxy(t, &eskip.Route{
		Id: "after",
		Filters: []*eskip.Filter{
			{Name: filters.CacheName},
			{Name: filters.SetRequestHeaderName, Args: []any{"X-After", "1"}},
		},
		Backend: origin.URL,
	})

	for range 2 {
		rsp, err := p.Client().Get(p.URL + "/x")
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, rsp.Body)
		rsp.Body.Close()
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0] != "1" {
		t.Errorf("origin saw X-After values %q, want exactly one request carrying %q", seen, "1")
	}
}
