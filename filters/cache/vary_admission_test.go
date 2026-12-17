package cache

import (
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"
)

type varyCase struct {
	name   string
	vary   string
	header string
	keyed  string // keyHeaders arg; empty for none
	store  bool
}

var varyCases = []varyCase{
	{name: "star", vary: "*", header: "Accept-Encoding", store: false},
	{name: "outside allow-list", vary: "Accept-Language", header: "Accept-Language", store: false},
	{name: "accept-encoding", vary: "Accept-Encoding", header: "Accept-Encoding", store: true},
	{name: "keyed header", vary: "X-Tenant", header: "X-Tenant", keyed: "X-Tenant", store: true},
}

func newVaryTestFilter(t *testing.T, keyed string) *cacheFilter {
	t.Helper()
	if keyed == "" {
		return newTestFilter(t, time.Minute, 15*time.Second, time.Minute)
	}
	spec := NewCacheFilter(Options{MaxBytes: 1 << 20, ListenAddr: "localhost:9090"})
	t.Cleanup(func() { spec.(*cacheSpec).Close() })
	fi, err := spec.CreateFilter([]any{"1m", "15s", "1m", "0s", keyed})
	if err != nil {
		t.Fatal(err)
	}
	return fi.(*cacheFilter)
}

// assertVaryOutcome checks that a second request with the same header value
// is a HIT only when store is true, and that a third request with a different
// header value never receives the first body.
func assertVaryOutcome(t *testing.T, f *cacheFilter, tc varyCase, request func(value string) (hit bool, body string)) {
	t.Helper()
	request("a")
	hit, body := request("a")
	if tc.store && (!hit || body != "a") {
		t.Fatalf("cacheable Vary response was not stored (hit=%v body=%q)", hit, body)
	}
	if !tc.store && hit {
		t.Fatal("uncacheable Vary response was stored")
	}
	hit, body = request("b")
	if hit && body == "a" {
		t.Fatal("Vary response was served to a different header value")
	}
}

// Cold-miss path: Request() fetches and stores through coalesce().
func TestVaryAdmission_ColdFetch(t *testing.T) {
	for _, tc := range varyCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newVaryTestFilter(t, tc.keyed)
			f.fetch = func(r *http.Request) (*http.Response, error) {
				rsp := upstreamResponseCC(http.StatusOK, r.Header.Get(tc.header), "public, max-age=60")
				rsp.Header.Set("Vary", tc.vary)
				return rsp, nil
			}
			url := newLocalBackend(t) + "/vary"
			assertVaryOutcome(t, f, tc, func(v string) (bool, string) {
				ctx := newCtx(http.MethodGet, url, "")
				ctx.FRequest.Header.Set(tc.header, v)
				f.Request(ctx)
				if ctx.FResponse == nil {
					return false, ""
				}
				b, _ := io.ReadAll(ctx.FResponse.Body)
				return ctx.FResponse.Header.Get("X-Cache-Status") == "HIT", string(b)
			})
		})
	}
}

// Response() path: the proxy fetched, Response() stores.
func TestVaryAdmission_ResponseStore(t *testing.T) {
	for _, tc := range varyCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newVaryTestFilter(t, tc.keyed)
			// A failing cold fetch falls through to the proxy, so Response() stores.
			f.fetch = func(*http.Request) (*http.Response, error) { return nil, errors.New("fetch failed") }
			url := newLocalBackend(t) + "/vary"
			assertVaryOutcome(t, f, tc, func(v string) (bool, string) {
				ctx := newCtx(http.MethodGet, url, "")
				ctx.FRequest.Header.Set(tc.header, v)
				f.Request(ctx)
				if ctx.FServed {
					b, _ := io.ReadAll(ctx.FResponse.Body)
					return true, string(b)
				}
				rsp := upstreamResponseCC(http.StatusOK, v, "public, max-age=60")
				rsp.Header.Set("Vary", tc.vary)
				ctx.FResponse = rsp
				f.Response(ctx)
				return false, ""
			})
		})
	}
}

// Background revalidation must not store a refreshed response whose Vary is
// uncacheable, and must not leave the previous entry in place.
func TestVaryAdmission_Revalidation(t *testing.T) {
	for _, vary := range []string{"*", "Accept-Language"} {
		t.Run(vary, func(t *testing.T) {
			f := newTestFilter(t, time.Minute, 15*time.Second, time.Minute)
			f.fetch = func(r *http.Request) (*http.Response, error) {
				rsp := upstreamResponseCC(http.StatusOK, "fresh", "public, max-age=60")
				rsp.Header.Set("Vary", vary)
				return rsp, nil
			}
			url := newLocalBackend(t) + "/reval"
			req := newCtx(http.MethodGet, url, "").FRequest
			key := cacheKey("", req, nil)
			old := &Entry{StatusCode: 200, Header: http.Header{}, Payload: []byte("old"), CreatedAt: time.Now(), TTL: time.Minute}
			if err := f.storage.Set(req.Context(), key, old); err != nil {
				t.Fatal(err)
			}
			f.doRevalidate(key, req, "", "")
			got, _ := f.storage.Get(req.Context(), key)
			if got != nil && string(got.Payload) == "fresh" {
				t.Fatal("revalidation stored a response with uncacheable Vary")
			}
		})
	}
}

// An entry already in storage with an uncacheable Vary (e.g. written by an
// earlier version into a shared L2) must not be served.
func TestVaryAdmission_StoredEntryNotServed(t *testing.T) {
	f := newTestFilter(t, time.Minute, 15*time.Second, time.Minute)
	f.fetch = func(r *http.Request) (*http.Response, error) {
		return upstreamResponseCC(http.StatusOK, "origin", "no-store"), nil
	}
	url := newLocalBackend(t) + "/legacy"
	ctx := newCtx(http.MethodGet, url, "")
	key := cacheKey(ctx.RouteId(), ctx.FRequest, nil)
	err := f.storage.Set(ctx.FRequest.Context(), key, &Entry{
		StatusCode: 200, Header: http.Header{"Vary": {"*"}}, Payload: []byte("legacy"),
		CreatedAt: time.Now(), TTL: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.Request(ctx)
	b, _ := io.ReadAll(ctx.FResponse.Body)
	if string(b) == "legacy" {
		t.Fatal("stored entry with Vary: * was served")
	}
}

// Followers of a coalesced fetch must not reuse a response whose Vary is
// uncacheable, even when keyHeaders is set.
func TestVaryAdmission_FollowerDoesNotShare(t *testing.T) {
	f := newVaryTestFilter(t, "X-Tenant")
	mc := &missCounting{Storage: f.storage}
	mc.wg.Add(2)
	f.storage = mc
	f.fetch = func(r *http.Request) (*http.Response, error) {
		mc.wg.Wait()
		rsp := upstreamResponseCC(http.StatusOK, "lang="+r.Header.Get("Accept-Language"), "public, max-age=60")
		rsp.Header.Set("Vary", "Accept-Language")
		return rsp, nil
	}
	url := newLocalBackend(t) + "/follower"
	langs := []string{"en", "de"}
	bodies := make([]string, len(langs))
	var wg sync.WaitGroup
	for i, l := range langs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := newCtx(http.MethodGet, url, "")
			ctx.FRequest.Header.Set("X-Tenant", "t")
			ctx.FRequest.Header.Set("Accept-Language", l)
			f.Request(ctx)
			b, _ := io.ReadAll(ctx.FResponse.Body)
			bodies[i] = string(b)
		}()
	}
	wg.Wait()
	for i, l := range langs {
		if bodies[i] != "lang="+l {
			t.Errorf("%s: got %q", l, bodies[i])
		}
	}
}
