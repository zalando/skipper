package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"
)

func authRequest(t *testing.T, auth string, set bool) *http.Request {
	t.Helper()
	r, err := http.NewRequest(http.MethodGet, "http://example.org/path?q=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if set {
		r.Header.Set("Authorization", auth)
	}
	return r
}

func TestCacheKey_AuthorizationIsAlwaysKeyed(t *testing.T) {
	for _, keyHeaders := range [][]string{nil, {"X-Tenant"}, {"Authorization"}} {
		a := cacheKey("r", authRequest(t, "Bearer a", true), keyHeaders)
		a2 := cacheKey("r", authRequest(t, "Bearer a", true), keyHeaders)
		b := cacheKey("r", authRequest(t, "Bearer b", true), keyHeaders)
		none := cacheKey("r", authRequest(t, "", false), keyHeaders)
		if a != a2 {
			t.Errorf("keyHeaders %v: same credential must give the same key", keyHeaders)
		}
		if a == b || a == none || b == none {
			t.Errorf("keyHeaders %v: different credentials must give different keys", keyHeaders)
		}
	}
}

func TestCacheKey_MissingAndEmptyAuthorizationShareKey(t *testing.T) {
	missing := cacheKey("r", authRequest(t, "", false), nil)
	empty := cacheKey("r", authRequest(t, "", true), nil)
	if missing != empty {
		t.Fatal("a missing and an empty Authorization header must share a key")
	}
}

// Keys of routes that already name Authorization in keyHeaders must not change,
// so enabling this does not empty the cache for them.
func TestCacheKey_ExplicitAuthorizationKeyHeaderIsStable(t *testing.T) {
	r := authRequest(t, "Bearer a", true)
	h := sha256.New()
	fmt.Fprintf(h, "%s\n%s://%s%s?%s", "r", r.URL.Scheme, r.Host, r.URL.Path, r.URL.RawQuery)
	fmt.Fprintf(h, "\n%s: %s", "Authorization", "Bearer a")
	want := hex.EncodeToString(h.Sum(nil))
	if got := cacheKey("r", r, []string{"Authorization"}); got != want {
		t.Fatalf("key changed for keyHeaders=[Authorization]: got %s want %s", got, want)
	}
}

// A cold fetch stores the response under the requesting credential only,
// whether or not the upstream marks it public.
func TestCacheFilter_ColdFetch_AuthorizationIsolated(t *testing.T) {
	for _, cc := range []string{"public, max-age=60", "max-age=60"} {
		t.Run(cc, func(t *testing.T) {
			f := newTestFilterRFC(t, 0, 0, 0)
			f.fetch = func(r *http.Request) (*http.Response, error) {
				return upstreamResponseCC(http.StatusOK, "for "+r.Header.Get("Authorization"), cc), nil
			}
			url := newLocalBackend(t) + "/auth-cold"

			get := func(auth string) (bool, string) {
				ctx := newCtx(http.MethodGet, url, auth)
				f.Request(ctx)
				b, _ := io.ReadAll(ctx.FResponse.Body)
				return ctx.FResponse.Header.Get(cacheStatusHeader) == "HIT", string(b)
			}
			get("Bearer a")
			if hit, body := get("Bearer a"); !hit || body != "for Bearer a" {
				t.Fatalf("same credential should hit its own entry, hit=%v body=%q", hit, body)
			}
			if hit, body := get("Bearer b"); hit || body != "for Bearer b" {
				t.Fatalf("other credential must miss and get its own body, hit=%v body=%q", hit, body)
			}
			if hit, body := get(""); hit || body != "for " {
				t.Fatalf("no credential must miss, hit=%v body=%q", hit, body)
			}
		})
	}
}

// An unsafe request invalidates the entry of its own credential's key.
func TestCacheFilter_Invalidation_SameCredentialKey(t *testing.T) {
	f := newTestFilter(t, time.Minute, 15*time.Second, time.Minute)
	f.fetch = func(r *http.Request) (*http.Response, error) {
		return upstreamResponseCC(http.StatusOK, "v", "max-age=60"), nil
	}
	url := newLocalBackend(t) + "/auth-inval"
	ctx := newCtx(http.MethodGet, url, "Bearer a")
	f.Request(ctx)

	post := newCtx(http.MethodPost, url, "Bearer a")
	f.Request(post)
	post.FResponse = upstreamResponse(http.StatusOK, "")
	f.Response(post)

	again := newCtx(http.MethodGet, url, "Bearer a")
	f.Request(again)
	if again.FResponse.Header.Get(cacheStatusHeader) == "HIT" {
		t.Fatal("entry should be invalidated by POST with the same credential")
	}
}
