package openpolicyagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pbstruct "google.golang.org/protobuf/types/known/structpb"

	"github.com/open-policy-agent/opa/v1/ast"

	ext_authz_v3_core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	"github.com/open-policy-agent/opa-envoy-plugin/envoyauth"
	opaconf "github.com/open-policy-agent/opa/v1/config"
	"github.com/open-policy-agent/opa/v1/download"
	"github.com/open-policy-agent/opa/v1/logging"
	"github.com/open-policy-agent/opa/v1/plugins"
	"github.com/open-policy-agent/opa/v1/plugins/bundle"
	"github.com/open-policy-agent/opa/v1/plugins/discovery"
	opasdktest "github.com/open-policy-agent/opa/v1/sdk/test"
	"github.com/open-policy-agent/opa/v1/storage/inmem"
	"github.com/opentracing/opentracing-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/filters/filtertest"
	"github.com/zalando/skipper/filters/openpolicyagent/internal/envoy"
	"github.com/zalando/skipper/metrics"
	"github.com/zalando/skipper/metrics/metricstest"
	"github.com/zalando/skipper/routing"
	"github.com/zalando/skipper/tracing/tracingtest"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/prometheus/client_golang/prometheus"
)

type MockOpenPolicyAgentFilter struct {
	opa *OpenPolicyAgentInstance
}

func (f *MockOpenPolicyAgentFilter) OpenPolicyAgent() *OpenPolicyAgentInstance {
	return f.opa
}

func (f *MockOpenPolicyAgentFilter) Request(filters.FilterContext) {}

func (f *MockOpenPolicyAgentFilter) Response(filters.FilterContext) {}

func TestInterpolateTemplate(t *testing.T) {
	os.Setenv("CONTROL_PLANE_TOKEN", "testtoken")

	template := &OpenPolicyAgentInstanceConfig{
		configTemplate: []byte(`
		token: {{.Env.CONTROL_PLANE_TOKEN }}
		bundle: {{ .bundlename }}
		`),
	}

	interpolatedConfig, err := template.interpolateConfigTemplate("helloBundle")

	assert.NoError(t, err)

	assert.Equal(t, `
		token: testtoken
		bundle: helloBundle
		`, string(interpolatedConfig))

}

func TestInterpolateTemplateRejectsInvalidBundleName(t *testing.T) {
	template := &OpenPolicyAgentInstanceConfig{
		configTemplate: []byte(`prefix: "/applications/{{ .bundlename }}"`),
	}

	for _, tc := range []struct {
		bundleName string
		valid      bool
	}{
		{bundleName: "my-app", valid: true},
		{bundleName: "my_app.v2", valid: true},
		{bundleName: "somebundle.tar.gz", valid: true},
		{bundleName: "a8098c1a-f86e-11da-bd1a-00112444be1e", valid: true},
		{bundleName: "", valid: false},
		{bundleName: "a bundle", valid: false},
		{bundleName: "../other-app", valid: false},
		{bundleName: `my-app"`, valid: false},
		{bundleName: "my-app\nservices: {}", valid: false},
		{bundleName: "my-app: x", valid: false},
		{bundleName: "my-app#", valid: false},
	} {
		t.Run(tc.bundleName, func(t *testing.T) {
			_, err := template.interpolateConfigTemplate(tc.bundleName)
			if tc.valid {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestBundleNameConfigInjection(t *testing.T) {
	var requests atomic.Int32
	injected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer injected.Close()

	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("secret"), 0600))

	registry, err := NewOpenPolicyAgentRegistry(
		WithReuseDuration(1*time.Second),
		WithCleanInterval(1*time.Second),
		WithInstanceStartupTimeout(1*time.Second),
		WithOpenPolicyAgentInstanceConfig(WithConfigTemplate([]byte(`services:
  - name: bundle-service
    url: https://opa-bundles.invalid
discovery:
  name: discovery
  prefix: "/applications/{{ .bundlename }}"
`))),
	)
	require.NoError(t, err)
	defer registry.Close()

	bundleName := strings.Join([]string{
		`my-app"`,
		`services:`,
		`  - name: bundle-service`,
		`    url: ` + injected.URL,
		`    credentials:`,
		`      bearer:`,
		`        token_path: ` + tokenFile,
		`x: "`,
	}, "\n")

	_, err = registry.GetOrStartInstance(bundleName)
	assert.ErrorContains(t, err, "invalid bundle name")
	assert.Zero(t, requests.Load(), "injected service must not be called")
}

func TestLoadEnvoyMetadata(t *testing.T) {
	cfg := &OpenPolicyAgentInstanceConfig{}
	_ = WithEnvoyMetadataBytes([]byte(`
	{
		"filter_metadata": {
			"envoy.filters.http.header_to_metadata": {
				"policy_type": "ingress"
			}
		}
	}
	`))(cfg)

	expectedBytes, err := protojson.Marshal(&ext_authz_v3_core.Metadata{
		FilterMetadata: map[string]*pbstruct.Struct{
			"envoy.filters.http.header_to_metadata": {
				Fields: map[string]*pbstruct.Value{
					"policy_type": {
						Kind: &pbstruct.Value_StringValue{StringValue: "ingress"},
					},
				},
			},
		},
	})

	assert.NoError(t, err)

	expected := &ext_authz_v3_core.Metadata{}
	err = protojson.Unmarshal(expectedBytes, expected)
	assert.NoError(t, err)

	assert.Equal(t, expected, cfg.envoyMetadata)
}

func mockControlPlaneWithDiscoveryBundle(discoveryBundle string, opts ...ControlPlaneOption) (*opasdktest.Server, []byte) {
	cfg := &controlPlaneConfig{
		enableStatus: false,
	}
	for _, opt := range opts {
		opt(cfg)
	}

	statusConfig := ""
	if cfg.enableStatus {
		statusConfig = `,"status":{"console":false, "service": "test"}`
	}

	opaControlPlane := opasdktest.MustNewServer(
		opasdktest.MockBundle("/bundles/test", map[string]string{
			"main.rego": `
				package envoy.authz

				default allow = false
			`,
		}),
		opasdktest.MockBundle("/bundles/discovery", map[string]string{
			"data.json": fmt.Sprintf(`{"discovery":{"bundles":{"bundles/test":{"persist":false,"resource":"bundles/test","service":"test"}}%s}}`, statusConfig),
		}),
		opasdktest.MockBundle("/bundles/discovery-with-wrong-bundle", map[string]string{
			"data.json": `
				{"discovery":{"bundles":{"bundles/non-existing-bundle":{"persist":false,"resource":"bundles/non-existing-bundle","service":"test"}}}}
			`,
		}),
		opasdktest.MockBundle("/bundles/discovery-with-parsing-error", map[string]string{
			"data.json": `
				{unparsable : json}
			`,
		}),
	)

	config := fmt.Appendf(nil, `{
		"services": {
			"test": {
				"url": %q,
				"response_header_timeout_seconds": 1
			}
		},
		"labels": {
			"environment": "envValue"
		},
		"discovery": {
			"name": "discovery",
			"resource": %q,
			"service": "test"
		}
	}`, opaControlPlane.URL(), discoveryBundle)

	return opaControlPlane, config
}

type controlPlaneConfig struct {
	enableJwtCaching bool
	enableStatus     bool
}
type ControlPlaneOption func(*controlPlaneConfig)

func WithJwtCaching(enabled bool) ControlPlaneOption {
	return func(cfg *controlPlaneConfig) {
		cfg.enableJwtCaching = enabled
	}
}

func WithStatusPluginEnabled(enabled bool) ControlPlaneOption {
	return func(cfg *controlPlaneConfig) {
		cfg.enableStatus = enabled
	}
}

func mockControlPlaneWithResourceBundle(opts ...ControlPlaneOption) (*opasdktest.Server, []byte) {
	opaControlPlane := opasdktest.MustNewServer(
		opasdktest.MockBundle("/bundles/test", map[string]string{
			"main.rego": `
				package envoy.authz

				default allow = false
			`,
		}),
		opasdktest.MockBundle("/bundles/use_body", map[string]string{
			"main.rego": `
				package envoy.authz

				import rego.v1

				default allow = false

				allow if { input.parsed_body }
			`,
		}),
		opasdktest.MockBundle("/bundles/anotherbundlename", map[string]string{
			"main.rego": `
				package envoy.authz

				default allow = false
			`,
		}),
	)

	cfg := &controlPlaneConfig{
		enableJwtCaching: false,
	}
	for _, opt := range opts {
		opt(cfg)
	}

	jwtCacheConfig := ""
	if cfg.enableJwtCaching {
		jwtCacheConfig = `
			"caching": {
				"inter_query_builtin_value_cache": {
					"named": {
						"io_jwt": {
							"max_num_entries": 5
						}
					}
				}
			},
		`
	}

	statusConfig := ""
	if cfg.enableStatus {
		statusConfig = `
			"status": {
				"console": true
			},
		`
	}

	config := fmt.Appendf(nil, `{
		"services": {
			"test": {
				"url": %q
			}
		},
		"bundles": {
			"test": {
				"resource": "/bundles/{{ .bundlename }}"
			}
		},
		%s
		%s
		"plugins": {
			"envoy_ext_authz_grpc": {
				"path": "envoy/authz/allow",
				"dry-run": false,
				"skip-request-body-parse": false
			}
		}
	}`, opaControlPlane.URL(), jwtCacheConfig, statusConfig)

	return opaControlPlane, config
}

func TestRegistry(t *testing.T) {
	testCases := []opaInstanceStartupTestCase{
		{
			enableCustomControlLoop: true,
			expectedTriggerMode:     plugins.TriggerManual,
			discoveryBundle:         "bundles/discovery",
		},
		{
			enableCustomControlLoop: false,
			expectedTriggerMode:     plugins.DefaultTriggerMode,
			discoveryBundle:         "bundles/discovery",
		},
		{
			enableCustomControlLoop: true,
			expectedTriggerMode:     plugins.TriggerManual,
			resourceBundle:          true,
		},
		{

			enableCustomControlLoop: false,
			expectedTriggerMode:     plugins.DefaultTriggerMode,
			resourceBundle:          true,
		},
	}
	runWithTestCases(t, testCases,
		func(t *testing.T, tc opaInstanceStartupTestCase) {
			t.Parallel()
			d := 50 * time.Millisecond
			var config []byte
			if tc.discoveryBundle != "" {
				_, config = mockControlPlaneWithDiscoveryBundle(tc.discoveryBundle)
			} else if tc.resourceBundle {
				_, config = mockControlPlaneWithResourceBundle()
			}

			registry, err := NewOpenPolicyAgentRegistry(WithReuseDuration(d), WithCleanInterval(d), WithEnableCustomControlLoop(tc.enableCustomControlLoop), WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)))
			assert.NoError(t, err)

			inst1, err := registry.GetOrStartInstance("test")
			assert.NoError(t, err)

			if tc.discoveryBundle != "" {
				assertTriggerMode(t, tc.expectedTriggerMode, inst1.manager.Plugin("discovery"))
			}
			assertTriggerMode(t, tc.expectedTriggerMode, inst1.manager.Plugin("bundle"))

			registry.markUnused(map[*OpenPolicyAgentInstance]struct{}{})

			inst2, err := registry.GetOrStartInstance("test")
			assert.NoError(t, err)
			assert.Equal(t, inst1, inst2, "same instance is reused after release")

			inst3, err := registry.GetOrStartInstance("test")
			assert.NoError(t, err)
			assert.Equal(t, inst2, inst3, "same instance is reused multiple times")

			registry.markUnused(map[*OpenPolicyAgentInstance]struct{}{})

			//Allow clean up
			time.Sleep(3 * d)

			inst_different_bundle, err := registry.GetOrStartInstance("anotherbundlename")
			assert.NoError(t, err)

			inst4, err := registry.GetOrStartInstance("test")
			assert.NoError(t, err)
			assert.NotEqual(t, inst1, inst4, "after cleanup a new instance should be created")

			//Trigger cleanup via post processor
			registry.Do([]*routing.Route{
				{
					Filters: []*routing.RouteFilter{{Filter: &MockOpenPolicyAgentFilter{opa: inst_different_bundle}}},
				},
			})

			// Allow clean up
			time.Sleep(3 * d)

			inst5, err := registry.GetOrStartInstance("test")
			assert.NoError(t, err)
			assert.NotEqual(t, inst4, inst5, "after cleanup a new instance should be created")

			registry.Close()

			_, err = registry.GetOrStartInstance("test")
			assert.Error(t, err, "should not work after close")
		})
}

func assertTriggerMode(t *testing.T, expectedMode plugins.TriggerMode, plgn plugins.Plugin) {
	if discoveryPlugin, ok := plgn.(*discovery.Discovery); ok {
		assert.Equal(t, expectedMode, *discoveryPlugin.TriggerMode())
	}
	if bundlePlugin, ok := plgn.(*bundle.Plugin); ok {
		for _, bundle := range bundlePlugin.Config().Bundles {
			assert.Equal(t, expectedMode, *bundle.Trigger)
		}
	}
}

func TestWithEnableDataPreProcessingOptimization(t *testing.T) {
	tests := []struct {
		name    string
		enabled bool
	}{
		{
			name:    "With pre processing optimization",
			enabled: true,
		},
		{
			name:    "With pre processing optimization disabled",
			enabled: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, config := mockControlPlaneWithResourceBundle()

			registry, err := NewOpenPolicyAgentRegistry(
				WithReuseDuration(1*time.Second),
				WithCleanInterval(1*time.Second),
				WithEnableDataPreProcessingOptimization(tt.enabled),
				WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)),
			)
			assert.NoError(t, err)

			inst1, err := registry.GetOrStartInstance("test")
			assert.NoError(t, err)

			assert.Equal(t, tt.enabled, registry.enableDataPreProcessingOptimization)
			assert.Equal(t, tt.enabled, inst1.registry.enableDataPreProcessingOptimization)
		})
	}
}

func TestWithJwtCacheConfig(t *testing.T) {
	_, config := mockControlPlaneWithResourceBundle(WithJwtCaching(true))

	registry, err := NewOpenPolicyAgentRegistry(
		WithReuseDuration(1*time.Second),
		WithCleanInterval(1*time.Second),
		WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)),
	)
	assert.NoError(t, err)

	inst1, err := registry.newOpenPolicyAgentInstance("test")
	assert.NoError(t, err)

	expectedJSON := []byte(`{
				"inter_query_builtin_value_cache": {
            		"named": {
                		"io_jwt": {
                    		"max_num_entries": 5
                		}
            		}
        		}
    		}`)

	var expected, actual map[string]any
	err = json.Unmarshal(expectedJSON, &expected)
	if err != nil {
		panic(err)
	}
	assert.NoError(t, err, "unmarshal expected caching json")

	err = json.Unmarshal(inst1.manager.Config.Caching, &actual)
	assert.NoError(t, err, "unmarshal actual caching json")

	assert.Equal(t, expected, actual, "caching config should match expected value")

}

func TestOpaEngineStartFailure(t *testing.T) {
	testCases := []opaInstanceStartupTestCase{
		{enableCustomControlLoop: true, expectedError: "Bundle name: bundles/non-existing-bundle, Code: bundle_error, HTTPCode: 404, Message: server replied with Not Found"},
		{enableCustomControlLoop: false, expectedError: "one or more open policy agent plugins failed to start in 1s with error: timed out while starting: context deadline exceeded"},
	}
	runWithTestCases(t, testCases,
		func(t *testing.T, tc opaInstanceStartupTestCase) {
			_, config := mockControlPlaneWithDiscoveryBundle("bundles/discovery-with-wrong-bundle")

			registry, err := NewOpenPolicyAgentRegistry(WithInstanceStartupTimeout(1*time.Second), WithReuseDuration(1*time.Second), WithCleanInterval(1*time.Second), WithEnableCustomControlLoop(tc.enableCustomControlLoop), WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)))
			assert.NoError(t, err)

			engine, err := registry.new(inmem.New(), "test", DefaultMaxRequestBodySize, DefaultRequestBodyBufferSize)
			assert.NoError(t, err)

			ctx, cancel := context.WithTimeout(context.Background(), registry.instanceStartupTimeout)
			defer cancel()

			if tc.enableCustomControlLoop {
				err = engine.startAndTriggerPlugins(ctx)
			} else {
				err = engine.start(ctx, registry.instanceStartupTimeout)
			}

			assert.True(t, engine.closing)
			assert.Contains(t, err.Error(), tc.expectedError)
		})
}

func TestControlLoopIntervalCalculation(t *testing.T) {
	registry, err := NewOpenPolicyAgentRegistry(WithControlLoopInterval(10*time.Second), WithControlLoopMaxJitter(0*time.Millisecond), WithOpenPolicyAgentInstanceConfig(WithConfigTemplate([]byte(""))))
	require.NoError(t, err)

	interval := registry.controlLoopIntervalWithJitter()
	assert.Equal(t, 10*time.Second, interval)

	registry, err = NewOpenPolicyAgentRegistry(WithControlLoopInterval(10*time.Second), WithControlLoopMaxJitter(1000*time.Millisecond), WithOpenPolicyAgentInstanceConfig(WithConfigTemplate([]byte(""))))
	require.NoError(t, err)

	interval = registry.controlLoopIntervalWithJitter()
	assert.NotEqual(t, 10*time.Second, interval)
	start := time.Now()
	assert.WithinDuration(t, start.Add(10*time.Second), start.Add(interval), 500*time.Millisecond)
}

func TestRetryableErrors(t *testing.T) {
	_, config := mockControlPlaneWithDiscoveryBundle("bundles/discovery")
	registry, err := NewOpenPolicyAgentRegistry(WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)))
	assert.NoError(t, err)

	instance, _ := registry.GetOrStartInstance("test")

	testCases := []struct {
		err       error
		retryable bool
	}{
		{download.HTTPError{StatusCode: 429}, true},
		{download.HTTPError{StatusCode: 500}, true},
		{download.HTTPError{StatusCode: 404}, false},
		{errors.New("some error"), false},
		{nil, false},
	}

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("%v:%v", tc.err, tc.retryable), func(t *testing.T) {
			retryable := instance.isRetryable(tc.err)

			assert.Equal(t, tc.retryable, retryable)
		})
	}
}

func TestOpaActivationFailureWithRetry(t *testing.T) {
	slowResponse := 1005 * time.Millisecond
	for _, tc := range []struct {
		status  int
		latency *time.Duration
		error   string
	}{
		{
			status:  503,
			latency: &slowResponse,
			error:   "context cancelled while triggering plugins: context deadline exceeded, last retry returned: request failed: Get \"%v/bundles/discovery\": net/http: timeout awaiting response headers",
		},
		{
			status: 429,
			error:  "context cancelled while triggering plugins: context deadline exceeded, last retry returned: server replied with Too Many Requests",
		},
		{
			status: 500,
			error:  "context cancelled while triggering plugins: context deadline exceeded, last retry returned: server replied with Internal Server Error",
		},
		{
			status: 404,
			error:  "server replied with Not Found",
		},
	} {
		t.Run(fmt.Sprintf("status=%v;added-latency:%v", tc.status, tc.latency), func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.latency != nil {
					time.Sleep(*tc.latency)
				}
				w.WriteHeader(tc.status)
			}))
			defer server.Close()

			config := fmt.Appendf(nil, `{
		"services": {
			"test": {
				"url": %q,
				"response_header_timeout_seconds": 1
			}
		},
		"labels": {
			"environment": "envValue"
		},
		"discovery": {
			"name": "discovery",
			"resource": %q,
			"service": "test"
		}
	}`, server.URL, "/bundles/discovery")
			additionalWait := 0 * time.Millisecond
			if tc.latency != nil {
				additionalWait += 2 * *tc.latency
			}

			registry, err := NewOpenPolicyAgentRegistry(WithInstanceStartupTimeout(500*time.Millisecond+additionalWait), WithReuseDuration(1*time.Second), WithCleanInterval(1*time.Second), WithEnableCustomControlLoop(true), WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)))
			assert.NoError(t, err)

			instance, err := registry.GetOrStartInstance("test")
			assert.Nil(t, instance)

			if strings.Contains(tc.error, "%") {
				assert.Contains(t, err.Error(), fmt.Sprintf(tc.error, server.URL))
			} else {
				assert.Contains(t, err.Error(), tc.error)
			}
		})
	}
}

func TestOpaActivationSuccessWithDiscovery(t *testing.T) {
	testCases := []opaInstanceStartupTestCase{
		{
			enableCustomControlLoop: true,
			discoveryBundle:         "bundles/discovery",
		},
		{
			enableCustomControlLoop: false,
			discoveryBundle:         "bundles/discovery",
		},
	}
	runWithTestCases(t, testCases,
		func(t *testing.T, tc opaInstanceStartupTestCase) {
			t.Parallel()
			_, config := mockControlPlaneWithDiscoveryBundle(tc.discoveryBundle)

			registry, err := NewOpenPolicyAgentRegistry(WithReuseDuration(1*time.Second), WithCleanInterval(1*time.Second), WithEnableCustomControlLoop(tc.enableCustomControlLoop), WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)))
			assert.NoError(t, err)

			instance, err := registry.GetOrStartInstance("test")
			assert.NotNil(t, instance)
			assert.NoError(t, err)
			assert.Equal(t, 1, len(registry.instances))
		})
}

func TestOpaLabelsSetInRuntimeWithDiscovery(t *testing.T) {
	_, config := mockControlPlaneWithDiscoveryBundle("bundles/discovery")

	registry, err := NewOpenPolicyAgentRegistry(WithReuseDuration(1*time.Second), WithCleanInterval(1*time.Second), WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)))
	assert.NoError(t, err)

	instance, err := registry.GetOrStartInstance("test")
	assert.NoError(t, err)
	assert.NotNil(t, instance)
	assert.NotNil(t, instance.manager.Info)

	value := instance.manager.Info.Value

	j, err := ast.JSON(value)
	assert.NoError(t, err)

	if m, ok := j.(map[string]any); ok {
		configObject := m["config"]
		assert.NotNil(t, configObject)

		jsonData, err := json.Marshal(configObject)
		assert.NoError(t, err)

		var parsed *opaconf.Config
		json.Unmarshal(jsonData, &parsed)

		labels := parsed.Labels
		assert.Equal(t, labels["environment"], "envValue")
	} else {
		t.Fatalf("Failed to process runtime value %v", j)
	}
}

func TestOpaActivationFailureWithWrongServiceConfig(t *testing.T) {
	testCases := []opaInstanceStartupTestCase{
		{
			enableCustomControlLoop: true,
			expectedError:           "invalid configuration for discovery",
		},
		{
			enableCustomControlLoop: false,
			expectedError:           "invalid configuration for discovery",
		},
	}
	runWithTestCases(t, testCases, func(t *testing.T, tc opaInstanceStartupTestCase) {
		t.Parallel()
		configWithUnknownService := []byte(`{
		"discovery": {
			"name": "discovery",
			"resource": "discovery",
			"service": "test"
		}}`)

		registry, err := NewOpenPolicyAgentRegistry(WithInstanceStartupTimeout(1*time.Second), WithCleanInterval(1*time.Second), WithEnableCustomControlLoop(tc.enableCustomControlLoop), WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(configWithUnknownService)))
		assert.NoError(t, err)

		instance, err := registry.GetOrStartInstance("test")
		assert.Nil(t, instance)
		assert.Contains(t, err.Error(), tc.expectedError)
		assert.Equal(t, 0, len(registry.instances))
	})
}

func TestOpaActivationFailureWithDiscoveryPointingWrongBundle(t *testing.T) {
	testCases := []opaInstanceStartupTestCase{
		{
			enableCustomControlLoop: true,
			expectedError:           "Bundle name: bundles/non-existing-bundle, Code: bundle_error, HTTPCode: 404, Message: server replied with Not Found",
		},
		{
			enableCustomControlLoop: false,
			expectedError:           "one or more open policy agent plugins failed to start in 1s with error: timed out while starting: context deadline exceeded",
		},
	}
	runWithTestCases(t, testCases,
		func(t *testing.T, tc opaInstanceStartupTestCase) {
			t.Parallel()
			_, config := mockControlPlaneWithDiscoveryBundle("/bundles/discovery-with-wrong-bundle")

			registry, err := NewOpenPolicyAgentRegistry(WithInstanceStartupTimeout(1*time.Second), WithReuseDuration(1*time.Second), WithCleanInterval(1*time.Second), WithEnableCustomControlLoop(tc.enableCustomControlLoop), WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)))
			assert.NoError(t, err)

			instance, err := registry.GetOrStartInstance("test")
			assert.Nil(t, instance)
			assert.Equal(t, false, registry.instances["test"].healthy.Load())

			assert.Contains(t, err.Error(), tc.expectedError)

		})
}

func TestOpaActivationTimeOutWithDiscoveryParsingError(t *testing.T) {
	testCases := []opaInstanceStartupTestCase{
		{
			enableCustomControlLoop: true,
			discoveryBundle:         "/bundles/discovery-with-parsing-error",
			expectedError:           "context cancelled while triggering plugins: context deadline exceeded, last retry returned: server replied with Internal Server Error",
		},
		{
			enableCustomControlLoop: false,
			discoveryBundle:         "/bundles/discovery-with-parsing-error",
			expectedError:           "one or more open policy agent plugins failed to start in 1s with error: timed out while starting: context deadline exceeded",
		},
	}
	runWithTestCases(t, testCases,
		func(t *testing.T, tc opaInstanceStartupTestCase) {
			t.Parallel()
			_, config := mockControlPlaneWithDiscoveryBundle(tc.discoveryBundle)

			d := time.Second
			registry, err := NewOpenPolicyAgentRegistry(WithInstanceStartupTimeout(d), WithReuseDuration(d), WithCleanInterval(d), WithEnableCustomControlLoop(tc.enableCustomControlLoop), WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)))
			assert.NoError(t, err)

			instance, err := registry.GetOrStartInstance("test")
			assert.Nil(t, instance)
			assert.Contains(t, err.Error(), tc.expectedError)
			assert.Equal(t, false, registry.instances["test"].healthy.Load())
		})
}

func TestStartup(t *testing.T) {
	testCases := []opaInstanceStartupTestCase{
		{
			enableCustomControlLoop: true,
			discoveryBundle:         "bundles/discovery",
		},
		{
			enableCustomControlLoop: false,
			discoveryBundle:         "bundles/discovery",
		},
		{
			enableCustomControlLoop: true,
			resourceBundle:          true,
		},
		{
			enableCustomControlLoop: false,
			resourceBundle:          true,
		},
	}
	runWithTestCases(t, testCases,
		func(t *testing.T, tc opaInstanceStartupTestCase) {
			var config []byte
			if tc.discoveryBundle != "" {
				_, config = mockControlPlaneWithDiscoveryBundle(tc.discoveryBundle)
			} else if tc.resourceBundle {
				_, config = mockControlPlaneWithResourceBundle()
			}

			registry, err := NewOpenPolicyAgentRegistry(WithReuseDuration(1*time.Second), WithCleanInterval(1*time.Second), WithEnableCustomControlLoop(tc.enableCustomControlLoop), WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)))
			assert.NoError(t, err)

			inst1, err := registry.GetOrStartInstance("test")
			assert.NoError(t, err)

			target := envoy.PluginConfig{Path: "envoy/authz/allow", DryRun: false}
			target.ParseQuery()
			assert.Equal(t, target, inst1.EnvoyPluginConfig())
		})
}

func TestTracing(t *testing.T) {
	_, config := mockControlPlaneWithResourceBundle()

	registry, err := NewOpenPolicyAgentRegistry(WithReuseDuration(1*time.Second), WithCleanInterval(1*time.Second), WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)))
	assert.NoError(t, err)

	inst, err := registry.GetOrStartInstance("test")
	assert.NoError(t, err)

	tracer := tracingtest.NewTracer()
	parent := tracer.StartSpan("start_span")
	ctx := opentracing.ContextWithSpan(context.Background(), parent)
	span, _ := inst.StartSpanFromContext(ctx)
	span.Finish()
	parent.Finish()

	recspan := tracer.FindSpan("open-policy-agent")
	require.NotNil(t, recspan, "No span was created for open policy agent")
	assert.Equal(t, map[string]any{"opa.bundle_name": "test", "opa.label.id": inst.manager.Labels()["id"], "opa.label.version": inst.manager.Labels()["version"]}, recspan.Tags())
}

func TestHttpSendTracing(t *testing.T) {
	serverCalled := false

	externalServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverCalled = true
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"authorized": true, "user": "testuser"}`))
	}))
	defer externalServer.Close()

	opaControlPlane := opasdktest.MustNewServer(
		opasdktest.MockBundle("/bundles/http_send_test", map[string]string{
			"main.rego": fmt.Sprintf(`
				package envoy.authz

				import rego.v1

				default allow = false

				allow if {
					response := http.send({
						"method": "GET",
						"url": %q,
						"timeout": "2s",
						"raise_error": false
					})
					response.status_code == 403
					response.body.authorized == true
				}
			`, externalServer.URL),
		}),
	)
	defer opaControlPlane.Stop()

	config := fmt.Appendf(nil, `{
		"services": {
			"test": {
				"url": %q
			}
		},
		"bundles": {
			"test": {
				"resource": "/bundles/{{ .bundlename }}"
			}
		},
		"plugins": {
			"envoy_ext_authz_grpc": {
				"path": "envoy/authz/allow",
				"dry-run": false,
				"skip-request-body-parse": false
			}
		}
	}`, opaControlPlane.URL())

	tracer := tracingtest.NewTracer()

	registry, err := NewOpenPolicyAgentRegistry(
		WithReuseDuration(1*time.Second),
		WithCleanInterval(1*time.Second),
		WithTracer(tracer),
		WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)),
	)
	assert.NoError(t, err)

	inst, err := registry.GetOrStartInstance("http_send_test")
	assert.NoError(t, err)

	span := tracer.StartSpan("open-policy-agent")
	ctx := opentracing.ContextWithSpan(context.Background(), span)

	result, err := inst.Eval(ctx, &authv3.CheckRequest{
		Attributes: &authv3.AttributeContext{},
	})
	assert.NoError(t, err)

	allowed, err := result.IsAllowed()
	assert.NoError(t, err)
	assert.True(t, serverCalled, "External server should have been called by http.send")
	assert.True(t, allowed, "Request should be allowed when external server returns authorized=true")

	span.Finish()

	// Verify tracing span was created for the http.send call
	var httpSpan *tracingtest.MockSpan
	for _, s := range tracer.FinishedSpans() {
		if s.OperationName == "open-policy-agent.http" && s.Tag("http.url") == externalServer.URL {
			httpSpan = s
			break
		}
	}
	require.NotNil(t, httpSpan, "No span was created for http.send call to external server")
	assert.Equal(t, "GET", httpSpan.Tag("http.method"))
	assert.Equal(t, externalServer.URL, httpSpan.Tag("http.url"))
	assert.Equal(t, 403, httpSpan.Tag("http.status_code"))
}

func TestHttpSendTracingDenied(t *testing.T) {
	externalServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"authorized": false, "user": "testuser"}`))
	}))
	defer externalServer.Close()

	opaControlPlane := opasdktest.MustNewServer(
		opasdktest.MockBundle("/bundles/http_send_denied_test", map[string]string{
			"main.rego": fmt.Sprintf(`
				package envoy.authz

				import rego.v1

				default allow = false

				allow if {
					response := http.send({
						"method": "GET",
						"url": %q,
						"timeout": "2s",
						"raise_error": false
					})
					response.status_code == 200
					response.body.authorized == true
				}
			`, externalServer.URL),
		}),
	)
	defer opaControlPlane.Stop()

	config := fmt.Appendf(nil, `{
		"services": {
			"test": {
				"url": %q
			}
		},
		"bundles": {
			"test": {
				"resource": "/bundles/{{ .bundlename }}"
			}
		},
		"plugins": {
			"envoy_ext_authz_grpc": {
				"path": "envoy/authz/allow",
				"dry-run": false,
				"skip-request-body-parse": false
			}
		}
	}`, opaControlPlane.URL())

	tracer := tracingtest.NewTracer()

	registry, err := NewOpenPolicyAgentRegistry(
		WithReuseDuration(1*time.Second),
		WithCleanInterval(1*time.Second),
		WithTracer(tracer),
		WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)),
	)
	assert.NoError(t, err)

	inst, err := registry.GetOrStartInstance("http_send_denied_test")
	assert.NoError(t, err)

	span := tracer.StartSpan("open-policy-agent")
	ctx := opentracing.ContextWithSpan(context.Background(), span)

	result, err := inst.Eval(ctx, &authv3.CheckRequest{
		Attributes: &authv3.AttributeContext{},
	})
	assert.NoError(t, err)

	allowed, err := result.IsAllowed()
	assert.NoError(t, err)
	assert.False(t, allowed, "Request should be denied when external server returns authorized=false")

	span.Finish()

	// Verify tracing span was created for the http.send call
	var httpSpan *tracingtest.MockSpan
	for _, s := range tracer.FinishedSpans() {
		if s.OperationName == "open-policy-agent.http" && s.Tag("http.url") == externalServer.URL {
			httpSpan = s
			break
		}
	}
	require.NotNil(t, httpSpan, "No span was created for http.send call to external server")
	assert.Equal(t, "GET", httpSpan.Tag("http.method"))
	assert.Equal(t, externalServer.URL, httpSpan.Tag("http.url"))
	assert.Equal(t, 200, httpSpan.Tag("http.status_code"))
}

func TestEval(t *testing.T) {
	testCases := []opaInstanceStartupTestCase{
		{
			enableCustomControlLoop: true,
			discoveryBundle:         "bundles/discovery",
		},
		{
			enableCustomControlLoop: false,
			discoveryBundle:         "bundles/discovery",
		},
		{
			enableCustomControlLoop: true,
			resourceBundle:          true,
		},
		{
			enableCustomControlLoop: false,
			resourceBundle:          true,
		},
	}
	runWithTestCases(t, testCases,
		func(t *testing.T, tc opaInstanceStartupTestCase) {
			var config []byte
			if tc.discoveryBundle != "" {
				_, config = mockControlPlaneWithDiscoveryBundle(tc.discoveryBundle)
			} else if tc.resourceBundle {
				_, config = mockControlPlaneWithResourceBundle()
			}

			registry, err := NewOpenPolicyAgentRegistry(WithReuseDuration(1*time.Second), WithCleanInterval(1*time.Second), WithEnableCustomControlLoop(tc.enableCustomControlLoop), WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)))
			assert.NoError(t, err)

			inst, err := registry.GetOrStartInstance("test")
			assert.NoError(t, err)

			tracer := tracingtest.NewTracer()
			span := tracer.StartSpan("open-policy-agent")
			ctx := opentracing.ContextWithSpan(context.Background(), span)

			result, err := inst.Eval(ctx, &authv3.CheckRequest{
				Attributes: &authv3.AttributeContext{
					Request:           nil,
					ContextExtensions: nil,
					MetadataContext:   nil,
				},
			})
			assert.NoError(t, err)

			allowed, err := result.IsAllowed()
			assert.NoError(t, err)
			assert.False(t, allowed)

			span.Finish()
			testspan := tracer.FindSpan("open-policy-agent")
			require.NotNil(t, testspan)
			assert.Equal(t, result.DecisionID, testspan.Tag("opa.decision_id"))
		})
}

func TestResponses(t *testing.T) {
	_, config := mockControlPlaneWithResourceBundle()

	registry, err := NewOpenPolicyAgentRegistry(WithReuseDuration(1*time.Second), WithCleanInterval(1*time.Second), WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)))
	assert.NoError(t, err)

	inst, err := registry.GetOrStartInstance("test")
	assert.NoError(t, err)

	tracer := tracingtest.NewTracer()
	span := tracer.StartSpan("open-policy-agent")
	metrics := &metricstest.MockMetrics{}

	fc := &filtertest.Context{FMetrics: metrics}

	inst.ServeInvalidDecisionError(fc, span, &envoyauth.EvalResult{}, fmt.Errorf("something happened"))
	assert.True(t, fc.FServed)
	assert.Equal(t, fc.FResponse.StatusCode, http.StatusInternalServerError)
	metrics.WithCounters(func(counters map[string]int64) {
		assert.Equal(t, int64(1), counters["decision.err.test"])
	})
	span.Finish()
	testspan := tracer.FindSpan("open-policy-agent")
	require.NotNil(t, testspan, "span not found")
	assert.Equal(t, true, testspan.Tag("error"))

	fc = &filtertest.Context{FMetrics: metrics}
	inst.ServeInvalidDecisionError(fc, span, nil, fmt.Errorf("something happened"))
	assert.True(t, fc.FServed)
	assert.Equal(t, fc.FResponse.StatusCode, http.StatusInternalServerError)
	metrics.WithCounters(func(counters map[string]int64) {
		assert.Equal(t, int64(2), counters["decision.err.test"])
	})

	fc = &filtertest.Context{FMetrics: metrics}
	inst.ServeResponse(fc, span, &envoyauth.EvalResult{
		Decision: map[string]any{
			"http_status": json.Number(strconv.Itoa(http.StatusOK)),
			"headers": map[string]any{
				"someheader": "somevalue",
			},
			"body": "Welcome!",
		},
	})
	assert.True(t, fc.FServed)
	assert.Equal(t, fc.FResponse.StatusCode, http.StatusOK)
	assert.Equal(t, fc.FResponse.Header, http.Header{
		"Someheader": {"somevalue"},
	})
	body, err := io.ReadAll(fc.FResponse.Body)
	assert.NoError(t, err)
	assert.Equal(t, string(body), "Welcome!")

	fc = &filtertest.Context{FMetrics: metrics}
	inst.ServeResponse(fc, span, &envoyauth.EvalResult{
		Decision: map[string]any{
			"headers": "invalid header type",
			"body":    "Welcome!",
		},
	})
	assert.True(t, fc.FServed)
	assert.Equal(t, fc.FResponse.StatusCode, http.StatusInternalServerError)

	fc = &filtertest.Context{FMetrics: metrics}
	inst.ServeResponse(fc, span, &envoyauth.EvalResult{
		Decision: map[string]any{
			"body": map[string]any{
				"invalid": "body type",
			},
		},
	})
	assert.True(t, fc.FServed)
	assert.Equal(t, fc.FResponse.StatusCode, http.StatusInternalServerError)

	fc = &filtertest.Context{FMetrics: metrics}
	inst.ServeResponse(fc, span, &envoyauth.EvalResult{
		Decision: map[string]any{
			"http_status": "invalid status code",
		},
	})
	assert.True(t, fc.FServed)
	assert.Equal(t, fc.FResponse.StatusCode, http.StatusInternalServerError)
}

func TestBodyExtraction(t *testing.T) {

	_, config := mockControlPlaneWithResourceBundle()

	for _, ti := range []struct {
		msg            string
		body           string
		contentLength  int64
		maxBodySize    int64
		readBodyBuffer int64

		bodyInPolicy  string
		wantTruncated bool
	}{
		{
			msg:            "Read body ",
			body:           `{ "welcome": "world" }`,
			maxBodySize:    1024,
			readBodyBuffer: DefaultRequestBodyBufferSize,
			bodyInPolicy:   `{ "welcome": "world" }`,
		},
		{
			msg:            "Read body in chunks",
			body:           `{ "welcome": "world" }`,
			maxBodySize:    1024,
			readBodyBuffer: 5,
			bodyInPolicy:   `{ "welcome": "world" }`,
		},
		{
			msg:            "Read body with client sending more data than expected",
			body:           `{ "welcome": "world" }`,
			maxBodySize:    1024,
			readBodyBuffer: 5,
			contentLength:  5,
			bodyInPolicy:   `{ "we`,
		},
		{
			msg:            "Read body exhausting max bytes",
			body:           `{ "welcome": "world" }`,
			maxBodySize:    5,
			readBodyBuffer: 5,
			bodyInPolicy:   `{ "we`,
			wantTruncated:  true,
		},
		{
			msg:            "Read body when Content-Length exceeds maxBodyBytes (GHSA-8qqm-fp2q-v734)",
			body:           `{ "welcome": "world" }`,
			contentLength:  1024,
			maxBodySize:    5,
			readBodyBuffer: 5,
			bodyInPolicy:   `{ "we`,
			wantTruncated:  true,
		},
	} {
		t.Run(ti.msg, func(t *testing.T) {
			t.Logf("Running test for %v", ti)

			registry, err := NewOpenPolicyAgentRegistry(WithMaxRequestBodyBytes(ti.maxBodySize),
				WithReadBodyBufferSize(ti.readBodyBuffer), WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)))
			assert.NoError(t, err)

			inst, err := registry.GetOrStartInstance("use_body")
			assert.NoError(t, err)

			contentLength := ti.contentLength
			if contentLength == 0 {
				contentLength = int64(len(ti.body))
			}

			req := http.Request{
				ContentLength: contentLength,
				Body:          io.NopCloser(bytes.NewReader([]byte(ti.body))),
			}

			body, peekBody, truncated, finalizer, err := inst.ExtractHttpBodyOptionally(&req)
			defer finalizer()
			assert.NoError(t, err)
			defer body.Close()

			fullBody, err := io.ReadAll(body)
			assert.NoError(t, err)
			assert.Equal(t, ti.body, string(fullBody), "Full body must be readable")

			assert.Equal(t, ti.bodyInPolicy, string(peekBody), "Body has been read up till maximum")
			assert.Equal(t, ti.wantTruncated, truncated, "truncated_body flag")
		})
	}
}

func TestBodyExtractionExhaustingTotalBytes(t *testing.T) {

	_, config := mockControlPlaneWithResourceBundle()

	registry, err := NewOpenPolicyAgentRegistry(WithMaxRequestBodyBytes(21),
		WithReadBodyBufferSize(21),
		WithMaxMemoryBodyParsing(40), WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)))
	assert.NoError(t, err)

	inst, err := registry.GetOrStartInstance("use_body")
	assert.NoError(t, err)

	req1 := http.Request{
		ContentLength: 21,
		Body:          io.NopCloser(bytes.NewReader([]byte(`{ "welcome": "world" }`))),
	}

	_, _, _, f1, err := inst.ExtractHttpBodyOptionally(&req1)
	assert.NoError(t, err)

	req2 := http.Request{
		ContentLength: 21,
		Body:          io.NopCloser(bytes.NewReader([]byte(`{ "welcome": "world" }`))),
	}

	_, _, _, f2, err := inst.ExtractHttpBodyOptionally(&req2)
	if assert.Error(t, err) {
		assert.Equal(t, ErrTotalBodyBytesExceeded, err)
	}

	f1()
	f2()

	req3 := http.Request{
		ContentLength: 21,
		Body:          io.NopCloser(bytes.NewReader([]byte(`{ "welcome": "world" }`))),
	}

	_, _, _, f3, err := inst.ExtractHttpBodyOptionally(&req3)
	f3()
	assert.NoError(t, err)
}

// TestBodyExtractionPartialSemaphoreRelease verifies that when the actual body
// is shorter than what was reserved from the semaphore (ContentLength > real
// body size), the unused portion is released immediately so subsequent requests
// are not blocked.
func TestBodyExtractionPartialSemaphoreRelease(t *testing.T) {
	_, config := mockControlPlaneWithResourceBundle()

	// maxBodyBytes=50, semaphore budget=50: exactly one "full" request fits.
	// The real body is only 22 bytes but ContentLength claims 50, so
	// requestedBodyBytes=50 and actualBodyBytes=22 → 28 bytes must be
	// released immediately at line 1353, leaving 28 free for req2.
	registry, err := NewOpenPolicyAgentRegistry(
		WithMaxRequestBodyBytes(50),
		WithReadBodyBufferSize(50),
		WithMaxMemoryBodyParsing(50),
		WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)),
	)
	assert.NoError(t, err)

	inst, err := registry.GetOrStartInstance("use_body")
	assert.NoError(t, err)

	body1 := `{ "welcome": "world" }` // 22 bytes
	req1 := http.Request{
		ContentLength: 50, // claims more than actual
		Body:          io.NopCloser(bytes.NewReader([]byte(body1))),
	}

	_, peekBody1, truncated1, f1, err := inst.ExtractHttpBodyOptionally(&req1)
	assert.NoError(t, err)
	assert.False(t, truncated1)
	assert.Equal(t, body1, string(peekBody1))

	// The 28 unused bytes should have been released already.
	// req2 (22 bytes actual, 22 claimed) must succeed without f1 being called.
	body2 := `{ "welcome": "world" }` // 22 bytes
	req2 := http.Request{
		ContentLength: 22,
		Body:          io.NopCloser(bytes.NewReader([]byte(body2))),
	}

	_, peekBody2, truncated2, f2, err := inst.ExtractHttpBodyOptionally(&req2)
	assert.NoError(t, err, "partial release must free capacity for a second request")
	assert.False(t, truncated2)
	assert.Equal(t, body2, string(peekBody2))

	f1()
	f2()
}

func TestBodyExtractionEmptyBody(t *testing.T) {

	_, config := mockControlPlaneWithResourceBundle()

	registry, err := NewOpenPolicyAgentRegistry(WithMaxRequestBodyBytes(21),
		WithReadBodyBufferSize(21),
		WithMaxMemoryBodyParsing(40), WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)))
	assert.NoError(t, err)

	inst, err := registry.GetOrStartInstance("use_body")
	assert.NoError(t, err)

	req1 := http.Request{
		ContentLength: 0,
		Body:          nil,
	}

	body, bodybytes, _, f1, err := inst.ExtractHttpBodyOptionally(&req1)
	assert.NoError(t, err)
	assert.Nil(t, body)
	assert.Nil(t, bodybytes)

	f1()
}

func TestBodyExtractionUnknownBody(t *testing.T) {

	_, config := mockControlPlaneWithResourceBundle()

	registry, err := NewOpenPolicyAgentRegistry(WithMaxRequestBodyBytes(21),
		WithReadBodyBufferSize(21),
		WithMaxMemoryBodyParsing(21), WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)))
	assert.NoError(t, err)

	inst, err := registry.GetOrStartInstance("use_body")
	assert.NoError(t, err)

	req1 := http.Request{
		ContentLength: -1,
		Body:          io.NopCloser(bytes.NewReader([]byte(`{ "welcome": "world" }`))),
	}

	_, _, _, f1, err := inst.ExtractHttpBodyOptionally(&req1)
	assert.NoError(t, err)

	req2 := http.Request{
		ContentLength: 3,
		Body:          io.NopCloser(bytes.NewReader([]byte(`{ }`))),
	}

	_, _, _, f2, err := inst.ExtractHttpBodyOptionally(&req2)
	if assert.Error(t, err) {
		assert.Equal(t, ErrTotalBodyBytesExceeded, err)
	}

	f1()
	f2()
}

func TestPrometheusPluginStatusGaugeRegistered(t *testing.T) {
	_, config := mockControlPlaneWithResourceBundle(WithStatusPluginEnabled(true))

	promRegistry := prometheus.NewRegistry()
	opaRegistry, err := NewOpenPolicyAgentRegistry(
		WithReuseDuration(1*time.Second),
		WithCleanInterval(1*time.Second),
		WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)),
		WithPrometheusRegisterer(promRegistry),
	)
	assert.NoError(t, err)

	opaInst, err := opaRegistry.GetOrStartInstance("test")
	assert.NoError(t, err)

	// Simulate an HTTP request evaluation
	ctx := context.Background()
	_, err = opaInst.Eval(ctx, &authv3.CheckRequest{
		Attributes: &authv3.AttributeContext{},
	})
	assert.NoError(t, err)

	// Gather metrics and check for plugin_status_gauge
	metricsFamilies, err := promRegistry.Gather()
	assert.NoError(t, err)

	found := false
	foundLabels := map[string]string{
		"name":              "bundle",
		"opa_instance_id":   "34b78d90-6d9a-4ecc-8ff9-393b9dafa40d", // random ID
		"opa_instance_name": "test",
		"status":            "OK",
	}
	for _, mf := range metricsFamilies {
		if mf.GetName() == "plugin_status_gauge" && len(mf.Metric) > 0 {
			if len(mf.Metric) > 0 {
				met := mf.Metric[0]
				for _, lPair := range met.GetLabel() {
					switch lPair.GetName() {
					case "opa_instance_id":
						found = true // ok, because random ID should always be there
					default:
						if foundLabels[lPair.GetName()] != lPair.GetValue() {
							t.Fatalf("Failed to find label %q: %q, got: %q", lPair.GetName(), foundLabels[lPair.GetName()], lPair.GetValue())
						}
					}
				}
			}
			break
		}
	}
	assert.True(t, found, "plugin_status_gauge should be registered and have data")
}

func TestPrometheusPluginStatusGaugeRegisteredWithDiscovery(t *testing.T) {
	_, config := mockControlPlaneWithDiscoveryBundle("bundles/discovery", WithStatusPluginEnabled(true))

	promRegistry := prometheus.NewRegistry()
	opaRegistry, err := NewOpenPolicyAgentRegistry(
		WithReuseDuration(1*time.Second),
		WithCleanInterval(1*time.Second),
		WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)),
		WithPrometheusRegisterer(promRegistry),
	)
	assert.NoError(t, err)

	opaInst, err := opaRegistry.GetOrStartInstance("test")
	assert.NoError(t, err)

	// Simulate an HTTP request evaluation
	ctx := context.Background()
	_, err = opaInst.Eval(ctx, &authv3.CheckRequest{
		Attributes: &authv3.AttributeContext{},
	})
	assert.NoError(t, err)

	// Gather metrics and check for plugin_status_gauge
	metricsFamilies, err := promRegistry.Gather()
	assert.NoError(t, err)

	found := false
	foundLabels := map[string]string{
		"name":              "bundle",
		"opa_instance_id":   "34b78d90-6d9a-4ecc-8ff9-393b9dafa40d", // random ID
		"opa_instance_name": "test",
		"status":            "OK",
	}
	for _, mf := range metricsFamilies {
		if mf.GetName() == "plugin_status_gauge" && len(mf.Metric) > 0 {
			if len(mf.Metric) > 0 {
				met := mf.Metric[0]
				for _, lPair := range met.GetLabel() {
					switch lPair.GetName() {
					case "opa_instance_id":
						found = true // ok, because random ID should always be there
					default:
						if foundLabels[lPair.GetName()] != lPair.GetValue() {
							t.Fatalf("Failed to find label %q: %q, got: %q", lPair.GetName(), foundLabels[lPair.GetName()], lPair.GetValue())
						}
					}
				}
			}
			break
		}
	}
	assert.True(t, found, "plugin_status_gauge should be registered and have data for discovery bundle")
}

type opaInstanceStartupTestCase struct {
	enableCustomControlLoop bool
	expectedError           string
	expectedTriggerMode     plugins.TriggerMode
	discoveryBundle         string
	resourceBundle          bool
}

func runWithTestCases(t *testing.T, cases []opaInstanceStartupTestCase, test func(t *testing.T, tc opaInstanceStartupTestCase)) {
	for _, tc := range cases {
		sb := strings.Builder{}
		sb.WriteString(fmt.Sprintf("custom-control-loop=%v", tc.enableCustomControlLoop))
		if tc.discoveryBundle != "" {
			sb.WriteString(fmt.Sprintf(";discovery=%v", tc.discoveryBundle))
		}
		if tc.resourceBundle {
			sb.WriteString(";resource-bundle")
		}
		t.Run(sb.String(), func(t *testing.T) {
			test(t, tc)
		})
	}
}

func TestPrintTracing(t *testing.T) {
	for _, ti := range []struct {
		msg                string
		enablePrintTracing bool
		expectPrintInSpan  bool
	}{
		{
			msg:                "print output appears in span when print tracing is enabled",
			enablePrintTracing: true,
			expectPrintInSpan:  true,
		},
		{
			msg:                "print output does not appear in span when print tracing is disabled",
			enablePrintTracing: false,
			expectPrintInSpan:  false,
		},
	} {
		t.Run(ti.msg, func(t *testing.T) {
			opaControlPlane := opasdktest.MustNewServer(
				opasdktest.MockBundle("/bundles/test", map[string]string{
					"main.rego": `
						package envoy.authz
						import rego.v1

						default allow := false

						allow if {
							print("hello from policy")
							true
						}
					`,
				}),
			)
			defer opaControlPlane.Stop()

			config := fmt.Appendf(nil, `{
				"services": {
					"test": {
						"url": %q
					}
				},
				"bundles": {
					"test": {
						"resource": "/bundles/test"
					}
				},
				"plugins": {
					"envoy_ext_authz_grpc": {
						"path": "envoy/authz/allow",
						"dry-run": false
					}
				}
			}`, opaControlPlane.URL())

			registry, err := NewOpenPolicyAgentRegistry(
				WithReuseDuration(1*time.Second),
				WithCleanInterval(1*time.Second),
				WithEnablePrintTracing(ti.enablePrintTracing),
				WithOpenPolicyAgentInstanceConfig(WithConfigTemplate(config)),
			)
			require.NoError(t, err)

			inst, err := registry.GetOrStartInstance("test")
			require.NoError(t, err)

			tracer := tracingtest.NewTracer()
			parentSpan := tracer.StartSpan("parent")
			ctx := opentracing.ContextWithSpan(context.Background(), parentSpan)

			_, err = inst.Eval(ctx, &authv3.CheckRequest{
				Attributes: &authv3.AttributeContext{},
			})
			require.NoError(t, err)

			parentSpan.Finish()

			recspan := tracer.FindSpan("parent")
			require.NotNil(t, recspan, "expected parent span")

			var printLogs []string
			for _, lr := range recspan.Logs() {
				fields := make(map[string]string)
				for _, f := range lr.Fields {
					fields[f.Key] = f.ValueString
				}
				if fields["event"] == "print" {
					printLogs = append(printLogs, fields["message"])
				}
			}

			if ti.expectPrintInSpan {
				assert.Contains(t, printLogs, "hello from policy", "expected print output in span logs")
			} else {
				assert.Empty(t, printLogs, "expected no print output in span logs")
			}
		})
	}
}

func TestDecisionLogMaxOutputTimeout(t *testing.T) {
	for _, tc := range []struct {
		name     string
		config   string
		expected time.Duration
	}{
		{
			name:     "s3 output with timeout",
			config:   `{"output": [{"type": "s3", "bucket": "b", "region": "eu-west-1", "timeout": "2s"}]}`,
			expected: 2 * time.Second,
		},
		{
			name:     "s3 output as single object",
			config:   `{"output": {"type": "s3", "bucket": "b", "region": "eu-west-1", "timeout": "10s"}}`,
			expected: 10 * time.Second,
		},
		{
			name:     "s3 output without timeout",
			config:   `{"output": [{"type": "s3", "bucket": "b", "region": "eu-west-1"}]}`,
			expected: 0,
		},
		{
			name:     "http output with timeout",
			config:   `{"output": [{"type": "http", "url": "http://example.com", "timeout": "5s"}]}`,
			expected: 5 * time.Second,
		},
		{
			name:     "s3 and console outputs",
			config:   `{"output": [{"type": "s3", "bucket": "b", "region": "eu-west-1", "timeout": "3s"}, {"type": "console"}]}`,
			expected: 3 * time.Second,
		},
		{
			name:     "multiple outputs with different timeouts returns highest",
			config:   `{"output": [{"type": "s3", "bucket": "b", "region": "eu-west-1", "timeout": "3s"}, {"type": "http", "url": "http://example.com", "timeout": "7s"}]}`,
			expected: 7 * time.Second,
		},
		{
			name:     "nil config",
			config:   "",
			expected: 0,
		},
		{
			name:     "invalid json",
			config:   `{invalid}`,
			expected: 0,
		},
		{
			name:     "invalid timeout value",
			config:   `{"output": [{"type": "s3", "bucket": "b", "region": "eu-west-1", "timeout": "notaduration"}]}`,
			expected: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var raw json.RawMessage
			if tc.config != "" {
				raw = json.RawMessage(tc.config)
			}
			assert.Equal(t, tc.expected, decisionLogMaxOutputTimeout(raw))
		})
	}
}

// TestAsyncDecisionLogDroppedCounter verifies the decision_log.dropped counter
func TestAsyncDecisionLogDroppedCounter(t *testing.T) {
	mockMetrics := &metricstest.MockMetrics{}
	origDefault := metrics.Default
	metrics.Default = mockMetrics
	t.Cleanup(func() { metrics.Default = origDefault })

	// Buffered cap=1 with no reader: first send fits, every send after drops.
	opa := &OpenPolicyAgentInstance{
		registry:        &OpenPolicyAgentRegistry{},
		bundleName:      "test",
		logger:          logging.Get().WithFields(map[string]any{"bundle-name": "test"}),
		decisionLogChan: make(chan decisionLogTask, 1),
	}
	result := &envoyauth.EvalResult{DecisionID: "decision-1"}

	require.NoError(t, opa.logDecision(context.Background(), nil, result, nil))
	mockMetrics.WithCounters(func(counters map[string]int64) {
		assert.Zero(t, counters["decision_log.dropped.test"], "no drop expected when channel has room")
	})

	// Channel is now full: subsequent sends drop and increment the counter.
	require.NoError(t, opa.logDecision(context.Background(), nil, result, nil))
	require.NoError(t, opa.logDecision(context.Background(), nil, result, nil))
	mockMetrics.WithCounters(func(counters map[string]int64) {
		assert.Equal(t, int64(2), counters["decision_log.dropped.test"])
	})
}
