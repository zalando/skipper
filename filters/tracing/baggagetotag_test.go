package tracing

import (
	"context"
	"net/http"
	"testing"

	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/filters/filtertest"
	"github.com/zalando/skipper/otel/oteltest"
	"go.opentelemetry.io/otel/baggage"
)

func TestBaggageItemNameToTag(t *testing.T) {
	for _, ti := range []struct {
		msg              string
		baggageItemName  string
		baggageItemValue string
		tagName          string
	}{{
		"should add span tag for baggage item",
		"baggage_name",
		"push",
		"tag_name",
	}} {
		t.Run(ti.msg, func(t *testing.T) {
			req := &http.Request{Header: http.Header{}}

			tracer := oteltest.NewTracer()
			defer tracer.Shutdown(context.Background())
			spanCtx, span := tracer.Start(req.Context(), "start_span")
			member, err := baggage.NewMember(ti.baggageItemName, ti.baggageItemValue)
			if err != nil {
				t.Fatal(err)
			}
			bag, err := baggage.New(member)
			if err != nil {
				t.Fatal(err)
			}
			req = req.WithContext(baggage.ContextWithBaggage(spanCtx, bag))
			ctx := &filtertest.Context{FRequest: req}

			f, err := NewBaggageToTagFilter().CreateFilter([]any{ti.baggageItemName, ti.tagName})
			if err != nil {
				t.Error(err)
				return
			}

			f.Request(ctx)

			span.End()

			recorded := tracer.FindSpan("start_span")
			if recorded == nil {
				t.Fatal("span not found")
			}
			val, ok := oteltest.Attribute(recorded, ti.tagName)
			if !ok || ti.baggageItemValue != val.AsString() {
				t.Error("couldn't set span tag from baggage item")
			}
		})
	}
}

func TestCreateFilter(t *testing.T) {
	for _, ti := range []struct {
		msg             string
		baggageItemName string
		tagName         string
		err             error
	}{{
		"should create filter with baggage item and span tag names",
		"baggage_name",
		"tag_name",
		nil,
	}, {
		"should not have empty baggage name or tag name",
		"",
		"",
		filters.ErrInvalidFilterParameters,
	}} {
		t.Run(ti.msg, func(t *testing.T) {
			var err error
			if ti.tagName == "" {
				_, err = NewBaggageToTagFilter().CreateFilter([]any{
					ti.baggageItemName,
				})
			} else {
				_, err = NewBaggageToTagFilter().CreateFilter([]any{
					ti.baggageItemName,
					ti.tagName,
				})
			}

			if err != ti.err {
				t.Error(err)
				return
			}

		})
	}
}

func TestFallbackToBaggageNameForTag(t *testing.T) {
	for _, ti := range []struct {
		msg              string
		baggageItemName  string
		baggageItemValue string
		err              error
	}{{
		"should create filter and use baggage name when tag name is not provided",
		"baggage_name",
		"baggageValue",
		nil,
	}} {
		t.Run(ti.msg, func(t *testing.T) {
			req := &http.Request{Header: http.Header{}}

			tracer := oteltest.NewTracer()
			defer tracer.Shutdown(context.Background())
			spanCtx, span := tracer.Start(req.Context(), "start_span")
			member, err := baggage.NewMember(ti.baggageItemName, ti.baggageItemValue)
			if err != nil {
				t.Fatal(err)
			}
			bag, err := baggage.New(member)
			if err != nil {
				t.Fatal(err)
			}
			req = req.WithContext(baggage.ContextWithBaggage(spanCtx, bag))
			ctx := &filtertest.Context{FRequest: req}

			f, err := NewBaggageToTagFilter().CreateFilter([]any{ti.baggageItemName})
			if err != nil {
				t.Error(err)
				return
			}

			f.Request(ctx)

			span.End()

			recorded := tracer.FindSpan("start_span")
			if recorded == nil {
				t.Fatal("span not found")
			}
			val, ok := oteltest.Attribute(recorded, ti.baggageItemName)
			if !ok || ti.baggageItemValue != val.AsString() {
				t.Error("couldn't set span tag from baggage item")
			}
		})
	}
}
