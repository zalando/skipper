package proxy

import (
	stdcontext "context"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/filters/builtin"
	"github.com/zalando/skipper/otel/oteltest"
	skpotel "github.com/zalando/skipper/predicates/otel"
	"github.com/zalando/skipper/routing"
	"go.opentelemetry.io/contrib/propagators/autoprop"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	oteltracesdk "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTracingIngressSpan(t *testing.T) {
	s := startTestServer(nil, 0, func(r *http.Request) {
		p := propagation.TraceContext{}
		ctx := p.Extract(stdcontext.Background(), propagation.HeaderCarrier(r.Header))
		if !oteltrace.SpanContextFromContext(ctx).IsValid() {
			t.Errorf("missing valid traceparent header: %v", r.Header)
		}
	})
	defer s.Close()

	routeID := "ingressRoute"
	doc := fmt.Sprintf(`%s: Path("/hello") -> setPath("/bye") -> setQuery("void") -> "%s"`, routeID, s.URL)

	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())
	params := Params{
		Tracing: &TracingParams{
			Tracer:     tracer,
			Propagator: propagation.TraceContext{},
		},
		Flags: FlagsNone,
	}

	t.Setenv("HOSTNAME", "ingress.tracing.test")

	tp, err := newTestProxyWithParams(doc, params)
	if err != nil {
		t.Fatal(err)
	}
	defer tp.close()

	ps := httptest.NewServer(tp.proxy)
	defer ps.Close()

	req, err := http.NewRequest("GET", ps.URL+"/hello?world", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Flow-Id", "test-flow-id")

	_, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	span := tracer.FindSpan("ingress")
	if span == nil {
		t.Fatal("ingress span not found")
	}

	assert.Equal(t, oteltrace.SpanKindServer, span.SpanKind)
	verifyTag(t, span, ComponentTag, "skipper")
	verifyTag(t, span, SkipperRouteIDTag, routeID)
	verifyTag(t, span, HTTPMethodTag, "GET")
	verifyTag(t, span, HostnameTag, "ingress.tracing.test")
	verifyTag(t, span, HTTPPathTag, "/hello")
	verifyTag(t, span, HTTPHostTag, ps.Listener.Addr().String())
	verifyTag(t, span, FlowIDTag, "test-flow-id")
	verifyTag(t, span, HTTPStatusCodeTag, int64(200))
	verifyHasTag(t, span, HTTPRemoteIPTag)
}

func TestTracingIngressSpanShunt(t *testing.T) {
	routeID := "ingressShuntRoute"
	doc := fmt.Sprintf(`%s: Path("/hello") -> setPath("/bye") -> setQuery("void") -> status(205) -> <shunt>`, routeID)

	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())
	params := Params{
		Tracing: &TracingParams{
			Tracer: tracer,
		},
		Flags: FlagsNone,
	}

	t.Setenv("HOSTNAME", "ingress-shunt.tracing.test")

	tp, err := newTestProxyWithParams(doc, params)
	if err != nil {
		t.Fatal(err)
	}
	defer tp.close()

	ps := httptest.NewServer(tp.proxy)
	defer ps.Close()

	req, err := http.NewRequest("GET", ps.URL+"/hello?world", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Flow-Id", "test-flow-id")

	rsp, err := ps.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer rsp.Body.Close()
	io.Copy(io.Discard, rsp.Body)

	span := tracer.FindSpan("ingress")
	if span == nil {
		t.Fatal("ingress span not found")
	}

	assert.Equal(t, oteltrace.SpanKindServer, span.SpanKind)
	verifyTag(t, span, ComponentTag, "skipper")
	verifyTag(t, span, SkipperRouteIDTag, routeID)
	verifyTag(t, span, HTTPMethodTag, "GET")
	verifyTag(t, span, HostnameTag, "ingress-shunt.tracing.test")
	verifyTag(t, span, HTTPPathTag, "/hello")
	verifyTag(t, span, HTTPHostTag, ps.Listener.Addr().String())
	verifyTag(t, span, FlowIDTag, "test-flow-id")
	verifyTag(t, span, HTTPStatusCodeTag, int64(205))
	verifyHasTag(t, span, HTTPRemoteIPTag)
}

func TestTracingIngressSpanLoopback(t *testing.T) {
	shuntRouteID := "ingressShuntRoute"
	loop1RouteID := "loop1Route"
	loop2RouteID := "loop2Route"
	routeIDs := []string{loop2RouteID, loop1RouteID, shuntRouteID}
	paths := map[string]string{
		loop2RouteID: "/loop2",
		loop1RouteID: "/loop1",
		shuntRouteID: "/shunt",
	}

	doc := fmt.Sprintf(`
%s: Path("/shunt") -> setPath("/bye") -> setQuery("void") -> tracingTag("tracing-tag", "%s") -> status(204) -> <shunt>;
%s: Path("/loop1") -> setPath("/shunt") -> tracingTag("tracing-tag", "%s") -> <loopback>;
%s: Path("/loop2") -> setPath("/loop1") -> tracingTag("tracing-tag", "%s") -> <loopback>;
`, shuntRouteID, shuntRouteID, loop1RouteID, loop1RouteID, loop2RouteID, loop2RouteID)

	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())
	params := Params{
		Tracing: &TracingParams{
			Tracer: tracer,
		},
		Flags: FlagsNone,
	}

	t.Setenv("HOSTNAME", "ingress-loop.tracing.test")

	tp, err := newTestProxyWithParams(doc, params)
	if err != nil {
		t.Fatal(err)
	}
	defer tp.close()

	ps := httptest.NewServer(tp.proxy)
	defer ps.Close()

	req, err := http.NewRequest("GET", ps.URL+"/loop2", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Flow-Id", "test-flow-id")

	rsp, err := ps.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer rsp.Body.Close()
	io.Copy(io.Discard, rsp.Body)
	t.Logf("got response %d", rsp.StatusCode)

	sp, ok := findSpanByRouteID(tracer, loop2RouteID)
	if !ok {
		t.Fatalf("span for route %q not found", loop2RouteID)
	}
	verifyTag(t, sp, HTTPStatusCodeTag, int64(204))

	for _, rid := range routeIDs {
		span, ok := findSpanByRouteID(tracer, rid)
		if !ok {
			t.Fatalf("span for route %q not found", rid)
		}
		assert.Equal(t, oteltrace.SpanKindServer, span.SpanKind)
		verifyTag(t, span, ComponentTag, "skipper")
		verifyTag(t, span, SkipperRouteIDTag, rid)
		verifyTag(t, span, HTTPMethodTag, "GET")
		verifyTag(t, span, HostnameTag, "ingress-loop.tracing.test")
		verifyTag(t, span, HTTPPathTag, paths[rid])
		verifyTag(t, span, HTTPHostTag, ps.Listener.Addr().String())
		verifyTag(t, span, FlowIDTag, "test-flow-id")
		verifyTag(t, span, "tracing-tag", rid)
	}
}

func TestTracingSpanName(t *testing.T) {
	s := startTestServer(nil, 0, func(r *http.Request) {})
	defer s.Close()

	u, _ := url.ParseRequestURI("https://www.example.org/hello")
	r := &http.Request{
		URL:    u,
		Method: "GET",
		Header: make(http.Header),
	}
	w := httptest.NewRecorder()

	doc := fmt.Sprintf(`hello: Path("/hello") -> tracingSpanName("test-span") -> "%s"`, s.URL)
	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())
	params := Params{
		Tracing: &TracingParams{
			Tracer: tracer,
		},
		Flags: FlagsNone,
	}

	tp, err := newTestProxyWithParams(doc, params)
	if err != nil {
		t.Fatal(err)
	}

	defer tp.close()

	tp.proxy.ServeHTTP(w, r)

	if span := tracer.FindSpan("test-span"); span == nil {
		t.Error("setting the span name failed")
	}
}

func TestTracingInitialSpanName(t *testing.T) {
	s := startTestServer(nil, 0, func(r *http.Request) {})
	defer s.Close()

	u, _ := url.ParseRequestURI("https://www.example.org/hello")
	r := &http.Request{
		URL:    u,
		Method: "GET",
		Header: make(http.Header),
	}
	w := httptest.NewRecorder()

	doc := fmt.Sprintf(`hello: Path("/hello") -> "%s"`, s.URL)
	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())
	params := Params{
		Tracing: &TracingParams{
			Tracer:      tracer,
			InitialSpan: "test-initial-span",
		},
		Flags: FlagsNone,
	}

	tp, err := newTestProxyWithParams(doc, params)
	if err != nil {
		t.Fatal(err)
	}

	defer tp.close()

	tp.proxy.ServeHTTP(w, r)

	if span := tracer.FindSpan("test-initial-span"); span == nil {
		t.Error("setting the span name failed")
	}
}

func TestTracingProxySpan(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := propagation.TraceContext{}
		ctx := p.Extract(stdcontext.Background(), propagation.HeaderCarrier(r.Header))
		if !oteltrace.SpanContextFromContext(ctx).IsValid() {
			t.Errorf("missing valid traceparent header: %v", r.Header)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer s.Close()

	doc := fmt.Sprintf(`hello: Path("/hello") -> setPath("/bye") -> setQuery("void") -> "%s"`, s.URL)
	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())

	t.Setenv("HOSTNAME", "proxy.tracing.test")

	tp, err := newTestProxyWithParams(doc, Params{
		Tracing: &TracingParams{
			Tracer:     tracer,
			Propagator: propagation.TraceContext{},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer tp.close()

	ps := httptest.NewServer(tp.proxy)
	defer ps.Close()

	req, err := http.NewRequest("GET", ps.URL+"/hello?world", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Flow-Id", "test-flow-id")

	_, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	span := tracer.FindSpan("proxy")
	if span == nil {
		t.Fatal("proxy span not found")
	}

	backendAddr := s.Listener.Addr().String()

	assert.Equal(t, oteltrace.SpanKindClient, span.SpanKind)
	verifyTag(t, span, SkipperRouteIDTag, "hello")
	verifyTag(t, span, ComponentTag, "skipper")
	verifyTag(t, span, HTTPUrlTag, "http://"+backendAddr+"/bye")
	verifyTag(t, span, NetworkPeerAddressTag, backendAddr)
	verifyTag(t, span, HTTPMethodTag, "GET")
	verifyTag(t, span, HostnameTag, "proxy.tracing.test")
	verifyTag(t, span, HTTPPathTag, "/bye")
	verifyTag(t, span, HTTPHostTag, backendAddr)
	verifyTag(t, span, FlowIDTag, "test-flow-id")
	verifyTag(t, span, HTTPStatusCodeTag, int64(204))
	verifyNoTag(t, span, HTTPRemoteIPTag)
}

func TestTracingProxySpanClientTracingTags(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := propagation.TraceContext{}
		ctx := p.Extract(stdcontext.Background(), propagation.HeaderCarrier(r.Header))
		if !oteltrace.SpanContextFromContext(ctx).IsValid() {
			t.Errorf("missing valid traceparent header: %v", r.Header)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer s.Close()

	doc := fmt.Sprintf(`hello: Path("/hello") -> setPath("/bye") -> setQuery("void") -> "%s"`, s.URL)
	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())

	t.Setenv("HOSTNAME", "proxy.tracing.test")

	tp, err := newTestProxyWithParams(doc, Params{
		Tracing: &TracingParams{
			Tracer:           tracer,
			Propagator:       propagation.TraceContext{},
			ClientTraceByTag: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer tp.close()

	ps := httptest.NewServer(tp.proxy)
	defer ps.Close()

	req, err := http.NewRequest("GET", ps.URL+"/hello?world", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Flow-Id", "test-flow-id")

	_, err = ps.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	span := tracer.FindSpan("proxy")
	if span == nil {
		t.Fatal("proxy span not found")
	}

	backendAddr := s.Listener.Addr().String()

	assert.Equal(t, oteltrace.SpanKindClient, span.SpanKind)
	verifyTag(t, span, SkipperRouteIDTag, "hello")
	verifyTag(t, span, ComponentTag, "skipper")
	verifyTag(t, span, HTTPUrlTag, "http://"+backendAddr+"/bye")
	verifyTag(t, span, NetworkPeerAddressTag, backendAddr)
	verifyTag(t, span, HTTPMethodTag, "GET")
	verifyTag(t, span, HostnameTag, "proxy.tracing.test")
	verifyTag(t, span, HTTPPathTag, "/bye")
	verifyTag(t, span, HTTPHostTag, backendAddr)
	verifyTag(t, span, FlowIDTag, "test-flow-id")
	verifyTag(t, span, HTTPStatusCodeTag, int64(204))
	verifyNoTag(t, span, HTTPRemoteIPTag)

	verifyNoTag(t, span, ClientTraceGot100Continue)
	verifyNoTag(t, span, ClientTraceDNS)
	verifyNoTag(t, span, ClientTraceTLS)

	verifyHasTag(t, span, ClientTraceConnect)
	verifyHasTag(t, span, ClientTraceGetConn)
	verifyHasTag(t, span, ClientTraceWroteHeaders)
	verifyHasTag(t, span, ClientTraceWroteRequest)
	verifyHasTag(t, span, ClientTraceGotFirstByte)
	verifyHasTag(t, span, ClientTraceHTTPRoundTrip)
}

func TestTracingProxySpanWithRetry(t *testing.T) {
	const (
		contentSize         = 1 << 16
		prereadSize         = 1 << 12
		responseStreamDelay = 30 * time.Millisecond
	)

	s0 := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	s0.Close()

	content := rand.New(rand.NewSource(0))
	s1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)

		if _, err := io.CopyN(w, content, prereadSize); err != nil {
			t.Fatal(err)
		}

		time.Sleep(responseStreamDelay)
		if _, err := io.CopyN(w, content, contentSize-prereadSize); err != nil {
			t.Fatal(err)
		}
	}))
	defer s1.Close()

	const docFmt = `r: * -> <roundRobin, "%s", "%s">;`
	doc := fmt.Sprintf(docFmt, s0.URL, s1.URL)
	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())
	tp, err := newTestProxyWithParams(doc, Params{Tracing: &TracingParams{Tracer: tracer}})
	if err != nil {
		t.Fatal(err)
	}
	defer tp.close()

	testFallback := func() bool {
		tracer.Reset()
		req, err := http.NewRequest("GET", "https://www.example.org", nil)
		if err != nil {
			t.Fatal(err)
		}

		tp.proxy.ServeHTTP(httptest.NewRecorder(), req)

		var proxySpans []tracetest.SpanStub
		for _, span := range tracer.FinishedSpans() {
			if span.Name == "proxy" {
				proxySpans = append(proxySpans, span)
			}
		}

		if len(proxySpans) != 2 {
			t.Log("invalid count of proxy spans", len(proxySpans))
			return false
		}

		for _, s := range proxySpans {
			if s.EndTime.Sub(s.StartTime) >= responseStreamDelay {
				return true
			}
		}

		t.Log("proxy span with the right duration not found")
		return false
	}

	// Two lb group members are used in round-robin, starting at a non-deterministic index.
	// One of them cannot be connected to, and the proxy should fall back to the other. We
	// want to verify here that the proxy span is traced properly in the fallback case.
	//lint:ignore SA4000 valid testcase in this case
	if !testFallback() && !testFallback() {
		t.Error("failed to trace the right span duration for fallback")
	}
}

func TestTracingProxySpanWithTeeLoopbackFilter(t *testing.T) {
	sb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Hello! I'm shadow backend!"))
	}))
	defer sb.Close()

	doc := fmt.Sprintf(`
main: Path("/main") -> teeLoopback("shadow-main") -> inlineContent("<h1>Hello! I'm main :)</h1>") -> <shunt>;
shadow: Path("/main") && Tee("shadow-main") && Weight(2) -> "%s";
`, sb.URL)

	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())
	params := Params{
		Tracing: &TracingParams{
			Tracer: tracer,
		},
		Flags: FlagsNone,
	}

	t.Setenv("HOSTNAME", "shadow-tag.tracing.test")

	tp, err := newTestProxyWithParams(doc, params)
	if err != nil {
		t.Fatal(err)
	}
	defer tp.close()

	ps := httptest.NewServer(tp.proxy)
	defer ps.Close()

	req, err := http.NewRequest("GET", ps.URL+"/main", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Flow-Id", "test-flow-id")

	rsp, err := ps.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer rsp.Body.Close()
	io.Copy(io.Discard, rsp.Body)
	t.Logf("got response %d", rsp.StatusCode)

	var shadowProxySpan *tracetest.SpanStub
	for _, s := range tracer.FinishedSpans() {
		rid, _ := oteltest.Attribute(&s, SkipperRouteIDTag)
		if s.Name == "proxy" && rid.AsString() == "shadow" {
			sCopy := s
			shadowProxySpan = &sCopy
			break
		}
	}
	if shadowProxySpan == nil {
		t.Fatal("proxy span for shadow route not found")
	}
	verifyTag(t, shadowProxySpan, HTTPStatusCodeTag, int64(200))
	verifyTag(t, shadowProxySpan, "shadow", "true")
}

func TestTracingProxySpanWithLoopbackIfStatusFilter(t *testing.T) {
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("Hello! I'm main backend!"))
	}))
	defer b.Close()
	fb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Hello! I'm fallback backend!"))
	}))
	defer fb.Close()

	doc := fmt.Sprintf(`
main: Path("/main") -> loopbackIfStatus(404, "/fallback") -> "%s";
fallback: Path("/fallback") -> "%s";
`, b.URL, fb.URL)

	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())
	params := Params{
		Tracing: &TracingParams{
			Tracer: tracer,
		},
		Flags: FlagsNone,
	}

	t.Setenv("HOSTNAME", "shadow-tag.tracing.test")

	tp, err := newTestProxyWithParams(doc, params)
	if err != nil {
		t.Fatal(err)
	}
	defer tp.close()

	ps := httptest.NewServer(tp.proxy)
	defer ps.Close()

	req, err := http.NewRequest("GET", ps.URL+"/main", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Flow-Id", "test-flow-id-fallback")

	rsp, err := ps.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer rsp.Body.Close()
	io.Copy(io.Discard, rsp.Body)
	t.Logf("got response %d", rsp.StatusCode)

	pxSpanCount := 0
	for _, s := range tracer.FinishedSpans() {
		if s.Name == "proxy" {
			pxSpanCount++
			verifyNoTag(t, &s, "shadow")
			rid, _ := oteltest.Attribute(&s, SkipperRouteIDTag)
			if rid.AsString() == "fallback" {
				verifyTag(t, &s, HTTPStatusCodeTag, int64(200))
			}
			if rid.AsString() == "main" {
				verifyTag(t, &s, HTTPStatusCodeTag, int64(404))
			}
		}
	}
	if pxSpanCount == 0 {
		t.Fatal("No proxy spans found! Should found two proxy spans for main and fallback routes")
	}
}

func TestProxyTracingDefaultOptions(t *testing.T) {
	t1 := newProxyTracing(nil)
	if t1.tracer == nil || t1.initialOperationName == "" {
		t.Errorf("did not set default options")
	}

	t2 := newProxyTracing(&TracingParams{})
	if t2.tracer == nil || t2.initialOperationName == "" {
		t.Errorf("did not set default options")
	}
}

func TestFilterTracing(t *testing.T) {
	for _, tc := range []struct {
		name       string
		operation  string
		filters    []string
		params     *TracingParams
		expectLogs string
	}{
		{
			name:       "enable log filter events",
			operation:  "request_filters",
			filters:    []string{"f1", "f2"},
			params:     &TracingParams{LogFilterEvents: true},
			expectLogs: "f1: start, f1: end, f2: start, f2: end",
		},
		{
			name:       "disable log filter events",
			operation:  "request_filters",
			filters:    []string{"f1", "f2"},
			params:     &TracingParams{LogFilterEvents: false},
			expectLogs: "",
		},
		{
			name:      "disable filter span (ignores log events)",
			operation: "request_filters",
			filters:   []string{"f1", "f2"},
			params:    &TracingParams{DisableFilterSpans: true, LogFilterEvents: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracer := oteltest.NewTracer()
			defer tracer.Shutdown(stdcontext.Background())
			tc.params.Tracer = tracer
			tracing := newProxyTracing(tc.params)

			ctx := &context{request: &http.Request{}}

			ft := tracing.startFilterTracing(tc.operation, ctx)
			for _, f := range tc.filters {
				ft.logStart(f)
				ft.logEnd(f)
			}
			ft.finish()

			spans := tracer.FinishedSpans()

			if tc.params.DisableFilterSpans {
				assert.Nil(t, ctx.parentSpan)
				assert.Len(t, spans, 0)
				return
			}

			require.Len(t, spans, 1)

			span := spans[0]
			assert.Equal(t, span.SpanContext.SpanID(), ctx.parentSpan.SpanContext().SpanID())
			assert.Equal(t, tc.operation, span.Name)
			assert.Equal(t, tc.expectLogs, spanEvents(&span))
		})
	}
}

func spanEvents(span *tracetest.SpanStub) string {
	var logs []string
	for _, e := range span.Events {
		for _, a := range e.Attributes {
			logs = append(logs, fmt.Sprintf("%s: %s", string(a.Key), a.Value.AsString()))
		}
	}
	return strings.Join(logs, ", ")
}

func TestLogFilterEventsByTag(t *testing.T) {
	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())
	tracing := newProxyTracing(&TracingParams{
		Tracer:           tracer,
		LogFilterEvents:  true,
		ClientTraceByTag: true,
	})

	ctx := &context{request: &http.Request{}}

	ft := tracing.startFilterTracing("request_filters", ctx)
	for _, f := range []string{"f1", "f2"} {
		ft.logStart(f)
		ft.logEnd(f)
	}
	ft.finish()

	spans := tracer.FinishedSpans()
	require.Len(t, spans, 1)
	span := spans[0]

	if len(span.Events) != 0 {
		t.Errorf("expected no events when clientTraceByTag is enabled, got: %d", len(span.Events))
	}

	for _, key := range []string{"f1" + FilterStartTagSuffix, "f1" + FilterEndTagSuffix, "f2" + FilterStartTagSuffix, "f2" + FilterEndTagSuffix} {
		val, ok := oteltest.Attribute(&span, key)
		if !ok {
			t.Errorf("expected attribute %q to be set", key)
			continue
		}
		if val.AsInt64() <= 0 {
			t.Errorf("expected attribute %q to hold a positive timestamp, got: %v", key, val.AsInt64())
		}
	}
}

func TestEnabledLogStreamEvents(t *testing.T) {
	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())
	tracing := newProxyTracing(&TracingParams{
		Tracer:          tracer,
		LogStreamEvents: true,
	})
	_, span := tracer.Start(stdcontext.Background(), "test")

	tracing.logStreamEvent(span, "test-filter", StartEvent)
	tracing.logStreamEvent(span, "test-filter", EndEvent)
	span.End()

	recorded := tracer.FindSpan("test")
	require.NotNil(t, recorded)

	if len(recorded.Events) != 2 {
		t.Errorf("filter lifecycle events were not logged although it was enabled")
	}
}

func TestDisabledLogStreamEvents(t *testing.T) {
	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())
	tracing := newProxyTracing(&TracingParams{
		Tracer:          tracer,
		LogStreamEvents: false,
	})
	_, span := tracer.Start(stdcontext.Background(), "test")

	tracing.logStreamEvent(span, "test-filter", StartEvent)
	tracing.logStreamEvent(span, "test-filter", EndEvent)
	span.End()

	recorded := tracer.FindSpan("test")
	require.NotNil(t, recorded)

	if len(recorded.Events) != 0 {
		t.Errorf("filter lifecycle events were logged although it was disabled")
	}
}

func TestSetEnabledTags(t *testing.T) {
	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())
	tracing := newProxyTracing(&TracingParams{
		Tracer:      tracer,
		ExcludeTags: []string{},
	})
	_, span := tracer.Start(stdcontext.Background(), "test")

	tracing.setTag(span, HTTPStatusCodeTag, 200)
	tracing.setTag(span, ComponentTag, "skipper")
	span.End()

	recorded := tracer.FindSpan("test")
	require.NotNil(t, recorded)

	_, ok := oteltest.Attribute(recorded, HTTPStatusCodeTag)
	_, ok2 := oteltest.Attribute(recorded, ComponentTag)

	if !ok || !ok2 {
		t.Errorf("could not set tags although they were not configured to be excluded")
	}
}

func TestSetDisabledTags(t *testing.T) {
	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())
	tracing := newProxyTracing(&TracingParams{
		Tracer: tracer,
		ExcludeTags: []string{
			SkipperRouteIDTag,
		},
	})
	_, span := tracer.Start(stdcontext.Background(), "test")

	tracing.setTag(span, HTTPStatusCodeTag, 200)
	tracing.setTag(span, ComponentTag, "skipper")
	tracing.setTag(span, SkipperRouteIDTag, "long_route_id")
	span.End()

	recorded := tracer.FindSpan("test")
	require.NotNil(t, recorded)

	_, ok := oteltest.Attribute(recorded, HTTPStatusCodeTag)
	_, ok2 := oteltest.Attribute(recorded, ComponentTag)
	_, ok3 := oteltest.Attribute(recorded, SkipperRouteIDTag)

	if !ok || !ok2 {
		t.Errorf("could not set tags although they were not configured to be excluded")
	}

	if ok3 {
		t.Errorf("a tag was set although it was configured to be excluded")
	}
}

func TestLogEventWithEmptySpan(t *testing.T) {
	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())
	tracing := newProxyTracing(&TracingParams{
		Tracer: tracer,
	})

	tracing.logEvent(nil, "test", StartEvent)
	tracing.logEvent(nil, "test", EndEvent)
}

func TestLogErrorByTag(t *testing.T) {
	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())
	tracing := newProxyTracing(&TracingParams{
		Tracer:           tracer,
		ClientTraceByTag: true,
	})
	_, span := tracer.Start(stdcontext.Background(), "test")

	tracing.logError(span, BackendErrorTag, "backend down")
	span.End()

	recorded := tracer.FindSpan("test")
	require.NotNil(t, recorded)

	got, ok := oteltest.Attribute(recorded, BackendErrorTag)
	if !ok || got.AsString() != "backend down" {
		t.Errorf("expected error message as tag %q, got: %v", BackendErrorTag, got.AsString())
	}
	if len(recorded.Events) != 0 {
		t.Errorf("expected no events when clientTraceByTag is enabled, got: %d", len(recorded.Events))
	}
}

func TestLogErrorByEvent(t *testing.T) {
	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())
	tracing := newProxyTracing(&TracingParams{
		Tracer: tracer,
	})
	_, span := tracer.Start(stdcontext.Background(), "test")

	tracing.logError(span, BackendErrorTag, "backend down")
	span.End()

	recorded := tracer.FindSpan("test")
	require.NotNil(t, recorded)

	if _, ok := oteltest.Attribute(recorded, BackendErrorTag); ok {
		t.Errorf("expected no error tag when clientTraceByTag is disabled")
	}
	if len(recorded.Events) != 1 {
		t.Fatalf("expected one error event, got: %d", len(recorded.Events))
	}
}

func TestLogErrorWithEmptySpan(t *testing.T) {
	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())
	tracing := newProxyTracing(&TracingParams{
		Tracer:           tracer,
		ClientTraceByTag: true,
	})

	tracing.logError(nil, BackendErrorTag, "backend down")
}

func TestSetTagWithEmptySpan(t *testing.T) {
	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())
	tracing := newProxyTracing(&TracingParams{
		Tracer: tracer,
	})

	tracing.setTag(nil, "test", "val")
}

// TestOTelBaggagePredicateWithIncomingHeader verifies that the OTelBaggage predicate
// can match baggage values that arrive via the W3C baggage HTTP header.
// Baggage values may contain "=" characters (e.g. sub_key=sub_value)
// which baggage.FromContext can also understand even if it's percent-encoded.
func TestOTelBaggagePredicateWithIncomingHeader(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		baggageHeader        string
		expectedResponseCode int
	}{
		{
			name:                 "plain equals sign in value",
			baggageHeader:        "baggage_key=sub_key=sub_value",
			expectedResponseCode: http.StatusOK,
		},
		{
			name:                 "percent-encoded equals sign (%3D) in value",
			baggageHeader:        "baggage_key=sub_key%3Dsub_value",
			expectedResponseCode: http.StatusOK,
		},
		{
			name:                 "empty baggage header",
			baggageHeader:        "",
			expectedResponseCode: http.StatusNotFound,
		},
	} {
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Logf("raw baggage header seen at backend: %q", r.Header.Get("baggage"))
		}))
		defer backend.Close()

		doc := fmt.Sprintf(`
matched:  OTelBaggage("baggage_key", "sub_key=sub_value") -> "%s";
`, backend.URL)

		tracer := oteltest.NewTracer()
		defer tracer.Shutdown(stdcontext.Background())
		tp, err := newTestProxyWithPredicatesAndParams([]routing.PredicateSpec{skpotel.NewBaggage()}, doc, Params{
			Tracing: &TracingParams{
				Tracer:     tracer,
				Propagator: autoprop.NewTextMapPropagator(),
			},
		})
		require.NoError(t, err)
		defer tp.close()

		ps := httptest.NewServer(tp.proxy)
		defer ps.Close()

		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest("GET", ps.URL+"/", nil)
			require.NoError(t, err)
			req.Header.Set("baggage", tc.baggageHeader)
			t.Logf("sending baggage header: %q", tc.baggageHeader)

			rsp, err := ps.Client().Do(req)
			require.NoError(t, err)
			defer rsp.Body.Close()
			io.Copy(io.Discard, rsp.Body)

			assert.Equal(t, tc.expectedResponseCode, rsp.StatusCode,
				"OTelBaggage predicate did not match: baggage from incoming W3C header was not extracted into context")
		})
	}
}

func otelBaggageResponseCode(t *testing.T, params Params, doc func(backendURL string) string, setHeaders func(h http.Header)) int {
	t.Helper()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer backend.Close()

	tp, err := newTestProxyWithPredicatesAndParams([]routing.PredicateSpec{skpotel.NewBaggage()}, doc(backend.URL), params)
	require.NoError(t, err)
	defer tp.close()

	ps := httptest.NewServer(tp.proxy)
	defer ps.Close()

	req, err := http.NewRequest("GET", ps.URL+"/", nil)
	require.NoError(t, err)
	setHeaders(req.Header)

	rsp, err := ps.Client().Do(req)
	require.NoError(t, err)
	defer rsp.Body.Close()
	io.Copy(io.Discard, rsp.Body)

	return rsp.StatusCode
}

func otelBaggageDoc(key, value string) func(string) string {
	return func(backendURL string) string {
		return fmt.Sprintf(`matched: OTelBaggage(%q, %q) -> %q;`, key, value, backendURL)
	}
}

func TestOTelBaggagePredicateWithOTELPropagators(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		otelPropagators      string
		setHeaders           func(h http.Header)
		expectedResponseCode int
	}{
		{
			name:            "W3C baggage header, OTEL_PROPAGATORS unset",
			otelPropagators: "",
			setHeaders: func(h http.Header) {
				h.Set("baggage", "baggage_key=sub_value")
			},
			expectedResponseCode: http.StatusOK,
		},
		{
			name:            "ot-baggage header with valid ot-tracer headers, OTEL_PROPAGATORS=ottrace",
			otelPropagators: "ottrace",
			setHeaders: func(h http.Header) {
				h.Set("ot-tracer-traceid", "0000000000000001")
				h.Set("ot-tracer-spanid", "0000000000000001")
				h.Set("ot-tracer-sampled", "true")
				h.Set("ot-baggage-baggage_key", "sub_value")
			},
			expectedResponseCode: http.StatusOK,
		},
		{
			name:            "ot-baggage header without ot-tracer headers is not extracted",
			otelPropagators: "ottrace",
			setHeaders: func(h http.Header) {
				h.Set("ot-baggage-baggage_key", "sub_value")
			},
			expectedResponseCode: http.StatusNotFound,
		},
		{
			name:            "W3C baggage header still works alongside ottrace",
			otelPropagators: "ottrace,baggage",
			setHeaders: func(h http.Header) {
				h.Set("baggage", "baggage_key=sub_value")
			},
			expectedResponseCode: http.StatusOK,
		},
		{
			name:                 "no baggage headers at all",
			otelPropagators:      "",
			setHeaders:           func(h http.Header) {},
			expectedResponseCode: http.StatusNotFound,
		},
		{
			name:            "OTEL_PROPAGATORS=none disables baggage extraction, including the W3C header",
			otelPropagators: "none",
			setHeaders: func(h http.Header) {
				h.Set("baggage", "baggage_key=sub_value")
			},
			expectedResponseCode: http.StatusNotFound,
		},
		{
			name:            "OTEL_PROPAGATORS without baggage disables the W3C header",
			otelPropagators: "tracecontext",
			setHeaders: func(h http.Header) {
				h.Set("baggage", "baggage_key=sub_value")
			},
			expectedResponseCode: http.StatusNotFound,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.otelPropagators != "" {
				t.Setenv("OTEL_PROPAGATORS", tc.otelPropagators)
			}

			tracer := oteltest.NewTracer()
			defer tracer.Shutdown(stdcontext.Background())
			params := Params{Tracing: &TracingParams{
				Tracer:     tracer,
				Propagator: autoprop.NewTextMapPropagator(),
			}}
			code := otelBaggageResponseCode(t, params, otelBaggageDoc("baggage_key", "sub_value"), tc.setHeaders)
			assert.Equal(t, tc.expectedResponseCode, code)
		})
	}
}

func TestOTelBaggagePredicateWithConfiguredPropagator(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		propagator           propagation.TextMapPropagator
		setHeaders           func(h http.Header)
		expectedResponseCode int
	}{
		{
			name:       "propagator set to tracecontext and baggage",
			propagator: propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}),
			setHeaders: func(h http.Header) {
				h.Set("baggage", "baggage_key=sub_value")
			},
			expectedResponseCode: http.StatusOK,
		},
		{
			name:       "empty propagator",
			propagator: propagation.NewCompositeTextMapPropagator(),
			setHeaders: func(h http.Header) {
				h.Set("baggage", "baggage_key=sub_value")
			},
			expectedResponseCode: http.StatusNotFound,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			otelTracerProvider := oteltracesdk.NewTracerProvider()
			defer otelTracerProvider.Shutdown(stdcontext.Background())

			params := Params{Tracing: &TracingParams{
				Tracer:     otelTracerProvider.Tracer("test"),
				Propagator: tc.propagator,
			}}
			code := otelBaggageResponseCode(t, params, otelBaggageDoc("baggage_key", "sub_value"), tc.setHeaders)
			assert.Equal(t, tc.expectedResponseCode, code)
		})
	}
}

func TestOTelBaggagePredicateWithConflictingFormats(t *testing.T) {
	t.Setenv("OTEL_PROPAGATORS", "ottrace,baggage")

	for _, tc := range []struct {
		name       string
		setHeaders func(h http.Header)
		key        string
		value      string
		want       bool
	}{
		{
			name: "same key in both formats: baggage (last propagator) wins",
			setHeaders: func(h http.Header) {
				h.Set("ot-tracer-traceid", "0000000000000001")
				h.Set("ot-tracer-spanid", "0000000000000001")
				h.Set("ot-tracer-sampled", "true")
				h.Set("ot-baggage-shared_key", "from_ot_baggage")
				h.Set("baggage", "shared_key=from_w3c_baggage")
			},
			key: "shared_key", value: "from_w3c_baggage",
			want: true,
		},
		{
			name: "same key in both formats: ot-baggage value is overridden, so it does not match",
			setHeaders: func(h http.Header) {
				h.Set("ot-tracer-traceid", "0000000000000001")
				h.Set("ot-tracer-spanid", "0000000000000001")
				h.Set("ot-tracer-sampled", "true")
				h.Set("ot-baggage-shared_key", "from_ot_baggage")
				h.Set("baggage", "shared_key=from_w3c_baggage")
			},
			key: "shared_key", value: "from_ot_baggage",
			want: false,
		},
		{
			name: "different keys in different formats: baggage (last propagator) still replaces the ot-baggage set entirely",
			setHeaders: func(h http.Header) {
				h.Set("ot-tracer-traceid", "0000000000000001")
				h.Set("ot-tracer-spanid", "0000000000000001")
				h.Set("ot-tracer-sampled", "true")
				h.Set("ot-baggage-ot_key", "ot_value")
				h.Set("baggage", "w3c_key=w3c_value")
			},
			key: "ot_key", value: "ot_value",
			want: false,
		},
		{
			name: "different keys in different formats: the W3C key from the last propagator still matches",
			setHeaders: func(h http.Header) {
				h.Set("ot-tracer-traceid", "0000000000000001")
				h.Set("ot-tracer-spanid", "0000000000000001")
				h.Set("ot-tracer-sampled", "true")
				h.Set("ot-baggage-ot_key", "ot_value")
				h.Set("baggage", "w3c_key=w3c_value")
			},
			key: "w3c_key", value: "w3c_value",
			want: true,
		},
		{
			name: "ot-baggage key survives when the W3C baggage header is absent",
			setHeaders: func(h http.Header) {
				h.Set("ot-tracer-traceid", "0000000000000001")
				h.Set("ot-tracer-spanid", "0000000000000001")
				h.Set("ot-tracer-sampled", "true")
				h.Set("ot-baggage-ot_key", "ot_value")
			},
			key: "ot_key", value: "ot_value",
			want: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracer := oteltest.NewTracer()
			defer tracer.Shutdown(stdcontext.Background())
			params := Params{Tracing: &TracingParams{
				Tracer:     tracer,
				Propagator: autoprop.NewTextMapPropagator(),
			}}
			code := otelBaggageResponseCode(t, params, otelBaggageDoc(tc.key, tc.value), tc.setHeaders)

			wantCode := http.StatusNotFound
			if tc.want {
				wantCode = http.StatusOK
			}
			assert.Equal(t, wantCode, code)
		})
	}
}

func TestOTelBaggageExtractionPreservesIngressSpan(t *testing.T) {
	previous := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTextMapPropagator(previous) })

	otelTracerProvider := oteltracesdk.NewTracerProvider()
	defer otelTracerProvider.Shutdown(stdcontext.Background())

	fr := builtin.MakeRegistry()
	fr.Register(&captureNativeOTelSpanID{})

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer backend.Close()

	doc := fmt.Sprintf(`matched: * -> captureNativeOTelSpanID() -> "%s";`, backend.URL)
	tp, err := newCustomTestProxy(nil, fr, doc, Params{
		Tracing: &TracingParams{Tracer: otelTracerProvider.Tracer("test")},
	}, nil)
	require.NoError(t, err)
	defer tp.close()

	ps := httptest.NewServer(tp.proxy)
	defer ps.Close()

	req, err := http.NewRequest("GET", ps.URL+"/", nil)
	require.NoError(t, err)
	req.Header.Set("traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")

	rsp, err := ps.Client().Do(req)
	require.NoError(t, err)
	defer rsp.Body.Close()
	io.Copy(io.Discard, rsp.Body)

	gotSpanID := rsp.Header.Get("X-Native-Otel-Span-Id")
	assert.NotEmpty(t, gotSpanID)
	assert.NotEqual(t, "b7ad6b7169203331", gotSpanID,
		"native OTel context should keep skipper's own ingress span, not the incoming traceparent's span")
}

func TestFilterAddedOTelBaggage(t *testing.T) {
	const addedValue = "blue sky + 50%"
	member, err := baggage.NewMemberRaw("color", addedValue)
	require.NoError(t, err)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.Header.Get("baggage"))
	}))
	defer backend.Close()

	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())

	fr := builtin.MakeRegistry()
	fr.Register(addTestBaggage{t: t, member: member})
	doc := fmt.Sprintf(`r: * -> testAddBaggage() -> tracingBaggageToTag("color", "test.color") -> "%s"`, backend.URL)
	tp, err := newCustomTestProxy(nil, fr, doc, Params{
		Tracing: &TracingParams{Tracer: tracer, Propagator: propagation.Baggage{}},
	}, nil)
	require.NoError(t, err)
	defer tp.close()

	ps := httptest.NewServer(tp.proxy)
	defer ps.Close()

	forward := func(path string) string {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, ps.URL+path, nil)
		require.NoError(t, err)
		req.Header.Set("baggage", "city=New%20Hope%25;source=client")
		rsp, err := ps.Client().Do(req)
		require.NoError(t, err)
		defer rsp.Body.Close()
		header, err := io.ReadAll(rsp.Body)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rsp.StatusCode)
		return string(header)
	}

	got, err := baggage.Parse(forward("/"))
	require.NoError(t, err)
	assert.Equal(t, addedValue, got.Member("color").Value())
	city := got.Member("city")
	assert.Equal(t, "New Hope%", city.Value())
	props := city.Properties()
	if assert.Len(t, props, 1) {
		assert.Equal(t, "source=client", props[0].String())
	}
	var span *tracetest.SpanStub
	require.Eventually(t, func() bool {
		span = tracer.FindSpan("ingress")
		return span != nil
	}, time.Second, time.Millisecond)
	verifyTag(t, span, "test.color", addedValue)
	assert.Empty(t, forward("/clear"))
}

type addTestBaggage struct {
	t      *testing.T
	member baggage.Member
}

func (f addTestBaggage) Name() string                               { return "testAddBaggage" }
func (f addTestBaggage) CreateFilter([]any) (filters.Filter, error) { return f, nil }

type testFilterContextKey struct{}

func (f addTestBaggage) Request(ctx filters.FilterContext) {
	req := ctx.Request()
	label, _ := pprof.Label(req.Context(), "skipper.filter")
	assert.Equal(f.t, f.Name(), label)
	req.Header.Del("baggage")
	filterCtx := stdcontext.WithValue(req.Context(), testFilterContextKey{}, "filter only")
	if req.URL.Path == "/clear" {
		*req = *req.WithContext(baggage.ContextWithoutBaggage(filterCtx))
		return
	}
	bag, err := baggage.FromContext(filterCtx).SetMember(f.member)
	if assert.NoError(f.t, err) {
		*req = *req.WithContext(baggage.ContextWithBaggage(filterCtx, bag))
	}
}

func (f addTestBaggage) Response(ctx filters.FilterContext) {
	_, ok := pprof.Label(ctx.Request().Context(), "skipper.filter")
	assert.False(f.t, ok, "filter profiling label must not outlive the request filter")
	assert.Nil(f.t, ctx.Request().Context().Value(testFilterContextKey{}))
}

func TestGlobalNoopPropagatorNotOverridden(t *testing.T) {
	t.Setenv("OTEL_PROPAGATORS", "")

	previous := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
	t.Cleanup(func() { otel.SetTextMapPropagator(previous) })

	var backendTraceparent string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendTraceparent = r.Header.Get("traceparent")
	}))
	defer backend.Close()

	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(stdcontext.Background())

	doc := fmt.Sprintf(`
matched:  OTelBaggage("baggage_key", "sub_value") -> "%s";
fallback: * -> "%s";
`, backend.URL, backend.URL)
	tp, err := newTestProxyWithPredicatesAndParams([]routing.PredicateSpec{skpotel.NewBaggage()}, doc, Params{
		Tracing: &TracingParams{Tracer: tracer},
	})
	require.NoError(t, err)
	defer tp.close()

	ps := httptest.NewServer(tp.proxy)
	defer ps.Close()

	req, err := http.NewRequest("GET", ps.URL+"/", nil)
	require.NoError(t, err)
	req.Header.Set("baggage", "baggage_key=sub_value")

	rsp, err := ps.Client().Do(req)
	require.NoError(t, err)
	defer rsp.Body.Close()
	io.Copy(io.Discard, rsp.Body)

	assert.Empty(t, backendTraceparent, "no-op global propagator must not inject traceparent")
	span, ok := findSpanByRouteID(tracer, "fallback")
	require.True(t, ok, "no-op global propagator must not extract W3C baggage")
	assert.NotNil(t, span)
}

func extractHeaderSpanContext(h http.Header) oteltrace.SpanContext {
	ctx := (propagation.TraceContext{}).Extract(stdcontext.Background(), propagation.HeaderCarrier(h))
	return oteltrace.SpanContextFromContext(ctx)
}

func findSpanByNameAndRouteID(spans tracetest.SpanStubs, name, routeID string) (*tracetest.SpanStub, bool) {
	for i := range spans {
		if spans[i].Name != name {
			continue
		}
		rid, ok := oteltest.Attribute(&spans[i], SkipperRouteIDTag)
		if ok && rid.AsString() == routeID {
			sCopy := spans[i]
			return &sCopy, true
		}
	}
	return nil, false
}

func findSpanByID(spans tracetest.SpanStubs, id oteltrace.SpanID) (*tracetest.SpanStub, bool) {
	for i := range spans {
		if spans[i].SpanContext.SpanID() == id {
			sCopy := spans[i]
			return &sCopy, true
		}
	}
	return nil, false
}

func hasSpanEvent(span *tracetest.SpanStub, name string) bool {
	for _, ev := range span.Events {
		if ev.Name == name {
			return true
		}
	}
	return false
}

func TestTracingLoopbackToBackend(t *testing.T) {
	backendSCCh := make(chan oteltrace.SpanContext, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendSCCh <- extractHeaderSpanContext(r.Header)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("loopback backend body"))
	}))
	defer backend.Close()

	doc := fmt.Sprintf(`
route1: Path("/start") -> setPath("/backend") -> <loopback>;
route2: Path("/backend") -> "%s";
`, backend.URL)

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

	rsp, err := ps.Client().Get(ps.URL + "/start")
	require.NoError(t, err)
	body, err := io.ReadAll(rsp.Body)
	require.NoError(t, err)
	rsp.Body.Close()
	assert.Equal(t, http.StatusOK, rsp.StatusCode)
	assert.Equal(t, "loopback backend body", string(body))

	backendSC := <-backendSCCh
	require.True(t, backendSC.IsValid())

	spans := tracer.FinishedSpans()
	ingressSpan, ok := findSpanByNameAndRouteID(spans, "ingress", "route1")
	require.True(t, ok, "ingress span for route1 not found")
	loopSpan, ok := findSpanByNameAndRouteID(spans, "loopback", "route2")
	require.True(t, ok, "loopback span for route2 not found")
	proxySpan, ok := findSpanByNameAndRouteID(spans, "proxy", "route2")
	require.True(t, ok, "proxy span for route2 not found")

	traceID := ingressSpan.SpanContext.TraceID()
	for i := range spans {
		assert.Equal(t, traceID, spans[i].SpanContext.TraceID(), "span %q has different trace ID", spans[i].Name)
	}

	assert.Equal(t, oteltrace.SpanKindServer, ingressSpan.SpanKind)
	assert.Equal(t, oteltrace.SpanKindServer, loopSpan.SpanKind)
	assert.Equal(t, oteltrace.SpanKindClient, proxySpan.SpanKind)

	assert.Equal(t, ingressSpan.SpanContext.SpanID(), loopSpan.Parent.SpanID())
	assert.Equal(t, loopSpan.SpanContext.SpanID(), proxySpan.Parent.SpanID())

	assert.Equal(t, traceID, backendSC.TraceID())
	assert.Equal(t, proxySpan.SpanContext.SpanID(), backendSC.SpanID())

	verifyTag(t, ingressSpan, HTTPStatusCodeTag, int64(200))
	verifyTag(t, proxySpan, HTTPStatusCodeTag, int64(200))
	assert.True(t, hasSpanEvent(proxySpan, StreamHeadersEvent))
	assert.True(t, hasSpanEvent(proxySpan, StreamBodyEvent))
}

func TestTracingTeeLoopbackTwoBackends(t *testing.T) {
	mainSCCh := make(chan oteltrace.SpanContext, 1)
	mainBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mainSCCh <- extractHeaderSpanContext(r.Header)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("main backend body"))
	}))
	defer mainBackend.Close()

	shadowSCCh := make(chan oteltrace.SpanContext, 1)
	shadowBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		shadowSCCh <- extractHeaderSpanContext(r.Header)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("shadow backend body"))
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
	assert.Equal(t, "main backend body", string(body))

	mainSC := <-mainSCCh
	shadowSC := <-shadowSCCh
	require.True(t, mainSC.IsValid())
	require.True(t, shadowSC.IsValid())

	var spans tracetest.SpanStubs
	require.Eventually(t, func() bool {
		spans = tracer.FinishedSpans()
		_, hasShadowIngress := findSpanByNameAndRouteID(spans, "ingress", "shadow")
		_, hasShadowProxy := findSpanByNameAndRouteID(spans, "proxy", "shadow")
		return hasShadowIngress && hasShadowProxy
	}, 2*time.Second, 10*time.Millisecond)

	mainIngress, ok := findSpanByNameAndRouteID(spans, "ingress", "main")
	require.True(t, ok)
	mainProxy, ok := findSpanByNameAndRouteID(spans, "proxy", "main")
	require.True(t, ok)
	shadowIngress, ok := findSpanByNameAndRouteID(spans, "ingress", "shadow")
	require.True(t, ok)
	shadowProxy, ok := findSpanByNameAndRouteID(spans, "proxy", "shadow")
	require.True(t, ok)

	proxyCount := 0
	traceID := mainIngress.SpanContext.TraceID()
	for i := range spans {
		assert.Equal(t, traceID, spans[i].SpanContext.TraceID(), "span %q has different trace ID", spans[i].Name)
		if spans[i].Name == "proxy" {
			proxyCount++
		}
	}
	assert.Equal(t, 2, proxyCount)

	assert.Equal(t, oteltrace.SpanKindServer, mainIngress.SpanKind)
	assert.Equal(t, oteltrace.SpanKindClient, mainProxy.SpanKind)
	assert.Equal(t, oteltrace.SpanKindServer, shadowIngress.SpanKind)
	assert.Equal(t, oteltrace.SpanKindClient, shadowProxy.SpanKind)

	assert.Equal(t, mainIngress.SpanContext.SpanID(), mainProxy.Parent.SpanID())
	assert.Equal(t, shadowIngress.SpanContext.SpanID(), shadowProxy.Parent.SpanID())

	shadowParent, ok := findSpanByID(spans, shadowIngress.Parent.SpanID())
	require.True(t, ok)
	assert.Equal(t, "request_filters", shadowParent.Name)
	assert.Equal(t, mainIngress.SpanContext.SpanID(), shadowParent.Parent.SpanID())

	assert.Equal(t, traceID, mainSC.TraceID())
	assert.Equal(t, mainProxy.SpanContext.SpanID(), mainSC.SpanID())
	assert.Equal(t, traceID, shadowSC.TraceID())
	assert.Equal(t, shadowProxy.SpanContext.SpanID(), shadowSC.SpanID())

	verifyTag(t, mainProxy, HTTPStatusCodeTag, int64(200))
	verifyNoTag(t, mainProxy, "shadow")
	assert.True(t, hasSpanEvent(mainProxy, StreamHeadersEvent))
	assert.True(t, hasSpanEvent(mainProxy, StreamBodyEvent))

	verifyTag(t, shadowProxy, HTTPStatusCodeTag, int64(200))
	verifyTag(t, shadowProxy, "shadow", "true")
}

func TestTracingLoopbackIfStatusSpanTree(t *testing.T) {
	mainSCCh := make(chan oteltrace.SpanContext, 1)
	mainBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mainSCCh <- extractHeaderSpanContext(r.Header)
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("not found"))
	}))
	defer mainBackend.Close()

	fallbackSCCh := make(chan oteltrace.SpanContext, 1)
	fallbackBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackSCCh <- extractHeaderSpanContext(r.Header)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("fallback backend body"))
	}))
	defer fallbackBackend.Close()

	doc := fmt.Sprintf(`
main: Path("/main") -> loopbackIfStatus(404, "/fallback") -> "%s";
fallback: Path("/fallback") -> "%s";
`, mainBackend.URL, fallbackBackend.URL)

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
	assert.Equal(t, "fallback backend body", string(body))

	mainSC := <-mainSCCh
	fallbackSC := <-fallbackSCCh
	require.True(t, mainSC.IsValid())
	require.True(t, fallbackSC.IsValid())

	spans := tracer.FinishedSpans()
	mainIngress, ok := findSpanByNameAndRouteID(spans, "ingress", "main")
	require.True(t, ok)
	mainProxy, ok := findSpanByNameAndRouteID(spans, "proxy", "main")
	require.True(t, ok)
	fallbackIngress, ok := findSpanByNameAndRouteID(spans, "ingress", "fallback")
	require.True(t, ok)
	fallbackProxy, ok := findSpanByNameAndRouteID(spans, "proxy", "fallback")
	require.True(t, ok)

	proxyCount := 0
	traceID := mainIngress.SpanContext.TraceID()
	for i := range spans {
		assert.Equal(t, traceID, spans[i].SpanContext.TraceID(), "span %q has different trace ID", spans[i].Name)
		if spans[i].Name == "proxy" {
			proxyCount++
		}
	}
	assert.Equal(t, 2, proxyCount)

	assert.Equal(t, mainIngress.SpanContext.SpanID(), mainProxy.Parent.SpanID())
	assert.Equal(t, fallbackIngress.SpanContext.SpanID(), fallbackProxy.Parent.SpanID())

	fallbackParent, ok := findSpanByID(spans, fallbackIngress.Parent.SpanID())
	require.True(t, ok)
	assert.Equal(t, "response_filters", fallbackParent.Name)
	assert.Equal(t, mainIngress.SpanContext.SpanID(), fallbackParent.Parent.SpanID())

	assert.Equal(t, traceID, mainSC.TraceID())
	assert.Equal(t, mainProxy.SpanContext.SpanID(), mainSC.SpanID())
	assert.Equal(t, traceID, fallbackSC.TraceID())
	assert.Equal(t, fallbackProxy.SpanContext.SpanID(), fallbackSC.SpanID())

	verifyTag(t, mainProxy, HTTPStatusCodeTag, int64(404))
	verifyNoTag(t, mainProxy, "shadow")

	verifyTag(t, fallbackProxy, HTTPStatusCodeTag, int64(200))
	verifyNoTag(t, fallbackProxy, "shadow")
	assert.True(t, hasSpanEvent(fallbackProxy, StreamHeadersEvent))
	assert.True(t, hasSpanEvent(fallbackProxy, StreamBodyEvent))
}

func TestTracingLoopbackWithTeeLoopback(t *testing.T) {
	mainSCCh := make(chan oteltrace.SpanContext, 1)
	mainBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mainSCCh <- extractHeaderSpanContext(r.Header)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("main after loopback"))
	}))
	defer mainBackend.Close()

	shadowSCCh := make(chan oteltrace.SpanContext, 1)
	shadowBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		shadowSCCh <- extractHeaderSpanContext(r.Header)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("shadow after loopback"))
	}))
	defer shadowBackend.Close()

	doc := fmt.Sprintf(`
entry: Path("/entry") -> setPath("/main") -> <loopback>;
main: Path("/main") -> teeLoopback("shadow-tag") -> "%s";
shadow: Path("/main") && Tee("shadow-tag") -> "%s";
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

	rsp, err := ps.Client().Get(ps.URL + "/entry")
	require.NoError(t, err)
	body, err := io.ReadAll(rsp.Body)
	require.NoError(t, err)
	rsp.Body.Close()
	assert.Equal(t, http.StatusOK, rsp.StatusCode)
	assert.Equal(t, "main after loopback", string(body))

	mainSC := <-mainSCCh
	shadowSC := <-shadowSCCh
	require.True(t, mainSC.IsValid())
	require.True(t, shadowSC.IsValid())

	var spans tracetest.SpanStubs
	require.Eventually(t, func() bool {
		spans = tracer.FinishedSpans()
		_, hasShadowIngress := findSpanByNameAndRouteID(spans, "ingress", "shadow")
		_, hasShadowProxy := findSpanByNameAndRouteID(spans, "proxy", "shadow")
		return hasShadowIngress && hasShadowProxy
	}, 2*time.Second, 10*time.Millisecond)

	entryIngress, ok := findSpanByNameAndRouteID(spans, "ingress", "entry")
	require.True(t, ok)
	mainLoop, ok := findSpanByNameAndRouteID(spans, "loopback", "main")
	require.True(t, ok)
	mainProxy, ok := findSpanByNameAndRouteID(spans, "proxy", "main")
	require.True(t, ok)
	shadowIngress, ok := findSpanByNameAndRouteID(spans, "ingress", "shadow")
	require.True(t, ok)
	shadowProxy, ok := findSpanByNameAndRouteID(spans, "proxy", "shadow")
	require.True(t, ok)

	proxyCount := 0
	traceID := entryIngress.SpanContext.TraceID()
	for i := range spans {
		assert.Equal(t, traceID, spans[i].SpanContext.TraceID(), "span %q has different trace ID", spans[i].Name)
		if spans[i].Name == "proxy" {
			proxyCount++
		}
	}
	assert.Equal(t, 2, proxyCount)

	assert.Equal(t, entryIngress.SpanContext.SpanID(), mainLoop.Parent.SpanID())
	assert.Equal(t, mainLoop.SpanContext.SpanID(), mainProxy.Parent.SpanID())
	assert.Equal(t, shadowIngress.SpanContext.SpanID(), shadowProxy.Parent.SpanID())

	shadowParent, ok := findSpanByID(spans, shadowIngress.Parent.SpanID())
	require.True(t, ok)
	assert.Equal(t, "request_filters", shadowParent.Name)
	assert.Equal(t, mainLoop.SpanContext.SpanID(), shadowParent.Parent.SpanID())

	assert.Equal(t, traceID, mainSC.TraceID())
	assert.Equal(t, mainProxy.SpanContext.SpanID(), mainSC.SpanID())
	assert.Equal(t, traceID, shadowSC.TraceID())
	assert.Equal(t, shadowProxy.SpanContext.SpanID(), shadowSC.SpanID())

	verifyTag(t, mainProxy, HTTPStatusCodeTag, int64(200))
	verifyNoTag(t, mainProxy, "shadow")
	assert.True(t, hasSpanEvent(mainProxy, StreamHeadersEvent))
	assert.True(t, hasSpanEvent(mainProxy, StreamBodyEvent))

	verifyTag(t, shadowProxy, HTTPStatusCodeTag, int64(200))
	verifyTag(t, shadowProxy, "shadow", "true")
}

type captureNativeOTelSpanID struct{}

func (f *captureNativeOTelSpanID) Name() string { return "captureNativeOTelSpanID" }
func (f *captureNativeOTelSpanID) CreateFilter([]any) (filters.Filter, error) {
	return f, nil
}
func (f *captureNativeOTelSpanID) Request(ctx filters.FilterContext) {
	sc := oteltrace.SpanContextFromContext(ctx.Request().Context())
	ctx.StateBag()["native-otel-span-id"] = sc.SpanID().String()
}
func (f *captureNativeOTelSpanID) Response(ctx filters.FilterContext) {
	if id, ok := ctx.StateBag()["native-otel-span-id"].(string); ok {
		ctx.Response().Header.Set("X-Native-Otel-Span-Id", id)
	}
}

func findSpanByRouteID(tracer *oteltest.TestTracer, routeID string) (*tracetest.SpanStub, bool) {
	for _, s := range tracer.FinishedSpans() {
		rid, ok := oteltest.Attribute(&s, SkipperRouteIDTag)
		if ok && rid.AsString() == routeID {
			sCopy := s
			return &sCopy, true
		}
	}
	return nil, false
}

func verifyTag(t *testing.T, span *tracetest.SpanStub, name string, expected any) {
	t.Helper()
	got, ok := oteltest.Attribute(span, name)
	if !ok || got.AsInterface() != expected {
		t.Errorf("unexpected '%s' tag value: '%v' != '%v'", name, got.AsInterface(), expected)
	}
}

func verifyNoTag(t *testing.T, span *tracetest.SpanStub, name string) {
	t.Helper()
	if got, ok := oteltest.Attribute(span, name); ok {
		t.Errorf("unexpected '%s' tag: '%v'", name, got.AsInterface())
	}
}

func verifyHasTag(t *testing.T, span *tracetest.SpanStub, name string) {
	t.Helper()
	if got, ok := oteltest.Attribute(span, name); !ok || got.AsInterface() == "" {
		t.Errorf("expected '%s' tag", name)
	} else {
		t.Logf("%s: %v", name, got.AsInterface())
	}
}
