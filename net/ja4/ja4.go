// Package ja4 implements TLS ClientHello parsing and JA4 fingerprinting
// according to the FoxIO JA4 specification, along with connection-level
// listener/context helpers so a connection's JA4 fingerprint is computed
// at most once and reused across route evaluations and filters.
package ja4

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync/atomic"
)

const (
	recordTypeHandshake       = 0x16
	handshakeTypeClientHello  = 0x01
	maxClientHelloRecordBytes = 64 * 1024

	extServerName          = 0x0000
	extSupportedGroups     = 0x000a
	extECPointFormats      = 0x000b
	extSignatureAlgorithms = 0x000d
	extALPN                = 0x0010
	extSupportedVersions   = 0x002b
)

var (
	ErrNotTLSHandshake    = errors.New("ja4: not a TLS handshake record")
	ErrNotClientHello     = errors.New("ja4: not a TLS ClientHello message")
	ErrTruncatedHandshake = errors.New("ja4: truncated TLS ClientHello")
)

// isGREASE reports whether v is a RFC 8701 GREASE value (0x?a?a where both bytes match).
func isGREASE(v uint16) bool {
	return (v&0x0f0f) == 0x0a0a && (v>>8) == (v&0xff)
}

func tlsVersionCode(v uint16) string {
	switch v {
	case 0x0304:
		return "13"
	case 0x0303:
		return "12"
	case 0x0302:
		return "11"
	case 0x0301:
		return "10"
	case 0x0300:
		return "s3"
	case 0x0200:
		return "s2"
	case 0xfeff:
		return "d1"
	case 0xfefd:
		return "d2"
	case 0xfefc:
		return "d3"
	default:
		return "00"
	}
}

func alpnChars(alpn string) string {
	if len(alpn) == 0 {
		return "00"
	}
	first := alpn[0]
	last := alpn[len(alpn)-1]
	isAlphaNum := func(b byte) bool {
		return (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
	}
	if !isAlphaNum(first) || !isAlphaNum(last) {
		h := hex.EncodeToString([]byte(alpn))
		if len(h) >= 2 {
			return string([]byte{h[0], h[len(h)-1]})
		}
		return "00"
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

// Compute parses a raw TLS ClientHello (either starting with the 5-byte TLS
// record header 0x16 or directly at the 0x01 ClientHello handshake header)
// and returns the JA4 fingerprint string (e.g. "t13d1516h2_8daaf6152771_b186095e22b6").
func Compute(raw []byte) (string, error) {
	buf := raw
	if len(buf) == 0 {
		return "", ErrTruncatedHandshake
	}

	// Unwrap TLS plaintext record layer if present.
	if buf[0] == recordTypeHandshake {
		if len(buf) < 5 {
			return "", ErrTruncatedHandshake
		}
		recLen := int(binary.BigEndian.Uint16(buf[3:5]))
		if len(buf) < 5+recLen {
			return "", ErrTruncatedHandshake
		}
		buf = buf[5 : 5+recLen]
	}

	if len(buf) < 4 {
		return "", ErrTruncatedHandshake
	}
	if buf[0] != handshakeTypeClientHello {
		return "", ErrNotClientHello
	}
	hsLen := int(buf[1])<<16 | int(buf[2])<<8 | int(buf[3])
	if len(buf) < 4+hsLen {
		return "", ErrTruncatedHandshake
	}
	body := buf[4 : 4+hsLen]

	// Legacy version (2) + Random (32) + SessionID length (1)
	if len(body) < 35 {
		return "", ErrTruncatedHandshake
	}
	legacyVersion := binary.BigEndian.Uint16(body[0:2])
	offset := 34

	sessionIDLen := int(body[offset])
	offset++
	if len(body) < offset+sessionIDLen+2 {
		return "", ErrTruncatedHandshake
	}
	offset += sessionIDLen

	// Cipher suites
	cipherSuitesLen := int(binary.BigEndian.Uint16(body[offset : offset+2]))
	offset += 2
	if cipherSuitesLen%2 != 0 || len(body) < offset+cipherSuitesLen {
		return "", ErrTruncatedHandshake
	}
	var ciphers []uint16
	for i := 0; i < cipherSuitesLen; i += 2 {
		cs := binary.BigEndian.Uint16(body[offset+i : offset+i+2])
		if !isGREASE(cs) {
			ciphers = append(ciphers, cs)
		}
	}
	offset += cipherSuitesLen

	// Compression methods
	if len(body) < offset+1 {
		return "", ErrTruncatedHandshake
	}
	compLen := int(body[offset])
	offset++
	if len(body) < offset+compLen {
		return "", ErrTruncatedHandshake
	}
	offset += compLen

	// Extensions (optional)
	var (
		extensions     []uint16
		totalNonGrease int
		hasSNI         bool
		negotiatedVer  uint16
		firstALPN      string
		sigAlgs        []uint16
	)

	if offset < len(body) {
		if len(body) < offset+2 {
			return "", ErrTruncatedHandshake
		}
		extsLen := int(binary.BigEndian.Uint16(body[offset : offset+2]))
		offset += 2
		if len(body) < offset+extsLen {
			return "", ErrTruncatedHandshake
		}
		extEnd := offset + extsLen
		for offset < extEnd {
			if extEnd-offset < 4 {
				return "", ErrTruncatedHandshake
			}
			extType := binary.BigEndian.Uint16(body[offset : offset+2])
			extLen := int(binary.BigEndian.Uint16(body[offset+2 : offset+4]))
			offset += 4
			if extEnd-offset < extLen {
				return "", ErrTruncatedHandshake
			}
			extData := body[offset : offset+extLen]
			offset += extLen

			if isGREASE(extType) {
				continue
			}
			totalNonGrease++

			// SNI (0x0000) and ALPN (0x0010) are counted in extension count
			// but excluded from the sorted extension hash list per JA4 spec.
			switch extType {
			case extServerName:
				hasSNI = parseSNIHasDomain(extData)
			case extALPN:
				firstALPN = parseFirstALPN(extData)
			default:
				extensions = append(extensions, extType)
				if extType == extSupportedVersions {
					if v, ok := parseMaxSupportedVersion(extData); ok {
						negotiatedVer = v
					}
				} else if extType == extSignatureAlgorithms {
					sigAlgs = parseSignatureAlgorithms(extData)
				}
			}
		}
	}

	version := legacyVersion
	if negotiatedVer != 0 {
		version = negotiatedVer
	}

	sniChar := "i"
	if hasSNI {
		sniChar = "d"
	}

	cipherCount := min(len(ciphers), 99)
	extCount := min(totalNonGrease, 99)

	partA := fmt.Sprintf("t%s%s%02d%02d%s",
		tlsVersionCode(version),
		sniChar,
		cipherCount,
		extCount,
		alpnChars(firstALPN),
	)

	slices.Sort(ciphers)
	cipherHex := make([]string, len(ciphers))
	for i, c := range ciphers {
		cipherHex[i] = fmt.Sprintf("%04x", c)
	}
	partB := sha256Trunc12(strings.Join(cipherHex, ","))

	slices.Sort(extensions)
	extHex := make([]string, len(extensions))
	for i, e := range extensions {
		extHex[i] = fmt.Sprintf("%04x", e)
	}
	extStr := strings.Join(extHex, ",")
	if len(sigAlgs) > 0 {
		sigHex := make([]string, len(sigAlgs))
		for i, s := range sigAlgs {
			sigHex[i] = fmt.Sprintf("%04x", s)
		}
		extStr = extStr + "_" + strings.Join(sigHex, ",")
	}
	partC := sha256Trunc12(extStr)

	return partA + "_" + partB + "_" + partC, nil
}

func parseSNIHasDomain(data []byte) bool {
	if len(data) < 2 {
		return false
	}
	listLen := int(binary.BigEndian.Uint16(data[0:2]))
	if len(data) < 2+listLen {
		return false
	}
	pos := 2
	end := 2 + listLen
	for pos+3 <= end {
		nameType := data[pos]
		nameLen := int(binary.BigEndian.Uint16(data[pos+1 : pos+3]))
		pos += 3
		if pos+nameLen > end {
			return false
		}
		// host_name (0) with non-empty DNS name (not an IP literal)
		if nameType == 0 && nameLen > 0 {
			host := string(data[pos : pos+nameLen])
			if net.ParseIP(host) == nil {
				return true
			}
		}
		pos += nameLen
	}
	return false
}

func parseFirstALPN(data []byte) string {
	if len(data) < 3 {
		return ""
	}
	listLen := int(binary.BigEndian.Uint16(data[0:2]))
	if len(data) < 2+listLen || listLen < 1 {
		return ""
	}
	protoLen := int(data[2])
	if protoLen == 0 || 3+protoLen > 2+listLen {
		return ""
	}
	return string(data[3 : 3+protoLen])
}

func parseMaxSupportedVersion(data []byte) (uint16, bool) {
	if len(data) < 1 {
		return 0, false
	}
	listLen := int(data[0])
	if listLen%2 != 0 || len(data) < 1+listLen {
		return 0, false
	}
	var maxVer uint16
	for i := 1; i < 1+listLen; i += 2 {
		v := binary.BigEndian.Uint16(data[i : i+2])
		if isGREASE(v) {
			continue
		}
		if v > maxVer {
			maxVer = v
		}
	}
	return maxVer, maxVer != 0
}

func parseSignatureAlgorithms(data []byte) []uint16 {
	if len(data) < 2 {
		return nil
	}
	listLen := int(binary.BigEndian.Uint16(data[0:2]))
	if listLen%2 != 0 || len(data) < 2+listLen {
		return nil
	}
	var out []uint16
	for i := 2; i < 2+listLen; i += 2 {
		v := binary.BigEndian.Uint16(data[i : i+2])
		if !isGREASE(v) {
			out = append(out, v)
		}
	}
	return out
}

// Fingerprinter provides the cached JA4 fingerprint for a connection.
type Fingerprinter interface {
	JA4() string
}

type conn struct {
	net.Conn
	peeked []byte
	offset int
	done   bool
	ja4    atomic.Pointer[string]
}

// WrapConn wraps a raw TCP/PROXY net.Conn so its initial TLS ClientHello record
// is peeked non-destructively before crypto/tls consumes it, computing the
// JA4 fingerprint once and caching it on the connection.
func WrapConn(c net.Conn) net.Conn {
	if c == nil {
		return nil
	}
	if _, ok := c.(Fingerprinter); ok {
		return c
	}
	return &conn{Conn: c}
}

func (c *conn) Read(b []byte) (int, error) {
	if !c.done {
		c.capture()
	}
	if c.offset < len(c.peeked) {
		n := copy(b, c.peeked[c.offset:])
		c.offset += n
		if c.offset == len(c.peeked) {
			// Release buffered handshake bytes once replayed to crypto/tls.
			c.peeked = nil
		}
		return n, nil
	}
	return c.Conn.Read(b)
}

func (c *conn) capture() {
	c.done = true

	var hdr [5]byte
	if _, err := io.ReadFull(c.Conn, hdr[:]); err != nil {
		return
	}
	if hdr[0] != recordTypeHandshake {
		c.peeked = hdr[:]
		return
	}
	recLen := int(binary.BigEndian.Uint16(hdr[3:5]))
	if recLen <= 0 || recLen > maxClientHelloRecordBytes {
		c.peeked = hdr[:]
		return
	}
	buf := make([]byte, 5+recLen)
	copy(buf[:5], hdr[:])
	if _, err := io.ReadFull(c.Conn, buf[5:]); err != nil {
		// Replay whatever was read so crypto/tls handles the EOF/error cleanly.
		c.peeked = buf[:5]
		return
	}
	c.peeked = buf
	if fp, err := Compute(buf); err == nil {
		c.ja4.Store(&fp)
	}
}

// JA4 returns the cached JA4 fingerprint for this connection, or "" if the
// connection was not TLS or the ClientHello could not be parsed.
func (c *conn) JA4() string {
	if fp := c.ja4.Load(); fp != nil {
		return *fp
	}
	return ""
}

// NetConn returns the underlying net.Conn (matching Go's net.Conn unwrapping convention).
func (c *conn) NetConn() net.Conn {
	return c.Conn
}

type listener struct {
	net.Listener
}

// WrapListener wraps a net.Listener so every accepted connection records its JA4
// TLS fingerprint on the initial ClientHello handshake.
func WrapListener(l net.Listener) net.Listener {
	if l == nil {
		return nil
	}
	return &listener{Listener: l}
}

func (l *listener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return WrapConn(c), nil
}

type contextKey struct{}

var ja4Key contextKey

// ContextWithConn inspects c (unwrapping *tls.Conn if needed) and attaches its
// Fingerprinter to ctx when available.
func ContextWithConn(ctx context.Context, c net.Conn) context.Context {
	if fp := extractFingerprinter(c); fp != nil {
		return context.WithValue(ctx, ja4Key, fp)
	}
	return ctx
}

// FromContext returns the cached JA4 fingerprint from ctx, or "" if unavailable.
func FromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if fp, ok := ctx.Value(ja4Key).(Fingerprinter); ok && fp != nil {
		return fp.JA4()
	}
	return ""
}

func extractFingerprinter(c net.Conn) Fingerprinter {
	for c != nil {
		if fp, ok := c.(Fingerprinter); ok {
			return fp
		}
		if tc, ok := c.(*tls.Conn); ok {
			c = tc.NetConn()
			continue
		}
		if unwrapper, ok := c.(interface{ NetConn() net.Conn }); ok {
			c = unwrapper.NetConn()
			continue
		}
		break
	}
	return nil
}

// ExtractFromBytes is a convenience helper for unit tests or direct ClientHello inspection.
func ExtractFromBytes(raw []byte) string {
	fp, err := Compute(bytes.Clone(raw))
	if err != nil {
		return ""
	}
	return fp
}
