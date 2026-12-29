package ratelimit

import (
	"bytes"
	"fmt"
	stdnet "net"
	"strings"
	"sync"
	"testing"
	"time"
)

func repeat(b bool, n int) (result []bool) {
	for range n {
		result = append(result, b)
	}
	return
}

func containsRespCommand(data []byte, cmd string) bool {
	needle := fmt.Sprintf("$%d\r\n%s\r\n", len(cmd), strings.ToLower(cmd))
	return bytes.Contains(bytes.ToLower(data), []byte(needle))
}

type respFaultProxy struct {
	ln       stdnet.Listener
	target   string
	onClient func([]byte) (drop bool)
	onServer func([]byte) (drop bool)
	wg       sync.WaitGroup
	mu       sync.Mutex
	conns    []stdnet.Conn
}

func newRespFaultProxy(t *testing.T, target string, onClient func([]byte) bool, onServer func([]byte) bool) *respFaultProxy {
	t.Helper()

	ln, err := stdnet.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen on local tcp port: %v", err)
	}

	p := &respFaultProxy{
		ln:       ln,
		target:   target,
		onClient: onClient,
		onServer: onServer,
	}

	p.wg.Add(1)
	go p.acceptLoop()
	t.Cleanup(p.Close)

	return p
}

func (p *respFaultProxy) Addr() string {
	return p.ln.Addr().String()
}

func (p *respFaultProxy) track(c stdnet.Conn) {
	p.mu.Lock()
	p.conns = append(p.conns, c)
	p.mu.Unlock()
}

func (p *respFaultProxy) acceptLoop() {
	defer p.wg.Done()

	for {
		clientConn, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.track(clientConn)

		serverConn, err := stdnet.DialTimeout("tcp", p.target, 5*time.Second)
		if err != nil {
			_ = clientConn.Close()
			continue
		}
		p.track(serverConn)

		p.wg.Add(2)
		go func() {
			defer p.wg.Done()
			defer clientConn.Close()
			defer serverConn.Close()

			buf := make([]byte, 4096)
			for {
				n, err := serverConn.Read(buf)
				if n > 0 {
					chunk := buf[:n]
					if p.onServer != nil && p.onServer(chunk) {
						return
					}
					if _, werr := clientConn.Write(chunk); werr != nil {
						return
					}
				}
				if err != nil {
					return
				}
			}
		}()

		go func() {
			defer p.wg.Done()
			defer clientConn.Close()
			defer serverConn.Close()

			buf := make([]byte, 4096)
			for {
				n, err := clientConn.Read(buf)
				if n > 0 {
					chunk := buf[:n]
					if p.onClient != nil && p.onClient(chunk) {
						return
					}
					if _, werr := serverConn.Write(chunk); werr != nil {
						return
					}
				}
				if err != nil {
					return
				}
			}
		}()
	}
}

func (p *respFaultProxy) Close() {
	_ = p.ln.Close()
	p.mu.Lock()
	conns := p.conns
	p.conns = nil
	p.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
	p.wg.Wait()
}
