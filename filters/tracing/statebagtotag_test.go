package tracing

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/filters/filtertest"
	"github.com/zalando/skipper/otel/oteltest"
)

func TestStateBagToTag(t *testing.T) {
	req := &http.Request{Header: http.Header{}}

	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(context.Background())
	spanCtx, span := tracer.Start(req.Context(), "start_span")

	req = req.WithContext(spanCtx)
	ctx := &filtertest.Context{FRequest: req, FStateBag: map[string]any{"item": "val"}}

	f, err := NewStateBagToTag().CreateFilter([]any{"item", "tag"})
	require.NoError(t, err)

	f.Request(ctx)

	span.End()

	recorded := tracer.FindSpan("start_span")
	require.NotNil(t, recorded)
	val, ok := oteltest.Attribute(recorded, "tag")
	require.True(t, ok)
	assert.Equal(t, "val", val.AsString())
}

func TestStateBagToTagAllocs(t *testing.T) {
	req := &http.Request{Header: http.Header{}}

	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(context.Background())
	spanCtx, span := tracer.Start(req.Context(), "start_span")
	defer span.End()

	req = req.WithContext(spanCtx)
	ctx := &filtertest.Context{FRequest: req, FStateBag: map[string]any{"item": "val"}}

	f, err := NewStateBagToTag().CreateFilter([]any{"item", "tag"})
	require.NoError(t, err)

	allocs := testing.AllocsPerRun(100, func() {
		f.Request(ctx)
	})
	if allocs > 1.0 {
		t.Errorf("Expected at most 1 allocation, got %f", allocs)
	}
}

func TestStateBagToTag_CreateFilter(t *testing.T) {
	for _, ti := range []struct {
		msg      string
		args     []any
		stateBag string
		tag      string
		err      error
	}{
		{
			msg:      "state bag and tag",
			args:     []any{"state_bag", "tag"},
			stateBag: "state_bag",
			tag:      "tag",
		},
		{
			msg:      "only state bag",
			args:     []any{"state_bag"},
			stateBag: "state_bag",
			tag:      "state_bag",
		},
		{
			msg:  "no args",
			args: []any{},
			err:  filters.ErrInvalidFilterParameters,
		},
		{
			msg:  "empty arg",
			args: []any{""},
			err:  filters.ErrInvalidFilterParameters,
		},
		{
			msg:  "too many args",
			args: []any{"foo", "bar", "baz"},
			err:  filters.ErrInvalidFilterParameters,
		},
	} {
		t.Run(ti.msg, func(t *testing.T) {
			f, err := NewStateBagToTag().CreateFilter(ti.args)

			assert.Equal(t, ti.err, err)
			if err == nil {
				ff := f.(*stateBagToTagFilter)

				assert.Equal(t, ti.stateBag, ff.stateBagItemName)
				assert.Equal(t, ti.tag, ff.tagName)
			}
		})
	}
}

func BenchmarkStateBagToTag_StringValue(b *testing.B) {
	f, err := NewStateBagToTag().CreateFilter([]any{"item", "tag"})
	require.NoError(b, err)

	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(context.Background())
	spanCtx, span := tracer.Start(context.Background(), "start_span")
	defer span.End()

	req := &http.Request{Header: http.Header{}}
	req = req.WithContext(spanCtx)

	ctx := &filtertest.Context{FRequest: req, FStateBag: map[string]any{"item": "val"}}
	f.Request(ctx)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		f.Request(ctx)
	}
}
