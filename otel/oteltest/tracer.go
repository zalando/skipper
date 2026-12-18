// Package oteltest provides OpenTelemetry tracing helpers for tests.
package oteltest

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/embedded"
)

// TestTracer is an in-memory OpenTelemetry tracer for testing.
type TestTracer struct {
	embedded.Tracer

	exporter *tracetest.InMemoryExporter
	tp       *sdktrace.TracerProvider
	tracer   trace.Tracer
	spans    atomic.Int32
}

var _ trace.Tracer = (*TestTracer)(nil)

// NewTracer creates a new in-memory TestTracer using a synchronous span processor.
func NewTracer() *TestTracer {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	return &TestTracer{
		exporter: exp,
		tp:       tp,
		tracer:   tp.Tracer("oteltest"),
	}
}

// Start creates a span and tracks the total number of started spans so
// FinishedSpans can wait for asynchronous handlers to finish their spans.
func (t *TestTracer) Start(ctx context.Context, spanName string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	t.spans.Add(1)
	return t.tracer.Start(ctx, spanName, opts...)
}

// TracerProvider returns the underlying SDK TracerProvider.
func (t *TestTracer) TracerProvider() *sdktrace.TracerProvider {
	return t.tp
}

// Reset clears recorded spans and resets the started span counter.
func (t *TestTracer) Reset() {
	t.spans.Store(0)
	t.exporter.Reset()
}

// Shutdown shuts down the underlying TracerProvider.
func (t *TestTracer) Shutdown(ctx context.Context) error {
	return t.tp.Shutdown(ctx)
}

// FinishedSpans waits until all started spans have ended and returns them.
func (t *TestTracer) FinishedSpans() tracetest.SpanStubs {
	timeout := time.After(1 * time.Second)
	retry := time.NewTicker(10 * time.Millisecond)
	defer retry.Stop()
	for {
		finished := t.exporter.GetSpans()
		if len(finished) >= int(t.spans.Load()) {
			return finished
		}
		select {
		case <-retry.C:
		case <-timeout:
			panic(fmt.Sprintf("timeout waiting for %d finished spans, got: %d", t.spans.Load(), len(finished)))
		}
	}
}

// FindSpan returns the first finished span with the given name, or nil.
func (t *TestTracer) FindSpan(name string) *tracetest.SpanStub {
	for _, s := range t.FinishedSpans() {
		if s.Name == name {
			return &s
		}
	}
	return nil
}

// FindAllSpans returns all finished spans with the given name.
func (t *TestTracer) FindAllSpans(name string) tracetest.SpanStubs {
	var result tracetest.SpanStubs
	for _, s := range t.FinishedSpans() {
		if s.Name == name {
			result = append(result, s)
		}
	}
	return result
}

// Attribute returns the attribute value for key on span, if present.
func Attribute(span *tracetest.SpanStub, key string) (attribute.Value, bool) {
	for _, attr := range span.Attributes {
		if string(attr.Key) == key {
			return attr.Value, true
		}
	}
	return attribute.Value{}, false
}
