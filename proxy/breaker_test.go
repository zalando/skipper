package proxy_test

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zalando/skipper/circuit"
	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/filters/builtin"
	"github.com/zalando/skipper/loadbalancer"
	"github.com/zalando/skipper/proxy"
	"github.com/zalando/skipper/proxy/proxytest"
	"github.com/zalando/skipper/routing"
	"github.com/zalando/skipper/routing/testdataclient"
)

type breakerTestContext struct {
	t        *testing.T
	proxy    *proxytest.TestProxy
	backends map[string]*failingBackend
	step     int
}

type scenarioStep func(*breakerTestContext)

type breakerScenario struct {
	title    string
	settings []circuit.BreakerSettings
	filters  map[string][]*eskip.Filter
	steps    []scenarioStep
}

const (
	testConsecutiveFailureCount = 5
	testBreakerTimeout          = 100 * time.Millisecond
	testHalfOpenRequests        = 3
	testRateWindow              = 10
	testRateFailures            = 4
	defaultHost                 = "default"
)

func urlHostNerr(u string) string {
	_, v, _ := strings.Cut(u, "//")
	return v
}

func newBreakerProxy(
	backends map[string]*failingBackend,
	settings []circuit.BreakerSettings,
	filters map[string][]*eskip.Filter,
) *proxytest.TestProxy {
	params := proxy.Params{
		CloseIdleConnsPeriod: -1,
	}

	// for testing, mapping the configured backend hosts to the random generated host
	var r []*eskip.Route
	if len(settings) > 0 {
		for i := range settings {
			b := backends[settings[i].Host]
			if b == nil {
				r = append(r, &eskip.Route{
					Id:          defaultHost,
					HostRegexps: []string{fmt.Sprintf("^%s$", defaultHost)},
					Filters:     filters[defaultHost],
					Backend:     backends[defaultHost].url,
				})
			} else {
				r = append(r, &eskip.Route{
					Id:          settings[i].Host,
					HostRegexps: []string{fmt.Sprintf("^%s$", settings[i].Host)},
					Filters:     filters[settings[i].Host],
					Backend:     backends[settings[i].Host].url,
				})
				settings[i].Host = urlHostNerr(backends[settings[i].Host].url)
			}
		}

		params.CircuitBreakers = circuit.NewRegistry(settings...)
	} else {
		r = append(r, &eskip.Route{
			Backend: backends[defaultHost].url,
		})
	}

	fr := builtin.MakeRegistry()
	return proxytest.WithParams(fr, params, r...)
}

func testBreaker(t *testing.T, s breakerScenario) {
	t.Helper()
	backends := make(map[string]*failingBackend)
	for _, si := range s.settings {
		h := si.Host
		if h == "" {
			h = defaultHost
		}

		backends[h] = newFailingBackend()
		defer backends[h].close()
	}

	if len(backends) == 0 {
		backends[defaultHost] = newFailingBackend()
		defer backends[defaultHost].close()
	}

	p := newBreakerProxy(backends, s.settings, s.filters)
	defer p.Close()

	c := &breakerTestContext{
		t:        t,
		proxy:    p,
		backends: backends,
	}

	for i, step := range s.steps {
		c.step = i
		step(c)
		if t.Failed() {
			break
		}
	}
}

func setBackendHostSucceed(c *breakerTestContext, host string) {
	c.t.Helper()
	c.backends[host].succeed()
}

func setBackendSucceed(c *breakerTestContext) {
	c.t.Helper()
	setBackendHostSucceed(c, defaultHost)
}

func setBackendFailForHost(c *breakerTestContext, host string) {
	c.t.Helper()
	c.backends[host].fail()
}

func setBackendHostFail(host string) scenarioStep {
	return func(c *breakerTestContext) {
		c.t.Helper()
		setBackendFailForHost(c, host)
	}
}

func setBackendFail(c *breakerTestContext) {
	c.t.Helper()
	setBackendFailForHost(c, defaultHost)
}

func setBackendHostDown(c *breakerTestContext, host string) {
	c.t.Helper()
	c.backends[host].down()
}

func setBackendDown(c *breakerTestContext) {
	c.t.Helper()
	setBackendHostDown(c, defaultHost)
}

func proxyRequestHost(c *breakerTestContext, host string) (*http.Response, error) {
	c.t.Helper()
	req, err := http.NewRequest("GET", c.proxy.URL, nil)
	if err != nil {
		return nil, err
	}

	req.Host = host

	rsp, err := (&http.Client{}).Do(req)
	if err != nil {
		return nil, err
	}

	rsp.Body.Close()
	return rsp, nil
}

func checkStatus(c *breakerTestContext, rsp *http.Response, expected int) {
	c.t.Helper()
	if rsp.StatusCode != expected {
		c.t.Errorf("step %d: wrong response status: %d, expected %d", c.step, rsp.StatusCode, expected)
	}
}

func requestHostForStatus(c *breakerTestContext, host string, expectedStatus int) *http.Response {
	c.t.Helper()
	rsp, err := proxyRequestHost(c, host)
	if err != nil {
		c.t.Errorf("step %d: %v", c.step, err)
		return nil
	}

	checkStatus(c, rsp, expectedStatus)
	return rsp
}

func requestHost(host string, expectedStatus int) scenarioStep {
	return func(c *breakerTestContext) {
		c.t.Helper()
		requestHostForStatus(c, host, expectedStatus)
	}
}

func request(expectedStatus int) scenarioStep {
	return func(c *breakerTestContext) {
		c.t.Helper()
		requestHostForStatus(c, defaultHost, expectedStatus)
	}
}

func requestOpenForHost(c *breakerTestContext, host string) {
	c.t.Helper()
	rsp := requestHostForStatus(c, host, 503)
	if c.t.Failed() {
		return
	}

	if rsp.Header.Get("X-Circuit-Open") != "true" {
		c.t.Errorf("step %d: failed to set circuit open header", c.step)
	}
}

func requestHostOpen(host string) scenarioStep {
	return func(c *breakerTestContext) {
		c.t.Helper()
		requestOpenForHost(c, host)
	}
}

func requestOpen(c *breakerTestContext) {
	c.t.Helper()
	requestOpenForHost(c, defaultHost)
}

func checkBackendForCounter(c *breakerTestContext, host string, expected int) {
	c.t.Helper()
	if counter := c.backends[host].counter(); counter != expected {
		c.t.Errorf("step %d: invalid number of requests on the backend: %d, expected: %d", c.step, counter, expected)
	}

	c.backends[host].resetCounter()
}

func checkBackendHostCounter(host string, count int) scenarioStep {
	return func(c *breakerTestContext) {
		c.t.Helper()
		checkBackendForCounter(c, host, count)
	}
}

func checkBackendCounter(count int) scenarioStep {
	return func(c *breakerTestContext) {
		c.t.Helper()
		checkBackendForCounter(c, defaultHost, count)
	}
}

// as in scenario step N times
func times(n int, s ...scenarioStep) scenarioStep {
	return func(c *breakerTestContext) {
		c.t.Helper()
		for !c.t.Failed() && n > 0 {
			for _, si := range s {
				si(c)
			}

			n--
		}
	}
}

func wait(d time.Duration) scenarioStep {
	return func(c *breakerTestContext) {
		c.t.Helper()
		time.Sleep(d)
	}
}

func trace(msg string) scenarioStep {
	return func(c *breakerTestContext) {
		c.t.Helper()
		println(msg)
	}
}

func TestBreakerConsecutive(t *testing.T) {
	for _, s := range []breakerScenario{{
		title: "no breaker",
		steps: []scenarioStep{
			request(200),
			checkBackendCounter(1),
			setBackendFail,
			times(testConsecutiveFailureCount, request(500)),
			checkBackendCounter(testConsecutiveFailureCount),
			request(500),
			checkBackendCounter(1),
		},
	}, {
		title: "open",
		settings: []circuit.BreakerSettings{{
			Type:     circuit.ConsecutiveFailures,
			Failures: testConsecutiveFailureCount,
		}},
		steps: []scenarioStep{
			request(200),
			checkBackendCounter(1),
			setBackendFail,
			times(testConsecutiveFailureCount, request(500)),
			checkBackendCounter(testConsecutiveFailureCount),
			requestOpen,
			// checkBackendCounter(0),
		},
	}, {
		title: "open, fail to close",
		settings: []circuit.BreakerSettings{{
			Type:             circuit.ConsecutiveFailures,
			Failures:         testConsecutiveFailureCount,
			Timeout:          testBreakerTimeout,
			HalfOpenRequests: testHalfOpenRequests,
		}},
		steps: []scenarioStep{
			request(200),
			checkBackendCounter(1),
			setBackendFail,
			times(testConsecutiveFailureCount, request(500)),
			checkBackendCounter(testConsecutiveFailureCount),
			requestOpen,
			checkBackendCounter(0),
			wait(2 * testBreakerTimeout),
			request(500),
			checkBackendCounter(1),
			requestOpen,
			checkBackendCounter(0),
		},
	}, {
		title: "open, fixed during timeout",
		settings: []circuit.BreakerSettings{{
			Type:             circuit.ConsecutiveFailures,
			Failures:         testConsecutiveFailureCount,
			Timeout:          testBreakerTimeout,
			HalfOpenRequests: testHalfOpenRequests,
		}},
		steps: []scenarioStep{
			request(200),
			checkBackendCounter(1),
			setBackendFail,
			times(testConsecutiveFailureCount, request(500)),
			checkBackendCounter(testConsecutiveFailureCount),
			requestOpen,
			checkBackendCounter(0),
			wait(2 * testBreakerTimeout),
			setBackendSucceed,
			times(testHalfOpenRequests+1, request(200)),
			checkBackendCounter(testHalfOpenRequests + 1),
		},
	}, {
		title: "open, fail again during half open",
		settings: []circuit.BreakerSettings{{
			Type:             circuit.ConsecutiveFailures,
			Failures:         testConsecutiveFailureCount,
			Timeout:          testBreakerTimeout,
			HalfOpenRequests: testHalfOpenRequests,
		}},
		steps: []scenarioStep{
			request(200),
			checkBackendCounter(1),
			setBackendFail,
			times(testConsecutiveFailureCount, request(500)),
			checkBackendCounter(testConsecutiveFailureCount),
			requestOpen,
			checkBackendCounter(0),
			wait(2 * testBreakerTimeout),
			setBackendSucceed,
			times(1, request(200)),
			checkBackendCounter(1),
			setBackendFail,
			times(1, request(500)),
			checkBackendCounter(1),
			requestOpen,
			checkBackendCounter(0),
		},
	}, {
		title: "open due to backend being down",
		settings: []circuit.BreakerSettings{{
			Type:     circuit.ConsecutiveFailures,
			Failures: testConsecutiveFailureCount,
		}},
		steps: []scenarioStep{
			request(200),
			checkBackendCounter(1),
			setBackendDown,
			times(testConsecutiveFailureCount, request(http.StatusBadGateway)),
			checkBackendCounter(0),
			requestOpen,
		},
	}} {
		t.Run(s.title, func(t *testing.T) {
			t.Parallel()
			testBreaker(t, s)
		})
	}
}

func TestBreakerRate(t *testing.T) {
	for _, s := range []breakerScenario{{
		title: "open",
		settings: []circuit.BreakerSettings{{
			Type:     circuit.FailureRate,
			Failures: testRateFailures,
			Window:   testRateWindow,
		}},
		steps: []scenarioStep{
			times(testRateWindow, request(200)),
			checkBackendCounter(testRateWindow),
			setBackendFail,
			times(testRateFailures, request(500)),
			checkBackendCounter(testRateFailures),
			requestOpen,
			checkBackendCounter(0),
		},
	}, {
		title: "open, fail to close",
		settings: []circuit.BreakerSettings{{
			Type:             circuit.FailureRate,
			Failures:         testRateFailures,
			Window:           testRateWindow,
			Timeout:          testBreakerTimeout,
			HalfOpenRequests: testHalfOpenRequests,
		}},
		steps: []scenarioStep{
			times(testRateWindow, request(200)),
			checkBackendCounter(testRateWindow),
			setBackendFail,
			times(testRateFailures, request(500)),
			checkBackendCounter(testRateFailures),
			requestOpen,
			checkBackendCounter(0),
			wait(2 * testBreakerTimeout),
			request(500),
			checkBackendCounter(1),
			requestOpen,
			checkBackendCounter(0),
		},
	}, {
		title: "open, fixed during timeout",
		settings: []circuit.BreakerSettings{{
			Type:             circuit.FailureRate,
			Failures:         testRateFailures,
			Window:           testRateWindow,
			Timeout:          testBreakerTimeout,
			HalfOpenRequests: testHalfOpenRequests,
		}},
		steps: []scenarioStep{
			times(testRateWindow, request(200)),
			checkBackendCounter(testRateWindow),
			setBackendFail,
			times(testRateFailures, request(500)),
			checkBackendCounter(testRateFailures),
			requestOpen,
			checkBackendCounter(0),
			wait(2 * testBreakerTimeout),
			setBackendSucceed,
			times(testHalfOpenRequests+1, request(200)),
			checkBackendCounter(testHalfOpenRequests + 1),
		},
	}, {
		title: "open, fail again during half open",
		settings: []circuit.BreakerSettings{{
			Type:             circuit.FailureRate,
			Failures:         testRateFailures,
			Window:           testRateWindow,
			Timeout:          testBreakerTimeout,
			HalfOpenRequests: testHalfOpenRequests,
		}},
		steps: []scenarioStep{
			times(testRateWindow, request(200)),
			checkBackendCounter(testRateWindow),
			setBackendFail,
			times(testRateFailures, request(500)),
			checkBackendCounter(testRateFailures),
			requestOpen,
			checkBackendCounter(0),
			wait(2 * testBreakerTimeout),
			setBackendSucceed,
			times(1, request(200)),
			checkBackendCounter(1),
			setBackendFail,
			times(1, request(500)),
			checkBackendCounter(1),
			requestOpen,
			checkBackendCounter(0),
		},
	}, {
		title: "open due to backend being down",
		settings: []circuit.BreakerSettings{{
			Type:     circuit.FailureRate,
			Failures: testRateFailures,
			Window:   testRateWindow,
		}},
		steps: []scenarioStep{
			times(testRateWindow, request(200)),
			checkBackendCounter(testRateWindow),
			setBackendDown,
			times(testRateFailures, request(http.StatusBadGateway)),
			checkBackendCounter(0),
			requestOpen,
		},
	}} {
		t.Run(s.title, func(t *testing.T) {
			t.Parallel()
			testBreaker(t, s)
		})
	}
}

func TestBreakerMultipleHosts(t *testing.T) {
	testBreaker(t, breakerScenario{
		settings: []circuit.BreakerSettings{{
			Type:     circuit.FailureRate,
			Failures: testRateFailures + 2,
			Window:   testRateWindow,
		}, {
			Host: "foo",
			Type: circuit.BreakerDisabled,
		}, {
			Host:     "bar",
			Type:     circuit.FailureRate,
			Failures: testRateFailures,
			Window:   testRateWindow,
		}},
		steps: []scenarioStep{
			times(
				testRateWindow,
				request(200),
				requestHost("foo", 200),
				requestHost("bar", 200),
			),
			checkBackendCounter(testRateWindow),
			checkBackendHostCounter("foo", testRateWindow),
			checkBackendHostCounter("bar", testRateWindow),
			setBackendFail,
			trace("setting fail"),
			setBackendHostFail("foo"),
			setBackendHostFail("bar"),
			times(testRateFailures,
				request(500),
				requestHost("foo", 500),
				requestHost("bar", 500),
			),
			checkBackendCounter(testRateFailures),
			checkBackendHostCounter("foo", testRateFailures),
			checkBackendHostCounter("bar", testRateFailures),
			request(500),
			requestHost("foo", 500),
			requestHostOpen("bar"),
			checkBackendCounter(1),
			checkBackendHostCounter("foo", 1),
			checkBackendHostCounter("bar", 0),
			request(500),
			requestHost("foo", 500),
			checkBackendCounter(1),
			checkBackendHostCounter("foo", 1),
			requestOpen,
			requestHost("foo", 500),
			// checkBackendCounter(0),
			checkBackendHostCounter("foo", 1),
		},
	})
}

func TestBreakerMultipleHostsAndRouteBasedSettings(t *testing.T) {
	testBreaker(t, breakerScenario{
		settings: []circuit.BreakerSettings{{
			Type:     circuit.FailureRate,
			Failures: testRateFailures + 2,
			Window:   testRateWindow,
		}, {
			Host:     "foo",
			Type:     circuit.FailureRate,
			Failures: testRateFailures + 1,
			Window:   testRateWindow,
		}, {
			Host:     "bar",
			Type:     circuit.FailureRate,
			Failures: testRateFailures + 1,
			Window:   testRateWindow,
		}},
		filters: map[string][]*eskip.Filter{
			"foo": {{
				Name: filters.DisableBreakerName,
			}},
			"bar": {{
				Name: filters.RateBreakerName,
				Args: []any{
					testRateFailures,
					testRateWindow,
				},
			}},
		},
		steps: []scenarioStep{
			times(
				testRateWindow,
				request(200),
				requestHost("foo", 200),
				requestHost("bar", 200),
			),
			checkBackendCounter(testRateWindow),
			checkBackendHostCounter("foo", testRateWindow),
			checkBackendHostCounter("bar", testRateWindow),
			setBackendFail,
			setBackendHostFail("foo"),
			setBackendHostFail("bar"),
			times(testRateFailures,
				request(500),
				requestHost("foo", 500),
				requestHost("bar", 500),
			),
			checkBackendCounter(testRateFailures),
			checkBackendHostCounter("foo", testRateFailures),
			checkBackendHostCounter("bar", testRateFailures),
			request(500),
			requestHost("foo", 500),
			requestHostOpen("bar"),
			checkBackendCounter(1),
			checkBackendHostCounter("foo", 1),
			checkBackendHostCounter("bar", 0),
			request(500),
			requestHost("foo", 500),
			checkBackendCounter(1),
			checkBackendHostCounter("foo", 1),
			requestOpen,
			requestHost("foo", 500),
			checkBackendCounter(0),
			checkBackendHostCounter("foo", 1),
		},
	})
}

type retryAttemptTracker struct {
	base http.RoundTripper
	mu   sync.Mutex
	errs int
}

func (r *retryAttemptTracker) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.base.RoundTrip(req)
	if err != nil {
		r.mu.Lock()
		r.errs++
		r.mu.Unlock()
	}
	return resp, err
}

func (r *retryAttemptTracker) dialErrors() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.errs
}

func TestBreakerRetryableDialErrorCallsDoneOnce(t *testing.T) {
	tests := []struct {
		name        string
		settings    circuit.BreakerSettings
		retryStatus int
		reqs        int
		wantOpenAt  int
	}{
		{
			name: "consecutive breaker stays closed when retry returns 200",
			settings: circuit.BreakerSettings{
				Type:     circuit.ConsecutiveFailures,
				Failures: 1,
				Timeout:  10 * time.Second,
			},
			retryStatus: http.StatusOK,
			reqs:        4,
		},
		{
			name: "rate breaker stays closed when retry returns 200",
			settings: circuit.BreakerSettings{
				Type:     circuit.FailureRate,
				Window:   2,
				Failures: 1,
				Timeout:  10 * time.Second,
			},
			retryStatus: http.StatusOK,
			reqs:        4,
		},
		{
			name: "consecutive breaker counts retried 500 once",
			settings: circuit.BreakerSettings{
				Type:     circuit.ConsecutiveFailures,
				Failures: 2,
				Timeout:  10 * time.Second,
			},
			retryStatus: http.StatusInternalServerError,
			reqs:        3,
			wantOpenAt:  3,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.retryStatus)
			}))
			defer healthy.Close()

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			deadURL := "http://" + ln.Addr().String()
			_ = ln.Close()

			routes := eskip.MustParse(fmt.Sprintf(`r: * -> <roundRobin, %q, %q>;`, deadURL, healthy.URL))
			dc := testdataclient.New(routes)
			defer dc.Close()

			epReg := routing.NewEndpointRegistry(routing.RegistryOptions{})
			rt := routing.New(routing.Options{
				FilterRegistry:  builtin.MakeRegistry(),
				DataClients:     []routing.DataClient{dc},
				PostProcessors:  []routing.PostProcessor{loadbalancer.NewAlgorithmProvider(), epReg},
				SignalFirstLoad: true,
			})
			defer rt.Close()
			<-rt.FirstLoad()

			var tracker *retryAttemptTracker
			p := proxy.WithParams(proxy.Params{
				Routing:              rt,
				EndpointRegistry:     epReg,
				Flags:                proxy.PreserveHost,
				CircuitBreakers:      circuit.NewRegistry(tc.settings),
				CloseIdleConnsPeriod: -time.Second,
				CustomHttpRoundTripperWrap: func(base http.RoundTripper) http.RoundTripper {
					tracker = &retryAttemptTracker{base: base}
					return tracker
				},
			})
			defer p.Close()

			srv := httptest.NewServer(p)
			defer srv.Close()

			for i := 1; i <= tc.reqs; i++ {
				resp, err := http.Get(srv.URL + "/")
				if err != nil {
					t.Fatalf("req %d: %v", i, err)
				}
				_ = resp.Body.Close()

				if tc.wantOpenAt == i {
					if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("X-Circuit-Open") != "true" {
						t.Fatalf("req %d: expected circuit open 503, got %d (X-Circuit-Open=%q)", i, resp.StatusCode, resp.Header.Get("X-Circuit-Open"))
					}
					continue
				}
				if resp.StatusCode != tc.retryStatus {
					t.Fatalf("req %d: expected %d, got %d (X-Circuit-Open=%q)", i, tc.retryStatus, resp.StatusCode, resp.Header.Get("X-Circuit-Open"))
				}
			}

			if tracker.dialErrors() == 0 {
				t.Fatal("expected at least one retryable dial error during test")
			}
		})
	}
}
