package logging

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	al "github.com/zalando/skipper/filters/accesslog"
	logFilter "github.com/zalando/skipper/filters/log"
)

const logOutput = `127.0.0.1 - - [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.1" 418 2326 "-" "-" 42 example.com - - -`
const logJSONOutput = `{"application":"","audit":"","auth-user":"","duration":42,"flow-id":"","host":"127.0.0.1","level":"info","method":"GET","msg":"","proto":"HTTP/1.1","referer":"","requested-host":"example.com","response-size":2326,"status":418,"timestamp":"10/Oct/2000:13:55:36 -0700","uri":"/apache_pb.gif","user-agent":""}`
const logExtendedJSONOutput = `{"application":"","audit":"","auth-user":"","duration":42,"extra":"extra","flow-id":"","host":"127.0.0.1","level":"info","method":"GET","msg":"","proto":"HTTP/1.1","referer":"","requested-host":"example.com","response-size":2326,"status":418,"timestamp":"10/Oct/2000:13:55:36 -0700","uri":"/apache_pb.gif","user-agent":""}`

type accessCustomFormatter struct{}
type accessLogContextKey struct{}

type accessEntryHook struct {
	context   context.Context
	status    any
	hasStatus bool
}

func (h *accessEntryHook) Levels() []logrus.Level { return []logrus.Level{logrus.InfoLevel} }
func (h *accessEntryHook) Fire(entry *logrus.Entry) error {
	h.context = entry.Context
	h.status, h.hasStatus = entry.Data["status"]
	return nil
}

func (c accessCustomFormatter) Format(entry *logrus.Entry) ([]byte, error) {

	if entry.Context != nil {
		if traceID, ok := entry.Context.Value(accessLogContextKey{}).(string); ok {
			return fmt.Appendf(nil, "%s\n", traceID), nil
		}
	}
	return fmt.Appendf(nil, "%s\n", entry.Message), nil
}

func testRequest(params url.Values) *http.Request {
	r, _ := http.NewRequest("GET", "http://frank@example.com", nil)
	r.RequestURI = "/apache_pb.gif"
	r.RemoteAddr = "127.0.0.1"

	if params != nil {
		r.URL.RawQuery = params.Encode()
	}

	return r
}

func testDate() time.Time {
	l := time.FixedZone("foo", -7*3600)
	return time.Date(2000, 10, 10, 13, 55, 36, 0, l)
}

func testAccessEntry() *AccessEntry {
	return &AccessEntry{
		Request:      testRequest(nil),
		ResponseSize: 2326,
		StatusCode:   http.StatusTeapot,
		RequestTime:  testDate(),
		Duration:     42 * time.Millisecond,
		AuthUser:     ""}
}

func testAccessEntryWithQueryParameters(params url.Values) *AccessEntry {
	testAccessEntry := testAccessEntry()
	testAccessEntry.Request = testRequest(params)

	return testAccessEntry
}

func testAccessLog(t *testing.T, entry *AccessEntry, expectedOutput string, o Options) {
	testAccessLogExtended(t, entry, nil, expectedOutput, o)
}

func testAccessLogExtended(t *testing.T, entry *AccessEntry,
	additional map[string]any,
	expectedOutput string,
	o Options,
) {
	var buf bytes.Buffer
	o.AccessLogOutput = &buf
	lg := NewAccessLogger(o)
	lg.LogAccess(entry, additional)
	got := buf.String()
	if got != "" {
		got = got[:len(got)-1]
	}

	if got != expectedOutput {
		t.Error("got wrong access log.")
		t.Log("got     :", got)
		t.Log("expected:", expectedOutput)
	}
}

func testAccessLogDefault(t *testing.T, entry *AccessEntry, expectedOutput string) {
	testAccessLog(t, entry, expectedOutput, Options{})
}

func TestAccessLogWithContext(t *testing.T) {
	entry := testAccessEntry()
	traceID := "c4ddfe9d-a0d3-4afb-bf26-24b9588731a0"
	entry.Request = entry.Request.WithContext(context.WithValue(entry.Request.Context(), accessLogContextKey{}, traceID))
	expectedOutput := traceID

	var buf bytes.Buffer
	o := Options{
		AccessLogOutput:    &buf,
		AccessLogFormatter: &accessCustomFormatter{},
	}

	testAccessLog(t, entry, expectedOutput, o)
}

func TestAccessLogFormatFull(t *testing.T) {
	testAccessLogDefault(t, testAccessEntry(), logOutput)
}

func TestAccessLogDefaultRetainsRequestContext(t *testing.T) {
	entry := testAccessEntry()
	ctx := context.WithValue(entry.Request.Context(), accessLogContextKey{}, "default-text")
	entry.Request = entry.Request.WithContext(ctx)

	var buf bytes.Buffer
	logger := NewAccessLogger(Options{AccessLogOutput: &buf})
	hook := &accessEntryHook{}
	logger.log.AddHook(hook)
	logger.LogAccess(entry, nil)

	if hook.context != ctx {
		t.Fatal("access log entry did not keep the incoming request context")
	}
	if got := buf.Bytes(); len(got) == 0 || got[len(got)-1] != '\n' {
		t.Fatalf("access log line has no newline: %q", got)
	}
}

func TestAccessLogFormatJSON(t *testing.T) {
	testAccessLog(t, testAccessEntry(), logJSONOutput, Options{AccessLogJSONEnabled: true})
}

func TestAccessLogFormatJSONWithAdditionalData(t *testing.T) {
	testAccessLogExtended(t, testAccessEntry(), map[string]any{"extra": "extra"}, logExtendedJSONOutput, Options{AccessLogJSONEnabled: true})
}

func TestAccessLogFormatJSONWithMaskedQueryParameters(t *testing.T) {
	additional := map[string]any{al.KeyMaskedQueryParams: map[string]struct{}{"foo": {}}}

	params := url.Values{}
	params.Add("foo", "bar")
	testAccessLogExtended(t,
		testAccessEntryWithQueryParameters(params),
		additional,
		`{"application":"","audit":"","auth-user":"","duration":42,"flow-id":"","host":"127.0.0.1","level":"info","method":"GET","msg":"","proto":"HTTP/1.1","referer":"","requested-host":"example.com","response-size":2326,"status":418,"timestamp":"10/Oct/2000:13:55:36 -0700","uri":"/apache_pb.gif?foo=5234164152756840025","user-agent":""}`,
		Options{AccessLogJSONEnabled: true},
	)
}

func TestAccessLogDefaultWithAdditionalData(t *testing.T) {
	entry := testAccessEntryWithQueryParameters(url.Values{"foo": {"bar"}})
	additional := map[string]any{
		al.KeyMaskedQueryParams: map[string]struct{}{"foo": {}},
		"status":                http.StatusCreated,
		"response-size":         int64(10),
	}

	var buf bytes.Buffer
	logger := NewAccessLogger(Options{AccessLogOutput: &buf})
	logger.LogAccess(entry, additional)

	if _, ok := additional[al.KeyMaskedQueryParams]; ok {
		t.Fatal("masked query data was not removed from the supplemental map")
	}

	const want = `127.0.0.1 - - [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif?foo=5234164152756840025 HTTP/1.1" 201 10 "-" "-" 42 example.com - - -` + "\n"
	if got := buf.String(); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestAccessLogDefaultRejectsUnsupportedAdditionalValue(t *testing.T) {
	var buf bytes.Buffer
	logger := NewAccessLogger(Options{AccessLogOutput: &buf})
	hook := &accessEntryHook{}
	logger.log.AddHook(hook)
	logger.LogAccess(testAccessEntry(), map[string]any{"status": func() {}})

	if hook.hasStatus {
		t.Fatalf("unsupported status value reached the log entry: %v", hook.status)
	}
	if got := buf.Bytes(); len(got) == 0 || got[len(got)-1] != '\n' {
		t.Fatalf("access log line has no newline: %q", got)
	}
}

func TestAccessLogIgnoresEmptyEntry(t *testing.T) {
	testAccessLogDefault(t, nil, "")
}

func TestNoPanicOnMissingRequest(t *testing.T) {
	entry := testAccessEntry()
	entry.Request = nil
	testAccessLogDefault(
		t,
		entry,
		`- - - [10/Oct/2000:13:55:36 -0700] "- - -" 418 2326 "-" "-" 42 - - - -`,
	)
}

func TestUseXForwarded(t *testing.T) {
	entry := testAccessEntry()
	entry.Request.Header.Set("X-Forwarded-For", "192.168.3.3")
	testAccessLogDefault(
		t,
		entry,
		`192.168.3.3 - - [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.1" 418 2326 "-" "-" 42 example.com - - -`,
	)
}

func TestUseXForwardedList(t *testing.T) {
	entry := testAccessEntry()
	entry.Request.Header.Set("X-Forwarded-For", "192.168.3.3, 192.168.4.4")
	testAccessLogDefault(
		t,
		entry,
		`192.168.3.3, 192.168.4.4 - - [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.1" 418 2326 "-" "-" 42 example.com - - -`,
	)
}

func TestUseXForwardedListLiteral(t *testing.T) {
	entry := testAccessEntry()
	entry.Request.Header.Set("X-Forwarded-For", "192.168.3.3:80, 192.168.4.4")
	testAccessLogDefault(
		t,
		entry,
		`192.168.3.3, 192.168.4.4 - - [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.1" 418 2326 "-" "-" 42 example.com - - -`,
	)
}

func TestUseXForwardedJSON(t *testing.T) {
	entry := testAccessEntry()
	entry.Request.Header.Set("X-Forwarded-For", "192.168.3.3")
	testAccessLog(
		t,
		entry,
		`{"application":"","audit":"","auth-user":"","duration":42,"flow-id":"","host":"192.168.3.3","level":"info","method":"GET","msg":"","proto":"HTTP/1.1","referer":"","requested-host":"example.com","response-size":2326,"status":418,"timestamp":"10/Oct/2000:13:55:36 -0700","uri":"/apache_pb.gif","user-agent":""}`,
		Options{AccessLogJSONEnabled: true},
	)
}

func TestPortFwd4(t *testing.T) {
	entry := testAccessEntry()
	entry.Request.Header.Set("X-Forwarded-For", "192.168.3.3:6969")
	testAccessLogDefault(
		t,
		entry,
		`192.168.3.3 - - [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.1" 418 2326 "-" "-" 42 example.com - - -`,
	)
}

func TestPortFwd4LogPoisoning(t *testing.T) {
	entry := testAccessEntry()
	entry.Request.Header.Set("X-Forwarded-For", "helloworld, 192.168.3.3:6969")
	testAccessLogDefault(
		t,
		entry,
		`192.168.3.3 - - [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.1" 418 2326 "-" "-" 42 example.com - - -`,
	)
}

func TestPortFwd6LogPoisoning(t *testing.T) {
	entry := testAccessEntry()
	entry.Request.Header.Set("X-Forwarded-For", "helloworld, [2001:db8:85a3:8d3:1319:8a2e:370:7348]:1234")
	testAccessLogDefault(
		t,
		entry,
		`2001:db8:85a3:8d3:1319:8a2e:370:7348 - - [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.1" 418 2326 "-" "-" 42 example.com - - -`,
	)
}

func TestPortFwd4JSON(t *testing.T) {
	entry := testAccessEntry()
	entry.Request.Header.Set("X-Forwarded-For", "192.168.3.3:6969")
	testAccessLog(
		t, entry,
		`{"application":"","audit":"","auth-user":"","duration":42,"flow-id":"","host":"192.168.3.3","level":"info","method":"GET","msg":"","proto":"HTTP/1.1","referer":"","requested-host":"example.com","response-size":2326,"status":418,"timestamp":"10/Oct/2000:13:55:36 -0700","uri":"/apache_pb.gif","user-agent":""}`,
		Options{AccessLogJSONEnabled: true},
	)
}

func TestStripPortNoFwd4(t *testing.T) {
	entry := testAccessEntry()
	entry.Request.RemoteAddr = "192.168.3.3:6969"
	testAccessLogDefault(
		t,
		entry,
		`192.168.3.3 - - [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.1" 418 2326 "-" "-" 42 example.com - - -`,
	)
}

func TestMissingHostFallback(t *testing.T) {
	entry := testAccessEntry()
	entry.Request.RemoteAddr = ""
	testAccessLogDefault(
		t,
		entry,
		`- - - [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.1" 418 2326 "-" "-" 42 example.com - - -`,
	)
}

func TestMissingHostFallbackJSON(t *testing.T) {
	entry := testAccessEntry()
	entry.Request.RemoteAddr = ""
	testAccessLog(
		t,
		entry,
		`{"application":"","audit":"","auth-user":"","duration":42,"flow-id":"","host":"","level":"info","method":"GET","msg":"","proto":"HTTP/1.1","referer":"","requested-host":"example.com","response-size":2326,"status":418,"timestamp":"10/Oct/2000:13:55:36 -0700","uri":"/apache_pb.gif","user-agent":""}`,
		Options{AccessLogJSONEnabled: true},
	)
}

func TestPresentFlowId(t *testing.T) {
	entry := testAccessEntry()
	entry.Request.Header.Set("X-Flow-Id", "sometestflowid")
	testAccessLogDefault(
		t,
		entry,
		`127.0.0.1 - - [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.1" 418 2326 "-" "-" 42 example.com sometestflowid - -`)
}

func TestPresentFlowIdJSON(t *testing.T) {
	entry := testAccessEntry()
	entry.Request.Header.Set("X-Flow-Id", "sometestflowid")
	testAccessLog(
		t,
		entry,
		`{"application":"","audit":"","auth-user":"","duration":42,"flow-id":"sometestflowid","host":"127.0.0.1","level":"info","method":"GET","msg":"","proto":"HTTP/1.1","referer":"","requested-host":"example.com","response-size":2326,"status":418,"timestamp":"10/Oct/2000:13:55:36 -0700","uri":"/apache_pb.gif","user-agent":""}`,
		Options{AccessLogJSONEnabled: true},
	)
}

func TestPresentAuthUser(t *testing.T) {
	entry := testAccessEntry()
	entry.AuthUser = "jsmith"
	testAccessLogDefault(
		t,
		entry,
		`127.0.0.1 - jsmith [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.1" 418 2326 "-" "-" 42 example.com - - -`)
}

func TestPresentAuthUserJSON(t *testing.T) {
	entry := testAccessEntry()
	entry.AuthUser = "jsmith"
	testAccessLog(
		t,
		entry,
		`{"application":"","audit":"","auth-user":"jsmith","duration":42,"flow-id":"","host":"127.0.0.1","level":"info","method":"GET","msg":"","proto":"HTTP/1.1","referer":"","requested-host":"example.com","response-size":2326,"status":418,"timestamp":"10/Oct/2000:13:55:36 -0700","uri":"/apache_pb.gif","user-agent":""}`,
		Options{AccessLogJSONEnabled: true},
	)
}

func TestPresentAudit(t *testing.T) {
	entry := testAccessEntry()
	entry.Request.Header.Set(logFilter.UnverifiedAuditHeader, "c4ddfe9d-a0d3-4afb-bf26-24b9588731a0")
	testAccessLogDefault(
		t,
		entry,
		`127.0.0.1 - - [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.1" 418 2326 "-" "-" 42 example.com - c4ddfe9d-a0d3-4afb-bf26-24b9588731a0 -`,
	)
}

func TestPresentAuditJSON(t *testing.T) {
	entry := testAccessEntry()
	entry.Request.Header.Set(logFilter.UnverifiedAuditHeader, "c4ddfe9d-a0d3-4afb-bf26-24b9588731a0")
	testAccessLog(
		t,
		entry,
		`{"application":"","audit":"c4ddfe9d-a0d3-4afb-bf26-24b9588731a0","auth-user":"","duration":42,"flow-id":"","host":"127.0.0.1","level":"info","method":"GET","msg":"","proto":"HTTP/1.1","referer":"","requested-host":"example.com","response-size":2326,"status":418,"timestamp":"10/Oct/2000:13:55:36 -0700","uri":"/apache_pb.gif","user-agent":""}`,
		Options{AccessLogJSONEnabled: true},
	)
}

func TestPresentAuditJSONWithCustomFormatter(t *testing.T) {
	entry := testAccessEntry()
	entry.Request.Header.Set(logFilter.UnverifiedAuditHeader, "c4ddfe9d-a0d3-4afb-bf26-24b9588731a0")
	jsonFormatter := &logrus.JSONFormatter{
		DisableTimestamp: true,
		FieldMap: logrus.FieldMap{
			logrus.FieldKeyLevel: "my_level",
			logrus.FieldKeyMsg:   "my_message",
		}}
	testAccessLog(
		t,
		entry,
		`{"application":"","audit":"c4ddfe9d-a0d3-4afb-bf26-24b9588731a0","auth-user":"","duration":42,"flow-id":"","host":"127.0.0.1","method":"GET","my_level":"info","my_message":"","proto":"HTTP/1.1","referer":"","requested-host":"example.com","response-size":2326,"status":418,"timestamp":"10/Oct/2000:13:55:36 -0700","uri":"/apache_pb.gif","user-agent":""}`,
		Options{AccessLogJSONEnabled: true, AccessLogJsonFormatter: jsonFormatter},
	)
}

func TestAccessLogStripQuery(t *testing.T) {
	entry := testAccessEntry()
	entry.Request.RequestURI += "?foo=bar"
	testAccessLog(t, entry, logOutput, Options{AccessLogStripQuery: true})
}

func TestPresentApplicationText(t *testing.T) {
	entry := testAccessEntry()
	entry.Application = "my-service"
	testAccessLogDefault(
		t,
		entry,
		`127.0.0.1 - - [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.1" 418 2326 "-" "-" 42 example.com - - my-service`,
	)
}

func TestPresentApplicationJSON(t *testing.T) {
	entry := testAccessEntry()
	entry.Application = "my-service"
	testAccessLog(
		t,
		entry,
		`{"application":"my-service","audit":"","auth-user":"","duration":42,"flow-id":"","host":"127.0.0.1","level":"info","method":"GET","msg":"","proto":"HTTP/1.1","referer":"","requested-host":"example.com","response-size":2326,"status":418,"timestamp":"10/Oct/2000:13:55:36 -0700","uri":"/apache_pb.gif","user-agent":""}`,
		Options{AccessLogJSONEnabled: true},
	)
}

func TestAccessLogTextInjectionEscaping(t *testing.T) {
	testCases := []struct {
		name       string
		setup      func(*AccessEntry)
		additional map[string]any
		want       string
	}{
		{
			name: "user-agent with newline, carriage return, quote, backslash, and control chars",
			setup: func(e *AccessEntry) {
				e.Request.Header.Set("User-Agent", "Mozilla/5.0\n127.0.0.1 - admin [10/Oct/2000:13:55:36 -0700] \"DELETE /users HTTP/1.1\" 200 0\r\t\"evil\\agent\x1b[31m")
			},
			want: `127.0.0.1 - - [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.1" 418 2326 "-" "Mozilla/5.0\n127.0.0.1 - admin [10/Oct/2000:13:55:36 -0700] \"DELETE /users HTTP/1.1\" 200 0\r\t\"evil\\agent\x1b[31m" 42 example.com - - -`,
		},
		{
			name: "referer with newline and quote breakout",
			setup: func(e *AccessEntry) {
				e.Request.Header.Set("Referer", "https://evil.example/\n\" 200 0 \"-\" \"fake")
			},
			want: `127.0.0.1 - - [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.1" 418 2326 "https://evil.example/\n\" 200 0 \"-\" \"fake" "-" 42 example.com - - -`,
		},
		{
			name: "request uri with newline and quote",
			setup: func(e *AccessEntry) {
				e.Request.RequestURI = "/foo\nbar\"baz"
			},
			want: `127.0.0.1 - - [10/Oct/2000:13:55:36 -0700] "GET /foo\nbar\"baz HTTP/1.1" 418 2326 "-" "-" 42 example.com - - -`,
		},
		{
			name: "unquoted fields escape spaces and newlines to prevent column splitting",
			setup: func(e *AccessEntry) {
				e.AuthUser = "alice\nbob smith"
				e.Request.Host = "example.com\nforged"
				e.Request.Header.Set("X-Flow-Id", "flow 123\ninjected")
				e.Request.Header.Set(logFilter.UnverifiedAuditHeader, "audit\tval\x7f")
				e.Application = "app name\r\n"
			},
			want: `127.0.0.1 - alice\nbob\x20smith [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.1" 418 2326 "-" "-" 42 example.com\nforged flow\x20123\ninjected audit\tval\x7f app\x20name\r\n`,
		},
		{
			name: "formatter path with additional data also escapes injected fields",
			setup: func(e *AccessEntry) {
				e.Request.Header.Set("User-Agent", "agent\nforged")
				e.Request.Header.Set("X-Flow-Id", "id with space\nline2")
			},
			additional: map[string]any{"extra": "ignored-in-default-text"},
			want:       `127.0.0.1 - - [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.1" 418 2326 "-" "agent\nforged" 42 example.com id\x20with\x20space\nline2 - -`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			entry := testAccessEntry()
			tc.setup(entry)

			var buf bytes.Buffer
			logger := NewAccessLogger(Options{AccessLogOutput: &buf})
			logger.LogAccess(entry, tc.additional)

			raw := buf.String()
			if strings.Count(raw, "\n") != 1 || !strings.HasSuffix(raw, "\n") {
				t.Fatalf("expected exactly one trailing newline, got %q", raw)
			}
			got := strings.TrimSuffix(raw, "\n")
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
