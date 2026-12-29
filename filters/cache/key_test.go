package cache

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCacheKeyEscapedPath(t *testing.T) {
	for _, tt := range []struct {
		name string
		a, b string
		same bool
	}{
		{"encoded slash", "/a%2Fb", "/a/b", false},
		{"encoded dot segments", "/static/%2E%2E/x", "/static/../x", false},
		{"encoded question mark", "/a%3Fb=c", "/a?b=c?", false},
		{"encoded letter", "/%61", "/a", false},
		{"same target", "/a/b", "/a/b", true},
		{"same target with query", "/a/b?c=d", "/a/b?c=d", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := cacheKey("route", httptest.NewRequest("GET", tt.a, nil), nil)
			b := cacheKey("route", httptest.NewRequest("GET", tt.b, nil), nil)
			if same := a == b; same != tt.same {
				t.Errorf("cacheKey(%q) == cacheKey(%q) is %v, want %v", tt.a, tt.b, same, tt.same)
			}
		})
	}
}

func TestCacheFilter_KeyIsolationByEscapedPath(t *testing.T) {
	f := newTestFilter(t, time.Minute, 15*time.Second, time.Minute)

	base := newLocalBackend(t)

	ctxEncoded := newCtx("GET", base+"/a%2Fb", "")
	f.Request(ctxEncoded)
	ctxEncoded.FResponse = upstreamResponseCC(http.StatusOK, `{"target":"encoded"}`, "public, max-age=300")
	f.Response(ctxEncoded)

	// /a/b is a separate resource upstream, Skipper forwards both targets
	// unchanged, so it must not be answered from the /a%2Fb entry.
	ctxPlain := newCtx("GET", base+"/a/b", "")
	f.Request(ctxPlain)
	if ctxPlain.FServed {
		t.Fatal("/a/b was served from the cache entry stored for /a%2Fb")
	}
}
