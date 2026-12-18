package tracing

import (
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/zalando/skipper/filters"
)

const (
	// Deprecated, use filters.StateBagToTagName instead
	StateBagToTagFilterName = filters.StateBagToTagName
)

type stateBagToTagSpec struct{}

type stateBagToTagFilter struct {
	stateBagItemName string
	tagName          string
}

func (stateBagToTagSpec) Name() string {
	return filters.StateBagToTagName
}

func (stateBagToTagSpec) CreateFilter(args []any) (filters.Filter, error) {
	if len(args) < 1 || len(args) > 2 {
		return nil, filters.ErrInvalidFilterParameters
	}

	stateBagItemName, ok := args[0].(string)
	if !ok || stateBagItemName == "" {
		return nil, filters.ErrInvalidFilterParameters
	}

	tagName := stateBagItemName
	if len(args) > 1 {
		tagNameArg, ok := args[1].(string)
		if !ok || tagNameArg == "" {
			return nil, filters.ErrInvalidFilterParameters
		}
		tagName = tagNameArg
	}

	return &stateBagToTagFilter{
		stateBagItemName: stateBagItemName,
		tagName:          tagName,
	}, nil
}

func NewStateBagToTag() filters.Spec {
	return stateBagToTagSpec{}
}

func (f *stateBagToTagFilter) Request(ctx filters.FilterContext) {
	value, ok := ctx.StateBag()[f.stateBagItemName]
	if !ok {
		return
	}

	span := trace.SpanFromContext(ctx.Request().Context())
	if !span.SpanContext().IsValid() {
		return
	}

	if s, ok := value.(string); ok {
		span.SetAttributes(attribute.String(f.tagName, s))
	} else {
		span.SetAttributes(attribute.String(f.tagName, fmt.Sprint(value)))
	}
}

func (*stateBagToTagFilter) Response(ctx filters.FilterContext) {}
