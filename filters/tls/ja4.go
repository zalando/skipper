package tls

import (
	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/net/ja4"
)

const defaultJA4StateBagKey = "ja4"

type ja4FilterSpec struct{}

type ja4Filter struct {
	stateBagKey string
}

// NewJA4Fingerprint returns a filter Spec that extracts the connection's
// cached JA4 TLS fingerprint and stores it in the request's StateBag.
func NewJA4Fingerprint() filters.Spec {
	return &ja4FilterSpec{}
}

func (*ja4FilterSpec) Name() string {
	return filters.JA4FingerprintName
}

func (*ja4FilterSpec) CreateFilter(args []any) (filters.Filter, error) {
	if len(args) > 1 {
		return nil, filters.ErrInvalidFilterParameters
	}

	key := defaultJA4StateBagKey
	if len(args) == 1 {
		k, ok := args[0].(string)
		if !ok || k == "" {
			return nil, filters.ErrInvalidFilterParameters
		}
		key = k
	}

	return &ja4Filter{stateBagKey: key}, nil
}

func (f *ja4Filter) Request(ctx filters.FilterContext) {
	if fp := ja4.FromContext(ctx.Request().Context()); fp != "" {
		ctx.StateBag()[f.stateBagKey] = fp
	}
}

func (*ja4Filter) Response(filters.FilterContext) {}
