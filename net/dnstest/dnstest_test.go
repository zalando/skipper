package dnstest

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func withHostname(addr, host string) string {
	u, _ := url.Parse(addr)
	u.Host = net.JoinHostPort(host, u.Port())
	return u.String()
}

func TestLocalHostnames(t *testing.T) {
	const alias = "bar.foo.test"

	resolver := LoopbackResolver(t, alias)

	requestHostname := ""
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestHostname, _, _ = net.SplitHostPort(r.Host)
	}))
	defer ts.Close()

	tr := &http.Transport{
		DialContext: (&net.Dialer{Resolver: resolver}).DialContext,
	}
	t.Cleanup(tr.CloseIdleConnections)
	client := &http.Client{Transport: tr}

	res, err := client.Get(withHostname(ts.URL, alias))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	if requestHostname != alias {
		t.Errorf("expected: %s, got: %s", alias, requestHostname)
	}
}

func TestLoopbackResolverParallel(t *testing.T) {
	for _, tc := range []struct {
		name      string
		allowed   string
		forbidden string
	}{
		{"first", "one.skipper.test", "two.skipper.test"},
		{"second", "two.skipper.test", "one.skipper.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			resolver := LoopbackResolver(t, tc.allowed)

			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			defer ts.Close()

			tr := &http.Transport{
				DialContext: (&net.Dialer{Resolver: resolver}).DialContext,
			}
			t.Cleanup(tr.CloseIdleConnections)
			client := &http.Client{Transport: tr}

			res, err := client.Get(withHostname(ts.URL, tc.allowed))
			if err != nil {
				t.Fatalf("expected %s to resolve: %v", tc.allowed, err)
			}
			res.Body.Close()

			res, err = client.Get(withHostname(ts.URL, tc.forbidden))
			if err == nil {
				res.Body.Close()
				t.Fatalf("expected %s to fail resolution", tc.forbidden)
			}
		})
	}
}
