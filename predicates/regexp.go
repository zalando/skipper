package predicates

import (
	"regexp"
	"sync"
)

var regexpCache sync.Map

// CompileRegexp compiles expr as a regular expression, returning a cached
// *regexp.Regexp when expr has already been compiled.
//
// Returned *regexp.Regexp instances are shared across callers and must not be
// mutated (for example, do not call Longest).
func CompileRegexp(expr string) (*regexp.Regexp, error) {
	if v, ok := regexpCache.Load(expr); ok {
		return v.(*regexp.Regexp), nil
	}

	rx, err := regexp.Compile(expr)
	if err != nil {
		return nil, err
	}

	actual, _ := regexpCache.LoadOrStore(expr, rx)
	return actual.(*regexp.Regexp), nil
}
