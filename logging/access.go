package logging

import (
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/sirupsen/logrus"

	al "github.com/zalando/skipper/filters/accesslog"
	flowidFilter "github.com/zalando/skipper/filters/flowid"
	logFilter "github.com/zalando/skipper/filters/log"
)

const (
	dateFormat      = "02/Jan/2006:15:04:05 -0700"
	commonLogFormat = `%s - %s [%s] "%s %s %s" %d %d`
	// format:
	// remote_host - - [date] "method uri protocol" status response_size "referer" "user_agent"
	combinedLogFormat = commonLogFormat + ` "%s" "%s"`
	// We add the duration in ms, a requested host, a flow id, audit log and application id
	accessLogFormat = combinedLogFormat + " %d %s %s %s %s\n"
)

type accessLogFormatter struct {
	format string
}

// AccessEntry is the access log entry.
type AccessEntry struct {

	// Request from the client.
	Request *http.Request

	// StatusCode of the response.
	StatusCode int

	// ResponseSize in bytes.
	ResponseSize int64

	// Duration spent processing the request.
	Duration time.Duration

	// RequestTime that the request was received.
	RequestTime time.Time

	// AuthUser id of the authenticated user
	AuthUser string

	// Application id of the route
	Application string
}

type AccessLogger struct {
	log         *logrus.Logger
	stripQuery  bool
	defaultText bool
}

// strip port from addresses with hostname, ipv4 or ipv6
func stripPort(address string) string {
	if h, _, err := net.SplitHostPort(address); err == nil {
		return h
	}

	return address
}

// The remote host of the client. When the 'X-Forwarded-For'
// header is set, then its value is used as is.
func remoteHost(r *http.Request) string {
	ff := r.Header.Get("X-Forwarded-For")
	if ff != "" {
		result := make([]string, 0)
		for s := range strings.SplitSeq(ff, ", ") {
			addr, err := netip.ParseAddr(stripPort(s))
			if err != nil {
				continue // ignore bogus entries from XFF
			}
			result = append(result, addr.String())
		}
		return strings.Join(result, ", ")
	}
	return stripPort(r.RemoteAddr)
}

func omitWhitespace(h string) string {
	if h != "" {
		return h
	}
	return "-"
}

// escapeLogField escapes control characters, quotes, backslashes, and optionally spaces
// so untrusted request fields cannot forge newlines, break quoted fields, or split columns
// in text access logs. Returns s without allocating when no escaping is needed.
func escapeLogField(s string, escapeSpace bool) string {
	needsEscape := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f || c == '"' || c == '\\' || (escapeSpace && c == ' ') {
			needsEscape = true
			break
		}
	}
	if !needsEscape {
		return s
	}

	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case ' ':
			if escapeSpace {
				b.WriteString(`\x20`)
			} else {
				b.WriteByte(c)
			}
		default:
			if c < 0x20 || c == 0x7f {
				fmt.Fprintf(&b, `\x%02x`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	return b.String()
}

func formatTextField(key, val string) string {
	if val == "" {
		return "-"
	}
	switch key {
	case "timestamp":
		return val
	case "host", "method", "uri", "proto", "referer", "user-agent":
		return escapeLogField(val, false)
	default:
		// Unquoted space-delimited fields: auth-user, requested-host, flow-id, audit, application
		return escapeLogField(val, true)
	}
}

func (f *accessLogFormatter) Format(e *logrus.Entry) ([]byte, error) {
	if len(e.Data) == 0 && e.Message != "" {
		if e.Buffer == nil {
			return []byte(e.Message), nil
		}
		_, _ = e.Buffer.WriteString(e.Message)
		return e.Buffer.Bytes(), nil
	}

	keys := []string{
		"host", "auth-user", "timestamp", "method", "uri", "proto",
		"status", "response-size", "referer", "user-agent",
		"duration", "requested-host", "flow-id", "audit", "application"}

	values := make([]any, len(keys))
	for i, key := range keys {
		if s, ok := e.Data[key].(string); ok {
			values[i] = formatTextField(key, s)
		} else {
			values[i] = e.Data[key]
		}
	}

	return fmt.Appendf(nil, f.format, values...), nil
}

func stripQueryString(u string) string {
	if i := strings.IndexRune(u, '?'); i < 0 {
		return u
	} else {
		return u[:i]
	}
}

// maskQueryParams masks (i.e., hashing) specific query parameters in the provided request's URI.
// Returns the obfuscated URI.
func maskQueryParams(req *http.Request, maskedQueryParams map[string]struct{}) string {
	strippedURI := stripQueryString(req.RequestURI)

	params := req.URL.Query()
	for k := range maskedQueryParams {
		val := params.Get(k)
		if val == "" {
			continue
		}
		params.Set(k, fmt.Sprintf("%d", hash(val)))
	}

	return fmt.Sprintf("%s?%s", strippedURI, params.Encode())
}

func hash(val string) uint64 {
	return xxhash.Sum64String(val)
}

// LogAccess logs an access event in Apache combined log format (with a minor customization with the duration).
// Additional allows to provide extra data that may be also logged, depending on the specific log format.
func (alog *AccessLogger) LogAccess(entry *AccessEntry, additional map[string]any) {
	if entry == nil {
		return
	}

	host := ""
	method := ""
	uri := ""
	proto := ""
	referer := ""
	userAgent := ""
	requestedHost := ""
	flowID := ""
	auditHeader := ""

	ts := entry.RequestTime.Format(dateFormat)
	status := entry.StatusCode
	responseSize := entry.ResponseSize
	duration := int64(entry.Duration / time.Millisecond)
	authUser := entry.AuthUser
	application := entry.Application

	if entry.Request != nil {
		host = remoteHost(entry.Request)
		method = entry.Request.Method
		proto = entry.Request.Proto
		referer = entry.Request.Referer()
		userAgent = entry.Request.UserAgent()
		requestedHost = entry.Request.Host
		flowID = entry.Request.Header.Get(flowidFilter.HeaderName)

		uri = entry.Request.RequestURI
		if alog.stripQuery {
			uri = stripQueryString(uri)
		} else if keys, ok := additional[al.KeyMaskedQueryParams].(map[string]struct{}); ok && len(keys) > 0 {
			uri = maskQueryParams(entry.Request, keys)
		}

		auditHeader = entry.Request.Header.Get(logFilter.UnverifiedAuditHeader)
	}

	if alog.defaultText && len(additional) == 0 {
		message := fmt.Sprintf(
			accessLogFormat,
			omitWhitespace(escapeLogField(host, false)),
			omitWhitespace(escapeLogField(authUser, true)),
			omitWhitespace(ts),
			omitWhitespace(escapeLogField(method, false)),
			omitWhitespace(escapeLogField(uri, false)),
			omitWhitespace(escapeLogField(proto, false)),
			status,
			responseSize,
			omitWhitespace(escapeLogField(referer, false)),
			omitWhitespace(escapeLogField(userAgent, false)),
			duration,
			omitWhitespace(escapeLogField(requestedHost, true)),
			omitWhitespace(escapeLogField(flowID, true)),
			omitWhitespace(escapeLogField(auditHeader, true)),
			omitWhitespace(escapeLogField(application, true)),
		)
		if entry.Request != nil {
			alog.log.WithContext(entry.Request.Context()).Info(message)
		} else {
			alog.log.Info(message)
		}
		return
	}

	logData := logrus.Fields{
		"timestamp":      ts,
		"host":           host,
		"method":         method,
		"uri":            uri,
		"proto":          proto,
		"referer":        referer,
		"user-agent":     userAgent,
		"status":         status,
		"response-size":  responseSize,
		"requested-host": requestedHost,
		"duration":       duration,
		"flow-id":        flowID,
		"audit":          auditHeader,
		"auth-user":      authUser,
		"application":    application,
	}

	delete(additional, al.KeyMaskedQueryParams)

	maps.Copy(logData, additional)

	logEntry := alog.log.WithFields(logData)
	if entry.Request != nil {
		logEntry = logEntry.WithContext(entry.Request.Context())
	}
	logEntry.Infoln()
}
