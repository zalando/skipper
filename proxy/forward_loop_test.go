package proxy_test

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/filters/builtin"
	"github.com/zalando/skipper/predicates/primitive"
	"github.com/zalando/skipper/predicates/traffic"
	"github.com/zalando/skipper/proxy"
	"github.com/zalando/skipper/proxy/proxytest"
	"github.com/zalando/skipper/routing"
	"github.com/zalando/skipper/routing/testdataclient"
)

func newForwardProxy(target string, routes ...*eskip.Route) *proxytest.TestProxy {
	return proxytest.WithRoutingOptions(
		builtin.MakeRegistry(),
		routing.Options{
			PreProcessors: []routing.PreProcessor{eskip.ForwardPreProcessor(target)},
		},
		routes...,
	)
}

func newTestHTTPClient(t *testing.T) *http.Client {
	t.Helper()
	tr := &http.Transport{DisableKeepAlives: true}
	c := &http.Client{Transport: tr}
	t.Cleanup(c.CloseIdleConnections)
	return c
}

func doForwardRequest(t *testing.T, client *http.Client, req *http.Request) (*http.Response, []byte) {
	t.Helper()
	rsp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer rsp.Body.Close()

	body, err := io.ReadAll(rsp.Body)
	if err != nil {
		t.Fatalf("failed to read response body: %v", err)
	}
	return rsp, body
}

func assertLoopResponse(t *testing.T, rsp *http.Response, body []byte, routeID string) {
	t.Helper()
	if rsp.StatusCode != 465 {
		t.Fatalf("expected status 465, got %d (body: %q)", rsp.StatusCode, string(body))
	}

	wantMsg := fmt.Sprintf("routing-loop-detected in route %q", routeID)
	if got := rsp.Header.Get("X-Skipper-Response-Flags"); got != wantMsg {
		t.Fatalf("expected X-Skipper-Response-Flags %q, got %q", wantMsg, got)
	}
	if string(body) != wantMsg {
		t.Fatalf("expected body %q, got %q", wantMsg, string(body))
	}
}

func proxyBack(t *testing.T, client *http.Client, targetURL string, w http.ResponseWriter, r *http.Request, modify func(outReq *http.Request)) {
	t.Helper()
	var bodyBytes []byte
	if r.Body != nil {
		var err error
		bodyBytes, err = io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	var bodyReader io.Reader
	if len(bodyBytes) > 0 {
		bodyReader = bytes.NewReader(bodyBytes)
	}

	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL+r.URL.RequestURI(), bodyReader)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	outReq.Header = r.Header.Clone()
	if modify != nil {
		modify(outReq)
	}

	rsp, err := client.Do(outReq)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer rsp.Body.Close()

	for k, vals := range rsp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(rsp.StatusCode)
	_, _ = io.Copy(w, rsp.Body)
}

func TestForwardLoopDetection(t *testing.T) {
	t.Run("normal_good_call_chain", func(t *testing.T) {
		var hits atomic.Int32
		var mu sync.Mutex
		var gotFlags []string

		podB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			mu.Lock()
			gotFlags = append([]string(nil), r.Header.Values("X-Skipper-Request-Flags")...)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		defer podB.Close()

		skipperB := proxytest.New(builtin.MakeRegistry(), eskip.MustParse(fmt.Sprintf(`routeB: * -> %q`, podB.URL))...)
		defer skipperB.Close()

		skipperA := newForwardProxy(skipperB.URL, eskip.MustParse(`routeA: * -> <forward>`)...)
		defer skipperA.Close()

		client := newTestHTTPClient(t)
		req, err := http.NewRequest(http.MethodGet, skipperA.URL+"/hello", nil)
		if err != nil {
			t.Fatal(err)
		}

		rsp, body := doForwardRequest(t, client, req)
		if rsp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d (body: %q)", rsp.StatusCode, string(body))
		}
		if hits.Load() != 1 {
			t.Fatalf("expected pod B to be called once, got %d", hits.Load())
		}

		mu.Lock()
		defer mu.Unlock()
		if len(gotFlags) != 1 || !strings.HasPrefix(gotFlags[0], "routeA:") {
			t.Fatalf("expected x-skipper-request-flags starting with routeA:, got %v", gotFlags)
		}
	})

	t.Run("direct_loop_same_skipper", func(t *testing.T) {
		var hits atomic.Int32
		var skipperAURL string
		backendClient := newTestHTTPClient(t)

		podB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			proxyBack(t, backendClient, skipperAURL, w, r, nil)
		}))
		defer podB.Close()

		skipperA := newForwardProxy(podB.URL, eskip.MustParse(`routeA: * -> <forward>`)...)
		defer skipperA.Close()
		skipperAURL = skipperA.URL

		client := newTestHTTPClient(t)
		req, err := http.NewRequest(http.MethodGet, skipperA.URL+"/loop", nil)
		if err != nil {
			t.Fatal(err)
		}

		rsp, body := doForwardRequest(t, client, req)
		assertLoopResponse(t, rsp, body, "routeA")
		if hits.Load() != 1 {
			t.Fatalf("expected pod B to be called once, got %d", hits.Load())
		}
	})

	t.Run("loop_different_skipper_replica", func(t *testing.T) {
		var hits atomic.Int32
		var skipperA2URL string
		backendClient := newTestHTTPClient(t)

		podB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			proxyBack(t, backendClient, skipperA2URL, w, r, nil)
		}))
		defer podB.Close()

		skipperA1 := newForwardProxy(podB.URL, eskip.MustParse(`routeA: * -> <forward>`)...)
		defer skipperA1.Close()

		skipperA2 := newForwardProxy(podB.URL, eskip.MustParse(`routeA: * -> <forward>`)...)
		defer skipperA2.Close()
		skipperA2URL = skipperA2.URL

		client := newTestHTTPClient(t)
		req, err := http.NewRequest(http.MethodGet, skipperA1.URL+"/replica-loop", nil)
		if err != nil {
			t.Fatal(err)
		}

		rsp, body := doForwardRequest(t, client, req)
		assertLoopResponse(t, rsp, body, "routeA")
		if hits.Load() != 1 {
			t.Fatalf("expected pod B to be called once, got %d", hits.Load())
		}
	})

	t.Run("multi_hop_proxy_chain_loop", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			joinHeader bool
		}{
			{name: "multi_value_headers", joinHeader: false},
			{name: "comma_joined_headers", joinHeader: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var hits atomic.Int32
				var skipperAURL string
				var mu sync.Mutex
				var seenFlags []string
				backendClient := newTestHTTPClient(t)

				podC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits.Add(1)
					vals := append([]string(nil), r.Header.Values("X-Skipper-Request-Flags")...)
					mu.Lock()
					seenFlags = vals
					mu.Unlock()

					proxyBack(t, backendClient, skipperAURL, w, r, func(outReq *http.Request) {
						if tc.joinHeader {
							outReq.Header.Set("X-Skipper-Request-Flags", strings.Join(vals, ", "))
						}
					})
				}))
				defer podC.Close()

				skipperB := newForwardProxy(podC.URL, eskip.MustParse(`R2: * -> <forward>`)...)
				defer skipperB.Close()

				skipperA := newForwardProxy(skipperB.URL, eskip.MustParse(`R1: * -> <forward>`)...)
				defer skipperA.Close()
				skipperAURL = skipperA.URL

				client := newTestHTTPClient(t)
				req, err := http.NewRequest(http.MethodGet, skipperA.URL+"/multi-hop", nil)
				if err != nil {
					t.Fatal(err)
				}

				rsp, body := doForwardRequest(t, client, req)
				assertLoopResponse(t, rsp, body, "R1")
				if hits.Load() != 1 {
					t.Fatalf("expected pod C to be called once, got %d", hits.Load())
				}

				mu.Lock()
				defer mu.Unlock()
				if len(seenFlags) != 2 || !strings.HasPrefix(seenFlags[0], "R1:") || !strings.HasPrefix(seenFlags[1], "R2:") {
					t.Fatalf("expected pod C to see R1 and R2 flags, got %v", seenFlags)
				}
			})
		}
	})

	t.Run("multi_hop_non_looping_distinct_route_ids", func(t *testing.T) {
		var hits atomic.Int32
		var mu sync.Mutex
		var gotFlags []string

		podC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			mu.Lock()
			gotFlags = append([]string(nil), r.Header.Values("X-Skipper-Request-Flags")...)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
		defer podC.Close()

		skipperB := newForwardProxy(podC.URL, eskip.MustParse(`R2: * -> <forward>`)...)
		defer skipperB.Close()

		skipperA := newForwardProxy(skipperB.URL, eskip.MustParse(`R1: * -> <forward>`)...)
		defer skipperA.Close()

		client := newTestHTTPClient(t)
		req, err := http.NewRequest(http.MethodGet, skipperA.URL+"/ok", nil)
		if err != nil {
			t.Fatal(err)
		}

		rsp, body := doForwardRequest(t, client, req)
		if rsp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d (body: %q)", rsp.StatusCode, string(body))
		}
		if hits.Load() != 1 {
			t.Fatalf("expected pod C to be called once, got %d", hits.Load())
		}

		mu.Lock()
		defer mu.Unlock()
		if len(gotFlags) != 2 || !strings.HasPrefix(gotFlags[0], "R1:") || !strings.HasPrefix(gotFlags[1], "R2:") {
			t.Fatalf("expected flags for R1 and R2, got %v", gotFlags)
		}
	})

	t.Run("multi_hop_non_looping_identical_route_ids", func(t *testing.T) {
		var hits atomic.Int32
		var mu sync.Mutex
		var gotFlags []string

		podC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			mu.Lock()
			gotFlags = append([]string(nil), r.Header.Values("X-Skipper-Request-Flags")...)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
		defer podC.Close()

		skipperB := newForwardProxy(podC.URL, eskip.MustParse(`R1: * -> <forward>`)...)
		defer skipperB.Close()

		skipperA := newForwardProxy(skipperB.URL, eskip.MustParse(`R1: * -> <forward>`)...)
		defer skipperA.Close()

		client := newTestHTTPClient(t)
		req, err := http.NewRequest(http.MethodGet, skipperA.URL+"/same-id", nil)
		if err != nil {
			t.Fatal(err)
		}

		rsp, body := doForwardRequest(t, client, req)
		if rsp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d (body: %q)", rsp.StatusCode, string(body))
		}
		if hits.Load() != 1 {
			t.Fatalf("expected pod C to be called once, got %d", hits.Load())
		}

		mu.Lock()
		defer mu.Unlock()
		if len(gotFlags) != 2 || !strings.HasPrefix(gotFlags[0], "R1:") || !strings.HasPrefix(gotFlags[1], "R1:") || gotFlags[0] == gotFlags[1] {
			t.Fatalf("expected two distinct target-scoped R1 flags, got %v", gotFlags)
		}
	})

	t.Run("unrelated_flag_header_value", func(t *testing.T) {
		var hits atomic.Int32
		var mu sync.Mutex
		var gotFlags []string

		podB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			mu.Lock()
			gotFlags = append([]string(nil), r.Header.Values("X-Skipper-Request-Flags")...)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
		defer podB.Close()

		skipperA := newForwardProxy(podB.URL, eskip.MustParse(`R1: * -> <forward>`)...)
		defer skipperA.Close()

		client := newTestHTTPClient(t)
		req, err := http.NewRequest(http.MethodGet, skipperA.URL+"/unrelated", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("x-skipper-request-flags", "other-route:0123456789abcdef")

		rsp, body := doForwardRequest(t, client, req)
		if rsp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d (body: %q)", rsp.StatusCode, string(body))
		}
		if hits.Load() != 1 {
			t.Fatalf("expected pod B to be called once, got %d", hits.Load())
		}

		mu.Lock()
		defer mu.Unlock()
		if len(gotFlags) != 2 || gotFlags[0] != "other-route:0123456789abcdef" || !strings.HasPrefix(gotFlags[1], "R1:") {
			t.Fatalf("expected unrelated flag plus R1 flag, got %v", gotFlags)
		}
	})

	t.Run("header_case_insensitivity", func(t *testing.T) {
		for _, headerName := range []string{
			"X-Skipper-Request-Flags",
			"x-skipper-request-flags",
			"X-SKIPPER-REQUEST-FLAGS",
		} {
			t.Run(headerName, func(t *testing.T) {
				var hits atomic.Int32
				var skipperAURL string
				backendClient := newTestHTTPClient(t)

				podB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits.Add(1)
					vals := append([]string(nil), r.Header.Values("X-Skipper-Request-Flags")...)
					proxyBack(t, backendClient, skipperAURL, w, r, func(outReq *http.Request) {
						outReq.Header.Del("X-Skipper-Request-Flags")
						outReq.Header[headerName] = vals
					})
				}))
				defer podB.Close()

				skipperA := newForwardProxy(podB.URL, eskip.MustParse(`R1: * -> <forward>`)...)
				defer skipperA.Close()
				skipperAURL = skipperA.URL

				client := newTestHTTPClient(t)
				req, err := http.NewRequest(http.MethodGet, skipperA.URL+"/case", nil)
				if err != nil {
					t.Fatal(err)
				}

				rsp, body := doForwardRequest(t, client, req)
				assertLoopResponse(t, rsp, body, "R1")
				if hits.Load() != 1 {
					t.Fatalf("expected pod B to be called once, got %d", hits.Load())
				}
			})
		}
	})

	t.Run("route_matching_specificity", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			route  string
			method string
			path   string
			host   string
		}{
			{
				name:   "host",
				route:  `r_host: Host("^example\\.org$") -> <forward>`,
				method: http.MethodGet,
				path:   "/",
				host:   "example.org",
			},
			{
				name:   "path",
				route:  `r_path: Path("/api/v1/items") -> <forward>`,
				method: http.MethodGet,
				path:   "/api/v1/items",
			},
			{
				name:   "path_subtree",
				route:  `r_subtree: PathSubtree("/api") -> <forward>`,
				method: http.MethodGet,
				path:   "/api/v1/items",
			},
			{
				name:   "path_regexp",
				route:  `r_regexp: PathRegexp("^/items/[0-9]+$") -> <forward>`,
				method: http.MethodGet,
				path:   "/items/42",
			},
			{
				name:   "method",
				route:  `r_method: Method("POST") -> <forward>`,
				method: http.MethodPost,
				path:   "/submit",
			},
			{
				name:   "weight",
				route:  `r_weight: Weight(100) -> <forward>`,
				method: http.MethodGet,
				path:   "/weighted",
			},
			{
				name:   "combined",
				route:  `r_combined: Host("^example\\.org$") && PathSubtree("/api") && PathRegexp("^/api/v[0-9]+/items$") && Method("GET") && Weight(50) -> <forward>`,
				method: http.MethodGet,
				path:   "/api/v2/items",
				host:   "example.org",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var hits atomic.Int32
				var skipperAURL string
				backendClient := newTestHTTPClient(t)

				podB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits.Add(1)
					proxyBack(t, backendClient, skipperAURL, w, r, func(outReq *http.Request) {
						if tc.host != "" {
							outReq.Host = tc.host
						}
					})
				}))
				defer podB.Close()

				routes := eskip.MustParse(tc.route)
				skipperA := proxytest.WithParamsAndRoutingOptions(
					builtin.MakeRegistry(),
					proxy.Params{
						Flags:                proxy.PreserveHost,
						CloseIdleConnsPeriod: -time.Second,
					},
					routing.Options{
						PreProcessors: []routing.PreProcessor{eskip.ForwardPreProcessor(podB.URL)},
					},
					routes...,
				)
				defer skipperA.Close()
				skipperAURL = skipperA.URL

				client := newTestHTTPClient(t)
				req, err := http.NewRequest(tc.method, skipperA.URL+tc.path, nil)
				if err != nil {
					t.Fatal(err)
				}
				if tc.host != "" {
					req.Host = tc.host
				}

				rsp, body := doForwardRequest(t, client, req)
				assertLoopResponse(t, rsp, body, routes[0].Id)
				if hits.Load() != 1 {
					t.Fatalf("expected pod B to be called once, got %d", hits.Load())
				}
			})
		}
	})

	t.Run("http_methods_and_request_body", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			body   string
		}{
			{method: http.MethodGet},
			{method: http.MethodPost, body: "post-request-payload"},
			{method: http.MethodPut, body: "put-request-payload"},
			{method: http.MethodDelete},
		} {
			t.Run(tc.method, func(t *testing.T) {
				var hits atomic.Int32
				var skipperAURL string
				var mu sync.Mutex
				var gotBody string
				backendClient := newTestHTTPClient(t)

				podB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits.Add(1)
					b, err := io.ReadAll(r.Body)
					r.Body.Close()
					if err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
					mu.Lock()
					gotBody = string(b)
					mu.Unlock()

					r.Body = io.NopCloser(bytes.NewReader(b))
					proxyBack(t, backendClient, skipperAURL, w, r, nil)
				}))
				defer podB.Close()

				skipperA := newForwardProxy(podB.URL, eskip.MustParse(`R1: * -> <forward>`)...)
				defer skipperA.Close()
				skipperAURL = skipperA.URL

				var reqBody io.Reader
				if tc.body != "" {
					reqBody = strings.NewReader(tc.body)
				}

				client := newTestHTTPClient(t)
				req, err := http.NewRequest(tc.method, skipperA.URL+"/methods", reqBody)
				if err != nil {
					t.Fatal(err)
				}

				rsp, body := doForwardRequest(t, client, req)
				assertLoopResponse(t, rsp, body, "R1")
				if hits.Load() != 1 {
					t.Fatalf("expected pod B to be called once, got %d", hits.Load())
				}

				mu.Lock()
				defer mu.Unlock()
				if gotBody != tc.body {
					t.Fatalf("expected backend to receive body %q, got %q", tc.body, gotBody)
				}
			})
		}
	})

	t.Run("backend_drops_request_headers", func(t *testing.T) {
		const maxHops = 3
		var hits atomic.Int32
		var skipperAURL string
		backendClient := newTestHTTPClient(t)

		podB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) >= maxHops {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("max-hops-reached"))
				return
			}
			proxyBack(t, backendClient, skipperAURL, w, r, func(outReq *http.Request) {
				outReq.Header.Del("X-Skipper-Request-Flags")
			})
		}))
		defer podB.Close()

		skipperA := newForwardProxy(podB.URL, eskip.MustParse(`R1: * -> <forward>`)...)
		defer skipperA.Close()
		skipperAURL = skipperA.URL

		client := newTestHTTPClient(t)
		req, err := http.NewRequest(http.MethodGet, skipperA.URL+"/strip", nil)
		if err != nil {
			t.Fatal(err)
		}

		rsp, body := doForwardRequest(t, client, req)
		if rsp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d (body: %q)", rsp.StatusCode, string(body))
		}
		if hits.Load() != maxHops {
			t.Fatalf("expected %d hops, got %d", maxHops, hits.Load())
		}
	})

	t.Run("original_route_filters_dropped", func(t *testing.T) {
		var hits atomic.Int32
		var loopMode atomic.Bool
		var skipperAURL string
		var mu sync.Mutex
		var gotCustomHeader string
		backendClient := newTestHTTPClient(t)

		podB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			mu.Lock()
			gotCustomHeader = r.Header.Get("X-Custom")
			mu.Unlock()

			if loopMode.Load() {
				proxyBack(t, backendClient, skipperAURL, w, r, nil)
				return
			}
			w.WriteHeader(http.StatusCreated)
		}))
		defer podB.Close()

		skipperA := newForwardProxy(
			podB.URL,
			eskip.MustParse(`R1: * -> setRequestHeader("X-Custom", "1") -> status(200) -> <forward>`)...,
		)
		defer skipperA.Close()
		skipperAURL = skipperA.URL

		client := newTestHTTPClient(t)
		req, err := http.NewRequest(http.MethodGet, skipperA.URL+"/forward", nil)
		if err != nil {
			t.Fatal(err)
		}

		rsp, body := doForwardRequest(t, client, req)
		if rsp.StatusCode != http.StatusCreated {
			t.Fatalf("expected backend status 201 (original status(200) dropped), got %d (body: %q)", rsp.StatusCode, string(body))
		}

		mu.Lock()
		custom := gotCustomHeader
		mu.Unlock()
		if custom != "" {
			t.Fatalf("expected X-Custom header to be absent, got %q", custom)
		}

		hits.Store(0)
		loopMode.Store(true)

		loopReq, err := http.NewRequest(http.MethodGet, skipperA.URL+"/loop", nil)
		if err != nil {
			t.Fatal(err)
		}

		loopRsp, loopBody := doForwardRequest(t, client, loopReq)
		assertLoopResponse(t, loopRsp, loopBody, "R1")
		if hits.Load() != 1 {
			t.Fatalf("expected pod B to be called once on loop, got %d", hits.Load())
		}
	})

	t.Run("dynamic_route_updates", func(t *testing.T) {
		var hits atomic.Int32
		var loopMode atomic.Bool
		loopMode.Store(true)
		var skipperAURL string
		var mu sync.Mutex
		var capturedFlag string
		backendClient := newTestHTTPClient(t)

		podB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if loopMode.Load() {
				mu.Lock()
				capturedFlag = r.Header.Get("X-Skipper-Request-Flags")
				mu.Unlock()
				proxyBack(t, backendClient, skipperAURL, w, r, nil)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("backend-ok"))
		}))
		defer podB.Close()

		dc := testdataclient.New(eskip.MustParse(`r1: * -> <forward>`))
		skipperA := proxytest.WithRoutingOptions(
			builtin.MakeRegistry(),
			routing.Options{
				DataClients:   []routing.DataClient{dc},
				PreProcessors: []routing.PreProcessor{eskip.ForwardPreProcessor(podB.URL)},
			},
		)
		defer skipperA.Close()
		defer dc.Close()
		skipperAURL = skipperA.URL

		client := newTestHTTPClient(t)
		req1, err := http.NewRequest(http.MethodGet, skipperA.URL+"/before-update", nil)
		if err != nil {
			t.Fatal(err)
		}

		rsp1, body1 := doForwardRequest(t, client, req1)
		assertLoopResponse(t, rsp1, body1, "r1")
		if hits.Load() != 1 {
			t.Fatalf("expected pod B to be called once before update, got %d", hits.Load())
		}

		mu.Lock()
		flag := capturedFlag
		mu.Unlock()
		if !strings.HasPrefix(flag, "r1:") {
			t.Fatalf("expected captured flag starting with r1:, got %q", flag)
		}

		loopMode.Store(false)
		skipperA.Log.Reset()
		dc.Update(eskip.MustParse(fmt.Sprintf(`r1: * -> %q`, podB.URL)), nil)
		if err := skipperA.Log.WaitFor("route settings applied", 3*time.Second); err != nil {
			t.Fatalf("timed out waiting for route update: %v", err)
		}

		req2, err := http.NewRequest(http.MethodGet, skipperA.URL+"/after-update", nil)
		if err != nil {
			t.Fatal(err)
		}
		req2.Header.Set("X-Skipper-Request-Flags", flag)

		rsp2, body2 := doForwardRequest(t, client, req2)
		if rsp2.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 after replacing forward route, got %d (body: %q)", rsp2.StatusCode, string(body2))
		}
		if string(body2) != "backend-ok" {
			t.Fatalf("expected body %q, got %q", "backend-ok", string(body2))
		}
	})
}

func newForwardProxyWithTrafficPredicates(target string, routes ...*eskip.Route) *proxytest.TestProxy {
	return proxytest.WithRoutingOptions(
		builtin.MakeRegistry(),
		routing.Options{
			PreProcessors: []routing.PreProcessor{eskip.ForwardPreProcessor(target)},
			Predicates: []routing.PredicateSpec{
				traffic.New(),
				traffic.NewSegment(),
				primitive.NewTrue(),
			},
		},
		routes...,
	)
}

func TestForwardLoopDetectionWithTrafficPredicates(t *testing.T) {
	const trials = 50

	captureFlag := func(t *testing.T, client *http.Client, url, routeID string, getFlag func() string) string {
		t.Helper()
		for range 100 {
			req, err := http.NewRequest(http.MethodGet, url, nil)
			if err != nil {
				t.Fatal(err)
			}
			doForwardRequest(t, client, req)
			if flag := getFlag(); strings.HasPrefix(flag, routeID+":") {
				return flag
			}
		}
		t.Fatalf("failed to capture forward loop flag for route %q", routeID)
		return ""
	}

	t.Run("traffic_returning_request_with_loop_flag", func(t *testing.T) {
		var hits atomic.Int32
		var mu sync.Mutex
		var capturedFlag string

		podB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			mu.Lock()
			if flag := r.Header.Get("X-Skipper-Request-Flags"); strings.HasPrefix(flag, "routeA:") {
				capturedFlag = flag
			}
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("forwarded"))
		}))
		defer podB.Close()

		skipperA := newForwardProxyWithTrafficPredicates(
			podB.URL,
			eskip.MustParse(`
				routeA: Path("/orders") && Traffic(0.5) -> <forward>;
				fallback: Path("/orders") -> status(200) -> inlineContent("fallback") -> <shunt>;
			`)...,
		)
		defer skipperA.Close()

		client := newTestHTTPClient(t)
		flag := captureFlag(t, client, skipperA.URL+"/orders", "routeA", func() string {
			mu.Lock()
			defer mu.Unlock()
			return capturedFlag
		})

		hits.Store(0)
		for i := range trials {
			req, err := http.NewRequest(http.MethodGet, skipperA.URL+"/orders", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Skipper-Request-Flags", flag)

			rsp, body := doForwardRequest(t, client, req)
			assertLoopResponse(t, rsp, body, "routeA")
			if hits.Load() != 0 {
				t.Fatalf("trial %d: expected pod B not to be called on looping request, got %d hits", i, hits.Load())
			}
		}
	})

	t.Run("traffic_end_to_end_loop", func(t *testing.T) {
		const maxHops = 5
		var reqHits atomic.Int32
		var skipperAURL string
		backendClient := newTestHTTPClient(t)

		podB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if reqHits.Add(1) >= maxHops {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("max-hops-reached"))
				return
			}
			proxyBack(t, backendClient, skipperAURL, w, r, nil)
		}))
		defer podB.Close()

		skipperA := newForwardProxyWithTrafficPredicates(
			podB.URL,
			eskip.MustParse(`
				routeA: Path("/orders") && Traffic(0.5) -> <forward>;
				fallback: Path("/orders") -> status(200) -> inlineContent("fallback") -> <shunt>;
			`)...,
		)
		defer skipperA.Close()
		skipperAURL = skipperA.URL

		client := newTestHTTPClient(t)
		forwardedCount := 0
		for range 200 {
			reqHits.Store(0)
			req, err := http.NewRequest(http.MethodGet, skipperA.URL+"/orders", nil)
			if err != nil {
				t.Fatal(err)
			}
			rsp, body := doForwardRequest(t, client, req)
			if reqHits.Load() == 0 {
				if rsp.StatusCode != http.StatusOK || string(body) != "fallback" {
					t.Fatalf("expected fallback 200, got %d %q", rsp.StatusCode, string(body))
				}
				continue
			}

			forwardedCount++
			assertLoopResponse(t, rsp, body, "routeA")
			if reqHits.Load() != 1 {
				t.Fatalf("expected pod B to be called once on loop, got %d", reqHits.Load())
			}
			if forwardedCount >= 20 {
				break
			}
		}
		if forwardedCount < 20 {
			t.Fatalf("expected at least 20 forwarded requests, got %d", forwardedCount)
		}
	})

	t.Run("traffic_segment_with_sibling_route", func(t *testing.T) {
		var hits atomic.Int32
		var mu sync.Mutex
		var capturedFlag string

		podB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			mu.Lock()
			if flag := r.Header.Get("X-Skipper-Request-Flags"); strings.HasPrefix(flag, "routeA:") {
				capturedFlag = flag
			}
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("forwarded"))
		}))
		defer podB.Close()

		skipperA := newForwardProxyWithTrafficPredicates(
			podB.URL,
			eskip.MustParse(`
				routeA: Path("/orders") && TrafficSegment(0.0, 0.5) -> <forward>;
				routeB: Path("/orders") && TrafficSegment(0.5, 1.0) -> status(200) -> inlineContent("other-segment") -> <shunt>;
			`)...,
		)
		defer skipperA.Close()

		client := newTestHTTPClient(t)
		flag := captureFlag(t, client, skipperA.URL+"/orders", "routeA", func() string {
			mu.Lock()
			defer mu.Unlock()
			return capturedFlag
		})

		hits.Store(0)
		for i := range trials {
			req, err := http.NewRequest(http.MethodGet, skipperA.URL+"/orders", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Skipper-Request-Flags", flag)

			rsp, body := doForwardRequest(t, client, req)
			assertLoopResponse(t, rsp, body, "routeA")
			if hits.Load() != 0 {
				t.Fatalf("trial %d: expected pod B not to be called on looping request, got %d hits", i, hits.Load())
			}
		}
	})

	t.Run("traffic_segment_cross_segment_reforward", func(t *testing.T) {
		var hits atomic.Int32
		var mu sync.Mutex
		var capturedFlag string

		podB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			mu.Lock()
			if flag := r.Header.Get("X-Skipper-Request-Flags"); strings.HasPrefix(flag, "routeA:") {
				capturedFlag = flag
			}
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("forwarded"))
		}))
		defer podB.Close()

		skipperA := newForwardProxyWithTrafficPredicates(
			podB.URL,
			eskip.MustParse(`
				routeA: Path("/orders") && TrafficSegment(0.0, 0.5) -> <forward>;
				routeB: Path("/orders") && TrafficSegment(0.5, 1.0) -> <forward>;
			`)...,
		)
		defer skipperA.Close()

		client := newTestHTTPClient(t)
		flag := captureFlag(t, client, skipperA.URL+"/orders", "routeA", func() string {
			mu.Lock()
			defer mu.Unlock()
			return capturedFlag
		})

		hits.Store(0)
		for i := range trials {
			req, err := http.NewRequest(http.MethodGet, skipperA.URL+"/orders", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Skipper-Request-Flags", flag)

			rsp, body := doForwardRequest(t, client, req)
			assertLoopResponse(t, rsp, body, "routeA")
			if hits.Load() != 0 {
				t.Fatalf("trial %d: expected pod B not to be called on looping request, got %d hits", i, hits.Load())
			}
		}
	})
}
