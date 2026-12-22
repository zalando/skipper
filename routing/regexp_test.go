package routing_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/filters/builtin"
	"github.com/zalando/skipper/logging/loggingtest"
	"github.com/zalando/skipper/predicates"
	"github.com/zalando/skipper/predicates/cookie"
	"github.com/zalando/skipper/predicates/path"
	"github.com/zalando/skipper/predicates/query"
	"github.com/zalando/skipper/proxy/proxytest"
	"github.com/zalando/skipper/routing"
	"github.com/zalando/skipper/routing/pathgen"
	"github.com/zalando/skipper/routing/testdataclient"
)

const (
	hostRegexpRate   = 0.66
	pathRegexpRate   = 0.66
	totalHosts       = 15
	totalPathRegexps = 15
)

func hostRegexp(pg *pathgen.PathGenerator) string {
	firstTags := pg.Strs(2, 4, 1, 9)
	domain := pg.Str(6, 24)
	tlds := pg.Strs(3, 18, 2, 4)
	return fmt.Sprintf(
		"(%s)[.]%s[.](%s)",
		strings.Join(firstTags, "|"),
		domain,
		strings.Join(tlds, "|"),
	)
}

func pathRegexp(pg *pathgen.PathGenerator) string {
	contained := pg.Str(3, 9)
	extension := pg.Str(2, 4)
	return fmt.Sprintf(".*%s.*[.]%s", contained, extension)
}

func benchmarkRegexp(b *testing.B, routesCount, concurrency int) {
	pg := pathgen.New(pathgen.PathGeneratorOptions{RandSeed: 42})

	hosts := make([]string, 0, totalHosts)
	for i := 0; i < totalHosts; i++ {
		hosts = append(hosts, hostRegexp(pg))
	}

	pathRegexps := make([]string, 0, totalPathRegexps)
	for i := 0; i < totalPathRegexps; i++ {
		pathRegexps = append(pathRegexps, pathRegexp(pg))
	}

	paths := make([]string, 0, routesCount)
	for i := 0; i < routesCount; i++ {
		paths = append(paths, pg.Next())
	}

	routes := make([]*eskip.Route, 0, routesCount)
	for i := 0; i < routesCount; i++ {
		r := &eskip.Route{
			Id: fmt.Sprintf("route%d", i),
			Filters: []*eskip.Filter{{
				Name: "status",
				Args: []any{200},
			}},
			BackendType: eskip.ShuntBackend,
		}

		if pg.Rnd.Float64() < pathRegexpRate {
			r.PathRegexps = append(
				r.PathRegexps,
				pathRegexps[pg.Rnd.IntN(len(pathRegexps))],
			)
		} else {
			r.Predicates = append(r.Predicates, &eskip.Predicate{
				Name: "Path",
				Args: []any{
					paths[pg.Rnd.IntN(len(paths))],
				},
			})
		}

		if pg.Rnd.Float64() < hostRegexpRate {
			r.HostRegexps = append(
				r.HostRegexps,
				hosts[pg.Rnd.IntN(len(hosts))],
			)
		}
	}

	fr := builtin.MakeRegistry()
	p := proxytest.New(fr, routes...)
	p.Log.Mute()
	defer p.Close()

	b.ResetTimer()
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			for j := 0; j < b.N/concurrency; j++ {
				if b.Failed() {
					wg.Done()
					return
				}

				rsp, err := http.Get(p.URL + paths[pg.Rnd.IntN(len(paths))])
				if err != nil {
					b.Error(err)
					wg.Done()
					return
				}

				rsp.Body.Close()
			}

			wg.Done()
		}()
	}

	wg.Wait()
}

func BenchmarkRegexp(b *testing.B) {
	for routesCount := 1; routesCount <= 1000000; routesCount *= 100 {
		for concurrency := 1; concurrency <= 256; concurrency <<= 4 {
			b.Run(fmt.Sprintf("%d %d", routesCount, concurrency), func(b *testing.B) {
				benchmarkRegexp(b, routesCount, concurrency)
			})
		}
	}
}

func buildConcurrentRegexpBenchmarkFixtures(n int) ([]*eskip.Route, []*http.Request) {
	defs := make([]*eskip.Route, n)
	reqs := make([]*http.Request, n)

	for i := range n {
		group := i % 50
		defs[i] = &eskip.Route{
			Id:          fmt.Sprintf("r%d", i),
			HostRegexps: []string{fmt.Sprintf("^(site%d[.]example[.]org[.]?(:[0-9]+)?)$", i)},
			PathRegexps: []string{`^/service/[0-9]+/v[12]/items/[a-z0-9-]+$`},
			HeaderRegexps: map[string][]string{
				"X-Client-Id": {`^client-[a-z0-9]+$`},
			},
			Predicates: []*eskip.Predicate{
				{Name: predicates.PathSubtreeName, Args: []any{fmt.Sprintf("/service/%d", group)}},
				{Name: predicates.QueryParamName, Args: []any{"env", `^(prod|staging)$`}},
				{Name: predicates.CookieName, Args: []any{"session", `^[a-z0-9]{8,32}$`}},
				{Name: predicates.UrlPathRegexpName, Args: []any{`^/service/[0-9]+/v[12]/`}},
			},
			BackendType: eskip.ShuntBackend,
		}

		req := httptest.NewRequest(
			http.MethodGet,
			fmt.Sprintf("http://site%d.example.org/service/%d/v1/items/abc-123?env=prod", i, group),
			nil,
		)
		req.Header.Set("X-Client-Id", "client-abc123")
		req.Header.Set("Cookie", "session=abcdef123456")
		reqs[i] = req
	}

	return defs, reqs
}

func BenchmarkConcurrentRouteLookup(b *testing.B) {
	const routeCount = 1000
	defs, reqs := buildConcurrentRegexpBenchmarkFixtures(routeCount)
	specs := []routing.PredicateSpec{
		query.New(),
		cookie.New(),
		path.NewUrlPathRegexp(),
	}

	newRouting := func(b *testing.B) (*routing.Routing, *testdataclient.Client) {
		b.Helper()
		tl := loggingtest.New()
		tl.Mute()
		b.Cleanup(tl.Close)
		dc := testdataclient.New(defs)
		rt := routing.New(routing.Options{
			FilterRegistry:  make(filters.Registry),
			DataClients:     []routing.DataClient{dc},
			Predicates:      specs,
			Log:             tl,
			SuppressLogs:    true,
			SignalFirstLoad: true,
		})
		<-rt.FirstLoad()

		for i, req := range reqs {
			r, _ := rt.Route(req)
			if r == nil || r.Id != defs[i].Id {
				b.Fatalf("route %d: got %v, want %s", i, r, defs[i].Id)
			}
		}

		return rt, dc
	}

	b.Run("LookupParallel", func(b *testing.B) {
		rt, dc := newRouting(b)
		b.Cleanup(func() {
			rt.Close()
			dc.Close()
		})

		var workerID atomic.Int64
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			i := int(workerID.Add(1)-1) % len(reqs)
			for pb.Next() {
				r, _ := rt.Route(reqs[i])
				if r == nil {
					b.Errorf("no route matched for %s", reqs[i].URL)
					return
				}
				i++
				if i == len(reqs) {
					i = 0
				}
			}
		})
	})

	b.Run("LookupParallelWithRebuild", func(b *testing.B) {
		rt, dc := newRouting(b)
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					return
				case <-ticker.C:
					dc.Update([]*eskip.Route{defs[0]}, nil)
				}
			}
		}()

		var workerID atomic.Int64
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			i := int(workerID.Add(1)-1) % len(reqs)
			for pb.Next() {
				r, _ := rt.Route(reqs[i])
				if r == nil {
					b.Errorf("no route matched for %s", reqs[i].URL)
					return
				}
				i++
				if i == len(reqs) {
					i = 0
				}
			}
		})
		b.StopTimer()

		close(stop)
		wg.Wait()
		rt.Close()
		dc.Close()
	})

	b.Run("Rebuild", func(b *testing.B) {
		o := &routing.Options{
			FilterRegistry: make(filters.Registry),
			Predicates:     specs,
		}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if _, err := routing.NewRoutesMatcher(o, defs); err != nil {
				b.Fatal(err)
			}
		}
	})
}
