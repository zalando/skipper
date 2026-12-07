package net

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zalando/skipper/logging/loggingtest"
)

func TestNormalizePath(t *testing.T) {
	for _, tt := range []struct {
		input string
		want  string
	}{
		{input: "", want: "/"},
		{input: "/xyz", want: "/xyz"},
		{input: "/a/b/../c", want: "/a/c"},
		{input: "/a/b/./c", want: "/a/b/c"},
		{input: "a/b/../c", want: "/a/c"},
		{input: "/a/b/../../../../c", want: "/c"},
		{input: "/%c0%af", want: "/%c0%af"},
		{input: "/%5c%25", want: "/%5c%25"},
		{input: "//a///b//", want: "/a/b/"},
		{input: "/xyz/..;foo=bar/abc", want: "/abc"},
		{input: "/..;foo=bar/abc", want: "/abc"},
		{input: "/xyz/..;foo=bar", want: "/"},
		{input: "/xyz/..;", want: "/"},
		{input: "/a/..;foo/b/..;bar/c", want: "/c"},
		{input: "/a/..;param1;param2/b", want: "/b"},
		{input: "/xyz/..foo", want: "/xyz/..foo"},
		{input: "/xyz/...;foo", want: "/xyz/...;foo"},
		{input: "/xyz/.;foo=bar/abc", want: "/xyz/abc"},
		{input: "/.;foo=bar/abc", want: "/abc"},
		{input: "/xyz/.;foo=bar", want: "/xyz/"},
		{input: "/xyz/.;", want: "/xyz/"},
		{input: "/a/.;foo/b/.;bar/c", want: "/a/b/c"},
		{input: "/a/.;param1;param2/b", want: "/a/b"},
		{input: "/xyz/.foo", want: "/xyz/.foo"},
		{input: "/xyz/..;foo=bar/.;v1=2,v2=3/abc", want: "/abc"},
		{input: "/..;foo=bar/abc/.;mmm", want: "/abc/"},
		{input: "/.;aaa/..;foo=bar/abc/.;mmm", want: "/abc/"},
		{input: "/xyz/..;foo=bar/.;fff=zzz", want: "/"},
		{input: "/.;aa=bb/..;/xyz/.;foo=bar/abc/.;fff,bbb/remove;me=yes/.;skip/..;try=again/lastone;true/.;", want: "/xyz/abc/lastone;true/"},
	} {
		t.Run(fmt.Sprintf("%q->%q", tt.input, tt.want), func(t *testing.T) {
			if got := normalizePath(tt.input); got != tt.want {
				t.Errorf("normalizePath(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestPathPatch(t *testing.T) {
	for _, tt := range []struct {
		name           string
		target         string
		wantPath       string
		wantRawPath    string
		wantRequestURI string
		wantLogged     bool
	}{
		{
			name:           "already normalized path",
			target:         "http://example.org/xyz",
			wantPath:       "/xyz",
			wantRawPath:    "",
			wantRequestURI: "/xyz",
			wantLogged:     false,
		},
		{
			name:           "percent-encoded dotdot segment",
			target:         "http://example.org/a/b/%2E%2E/c",
			wantPath:       "/a/c",
			wantRawPath:    "",
			wantRequestURI: "/a/c",
			wantLogged:     true,
		},
		{
			name:           "percent-encoded semicolon in dotdot segment",
			target:         "http://example.org/xyz/..%3bfoo=bar/abc",
			wantPath:       "/abc",
			wantRawPath:    "",
			wantRequestURI: "/abc",
			wantLogged:     true,
		},
		{
			name:           "mixed dot segments with parameters and query collapsing to root",
			target:         "http://example.org/xyz/..;foo=bar/.;fff=zzz?blah=woops",
			wantPath:       "/",
			wantRawPath:    "",
			wantRequestURI: "/?blah=woops",
			wantLogged:     true,
		},
		{
			name:           "mixed dot segments with parameters and remaining segment with parameter and query",
			target:         "http://example.org/xyz/..;foo=bar/.;fff=zzz/remain;blah-bluh?query",
			wantPath:       "/remain;blah-bluh",
			wantRawPath:    "",
			wantRequestURI: "/remain;blah-bluh?query",
			wantLogged:     true,
		},
		{
			name:           "dotdot parameter in path and dot parameter in query",
			target:         "http://example.org/xyz/remove/..;foo?param=/.;foo",
			wantPath:       "/xyz/",
			wantRawPath:    "",
			wantRequestURI: "/xyz/?param=/.;foo",
			wantLogged:     true,
		},
		{
			name:           "dotdot parameter only in query",
			target:         "http://example.org/xyz?param=/..;foo",
			wantPath:       "/xyz",
			wantRawPath:    "",
			wantRequestURI: "/xyz?param=/..;foo",
			wantLogged:     false,
		},
		{
			name:           "dot parameter only in query",
			target:         "http://example.org/xyz?param=/.;foo",
			wantPath:       "/xyz",
			wantRawPath:    "",
			wantRequestURI: "/xyz?param=/.;foo",
			wantLogged:     false,
		},
		{
			name:           "complex dot and dotdot segments with parameters",
			target:         "http://example.org/.;aa=bb/..;/xyz/.;foo=bar/abc/.;fff,bbb/remove;me=yes/.;skip/..;try=again/lastone;true/.;",
			wantPath:       "/xyz/abc/lastone;true/",
			wantRawPath:    "",
			wantRequestURI: "/xyz/abc/lastone;true/",
			wantLogged:     true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tl := loggingtest.New()
			defer tl.Close()

			var gotPath, gotRawPath, gotRequestURI string
			ph := &PathPatch{
				Enabled: true,
				Log:     tl,
				Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					gotPath = r.URL.Path
					gotRawPath = r.URL.RawPath
					gotRequestURI = r.URL.RequestURI()
				}),
			}

			req, err := http.NewRequest(http.MethodGet, tt.target, nil)
			if err != nil {
				t.Fatal(err)
			}

			ph.ServeHTTP(httptest.NewRecorder(), req)

			if gotPath != tt.wantPath {
				t.Errorf("Path = %q, want %q", gotPath, tt.wantPath)
			}
			if gotRawPath != tt.wantRawPath {
				t.Errorf("RawPath = %q, want %q", gotRawPath, tt.wantRawPath)
			}
			if gotRequestURI != tt.wantRequestURI {
				t.Errorf("RequestURI = %q, want %q", gotRequestURI, tt.wantRequestURI)
			}

			if tt.wantLogged {
				if err := tl.WaitFor("Normalized path", 100*time.Millisecond); err != nil {
					t.Errorf("expected log message, got error: %v", err)
				}
			} else if count := tl.Count("Normalized path"); count != 0 {
				t.Errorf("expected no log message, got %d", count)
			}
		})
	}
}
