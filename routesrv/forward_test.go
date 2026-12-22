package routesrv_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AlexanderYastrebov/noleak"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zalando/skipper"
	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/eskipfile"
	"github.com/zalando/skipper/filters/builtin"
	"github.com/zalando/skipper/predicates/primitive"
	"github.com/zalando/skipper/predicates/traffic"
	"github.com/zalando/skipper/proxy/proxytest"
	"github.com/zalando/skipper/routesrv"
	"github.com/zalando/skipper/routing"
)

type forwardTestBackend struct {
	server *httptest.Server
	hits   atomic.Int32

	mu        sync.Mutex
	lastFlags string
}

func newForwardTestBackend(t *testing.T, body string) *forwardTestBackend {
	t.Helper()

	b := &forwardTestBackend{}
	b.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.hits.Add(1)
		b.mu.Lock()
		b.lastFlags = r.Header.Get("x-skipper-request-flags")
		b.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(b.server.Close)
	return b
}

func (b *forwardTestBackend) reset() {
	b.hits.Store(0)
	b.mu.Lock()
	b.lastFlags = ""
	b.mu.Unlock()
}

func (b *forwardTestBackend) flags() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastFlags
}

func startRouteSrvFromYAML(t *testing.T, spec string, opts skipper.Options) *routesrv.RouteServer {
	t.Helper()
	tl.Reset()
	t.Cleanup(tl.Reset)

	ks, _ := newKubeServer(t, strings.NewReader(spec))
	ks.Start()
	t.Cleanup(ks.Close)

	opts.SourcePollTimeout = pollInterval
	opts.Kubernetes = true
	opts.KubernetesURL = ks.URL

	rs := newRouteServerWithOptions(t, opts)
	rs.StartUpdates()
	t.Cleanup(rs.StopUpdates)

	require.NoError(t, tl.WaitFor(routesrv.LogRoutesInitialized, waitTimeout))
	return rs
}

func startProxyFromRouteSrv(t *testing.T, rs *routesrv.RouteServer, preProcessors []routing.PreProcessor) *proxytest.TestProxy {
	t.Helper()

	rsSrv := httptest.NewServer(rs)
	t.Cleanup(rsSrv.Close)

	dc, err := eskipfile.RemoteWatch(&eskipfile.RemoteWatchOptions{
		RemoteFile:    rsSrv.URL + "/routes",
		FailOnStartup: true,
		HTTPTimeout:   waitTimeout,
	})
	require.NoError(t, err)
	if c, ok := dc.(interface{ Close() }); ok {
		t.Cleanup(c.Close)
	}

	p := proxytest.WithRoutingOptions(builtin.MakeRegistry(), routing.Options{
		DataClients:   []routing.DataClient{dc},
		Predicates:    []routing.PredicateSpec{primitive.NewTrue(), traffic.New(), traffic.NewSegment()},
		PreProcessors: preProcessors,
		PollTimeout:   time.Hour,
	})
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func doForwardProxyRequest(t *testing.T, client *proxytest.TestClient, rawURL, host string, headers map[string]string) (*http.Response, string) {
	t.Helper()

	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	require.NoError(t, err)
	if host != "" {
		req.Host = host
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, string(body)
}

func assertRouteSrvLoopResponse(t *testing.T, resp *http.Response, body, routeID string) {
	t.Helper()

	expectedMsg := fmt.Sprintf("routing-loop-detected in route %q", routeID)
	assert.Equal(t, 465, resp.StatusCode)
	assert.Equal(t, expectedMsg, resp.Header.Get("X-Skipper-Response-Flags"))
	assert.Equal(t, expectedMsg, body)
}

func routeByID(t *testing.T, routes []*eskip.Route, id string) *eskip.Route {
	t.Helper()

	for _, r := range routes {
		if r.Id == id {
			return r
		}
	}
	t.Fatalf("route %q not found in %d routes", id, len(routes))
	return nil
}

func TestForwardBackendEmptyURL(t *testing.T) {
	spec := `
apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: fwd-rg
  namespace: default
spec:
  backends:
  - name: fwd
    type: forward
  routes:
  - pathSubtree: /fwd
    backends:
    - backendName: fwd
---
apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: normal-rg
  namespace: default
spec:
  backends:
  - name: normal
    type: network
    address: http://normal.example
  routes:
  - pathSubtree: /normal
    backends:
    - backendName: normal
`
	rs := startRouteSrvFromYAML(t, spec, skipper.Options{
		ForwardBackendURL: "",
	})

	w := getRoutes(rs)
	wantHTTPCode(t, w, http.StatusOK)

	got, err := eskip.Parse(w.Body.String())
	require.NoError(t, err)
	require.Len(t, got, 2)

	fwd := routeByID(t, got, "kube_rg__default__fwd_rg__all__0_0")
	assert.Equal(t, eskip.BackendType(eskip.ForwardBackend), fwd.BackendType)
	assert.Empty(t, fwd.Backend)
	assert.Empty(t, fwd.Filters)

	normal := routeByID(t, got, "kube_rg__default__normal_rg__all__0_0")
	assert.Equal(t, eskip.BackendType(eskip.NetworkBackend), normal.BackendType)
	assert.Equal(t, "http://normal.example", normal.Backend)
}

func TestForwardBackendWithDefaultFilters(t *testing.T) {
	spec := `
apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: mixed-rg
  namespace: default
spec:
  backends:
  - name: fwd
    type: forward
  - name: normal
    type: network
    address: http://normal.example
  routes:
  - pathSubtree: /fwd
    backends:
    - backendName: fwd
  - pathSubtree: /normal
    backends:
    - backendName: normal
`
	rs := startRouteSrvFromYAML(t, spec, skipper.Options{
		ForwardBackendURL: "http://forward.example",
		DefaultFilters: &eskip.DefaultFilters{
			Prepend: []*eskip.Filter{
				{Name: "setRequestHeader", Args: []any{"X-Default-Pre", "pre"}},
			},
			Append: []*eskip.Filter{
				{Name: "setResponseHeader", Args: []any{"X-Default-Post", "post"}},
			},
		},
	})

	w := getRoutes(rs)
	wantHTTPCode(t, w, http.StatusOK)

	got, err := eskip.Parse(w.Body.String())
	require.NoError(t, err)
	require.Len(t, got, 3)

	fwd := routeByID(t, got, "kube_rg__default__mixed_rg__all__0_0")
	assert.Equal(t, eskip.BackendType(eskip.NetworkBackend), fwd.BackendType)
	assert.Equal(t, "http://forward.example", fwd.Backend)
	require.Len(t, fwd.Filters, 1)
	assert.Equal(t, "appendRequestHeader", fwd.Filters[0].Name)

	loop := routeByID(t, got, "kube_rg__default__mixed_rg__all__0_0_loop")
	assert.Equal(t, eskip.BackendType(eskip.ShuntBackend), loop.BackendType)
	require.Len(t, loop.Filters, 3)
	assert.Equal(t, "setResponseHeader", loop.Filters[0].Name)
	assert.Equal(t, "status", loop.Filters[1].Name)
	assert.Equal(t, "inlineContent", loop.Filters[2].Name)

	normal := routeByID(t, got, "kube_rg__default__mixed_rg__all__1_0")
	assert.Equal(t, eskip.BackendType(eskip.NetworkBackend), normal.BackendType)
	assert.Equal(t, "http://normal.example", normal.Backend)
	require.Len(t, normal.Filters, 2)
	assert.Equal(t, "setRequestHeader", normal.Filters[0].Name)
	assert.Equal(t, "setResponseHeader", normal.Filters[1].Name)
}

func TestForwardBackendPreservesAnnotateFilters(t *testing.T) {
	spec := `
apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: annotate-rg
  namespace: default
spec:
  backends:
  - name: fwd
    type: forward
  routes:
  - pathSubtree: /fwd
    filters:
    - annotate("route-key", "route-val")
    - status(254)
    backends:
    - backendName: fwd
`
	rs := startRouteSrvFromYAML(t, spec, skipper.Options{
		ForwardBackendURL: "http://forward.example",
		DefaultFilters: &eskip.DefaultFilters{
			Prepend: []*eskip.Filter{
				{Name: "annotate", Args: []any{"default-key", "default-val"}},
				{Name: "setRequestHeader", Args: []any{"X-Drop", "drop"}},
			},
		},
	})

	w := getRoutes(rs)
	wantHTTPCode(t, w, http.StatusOK)

	got, err := eskip.Parse(w.Body.String())
	require.NoError(t, err)
	require.Len(t, got, 2)

	fwd := routeByID(t, got, "kube_rg__default__annotate_rg__all__0_0")
	assert.Equal(t, eskip.BackendType(eskip.NetworkBackend), fwd.BackendType)
	assert.Equal(t, "http://forward.example", fwd.Backend)
	require.Len(t, fwd.Filters, 3)
	assert.Equal(t, &eskip.Filter{Name: "annotate", Args: []any{"default-key", "default-val"}}, fwd.Filters[0])
	assert.Equal(t, &eskip.Filter{Name: "annotate", Args: []any{"route-key", "route-val"}}, fwd.Filters[1])
	assert.Equal(t, "appendRequestHeader", fwd.Filters[2].Name)

	loop := routeByID(t, got, "kube_rg__default__annotate_rg__all__0_0_loop")
	assert.Equal(t, eskip.BackendType(eskip.ShuntBackend), loop.BackendType)
	require.Len(t, loop.Filters, 5)
	assert.Equal(t, &eskip.Filter{Name: "annotate", Args: []any{"default-key", "default-val"}}, loop.Filters[0])
	assert.Equal(t, &eskip.Filter{Name: "annotate", Args: []any{"route-key", "route-val"}}, loop.Filters[1])
	assert.Equal(t, "setResponseHeader", loop.Filters[2].Name)
	assert.Equal(t, "status", loop.Filters[3].Name)
	assert.Equal(t, "inlineContent", loop.Filters[4].Name)
}

func TestForwardBackendWithCloneRoute(t *testing.T) {
	spec := `
apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: clone-rg
  namespace: default
spec:
  hosts:
  - clone.example.test
  backends:
  - name: fwd
    type: forward
  routes:
  - pathSubtree: /fwd
    backends:
    - backendName: fwd
`
	rs := startRouteSrvFromYAML(t, spec, skipper.Options{
		ForwardBackendURL: "http://forward.example",
		CloneRoute: []*eskip.Clone{
			eskip.NewClone(regexp.MustCompile(`PathSubtree\("/fwd"\)`), `PathSubtree("/fwd-clone")`),
		},
	})

	w := getRoutes(rs)
	wantHTTPCode(t, w, http.StatusOK)

	got, err := eskip.Parse(w.Body.String())
	require.NoError(t, err)
	require.Len(t, got, 5)

	origID := "kube_rg__default__clone_rg__all__0_0"
	orig := routeByID(t, got, origID)
	assert.Equal(t, eskip.BackendType(eskip.NetworkBackend), orig.BackendType)
	assert.Equal(t, "http://forward.example", orig.Backend)
	require.Len(t, orig.Filters, 1)
	assert.Equal(t, "appendRequestHeader", orig.Filters[0].Name)
	assert.True(t, strings.HasPrefix(orig.Filters[0].Args[1].(string), origID+":"))

	origLoop := routeByID(t, got, origID+"_loop")
	assert.Equal(t, eskip.BackendType(eskip.ShuntBackend), origLoop.BackendType)

	clonedID := "clone_" + origID
	cloned := routeByID(t, got, clonedID)
	assert.Equal(t, eskip.BackendType(eskip.NetworkBackend), cloned.BackendType)
	assert.Equal(t, "http://forward.example", cloned.Backend)
	require.Len(t, cloned.Filters, 1)
	assert.Equal(t, "appendRequestHeader", cloned.Filters[0].Name)
	assert.True(t, strings.HasPrefix(cloned.Filters[0].Args[1].(string), clonedID+":"))

	clonedLoop := routeByID(t, got, clonedID+"_loop")
	assert.Equal(t, eskip.BackendType(eskip.ShuntBackend), clonedLoop.BackendType)
}

func TestForwardBackendIngressAndRouteGroupXCount(t *testing.T) {
	spec := `
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: ingfwd
  namespace: default
  annotations:
    zalando.org/skipper-backend: forward
    zalando.org/skipper-filter: status(254)
spec:
  rules:
  - host: ing.example.test
    http:
      paths:
      - backend:
          service:
            name: ingfwd
            port:
              number: 80
        pathType: ImplementationSpecific
---
apiVersion: v1
kind: Service
metadata:
  name: ingfwd
  namespace: default
spec:
  clusterIP: 10.3.190.97
  ports:
  - name: main
    port: 80
    protocol: TCP
    targetPort: 7272
  type: ClusterIP
---
apiVersion: v1
kind: Endpoints
metadata:
  name: ingfwd
  namespace: default
subsets:
- addresses:
  - ip: 10.2.9.103
  ports:
  - name: main
    port: 7272
    protocol: TCP
---
apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: rgfwd
  namespace: default
spec:
  hosts:
  - rg.example.test
  backends:
  - name: fwd
    type: forward
  - name: normal
    type: network
    address: http://normal.example
  routes:
  - pathSubtree: /fwd
    backends:
    - backendName: fwd
  - pathSubtree: /normal
    backends:
    - backendName: normal
`
	rs := startRouteSrvFromYAML(t, spec, skipper.Options{
		ForwardBackendURL: "http://forward.example",
	})

	w := getRoutes(rs)
	wantHTTPCode(t, w, http.StatusOK)

	got, err := eskip.Parse(w.Body.String())
	require.NoError(t, err)
	assert.Equal(t, strconv.Itoa(len(got)), w.Header().Get("X-Count"))

	ingID := "kube_default__ingfwd__ing_example_test____ingfwd"
	ingFwd := routeByID(t, got, ingID)
	assert.Equal(t, eskip.BackendType(eskip.NetworkBackend), ingFwd.BackendType)
	assert.Equal(t, "http://forward.example", ingFwd.Backend)
	require.Len(t, ingFwd.Filters, 1)
	assert.Equal(t, "appendRequestHeader", ingFwd.Filters[0].Name)
	assert.Equal(t, eskip.BackendType(eskip.ShuntBackend), routeByID(t, got, ingID+"_loop").BackendType)

	rgID := "kube_rg__default__rgfwd__all__0_0"
	rgFwd := routeByID(t, got, rgID)
	assert.Equal(t, eskip.BackendType(eskip.NetworkBackend), rgFwd.BackendType)
	assert.Equal(t, "http://forward.example", rgFwd.Backend)
	assert.Equal(t, eskip.BackendType(eskip.ShuntBackend), routeByID(t, got, rgID+"_loop").BackendType)

	normal := routeByID(t, got, "kube_rg__default__rgfwd__all__1_0")
	assert.Equal(t, eskip.BackendType(eskip.NetworkBackend), normal.BackendType)
	assert.Equal(t, "http://normal.example", normal.Backend)
}

func TestForwardBackendTrafficSplitLoopRoute(t *testing.T) {
	spec := `
apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: split-rg
  namespace: default
spec:
  hosts:
  - split.example.test
  backends:
  - name: fwd
    type: forward
  - name: normal
    type: network
    address: http://normal.example
  routes:
  - pathSubtree: /split
    backends:
    - backendName: fwd
      weight: 50
    - backendName: normal
      weight: 50
`
	rs := startRouteSrvFromYAML(t, spec, skipper.Options{
		ForwardBackendURL: "http://forward.example",
	})

	w := getRoutes(rs)
	wantHTTPCode(t, w, http.StatusOK)

	got, err := eskip.Parse(w.Body.String())
	require.NoError(t, err)

	var loopRoute *eskip.Route
	for _, r := range got {
		if strings.HasSuffix(r.Id, "_loop") {
			loopRoute = r
			break
		}
	}
	require.NotNil(t, loopRoute)
	assert.Equal(t, eskip.BackendType(eskip.ShuntBackend), loopRoute.BackendType)

	var hasTrue bool
	for _, p := range loopRoute.Predicates {
		assert.NotEqual(t, "Traffic", p.Name)
		assert.NotEqual(t, "TrafficSegment", p.Name)
		if p.Name == "True" {
			hasTrue = true
		}
	}
	assert.True(t, hasTrue)
	assert.NotEmpty(t, loopRoute.HeaderRegexps["x-skipper-request-flags"])
}

func TestForwardBackendViaRouteSrvLoopDetection(t *testing.T) {
	noleak.Check(t)

	t.Run("forwarding_and_header_replay", func(t *testing.T) {
		fwdBackend := newForwardTestBackend(t, "forwarded")
		normalBackend := newForwardTestBackend(t, "normal")

		spec := fmt.Sprintf(`
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: ingfwd
  namespace: default
  annotations:
    zalando.org/skipper-backend: forward
    zalando.org/skipper-filter: status(254)
spec:
  rules:
  - host: ing.example.test
    http:
      paths:
      - backend:
          service:
            name: ingfwd
            port:
              number: 80
        pathType: ImplementationSpecific
---
apiVersion: v1
kind: Service
metadata:
  name: ingfwd
  namespace: default
spec:
  clusterIP: 10.3.190.97
  ports:
  - name: main
    port: 80
    protocol: TCP
    targetPort: 7272
  type: ClusterIP
---
apiVersion: v1
kind: Endpoints
metadata:
  name: ingfwd
  namespace: default
subsets:
- addresses:
  - ip: 10.2.9.103
  ports:
  - name: main
    port: 7272
    protocol: TCP
---
apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: rgfwd
  namespace: default
spec:
  hosts:
  - rg.example.test
  backends:
  - name: fwd
    type: forward
  - name: normal
    type: network
    address: %s
  routes:
  - pathSubtree: /fwd
    filters:
    - status(254)
    backends:
    - backendName: fwd
  - pathSubtree: /normal
    backends:
    - backendName: normal
`, normalBackend.server.URL)

		rs := startRouteSrvFromYAML(t, spec, skipper.Options{
			ForwardBackendURL: fwdBackend.server.URL,
		})
		p := startProxyFromRouteSrv(t, rs, nil)
		client := p.Client()
		t.Cleanup(client.CloseIdleConnections)

		for _, tc := range []struct {
			host    string
			path    string
			routeID string
		}{
			{host: "ing.example.test", path: "/", routeID: "kube_default__ingfwd__ing_example_test____ingfwd"},
			{host: "rg.example.test", path: "/fwd", routeID: "kube_rg__default__rgfwd__all__0_0"},
		} {
			fwdBackend.reset()
			resp, body := doForwardProxyRequest(t, client, p.URL+tc.path, tc.host, nil)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, "forwarded", body)
			assert.Equal(t, int32(1), fwdBackend.hits.Load())

			flag := fwdBackend.flags()
			assert.True(t, strings.HasPrefix(flag, tc.routeID+":"), "got flag %q", flag)

			fwdBackend.reset()
			loopResp, loopBody := doForwardProxyRequest(t, client, p.URL+tc.path, tc.host, map[string]string{
				"x-skipper-request-flags": flag,
			})
			assertRouteSrvLoopResponse(t, loopResp, loopBody, tc.routeID)
			assert.Equal(t, int32(0), fwdBackend.hits.Load())

			fwdBackend.reset()
			multiResp, multiBody := doForwardProxyRequest(t, client, p.URL+tc.path, tc.host, map[string]string{
				"x-skipper-request-flags": "other_route:0123456789abcdef, " + flag + ", another:fedcba9876543210",
			})
			assertRouteSrvLoopResponse(t, multiResp, multiBody, tc.routeID)
			assert.Equal(t, int32(0), fwdBackend.hits.Load())

			fwdBackend.reset()
			otherResp, otherBody := doForwardProxyRequest(t, client, p.URL+tc.path, tc.host, map[string]string{
				"x-skipper-request-flags": "other_route:0123456789abcdef",
			})
			assert.Equal(t, http.StatusOK, otherResp.StatusCode)
			assert.Equal(t, "forwarded", otherBody)
			assert.Equal(t, int32(1), fwdBackend.hits.Load())
		}

		normalBackend.reset()
		resp, body := doForwardProxyRequest(t, client, p.URL+"/normal", "rg.example.test", nil)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "normal", body)
		assert.Equal(t, int32(1), normalBackend.hits.Load())
		assert.Empty(t, normalBackend.flags())

		normalBackend.reset()
		resp2, body2 := doForwardProxyRequest(t, client, p.URL+"/normal", "rg.example.test", map[string]string{
			"x-skipper-request-flags": fwdBackend.flags(),
		})
		assert.Equal(t, http.StatusOK, resp2.StatusCode)
		assert.Equal(t, "normal", body2)
		assert.Equal(t, int32(1), normalBackend.hits.Load())
	})

	t.Run("real_proxy_back_loop", func(t *testing.T) {
		var proxyURL atomic.Value
		var backendHits atomic.Int32

		backendClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		t.Cleanup(backendClient.CloseIdleConnections)

		loopingBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			backendHits.Add(1)
			target := proxyURL.Load().(string)
			outReq, err := http.NewRequestWithContext(r.Context(), r.Method, target+r.URL.RequestURI(), nil)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			outReq.Host = "loop.example.test"
			outReq.Header = r.Header.Clone()

			rsp, err := backendClient.Do(outReq)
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
		}))
		t.Cleanup(loopingBackend.Close)

		spec := `
apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: loop-rg
  namespace: default
spec:
  hosts:
  - loop.example.test
  backends:
  - name: fwd
    type: forward
  routes:
  - pathSubtree: /
    backends:
    - backendName: fwd
`
		rs := startRouteSrvFromYAML(t, spec, skipper.Options{
			ForwardBackendURL: loopingBackend.URL,
		})
		p := startProxyFromRouteSrv(t, rs, nil)
		proxyURL.Store(p.URL)

		client := p.Client()
		t.Cleanup(client.CloseIdleConnections)

		resp, body := doForwardProxyRequest(t, client, p.URL+"/test", "loop.example.test", nil)
		assertRouteSrvLoopResponse(t, resp, body, "kube_rg__default__loop_rg__all__0_0")
		assert.Equal(t, int32(1), backendHits.Load())
	})

	t.Run("double_preprocessing_idempotent", func(t *testing.T) {
		fwdBackend := newForwardTestBackend(t, "routesrv-target")
		otherBackend := newForwardTestBackend(t, "proxy-target")

		spec := `
apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: idem-rg
  namespace: default
spec:
  hosts:
  - idem.example.test
  backends:
  - name: fwd
    type: forward
  routes:
  - pathSubtree: /fwd
    backends:
    - backendName: fwd
`
		rs := startRouteSrvFromYAML(t, spec, skipper.Options{
			ForwardBackendURL: fwdBackend.server.URL,
		})
		p := startProxyFromRouteSrv(t, rs, []routing.PreProcessor{
			eskip.ForwardPreProcessor(otherBackend.server.URL),
		})

		client := p.Client()
		t.Cleanup(client.CloseIdleConnections)

		routeID := "kube_rg__default__idem_rg__all__0_0"
		resp, body := doForwardProxyRequest(t, client, p.URL+"/fwd", "idem.example.test", nil)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "routesrv-target", body)
		assert.Equal(t, int32(1), fwdBackend.hits.Load())
		assert.Equal(t, int32(0), otherBackend.hits.Load())

		flag := fwdBackend.flags()
		assert.True(t, strings.HasPrefix(flag, routeID+":"))

		fwdBackend.reset()
		loopResp, loopBody := doForwardProxyRequest(t, client, p.URL+"/fwd", "idem.example.test", map[string]string{
			"x-skipper-request-flags": flag,
		})
		assertRouteSrvLoopResponse(t, loopResp, loopBody, routeID)
		assert.Equal(t, int32(0), fwdBackend.hits.Load())
		assert.Equal(t, int32(0), otherBackend.hits.Load())
	})

	t.Run("traffic_split_loop_detection", func(t *testing.T) {
		fwdBackend := newForwardTestBackend(t, "forwarded")
		normalBackend := newForwardTestBackend(t, "normal")

		spec := fmt.Sprintf(`
apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: split-rg
  namespace: default
spec:
  hosts:
  - split.example.test
  backends:
  - name: fwd
    type: forward
  - name: normal
    type: network
    address: %s
  routes:
  - pathSubtree: /split
    backends:
    - backendName: fwd
      weight: 50
    - backendName: normal
      weight: 50
`, normalBackend.server.URL)

		rs := startRouteSrvFromYAML(t, spec, skipper.Options{
			ForwardBackendURL: fwdBackend.server.URL,
		})
		p := startProxyFromRouteSrv(t, rs, nil)

		client := p.Client()
		t.Cleanup(client.CloseIdleConnections)

		w := getRoutes(rs)
		wantHTTPCode(t, w, http.StatusOK)
		routes, err := eskip.Parse(w.Body.String())
		require.NoError(t, err)

		var fwdRouteID, flag string
		for _, r := range routes {
			if r.Backend == fwdBackend.server.URL && len(r.Filters) == 1 && r.Filters[0].Name == "appendRequestHeader" {
				fwdRouteID = r.Id
				flag = r.Filters[0].Args[1].(string)
				break
			}
		}
		require.NotEmpty(t, fwdRouteID)
		require.NotEmpty(t, flag)

		for range 20 {
			resp, body := doForwardProxyRequest(t, client, p.URL+"/split", "split.example.test", map[string]string{
				"x-skipper-request-flags": flag,
			})
			assertRouteSrvLoopResponse(t, resp, body, fwdRouteID)
		}
		assert.Equal(t, int32(0), fwdBackend.hits.Load())
		assert.Equal(t, int32(0), normalBackend.hits.Load())
	})
}
