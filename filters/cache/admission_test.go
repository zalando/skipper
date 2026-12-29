package cache

import (
	"io"
	"net/http"
	"testing"
	"time"
)

func TestRangeBypassesCache(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			f := newTestFilter(t, time.Minute, 15*time.Second, time.Minute)
			fetches := 0
			f.fetch = func(*http.Request) (*http.Response, error) {
				fetches++
				return upstreamResponseCC(http.StatusOK, "full-body", "public, max-age=300"), nil
			}
			url := newLocalBackend(t) + "/range"

			f.Request(newCtx(http.MethodGet, url, ""))
			if fetches != 1 {
				t.Fatalf("priming fetches = %d, want 1", fetches)
			}

			ranged := newCtx(method, url, "")
			ranged.FRequest.Header.Set("Range", "bytes=0-3")
			f.Request(ranged)
			if ranged.Served() {
				t.Fatal("Range request must not be served from cache")
			}
			if _, ok := ranged.StateBag()[stateBagKey]; ok {
				t.Fatal("Range request must not set a cache key")
			}

			ranged.FResponse = upstreamResponseCC(http.StatusPartialContent, "part", "public, max-age=300")
			f.Response(ranged)

			again := newCtx(http.MethodGet, url, "")
			f.Request(again)
			if !again.Served() {
				t.Fatal("stored full response must survive a Range bypass")
			}
			if fetches != 1 {
				t.Fatalf("fetches = %d, want 1 (full response must still be cached)", fetches)
			}
			body, err := io.ReadAll(again.FResponse.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(body) != "full-body" {
				t.Fatalf("stored body = %q, want full-body", body)
			}
		})
	}
}
