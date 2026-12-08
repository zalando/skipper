package oteltest_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zalando/skipper/otel/oteltest"
	"go.opentelemetry.io/otel/attribute"
)

func TestTestTracer(t *testing.T) {
	tr := oteltest.NewTracer()
	defer tr.Shutdown(context.Background())

	_, span := tr.Start(context.Background(), "op")
	span.SetAttributes(attribute.String("k", "v"))
	span.End()

	got := tr.FindSpan("op")
	require.NotNil(t, got)
	val, ok := oteltest.Attribute(got, "k")
	require.True(t, ok)
	assert.Equal(t, "v", val.AsString())

	tr.Reset()
	assert.Empty(t, tr.FinishedSpans())
}
