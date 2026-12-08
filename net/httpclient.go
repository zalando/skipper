package net

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/zalando/skipper/logging"
	"github.com/zalando/skipper/secrets"
)

const (
	defaultIdleConnTimeout = 30 * time.Second
	defaultRefreshInterval = 5 * time.Minute

	SpanKindClient = "client"

	EndEvent   = "end"
	StartEvent = "start"

	ClientTraceDNS            = "DNS"
	ClientTraceConnect        = "connect"
	ClientTraceTLS            = "TLS"
	ClientTraceGetConn        = "get_conn"
	ClientTraceGot100Continue = "got_100_continue"
	ClientTraceWroteHeaders   = "wrote_headers"
	ClientTraceWroteRequest   = "wrote_request"
	ClientTraceGotFirstByte   = "got_first_byte"
)

type clientTraceTimeT int

const clientTraceTime clientTraceTimeT = 1

type CertReloader struct {
	cert        atomic.Pointer[tls.Certificate]
	sp          *secrets.SecretPaths
	certFile    string
	keyFile     string
	lastCertPEM []byte
	lastKeyPEM  []byte
	quit        chan struct{}
	once        sync.Once
	log         logging.Logger
}

// NewCertReloader reads cert and key from provided files and starts
// an update loop that every interval reads the files. If cert or
// key changed and are valid it will swap the data, such that
// GetClientCertificate returns the new rotated *tls.Certificate.
// You have to use Close() in order to not leak a goroutine.
func NewCertReloader(certFile, keyFile string, interval time.Duration, log logging.Logger) (*CertReloader, error) {
	sp := secrets.NewSecretPaths(interval)
	if err := sp.Add(certFile); err != nil {
		sp.Close()
		return nil, fmt.Errorf("cert file: %w", err)
	}
	if err := sp.Add(keyFile); err != nil {
		sp.Close()
		return nil, fmt.Errorf("key file: %w", err)
	}
	certPEM, ok := sp.GetSecret(certFile)
	if !ok {
		sp.Close()
		return nil, fmt.Errorf("cert file not found: %s", certFile)
	}
	keyPEM, ok := sp.GetSecret(keyFile)
	if !ok {
		sp.Close()
		return nil, fmt.Errorf("key file not found: %s", keyFile)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		sp.Close()
		return nil, fmt.Errorf("initial key pair: %w", err)
	}
	cr := &CertReloader{
		sp:          sp,
		certFile:    certFile,
		keyFile:     keyFile,
		lastCertPEM: certPEM,
		lastKeyPEM:  keyPEM,
		quit:        make(chan struct{}),
		log:         log,
	}
	cr.cert.Store(&cert)
	go cr.refreshLoop(interval)
	return cr, nil
}

func (cr *CertReloader) refreshLoop(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			cr.reload()
		case <-cr.quit:
			return
		}
	}
}

func (cr *CertReloader) reload() {
	certPEM, certOK := cr.sp.GetSecret(cr.certFile)
	keyPEM, keyOK := cr.sp.GetSecret(cr.keyFile)
	if !certOK || !keyOK {
		return
	}
	if bytes.Equal(certPEM, cr.lastCertPEM) && bytes.Equal(keyPEM, cr.lastKeyPEM) {
		return
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		cr.log.Errorf("certReloader: Failed to parse key pair: %v", err)
		return
	}
	cr.lastCertPEM = certPEM
	cr.lastKeyPEM = keyPEM
	cr.log.Info("certReloader: updated cert")
	cr.cert.Store(&cert)
}

// GetClientCertificate returns the tls.Certificate and can be used as
// tls.Config.GetClientCertificate to get rotated client certs.
func (cr *CertReloader) GetClientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	return cr.cert.Load(), nil
}

// Close stops all background goroutines.
func (cr *CertReloader) Close() {
	cr.once.Do(func() {
		close(cr.quit)
		cr.sp.Close()
	})
}

// Client adds additional features like Bearer token injection, and
// OpenTelemetry tracing to the wrapped http.Client with the same interface as
// http.Client from the stdlib.
type Client struct {
	once   sync.Once
	client http.Client
	tr     *Transport
	sr     secrets.SecretsReader
	cr     *CertReloader
}

// NewClient creates a wrapped http.Client and uses Transport to
// support OpenTelemetry tracing. On teardown you have to use Close() to
// not leak a goroutine.
//
// If secrets.SecretsReader is nil, but BearerTokenFile is not empty
// string, it creates StaticDelegateSecret with a wrapped
// secrets.SecretPaths, which can be used with Kubernetes secrets to
// read from the secret and automatically update Bearer token.
func NewClient(o Options) *Client {
	if o.Log == nil {
		o.Log = &logging.DefaultLog{}
	}

	tr := NewTransport(o)

	sr := o.SecretsReader
	if sr == nil && o.BearerTokenFile != "" {
		if o.BearerTokenRefreshInterval == 0 {
			o.BearerTokenRefreshInterval = defaultRefreshInterval
		}
		sp := secrets.NewSecretPaths(o.BearerTokenRefreshInterval)
		if err := sp.Add(o.BearerTokenFile); err != nil {
			o.Log.Errorf("Failed to read secret: %v", err)
		}
		sr = secrets.NewStaticDelegateSecret(sp, o.BearerTokenFile)
	}

	var cr *CertReloader
	if o.CertFile != "" && o.KeyFile != "" && o.Transport == nil {
		if o.CertRefreshInterval == 0 {
			if o.BearerTokenRefreshInterval != 0 {
				o.CertRefreshInterval = o.BearerTokenRefreshInterval
			} else {
				o.CertRefreshInterval = defaultRefreshInterval
			}
		}
		var err error
		cr, err = NewCertReloader(o.CertFile, o.KeyFile, o.CertRefreshInterval, o.Log)
		if err != nil {
			o.Log.Errorf("Failed to initialize cert reloader: %v", err)
		} else {
			tr.tr.TLSClientConfig = &tls.Config{
				RootCAs:              o.RootCAs,
				GetClientCertificate: cr.GetClientCertificate,
			}
		}
	}

	c := &Client{
		once: sync.Once{},
		client: http.Client{
			Timeout:       o.Timeout,
			Transport:     tr,
			CheckRedirect: o.CheckRedirect,
		},
		tr: tr,
		sr: sr,
		cr: cr,
	}

	return c
}

func (c *Client) Close() {
	c.once.Do(func() {
		c.tr.Close()
		if c.sr != nil {
			c.sr.Close()
		}
		if c.cr != nil {
			c.cr.Close()
		}
	})
}

func (c *Client) Head(url string) (*http.Response, error) {
	req, err := http.NewRequest("HEAD", url, nil)
	if err != nil {
		return nil, err
	}

	return c.Do(req)
}

func (c *Client) Get(url string) (*http.Response, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	return c.Do(req)
}

func (c *Client) Post(url, contentType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest("POST", url, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)

	return c.Do(req)
}

func (c *Client) PostForm(url string, data url.Values) (*http.Response, error) {
	return c.Post(url, "application/x-www-form-urlencoded", strings.NewReader(data.Encode()))
}

// Do delegates the given http.Request to the underlying http.Client
// and adds a Bearer token to the authorization header, if Client has
// a secrets.SecretsReader and the request does not contain an
// Authorization header.
func (c *Client) Do(req *http.Request) (*http.Response, error) {
	if c.sr != nil && req.Header.Get("Authorization") == "" {
		if b, ok := c.sr.GetSecret(req.URL.String()); ok {
			req.Header.Set("Authorization", "Bearer "+string(b))
		}
	}
	return c.client.Do(req)
}

// CloseIdleConnections delegates the call to the underlying
// http.Client.
func (c *Client) CloseIdleConnections() {
	c.client.CloseIdleConnections()
}

// Options are mostly passed to the http.Transport of the same
// name. Options.Timeout can be used as default for all timeouts, that
// are not set. You can pass an OpenTelemetry trace.Tracer
// https://pkg.go.dev/go.opentelemetry.io/otel/trace#Tracer,
// which can be nil to get a no-op tracer.
type Options struct {
	// Transport see https://golang.org/pkg/net/http/#Transport
	// In case Transport is not nil, the Transport arguments are used below.
	Transport *http.Transport
	// CheckRedirect see https://golang.org/pkg/net/http/#Client
	CheckRedirect func(req *http.Request, via []*http.Request) error
	// Proxy see https://golang.org/pkg/net/http/#Transport.Proxy
	Proxy func(req *http.Request) (*url.URL, error)
	// DisableKeepAlives see https://golang.org/pkg/net/http/#Transport.DisableKeepAlives
	DisableKeepAlives bool
	// DisableCompression see https://golang.org/pkg/net/http/#Transport.DisableCompression
	DisableCompression bool
	// ForceAttemptHTTP2 see https://golang.org/pkg/net/http/#Transport.ForceAttemptHTTP2
	ForceAttemptHTTP2 bool
	// EnableH2c enables h2c (HTTP/2 cleartext). When set, http:// connections
	// use HTTP/2 without TLS. Distinct from ForceAttemptHTTP2 (TLS-only).
	EnableH2c bool
	// MaxIdleConns see https://golang.org/pkg/net/http/#Transport.MaxIdleConns
	MaxIdleConns int
	// MaxIdleConnsPerHost see https://golang.org/pkg/net/http/#Transport.MaxIdleConnsPerHost
	MaxIdleConnsPerHost int
	// MaxConnsPerHost see https://golang.org/pkg/net/http/#Transport.MaxConnsPerHost
	MaxConnsPerHost int
	// WriteBufferSize see https://golang.org/pkg/net/http/#Transport.WriteBufferSize
	WriteBufferSize int
	// ReadBufferSize see https://golang.org/pkg/net/http/#Transport.ReadBufferSize
	ReadBufferSize int
	// MaxResponseHeaderBytes see
	// https://golang.org/pkg/net/http/#Transport.MaxResponseHeaderBytes
	MaxResponseHeaderBytes int64
	// Timeout sets all Timeouts, that are set to 0 to the given
	// value. Basically it's the default timeout value.
	Timeout time.Duration
	// TLSHandshakeTimeout see
	// https://golang.org/pkg/net/http/#Transport.TLSHandshakeTimeout,
	// if not set or set to 0, its using Options.Timeout.
	TLSHandshakeTimeout time.Duration
	// IdleConnTimeout see
	// https://golang.org/pkg/net/http/#Transport.IdleConnTimeout,
	// if not set or set to 0, its using Options.Timeout.
	IdleConnTimeout time.Duration
	// ResponseHeaderTimeout see
	// https://golang.org/pkg/net/http/#Transport.ResponseHeaderTimeout,
	// if not set or set to 0, its using Options.Timeout.
	ResponseHeaderTimeout time.Duration
	// ExpectContinueTimeout see
	// https://golang.org/pkg/net/http/#Transport.ExpectContinueTimeout,
	// if not set or set to 0, its using Options.Timeout.
	ExpectContinueTimeout time.Duration

	// Tracer instance, can be nil to not enable tracing
	Tracer trace.Tracer
	// Propagator injects trace context into outgoing HTTP request headers.
	// Defaults to otel.GetTextMapPropagator() when nil.
	Propagator propagation.TextMapPropagator
	// TracingComponentTag sets component tag for all requests
	TracingComponentTag string
	// TracingSpanName sets span name for all requests
	TracingSpanName string
	// TracingEventsByTag is used to propagate measurements by
	// OTel attributes instead of span events. Span events
	// is the default. Some tracing providers have higher costs
	// for events, others for attributes, so choose based on your
	// needs.
	TracingEventsByTag bool

	// BearerTokenFile injects bearer token read from file, which
	// file path is the given string. In case SecretsReader is
	// provided, BearerTokenFile will be ignored.
	BearerTokenFile string
	// BearerTokenRefreshInterval refresh bearer from
	// BearerTokenFile. In case SecretsReader is provided,
	// BearerTokenFile will be ignored.
	BearerTokenRefreshInterval time.Duration
	// SecretsReader is used to read and refresh bearer tokens
	SecretsReader secrets.SecretsReader

	// CertFile is the path to a PEM-encoded client certificate for mTLS.
	// Must be set together with KeyFile. Ignored when Transport is non-nil.
	CertFile string
	// KeyFile is the path to a PEM-encoded private key for mTLS.
	// Must be set together with CertFile. Ignored when Transport is non-nil.
	KeyFile string
	// CertRefreshInterval is how often CertFile/KeyFile are re-read.
	// Defaults to BearerTokenRefreshInterval, or 5 minutes if both are zero.
	CertRefreshInterval time.Duration
	// RootCAs to pass as part of the TLSClientConfig to the underlying http.Transport
	RootCAs *x509.CertPool

	// InsecureSkipVerify disables TLS certificate verification for backend connections.
	// Ignored when Transport is non-nil.
	InsecureSkipVerify bool

	// Log is used for error logging
	Log logging.Logger

	// BeforeSend is a hook function that runs just before executing RoundTrip(*http.Request)
	BeforeSend func(*http.Request)
	// AfterResponse is a hook function that runs just after executing RoundTrip(*http.Request)
	AfterResponse func(*http.Response, error)
}

// Transport wraps an http.Transport and adds support for tracing and
// bearerToken injection.
type Transport struct {
	once             sync.Once
	quit             chan struct{}
	tr               *http.Transport
	tracer           trace.Tracer
	propagator       propagation.TextMapPropagator
	clientTraceByTag bool
	spanName         string
	componentName    string
	bearerToken      string
	beforeSend       func(*http.Request)
	afterResponse    func(*http.Response, error)
}

// NewTransport creates a wrapped http.Transport, with regular DNS
// lookups using CloseIdleConnections on every IdleConnTimeout. You
// can optionally add tracing. On teardown you have to use Close() to
// not leak a goroutine.
func NewTransport(options Options) *Transport {
	// set default tracer
	if options.Tracer == nil {
		options.Tracer = noop.NewTracerProvider().Tracer("")
	}

	// set timeout defaults
	if options.TLSHandshakeTimeout == 0 {
		options.TLSHandshakeTimeout = options.Timeout
	}
	if options.IdleConnTimeout == 0 {
		if options.Timeout != 0 {
			options.IdleConnTimeout = options.Timeout
		} else {
			options.IdleConnTimeout = defaultIdleConnTimeout
		}
	}
	if options.ResponseHeaderTimeout == 0 {
		options.ResponseHeaderTimeout = options.Timeout
	}
	if options.ExpectContinueTimeout == 0 {
		options.ExpectContinueTimeout = options.Timeout
	}
	if options.Proxy == nil {
		options.Proxy = http.ProxyFromEnvironment
	}

	var htransport *http.Transport
	if options.Transport != nil {
		htransport = options.Transport
	} else {
		htransport = &http.Transport{
			Proxy:                  options.Proxy,
			DisableKeepAlives:      options.DisableKeepAlives,
			DisableCompression:     options.DisableCompression,
			ForceAttemptHTTP2:      options.ForceAttemptHTTP2,
			MaxIdleConns:           options.MaxIdleConns,
			MaxIdleConnsPerHost:    options.MaxIdleConnsPerHost,
			MaxConnsPerHost:        options.MaxConnsPerHost,
			WriteBufferSize:        options.WriteBufferSize,
			ReadBufferSize:         options.ReadBufferSize,
			MaxResponseHeaderBytes: options.MaxResponseHeaderBytes,
			ResponseHeaderTimeout:  options.ResponseHeaderTimeout,
			TLSHandshakeTimeout:    options.TLSHandshakeTimeout,
			IdleConnTimeout:        options.IdleConnTimeout,
			ExpectContinueTimeout:  options.ExpectContinueTimeout,
		}
	}

	if options.EnableH2c {
		if htransport.Protocols == nil {
			htransport.Protocols = new(http.Protocols)
		}
		htransport.Protocols.SetUnencryptedHTTP2(true)
	}

	if options.InsecureSkipVerify && options.Transport == nil {
		if htransport.TLSClientConfig == nil {
			/* #nosec */
			htransport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
		} else {
			/* #nosec */
			htransport.TLSClientConfig.InsecureSkipVerify = true
		}
	}

	t := &Transport{
		once:             sync.Once{},
		quit:             make(chan struct{}),
		tr:               htransport,
		tracer:           options.Tracer,
		propagator:       options.Propagator,
		beforeSend:       options.BeforeSend,
		afterResponse:    options.AfterResponse,
		clientTraceByTag: options.TracingEventsByTag,
	}

	if t.tracer != nil {
		if options.TracingComponentTag != "" {
			t = WithComponentTag(t, options.TracingComponentTag)
		}
		if options.TracingSpanName != "" {
			t = WithSpanName(t, options.TracingSpanName)
		}
	}

	go func() {
		ticker := time.NewTicker(options.IdleConnTimeout)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				htransport.CloseIdleConnections()
			case <-t.quit:
				htransport.CloseIdleConnections()
				return
			}
		}
	}()

	return t
}

// WithSpanName sets the name of the span, if you have an enabled
// tracing Transport.
func WithSpanName(t *Transport, spanName string) *Transport {
	tt := t.shallowCopy()
	tt.spanName = spanName
	return tt
}

// WithComponentTag sets the component name, if you have an enabled
// tracing Transport.
func WithComponentTag(t *Transport, componentName string) *Transport {
	tt := t.shallowCopy()
	tt.componentName = componentName
	return tt
}

// WithBearerToken adds an Authorization header with "Bearer " prefix
// and add the given bearerToken as value to all requests. To regular
// update your token you need to call this method and use the returned
// Transport.
func WithBearerToken(t *Transport, bearerToken string) *Transport {
	tt := t.shallowCopy()
	tt.bearerToken = bearerToken
	return tt
}

func (t *Transport) shallowCopy() *Transport {
	return &Transport{
		once:             sync.Once{},
		quit:             t.quit,
		tr:               t.tr,
		tracer:           t.tracer,
		propagator:       t.propagator,
		clientTraceByTag: t.clientTraceByTag,
		spanName:         t.spanName,
		componentName:    t.componentName,
		bearerToken:      t.bearerToken,
		beforeSend:       t.beforeSend,
		afterResponse:    t.afterResponse,
	}
}

func (t *Transport) Close() {
	t.once.Do(func() {
		close(t.quit)
	})
}

func (t *Transport) CloseIdleConnections() {
	t.tr.CloseIdleConnections()
}

// RoundTrip the request with tracing, bearer token injection and add client
// tracing: DNS, TCP/IP, TLS handshake, connection pool access. Client
// traces are added as logs into the created span.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	var span trace.Span
	var roundTripStart time.Time
	if t.spanName != "" {
		req, span = t.injectSpan(req)
		defer span.End()
		if t.clientTraceByTag {
			roundTripStart = time.Now()
			ctx := context.WithValue(req.Context(), clientTraceTime, roundTripStart)
			req = injectClientTraceByTag(ctx, req, span)
		} else {
			req = injectClientTraceByEvent(req, span)
			span.AddEvent("http_do", trace.WithAttributes(attribute.String("http_do", "start")))
		}
	}
	if t.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+t.bearerToken)
	}
	if t.beforeSend != nil {
		t.beforeSend(req)
	}
	rsp, err := t.tr.RoundTrip(req)
	if t.afterResponse != nil {
		t.afterResponse(rsp, err)
	}
	if span != nil {
		if t.clientTraceByTag {
			span.SetAttributes(attribute.Int64("http_do", time.Since(roundTripStart).Microseconds()))
		} else {
			span.AddEvent("http_do", trace.WithAttributes(attribute.String("http_do", "stop")))
		}
		if rsp != nil {
			span.SetAttributes(attribute.Int("http.status_code", rsp.StatusCode))
		}
	}

	return rsp, err
}

func (t *Transport) injectSpan(req *http.Request) (*http.Request, trace.Span) {
	ctx, span := t.tracer.Start(
		req.Context(),
		t.spanName,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("component", t.componentName),
			attribute.String("http.method", req.Method),
			attribute.String("http.url", req.URL.String()),
		),
	)
	req = req.WithContext(ctx)

	propagator := t.propagator
	if propagator == nil {
		propagator = otel.GetTextMapPropagator()
	}
	propagator.Inject(ctx, propagation.HeaderCarrier(req.Header))

	return req, span
}

func injectClientTraceByTag(ctx context.Context, req *http.Request, span trace.Span) *http.Request {
	clientTrace := &httptrace.ClientTrace{
		DNSDone: func(httptrace.DNSDoneInfo) {
			t := ctx.Value(clientTraceTime).(time.Time)
			span.SetAttributes(attribute.Int64(ClientTraceDNS, time.Since(t).Nanoseconds()))
		},
		ConnectDone: func(string, string, error) {
			t := ctx.Value(clientTraceTime).(time.Time)
			span.SetAttributes(attribute.Int64(ClientTraceConnect, time.Since(t).Nanoseconds()))
		},
		TLSHandshakeDone: func(tls.ConnectionState, error) {
			t := ctx.Value(clientTraceTime).(time.Time)
			span.SetAttributes(attribute.Int64(ClientTraceTLS, time.Since(t).Nanoseconds()))
		},
		GotConn: func(httptrace.GotConnInfo) {
			t := ctx.Value(clientTraceTime).(time.Time)
			span.SetAttributes(attribute.Int64(ClientTraceGetConn, time.Since(t).Nanoseconds()))
		},
		Got100Continue: func() {
			t := ctx.Value(clientTraceTime).(time.Time)
			span.SetAttributes(attribute.Int64(ClientTraceGot100Continue, time.Since(t).Nanoseconds()))
		},
		WroteHeaders: func() {
			t := ctx.Value(clientTraceTime).(time.Time)
			span.SetAttributes(attribute.Int64(ClientTraceWroteHeaders, time.Since(t).Nanoseconds()))
		},
		WroteRequest: func(wri httptrace.WroteRequestInfo) {
			if wri.Err != nil {
				span.AddEvent(ClientTraceWroteRequest, trace.WithAttributes(attribute.String(ClientTraceWroteRequest, ensureUTF8(wri.Err.Error()))))
			} else {
				t := ctx.Value(clientTraceTime).(time.Time)
				span.SetAttributes(attribute.Int64(ClientTraceWroteRequest, time.Since(t).Nanoseconds()))
			}
		},
		GotFirstResponseByte: func() {
			t := ctx.Value(clientTraceTime).(time.Time)
			span.SetAttributes(attribute.Int64(ClientTraceGotFirstByte, time.Since(t).Nanoseconds()))
		},
	}
	return req.WithContext(httptrace.WithClientTrace(req.Context(), clientTrace))
}

func injectClientTraceByEvent(req *http.Request, span trace.Span) *http.Request {
	clientTrace := &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) {
			span.AddEvent(ClientTraceDNS, trace.WithAttributes(attribute.String(ClientTraceDNS, StartEvent)))
		},
		DNSDone: func(httptrace.DNSDoneInfo) {
			span.AddEvent(ClientTraceDNS, trace.WithAttributes(attribute.String(ClientTraceDNS, EndEvent)))
		},
		ConnectStart: func(string, string) {
			span.AddEvent(ClientTraceConnect, trace.WithAttributes(attribute.String(ClientTraceConnect, StartEvent)))
		},
		ConnectDone: func(string, string, error) {
			span.AddEvent(ClientTraceConnect, trace.WithAttributes(attribute.String(ClientTraceConnect, EndEvent)))
		},
		TLSHandshakeStart: func() {
			span.AddEvent(ClientTraceTLS, trace.WithAttributes(attribute.String(ClientTraceTLS, StartEvent)))
		},
		TLSHandshakeDone: func(tls.ConnectionState, error) {
			span.AddEvent(ClientTraceTLS, trace.WithAttributes(attribute.String(ClientTraceTLS, EndEvent)))
		},
		GetConn: func(string) {
			span.AddEvent(ClientTraceGetConn, trace.WithAttributes(attribute.String(ClientTraceGetConn, StartEvent)))
		},
		GotConn: func(httptrace.GotConnInfo) {
			span.AddEvent(ClientTraceGetConn, trace.WithAttributes(attribute.String(ClientTraceGetConn, EndEvent)))
		},
		WroteHeaders: func() {
			span.AddEvent(ClientTraceWroteHeaders, trace.WithAttributes(attribute.String(ClientTraceWroteHeaders, EndEvent)))
		},
		WroteRequest: func(wri httptrace.WroteRequestInfo) {
			if wri.Err != nil {
				span.AddEvent(ClientTraceWroteRequest, trace.WithAttributes(attribute.String(ClientTraceWroteRequest, ensureUTF8(wri.Err.Error()))))
			} else {
				span.AddEvent(ClientTraceWroteRequest, trace.WithAttributes(attribute.String(ClientTraceWroteRequest, EndEvent)))
			}
		},
		GotFirstResponseByte: func() {
			span.AddEvent(ClientTraceGotFirstByte, trace.WithAttributes(attribute.String(ClientTraceGotFirstByte, EndEvent)))
		},
	}
	return req.WithContext(httptrace.WithClientTrace(req.Context(), clientTrace))
}

func ensureUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return fmt.Sprintf("invalid utf-8: %q", s)
}
