package routesrv

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/filters/auth"
	"github.com/zalando/skipper/metrics"
	"github.com/zalando/skipper/routing"
)

const (
	LogPollingStarted       = "starting polling"
	LogPollingStopped       = "polling stopped"
	LogRoutesFetchingFailed = "failed to fetch routes"
	LogRoutesEmpty          = "received empty routes; ignoring"
	LogRoutesInitialized    = "routes initialized"
	LogRoutesUpdated        = "routes updated"
	LogRoutesNoChange       = "routes did not change"
	minEndpointsByZone      = 3
)

type poller struct {
	client  routing.DataClient
	b       *eskipBytes
	timeout time.Duration
	quit    chan struct{}

	// Preprocessors
	defaultFilters             *eskip.DefaultFilters
	oauth2Config               *auth.OAuthConfig
	editRoute                  []*eskip.Editor
	cloneRoute                 []*eskip.Clone
	forwardBackendPreProcessor routing.PreProcessor

	// visibility
	tracer              trace.Tracer
	metrics             metrics.Metrics
	isBalancedDataPlane func() bool
}

func (p *poller) poll(wg *sync.WaitGroup) {
	defer wg.Done()

	log.WithField("timeout", p.timeout).Info(LogPollingStarted)
	ticker := time.NewTicker(p.timeout)
	defer ticker.Stop()
	p.setGaugeToCurrentTime("polling_started_timestamp")

	var (
		lastRoutesByID map[string]string
		lastRoutes     []*eskip.Route
		lastBalanced   bool
	)

	for {
		_, span := p.tracer.Start(context.Background(), "poll_routes")

		routes, err := p.client.LoadAll()
		if err != nil {
			log.WithError(err).Error(LogRoutesFetchingFailed)
			p.metrics.IncCounter("routes.fetch_errors")

			errMsg := fmt.Sprintf("%s: %s", LogRoutesFetchingFailed, err)
			span.SetStatus(codes.Error, errMsg)
			span.SetAttributes(attribute.Bool("error", true))
			span.AddEvent("error", trace.WithAttributes(attribute.String("message", errMsg)))

		} else {
			balanced := p.isBalancedDataPlane()
			routesChanged := hasChanged(lastRoutes, routes)
			balancedChanged := balanced != lastBalanced

			if routesChanged || balancedChanged {
				lastRoutes = routes
				lastBalanced = balanced

				routes = p.process(routes)
				routesCount := len(routes)
				span.SetAttributes(attribute.Int("routes.count", routesCount))

				switch {
				case routesCount == 0:
					p.handleEmptyRoutes()
				case routesCount > 0:
					var zoneAwareRoutes map[string][]*eskip.Route
					if balanced {
						zoneAwareRoutes = filterRoutesByZone(routes)
					} else {
						log.Debug("skipper not covering all zones, falling back to global routing table")
					}
					routesBytes, routesHash, initialized, updated := p.b.formatAndSet(routes, zoneAwareRoutes)
					logger := log.WithFields(log.Fields{"count": routesCount, "bytes": routesBytes, "hash": routesHash})
					if initialized {
						logger.Info(LogRoutesInitialized)
						span.SetAttributes(attribute.Bool("routes.initialized", true))
						p.setGaugeToCurrentTime("routes.initialized_timestamp")
					}
					if updated {
						logger.Info(LogRoutesUpdated)
						span.SetAttributes(attribute.Bool("routes.updated", true))
						p.setGaugeToCurrentTime("routes.updated_timestamp")
						p.metrics.UpdateGauge("routes.total", float64(routesCount))
						p.metrics.UpdateGauge("routes.byte", float64(routesBytes))
					}
					span.SetAttributes(
						attribute.Int("routes.bytes", routesBytes),
						attribute.String("routes.hash", routesHash),
					)

					if updated && log.IsLevelEnabled(log.DebugLevel) {
						routesByID := mapRoutes(routes)
						logChanges(routesByID, lastRoutesByID)
						lastRoutesByID = routesByID
					}
				}
			} else {
				log.Info(LogRoutesNoChange)
				span.SetAttributes(
					attribute.Bool("routes.updated", false),
					attribute.Int("routes.count", len(lastRoutes)),
				)
				if len(routes) == 0 {
					p.handleEmptyRoutes()
				}
			}
		}

		span.End()

		select {
		case <-p.quit:
			log.Info(LogPollingStopped)
			return
		case <-ticker.C:
		}
	}
}

func getZones(routes []*eskip.Route) map[string]struct{} {
	zones := make(map[string]struct{})
	for _, r := range routes {
		for _, ep := range r.LBEndpoints {
			if ep.Zone != "" {
				zones[ep.Zone] = struct{}{}
			}
		}
	}
	return zones
}

func isZoneAwarenessDisabled(route *eskip.Route) bool {
	for _, f := range route.Filters {
		if f.Name == filters.AnnotateName &&
			len(f.Args) == 2 &&
			f.Args[0] == "zalando.org/traffic-zone-aware" &&
			f.Args[1] == "false" {
			return true
		}
	}
	return false
}

func getRouteForZone(zone string, route *eskip.Route) *eskip.Route {
	var zoneAwareEps []*eskip.LBEndpoint

	if isZoneAwarenessDisabled(route) {
		return route
	}

	for _, eps := range route.LBEndpoints {
		if eps.Zone == zone {
			zoneAwareEps = append(zoneAwareEps, eps)
		}
	}

	if len(zoneAwareEps) >= minEndpointsByZone {
		routeCopy := *route
		routeCopy.LBEndpoints = zoneAwareEps
		return &routeCopy
	}
	return route
}

func filterRoutesByZone(routes []*eskip.Route) map[string][]*eskip.Route {
	zones := getZones(routes)

	zoneAwareRoutes := make(map[string][]*eskip.Route)
	for _, r := range routes {
		for zone := range zones {
			zoneAwareRoutes[zone] = append(zoneAwareRoutes[zone], getRouteForZone(zone, r))
		}
	}
	return zoneAwareRoutes
}

func (p *poller) handleEmptyRoutes() {
	log.Info(LogRoutesEmpty)
	p.metrics.IncCounter("routes.empty")
}

func (p *poller) process(routes []*eskip.Route) []*eskip.Route {

	if p.defaultFilters != nil {
		routes = p.defaultFilters.Do(routes)
	}
	if p.oauth2Config != nil {
		routes = p.oauth2Config.NewGrantPreprocessor().Do(routes)
	}
	for _, editor := range p.editRoute {
		routes = editor.Do(routes)
	}

	for _, cloner := range p.cloneRoute {
		routes = cloner.Do(routes)
	}

	if p.forwardBackendPreProcessor != nil {
		routes = p.forwardBackendPreProcessor.Do(routes)
	}

	// sort the routes; otherwise, it will lead to different etag values for the same route list for different orders
	sort.SliceStable(routes, func(i, j int) bool {
		return routes[i].Id < routes[j].Id
	})

	return routes
}

func (p *poller) setGaugeToCurrentTime(name string) {
	p.metrics.UpdateGauge(name, (float64(time.Now().UnixNano()) / 1e9))
}

func hasChanged(lastRoutes, newRoutes []*eskip.Route) bool {
	if len(lastRoutes) != len(newRoutes) {
		return true
	}
	sort.SliceStable(newRoutes, func(i, j int) bool {
		comp := strings.Compare(newRoutes[i].Id, newRoutes[j].Id)
		switch comp {
		case 0:
			return true
		case 1:
			return true
		case -1:
			return false
		}
		log.Fatalf("Failed to run strings.Compare(%q,%q)", newRoutes[i].Id, newRoutes[j].Id)
		return true // never happens
	})

	return !eskip.EqLists(lastRoutes, newRoutes)
}

func mapRoutes(routes []*eskip.Route) map[string]string {
	byID := make(map[string]string)
	for _, r := range routes {
		byID[r.Id] = r.String()
	}
	return byID
}

func logChanges(routesByID map[string]string, lastRoutesByID map[string]string) {
	logf := func(op string, id string, format string, args ...any) {
		level := log.GetLevel()
		fields := log.Fields{"op": op, "id": id}
		if level == log.TraceLevel {
			fields["route"] = routesByID[id]
		}
		log.WithFields(fields).Logf(level, format, args...)
	}

	inserted := notIn(routesByID, lastRoutesByID)
	for i, id := range inserted {
		logf("inserted", id, "Inserted route %d of %d", i+1, len(inserted))
	}

	deleted := notIn(lastRoutesByID, routesByID)
	for i, id := range deleted {
		logf("deleted", id, "Deleted route %d of %d", i+1, len(deleted))
	}

	updated := valueMismatch(routesByID, lastRoutesByID)
	for i, id := range updated {
		logf("updated", id, "Updated route %d of %d", i+1, len(updated))
	}
}

func notIn(a, b map[string]string) []string {
	var ids []string
	for id := range a {
		if _, ok := b[id]; !ok {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

func valueMismatch(a, b map[string]string) []string {
	var ids []string
	for id, va := range a {
		if vb, ok := b[id]; ok && va != vb {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}
