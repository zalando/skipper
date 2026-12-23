// Package ja4 computes JA4 TLS fingerprints from Go's *tls.ClientHelloInfo
// (using the Extensions slice added in Go 1.24) and attaches them to the
// connection context via tls.Config.GetConfigForClient and http.Server.ConnContext.
package ja4

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	extServerName = 0x0000
	extALPN       = 0x0010
)

type contextKey struct{}

// Store tracks in-flight connections so GetConfigForClient can attach the
// computed JA4 fingerprint to the context created by http.Server.ConnContext.
type Store struct {
	conns sync.Map // map[net.Conn]*atomic.Pointer[string]
}

// NewStore returns a new Store.
func NewStore() *Store {
	return &Store{}
}

// ConnContext attaches a JA4 fingerprint slot to the connection context and
// registers it until ctx is canceled (when the connection closes).
func (s *Store) ConnContext(ctx context.Context, c net.Conn) context.Context {
	var fp atomic.Pointer[string]
	s.conns.Store(c, &fp)
	context.AfterFunc(ctx, func() {
		s.conns.Delete(c)
	})
	return context.WithValue(ctx, contextKey{}, &fp)
}

// WrapGetConfigForClient wraps an existing GetConfigForClient hook (if any) so
// every incoming TLS handshake computes and caches its JA4 fingerprint.
func (s *Store) WrapGetConfigForClient(next func(*tls.ClientHelloInfo) (*tls.Config, error)) func(*tls.ClientHelloInfo) (*tls.Config, error) {
	return func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		if hello != nil && hello.Conn != nil {
			if v, ok := s.conns.Load(hello.Conn); ok {
				fp := FromClientHelloInfo(hello)
				v.(*atomic.Pointer[string]).Store(&fp)
			}
		}
		if next != nil {
			return next(hello)
		}
		return nil, nil
	}
}

// FromContext returns the cached JA4 fingerprint for the request context, or ""
// if unavailable (e.g. plain HTTP or missing handshake data).
func FromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, ok := ctx.Value(contextKey{}).(*atomic.Pointer[string])
	if !ok || v == nil {
		return ""
	}
	p := v.Load()
	if p == nil {
		return ""
	}
	return *p
}

// ContextWithFingerprint returns a derived context carrying the given JA4
// fingerprint (useful for tests).
func ContextWithFingerprint(ctx context.Context, fp string) context.Context {
	var slot atomic.Pointer[string]
	slot.Store(&fp)
	return context.WithValue(ctx, contextKey{}, &slot)
}

// isGREASE reports whether v is an RFC 8701 GREASE value (0x?a?a where both bytes match).
func isGREASE(v uint16) bool {
	return (v&0x0f0f) == 0x0a0a && (v>>8) == (v&0xff)
}

func tlsVersionCode(v uint16) string {
	switch v {
	case tls.VersionTLS13:
		return "13"
	case tls.VersionTLS12:
		return "12"
	case tls.VersionTLS11:
		return "11"
	case tls.VersionTLS10:
		return "10"
	case 0x0300:
		return "s3"
	case 0x0200:
		return "s2"
	default:
		return "00"
	}
}

func alpnChars(protos []string) string {
	if len(protos) == 0 || protos[0] == "" {
		return "00"
	}
	p := protos[0]
	first := p[0]
	last := p[len(p)-1]
	isAlnum := func(b byte) bool {
		return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
	}
	if !isAlnum(first) || !isAlnum(last) {
		hexStr := hex.EncodeToString([]byte{first}) + hex.EncodeToString([]byte{last})
		return string([]byte{hexStr[0], hexStr[len(hexStr)-1]})
	}
	return string([]byte{first, last})
}

func sha256Trunc12(s string) string {
	if s == "" {
		return "000000000000"
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:12]
}

// FromClientHelloInfo computes the JA4 fingerprint string from a *tls.ClientHelloInfo.
func FromClientHelloInfo(hello *tls.ClientHelloInfo) string {
	if hello == nil {
		return ""
	}

	// Protocol: TCP ("t") vs QUIC ("q")
	proto := "t"
	if hello.Conn != nil && strings.HasPrefix(hello.Conn.LocalAddr().Network(), "udp") {
		proto = "q"
	}

	// Highest non-GREASE TLS version
	var maxVer uint16
	for _, v := range hello.SupportedVersions {
		if !isGREASE(v) && v > maxVer {
			maxVer = v
		}
	}
	ver := tlsVersionCode(maxVer)

	// SNI indicator
	sni := "i"
	if hello.ServerName != "" {
		sni = "d"
	}

	// Non-GREASE cipher suites
	ciphers := make([]uint16, 0, len(hello.CipherSuites))
	for _, c := range hello.CipherSuites {
		if !isGREASE(c) {
			ciphers = append(ciphers, c)
		}
	}
	cipherCount := len(ciphers)
	if cipherCount > 99 {
		cipherCount = 99
	}

	// Non-GREASE extensions (total count includes SNI & ALPN; hash list excludes them)
	extCount := 0
	hashExts := make([]uint16, 0, len(hello.Extensions))
	for _, ext := range hello.Extensions {
		if isGREASE(ext) {
			continue
		}
		extCount++
		if ext != extServerName && ext != extALPN {
			hashExts = append(hashExts, ext)
		}
	}
	if extCount > 99 {
		extCount = 99
	}

	// ALPN first/last chars
	alpn := alpnChars(hello.SupportedProtos)

	// JA4_a
	ja4a := fmt.Sprintf("%s%s%s%02d%02d%s", proto, ver, sni, cipherCount, extCount, alpn)

	// JA4_b: sorted 4-char hex cipher suites
	slices.Sort(ciphers)
	cipherHex := make([]string, len(ciphers))
	for i, c := range ciphers {
		cipherHex[i] = fmt.Sprintf("%04x", c)
	}
	ja4b := sha256Trunc12(strings.Join(cipherHex, ","))

	// JA4_c: sorted 4-char hex extensions (excluding SNI/ALPN) + "_" + original-order signature schemes
	slices.Sort(hashExts)
	extHex := make([]string, len(hashExts))
	for i, e := range hashExts {
		extHex[i] = fmt.Sprintf("%04x", e)
	}
	sigHex := make([]string, len(hello.SignatureSchemes))
	for i, s := range hello.SignatureSchemes {
		sigHex[i] = fmt.Sprintf("%04x", uint16(s))
	}
	cInput := strings.Join(extHex, ",")
	if len(sigHex) > 0 {
		cInput += "_" + strings.Join(sigHex, ",")
	}
	ja4c := sha256Trunc12(cInput)

	return ja4a + "_" + ja4b + "_" + ja4c
}
