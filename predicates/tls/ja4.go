package tls

import (
	"net/http"

	"github.com/zalando/skipper/net/ja4"
	"github.com/zalando/skipper/predicates"
	"github.com/zalando/skipper/routing"
)

type ja4PredicateSpec struct{}

type ja4Predicate struct {
	allowed map[string]struct{}
}

// NewJA4 returns a PredicateSpec for matching requests by their connection's
// TLS ClientHello JA4 fingerprint.
func NewJA4() routing.PredicateSpec {
	return &ja4PredicateSpec{}
}

func (s *ja4PredicateSpec) Name() string {
	return predicates.JA4Name
}

func (s *ja4PredicateSpec) Create(args []any) (routing.Predicate, error) {
	if len(args) == 0 {
		return nil, predicates.ErrInvalidPredicateParameters
	}

	allowed := make(map[string]struct{}, len(args))
	for _, arg := range args {
		fp, ok := arg.(string)
		if !ok || fp == "" {
			return nil, predicates.ErrInvalidPredicateParameters
		}
		allowed[fp] = struct{}{}
	}

	return &ja4Predicate{allowed: allowed}, nil
}

func (p *ja4Predicate) Match(r *http.Request) bool {
	if r == nil {
		return false
	}
	fp := ja4.FromContext(r.Context())
	if fp == "" {
		return false
	}
	_, ok := p.allowed[fp]
	return ok
}
