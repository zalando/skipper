package cache

import (
	"slices"
	"testing"

	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/routing"
)

func filterNames(fs []*eskip.Filter) []string {
	names := make([]string, len(fs))
	for i, f := range fs {
		names[i] = f.String()
	}
	return names
}

func newPreProcessor(t *testing.T) routing.PreProcessor {
	t.Helper()
	spec := NewCacheFilter(Options{MaxBytes: 1 << 20})
	t.Cleanup(func() { spec.(*cacheSpec).Close() })
	return spec.(*cacheSpec).PreProcessor()
}

func TestPreProcessor_MoveCacheLast(t *testing.T) {
	c := func(arg string) *eskip.Filter { return &eskip.Filter{Name: filters.CacheName, Args: []any{arg}} }
	f := func(name string) *eskip.Filter { return &eskip.Filter{Name: name} }

	pp := newPreProcessor(t)

	for _, tt := range []struct {
		name string
		in   []*eskip.Filter
		want []string
	}{
		{
			name: "no filters",
			want: []string{},
		},
		{
			name: "no cache filter",
			in:   []*eskip.Filter{f("a"), f("b")},
			want: []string{"a()", "b()"},
		},
		{
			name: "cache already last",
			in:   []*eskip.Filter{f("a"), f("b"), c("x")},
			want: []string{"a()", "b()", `cache("x")`},
		},
		{
			name: "cache first",
			in:   []*eskip.Filter{c("x"), f("a"), f("b")},
			want: []string{"a()", "b()", `cache("x")`},
		},
		{
			name: "cache in the middle keeps the order of the others",
			in:   []*eskip.Filter{f("a"), c("x"), f("b"), f("c")},
			want: []string{"a()", "b()", "c()", `cache("x")`},
		},
		{
			name: "duplicate cache keeps the last one",
			in:   []*eskip.Filter{c("first"), f("a"), c("last"), f("b")},
			want: []string{"a()", "b()", `cache("last")`},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			route := &eskip.Route{Id: "r", Filters: slices.Clone(tt.in)}
			before := filterNames(route.Filters)

			out := pp.Do([]*eskip.Route{route})

			if len(out) != 1 {
				t.Fatalf("got %d routes, want 1", len(out))
			}
			if got := filterNames(out[0].Filters); !slices.Equal(got, tt.want) {
				t.Errorf("filters = %v, want %v", got, tt.want)
			}
			if got := filterNames(route.Filters); !slices.Equal(got, before) {
				t.Errorf("input route was mutated: %v, want %v", got, before)
			}

			again := pp.Do(out)
			if got := filterNames(again[0].Filters); !slices.Equal(got, tt.want) {
				t.Errorf("second Do changed filters to %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPreProcessor_PreservesRoutesAndBackends(t *testing.T) {
	newRoute := func(id string, set func(*eskip.Route)) *eskip.Route {
		r := &eskip.Route{
			Id:      id,
			Path:    "/" + id,
			Filters: []*eskip.Filter{{Name: filters.CacheName}, {Name: "a"}},
		}
		set(r)
		return r
	}
	routes := []*eskip.Route{
		newRoute("network", func(r *eskip.Route) { r.Backend = "http://backend.example" }),
		newRoute("shunt", func(r *eskip.Route) { r.BackendType = eskip.ShuntBackend }),
		newRoute("loopback", func(r *eskip.Route) { r.BackendType = eskip.LoopBackend }),
		newRoute("dynamic", func(r *eskip.Route) { r.BackendType = eskip.DynamicBackend }),
	}
	want := make([]*eskip.Route, len(routes))
	for i, r := range routes {
		want[i] = r.Copy()
	}

	out := newPreProcessor(t).Do(routes)

	if len(out) != len(want) {
		t.Fatalf("got %d routes, want %d", len(out), len(want))
	}
	for i, r := range out {
		if r.Id != want[i].Id || r.Path != want[i].Path || r.Backend != want[i].Backend || r.BackendType != want[i].BackendType {
			t.Errorf("route %s: identity, predicates or backend changed: %v", want[i].Id, r)
		}
		if got, wantNames := filterNames(r.Filters), []string{"a()", "cache()"}; !slices.Equal(got, wantNames) {
			t.Errorf("route %s: filters = %v, want %v", want[i].Id, got, wantNames)
		}
	}
}
