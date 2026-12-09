package ratelimit

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

func setError(span trace.Span, typ, msg string, tagValue string) {
	if span != nil {
		span.SetStatus(codes.Error, msg)
		span.SetAttributes(attribute.Bool("error", true), attribute.String(typ+".error", tagValue))
		span.AddEvent("log", trace.WithAttributes(attribute.String("message", msg)))
	}
}

func hasParentSpan(ctx context.Context) bool {
	return trace.SpanContextFromContext(ctx).IsValid()
}
