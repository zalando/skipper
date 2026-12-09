package proxy

import (
	"fmt"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/zalando/skipper/net"
)

const (
	ClientRequestStateTag = "client.request"
	ComponentTag          = "component"
	ErrorTag              = "error"
	BlockTag              = "blocked"
	FlowIDTag             = "flow_id"
	HostnameTag           = "hostname"
	HTTPHostTag           = "http.host"
	HTTPMethodTag         = "http.method"
	HTTPRemoteIPTag       = "http.remote_ip"
	HTTPPathTag           = "http.path"
	HTTPUrlTag            = "http.url"
	NetworkPeerAddressTag = "network.peer.address"
	HTTPStatusCodeTag     = "http.status_code"
	SkipperRouteIDTag     = "skipper.route_id"
	SpanKindTag           = "span.kind"

	ClientRequestCanceled = "canceled"
	SpanKindClient        = net.SpanKindClient
	SpanKindServer        = "server"

	EndEvent           = net.EndEvent
	StartEvent         = net.StartEvent
	StreamHeadersEvent = "stream_Headers"
	StreamBodyEvent    = "streamBody.byte"
	StreamBodyError    = "streamBody error"

	BackendContextErrorTag = "backend.context.error"
	BackendErrorTag        = "backend.error"
	RouteLookupErrorTag    = "route_lookup.error"
	CircuitBreakerTag      = "circuit_breaker"

	FilterStartTagSuffix = ".start"
	FilterEndTagSuffix   = ".end"

	ClientTraceDNS            = net.ClientTraceDNS
	ClientTraceConnect        = net.ClientTraceConnect
	ClientTraceTLS            = net.ClientTraceTLS
	ClientTraceGetConn        = net.ClientTraceGetConn
	ClientTraceGot100Continue = net.ClientTraceGot100Continue
	ClientTraceWroteHeaders   = net.ClientTraceWroteHeaders
	ClientTraceWroteRequest   = net.ClientTraceWroteRequest
	ClientTraceGotFirstByte   = net.ClientTraceGotFirstByte
	ClientTraceHTTPRoundTrip  = "http_roundtrip"
)

type proxyTracing struct {
	tracer                   trace.Tracer
	propagator               propagation.TextMapPropagator
	initialOperationName     string
	clientTraceByTag         bool
	disableFilterSpans       bool
	logFilterLifecycleEvents bool
	logStreamEvents          bool
	excludeTags              map[string]bool
}

func newProxyTracing(p *TracingParams) *proxyTracing {
	if p == nil {
		p = &TracingParams{}
	}

	if p.InitialSpan == "" {
		p.InitialSpan = "ingress"
	}

	if p.Tracer == nil {
		p.Tracer = noop.NewTracerProvider().Tracer("")
	}

	excludedTags := map[string]bool{}

	for _, t := range p.ExcludeTags {
		excludedTags[t] = true
	}

	return &proxyTracing{
		tracer:                   p.Tracer,
		propagator:               p.Propagator,
		initialOperationName:     p.InitialSpan,
		clientTraceByTag:         p.ClientTraceByTag,
		disableFilterSpans:       p.DisableFilterSpans,
		logFilterLifecycleEvents: p.LogFilterEvents,
		logStreamEvents:          p.LogStreamEvents,
		excludeTags:              excludedTags,
	}
}

func (pt *proxyTracing) getPropagator(fallback propagation.TextMapPropagator) propagation.TextMapPropagator {
	if pt.propagator != nil {
		return pt.propagator
	}
	if global := otel.GetTextMapPropagator(); len(global.Fields()) > 0 {
		return global
	}
	if fallback != nil {
		return fallback
	}
	return otel.GetTextMapPropagator()
}

func getTraceID(span trace.Span) string {
	if span != nil {
		if sc := span.SpanContext(); sc.HasTraceID() {
			return sc.TraceID().String()
		}
	}
	return ""
}

func toAttribute(key string, value any) attribute.KeyValue {
	switch v := value.(type) {
	case string:
		return attribute.String(key, ensureUTF8(v))
	case bool:
		return attribute.Bool(key, v)
	case int:
		return attribute.Int(key, v)
	case int64:
		return attribute.Int64(key, v)
	case uint16:
		return attribute.Int(key, int(v))
	case float64:
		return attribute.Float64(key, v)
	default:
		return attribute.String(key, ensureUTF8(fmt.Sprint(v)))
	}
}

func (pt *proxyTracing) logEvent(span trace.Span, eventName, eventValue string) {
	if pt.clientTraceByTag {
		pt.setTag(span, eventName, eventValue)
	} else {
		pt.logKV(span, eventName, eventValue)
	}
}

func (pt *proxyTracing) logError(span trace.Span, tag, message string) {
	if span == nil {
		return
	}
	if pt.clientTraceByTag {
		pt.setTag(span, tag, message)
	} else {
		span.AddEvent("error", trace.WithAttributes(attribute.String("message", ensureUTF8(message))))
	}
}

func (pt *proxyTracing) logKV(span trace.Span, key string, value any) {
	if span == nil {
		return
	}
	span.AddEvent(key, trace.WithAttributes(toAttribute(key, value)))
}

func (pt *proxyTracing) setTag(span trace.Span, key string, value any) *proxyTracing {
	if span == nil {
		return pt
	}

	if !pt.excludeTags[key] {
		span.SetAttributes(toAttribute(key, value))
		if key == ErrorTag {
			if b, ok := value.(bool); ok && b {
				span.SetStatus(codes.Error, "")
			}
		}
	}

	return pt
}

func (pt *proxyTracing) logStreamEvent(span trace.Span, eventName, eventValue string) {
	if !pt.logStreamEvents {
		return
	}

	pt.logEvent(span, eventName, eventValue)
}

func (pt *proxyTracing) startFilterTracing(operation string, ctx *context) *filterTracing {
	if pt.disableFilterSpans {
		return nil
	}
	_, span := pt.tracer.Start(ctx.request.Context(), operation)
	ctx.parentSpan = span

	return &filterTracing{
		span:             span,
		logEvents:        pt.logFilterLifecycleEvents,
		clientTraceByTag: pt.clientTraceByTag,
	}
}

type filterTracing struct {
	span             trace.Span
	logEvents        bool
	clientTraceByTag bool
}

func (ft *filterTracing) finish() {
	if ft != nil {
		ft.span.End()
	}
}

func (ft *filterTracing) logStart(filterName string) {
	if ft != nil && ft.logEvents {
		if ft.clientTraceByTag {
			ft.span.SetAttributes(attribute.Int64(filterName+FilterStartTagSuffix, time.Now().UnixMicro()))
		} else {
			ft.span.AddEvent(filterName, trace.WithAttributes(attribute.String(filterName, StartEvent)))
		}
	}
}

func (ft *filterTracing) logEnd(filterName string) {
	if ft != nil && ft.logEvents {
		if ft.clientTraceByTag {
			ft.span.SetAttributes(attribute.Int64(filterName+FilterEndTagSuffix, time.Now().UnixMicro()))
		} else {
			ft.span.AddEvent(filterName, trace.WithAttributes(attribute.String(filterName, EndEvent)))
		}
	}
}
