package proxy

import (
	"bufio"
	"bytes"
	stdlibcontext "context"
	"crypto/tls"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zalando/skipper/eskip"
	"github.com/zalando/skipper/logging/loggingtest"
	"github.com/zalando/skipper/routing"
	"github.com/zalando/skipper/routing/testdataclient"
	"golang.org/x/net/websocket"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func getEmptyUpgradeRequest() *http.Request {
	return &http.Request{
		Header: http.Header{},
	}
}

func getInvalidUpgradeRequest() *http.Request {
	header := http.Header{}
	header.Add("Connection", "Upgrade")
	return &http.Request{
		Header: header,
	}
}

func getValidUpgradeRequest() (*http.Request, string) {
	//Connection:[Upgrade] Upgrade:[SPDY/3.1]
	//prot := "HTTP/2.0, SPDY/3.1"
	prot := "SPDY/3.1"
	header := http.Header{}
	header.Add("Connection", "Upgrade")
	header.Add("Upgrade", prot)
	return &http.Request{
		Header: header,
	}, prot
}

func TestEmptyGetUpgradeRequest(t *testing.T) {
	req := getEmptyUpgradeRequest()
	if isUpgradeRequest(req) {
		t.Errorf("Request has no upgrade header, but isUpgradeRequest returned true for %+v", req)
	}
	if getUpgradeRequest(req) != "" {
		t.Errorf("Request has no upgrade header, but getUpgradeRequest returned not emptystring for %+v", req)
	}

}

func TestInvalidGetUpgradeRequest(t *testing.T) {
	req := getInvalidUpgradeRequest()
	if !isUpgradeRequest(req) {
		t.Errorf("Request has a connection upgrade header, but no upgrade header. isUpgradeRequest should return true for %+v", req)
	}
	if getUpgradeRequest(req) != "" {
		t.Errorf("Request has no upgrade header, but getUpgradeRequest returned not emptystring for %+v", req)
	}

}

func TestValidGetUpgradeRequest(t *testing.T) {
	req, prot := getValidUpgradeRequest()
	if !isUpgradeRequest(req) {
		t.Errorf("Request has an upgrade header, but isUpgradeRequest returned false for %+v", req)
	}
	gotProt := getUpgradeRequest(req)
	if gotProt != prot {
		t.Errorf("%s != %s for %+v", gotProt, prot, req)
	}

}

func TestValidGetUpgradeRequestCaseInsensitivity(t *testing.T) {
	req, prot := getValidUpgradeRequest()
	req.Header.Set("Connection", "uPgRaDe")
	if !isUpgradeRequest(req) {
		t.Errorf("Request has an upgrade header, but isUpgradeRequest returned false for %+v", req)
	}
	gotProt := getUpgradeRequest(req)
	if gotProt != prot {
		t.Errorf("%s != %s for %+v", gotProt, prot, req)
	}

}

func TestServeHTTP(t *testing.T) {
	for _, ti := range []struct {
		msg                        string
		route                      string
		method                     string
		backendClosesConnection    bool
		backendHangs               bool
		noBackend                  bool
		dropHopHeaders             bool
		backendStatusCode          int
		expectedResponseStatusCode int
		expectedResponseBody       string
		backendHeaders             map[string][]string
	}{
		{
			msg:               "Load balanced route",
			route:             `route: Path("/ws") -> <roundRobin, "%s">;`,
			method:            http.MethodGet,
			backendStatusCode: http.StatusSwitchingProtocols,
		},
		{
			msg:               "Simple route",
			route:             `route: Path("/ws") -> "%s";`,
			method:            http.MethodGet,
			backendStatusCode: http.StatusSwitchingProtocols,
		},
		{
			msg:               "Simple route with hop-headers dropped",
			route:             `route: Path("/ws") -> "%s";`,
			method:            http.MethodGet,
			dropHopHeaders:    true,
			backendStatusCode: http.StatusSwitchingProtocols,
		},
		{
			msg:               "Wrong method",
			route:             `route: Path("/ws") -> "%s";`,
			method:            http.MethodPost,
			backendStatusCode: http.StatusSwitchingProtocols,
		},
		{
			msg:                        "Closed connection 101",
			route:                      `route: Path("/ws") -> "%s";`,
			method:                     http.MethodGet,
			backendClosesConnection:    true,
			backendStatusCode:          http.StatusSwitchingProtocols,
			expectedResponseStatusCode: http.StatusServiceUnavailable,
		},
		{
			msg:                        "Backend responds 200 with headers",
			route:                      `route: Path("/ws") -> "%s";`,
			method:                     http.MethodGet,
			backendStatusCode:          http.StatusOK,
			backendClosesConnection:    true,
			expectedResponseStatusCode: http.StatusOK,
			backendHeaders:             map[string][]string{"X-Header": {"value1", "value2"}, "Content-Type": {"application/json"}},
			expectedResponseBody:       "{}",
		},
		{
			msg:                        "Closed connection 204",
			route:                      `route: Path("/ws") -> "%s";`,
			method:                     http.MethodGet,
			backendClosesConnection:    true,
			backendStatusCode:          http.StatusNoContent,
			expectedResponseStatusCode: http.StatusNoContent,
		},
		{
			msg:                        "No backend",
			route:                      `route: Path("/ws") -> "%s";`,
			method:                     http.MethodGet,
			noBackend:                  true,
			backendStatusCode:          http.StatusSwitchingProtocols,
			expectedResponseStatusCode: http.StatusServiceUnavailable,
		},
		{
			msg:                        "backend reject upgrade",
			route:                      `route: Path("/ws") -> "%s";`,
			method:                     http.MethodPost,
			backendClosesConnection:    true,
			backendStatusCode:          http.StatusBadRequest,
			expectedResponseStatusCode: http.StatusBadRequest,
			expectedResponseBody:       "BACKEND ERROR",
		},
		{
			msg:               "backend hangs",
			route:             `route: Path("/ws") -> "%s";`,
			method:            http.MethodGet,
			backendStatusCode: http.StatusSwitchingProtocols,
			backendHangs:      true,
		},
	} {
		t.Run(ti.msg, func(t *testing.T) {
			ti := ti // trick race detector
			var clientConnClosed atomic.Bool

			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if ti.backendHeaders != nil {
					for k, vv := range ti.backendHeaders {
						for _, v := range vv {
							w.Header().Add(k, v)
						}
					}
				}
				if ti.backendClosesConnection {
					// Set header first as 1xx headers are sent immediately by w.WriteHeader
					w.Header().Set("Connection", "close")
					w.WriteHeader(ti.backendStatusCode)
					if len(ti.expectedResponseBody) > 0 {
						w.Write([]byte(ti.expectedResponseBody))
					}
					return
				}

				w.WriteHeader(ti.backendStatusCode)

				hj, ok := w.(http.Hijacker)
				require.True(t, ok, "webserver doesn't support hijacking")

				conn, bufrw, err := hj.Hijack()
				require.NoError(t, err)

				// Closing server does not close hijacked connections so do it explicitly
				defer conn.Close()

				for {
					s, err := bufrw.ReadString('\n')
					if err != nil {
						if !clientConnClosed.Load() {
							t.Error(err)
						}
						return
					}

					if ti.backendHangs {
						return // will close connection without response
					}

					var resp string
					if strings.Compare(s, "ping\n") == 0 {
						resp = "pong\n"
					} else {
						resp = "bad\n"
					}

					_, err = bufrw.WriteString(resp)
					if err != nil {
						if !clientConnClosed.Load() {
							t.Error(err)
						}
						return
					}
					err = bufrw.Flush()
					if err != nil {
						if !clientConnClosed.Load() {
							t.Error(err)
						}
						return
					}
				}
			}))

			routes := fmt.Sprintf(ti.route, backend.URL)

			if ti.noBackend {
				backend.Close()
			} else {
				defer backend.Close()
			}

			flags := FlagsNone
			if ti.dropHopHeaders {
				flags = HopHeadersRemoval
			}
			tp, err := newTestProxyWithParams(routes, Params{
				ExperimentalUpgrade: true,
				Flags:               flags,
			})
			require.NoError(t, err)

			defer tp.close()

			skipper := httptest.NewServer(tp.proxy)
			defer skipper.Close()

			skipperUrl, _ := url.Parse(skipper.URL)
			conn, err := net.Dial("tcp", skipperUrl.Host)
			require.NoError(t, err)

			defer func() {
				clientConnClosed.Store(true)
				conn.Close()
			}()

			u, _ := url.ParseRequestURI("wss://www.example.org/ws")
			r := &http.Request{
				URL:    u,
				Method: ti.method,
				Header: http.Header{
					"Connection": []string{"Upgrade"},
					"Upgrade":    []string{"websocket"},
				},
			}
			err = r.Write(conn)
			require.NoError(t, err)

			reader := bufio.NewReader(conn)
			resp, err := http.ReadResponse(reader, r)
			require.NoError(t, err)

			if resp.StatusCode != http.StatusSwitchingProtocols {
				assert.Equal(t, ti.expectedResponseStatusCode, resp.StatusCode)

				if ti.expectedResponseBody != "" {
					data, err := io.ReadAll(resp.Body)
					require.NoError(t, err)

					assert.Equal(t, ti.expectedResponseBody, string(data))
				}
				if ti.backendHeaders != nil {
					for k, v := range ti.backendHeaders {
						assert.Equal(t, v, resp.Header.Values(k), "Should copy all headers from response")
					}
				}

				return
			}

			_, err = conn.Write([]byte("ping\n"))
			require.NoError(t, err)

			pong, err := reader.ReadString('\n')
			if ti.backendHangs {
				assert.Equal(t, io.EOF, err, "expected EOF on closed connection read")
			} else {
				require.NoError(t, err)
				assert.Equal(t, "pong\n", pong)
			}
		})
	}
}

func TestUpgradeClientFirst(t *testing.T) {
	for _, tt := range []struct {
		name string
		data []byte
	}{
		{"ascii", []byte("CLIENT-FIRST-PAYLOAD\n")},
		{"binary", []byte{0x81, 0x85, 0x37, 0xfa, 0x21, 0x3d, 0x7f, 0x9f, 0x4d, 0x51, 0x58}},
		{"medium", bytes.Repeat([]byte("abcdefgh"), 32)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			require.NoError(t, err)
			defer ln.Close()
			tp, err := newTestProxyWithParams(fmt.Sprintf(`* -> "http://%s"`, ln.Addr()), Params{ExperimentalUpgrade: true})
			require.NoError(t, err)
			defer tp.close()
			proxy := httptest.NewTLSServer(tp.proxy)
			defer proxy.Close()

			deadline := time.Now().Add(5 * time.Second)
			require.NoError(t, ln.SetDeadline(deadline))
			client, err := tls.Dial("tcp", proxy.Listener.Addr().String(), proxy.Client().Transport.(*http.Transport).TLSClientConfig)
			require.NoError(t, err)
			defer client.Close()
			require.NoError(t, client.SetDeadline(deadline))
			const headers = "Connection: Upgrade\r\nUpgrade: custom\r\n\r\n"
			const request = "GET / HTTP/1.1\r\nHost: example.org\r\n" + headers
			_, err = client.Write(append([]byte(request), tt.data...))
			require.NoError(t, err)

			backend, err := ln.Accept()
			require.NoError(t, err)
			defer backend.Close()
			require.NoError(t, backend.SetDeadline(deadline))
			reader := bufio.NewReader(backend)
			req, err := http.ReadRequest(reader)
			require.NoError(t, err)
			defer req.Body.Close()
			_, err = io.WriteString(backend, "HTTP/1.1 101 Switching Protocols\r\n"+headers)
			require.NoError(t, err)
			resp, err := http.ReadResponse(bufio.NewReader(client), req)
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)

			_, err = io.WriteString(client, "after")
			require.NoError(t, err)
			require.NoError(t, client.CloseWrite())
			got, err := io.ReadAll(reader)
			require.NoError(t, err)
			want := append(tt.data, "after"...)
			if !bytes.Equal(got, want) {
				t.Fatalf("backend received %x, want %x", got, want)
			}
		})
	}
}

func TestUpgradeServerFirst(t *testing.T) {
	const handshake = "HTTP/1.1 101 Switching Protocols\r\n" +
		"Connection: Upgrade\r\nUpgrade: websocket\r\n" +
		"Sec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n"

	for _, audit := range []bool{false, true} {
		for _, tt := range []struct {
			name  string
			size  int
			split bool
		}{
			{name: "empty", size: 0},
			{name: "buffered", size: 1},
			{name: "before buffer boundary", size: 4096 - len(handshake) - 5},
			{name: "at buffer boundary", size: 4096 - len(handshake) - 4},
			{name: "after buffer boundary", size: 4096 - len(handshake) - 3},
			{name: "streamed", size: 8192},
			{name: "after handshake", size: 1, split: true},
		} {
			t.Run(fmt.Sprintf("audit=%t/%s", audit, tt.name), func(t *testing.T) {
				frame := []byte{0x81, byte(tt.size)}
				if tt.size >= 126 {
					frame = []byte{0x82, 126, byte(tt.size >> 8), byte(tt.size)}
				}
				for i := 0; i < tt.size; i++ {
					frame = append(frame, byte('x'+i%3))
				}
				clientFrame := []byte{0x81, 0x81, 1, 2, 3, 4, 'x' ^ 1}
				echoFrame := []byte{0x81, 1, 'x'}
				release := make(chan struct{})
				defer close(release)
				backendDone := make(chan error, 1)
				backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var result error
					defer func() { backendDone <- result }()
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						result = err
						return
					}
					defer conn.Close()
					conn.SetDeadline(time.Now().Add(5 * time.Second))
					if tt.split {
						_, result = io.WriteString(conn, handshake)
						if result != nil {
							return
						}
						<-release
						_, result = conn.Write(frame)
					} else {
						_, result = conn.Write(append([]byte(handshake), frame...))
					}
					if result != nil {
						return
					}
					got := make([]byte, len(clientFrame))
					if _, result = io.ReadFull(conn, got); result != nil {
						return
					}
					if !bytes.Equal(got, clientFrame) {
						result = fmt.Errorf("client frame: got %x, want %x", got, clientFrame)
						return
					}
					_, result = conn.Write(echoFrame)
				}))
				backend.TLS = &tls.Config{DynamicRecordSizingDisabled: true}
				backend.StartTLS()
				defer backend.Close()

				tp, err := newTestProxyWithParams(fmt.Sprintf(`r: * -> "%s";`, backend.URL), Params{
					ExperimentalUpgrade:      true,
					ExperimentalUpgradeAudit: audit,
					Flags:                    Insecure,
				})
				require.NoError(t, err)
				defer tp.close()
				var auditOut, auditErr syncBuffer
				tp.proxy.upgradeAuditLogOut = &auditOut
				tp.proxy.upgradeAuditLogErr = &auditErr
				proxy := httptest.NewServer(tp.proxy)
				defer proxy.Close()
				conn, err := net.Dial("tcp", strings.TrimPrefix(proxy.URL, "http://"))
				require.NoError(t, err)
				defer conn.Close()
				require.NoError(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
				req, err := http.NewRequest(http.MethodGet, proxy.URL+"/ws", nil)
				require.NoError(t, err)
				req.Header = http.Header{
					"Connection":            {"Upgrade"},
					"Upgrade":               {"websocket"},
					"Sec-Websocket-Version": {"13"},
					"Sec-Websocket-Key":     {"dGhlIHNhbXBsZSBub25jZQ=="},
				}
				require.NoError(t, req.Write(conn))
				reader := bufio.NewReader(conn)
				resp, err := http.ReadResponse(reader, req)
				require.NoError(t, err)
				defer resp.Body.Close()
				require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
				if tt.split {
					release <- struct{}{}
				}
				got := make([]byte, len(frame))
				n, err := io.ReadFull(reader, got)
				if err != nil || !bytes.Equal(got, frame) {
					t.Fatalf("server-first frame differs: received %d of %d bytes (read error: %v)", n, len(frame), err)
				}
				_, err = conn.Write(clientFrame)
				require.NoError(t, err)
				got, err = io.ReadAll(reader)
				require.NoError(t, err)
				if !bytes.Equal(got, echoFrame) {
					t.Fatalf("echo frame: got %x, want %x", got, echoFrame)
				}
				require.NoError(t, <-backendDone)
				wantAudit := ""
				if audit {
					wantAudit = string(append(frame, echoFrame...))
				}
				if got := auditOut.String(); got != wantAudit {
					t.Fatalf("audit stream differs: received %d of %d bytes", len(got), len(wantAudit))
				}
			})
		}
	}
}

func getReverseProxy(backendURL *url.URL) *httputil.ReverseProxy {
	reverseProxy := httputil.NewSingleHostReverseProxy(backendURL)
	reverseProxy.FlushInterval = 20 * time.Millisecond
	return reverseProxy
}

func getUpgradeProxy() *upgradeProxy {
	u, _ := url.ParseRequestURI("http://127.0.0.1:8080/foo")
	return &upgradeProxy{
		backendAddr:  u,
		reverseProxy: getReverseProxy(u),
		insecure:     false,
	}
}

func getHTTPRequest(urlStr string) (*http.Request, error) {
	return http.NewRequest("http", urlStr, nil)
}

func TestHTTPDialBackend(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Test-Header", "test-value")
	}))
	defer server.Close()

	p := getUpgradeProxy()
	req, err := getHTTPRequest(server.URL)
	if err != nil {
		t.Errorf("getHTTPRequest returns an error: %v", err)
	}

	_, err = p.dialBackend(req)
	if err != nil {
		t.Errorf("Could not dial to %s, caused by: %v", req.Host, err)
	}
}

func TestInvalidHTTPDialBackend(t *testing.T) {
	p := getUpgradeProxy()
	req, err := getHTTPRequest("ftp://localhost/foo")
	if err != nil {
		t.Errorf("getHTTPRequest returns an error: %v", err)
	}

	_, err = p.dialBackend(req)
	if err == nil {
		t.Errorf("Could dial to %s, but should not be possible, caused by: %v", req.Host, err)
	}
}

func TestAuditLogging(t *testing.T) {
	message := strconv.Itoa(rand.Int())
	test := func(enabled bool, check func(*testing.T, string, string)) func(t *testing.T) {
		return func(t *testing.T) {
			wss := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
				if _, err := io.Copy(ws, ws); err != nil {
					t.Error(err)
				}
			}))
			defer wss.Close()

			// only used as poor man's sync, the audit log in question goes stdout and stderr,
			// see below
			tl := loggingtest.New()
			defer tl.Close()

			dc := testdataclient.New([]*eskip.Route{{Backend: wss.URL}})
			defer dc.Close()

			rt := routing.New(routing.Options{
				DataClients: []routing.DataClient{dc},
				Log:         tl,
			})
			defer rt.Close()

			if err := tl.WaitFor("route settings applied", 120*time.Millisecond); err != nil {
				t.Fatal(err)
			}

			auditHook := make(chan struct{}, 1)
			p := WithParams(Params{
				Routing:                  rt,
				ExperimentalUpgrade:      true,
				ExperimentalUpgradeAudit: enabled,
			})
			p.auditLogHook = auditHook
			defer p.Close()

			ps := httptest.NewServer(p)
			defer ps.Close()

			sout := bytes.NewBuffer(nil)
			serr := bytes.NewBuffer(nil)
			p.upgradeAuditLogOut = sout
			p.upgradeAuditLogErr = serr

			wsc, err := websocket.Dial(
				strings.Replace(ps.URL, "http:", "ws:", 1),
				"",
				"http://[::1]",
			)
			if err != nil {
				t.Fatal(err)
			}

			if _, err := wsc.Write([]byte(message)); err != nil {
				t.Fatal(err)
			}

			receive := make([]byte, len(message))
			if _, err := wsc.Read(receive); err != nil {
				t.Fatal(err)
			}

			if string(receive) != message {
				t.Fatal("send/receive failed")
			}

			wsc.Close()
			if enabled {
				<-p.auditLogHook
			}

			check(t, sout.String(), serr.String())
		}
	}

	t.Run("off", test(false, func(t *testing.T, sout, serr string) {
		if sout != "" || len(serr) != 0 {
			t.Errorf("failed to disable audit log: %s", sout)
		}
	}))

	t.Run("on", test(true, func(t *testing.T, sout, serr string) {
		if !strings.Contains(sout, message) || len(serr) == 0 {
			t.Error("failed to enable audit log")
		}
	}))
}

func TestResolvedDialTimeoutDefault(t *testing.T) {
	p := getUpgradeProxy() // dialTimeout is zero-value
	got := p.resolvedDialTimeout()
	if got != defaultUpgradeDialTimeout {
		t.Errorf("resolvedDialTimeout() = %v; want defaultUpgradeDialTimeout (%v)",
			got, defaultUpgradeDialTimeout)
	}
}

func TestResolvedDialTimeoutConfigured(t *testing.T) {
	const want = 5 * time.Second
	u, _ := url.ParseRequestURI("http://127.0.0.1:8080/foo")
	p := &upgradeProxy{
		backendAddr: u,
		dialTimeout: want,
	}
	if got := p.resolvedDialTimeout(); got != want {
		t.Errorf("resolvedDialTimeout() = %v; want %v", got, want)
	}
}

func TestResolvedDialTimeoutNegativeDisablesTimeout(t *testing.T) {
	u, _ := url.ParseRequestURI("http://127.0.0.1:8080/foo")
	p := &upgradeProxy{
		backendAddr: u,
		dialTimeout: -1 * time.Second,
	}
	if got := p.resolvedDialTimeout(); got != 0 {
		t.Errorf("resolvedDialTimeout() = %v; want 0 (ceiling disabled)", got)
	}
}

func TestDialBackendHTTPSTimesOutOnStalledHandshake(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	done := make(chan struct{})
	t.Cleanup(func() { close(done) })

	accepted := make(chan struct{})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		close(accepted)
		defer conn.Close()
		// Stall: hold the TCP connection open but never write TLS data,
		// bounded by the test's own lifetime via done.
		select {
		case <-done:
			return
		case <-time.After(30 * time.Second):
		}
	}()

	const dialTimeout = 250 * time.Millisecond

	backendURL, _ := url.Parse("https://" + ln.Addr().String())
	p := &upgradeProxy{
		backendAddr: backendURL,
		/* #nosec G402 – test-only, no production TLS */
		tlsClientConfig: &tls.Config{InsecureSkipVerify: true},
		insecure:        true,
		dialTimeout:     dialTimeout,
	}

	req, err := http.NewRequestWithContext(
		stdlibcontext.Background(),
		http.MethodGet,
		"https://"+ln.Addr().String()+"/ws",
		nil,
	)
	require.NoError(t, err)
	req.URL = backendURL

	start := time.Now()
	conn, err := p.dialBackend(req)
	elapsed := time.Since(start)

	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("backend never accepted TCP connection — test precondition failed")
	}

	require.Error(t, err, "dialBackend to a stalled TLS backend must return an error")
	assert.Nil(t, conn, "conn must be nil on dial timeout")

	assert.GreaterOrEqual(t, elapsed, dialTimeout,
		"dial returned before dialTimeout (%v); got %v — timeout may be wired to zero", dialTimeout, elapsed)
	assert.Less(t, elapsed, 3*dialTimeout,
		"dial took %v, expected < 3×dialTimeout (%v) — default 30 s may have been used instead", elapsed, 3*dialTimeout)
}

func TestDialBackendRespectsContextCancellation(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	done := make(chan struct{})
	t.Cleanup(func() { close(done) })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// stall TLS handshake, bounded by the test's own lifetime via done.
		select {
		case <-done:
			return
		case <-time.After(30 * time.Second):
		}
	}()

	backendURL, _ := url.Parse("https://" + ln.Addr().String())
	p := &upgradeProxy{
		backendAddr: backendURL,
		/* #nosec G402 – test-only */
		tlsClientConfig: &tls.Config{InsecureSkipVerify: true},
		insecure:        true,
		dialTimeout:     10 * time.Second, // long hard ceiling — context fires first
	}

	const ctxTimeout = 150 * time.Millisecond
	ctx, cancel := stdlibcontext.WithTimeout(stdlibcontext.Background(), ctxTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"https://"+ln.Addr().String()+"/ws", nil)
	require.NoError(t, err)
	req.URL = backendURL

	start := time.Now()
	_, err = p.dialBackend(req)
	elapsed := time.Since(start)

	require.Error(t, err, "dialBackend must fail when context is cancelled")
	assert.Less(t, elapsed, 3*ctxTimeout,
		"dial must abort close to context deadline (%v), not wait for dialTimeout (10 s); took %v",
		ctxTimeout, elapsed)
}

func TestDialBackendTimeoutViaParams(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	done := make(chan struct{})
	t.Cleanup(func() { close(done) })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		select {
		case <-done:
			return
		case <-time.After(30 * time.Second):
		}
	}()

	const customTimeout = 300 * time.Millisecond
	backendAddr := "https://" + ln.Addr().String()
	routes := fmt.Sprintf(`route: Path("/ws") -> "%s";`, backendAddr)

	tp, err := newTestProxyWithParams(routes, Params{
		ExperimentalUpgrade: true,
		UpgradeDialTimeout:  customTimeout,
	})
	require.NoError(t, err)
	defer tp.close()

	skipper := httptest.NewServer(tp.proxy)
	defer skipper.Close()

	skipperURL, _ := url.Parse(skipper.URL)
	clientConn, err := net.Dial("tcp", skipperURL.Host)
	require.NoError(t, err)
	defer clientConn.Close()

	u, _ := url.ParseRequestURI("wss://www.example.org/ws")
	r := &http.Request{
		URL:    u,
		Method: http.MethodGet,
		Header: http.Header{
			"Connection": []string{"Upgrade"},
			"Upgrade":    []string{"websocket"},
		},
	}
	require.NoError(t, r.Write(clientConn))

	start := time.Now()
	reader := bufio.NewReader(clientConn)
	resp, err := http.ReadResponse(reader, r)
	elapsed := time.Since(start)
	require.NoError(t, err)

	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode,
		"stalled backend must yield 503 ServiceUnavailable")
	assert.Less(t, elapsed, 3*customTimeout,
		"proxy must fail within 3×Params.Timeout (%v); took %v — wiring may be broken",
		customTimeout, elapsed)
}
