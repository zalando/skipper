package routing_test

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/loadbalancer"
	"github.com/zalando/skipper/logging"
	"github.com/zalando/skipper/metrics"
	"github.com/zalando/skipper/routing"
	"github.com/zalando/skipper/routing/testdataclient"
)

type updateMetrics struct {
	metrics.Metrics
	applied chan struct{}
}

func (m updateMetrics) MeasureSince(key string, _ time.Time) {
	if key == "routes.update_latency" {
		m.applied <- struct{}{}
	}
}

func (m updateMetrics) wait(b *testing.B) {
	select {
	case <-m.applied:
	case <-time.After(10 * time.Second):
		b.Fatal("timed out waiting for routing table replacement")
	}
}

type updateLogger struct{ logging.DefaultLog }

func (*updateLogger) Infof(string, ...any) {}

func BenchmarkRoutingUpdate(b *testing.B) {
	for _, tc := range []struct {
		name                               string
		routes, pathsPerHost, changedHosts int
	}{
		{"Endpoint100", 100, 1, 0},
		{"Endpoint1000", 1000, 1, 0},
		{"Endpoint3000", 3000, 1, 0},
		{"Endpoint10000", 10000, 1, 0},
		{"SharedHosts", 3000, 10, 0},
		{"Replace10Percent", 3000, 1, 300},
		{"ReplaceAll", 3000, 1, 3000},
		{"PathsOnly", 3000, 0, 0},
	} {
		b.Run(tc.name, func(b *testing.B) {
			paths := max(1, tc.pathsPerHost)
			changed := max(1, tc.changedHosts) * paths
			makeRoutes := func(n, generation int) []*eskip.Route {
				defs := make([]*eskip.Route, n)
				for i := range defs {
					path := i
					if tc.pathsPerHost > 0 {
						path = i % paths
					}
					r := &eskip.Route{
						Id:          fmt.Sprintf("site_%d", i),
						Predicates:  []*eskip.Predicate{{Name: "PathSubtree", Args: []any{fmt.Sprintf("/api/%d", path)}}},
						BackendType: eskip.LBBackend,
						LBAlgorithm: "powerOfRandomNChoices",
						LBEndpoints: eskip.NewLBEndpoints([]string{
							"http://10.0.0.1:80", "http://10.0.0.2:80",
							fmt.Sprintf("http://10.%d.%d.%d:80", i/250, i%250, 3+generation),
						}),
					}
					if tc.pathsPerHost > 0 {
						host := i / paths
						if host < tc.changedHosts {
							host += generation * tc.routes
						}
						r.HostRegexps = []string{fmt.Sprintf("^(site%d[.]example[.]org[.]?(:[0-9]+)?)$", host)}
					}
					defs[i] = r
				}
				return defs
			}

			initial := makeRoutes(tc.routes, 0)
			updates := [2][]*eskip.Route{initial[:changed], makeRoutes(changed, 1)}
			dc := testdataclient.New(initial)
			defer dc.Close()
			registry := routing.NewEndpointRegistry(routing.RegistryOptions{})
			defer registry.Close()
			m := updateMetrics{metrics.Void, make(chan struct{}, 1)}
			rt := routing.New(routing.Options{
				DataClients:    []routing.DataClient{dc},
				PostProcessors: []routing.PostProcessor{loadbalancer.NewAlgorithmProvider(), registry},
				PollTimeout:    100 * time.Microsecond,
				Log:            &updateLogger{},
				SuppressLogs:   true,
				Metrics:        m,
			})
			defer rt.Close()
			m.wait(b)

			req := httptest.NewRequest("GET", "http://site0.example.org/api/0/item", nil)
			hosts := [2]string{req.Host, req.Host}
			if tc.changedHosts > 0 {
				hosts[1] = fmt.Sprintf("site%d.example.org", tc.routes)
			}
			endpoints := [2]string{"10.0.0.3:80", "10.0.0.4:80"}
			generation := 0
			b.ReportAllocs()
			for b.Loop() {
				generation = 1 - generation
				dc.Update(updates[generation], nil)
				m.wait(b)
				req.Host = hosts[generation]
				table := rt.Get()
				r, _ := table.Do(req)
				if len(table.ValidRoutes()) != tc.routes || r == nil || r.Id != "site_0" ||
					len(r.LBEndpoints) != 3 || r.LBEndpoints[2].Host != endpoints[generation] {
					b.Fatal("unexpected routing table after update")
				}
			}
		})
	}
}
