package cache

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/filters/builtin"
	"github.com/zalando/skipper/proxy/proxytest"
)

// TestColdMissCrossUserConfusion is the GHSA-9hwf-c47m-j4pg regression test
// through a real proxy: concurrent requests with different Authorization
// credentials land on one cache key, the origin answers private, no-store with
// the caller's credential in the body, and every caller must get its own body.
func TestColdMissCrossUserConfusion(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []any
	}{
		{"rfc", nil},
		{"force", []any{"5m", "15s", "30s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const n = 10
			var calls atomic.Int64
			release := make(chan struct{})
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == n {
					close(release)
				}
				select {
				case <-release:
				case <-time.After(5 * time.Second):
				}
				w.Header().Set("Cache-Control", "private, no-store")
				fmt.Fprint(w, "PRIVATE_DATA_FOR="+r.Header.Get("Authorization"))
			}))
			t.Cleanup(origin.Close)
			p := newOrderProxy(t, &eskip.Route{
				Id:      "ghsa",
				Filters: []*eskip.Filter{{Name: filters.CacheName, Args: tc.args}},
				Backend: origin.URL,
			})

			client := p.Client()
			bodies := make([]string, n)
			var wg sync.WaitGroup
			for i := range n {
				wg.Add(1)
				go func() {
					defer wg.Done()
					req, _ := http.NewRequest("GET", p.URL+"/account/me", nil)
					req.Header.Set("Authorization", fmt.Sprintf("tok-%d", i))
					rsp, err := client.Do(req)
					if err != nil {
						return
					}
					defer rsp.Body.Close()
					b, _ := io.ReadAll(rsp.Body)
					bodies[i] = string(b)
				}()
			}
			wg.Wait()
			for i, b := range bodies {
				if want := fmt.Sprintf("PRIVATE_DATA_FOR=tok-%d", i); b != want {
					t.Errorf("request %d got %q, want %q (cross-credential leak)", i, b, want)
				}
			}
			if got := calls.Load(); got != n {
				t.Errorf("origin calls = %d, want %d (one per credential)", got, n)
			}
		})
	}
}

// newOrderProxy starts a proxy with a cache filter spec and the given route.
func newOrderProxy(t *testing.T, route *eskip.Route) *proxytest.TestProxy {
	t.Helper()
	spec := NewCacheFilter(Options{MaxBytes: 1 << 20})
	t.Cleanup(func() { spec.(*cacheSpec).Close() })
	fr := make(filters.Registry)
	fr.Register(spec)
	fr.Register(builtin.NewSetRequestHeader())

	p := proxytest.New(fr, route)
	t.Cleanup(func() { p.Close() })
	return p
}
