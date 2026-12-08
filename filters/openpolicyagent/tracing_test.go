package openpolicyagent

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/open-policy-agent/opa/v1/config"
	"github.com/open-policy-agent/opa/v1/plugins"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	"github.com/zalando/skipper/otel/oteltest"
	"github.com/zalando/skipper/proxy"
)

type MockTransport struct {
	resp *http.Response
	err  error
}

func (t *MockTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return t.resp, t.err
}

func TestTracingFactory(t *testing.T) {
	tracer := oteltest.NewTracer()
	defer tracer.Shutdown(context.Background())

	testCases := []struct {
		name       string
		req        *http.Request
		tracer     trace.Tracer
		parentSpan string
		resp       *http.Response
		resperr    error
	}{
		{
			name: "Sub-span created with parent span without tracer set",
			req: &http.Request{
				Header: map[string][]string{},
				Method: "GET",
				Host:   "example.com",
				URL:    &url.URL{Path: "/test", Scheme: "http", Host: "example.com"},
			},
			tracer:     nil,
			parentSpan: "open-policy-agent",
			resp:       &http.Response{StatusCode: http.StatusOK},
		},
		{
			name: "Sub-span created with parent span with tracer set",
			req: &http.Request{
				Header: map[string][]string{},
				Method: "GET",
				Host:   "example.com",
				URL:    &url.URL{Path: "/test", Scheme: "http", Host: "example.com"},
			},
			tracer:     tracer,
			parentSpan: "open-policy-agent",
			resp:       &http.Response{StatusCode: http.StatusOK},
		},
		{
			name: "Sub-span created without parent span",
			req: &http.Request{
				Header: map[string][]string{},
				Method: "GET",
				Host:   "example.com",
				URL:    &url.URL{Path: "/test", Scheme: "http", Host: "example.com"},
			},
			tracer: tracer,
			resp:   &http.Response{StatusCode: http.StatusOK},
		},
		{
			name: "Span contains error information",
			req: &http.Request{
				Header: map[string][]string{},
				Method: "GET",
				Host:   "example.com",
				URL:    &url.URL{Path: "/test", Scheme: "http", Host: "example.com"},
			},
			tracer:  tracer,
			resperr: assert.AnError,
		},
		{
			name: "Response has a 4xx response",
			req: &http.Request{
				Header: map[string][]string{},
				Method: "GET",
				Host:   "example.com",
				URL:    &url.URL{Path: "/test", Scheme: "http", Host: "example.com"},
			},
			tracer: tracer,
			resp:   &http.Response{StatusCode: http.StatusUnauthorized},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			f := &tracingFactory{}
			tracer.Reset()

			tr := f.NewTransport(&MockTransport{tc.resp, tc.resperr}, buildTracingOptions(tc.tracer, "bundle", &plugins.Manager{
				ID: "manager-id",
				Config: &config.Config{
					Labels: map[string]string{"label": "value"},
				},
			}))

			var parentSpan trace.Span
			if tc.parentSpan != "" {
				var ctx context.Context
				ctx, parentSpan = tracer.Start(context.Background(), tc.parentSpan)
				tc.req = tc.req.WithContext(ctx)
			}

			resp, err := tr.RoundTrip(tc.req)
			if parentSpan != nil {
				parentSpan.End()
			}

			createdSpan := tracer.FindSpan("open-policy-agent.http")
			require.NotNil(t, createdSpan, "No span was created")

			if tc.resperr == nil {
				assert.NoError(t, err)
				if tc.resp.StatusCode > 399 {
					errVal, ok := oteltest.Attribute(createdSpan, "error")
					assert.True(t, ok && errVal.AsBool(), "Error tag was not set")
				}

				statusVal, ok := oteltest.Attribute(createdSpan, proxy.HTTPStatusCodeTag)
				assert.True(t, ok)
				assert.Equal(t, int64(tc.resp.StatusCode), statusVal.AsInt64(), "http status tag was not set")
			} else {
				errVal, ok := oteltest.Attribute(createdSpan, "error")
				assert.True(t, ok && errVal.AsBool(), "Error tag was not set")
				assert.Equal(t, tc.resperr, err, "Error was not propagated")
			}

			assert.Equal(t, tc.resp, resp, "Response was not propagated")

			attrStr := func(key string) string {
				v, _ := oteltest.Attribute(createdSpan, key)
				return v.AsString()
			}
			assert.Equal(t, tc.req.Method, attrStr("http.method"))
			assert.Equal(t, tc.req.URL.String(), attrStr("http.url"))
			assert.Equal(t, tc.req.Host, attrStr("hostname"))
			assert.Equal(t, tc.req.URL.Path, attrStr("http.path"))
			assert.Equal(t, "skipper", attrStr("component"))
			assert.Equal(t, trace.SpanKindClient, createdSpan.SpanKind)
			assert.Equal(t, "bundle", attrStr("opa.bundle_name"))
			assert.Equal(t, "value", attrStr("opa.label.label"))
		})
	}
}
