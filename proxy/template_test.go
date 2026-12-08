package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/zalando/skipper/filters"
)

func TestNilCustomTemplateLookup(t *testing.T) {
	p := WithParams(Params{})
	defer p.Close()
	if got := (&context{proxy: p}).LookupTemplate("custom.value"); got != "" {
		t.Fatalf("nil lookup returned %q", got)
	}
}

func TestCustomTemplateLookupMissing(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Keep", r.Header.Get("X-Keep"))
		w.Header().Set("X-URI", r.URL.RequestURI())
	}))
	defer backend.Close()
	for _, tc := range []struct {
		name   string
		lookup filters.TemplateLookup
	}{
		{name: "nil"},
		{name: "empty", lookup: func(filters.FilterContext, string) string { return "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := fmt.Sprintf(`* -> setRequestHeader("X-Keep", "original") -> setRequestHeader("X-Keep", "${missing}") -> setPath("/${missing}") -> setQuery("key", "${missing}") -> "%s"`, backend.URL)
			tp, err := newTestProxyWithParams(route, Params{CustomTemplateLookup: tc.lookup})
			if err != nil {
				t.Fatal(err)
			}
			defer tp.close()
			rw := httptest.NewRecorder()
			tp.proxy.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, "http://example.org/original", nil))
			if got := rw.Header().Get("X-Keep"); got != "original" {
				t.Errorf("unresolved header changed to %q", got)
			}
			if got := rw.Header().Get("X-URI"); got != "/?key=" {
				t.Errorf("unresolved path/query produced %q, want /?key=", got)
			}
		})
	}
}

func TestCustomTemplateLookup(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Received", r.Header.Get("X-Custom"))
		w.Header().Set("X-Upstream", "ready")
	}))
	defer backend.Close()

	type lookupProxy struct {
		prefix string
		tp     *testProxy
		calls  *atomic.Int32
	}
	var proxies []lookupProxy
	for _, prefix := range []string{"first", "second"} {
		calls := new(atomic.Int32)
		lookup := func(ctx filters.FilterContext, name string) string {
			calls.Add(1)
			switch name {
			case "custom.value":
				return prefix + ":" + ctx.Request().Header.Get("X-Name")
			case "custom.response":
				if ctx.Response() == nil {
					t.Error("response-phase lookup has no current response")
					return ""
				}
				return prefix + ":" + ctx.Response().Header.Get("X-Upstream")
			default:
				t.Errorf("lookup received placeholder %q", name)
				return ""
			}
		}
		route := fmt.Sprintf(`* -> setRequestHeader("X-Custom", "${custom.value}") -> setResponseHeader("X-Resolved", "${custom.response}") -> "%s"`, backend.URL)
		tp, err := newTestProxyWithParams(route, Params{CustomTemplateLookup: lookup})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tp.close)
		proxies = append(proxies, lookupProxy{prefix, tp, calls})
	}
	for _, p := range proxies {
		t.Run(p.prefix, func(t *testing.T) {
			const requests = 8
			var wg sync.WaitGroup
			for range requests {
				wg.Add(1)
				go func() {
					defer wg.Done()
					req := httptest.NewRequest(http.MethodGet, "http://example.org/", nil)
					req.Header.Set("X-Name", "request")
					rw := httptest.NewRecorder()
					p.tp.proxy.ServeHTTP(rw, req)
					if got, want := rw.Header().Get("X-Received"), p.prefix+":request"; got != want {
						t.Errorf("received header %q, want %q", got, want)
					}
					if got, want := rw.Header().Get("X-Resolved"), p.prefix+":ready"; got != want {
						t.Errorf("resolved response header %q, want %q", got, want)
					}
				}()
			}
			wg.Wait()
			if p.calls.Load() != 2*int32(requests) {
				t.Errorf("lookup called %d times, want %d", p.calls.Load(), 2*requests)
			}
		})
	}
}
