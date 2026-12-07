package net_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/filters/builtin"
	"github.com/zalando/skipper/logging/loggingtest"
	snet "github.com/zalando/skipper/net"
	"github.com/zalando/skipper/proxy"
	"github.com/zalando/skipper/proxy/proxytest"
	"github.com/zalando/skipper/routing"
)

func TestPathPatchProxy(t *testing.T) {
	var (
		gotBackendPath       string
		gotBackendRequestURI string
	)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBackendPath = r.URL.Path
		gotBackendRequestURI = r.URL.RequestURI()
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	routes := eskip.MustParse(fmt.Sprintf(`
		admin: PathSubtree("/admin") -> status(403) -> <shunt>;
		api: * -> "%s";
	`, backend.URL))

	for _, tt := range []struct {
		name           string
		normalizePath  bool
		requestURI     string
		wantStatus     int
		wantPath       string
		wantRequestURI string
	}{
		{
			name:           "normalized dotdot with parameter reaches backend with clean path",
			normalizePath:  true,
			requestURI:     "/xyz/..;foo=bar/abc",
			wantStatus:     http.StatusOK,
			wantPath:       "/abc",
			wantRequestURI: "/abc",
		},
		{
			name:           "unnormalized dotdot with parameter when disabled reaches backend unchanged",
			normalizePath:  false,
			requestURI:     "/xyz/..;foo=bar/abc",
			wantStatus:     http.StatusOK,
			wantPath:       "/xyz/..;foo=bar/abc",
			wantRequestURI: "/xyz/..;foo=bar/abc",
		},
		{
			name:           "percent-encoded dotdot segment reaches backend with clean path",
			normalizePath:  true,
			requestURI:     "/a/b/%2E%2E/c",
			wantStatus:     http.StatusOK,
			wantPath:       "/a/c",
			wantRequestURI: "/a/c",
		},
		{
			name:           "percent-encoded semicolon in dotdot segment reaches backend with clean path",
			normalizePath:  true,
			requestURI:     "/xyz/..%3bfoo=bar/abc",
			wantStatus:     http.StatusOK,
			wantPath:       "/abc",
			wantRequestURI: "/abc",
		},
		{
			name:           "complex mixed dot and dotdot segments with parameters",
			normalizePath:  true,
			requestURI:     "/.;aa=bb/..;/xyz/.;foo=bar/abc/.;fff,bbb/remove;me=yes/.;skip/..;try=again/lastone;true/.;",
			wantStatus:     http.StatusOK,
			wantPath:       "/xyz/abc/lastone;true/",
			wantRequestURI: "/xyz/abc/lastone;true/",
		},
		{
			name:           "mixed dot segments with parameters and query",
			normalizePath:  true,
			requestURI:     "/xyz/..;foo=bar/.;fff=zzz/remain;blah-bluh?query",
			wantStatus:     http.StatusOK,
			wantPath:       "/remain;blah-bluh",
			wantRequestURI: "/remain;blah-bluh?query",
		},
		{
			name:           "dotdot parameter in path and dot parameter in query",
			normalizePath:  true,
			requestURI:     "/xyz/remove/..;foo?param=/.;foo",
			wantStatus:     http.StatusOK,
			wantPath:       "/xyz/",
			wantRequestURI: "/xyz/?param=/.;foo",
		},
		{
			name:          "normalized dotdot with parameter matches protected route",
			normalizePath: true,
			requestURI:    "/xyz/..;foo=bar/admin/secret",
			wantStatus:    http.StatusForbidden,
		},
		{
			name:          "normalized percent-encoded semicolon in dotdot matches protected route",
			normalizePath: true,
			requestURI:    "/xyz/..%3bfoo=bar/admin/secret",
			wantStatus:    http.StatusForbidden,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gotBackendPath = ""
			gotBackendRequestURI = ""

			tl := loggingtest.New()
			defer tl.Close()

			cfg := proxytest.Config{
				RoutingOptions: routing.Options{
					FilterRegistry: builtin.MakeRegistry(),
				},
				ProxyParams: proxy.Params{
					CloseIdleConnsPeriod: -time.Second,
				},
				Routes: routes,
			}
			if tt.normalizePath {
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

			if rsp.StatusCode != tt.wantStatus {
				t.Fatalf("StatusCode = %d, want %d", rsp.StatusCode, tt.wantStatus)
			}
			if gotBackendPath != tt.wantPath {
				t.Errorf("backend Path = %q, want %q", gotBackendPath, tt.wantPath)
			}
			if gotBackendRequestURI != tt.wantRequestURI {
				t.Errorf("backend RequestURI = %q, want %q", gotBackendRequestURI, tt.wantRequestURI)
			}
		})
	}
}
