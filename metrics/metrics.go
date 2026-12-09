package metrics

import (
	"log"
	"net/http"
	"net/http/pprof"
	"runtime"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
)

const (
	defaultMetricsPath = "/metrics"
)

// Kind is the type that a metrics expose backend can be.
type Kind int

const (
	UnknownKind  Kind = 0
	CodaHaleKind Kind = 1 << iota
	PrometheusKind
	OTelKind
	AllKind = CodaHaleKind | PrometheusKind | OTelKind
)

// Metrics is the generic interface that all the required backends
// should implement to be a skipper metrics compatible backend.
type Metrics interface {
	// Implements the `filter.Metrics` interface.
	MeasureSince(key string, start time.Time)
	IncCounter(key string)
	IncCounterBy(key string, value int64)
	IncFloatCounterBy(key string, value float64)
	// Additional methods
	MeasureRouteLookup(start time.Time)
	MeasureFilterCreate(filterName string, start time.Time)
	MeasureFilterRequest(filterName string, start time.Time)
	MeasureAllFiltersRequest(routeId string, start time.Time)
	MeasureBackendRequestHeader(host string, size int)
	MeasureBackend(routeId string, start time.Time)
	MeasureBackendHost(routeBackendHost string, start time.Time)
	MeasureBackendZone(zone string, start time.Time)
	MeasureFilterResponse(filterName string, start time.Time)
	MeasureAllFiltersResponse(routeId string, start time.Time)
	MeasureResponse(code int, method string, routeId string, start time.Time)
	MeasureResponseSize(host string, size int64)
	MeasureProxy(requestDuration, responseDuration time.Duration)
	MeasureServe(routeId, host, method string, code int, start time.Time)
	IncRoutingFailures()
	IncErrorsBackend(routeId string)
	MeasureBackend5xx(t time.Time)
	IncErrorsStreaming(routeId string)
	RegisterHandler(path string, handler *http.ServeMux)
	UpdateGauge(key string, value float64)
	SetInvalidRoute(routeId, reason string)
	Close()
	String() string
}

// PrometheusMetrics is an optional interface that a Metrics flavour can implement.
// This can only credibly be implemented with Prometheus as a backend and can also be removed if Prometheus
// is the only supported backend and Codahale support is dropped
type PrometheusMetrics interface {
	Metrics
	ScopedPrometheusRegisterer(subsystem string) prometheus.Registerer
}

// Options for initializing metrics collection.
type Options struct {
	// the metrics exposing format.
	Format Kind

	// Common prefix for the keys of the different
	// collected metrics.
	Prefix string

	// If set, garbage collector metrics are collected
	// in addition to the http traffic metrics.
	EnableDebugGcMetrics bool

	// If set, Go runtime metrics are collected in
	// addition to the http traffic metrics.
	EnableRuntimeMetrics bool

	// If set, detailed total response time metrics will be collected
	// for each route, additionally grouped by status and method.
	EnableServeRouteMetrics bool

	// If set, a counter for each route is generated, additionally
	// grouped by status and method. It differs from the automatically
	// generated counter from `EnableServeRouteMetrics` because it will
	// always contain the status and method labels, independently of the
	// `EnableServeMethodMetric` and `EnableServeStatusCodeMetric`
	// flags.
	EnableServeRouteCounter bool

	// If set, detailed total response time metrics will be collected
	// for each host, additionally grouped by status and method.
	EnableServeHostMetrics bool

	// If set, a counter for each host is generated, additionally
	// grouped by status and method. It differs from the automatically
	// generated counter from `EnableServeHostMetrics` because it will
	// always contain the status and method labels, independently of the
	// `EnableServeMethodMetric` and `EnableServeStatusCodeMetric` flags.
	EnableServeHostCounter bool

	// If set, the detailed total response time metrics will contain the
	// HTTP method as a domain of the metric. It affects both route and
	// host split metrics.
	EnableServeMethodMetric bool

	// If set, the detailed total response time metrics will contain the
	// HTTP Response status code as a domain of the metric. It affects
	// both route and host split metrics.
	EnableServeStatusCodeMetric bool

	// If set, the total request handling time taken by skipper will be
	// collected. It measures the duration taken by skipper to process
	// the request, from the start excluding the filters processing and
	// until the backend round trip is started.
	EnableProxyRequestMetrics bool

	// If set, the total response handling time take by skipper will be
	// collected. It measures the duration taken by skipper to process the
	// response, from after the backend round trip is finished, excluding
	// the filters processing and until before the response is served.
	EnableProxyResponseMetrics bool

	// If set, detailed response time metrics will be collected
	// for each backend host
	EnableBackendHostMetrics bool

	// If set, backend response time metrics are collected per availability
	// zone of the destination endpoint.
	EnableBackendZoneMetrics bool

	// EnableAllFiltersMetrics enables collecting combined filter
	// metrics per each route. Without the DisableCompatibilityDefaults,
	// it is enabled by default.
	EnableAllFiltersMetrics bool

	// EnableCombinedResponseMetrics enables collecting response time
	// metrics combined for every route.
	EnableCombinedResponseMetrics bool

	// EnableRouteResponseMetrics enables collecting response time
	// metrics per each route. Without the DisableCompatibilityDefaults,
	// it is enabled by default.
	EnableRouteResponseMetrics bool

	// EnableRouteBackendErrorsCounters enables counters for backend
	// errors per each route. Without the DisableCompatibilityDefaults,
	// it is enabled by default.
	EnableRouteBackendErrorsCounters bool

	// EnableRouteStreamingErrorsCounters enables counters for streaming
	// errors per each route. Without the DisableCompatibilityDefaults,
	// it is enabled by default.
	EnableRouteStreamingErrorsCounters bool

	// EnableRouteBackendMetrics enables backend response time metrics
	// per each route. Without the DisableCompatibilityDefaults, it is
	// enabled by default.
	EnableRouteBackendMetrics bool

	// UseExpDecaySample, when set, makes the histograms use an exponentially
	// decaying sample instead of the default uniform one.
	UseExpDecaySample bool

	// HistogramBuckets defines buckets into which the observations are counted for
	// histogram metrics.
	HistogramBuckets []float64

	// ResponseSizeBuckets defines buckets into which the observations are counted for
	// response in bytes metrics.
	ResponseSizeBuckets []float64

	// RequestSizeBuckets defines buckets into which the observations are counted for
	// request header in bytes metrics.
	RequestSizeBuckets []float64

	// The following options, for backwards compatibility, are true
	// by default: EnableAllFiltersMetrics, EnableRouteResponseMetrics,
	// EnableRouteBackendErrorsCounters, EnableRouteStreamingErrorsCounters,
	// EnableRouteBackendMetrics. With this compatibility flag, the default
	// for these options can be set to false.
	DisableCompatibilityDefaults bool

	// EnableProfile exposes profiling information on /pprof of the
	// metrics listener.
	EnableProfile bool

	// BlockProfileRate calls runtime.SetBlockProfileRate(BlockProfileRate) if != 0 (<0 will disable) and profiling is enabled
	BlockProfileRate int

	// MutexProfileFraction calls runtime.SetMutexProfileFraction(MutexProfileFraction) if != 0 (<0 will disable) and profiling is enabled
	MutexProfileFraction int

	// MemProfileRate sets `runtime.MemProfileRate=MemProfileRate` if != 0 (<0 will disable) and profiling is enabled
	MemProfileRate int

	// An instance of a Prometheus registry. It allows registering and serving custom metrics when skipper is used as a
	// library.
	// A new registry is created if this option is nil.
	PrometheusRegistry *prometheus.Registry

	// EnablePrometheusStartLabel adds start label to each prometheus counter with the value of counter creation
	// timestamp as unix nanoseconds.
	EnablePrometheusStartLabel bool

	// DisableCompression defaults to enable compression on the metrics endpoint, can be disabled if set to true
	DisableCompression bool

	// EnablePrometheusNativeHistograms enables Prometheus native (sparse) histograms
	// in addition to classic bucketed histograms.
	EnablePrometheusNativeHistograms bool

	// PrometheusNativeHistogramBucketFactor controls the resolution of native
	// histograms. Must be > 1. Defaults to 1.1 when native histograms are enabled.
	PrometheusNativeHistogramBucketFactor float64

	// EnableOTelExponentialHistograms exports all duration histograms of the
	// OTel backend additionally as base-2 exponential histograms, named with
	// OTelExponentialHistogramSuffix.
	EnableOTelExponentialHistograms bool

	// OTelExponentialHistogramOptions tunes the exponential histograms of the
	// OTel backend. The zero value selects the defaults.
	OTelExponentialHistogramOptions OTelExponentialHistogramOptions
}

var (
	Default Metrics
	Void    Metrics
)

func init() {
	Void = NewVoid()
	Default = Void
}

// NewDefaultHandler returns a default metrics handler.
func NewDefaultHandler(o Options) http.Handler {
	m := NewMetrics(o)
	return NewHandler(o, m)
}

// NewMetrics creates a metrics collector instance based on the Format option.
func NewMetrics(o Options) Metrics {
	var m Metrics

	switch o.Format {
	case AllKind:
		o.Format &^= AllKind
		m = NewAll(o)
	case PrometheusKind:
		o.Format &^= PrometheusKind
		m = NewPrometheus(o)
	case OTelKind:
		o.Format &^= OTelKind
		var err error
		m, err = NewOTel(o)
		if err != nil {
			log.Fatalf("Failed to create OTel metrics provider: %v", err)
		}
	case CodaHaleKind:
		m = NewCodaHale(o)
		return m

	default:
		if o.Format <= 0 {
			m = NewCodaHale(o)
			return m
		}

		a := &All{}
		providers := make([]Metrics, 0)
		for o.Format > 0 {
			switch {
			case o.Format&OTelKind != 0:
				o.Format &^= OTelKind
				otel, err := NewOTel(o)
				if err != nil {
					logrus.Errorf("Failed to crete otel: %v", err)
				} else {
					a.otel = otel
					providers = append(providers, otel)
				}

			case o.Format&PrometheusKind != 0:
				o.Format &^= PrometheusKind
				a.prometheus = NewPrometheus(o)
				providers = append(providers, a.prometheus)
			case o.Format&CodaHaleKind != 0:
				o.Format &^= CodaHaleKind
				a.codaHale = NewCodaHale(o)
				providers = append(providers, a.codaHale)
			default:
				log.Fatalf("Failed to find metrics format: %v", o.Format)
			}
		}
		a.providers = providers
		m = a
	}

	return m
}

// NewHandler returns a collection of metrics handlers.
func NewHandler(o Options, m Metrics) http.Handler {
	mux := http.NewServeMux()
	if o.EnableProfile {
		mux.Handle("/debug/pprof/", http.HandlerFunc(pprof.Index))
		mux.Handle("/debug/pprof/cmdline", http.HandlerFunc(pprof.Cmdline))
		mux.Handle("/debug/pprof/profile", http.HandlerFunc(pprof.Profile))
		mux.Handle("/debug/pprof/symbol", http.HandlerFunc(pprof.Symbol))
		mux.Handle("/debug/pprof/trace", http.HandlerFunc(pprof.Trace))

		switch n := o.BlockProfileRate; {
		case n > 0:
			runtime.SetBlockProfileRate(o.BlockProfileRate)
		case n < 0:
			runtime.SetBlockProfileRate(0)
		default:
			// 0 keeps default
		}

		switch n := o.MutexProfileFraction; {
		case n > 0:
			runtime.SetMutexProfileFraction(o.MutexProfileFraction)
		case n < 0:
			runtime.SetMutexProfileFraction(0)
		default:
			// 0 keeps default
		}

		switch n := o.MemProfileRate; {
		case n > 0:
			runtime.MemProfileRate = o.MemProfileRate
		case n < 0:
			runtime.MemProfileRate = 0
		default:
			// 0 keeps default
		}
	}

	// Root path should return 404.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	Default = m

	m.RegisterHandler(defaultMetricsPath, mux)
	m.RegisterHandler(defaultMetricsPath+"/", mux)

	return mux
}
