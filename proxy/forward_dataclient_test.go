package proxy_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AlexanderYastrebov/noleak"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zalando/skipper/dataclients/kubernetes"
	"github.com/zalando/skipper/dataclients/kubernetes/kubernetestest"
	"github.com/zalando/skipper/dataclients/routestring"
	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/eskipfile"
	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/filters/builtin"
	"github.com/zalando/skipper/proxy/proxytest"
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

func doProxyRequest(t *testing.T, client *proxytest.TestClient, rawURL, host string, headers map[string]string) (*http.Response, string) {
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

func assertForwardRoute(t *testing.T, client *proxytest.TestClient, proxyURL, host, path, routeID string, fwdBackend *forwardTestBackend) string {
	t.Helper()

	fwdBackend.reset()
	resp, body := doProxyRequest(t, client, proxyURL+path, host, nil)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "forwarded", body)
	assert.Equal(t, int32(1), fwdBackend.hits.Load())

	flag := fwdBackend.flags()
	assert.True(t, strings.HasPrefix(flag, routeID+":"), "expected x-skipper-request-flags %q to start with %q", flag, routeID+":")

	fwdBackend.reset()
	expectedMsg := fmt.Sprintf("routing-loop-detected in route %q", routeID)
	loopResp, loopBody := doProxyRequest(t, client, proxyURL+path, host, map[string]string{
		"x-skipper-request-flags": flag,
	})
	assert.Equal(t, 465, loopResp.StatusCode)
	assert.Equal(t, expectedMsg, loopResp.Header.Get("x-skipper-response-flags"))
	assert.Equal(t, expectedMsg, loopBody)
	assert.Equal(t, int32(0), fwdBackend.hits.Load())

	return flag
}

func assertNormalRoute(t *testing.T, client *proxytest.TestClient, proxyURL, host, path, loopFlag string, normalBackend *forwardTestBackend) {
	t.Helper()

	normalBackend.reset()
	resp, body := doProxyRequest(t, client, proxyURL+path, host, nil)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "normal", body)
	assert.Equal(t, int32(1), normalBackend.hits.Load())
	assert.Empty(t, normalBackend.flags())

	normalBackend.reset()
	resp2, body2 := doProxyRequest(t, client, proxyURL+path, host, map[string]string{
		"x-skipper-request-flags": loopFlag,
	})
	assert.Equal(t, http.StatusOK, resp2.StatusCode)
	assert.Equal(t, "normal", body2)
	assert.Equal(t, int32(1), normalBackend.hits.Load())
}

func TestForwardDataClients(t *testing.T) {
	noleak.Check(t)

	t.Run("routestring", func(t *testing.T) {
		fwdBackend := newForwardTestBackend(t, "forwarded")
		normalBackend := newForwardTestBackend(t, "normal")

		routes := fmt.Sprintf(`
			fwd: Path("/fwd") -> status(254) -> <forward>;
			normal: Path("/normal") -> %q;
		`, normalBackend.server.URL)

		dc, err := routestring.New(routes)
		require.NoError(t, err)

		p := proxytest.WithRoutingOptions(builtin.MakeRegistry(), routing.Options{
			DataClients:   []routing.DataClient{dc},
			PreProcessors: []routing.PreProcessor{eskip.ForwardPreProcessor(fwdBackend.server.URL)},
			PollTimeout:   time.Hour,
		})
		t.Cleanup(func() { _ = p.Close() })

		client := p.Client()
		t.Cleanup(client.CloseIdleConnections)

		flag := assertForwardRoute(t, client, p.URL, "", "/fwd", "fwd", fwdBackend)
		assertNormalRoute(t, client, p.URL, "", "/normal", flag, normalBackend)
	})

	t.Run("eskipfile-local", func(t *testing.T) {
		fwdBackend := newForwardTestBackend(t, "forwarded")
		normalBackend := newForwardTestBackend(t, "normal")

		routes := fmt.Sprintf(`
			fwd_file: Path("/fwd") -> status(254) -> <forward>;
			normal_file: Path("/normal") -> %q;
		`, normalBackend.server.URL)

		filePath := filepath.Join(t.TempDir(), "routes.eskip")
		require.NoError(t, os.WriteFile(filePath, []byte(routes), 0600))

		dc, err := eskipfile.Open(filePath)
		require.NoError(t, err)

		p := proxytest.WithRoutingOptions(builtin.MakeRegistry(), routing.Options{
			DataClients:   []routing.DataClient{dc},
			PreProcessors: []routing.PreProcessor{eskip.ForwardPreProcessor(fwdBackend.server.URL)},
			PollTimeout:   time.Hour,
		})
		t.Cleanup(func() { _ = p.Close() })

		client := p.Client()
		t.Cleanup(client.CloseIdleConnections)

		flag := assertForwardRoute(t, client, p.URL, "", "/fwd", "fwd_file", fwdBackend)
		assertNormalRoute(t, client, p.URL, "", "/normal", flag, normalBackend)
	})

	t.Run("eskipfile-remote", func(t *testing.T) {
		fwdBackend := newForwardTestBackend(t, "forwarded")
		normalBackend := newForwardTestBackend(t, "normal")

		routes := fmt.Sprintf(`
			fwd_remote: Path("/fwd") -> status(254) -> <forward>;
			normal_remote: Path("/normal") -> %q;
		`, normalBackend.server.URL)

		routesSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, routes)
		}))
		t.Cleanup(routesSrv.Close)

		dc, err := eskipfile.RemoteWatch(&eskipfile.RemoteWatchOptions{
			RemoteFile:    routesSrv.URL,
			FailOnStartup: true,
		})
		require.NoError(t, err)
		if c, ok := dc.(interface{ Close() }); ok {
			t.Cleanup(c.Close)
		}

		p := proxytest.WithRoutingOptions(builtin.MakeRegistry(), routing.Options{
			DataClients:   []routing.DataClient{dc},
			PreProcessors: []routing.PreProcessor{eskip.ForwardPreProcessor(fwdBackend.server.URL)},
			PollTimeout:   time.Hour,
		})
		t.Cleanup(func() { _ = p.Close() })

		client := p.Client()
		t.Cleanup(client.CloseIdleConnections)

		flag := assertForwardRoute(t, client, p.URL, "", "/fwd", "fwd_remote", fwdBackend)
		assertNormalRoute(t, client, p.URL, "", "/normal", flag, normalBackend)
	})

	t.Run("kubernetes", func(t *testing.T) {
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

		api, err := kubernetestest.NewAPI(kubernetestest.TestAPIOptions{}, strings.NewReader(spec))
		require.NoError(t, err)

		apiSrv := httptest.NewServer(api)
		t.Cleanup(apiSrv.Close)

		dc, err := kubernetes.New(kubernetes.Options{
			KubernetesURL:     apiSrv.URL,
			ForwardBackendURL: fwdBackend.server.URL,
		})
		require.NoError(t, err)
		t.Cleanup(dc.Close)

		p := proxytest.WithRoutingOptions(builtin.MakeRegistry(), routing.Options{
			DataClients:   []routing.DataClient{dc},
			PreProcessors: []routing.PreProcessor{eskip.ForwardPreProcessor(fwdBackend.server.URL)},
			PollTimeout:   time.Hour,
		})
		t.Cleanup(func() { _ = p.Close() })

		client := p.Client()
		t.Cleanup(client.CloseIdleConnections)

		assertForwardRoute(t, client, p.URL, "ing.example.test", "/", "kube_default__ingfwd__ing_example_test____ingfwd", fwdBackend)
		rgFlag := assertForwardRoute(t, client, p.URL, "rg.example.test", "/fwd", "kube_rg__default__rgfwd__all__0_0", fwdBackend)
		assertNormalRoute(t, client, p.URL, "rg.example.test", "/normal", rgFlag, normalBackend)
	})

	t.Run("kubernetes-ingress-zero-endpoints", func(t *testing.T) {
		fwdBackend := newForwardTestBackend(t, "forwarded")

		spec := `
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: ingnoeps
  namespace: default
  annotations:
    zalando.org/skipper-backend: forward
    zalando.org/skipper-routes: Method("OPTIONS") -> status(200) -> <shunt>
spec:
  rules:
  - host: ing-no-eps.example.test
    http:
      paths:
      - backend:
          service:
            name: ingnoeps
            port:
              number: 80
        pathType: ImplementationSpecific
---
apiVersion: v1
kind: Service
metadata:
  name: ingnoeps
  namespace: default
spec:
  clusterIP: 10.3.190.98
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
  name: ingnoeps
  namespace: default
subsets: []
`

		api, err := kubernetestest.NewAPI(kubernetestest.TestAPIOptions{}, strings.NewReader(spec))
		require.NoError(t, err)

		apiSrv := httptest.NewServer(api)
		t.Cleanup(apiSrv.Close)

		dc, err := kubernetes.New(kubernetes.Options{
			KubernetesURL:     apiSrv.URL,
			ForwardBackendURL: fwdBackend.server.URL,
		})
		require.NoError(t, err)
		t.Cleanup(dc.Close)

		p := proxytest.WithRoutingOptions(builtin.MakeRegistry(), routing.Options{
			DataClients:   []routing.DataClient{dc},
			PreProcessors: []routing.PreProcessor{eskip.ForwardPreProcessor(fwdBackend.server.URL)},
			PollTimeout:   time.Hour,
		})
		t.Cleanup(func() { _ = p.Close() })

		client := p.Client()
		t.Cleanup(client.CloseIdleConnections)

		assertForwardRoute(t, client, p.URL, "ing-no-eps.example.test", "/", "kube_default__ingnoeps__ing_no_eps_example_test____ingnoeps", fwdBackend)

		fwdBackend.reset()
		req, err := http.NewRequest(http.MethodOptions, p.URL+"/", nil)
		require.NoError(t, err)
		req.Host = "ing-no-eps.example.test"

		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		_, err = io.ReadAll(resp.Body)
		require.NoError(t, err)

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, int32(0), fwdBackend.hits.Load())
	})
}

func TestForwardDataClientsNegative(t *testing.T) {
	noleak.Check(t)

	fwdBackend := newForwardTestBackend(t, "forwarded")

	incompleteRegistry := make(filters.Registry)
	incompleteRegistry.Register(builtin.NewStatus())

	tests := []struct {
		name           string
		registry       filters.Registry
		preProcessors  []routing.PreProcessor
		expectedStatus int
	}{
		{
			name:           "empty ForwardBackendURL",
			registry:       builtin.MakeRegistry(),
			preProcessors:  []routing.PreProcessor{eskip.ForwardPreProcessor("")},
			expectedStatus: http.StatusInternalServerError,
		},
		{
			name:           "missing ForwardPreProcessor",
			registry:       builtin.MakeRegistry(),
			preProcessors:  nil,
			expectedStatus: http.StatusInternalServerError,
		},
		{
			name:           "incomplete filter registry",
			registry:       incompleteRegistry,
			preProcessors:  []routing.PreProcessor{eskip.ForwardPreProcessor(fwdBackend.server.URL)},
			expectedStatus: http.StatusNotFound,
		},
		{
			name:           "malformed ForwardBackendURL",
			registry:       builtin.MakeRegistry(),
			preProcessors:  []routing.PreProcessor{eskip.ForwardPreProcessor("://invalid")},
			expectedStatus: http.StatusNotFound,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fwdBackend.reset()

			dc, err := routestring.New(`fwd: Path("/fwd") -> status(254) -> <forward>;`)
			require.NoError(t, err)

			p := proxytest.WithRoutingOptions(tc.registry, routing.Options{
				DataClients:   []routing.DataClient{dc},
				PreProcessors: tc.preProcessors,
				PollTimeout:   time.Hour,
			})
			t.Cleanup(func() { _ = p.Close() })

			client := p.Client()
			t.Cleanup(client.CloseIdleConnections)

			resp, _ := doProxyRequest(t, client, p.URL+"/fwd", "", nil)
			assert.Equal(t, tc.expectedStatus, resp.StatusCode)
			assert.Equal(t, int32(0), fwdBackend.hits.Load())
		})
	}
}
