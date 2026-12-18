package proxy

import (
	stdcontext "context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zalando/skipper/circuit"
	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/filters/builtin"
	"github.com/zalando/skipper/otel/oteltest"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func hasErrorEvent(span *tracetest.SpanStub, substr string) bool {
	for _, ev := range span.Events {
		if ev.Name != "error" {
			continue
		}
		for _, attr := range ev.Attributes {
			if string(attr.Key) == "message" && strings.Contains(attr.Value.AsString(), substr) {
				return true
			}
		}
	}
	return false
}

func assertErrorRecorded(t *testing.T, span *tracetest.SpanStub, clientTraceByTag bool, tagKey, substr string) {
	t.Helper()
	if clientTraceByTag {
		got, ok := oteltest.Attribute(span, tagKey)
		require.True(t, ok, "expected attribute %q on span %q", tagKey, span.Name)
		assert.Contains(t, got.AsString(), substr)
	} else {
		assert.True(t, hasErrorEvent(span, substr), "expected error event containing %q on span %q", substr, span.Name)
	}
}

type panicFilterSpec struct {
	name          string
	panicRequest  bool
	panicResponse bool
}

func (s *panicFilterSpec) Name() string { return s.name }
func (s *panicFilterSpec) CreateFilter([]any) (filters.Filter, error) {
	return s, nil
}
func (s *panicFilterSpec) Request(filters.FilterContext) {
	if s.panicRequest {
		panic("request filter boom")
	}
}
func (s *panicFilterSpec) Response(filters.FilterContext) {
	if s.panicResponse {
		panic("response filter boom")
	}
}

func TestTracingClientDisconnectBeforeHeaders(t *testing.T) {
	for _, tc := range []struct {
		name             string
		loopback         bool
		clientTraceByTag bool
	}{
		{name: "direct route with events", loopback: false, clientTraceByTag: false},
		{name: "direct route with tags", loopback: false, clientTraceByTag: true},
		{name: "loopback route with events", loopback: true, clientTraceByTag: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			arrived := make(chan struct{})
			backendDone := make(chan struct{})
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(arrived)
				<-r.Context().Done()
				close(backendDone)
			}))
			defer backend.Close()

			var doc string
			var ingressRoute, proxyRoute string
			if tc.loopback {
				ingressRoute = "entry"
				proxyRoute = "target"
				doc = fmt.Sprintf(`
entry: Path("/start") -> setPath("/target") -> <loopback>;
target: Path("/target") -> "%s";
`, backend.URL)
			} else {
				ingressRoute = "main"
				proxyRoute = "main"
				doc = fmt.Sprintf(`main: Path("/start") -> "%s";`, backend.URL)
			}

			tracer := oteltest.NewTracer()
			defer tracer.Shutdown(stdcontext.Background())

			tp, err := newTestProxyWithParams(doc, Params{
				Tracing: &TracingParams{
					Tracer:           tracer,
					Propagator:       propagation.TraceContext{},
					ClientTraceByTag: tc.clientTraceByTag,
				},
			})
			require.NoError(t, err)
			defer tp.close()

			ps := httptest.NewServer(tp.proxy)
			defer ps.Close()

			reqCtx, cancel := stdcontext.WithCancel(stdcontext.Background())
			defer cancel()

			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, ps.URL+"/start", nil)
			require.NoError(t, err)

			clientErrCh := make(chan error, 1)
			go func() {
				rsp, err := ps.Client().Do(req)
				if rsp != nil {
					rsp.Body.Close()
				}
				clientErrCh <- err
			}()

			<-arrived
			cancel()
			<-clientErrCh
			<-backendDone

			var spans tracetest.SpanStubs
			require.Eventually(t, func() bool {
				spans = tracer.FinishedSpans()
				_, hasIngress := findSpanByNameAndRouteID(spans, "ingress", ingressRoute)
				_, hasProxy := findSpanByNameAndRouteID(spans, "proxy", proxyRoute)
				return hasIngress && hasProxy
			}, 2*time.Second, 10*time.Millisecond)

			ingressSpan, ok := findSpanByNameAndRouteID(spans, "ingress", ingressRoute)
			require.True(t, ok)
			proxySpan, ok := findSpanByNameAndRouteID(spans, "proxy", proxyRoute)
			require.True(t, ok)

			traceID := ingressSpan.SpanContext.TraceID()
			for i := range spans {
				assert.Equal(t, traceID, spans[i].SpanContext.TraceID())
			}

			verifyTag(t, ingressSpan, ErrorTag, true)
			verifyTag(t, ingressSpan, HTTPStatusCodeTag, int64(499))
			assert.Equal(t, codes.Error, ingressSpan.Status.Code)

			verifyTag(t, proxySpan, ErrorTag, true)
			assert.Equal(t, codes.Error, proxySpan.Status.Code)
			assertErrorRecorded(t, proxySpan, tc.clientTraceByTag, BackendContextErrorTag, "context canceled")

			if tc.loopback {
				loopSpan, ok := findSpanByNameAndRouteID(spans, "loopback", proxyRoute)
				require.True(t, ok)
				assert.Equal(t, ingressSpan.SpanContext.SpanID(), loopSpan.Parent.SpanID())
				assert.Equal(t, loopSpan.SpanContext.SpanID(), proxySpan.Parent.SpanID())
			} else {
				assert.Equal(t, ingressSpan.SpanContext.SpanID(), proxySpan.Parent.SpanID())
			}
		})
	}
}

func TestTracingClientDisconnectDuringStream(t *testing.T) {
	for _, tc := range []struct {
		name             string
		loopbackIfStatus bool
	}{
		{name: "direct route", loopbackIfStatus: false},
		{name: "loopbackIfStatus fallback route", loopbackIfStatus: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			streamDone := make(chan struct{})
			streamingBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(streamDone)
				flusher, ok := w.(http.Flusher)
				if !ok {
					return
				}
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("chunk1\n"))
				flusher.Flush()
				<-r.Context().Done()
			}))
			defer streamingBackend.Close()

			var doc string
			var expectedProxyRoute string
			if tc.loopbackIfStatus {
				expectedProxyRoute = "fallback"
				notFoundBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusNotFound)
				}))
				defer notFoundBackend.Close()
				doc = fmt.Sprintf(`
main: Path("/stream") -> loopbackIfStatus(404, "/fallback") -> "%s";
fallback: Path("/fallback") -> "%s";
`, notFoundBackend.URL, streamingBackend.URL)
			} else {
				expectedProxyRoute = "main"
				doc = fmt.Sprintf(`main: Path("/stream") -> "%s";`, streamingBackend.URL)
			}

			tracer := oteltest.NewTracer()
			defer tracer.Shutdown(stdcontext.Background())

			tp, err := newTestProxyWithParams(doc, Params{
				Tracing: &TracingParams{
					Tracer:          tracer,
					Propagator:      propagation.TraceContext{},
					LogStreamEvents: true,
				},
			})
			require.NoError(t, err)
			defer tp.close()

			ps := httptest.NewServer(tp.proxy)
			defer ps.Close()

			reqCtx, cancel := stdcontext.WithCancel(stdcontext.Background())
			defer cancel()

			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, ps.URL+"/stream", nil)
			require.NoError(t, err)

			rsp, err := ps.Client().Do(req)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, rsp.StatusCode)

			buf := make([]byte, 7)
			_, err = io.ReadFull(rsp.Body, buf)
			require.NoError(t, err)
			assert.Equal(t, "chunk1\n", string(buf))

			cancel()
			rsp.Body.Close()
			<-streamDone

			var spans tracetest.SpanStubs
			require.Eventually(t, func() bool {
				spans = tracer.FinishedSpans()
				_, hasProxy := findSpanByNameAndRouteID(spans, "proxy", expectedProxyRoute)
				_, hasIngress := findSpanByNameAndRouteID(spans, "ingress", "main")
				return hasProxy && hasIngress
			}, 2*time.Second, 10*time.Millisecond)

			proxySpan, ok := findSpanByNameAndRouteID(spans, "proxy", expectedProxyRoute)
			require.True(t, ok)
			verifyTag(t, proxySpan, HTTPStatusCodeTag, int64(200))
			verifyTag(t, proxySpan, ErrorTag, true)
			verifyTag(t, proxySpan, StreamBodyEvent, StreamBodyError)
			assert.Equal(t, codes.Error, proxySpan.Status.Code)
		})
	}
}

func TestTracingClientDisconnectWithTeeLoopback(t *testing.T) {
	mainArrived := make(chan struct{})
	mainDone := make(chan struct{})
	mainBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(mainArrived)
		<-r.Context().Done()
		close(mainDone)
	}))
	defer mainBackend.Close()

	shadowDone := make(chan struct{})
	shadowBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("shadow ok"))
		close(shadowDone)
	}))
	defer shadowBackend.Close()

	doc := fmt.Sprintf(`
main: Path("/main") -> teeLoopback("shadow-tag") -> "%s";
shadow: Path("/main") && Tee("shadow-tag") -> "%s";
`, mainBackend.URL, shadowBackend.URL)

	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())

	tp, err := newTestProxyWithParams(doc, Params{
		Tracing: &TracingParams{
			Tracer:     tracer,
			Propagator: propagation.TraceContext{},
		},
	})
	require.NoError(t, err)
	defer tp.close()

	ps := httptest.NewServer(tp.proxy)
	defer ps.Close()

	reqCtx, cancel := stdcontext.WithCancel(stdcontext.Background())
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, ps.URL+"/main", nil)
	require.NoError(t, err)

	clientErrCh := make(chan error, 1)
	go func() {
		rsp, err := ps.Client().Do(req)
		if rsp != nil {
			rsp.Body.Close()
		}
		clientErrCh <- err
	}()

	<-mainArrived
	cancel()
	<-clientErrCh
	<-mainDone
	<-shadowDone

	var spans tracetest.SpanStubs
	require.Eventually(t, func() bool {
		spans = tracer.FinishedSpans()
		_, hasMainIngress := findSpanByNameAndRouteID(spans, "ingress", "main")
		_, hasMainProxy := findSpanByNameAndRouteID(spans, "proxy", "main")
		_, hasShadowIngress := findSpanByNameAndRouteID(spans, "ingress", "shadow")
		_, hasShadowProxy := findSpanByNameAndRouteID(spans, "proxy", "shadow")
		return hasMainIngress && hasMainProxy && hasShadowIngress && hasShadowProxy
	}, 2*time.Second, 10*time.Millisecond)

	mainIngress, ok := findSpanByNameAndRouteID(spans, "ingress", "main")
	require.True(t, ok)
	mainProxy, ok := findSpanByNameAndRouteID(spans, "proxy", "main")
	require.True(t, ok)
	shadowIngress, ok := findSpanByNameAndRouteID(spans, "ingress", "shadow")
	require.True(t, ok)
	shadowProxy, ok := findSpanByNameAndRouteID(spans, "proxy", "shadow")
	require.True(t, ok)

	traceID := mainIngress.SpanContext.TraceID()
	for i := range spans {
		assert.Equal(t, traceID, spans[i].SpanContext.TraceID())
	}

	verifyTag(t, mainIngress, ErrorTag, true)
	verifyTag(t, mainIngress, HTTPStatusCodeTag, int64(499))
	verifyTag(t, mainProxy, ErrorTag, true)
	assert.Equal(t, codes.Error, mainProxy.Status.Code)
	assertErrorRecorded(t, mainProxy, false, BackendContextErrorTag, "context canceled")

	assert.Equal(t, shadowIngress.SpanContext.SpanID(), shadowProxy.Parent.SpanID())
	verifyTag(t, shadowProxy, HTTPStatusCodeTag, int64(200))
	verifyTag(t, shadowProxy, "shadow", "true")
	verifyNoTag(t, shadowProxy, ErrorTag)
	assert.NotEqual(t, codes.Error, shadowProxy.Status.Code)
}

func TestTracingBackendTimeoutBeforeHeaders(t *testing.T) {
	for _, tc := range []struct {
		name             string
		loopback         bool
		clientTraceByTag bool
	}{
		{name: "direct route with events", loopback: false, clientTraceByTag: false},
		{name: "direct route with tags", loopback: false, clientTraceByTag: true},
		{name: "loopback route with events", loopback: true, clientTraceByTag: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
			}))
			defer backend.Close()

			var doc string
			var ingressRoute, proxyRoute string
			if tc.loopback {
				ingressRoute = "entry"
				proxyRoute = "target"
				doc = fmt.Sprintf(`
entry: Path("/slow") -> setPath("/target") -> <loopback>;
target: Path("/target") -> backendTimeout("50ms") -> "%s";
`, backend.URL)
			} else {
				ingressRoute = "main"
				proxyRoute = "main"
				doc = fmt.Sprintf(`main: Path("/slow") -> backendTimeout("50ms") -> "%s";`, backend.URL)
			}

			tracer := oteltest.NewTracer()
			defer tracer.Shutdown(stdcontext.Background())

			tp, err := newTestProxyWithParams(doc, Params{
				Tracing: &TracingParams{
					Tracer:           tracer,
					Propagator:       propagation.TraceContext{},
					ClientTraceByTag: tc.clientTraceByTag,
				},
			})
			require.NoError(t, err)
			defer tp.close()

			ps := httptest.NewServer(tp.proxy)
			defer ps.Close()

			rsp, err := ps.Client().Get(ps.URL + "/slow")
			require.NoError(t, err)
			io.Copy(io.Discard, rsp.Body)
			rsp.Body.Close()
			assert.Equal(t, http.StatusGatewayTimeout, rsp.StatusCode)

			spans := tracer.FinishedSpans()
			ingressSpan, ok := findSpanByNameAndRouteID(spans, "ingress", ingressRoute)
			require.True(t, ok)
			proxySpan, ok := findSpanByNameAndRouteID(spans, "proxy", proxyRoute)
			require.True(t, ok)

			traceID := ingressSpan.SpanContext.TraceID()
			for i := range spans {
				assert.Equal(t, traceID, spans[i].SpanContext.TraceID())
			}

			verifyTag(t, ingressSpan, ErrorTag, true)
			verifyTag(t, ingressSpan, HTTPStatusCodeTag, int64(http.StatusGatewayTimeout))
			assert.Equal(t, codes.Error, ingressSpan.Status.Code)

			verifyTag(t, proxySpan, ErrorTag, true)
			assert.Equal(t, codes.Error, proxySpan.Status.Code)
			assertErrorRecorded(t, proxySpan, tc.clientTraceByTag, BackendContextErrorTag, "context deadline exceeded")

			if tc.loopback {
				loopSpan, ok := findSpanByNameAndRouteID(spans, "loopback", proxyRoute)
				require.True(t, ok)
				assert.Equal(t, ingressSpan.SpanContext.SpanID(), loopSpan.Parent.SpanID())
				assert.Equal(t, loopSpan.SpanContext.SpanID(), proxySpan.Parent.SpanID())
			} else {
				assert.Equal(t, ingressSpan.SpanContext.SpanID(), proxySpan.Parent.SpanID())
			}
		})
	}
}

func TestTracingBackendTimeoutDuringStream(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		flusher.Flush()
		<-r.Context().Done()
	}))
	defer backend.Close()

	doc := fmt.Sprintf(`main: Path("/stream") -> backendTimeout("50ms") -> "%s";`, backend.URL)

	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())

	tp, err := newTestProxyWithParams(doc, Params{
		Tracing: &TracingParams{
			Tracer:          tracer,
			Propagator:      propagation.TraceContext{},
			LogStreamEvents: true,
		},
	})
	require.NoError(t, err)
	defer tp.close()

	ps := httptest.NewServer(tp.proxy)
	defer ps.Close()

	rsp, err := ps.Client().Get(ps.URL + "/stream")
	require.NoError(t, err)
	_, _ = io.ReadAll(rsp.Body)
	rsp.Body.Close()
	assert.Equal(t, http.StatusOK, rsp.StatusCode)

	var spans tracetest.SpanStubs
	require.Eventually(t, func() bool {
		spans = tracer.FinishedSpans()
		_, hasProxy := findSpanByNameAndRouteID(spans, "proxy", "main")
		_, hasIngress := findSpanByNameAndRouteID(spans, "ingress", "main")
		return hasProxy && hasIngress
	}, 2*time.Second, 10*time.Millisecond)

	proxySpan, ok := findSpanByNameAndRouteID(spans, "proxy", "main")
	require.True(t, ok)
	verifyTag(t, proxySpan, HTTPStatusCodeTag, int64(200))
	verifyTag(t, proxySpan, ErrorTag, true)
	verifyTag(t, proxySpan, StreamBodyEvent, StreamBodyError)
	assert.Equal(t, codes.Error, proxySpan.Status.Code)
}

func TestTracingTeeLoopbackTimeouts(t *testing.T) {
	t.Run("shadow backend times out while main succeeds", func(t *testing.T) {
		mainBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("main ok"))
		}))
		defer mainBackend.Close()

		shadowBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer shadowBackend.Close()

		doc := fmt.Sprintf(`
main: Path("/main") -> teeLoopback("shadow-tag") -> "%s";
shadow: Path("/main") && Tee("shadow-tag") -> backendTimeout("50ms") -> "%s";
`, mainBackend.URL, shadowBackend.URL)

		tracer := oteltest.NewTracer()
		defer tracer.Shutdown(stdcontext.Background())

		tp, err := newTestProxyWithParams(doc, Params{
			Tracing: &TracingParams{
				Tracer:          tracer,
				Propagator:      propagation.TraceContext{},
				LogStreamEvents: true,
			},
		})
		require.NoError(t, err)
		defer tp.close()

		ps := httptest.NewServer(tp.proxy)
		defer ps.Close()

		rsp, err := ps.Client().Get(ps.URL + "/main")
		require.NoError(t, err)
		body, err := io.ReadAll(rsp.Body)
		require.NoError(t, err)
		rsp.Body.Close()
		assert.Equal(t, http.StatusOK, rsp.StatusCode)
		assert.Equal(t, "main ok", string(body))

		var spans tracetest.SpanStubs
		require.Eventually(t, func() bool {
			spans = tracer.FinishedSpans()
			_, hasShadowIngress := findSpanByNameAndRouteID(spans, "ingress", "shadow")
			_, hasShadowProxy := findSpanByNameAndRouteID(spans, "proxy", "shadow")
			return hasShadowIngress && hasShadowProxy
		}, 2*time.Second, 10*time.Millisecond)

		mainProxy, ok := findSpanByNameAndRouteID(spans, "proxy", "main")
		require.True(t, ok)
		shadowIngress, ok := findSpanByNameAndRouteID(spans, "ingress", "shadow")
		require.True(t, ok)
		shadowProxy, ok := findSpanByNameAndRouteID(spans, "proxy", "shadow")
		require.True(t, ok)

		verifyTag(t, mainProxy, HTTPStatusCodeTag, int64(200))
		verifyNoTag(t, mainProxy, ErrorTag)
		assert.True(t, hasSpanEvent(mainProxy, StreamHeadersEvent))
		assert.True(t, hasSpanEvent(mainProxy, StreamBodyEvent))

		assert.Equal(t, shadowIngress.SpanContext.SpanID(), shadowProxy.Parent.SpanID())
		verifyTag(t, shadowProxy, ErrorTag, true)
		assert.Equal(t, codes.Error, shadowProxy.Status.Code)
		assertErrorRecorded(t, shadowProxy, false, BackendContextErrorTag, "context deadline exceeded")
	})

	t.Run("main backend times out while shadow succeeds", func(t *testing.T) {
		mainBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer mainBackend.Close()

		shadowBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("shadow ok"))
		}))
		defer shadowBackend.Close()

		doc := fmt.Sprintf(`
main: Path("/main") -> teeLoopback("shadow-tag") -> backendTimeout("50ms") -> "%s";
shadow: Path("/main") && Tee("shadow-tag") -> "%s";
`, mainBackend.URL, shadowBackend.URL)

		tracer := oteltest.NewTracer()
		defer tracer.Shutdown(stdcontext.Background())

		tp, err := newTestProxyWithParams(doc, Params{
			Tracing: &TracingParams{
				Tracer:     tracer,
				Propagator: propagation.TraceContext{},
			},
		})
		require.NoError(t, err)
		defer tp.close()

		ps := httptest.NewServer(tp.proxy)
		defer ps.Close()

		rsp, err := ps.Client().Get(ps.URL + "/main")
		require.NoError(t, err)
		io.Copy(io.Discard, rsp.Body)
		rsp.Body.Close()
		assert.Equal(t, http.StatusGatewayTimeout, rsp.StatusCode)

		var spans tracetest.SpanStubs
		require.Eventually(t, func() bool {
			spans = tracer.FinishedSpans()
			_, hasShadowIngress := findSpanByNameAndRouteID(spans, "ingress", "shadow")
			_, hasShadowProxy := findSpanByNameAndRouteID(spans, "proxy", "shadow")
			return hasShadowIngress && hasShadowProxy
		}, 2*time.Second, 10*time.Millisecond)

		mainProxy, ok := findSpanByNameAndRouteID(spans, "proxy", "main")
		require.True(t, ok)
		shadowProxy, ok := findSpanByNameAndRouteID(spans, "proxy", "shadow")
		require.True(t, ok)

		verifyTag(t, mainProxy, ErrorTag, true)
		assert.Equal(t, codes.Error, mainProxy.Status.Code)
		assertErrorRecorded(t, mainProxy, false, BackendContextErrorTag, "context deadline exceeded")

		verifyTag(t, shadowProxy, HTTPStatusCodeTag, int64(200))
		verifyTag(t, shadowProxy, "shadow", "true")
		verifyNoTag(t, shadowProxy, ErrorTag)
	})
}

func TestTracingBackendConnectionRefused(t *testing.T) {
	closedBackend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closedBackend.URL
	closedBackend.Close()

	for _, tc := range []struct {
		name             string
		mode             string
		clientTraceByTag bool
	}{
		{name: "direct route with events", mode: "direct", clientTraceByTag: false},
		{name: "direct route with tags", mode: "direct", clientTraceByTag: true},
		{name: "loopback route", mode: "loopback", clientTraceByTag: false},
		{name: "loopbackIfStatus fallback", mode: "loopbackIfStatus", clientTraceByTag: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var doc, ingressRoute, failedProxyRoute string
			switch tc.mode {
			case "direct":
				ingressRoute = "main"
				failedProxyRoute = "main"
				doc = fmt.Sprintf(`main: Path("/fail") -> "%s";`, closedURL)
			case "loopback":
				ingressRoute = "entry"
				failedProxyRoute = "target"
				doc = fmt.Sprintf(`
entry: Path("/fail") -> setPath("/target") -> <loopback>;
target: Path("/target") -> "%s";
`, closedURL)
			case "loopbackIfStatus":
				ingressRoute = "main"
				failedProxyRoute = "fallback"
				notFoundBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusNotFound)
				}))
				defer notFoundBackend.Close()
				doc = fmt.Sprintf(`
main: Path("/fail") -> loopbackIfStatus(404, "/fallback") -> "%s";
fallback: Path("/fallback") -> "%s";
`, notFoundBackend.URL, closedURL)
			}

			tracer := oteltest.NewTracer()
			defer tracer.Shutdown(stdcontext.Background())

			tp, err := newTestProxyWithParams(doc, Params{
				Tracing: &TracingParams{
					Tracer:           tracer,
					Propagator:       propagation.TraceContext{},
					ClientTraceByTag: tc.clientTraceByTag,
				},
			})
			require.NoError(t, err)
			defer tp.close()

			ps := httptest.NewServer(tp.proxy)
			defer ps.Close()

			rsp, err := ps.Client().Get(ps.URL + "/fail")
			require.NoError(t, err)
			io.Copy(io.Discard, rsp.Body)
			rsp.Body.Close()
			assert.Equal(t, http.StatusBadGateway, rsp.StatusCode)

			spans := tracer.FinishedSpans()
			ingressSpan, ok := findSpanByNameAndRouteID(spans, "ingress", ingressRoute)
			require.True(t, ok)
			failedProxy, ok := findSpanByNameAndRouteID(spans, "proxy", failedProxyRoute)
			require.True(t, ok)

			traceID := ingressSpan.SpanContext.TraceID()
			for i := range spans {
				assert.Equal(t, traceID, spans[i].SpanContext.TraceID())
			}

			verifyTag(t, failedProxy, ErrorTag, true)
			assert.Equal(t, codes.Error, failedProxy.Status.Code)
			assertErrorRecorded(t, failedProxy, tc.clientTraceByTag, BackendErrorTag, "connection refused")

			if tc.mode == "loopbackIfStatus" {
				mainProxy, ok := findSpanByNameAndRouteID(spans, "proxy", "main")
				require.True(t, ok)
				verifyTag(t, mainProxy, HTTPStatusCodeTag, int64(404))
				verifyNoTag(t, mainProxy, ErrorTag)
			} else {
				verifyTag(t, ingressSpan, ErrorTag, true)
				verifyTag(t, ingressSpan, HTTPStatusCodeTag, int64(http.StatusBadGateway))
				assert.Equal(t, codes.Error, ingressSpan.Status.Code)
			}
		})
	}
}

func TestTracingRouteLookupFailure(t *testing.T) {
	for _, tc := range []struct {
		name             string
		doc              string
		path             string
		expectLoopSpan   bool
		clientTraceByTag bool
	}{
		{
			name:           "top-level no route with events",
			doc:            `only: Path("/only") -> <shunt>;`,
			path:           "/missing",
			expectLoopSpan: false,
		},
		{
			name:             "top-level no route with tags",
			doc:              `only: Path("/only") -> <shunt>;`,
			path:             "/missing",
			expectLoopSpan:   false,
			clientTraceByTag: true,
		},
		{
			name:           "loopback to missing route",
			doc:            `entry: Path("/start") -> setPath("/missing") -> <loopback>;`,
			path:           "/start",
			expectLoopSpan: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracer := oteltest.NewTracer()
			defer tracer.Shutdown(stdcontext.Background())

			tp, err := newTestProxyWithParams(tc.doc, Params{
				Tracing: &TracingParams{
					Tracer:           tracer,
					Propagator:       propagation.TraceContext{},
					ClientTraceByTag: tc.clientTraceByTag,
				},
			})
			require.NoError(t, err)
			defer tp.close()

			ps := httptest.NewServer(tp.proxy)
			defer ps.Close()

			rsp, err := ps.Client().Get(ps.URL + tc.path)
			require.NoError(t, err)
			io.Copy(io.Discard, rsp.Body)
			rsp.Body.Close()
			assert.Equal(t, http.StatusNotFound, rsp.StatusCode)

			spans := tracer.FinishedSpans()
			ingressSpan := tracer.FindSpan("ingress")
			require.NotNil(t, ingressSpan)
			traceID := ingressSpan.SpanContext.TraceID()
			for i := range spans {
				assert.Equal(t, traceID, spans[i].SpanContext.TraceID())
			}
			verifyTag(t, ingressSpan, ErrorTag, true)
			verifyTag(t, ingressSpan, HTTPStatusCodeTag, int64(http.StatusNotFound))
			assert.Equal(t, codes.Error, ingressSpan.Status.Code)
			assertErrorRecorded(t, ingressSpan, tc.clientTraceByTag, RouteLookupErrorTag, errRouteLookup.Error())

			assert.Nil(t, tracer.FindSpan("proxy"))
			if tc.expectLoopSpan {
				loopSpan := tracer.FindSpan("loopback")
				require.NotNil(t, loopSpan)
				assert.Equal(t, ingressSpan.SpanContext.SpanID(), loopSpan.Parent.SpanID())
			}
		})
	}
}

func TestTracingMaxLoopbacksExceeded(t *testing.T) {
	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())

	tp, err := newTestProxyWithParams(`loop: Path("/loop") -> <loopback>;`, Params{
		MaxLoopbacks: 2,
		Tracing: &TracingParams{
			Tracer:     tracer,
			Propagator: propagation.TraceContext{},
		},
	})
	require.NoError(t, err)
	defer tp.close()

	ps := httptest.NewServer(tp.proxy)
	defer ps.Close()

	rsp, err := ps.Client().Get(ps.URL + "/loop")
	require.NoError(t, err)
	io.Copy(io.Discard, rsp.Body)
	rsp.Body.Close()
	assert.Equal(t, http.StatusInternalServerError, rsp.StatusCode)

	spans := tracer.FinishedSpans()
	ingressSpan := tracer.FindSpan("ingress")
	require.NotNil(t, ingressSpan)
	verifyTag(t, ingressSpan, ErrorTag, true)
	verifyTag(t, ingressSpan, HTTPStatusCodeTag, int64(http.StatusInternalServerError))
	assert.Equal(t, codes.Error, ingressSpan.Status.Code)

	loopCount := 0
	traceID := ingressSpan.SpanContext.TraceID()
	for i := range spans {
		assert.Equal(t, traceID, spans[i].SpanContext.TraceID())
		if spans[i].Name == "loopback" {
			loopCount++
		}
	}
	assert.Equal(t, 3, loopCount)
	assert.Nil(t, tracer.FindSpan("proxy"))
}

func TestTracingCircuitBreakerOpen(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer backend.Close()

	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())

	fr := builtin.MakeRegistry()
	settings := []circuit.BreakerSettings{{
		Type:     circuit.ConsecutiveFailures,
		Failures: 1,
	}}

	doc := fmt.Sprintf(`cb: Path("/cb") -> consecutiveBreaker(1) -> "%s";`, backend.URL)
	tp, err := newTestProxyWithFiltersAndParams(fr, doc, Params{
		CircuitBreakers: circuit.NewRegistry(settings...),
		Tracing: &TracingParams{
			Tracer:     tracer,
			Propagator: propagation.TraceContext{},
		},
	}, nil)
	require.NoError(t, err)
	defer tp.close()

	ps := httptest.NewServer(tp.proxy)
	defer ps.Close()

	rsp1, err := ps.Client().Get(ps.URL + "/cb")
	require.NoError(t, err)
	io.Copy(io.Discard, rsp1.Body)
	rsp1.Body.Close()
	assert.Equal(t, http.StatusInternalServerError, rsp1.StatusCode)

	tracer.Reset()

	rsp2, err := ps.Client().Get(ps.URL + "/cb")
	require.NoError(t, err)
	io.Copy(io.Discard, rsp2.Body)
	rsp2.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, rsp2.StatusCode)

	ingressSpan := tracer.FindSpan("ingress")
	require.NotNil(t, ingressSpan)
	verifyTag(t, ingressSpan, ErrorTag, true)
	verifyTag(t, ingressSpan, HTTPStatusCodeTag, int64(http.StatusServiceUnavailable))
	assert.Equal(t, codes.Error, ingressSpan.Status.Code)
	assert.True(t, hasSpanEvent(ingressSpan, CircuitBreakerTag))
	assert.Nil(t, tracer.FindSpan("proxy"))
}

func TestTracingFilterPanicRecovery(t *testing.T) {
	for _, tc := range []struct {
		name          string
		panicRequest  bool
		panicResponse bool
	}{
		{name: "panic in request filter", panicRequest: true},
		{name: "panic in response filter", panicResponse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			defer backend.Close()

			fr := builtin.MakeRegistry()
			fr.Register(&panicFilterSpec{
				name:          "panicFilter",
				panicRequest:  tc.panicRequest,
				panicResponse: tc.panicResponse,
			})

			tracer := oteltest.NewTracer()
			defer tracer.Shutdown(stdcontext.Background())

			doc := fmt.Sprintf(`main: Path("/panic") -> panicFilter() -> "%s";`, backend.URL)
			tp, err := newTestProxyWithFiltersAndParams(fr, doc, Params{
				Tracing: &TracingParams{
					Tracer:     tracer,
					Propagator: propagation.TraceContext{},
				},
			}, nil)
			require.NoError(t, err)
			defer tp.close()

			ps := httptest.NewServer(tp.proxy)
			defer ps.Close()

			rsp, err := ps.Client().Get(ps.URL + "/panic")
			require.NoError(t, err)
			io.Copy(io.Discard, rsp.Body)
			rsp.Body.Close()
			assert.Equal(t, http.StatusInternalServerError, rsp.StatusCode)

			ingressSpan := tracer.FindSpan("ingress")
			require.NotNil(t, ingressSpan)
			verifyTag(t, ingressSpan, ErrorTag, true)
			verifyTag(t, ingressSpan, HTTPStatusCodeTag, int64(http.StatusInternalServerError))
			assert.Equal(t, codes.Error, ingressSpan.Status.Code)

			reqFilterSpan := tracer.FindSpan("request_filters")
			require.NotNil(t, reqFilterSpan)
			assert.Equal(t, ingressSpan.SpanContext.SpanID(), reqFilterSpan.Parent.SpanID())

			if tc.panicResponse {
				proxySpan := tracer.FindSpan("proxy")
				require.NotNil(t, proxySpan)
				assert.Equal(t, ingressSpan.SpanContext.SpanID(), proxySpan.Parent.SpanID())

				rspFilterSpan := tracer.FindSpan("response_filters")
				require.NotNil(t, rspFilterSpan)
				assert.Equal(t, ingressSpan.SpanContext.SpanID(), rspFilterSpan.Parent.SpanID())
			} else {
				assert.Nil(t, tracer.FindSpan("proxy"))
			}
		})
	}
}
