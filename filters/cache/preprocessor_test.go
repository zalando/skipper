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

	for _, tt := range []struct {
		name string
		in   []*eskip.Filter
		want []string
	}{
		{
			name: "no filters",
			in:   nil,
			want: []string{},
		},
		{
			name: "no cache filter",
			in:   []*eskip.Filter{f("a"), f("b")},
			want: []string{"a()", "b()"},
		},
		{
			name: "cache only filter",
			in:   []*eskip.Filter{c("x")},
			want: []string{`cache("x")`},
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
		{
			name: "duplicate cache already at the end keeps the last one",
			in:   []*eskip.Filter{c("first"), f("a"), c("last")},
			want: []string{"a()", `cache("last")`},
		},
	} {
		for _, backend := range []struct {
			name string
			set  func(*eskip.Route)
		}{
			{"network", func(r *eskip.Route) { r.Backend = "http://backend.example" }},
			{"shunt", func(r *eskip.Route) { r.BackendType = eskip.ShuntBackend }},
			{"loopback", func(r *eskip.Route) { r.BackendType = eskip.LoopBackend }},
			{"dynamic", func(r *eskip.Route) { r.BackendType = eskip.DynamicBackend }},
		} {
			t.Run(tt.name+"/"+backend.name, func(t *testing.T) {
				route := &eskip.Route{Id: "r", Filters: slices.Clone(tt.in)}
				backend.set(route)
				before := filterNames(route.Filters)
				wantType, wantBackend := route.BackendType, route.Backend

				out := newPreProcessor(t).Do([]*eskip.Route{route})

				if len(out) != 1 {
					t.Fatalf("got %d routes, want 1", len(out))
				}
				if got := filterNames(out[0].Filters); !slices.Equal(got, tt.want) {
					t.Errorf("filters = %v, want %v", got, tt.want)
				}
				if out[0].Id != "r" || out[0].BackendType != wantType || out[0].Backend != wantBackend {
					t.Errorf("route identity or backend changed: %v", out[0])
				}
				if got := filterNames(route.Filters); !slices.Equal(got, before) {
					t.Errorf("input route was mutated: %v, want %v", got, before)
				}

				again := newPreProcessor(t).Do(out)
				if got := filterNames(again[0].Filters); !slices.Equal(got, tt.want) {
					t.Errorf("second Do changed filters to %v, want %v", got, tt.want)
				}
			})
		}
	}
}

func TestPreProcessor_ManyRoutes(t *testing.T) {
	cacheFilter := &eskip.Filter{Name: filters.CacheName}
	other := &eskip.Filter{Name: "a"}
	routes := []*eskip.Route{
		{Id: "with-cache", Filters: []*eskip.Filter{cacheFilter, other}},
		{Id: "without-cache", Filters: []*eskip.Filter{other}},
	}

	out := newPreProcessor(t).Do(routes)

	if len(out) != 2 {
		t.Fatalf("got %d routes, want 2", len(out))
	}
	if got, want := filterNames(out[0].Filters), []string{"a()", "cache()"}; !slices.Equal(got, want) {
		t.Errorf("with-cache filters = %v, want %v", got, want)
	}
	if got, want := filterNames(out[1].Filters), []string{"a()"}; !slices.Equal(got, want) {
		t.Errorf("without-cache filters = %v, want %v", got, want)
	}
}
