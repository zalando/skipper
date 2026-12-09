package metrics

import (
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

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
	// otelHistogramViews with empty durationBuckets skips the duration view loop
	// but still appends the two size views.
	views := otelHistogramViews("skipper", nil, DefaultResponseSizeBuckets, DefaultRequestSizeBuckets, nil)
	if len(views) != 2 {
		t.Fatalf("expected 2 views (size only), got %d", len(views))
	}
}

func TestOTelExponentialHistograms(t *testing.T) {
	for _, tt := range []struct {
		name         string
		opts         Options
		extraLookups []time.Duration
		wantScale    int32
		wantBounds   []float64
	}{
		{
			name: "defaults keep sdk default explicit buckets",
			opts: Options{
				EnableOTelExponentialHistograms: true,
			},
			wantScale:  DefaultOTelExponentialHistogramMaxScale,
			wantBounds: []float64{0, 5, 10, 25, 50, 75, 100, 250, 500, 750, 1000, 2500, 5000, 7500, 10000},
		},
		{
			name: "defaults downscale from 1ms to 10s to scale 3",
			opts: Options{
				EnableOTelExponentialHistograms: true,
			},
			extraLookups: []time.Duration{10 * time.Second},
			wantScale:    3,
			wantBounds:   []float64{0, 5, 10, 25, 50, 75, 100, 250, 500, 750, 1000, 2500, 5000, 7500, 10000},
		},
		{
			name: "custom options keep custom explicit buckets",
			opts: Options{
				HistogramBuckets:                []float64{0.001, 0.01, 0.1, 1},
				EnableOTelExponentialHistograms: true,
				OTelExponentialHistogramOptions: OTelExponentialHistogramOptions{MaxSize: 320, MaxScale: 5},
			},
			wantScale:  5,
			wantBounds: []float64{0.001, 0.01, 0.1, 1},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.opts.DisableCompatibilityDefaults = true
			reader := sdkmetric.NewManualReader()
			o, err := newOTelWithReader(tt.opts, reader)
			if err != nil {
				t.Fatalf("newOTelWithReader: %v", err)
			}
			t.Cleanup(o.Close)

			o.MeasureRouteLookup(time.Now().Add(-time.Millisecond))
			for _, d := range tt.extraLookups {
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

			lookup, ok := got["skipper_route_lookup_duration_seconds"+OTelExponentialHistogramSuffix].(metricdata.ExponentialHistogram[float64])
			if !ok {
				t.Fatalf("route lookup: expected exponential histogram, got %T", got["skipper_route_lookup_duration_seconds"+OTelExponentialHistogramSuffix])
			}
			if s := lookup.DataPoints[0].Scale; s != tt.wantScale {
				t.Errorf("route lookup: expected scale %d, got %d", tt.wantScale, s)
			}

			explicit, ok := got["skipper_route_lookup_duration_seconds"].(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("route lookup: expected explicit histogram, got %T", got["skipper_route_lookup_duration_seconds"])
			}
			if b := explicit.DataPoints[0].Bounds; !slices.Equal(b, tt.wantBounds) {
				t.Errorf("route lookup: expected bounds %v, got %v", tt.wantBounds, b)
			}

			if _, ok := got["skipper_response_size_bytes"].(metricdata.Histogram[float64]); !ok {
				t.Errorf("response size: expected explicit histogram, got %T", got["skipper_response_size_bytes"])
			}
			if _, ok := got["skipper_response_size_bytes"+OTelExponentialHistogramSuffix]; ok {
				t.Errorf("response size: unexpected exponential histogram")
			}
		})
	}
}

func TestParseOTelExponentialHistogramOptions(t *testing.T) {
	for _, tt := range []struct {
		name    string
		values  map[string]string
		want    OTelExponentialHistogramOptions
		wantErr bool
	}{
		{
			name:   "defaults",
			values: nil,
			want:   OTelExponentialHistogramOptions{MaxSize: 160, MaxScale: 20},
		},
		{
			name:   "all keys",
			values: map[string]string{"max-size": "320", "max-scale": "-2", "no-min-max": "true"},
			want:   OTelExponentialHistogramOptions{MaxSize: 320, MaxScale: -2, NoMinMax: true},
		},
		{name: "max-size too small", values: map[string]string{"max-size": "1"}, wantErr: true},
		{name: "max-size not a number", values: map[string]string{"max-size": "big"}, wantErr: true},
		{name: "max-scale too large", values: map[string]string{"max-scale": "21"}, wantErr: true},
		{name: "max-scale too small", values: map[string]string{"max-scale": "-11"}, wantErr: true},
		{name: "no-min-max not a bool", values: map[string]string{"no-min-max": "maybe"}, wantErr: true},
		{name: "unknown key", values: map[string]string{"scale": "3"}, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseOTelExponentialHistogramOptions(tt.values)
			if (err != nil) != tt.wantErr {
				t.Fatalf("expected error %v, got %v", tt.wantErr, err)
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("expected %+v, got %+v", tt.want, got)
			}
		})
	}
}
