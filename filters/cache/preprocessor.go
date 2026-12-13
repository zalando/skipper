package cache

import (
	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/routing"
)

type preProcessor struct{}

// PreProcessor returns the routing.PreProcessor that guarantees cache() is the
// last filter of every route. It is a no-op until the implementation lands.
func (s *cacheSpec) PreProcessor() routing.PreProcessor {
	return preProcessor{}
}

func (preProcessor) Do(routes []*eskip.Route) []*eskip.Route {
	return routes
}
