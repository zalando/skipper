package routing

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/logging"
	"github.com/zalando/skipper/metrics"
	"github.com/zalando/skipper/routing/testdataclient"
)

func TestRegexpReuseAcrossUpdates(t *testing.T) {
	def := func(host, backend string) *eskip.Route {
		return &eskip.Route{
			Id:            "api",
			HostRegexps:   []string{host},
			PathRegexps:   []string{"^/items$"},
			HeaderRegexps: map[string][]string{"X-Version": {"^v1$"}},
			Backend:       backend,
		}
	}
	initial := def("^api$", "http://one")
	dc := testdataclient.New([]*eskip.Route{initial})
	defer dc.Close()
	tables := make(chan *routeTable)
	quit := make(chan struct{})
	defer close(quit)
	go receiveRouteMatcher(Options{
		DataClients:  []DataClient{dc},
		Log:          &logging.DefaultLog{},
		Metrics:      metrics.Void,
		SuppressLogs: true,
	}, tables, quit)

	receive := func() *routeTable {
		t.Helper()
		select {
		case table := <-tables:
			t.Cleanup(table.close)
			return table
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for routing table")
			return nil
		}
	}
	leaf := func(table *routeTable) *leafMatcher {
		t.Helper()
		leaves := table.m.rootLeaves.leaves
		if len(leaves) != 1 {
			t.Fatalf("expected one root leaf, got %d", len(leaves))
		}
		return leaves[0]
	}
	check := func(table *routeTable, host, backend string) {
		t.Helper()
		req := httptest.NewRequest("GET", "http://"+host+"/items", nil)
		req.Header.Set("X-Version", "v1")
		r, _ := table.m.match(req)
		if r == nil || r.Backend != backend {
			t.Fatalf("expected host %q to match backend %q, got %v", host, backend, r)
		}
	}

	first := receive()
	dc.Update([]*eskip.Route{def("^api$", "http://two")}, nil)
	second := receive()
	check(second, "api", "http://two")
	a, b := leaf(first), leaf(second)
	if a.hostRxs[0] != b.hostRxs[0] {
		t.Error("unchanged host regexp was recompiled")
	}
	if a.pathRxs[0] != b.pathRxs[0] {
		t.Error("unchanged path regexp was recompiled")
	}
	if a.headersRegexp["X-Version"][0] != b.headersRegexp["X-Version"][0] {
		t.Error("unchanged header regexp was recompiled")
	}

	dc.Update([]*eskip.Route{def("^other$", "http://three")}, nil)
	third := receive()
	check(third, "other", "http://three")
	if leaf(third).hostRxs[0] == b.hostRxs[0] {
		t.Error("changed host reused stale regexp")
	}

	dc.Update([]*eskip.Route{initial}, nil)
	returned := leaf(receive())
	if returned.hostRxs[0] == b.hostRxs[0] {
		t.Error("host regexp was reused after an intervening generation without it")
	}
	if returned.pathRxs[0] != leaf(third).pathRxs[0] {
		t.Error("continuously used path regexp was recompiled")
	}

	dc.Update(nil, []string{initial.Id})
	empty := receive()
	if len(empty.validRoutes)+len(empty.invalidRoutes) != 0 {
		t.Fatal("expected an empty table after deletion")
	}
	dc.Update([]*eskip.Route{initial}, nil)
	restored := receive()
	check(restored, "api", "http://one")
	c := leaf(restored)
	if c.hostRxs[0] == returned.hostRxs[0] ||
		c.pathRxs[0] == returned.pathRxs[0] ||
		c.headersRegexp["X-Version"][0] == returned.headersRegexp["X-Version"][0] {
		t.Error("removed regexps survived an empty routing table")
	}

	dc.Update([]*eskip.Route{def("[", "http://invalid")}, nil)
	invalid := receive()
	if len(invalid.validRoutes) != 0 || invalid.invalidRouteErrors[initial.Id] == "" {
		t.Fatal("invalid host regexp did not produce a route error")
	}

	check(first, "api", "http://one")
	check(second, "api", "http://two")
}
