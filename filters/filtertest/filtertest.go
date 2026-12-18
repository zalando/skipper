/*
Package filtertest implements mock versions of the Filter, Spec and
FilterContext interfaces used during tests.
*/
package filtertest

import (
	"context"
	"net/http"

	"github.com/zalando/skipper/filters"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	log "github.com/sirupsen/logrus"
)

// Filter is a noop filter, used to verify the filter name and the args in the route.
// Implements both the Filter and the Spec interfaces.
type Filter struct {
	FilterName string
	Args       []any
}

// Context is a simple FilterContext implementation.
type Context struct {
	FResponseWriter     http.ResponseWriter
	FOriginalRequest    *http.Request
	FRequest            *http.Request
	FResponse           *http.Response
	FServed             bool
	FServedWithResponse bool
	FParams             map[string]string
	FStateBag           map[string]any
	FBackendUrl         string
	FOutgoingHost       string
	FMetrics            filters.Metrics
	FTracer             trace.Tracer
	FParentSpan         trace.Span
	FRouteId            string
}

func (spec *Filter) Name() string                    { return spec.FilterName }
func (f *Filter) Request(ctx filters.FilterContext)  {}
func (f *Filter) Response(ctx filters.FilterContext) {}

func (fc *Context) ResponseWriter() http.ResponseWriter { return fc.FResponseWriter }
func (fc *Context) Request() *http.Request              { return fc.FRequest }
func (fc *Context) Response() *http.Response            { return fc.FResponse }
func (fc *Context) MarkServed()                         { fc.FServed = true }
func (fc *Context) Served() bool                        { return fc.FServed }
func (fc *Context) PathParam(key string) string         { return fc.FParams[key] }
func (fc *Context) StateBag() map[string]any            { return fc.FStateBag }
func (fc *Context) OriginalRequest() *http.Request      { return fc.FOriginalRequest }
func (fc *Context) OriginalResponse() *http.Response    { return nil }
func (fc *Context) BackendUrl() string                  { return fc.FBackendUrl }
func (fc *Context) OutgoingHost() string                { return fc.FOutgoingHost }
func (fc *Context) SetOutgoingHost(h string)            { fc.FOutgoingHost = h }
func (fc *Context) Metrics() filters.Metrics            { return fc.FMetrics }

// LookupTemplate returns an empty value for custom template placeholders.
func (fc *Context) LookupTemplate(string) string { return "" }

func (fc *Context) ResponseController() *http.ResponseController {
	return http.NewResponseController(fc.FResponseWriter)
}

func (fc *Context) Tracer() trace.Tracer {
	if fc.FTracer != nil {
		return fc.FTracer
	}
	return noop.NewTracerProvider().Tracer("")
}

func (fc *Context) ParentSpan() trace.Span {
	if fc.FParentSpan != nil {
		return fc.FParentSpan
	}
	return trace.SpanFromContext(context.Background())
}

func (fc *Context) Logger() filters.FilterContextLogger {
	return log.StandardLogger()
}

func (fc *Context) Serve(resp *http.Response) {
	fc.FServedWithResponse = true
	fc.FResponse = resp
	fc.FServed = true
}

//lint:ignore ST1016 ignore receiver name, because of type reuse
func (spec *Filter) CreateFilter(config []any) (filters.Filter, error) {
	return &Filter{spec.FilterName, config}, nil
}

func (fc *Context) Loopback() {}

func (fc *Context) LoopbackWithResponse() {}

func (fc *Context) Split() (filters.FilterContext, error) {
	return fc, nil
}

func (fc *Context) RouteId() string { return fc.FRouteId }
