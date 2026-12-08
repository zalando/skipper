package openpolicyagent

import (
	"net/http"

	"github.com/open-policy-agent/opa/v1/plugins"
	opatracing "github.com/open-policy-agent/opa/v1/tracing"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/zalando/skipper/logging"
	"github.com/zalando/skipper/proxy"
)

const (
	spanNameHttpOut = "open-policy-agent.http"
)

func init() {
	opatracing.RegisterHTTPTracing(&tracingFactory{})
}

type tracingFactory struct{}

type transport struct {
	tracer     trace.Tracer
	bundleName string
	manager    *plugins.Manager

	wrapped http.RoundTripper
}

func WithTracingOptTracer(tracer trace.Tracer) func(*transport) {
	return func(t *transport) {
		t.tracer = tracer
	}
}

func WithTracingOptBundleName(bundleName string) func(*transport) {
	return func(t *transport) {
		t.bundleName = bundleName
	}
}

func WithTracingOptManager(manager *plugins.Manager) func(*transport) {
	return func(t *transport) {
		t.manager = manager
	}
}

func (*tracingFactory) NewTransport(tr http.RoundTripper, opts opatracing.Options) http.RoundTripper {
	log := &logging.DefaultLog{}

	// If the underlying transport is nil, use the default transport
	if tr == nil {
		tr = http.DefaultTransport
	}

	wrapper := &transport{
		wrapped: tr,
	}

	for _, o := range opts {
		opt, ok := o.(func(*transport))
		if !ok {
			log.Warnf("invalid type for OPA tracing option, expected func(*transport) got %T, tracing information might be incomplete", o)
		} else {
			opt(wrapper)
		}
	}

	return wrapper
}

func (*tracingFactory) NewHandler(f http.Handler, label string, opts opatracing.Options) http.Handler {
	return f
}

func (tr *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()

	var tracer trace.Tracer
	if parentSpan := trace.SpanFromContext(ctx); parentSpan.SpanContext().IsValid() {
		tracer = tr.tracer
		if tracer == nil {
			tracer = parentSpan.TracerProvider().Tracer(spanNameEval)
		}
	} else if tr.tracer != nil {
		tracer = tr.tracer
	}

	if tracer == nil {
		return tr.wrapped.RoundTrip(req)
	}

	ctx, span := tracer.Start(
		ctx,
		spanNameHttpOut,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String(proxy.HTTPMethodTag, req.Method),
			attribute.String(proxy.HTTPUrlTag, req.URL.String()),
			attribute.String(proxy.HostnameTag, req.Host),
			attribute.String(proxy.HTTPPathTag, req.URL.Path),
			attribute.String(proxy.ComponentTag, "skipper"),
		),
	)
	defer span.End()

	setSpanTags(span, tr.bundleName, tr.manager)
	req = req.WithContext(ctx)

	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(req.Header))

	resp, err := tr.wrapped.RoundTrip(req)

	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		span.SetAttributes(attribute.Bool("error", true))
		span.AddEvent("error", trace.WithAttributes(attribute.String("message", err.Error())))
		return resp, err
	}

	span.SetAttributes(attribute.Int(proxy.HTTPStatusCodeTag, resp.StatusCode))

	if resp.StatusCode > 399 {
		span.SetStatus(codes.Error, resp.Status)
		span.SetAttributes(attribute.Bool("error", true))
		span.AddEvent("error", trace.WithAttributes(attribute.String("message", resp.Status)))
	}

	return resp, nil
}
