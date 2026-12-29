package cache

import (
	"io"
	"net/http"
	"testing"
	"time"
)

func TestClientConditionalBypassesCache(t *testing.T) {
	for _, tc := range []struct {
		header string
		value  string
	}{
		{header: "If-None-Match", value: `"v1"`},
		{header: "If-None-Match", value: "*"},
		{header: "If-Modified-Since", value: "Wed, 21 Oct 2025 07:28:00 GMT"},
	} {
		t.Run(tc.header+"="+tc.value, func(t *testing.T) {
			f := newTestFilter(t, time.Minute, 15*time.Second, time.Minute)
			fetches := 0
			f.fetch = func(*http.Request) (*http.Response, error) {
				fetches++
				rsp := upstreamResponseCC(http.StatusOK, "full-body", "public, max-age=300")
				rsp.Header.Set("ETag", `"v1"`)
				rsp.Header.Set("Last-Modified", "Wed, 21 Oct 2015 07:28:00 GMT")
				return rsp, nil
			}
			url := newLocalBackend(t) + "/conditional"

			f.Request(newCtx(http.MethodGet, url, ""))
			if fetches != 1 {
				t.Fatalf("priming fetches = %d, want 1", fetches)
			}

			cond := newCtx(http.MethodGet, url, "")
			cond.FRequest.Header.Set(tc.header, tc.value)
			f.Request(cond)
			if cond.Served() {
				t.Fatal("client-conditional request must not be served from cache (no cached 304)")
			}
			if _, ok := cond.StateBag()[stateBagKey]; ok {
				t.Fatal("client-conditional request must not set a cache key")
			}

			cond.FResponse = upstreamResponse(http.StatusNotModified, "")
			f.Response(cond)

			again := newCtx(http.MethodGet, url, "")
			f.Request(again)
			if !again.Served() {
				t.Fatal("stored response must survive a client-conditional bypass")
			}
			if fetches != 1 {
				t.Fatalf("fetches = %d, want 1", fetches)
			}
			if again.FResponse.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", again.FResponse.StatusCode)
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
