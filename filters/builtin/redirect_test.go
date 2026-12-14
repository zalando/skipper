package builtin

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/logging/loggingtest"
	snet "github.com/zalando/skipper/net"
	"github.com/zalando/skipper/proxy"
	"github.com/zalando/skipper/proxy/proxytest"
	"github.com/zalando/skipper/routing"
	"github.com/zalando/skipper/routing/testdataclient"
)

func TestRedirect(t *testing.T) {
	for _, ti := range []struct {
		msg             string
		code            int
		filterLocation  string
		checkLocation   string
		skipLocationArg bool
	}{{
		"only code",
		http.StatusFound,
		"",
		"https://incoming.example.org/some/path?foo=1&bar=2",
		true,
	}, {
		"schema only",
		http.StatusFound,
		"http:",
		"http://incoming.example.org/some/path?foo=1&bar=2",
		false,
	}, {
		"schema and host",
		http.StatusFound,
		"http://redirect.example.org",
		"http://redirect.example.org/some/path?foo=1&bar=2",
		false,
	}, {
		"schema, host and path",
		http.StatusFound,
		"http://redirect.example.org/some/other/path",
		"http://redirect.example.org/some/other/path?foo=1&bar=2",
		false,
	}, {
		"schema, host, path and query",
		http.StatusFound,
		"http://redirect.example.org/some/other/path?newquery=3",
		"http://redirect.example.org/some/other/path?newquery=3",
		false,
	}, {
		"host only",
		http.StatusFound,
		"//redirect.example.org",
		"https://redirect.example.org/some/path?foo=1&bar=2",
		false,
	}, {
		"host and path",
		http.StatusFound,
		"//redirect.example.org/some/other/path",
		"https://redirect.example.org/some/other/path?foo=1&bar=2",
		false,
	}, {
		"host, path and query",
		http.StatusFound,
		"//redirect.example.org/some/other/path?newquery=3",
		"https://redirect.example.org/some/other/path?newquery=3",
		false,
	}, {
		"path only",
		http.StatusFound,
		"/some/other/path",
		"https://incoming.example.org/some/other/path?foo=1&bar=2",
		false,
	}, {
		"path and query",
		http.StatusFound,
		"/some/other/path?newquery=3",
		"https://incoming.example.org/some/other/path?newquery=3",
		false,
	}, {
		"query only",
		http.StatusFound,
		"?newquery=3",
		"https://incoming.example.org/some/path?newquery=3",
		false,
	}, {
		"schema and path",
		http.StatusFound,
		"http:///some/other/path",
		"http://incoming.example.org/some/other/path?foo=1&bar=2",
		false,
	}, {
		"schema, path and query",
		http.StatusFound,
		"http:///some/other/path?newquery=3",
		"http://incoming.example.org/some/other/path?newquery=3",
		false,
	}, {
		"schema and query",
		http.StatusFound,
		"http://?newquery=3",
		"http://incoming.example.org/some/path?newquery=3",
		false,
	}, {
		"different code",
		http.StatusMovedPermanently,
		"/some/path",
		"https://incoming.example.org/some/path?foo=1&bar=2",
		false,
	}} {
		for _, tii := range []struct {
			msg  string
			name string
		}{{
			"deprecated",
			RedirectName,
		}, {
			"not deprecated",
			filters.RedirectToName,
		}} {
			t.Run(fmt.Sprintf("%s/%s", ti.msg, tii.name), func(t *testing.T) {
				var args []any
				if ti.skipLocationArg {
					args = []any{float64(ti.code)}
				} else {
					args = []any{float64(ti.code), ti.filterLocation}
				}
				dc := testdataclient.New([]*eskip.Route{{
					Shunt: true,
					Filters: []*eskip.Filter{{
						Name: tii.name,
						Args: args}}},
				})
				defer dc.Close()

				tl := loggingtest.New()
				defer tl.Close()

				rt := routing.New(routing.Options{
					FilterRegistry: MakeRegistry(),
					DataClients:    []routing.DataClient{dc},
					Log:            tl,
				})
				defer rt.Close()

				p := proxy.WithParams(proxy.Params{
					Routing: rt,
				})
				defer p.Close()

				// pick up routing
				if err := tl.WaitFor("route settings applied", time.Second); err != nil {
					t.Error(err)
					return
				}

				req := &http.Request{
					URL:  &url.URL{Path: "/some/path", RawQuery: "foo=1&bar=2"},
					Host: "incoming.example.org"}
				w := httptest.NewRecorder()
				p.ServeHTTP(w, req)

				if w.Code != ti.code {
					t.Error("invalid status code", w.Code)
				}

				if w.Header().Get("Location") != ti.checkLocation {
					t.Error("invalid location", w.Header().Get("Location"))
				}
			})
		}
	}
}

func TestRedirectLower(t *testing.T) {
	for _, ti := range []struct {
		msg            string
		code           int
		filterLocation string
		checkLocation  string
	}{{
		"schema, host, path with uppercase",
		http.StatusFound,
		"http://redirect.example.org/SOME/OTHER/PATH",
		"http://redirect.example.org/some/other/path?foo=1&bar=2",
	}, {
		"schema, host, path with mixed case",
		http.StatusFound,
		"http://redirect.example.org/PAth",
		"http://redirect.example.org/path?foo=1&bar=2",
	}, {
		"schema, host, path with lowercase",
		http.StatusFound,
		"http://redirect.example.org/path",
		"http://redirect.example.org/path?foo=1&bar=2",
	}, {
		"schema, host, path, query with uppercase",
		http.StatusFound,
		"http://redirect.example.org/PATH?query=1",
		"http://redirect.example.org/path?query=1",
	}} {
		for _, tii := range []struct {
			msg  string
			name string
		}{{
			"lowercase",
			filters.RedirectToLowerName,
		}} {
			t.Run(fmt.Sprintf("%s/%s", ti.msg, tii.name), func(t *testing.T) {
				dc := testdataclient.New([]*eskip.Route{{
					Shunt: true,
					Filters: []*eskip.Filter{{
						Name: tii.name,
						Args: []any{float64(ti.code), ti.filterLocation}}}},
				})
				defer dc.Close()

				tl := loggingtest.New()
				defer tl.Close()

				rt := routing.New(routing.Options{
					FilterRegistry: MakeRegistry(),
					DataClients:    []routing.DataClient{dc},
					Log:            tl,
				})
				defer rt.Close()

				p := proxy.WithParams(proxy.Params{
					Routing: rt,
				})
				defer p.Close()

				if err := tl.WaitFor("route settings applied", time.Second); err != nil {
					t.Error(err)
					return
				}

				req := &http.Request{
					URL:  &url.URL{Path: "/some/path", RawQuery: "foo=1&bar=2"},
					Host: "incoming.example.org"}
				w := httptest.NewRecorder()
				p.ServeHTTP(w, req)

				if w.Code != ti.code {
					t.Error("invalid status code", w.Code)
				}

				if w.Header().Get("Location") != ti.checkLocation {
					t.Error("invalid location", w.Header().Get("Location"))
				}
			})
		}
	}
}

// TestRedirectQueryAndNormalizePath covers the query string examples in the
// redirectTo docs and checks how the -normalize-path option changes the
// Location header. Every case runs with path normalization enabled and
// disabled.
func TestRedirectQueryAndNormalizePath(t *testing.T) {
	for _, tt := range []struct {
		name       string
		filters    string
		requestURI string
		// wantNormalized is the Location with path normalization enabled,
		// wantRaw the Location with it disabled. An empty wantRaw means the
		// same as wantNormalized.
		wantNormalized string
		wantRaw        string
	}{
		// Query string handling. The location has its own path, so the
		// request path does not matter here.
		{
			name:           "incoming query is kept by default",
			filters:        `redirectTo(301, "https://example.com/new-path")`,
			requestURI:     "/old/path?incoming=true",
			wantNormalized: "https://example.com/new-path?incoming=true",
		},
		{
			name:           "stripQuery drops the incoming query",
			filters:        `stripQuery() -> redirectTo(301, "https://example.com/new-path")`,
			requestURI:     "/old/path?incoming=true",
			wantNormalized: "https://example.com/new-path",
		},
		{
			name:           "query in the location replaces the incoming query",
			filters:        `redirectTo(301, "https://example.com/new-path?filter=true")`,
			requestURI:     "/old/path?incoming=true",
			wantNormalized: "https://example.com/new-path?filter=true",
		},
		{
			name:           "setQuery adds a parameter to the incoming query",
			filters:        `setQuery("filter", "true") -> redirectTo(301, "https://example.com/new-path")`,
			requestURI:     "/old/path?incoming=true",
			wantNormalized: "https://example.com/new-path?filter=true&incoming=true",
		},
		{
			name:           "dropQuery removes one parameter of the incoming query",
			filters:        `dropQuery("drop") -> redirectTo(301, "https://example.com/new-path")`,
			requestURI:     "/old/path?incoming=true&drop=me",
			wantNormalized: "https://example.com/new-path?incoming=true",
		},
		{
			name:           "location path is used for an unnormalized request path",
			filters:        `redirectTo(301, "https://example.com/new-path")`,
			requestURI:     "/xyz/..;foo=bar/abc?q=1",
			wantNormalized: "https://example.com/new-path?q=1",
		},
		// The location has no path, so the request path is copied into it
		// and path normalization changes the result.
		{
			name:           "dotdot segment with parameter",
			filters:        `redirectTo(301, "https://example.com")`,
			requestURI:     "/xyz/..;foo=bar/abc?q=1",
			wantNormalized: "https://example.com/abc?q=1",
			wantRaw:        "https://example.com/xyz/..;foo=bar/abc?q=1",
		},
		{
			name:           "dot segment with empty parameter",
			filters:        `redirectTo(301, "https://example.com")`,
			requestURI:     "/a/.;/b",
			wantNormalized: "https://example.com/a/b",
			wantRaw:        "https://example.com/a/.;/b",
		},
		{
			name:           "double slash",
			filters:        `redirectTo(301, "https://example.com")`,
			requestURI:     "/a//b",
			wantNormalized: "https://example.com/a/b",
			wantRaw:        "https://example.com/a//b",
		},
		{
			name:           "trailing dot segment",
			filters:        `redirectTo(301, "https://example.com")`,
			requestURI:     "/a/b/.",
			wantNormalized: "https://example.com/a/b/",
			wantRaw:        "https://example.com/a/b/.",
		},
		{
			name:           "redirectToLower with dotdot segment",
			filters:        `redirectToLower(301, "https://example.com")`,
			requestURI:     "/XYZ/..;Foo=Bar/ABC?Q=1",
			wantNormalized: "https://example.com/abc?Q=1",
			wantRaw:        "https://example.com/xyz/..;foo=bar/abc?Q=1",
		},
	} {
		for _, normalizePath := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/normalizePath=%t", tt.name, normalizePath), func(t *testing.T) {
				want := tt.wantNormalized
				if !normalizePath && tt.wantRaw != "" {
					want = tt.wantRaw
				}

				tl := loggingtest.New()
				defer tl.Close()

				cfg := proxytest.Config{
					RoutingOptions: routing.Options{
						FilterRegistry: MakeRegistry(),
					},
					ProxyParams: proxy.Params{
						CloseIdleConnsPeriod: -time.Second,
					},
					Routes: eskip.MustParse(fmt.Sprintf(`r: * -> %s -> <shunt>`, tt.filters)),
				}
				if normalizePath {
					cfg.CustomHttpHandlerWrap = func(handler http.Handler) http.Handler {
						return &snet.PathPatch{
							Enabled: true,
							Log:     tl,
							Handler: handler,
						}
					}
				}

				p := cfg.Create()
				defer p.Close()

				req, err := http.NewRequest(http.MethodGet, p.URL+tt.requestURI, nil)
				if err != nil {
					t.Fatal(err)
				}

				rsp, err := p.Client().Transport.RoundTrip(req)
				if err != nil {
					t.Fatalf("Failed to get response: %v", err)
				}
				defer rsp.Body.Close()

				if rsp.StatusCode != http.StatusMovedPermanently {
					t.Fatalf("StatusCode = %d, want %d", rsp.StatusCode, http.StatusMovedPermanently)
				}
				if got := rsp.Header.Get("Location"); got != want {
					t.Errorf("Location = %q, want %q", got, want)
				}
			})
		}
	}
}
