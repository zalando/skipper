// Package opaauthorizerequest provides filters that work on the
// request path.
package opaauthorizerequest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime/pprof"
	"time"

	ext_authz_v3_core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"

	"go.opentelemetry.io/otel/attribute"

	"github.com/zalando/skipper/filters"
	"gopkg.in/yaml.v2"

	"github.com/zalando/skipper/filters/openpolicyagent"
	"github.com/zalando/skipper/filters/openpolicyagent/internal/envoy"
)

const responseHeadersKey = "open-policy-agent:decision-response-headers"

type spec struct {
	registry    *openpolicyagent.OpenPolicyAgentRegistry
	name        string
	bodyParsing bool
}

func NewOpaAuthorizeRequestSpec(registry *openpolicyagent.OpenPolicyAgentRegistry) filters.Spec {
	return &spec{
		registry: registry,
		name:     filters.OpaAuthorizeRequestName,
	}
}

func NewOpaAuthorizeRequestWithBodySpec(registry *openpolicyagent.OpenPolicyAgentRegistry) filters.Spec {
	return &spec{
		registry:    registry,
		name:        filters.OpaAuthorizeRequestWithBodyName,
		bodyParsing: true,
	}
}

func (s *spec) Name() string {
	return s.name
}

func (s *spec) CreateFilter(args []any) (filters.Filter, error) {
	var err error

	if len(args) < 1 {
		return nil, filters.ErrInvalidFilterParameters
	}

	if len(args) > 2 {
		return nil, filters.ErrInvalidFilterParameters
	}

	bundleName, ok := args[0].(string)
	if !ok {
		return nil, filters.ErrInvalidFilterParameters
	}

	envoyContextExtensions := map[string]string{}
	if len(args) > 1 {
		_, ok := args[1].(string)
		if !ok {
			return nil, filters.ErrInvalidFilterParameters
		}
		err = yaml.Unmarshal([]byte(args[1].(string)), &envoyContextExtensions)
		if err != nil {
			return nil, err
		}
	}

	// Try to get instance with new non-blocking approach
	opa, err := s.registry.GetOrStartInstance(bundleName)
	if err != nil {
		return nil, fmt.Errorf("open policy agent instance for bundle name '%s' could not be obtained: %w", bundleName, err)
	}

	return &opaAuthorizeRequestFilter{
		opa:                    opa,
		registry:               s.registry,
		envoyContextExtensions: envoyContextExtensions,
		bodyParsing:            s.bodyParsing,
	}, nil
}

type opaAuthorizeRequestFilter struct {
	opa                    *openpolicyagent.OpenPolicyAgentInstance
	registry               *openpolicyagent.OpenPolicyAgentRegistry
	envoyContextExtensions map[string]string
	bodyParsing            bool
}

func (f *opaAuthorizeRequestFilter) Request(fc filters.FilterContext) {
	req := fc.Request()

	parentCtx := req.Context()
	labels := openpolicyagent.BuildLabelSet(f.opa.BundleName(), f.envoyContextExtensions)
	labelCtx := pprof.WithLabels(parentCtx, labels)
	defer pprof.SetGoroutineLabels(parentCtx)
	pprof.SetGoroutineLabels(labelCtx)

	span, ctx := f.opa.StartSpanFromContext(labelCtx)
	defer span.End()

	if !f.opa.Healthy() {
		f.opa.HandleInstanceNotReadyError(fc, span, !f.opa.EnvoyPluginConfig().DryRun)
		return
	}

	var rawBodyBytes []byte
	var bodyTruncated bool
	if f.bodyParsing {
		if req.Header.Get("Content-Encoding") != "" {
			f.opa.HandleEvaluationError(fc, span, nil, fmt.Errorf("body inspection not supported for Content-Encoding: %q", req.Header.Get("Content-Encoding")), !f.opa.EnvoyPluginConfig().DryRun, http.StatusUnsupportedMediaType)
			return
		}

		var body io.ReadCloser
		var err error
		var finalizer func()
		body, rawBodyBytes, bodyTruncated, finalizer, err = f.opa.ExtractHttpBodyOptionally(req)
		defer finalizer()
		if err != nil {
			f.opa.HandleInvalidDecisionError(fc, span, nil, err, !f.opa.EnvoyPluginConfig().DryRun)
			return
		}
		if len(rawBodyBytes) > 0 && !bodyTruncated && !json.Valid(rawBodyBytes) {
			f.opa.HandleEvaluationError(fc, span, nil, fmt.Errorf("body is not valid JSON"), !f.opa.EnvoyPluginConfig().DryRun, http.StatusBadRequest)
			return
		}
		req.Body = body
	}

	authzreq, err := envoy.AdaptToExtAuthRequest(req, f.opa.InstanceConfig().GetEnvoyMetadata(), f.envoyContextExtensions, rawBodyBytes, bodyTruncated)
	if err != nil {
		f.opa.HandleEvaluationError(fc, span, nil, err, !f.opa.EnvoyPluginConfig().DryRun, http.StatusBadRequest)
		return
	}

	start := time.Now()
	result, err := f.opa.Eval(ctx, authzreq)
	fc.Metrics().MeasureSince(f.opa.MetricsKey("eval_time"), start)

	var jsonErr *json.SyntaxError
	if errors.As(err, &jsonErr) {
		pprof.SetGoroutineLabels(pprof.WithLabels(labelCtx, pprof.Labels("opa.decision", "error")))
		f.opa.HandleEvaluationError(fc, span, result, err, !f.opa.EnvoyPluginConfig().DryRun, http.StatusBadRequest)
		return
	}

	if err != nil {
		pprof.SetGoroutineLabels(pprof.WithLabels(labelCtx, pprof.Labels("opa.decision", "error")))
		f.opa.HandleInvalidDecisionError(fc, span, result, err, !f.opa.EnvoyPluginConfig().DryRun)
		return
	}

	if f.opa.EnvoyPluginConfig().DryRun {
		return
	}

	allowed, err := result.IsAllowed()
	if err != nil {
		pprof.SetGoroutineLabels(pprof.WithLabels(labelCtx, pprof.Labels("opa.decision", "error")))
		f.opa.HandleInvalidDecisionError(fc, span, result, err, !f.opa.EnvoyPluginConfig().DryRun)
		return
	}
	span.SetAttributes(attribute.Bool("opa.decision.allowed", allowed))
	if !allowed {
		pprof.SetGoroutineLabels(pprof.WithLabels(labelCtx, pprof.Labels("opa.decision", "deny")))
		fc.Metrics().IncCounter(f.opa.MetricsKey("decision.deny"))
		f.opa.ServeResponse(fc, span, result)
		return
	}

	pprof.SetGoroutineLabels(pprof.WithLabels(labelCtx, pprof.Labels("opa.decision", "allow")))
	fc.Metrics().IncCounter(f.opa.MetricsKey("decision.allow"))

	headersToRemove, err := result.GetRequestHTTPHeadersToRemove()
	if err != nil {
		f.opa.HandleInvalidDecisionError(fc, span, result, err, !f.opa.EnvoyPluginConfig().DryRun)
		return
	}
	removeRequestHeaders(fc, headersToRemove)

	headers, err := result.GetResponseHTTPHeaders()
	if err != nil {
		f.opa.HandleInvalidDecisionError(fc, span, result, err, !f.opa.EnvoyPluginConfig().DryRun)
		return
	}
	addRequestHeaders(fc, headers)

	if responseHeaders, err := result.GetResponseHTTPHeadersToAdd(); err != nil {
		f.opa.HandleInvalidDecisionError(fc, span, result, err, !f.opa.EnvoyPluginConfig().DryRun)
		return
	} else if len(responseHeaders) > 0 {
		fc.StateBag()[responseHeadersKey] = responseHeaders
	}
}

func removeRequestHeaders(fc filters.FilterContext, headersToRemove []string) {
	for _, header := range headersToRemove {
		fc.Request().Header.Del(header)
	}
}

func addRequestHeaders(fc filters.FilterContext, headers http.Header) {
	for key, values := range headers {
		// Delete any client-supplied value first so the policy-set value wins.
		// Keeps the default behavior of
		// https://www.envoyproxy.io/docs/envoy/latest/api-v3/service/auth/v3/external_auth.proto#service-auth-v3-okhttpresponse
		fc.Request().Header.Del(key)
		for _, value := range values {
			fc.Request().Header.Add(key, value)
		}
	}
}
func (f *opaAuthorizeRequestFilter) Response(fc filters.FilterContext) {
	if headers, ok := fc.StateBag()[responseHeadersKey].([]*ext_authz_v3_core.HeaderValueOption); ok {
		addResponseHeaders(fc, headers)
	}
}

func addResponseHeaders(fc filters.FilterContext, headersToAdd []*ext_authz_v3_core.HeaderValueOption) {
	for _, headerToAdd := range headersToAdd {
		header := headerToAdd.GetHeader()
		key := header.GetKey()
		value := header.GetValue()
		switch headerToAdd.GetAppendAction() {
		case ext_authz_v3_core.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
			ext_authz_v3_core.HeaderValueOption_OVERWRITE_IF_EXISTS:
			fc.Response().Header.Del(key)
			fc.Response().Header.Set(key, value)
		default:
			fc.Response().Header.Add(key, value)
		}
	}
}

func (f *opaAuthorizeRequestFilter) OpenPolicyAgent() *openpolicyagent.OpenPolicyAgentInstance {
	return f.opa
}
