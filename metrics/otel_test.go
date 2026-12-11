package metrics

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// Compile-time check that OTel implements Metrics.
var _ Metrics = (*OTel)(nil)

// failOnNthMeter wraps noop.Meter and returns an error on the Nth instrument call.
type failOnNthMeter struct {
	noop.Meter
	failAt  int
	callNum int
}

func (m *failOnNthMeter) next() error {
	m.callNum++
	if m.callNum == m.failAt {
		return errors.New("injected meter error")
	}
	return nil
}

func (m *failOnNthMeter) Float64Histogram(name string, opts ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	if err := m.next(); err != nil {
		return nil, err
	}
	return m.Meter.Float64Histogram(name, opts...)
}

func (m *failOnNthMeter) Int64Counter(name string, opts ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	if err := m.next(); err != nil {
		return nil, err
	}
	return m.Meter.Int64Counter(name, opts...)
}

func (m *failOnNthMeter) Float64Counter(name string, opts ...metric.Float64CounterOption) (metric.Float64Counter, error) {
	if err := m.next(); err != nil {
		return nil, err
	}
	return m.Meter.Float64Counter(name, opts...)
}

func (m *failOnNthMeter) Float64Gauge(name string, opts ...metric.Float64GaugeOption) (metric.Float64Gauge, error) {
	if err := m.next(); err != nil {
		return nil, err
	}
	return m.Meter.Float64Gauge(name, opts...)
}

func newTestOTel(t *testing.T, opts Options) *OTel {
	t.Helper()
	o, err := newOTelWithReader(opts, sdkmetric.NewManualReader())
	if err != nil {
		t.Fatalf("newOTelWithReader: %v", err)
	}
	t.Cleanup(o.Close)
	return o
}

// TestOTelNewOTel exercises the public constructor (no real OTLP endpoint needed —
// the exporter is created successfully even without a configured endpoint).
func TestOTelNewOTel(t *testing.T) {
	o, err := NewOTel(Options{DisableCompatibilityDefaults: true})
	if err != nil {
		t.Fatalf("NewOTel: %v", err)
	}
	o.Close()
}

// TestOTelInstrumentErrors verifies that newOTelWithReaderAndMeter returns an error
// when each individual instrument creation fails, and that it also shuts down
// the provider (exercises the error path in newOTelWithReaderAndMeter itself).
// The instruments are created in this order inside newOTelInstruments:
//  1. Float64Histogram: routeLookupM
//  2. Int64Counter:     routeErrorsM
//  3. Float64Histogram: responseM
//  4. Float64Histogram: responseSizeM
//  5. Float64Histogram: filterCreateM
//  6. Float64Histogram: filterRequestM
//  7. Float64Histogram: filterAllRequestM
//  8. Float64Histogram: filterAllCombinedRequestM
//  9. Float64Histogram: backendRequestHeadersM
//
// 10. Float64Histogram: backendM
// 11. Float64Histogram: backendCombinedM
// 12. Float64Histogram: filterResponseM
// 13. Float64Histogram: filterAllResponseM
// 14. Float64Histogram: filterAllCombinedResponseM
// 15. Float64Histogram: serveRouteM
// 16. Int64Counter:     serveRouteCounterM
// 17. Float64Histogram: serveHostM
// 18. Int64Counter:     serveHostCounterM
// 19. Float64Histogram: proxyTotalM
// 20. Float64Histogram: proxyRequestM
// 21. Float64Histogram: proxyResponseM
// 22. Float64Histogram: backend5xxM
// 23. Int64Counter:     backendErrorsM
// 24. Int64Counter:     proxyStreamingErrorsM
// 25. Float64Histogram: customHistogramM
// 26. Float64Counter:   customCounterM
// 27. Float64Gauge:     customGaugeM
// 28. Float64Gauge:     invalidRouteM
func TestOTelInstrumentErrors(t *testing.T) {
	// 28 instruments total — test each one failing.
	for failAt := 1; failAt <= 28; failAt++ {
		t.Run("", func(t *testing.T) {
			m := &failOnNthMeter{failAt: failAt}
			// Use newOTelWithReaderAndMeter so we also cover the
			// provider.Shutdown error path in that function.
			_, err := newOTelWithReaderAndMeter(Options{DisableCompatibilityDefaults: true}, sdkmetric.NewManualReader(), m)
			if err == nil {
				t.Fatalf("failAt=%d: expected error, got nil", failAt)
			}
		})
	}
}

func TestOTelMeasureSince(t *testing.T) {
	o := newTestOTel(t, Options{})
	o.MeasureSince("custom.key", time.Now().Add(-time.Millisecond))
}

func TestOTelIncCounter(t *testing.T) {
	o := newTestOTel(t, Options{})
	o.IncCounter("req.total")
}

func TestOTelIncCounterBy(t *testing.T) {
	o := newTestOTel(t, Options{})
	o.IncCounterBy("req.bytes", 42)
}

func TestOTelIncFloatCounterBy(t *testing.T) {
	o := newTestOTel(t, Options{})
	o.IncFloatCounterBy("req.cost", 1.5)
}

func TestOTelUpdateGauge(t *testing.T) {
	o := newTestOTel(t, Options{})
	o.UpdateGauge("pool.size", 8)
}

func TestOTelMeasureRouteLookup(t *testing.T) {
	o := newTestOTel(t, Options{})
	o.MeasureRouteLookup(time.Now().Add(-time.Millisecond))
}

func TestOTelMeasureFilterCreate(t *testing.T) {
	o := newTestOTel(t, Options{})
	o.MeasureFilterCreate("rateLimit", time.Now().Add(-time.Millisecond))
}

func TestOTelMeasureFilterRequest(t *testing.T) {
	o := newTestOTel(t, Options{})
	o.MeasureFilterRequest("cors", time.Now().Add(-time.Millisecond))
}

func TestOTelMeasureAllFiltersRequest(t *testing.T) {
	for _, enableAll := range []bool{false, true} {
		o := newTestOTel(t, Options{EnableAllFiltersMetrics: enableAll, DisableCompatibilityDefaults: true})
		o.MeasureAllFiltersRequest("route1", time.Now().Add(-time.Millisecond))
	}
}

func TestOTelMeasureBackendRequestHeader(t *testing.T) {
	o := newTestOTel(t, Options{})
	o.MeasureBackendRequestHeader("example.com:443", 512)
}

func TestOTelMeasureBackend(t *testing.T) {
	for _, enable := range []bool{false, true} {
		o := newTestOTel(t, Options{EnableRouteBackendMetrics: enable, DisableCompatibilityDefaults: true})
		o.MeasureBackend("route1", time.Now().Add(-time.Millisecond))
	}
}

func TestOTelMeasureBackendHost(t *testing.T) {
	for _, enable := range []bool{false, true} {
		o := newTestOTel(t, Options{EnableBackendHostMetrics: enable, DisableCompatibilityDefaults: true})
		o.MeasureBackendHost("10.0.0.1:8080", time.Now().Add(-time.Millisecond))
	}
}

func TestOTelMeasureFilterResponse(t *testing.T) {
	o := newTestOTel(t, Options{})
	o.MeasureFilterResponse("compress", time.Now().Add(-time.Millisecond))
}

func TestOTelMeasureAllFiltersResponse(t *testing.T) {
	for _, enableAll := range []bool{false, true} {
		o := newTestOTel(t, Options{EnableAllFiltersMetrics: enableAll, DisableCompatibilityDefaults: true})
		o.MeasureAllFiltersResponse("route1", time.Now().Add(-time.Millisecond))
	}
}

func TestOTelMeasureResponse(t *testing.T) {
	tests := []struct {
		name string
		opts Options
	}{
		{name: "combined", opts: Options{EnableCombinedResponseMetrics: true, DisableCompatibilityDefaults: true}},
		{name: "route", opts: Options{EnableRouteResponseMetrics: true, DisableCompatibilityDefaults: true}},
		{name: "both", opts: Options{EnableCombinedResponseMetrics: true, EnableRouteResponseMetrics: true, DisableCompatibilityDefaults: true}},
		{name: "neither", opts: Options{DisableCompatibilityDefaults: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := newTestOTel(t, tt.opts)
			o.MeasureResponse(200, "GET", "route1", time.Now().Add(-time.Millisecond))
		})
	}
}

func TestOTelMeasureResponseSize(t *testing.T) {
	o := newTestOTel(t, Options{})
	o.MeasureResponseSize("example.com", 1024)
}

func TestOTelMeasureProxy(t *testing.T) {
	tests := []struct {
		name string
		opts Options
	}{
		{name: "total_only", opts: Options{DisableCompatibilityDefaults: true}},
		{name: "with_request", opts: Options{EnableProxyRequestMetrics: true, DisableCompatibilityDefaults: true}},
		{name: "with_response", opts: Options{EnableProxyResponseMetrics: true, DisableCompatibilityDefaults: true}},
		{name: "all", opts: Options{EnableProxyRequestMetrics: true, EnableProxyResponseMetrics: true, DisableCompatibilityDefaults: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := newTestOTel(t, tt.opts)
			o.MeasureProxy(2*time.Millisecond, 3*time.Millisecond)
		})
	}
}

func TestOTelMeasureServe(t *testing.T) {
	tests := []struct {
		name string
		opts Options
	}{
		{name: "none", opts: Options{DisableCompatibilityDefaults: true}},
		{name: "route_hist", opts: Options{EnableServeRouteMetrics: true, DisableCompatibilityDefaults: true}},
		{name: "host_hist", opts: Options{EnableServeHostMetrics: true, DisableCompatibilityDefaults: true}},
		{name: "route_counter", opts: Options{EnableServeRouteCounter: true, DisableCompatibilityDefaults: true}},
		{name: "host_counter", opts: Options{EnableServeHostCounter: true, DisableCompatibilityDefaults: true}},
		{name: "all_labels", opts: Options{
			EnableServeRouteMetrics:      true,
			EnableServeHostMetrics:       true,
			EnableServeRouteCounter:      true,
			EnableServeHostCounter:       true,
			EnableServeStatusCodeMetric:  true,
			EnableServeMethodMetric:      true,
			DisableCompatibilityDefaults: true,
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := newTestOTel(t, tt.opts)
			o.MeasureServe("route1", "example.com:443", "GET", 200, time.Now().Add(-time.Millisecond))
		})
	}
}

func TestOTelIncRoutingFailures(t *testing.T) {
	o := newTestOTel(t, Options{})
	o.IncRoutingFailures()
}

func TestOTelIncErrorsBackend(t *testing.T) {
	for _, enable := range []bool{false, true} {
		o := newTestOTel(t, Options{EnableRouteBackendErrorsCounters: enable, DisableCompatibilityDefaults: true})
		o.IncErrorsBackend("route1")
	}
}

func TestOTelMeasureBackend5xx(t *testing.T) {
	o := newTestOTel(t, Options{})
	o.MeasureBackend5xx(time.Now().Add(-time.Millisecond))
}

func TestOTelIncErrorsStreaming(t *testing.T) {
	for _, enable := range []bool{false, true} {
		o := newTestOTel(t, Options{EnableRouteStreamingErrorsCounters: enable, DisableCompatibilityDefaults: true})
		o.IncErrorsStreaming("route1")
	}
}

func TestOTelSetInvalidRoute(t *testing.T) {
	o := newTestOTel(t, Options{})
	o.SetInvalidRoute("route-broken", "missing backend")
}

func TestOTelRegisterHandler(t *testing.T) {
	o := newTestOTel(t, Options{})
	mux := http.NewServeMux()
	o.RegisterHandler("/metrics", mux)
	// no handler registered — the mux pattern list stays empty
}

func TestOTelClose(t *testing.T) {
	o, err := newOTelWithReader(Options{}, sdkmetric.NewManualReader())
	if err != nil {
		t.Fatalf("newOTelWithReader: %v", err)
	}
	o.Close()
}

func TestOTelCustomBuckets(t *testing.T) {
	// Exercises the custom-bucket branches in newOTelWithReader and otelHistogramViews.
	opts := Options{
		HistogramBuckets:             []float64{0.001, 0.01, 0.1, 1},
		ResponseSizeBuckets:          []float64{512, 4096, 65536},
		RequestSizeBuckets:           []float64{1024, 8192},
		DisableCompatibilityDefaults: true,
	}
	o := newTestOTel(t, opts)
	o.MeasureRouteLookup(time.Now().Add(-time.Millisecond))
	o.MeasureResponseSize("host", 1024)
	o.MeasureBackendRequestHeader("host", 512)
}

func TestOTelPrefix(t *testing.T) {
	// Exercises the opts.Prefix branch in newOTelWithReader.
	o := newTestOTel(t, Options{Prefix: "myapp.", DisableCompatibilityDefaults: true})
	o.MeasureRouteLookup(time.Now().Add(-time.Millisecond))
}

func TestOTelHistogramViewsEmptyBuckets(t *testing.T) {
	// otelHistogramViews configures the two size views only.
	views := otelHistogramViews("skipper", DefaultResponseSizeBuckets, DefaultRequestSizeBuckets)
	if len(views) != 2 {
		t.Fatalf("expected 2 views (size only), got %d", len(views))
	}
}

func TestOTelSetsGlobalMeterProvider(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	o, err := newOTelWithReader(Options{DisableCompatibilityDefaults: true}, reader)
	if err != nil {
		t.Fatalf("newOTelWithReader: %v", err)
	}
	t.Cleanup(o.Close)

	c, err := otel.GetMeterProvider().Meter("test").Int64Counter("global_test_counter")
	if err != nil {
		t.Fatalf("Int64Counter: %v", err)
	}
	c.Add(t.Context(), 1)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	found := false
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == "global_test_counter" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("expected global_test_counter to be collected by OTel MeterProvider")
	}
}

func collectOTelHistograms(t *testing.T, opts Options, aggregation sdkmetric.Aggregation, lookups ...time.Duration) map[string]metricdata.Aggregation {
	t.Helper()
	opts.DisableCompatibilityDefaults = true
	reader := sdkmetric.NewManualReader(sdkmetric.WithAggregationSelector(func(k sdkmetric.InstrumentKind) sdkmetric.Aggregation {
		if k == sdkmetric.InstrumentKindHistogram {
			return aggregation
		}
		return sdkmetric.DefaultAggregationSelector(k)
	}))
	o, err := newOTelWithReader(opts, reader)
	if err != nil {
		t.Fatalf("newOTelWithReader: %v", err)
	}
	t.Cleanup(o.Close)

	for _, d := range lookups {
		o.MeasureRouteLookup(time.Now().Add(-d))
	}
	o.MeasureResponseSize("host", 1024)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	got := map[string]metricdata.Aggregation{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			got[m.Name] = m.Data
		}
	}
	return got
}

// TestOTelHistogramAggregationFromEnv verifies that
// OTEL_EXPORTER_OTLP_METRICS_DEFAULT_HISTOGRAM_AGGREGATION selects the
// aggregation of the duration histograms. The test reader uses the
// aggregation selection of the real OTLP exporter, so this covers the path
// from the environment variable through the exporter to the instruments,
// without the network push.
//
// For every case it checks that:
//   - all duration and size histograms are exported,
//   - without the variable or with explicit_bucket_histogram, duration
//     histograms use the -histogram-metric-buckets boundaries as before,
//   - with base2_exponential_bucket_histogram, duration histograms are
//     exponential histograms,
//   - size histograms are explicit with their own boundaries in all cases.
func TestOTelHistogramAggregationFromEnv(t *testing.T) {
	durationBuckets := []float64{0.001, 0.01, 0.1, 1}
	opts := Options{
		HistogramBuckets:             durationBuckets,
		ResponseSizeBuckets:          []float64{512, 4096, 65536},
		RequestSizeBuckets:           []float64{1024, 8192},
		DisableCompatibilityDefaults: true,
	}

	for _, tt := range []struct {
		name            string
		env             string
		wantExponential bool
	}{
		{name: "unset"},
		{name: "explicit", env: "explicit_bucket_histogram"},
		{name: "exponential", env: "base2_exponential_bucket_histogram", wantExponential: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.env != "" {
				t.Setenv("OTEL_EXPORTER_OTLP_METRICS_DEFAULT_HISTOGRAM_AGGREGATION", tt.env)
			}
			exporter, err := otlpmetrichttp.New(t.Context())
			if err != nil {
				t.Fatalf("otlpmetrichttp.New: %v", err)
			}
			t.Cleanup(func() { _ = exporter.Shutdown(context.Background()) })

			reader := sdkmetric.NewManualReader(sdkmetric.WithAggregationSelector(exporter.Aggregation))
			o, err := newOTelWithReader(opts, reader)
			if err != nil {
				t.Fatalf("newOTelWithReader: %v", err)
			}
			t.Cleanup(o.Close)

			durations := map[string]metric.Float64Histogram{
				"skipper_route_lookup_duration_seconds":                 o.routeLookupM,
				"skipper_response_duration_seconds":                     o.responseM,
				"skipper_filter_create_duration_seconds":                o.filterCreateM,
				"skipper_filter_request_duration_seconds":               o.filterRequestM,
				"skipper_filter_all_request_duration_seconds":           o.filterAllRequestM,
				"skipper_filter_all_combined_request_duration_seconds":  o.filterAllCombinedRequestM,
				"skipper_backend_duration_seconds":                      o.backendM,
				"skipper_backend_combined_duration_seconds":             o.backendCombinedM,
				"skipper_filter_response_duration_seconds":              o.filterResponseM,
				"skipper_filter_all_response_duration_seconds":          o.filterAllResponseM,
				"skipper_filter_all_combined_response_duration_seconds": o.filterAllCombinedResponseM,
				"skipper_serve_route_duration_seconds":                  o.serveRouteM,
				"skipper_serve_host_duration_seconds":                   o.serveHostM,
				"skipper_proxy_total_duration_seconds":                  o.proxyTotalM,
				"skipper_proxy_request_duration_seconds":                o.proxyRequestM,
				"skipper_proxy_response_duration_seconds":               o.proxyResponseM,
				"skipper_backend_5xx_duration_seconds":                  o.backend5xxM,
				"skipper_custom_duration_seconds":                       o.customHistogramM,
			}
			sizes := map[string]struct {
				h      metric.Float64Histogram
				bounds []float64
			}{
				"skipper_response_size_bytes":          {o.responseSizeM, opts.ResponseSizeBuckets},
				"skipper_backend_request_header_bytes": {o.backendRequestHeadersM, opts.RequestSizeBuckets},
			}
			for _, h := range durations {
				h.Record(t.Context(), 0.005)
			}
			for _, s := range sizes {
				s.h.Record(t.Context(), 1024)
			}

			var rm metricdata.ResourceMetrics
			if err := reader.Collect(t.Context(), &rm); err != nil {
				t.Fatalf("Collect: %v", err)
			}
			got := map[string]metricdata.Aggregation{}
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					got[m.Name] = m.Data
				}
			}

			for name := range durations {
				switch data := got[name].(type) {
				case metricdata.ExponentialHistogram[float64]:
					if !tt.wantExponential {
						t.Errorf("%s: expected explicit histogram, got exponential", name)
					}
				case metricdata.Histogram[float64]:
					if tt.wantExponential {
						t.Errorf("%s: expected exponential histogram, got explicit", name)
					} else if b := data.DataPoints[0].Bounds; !slices.Equal(b, durationBuckets) {
						t.Errorf("%s: expected bounds %v, got %v", name, durationBuckets, b)
					}
				default:
					t.Errorf("%s: expected histogram, got %T", name, got[name])
				}
			}

			for name, s := range sizes {
				data, ok := got[name].(metricdata.Histogram[float64])
				if !ok {
					t.Errorf("%s: expected explicit histogram, got %T", name, got[name])
					continue
				}
				if b := data.DataPoints[0].Bounds; !slices.Equal(b, s.bounds) {
					t.Errorf("%s: expected bounds %v, got %v", name, s.bounds, b)
				}
			}
		})
	}
}

// TestOTelExponentialHistograms verifies the resolution of exponential
// duration histograms with the defaults of the OTel specification.
func TestOTelExponentialHistograms(t *testing.T) {
	defaults := sdkmetric.AggregationBase2ExponentialHistogram{MaxSize: 160, MaxScale: 20}
	for _, tt := range []struct {
		name      string
		opts      Options
		lookups   []time.Duration
		wantScale int32
	}{
		{
			name:      "defaults",
			lookups:   []time.Duration{time.Millisecond},
			wantScale: 20,
		},
		{
			name:      "defaults downscale from 1ms to 10s to scale 3",
			lookups:   []time.Duration{time.Millisecond, 10 * time.Second},
			wantScale: 3,
		},
		{
			name:      "histogram buckets are ignored",
			opts:      Options{HistogramBuckets: []float64{0.001, 0.01, 0.1, 1}},
			lookups:   []time.Duration{time.Millisecond},
			wantScale: 20,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := collectOTelHistograms(t, tt.opts, defaults, tt.lookups...)

			lookup, ok := got["skipper_route_lookup_duration_seconds"].(metricdata.ExponentialHistogram[float64])
			if !ok {
				t.Fatalf("route lookup: expected exponential histogram, got %T", got["skipper_route_lookup_duration_seconds"])
			}
			if s := lookup.DataPoints[0].Scale; s != tt.wantScale {
				t.Errorf("route lookup: expected scale %d, got %d", tt.wantScale, s)
			}

			if _, ok := got["skipper_response_size_bytes"].(metricdata.Histogram[float64]); !ok {
				t.Errorf("response size: expected explicit histogram, got %T", got["skipper_response_size_bytes"])
			}
		})
	}
}
