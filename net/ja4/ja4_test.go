package ja4

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"io"
	"math/big"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// buildTestClientHello constructs a valid TLS ClientHello record for deterministic testing.
func buildTestClientHello(
	legacyVersion uint16,
	ciphers []uint16,
	sni string,
	alpns []string,
	supportedVersions []uint16,
	sigAlgs []uint16,
	extraExts []uint16,
) []byte {
	var body []byte

	// Legacy version (2 bytes) + 32-byte random + 0-length session ID
	verBytes := make([]byte, 2)
	binary.BigEndian.PutUint16(verBytes, legacyVersion)
	body = append(body, verBytes...)
	body = append(body, make([]byte, 32)...)
	body = append(body, 0x00) // session ID len = 0

	// Cipher suites
	csBytes := make([]byte, 2+len(ciphers)*2)
	binary.BigEndian.PutUint16(csBytes[0:2], uint16(len(ciphers)*2))
	for i, c := range ciphers {
		binary.BigEndian.PutUint16(csBytes[2+i*2:4+i*2], c)
	}
	body = append(body, csBytes...)

	// Compression methods: 1 byte (null compression 0x00)
	body = append(body, 0x01, 0x00)

	// Extensions
	var exts []byte
	appendExt := func(typ uint16, data []byte) {
		hdr := make([]byte, 4)
		binary.BigEndian.PutUint16(hdr[0:2], typ)
		binary.BigEndian.PutUint16(hdr[2:4], uint16(len(data)))
		exts = append(exts, hdr...)
		exts = append(exts, data...)
	}

	if sni != "" {
		nameBytes := []byte(sni)
		sniData := make([]byte, 2+1+2+len(nameBytes))
		binary.BigEndian.PutUint16(sniData[0:2], uint16(1+2+len(nameBytes)))
		sniData[2] = 0x00 // host_name
		binary.BigEndian.PutUint16(sniData[3:5], uint16(len(nameBytes)))
		copy(sniData[5:], nameBytes)
		appendExt(extServerName, sniData)
	}

	if len(alpns) > 0 {
		var list []byte
		for _, a := range alpns {
			list = append(list, byte(len(a)))
			list = append(list, []byte(a)...)
		}
		alpnData := make([]byte, 2+len(list))
		binary.BigEndian.PutUint16(alpnData[0:2], uint16(len(list)))
		copy(alpnData[2:], list)
		appendExt(extALPN, alpnData)
	}

	if len(supportedVersions) > 0 {
		svData := make([]byte, 1+len(supportedVersions)*2)
		svData[0] = byte(len(supportedVersions) * 2)
		for i, v := range supportedVersions {
			binary.BigEndian.PutUint16(svData[1+i*2:3+i*2], v)
		}
		appendExt(extSupportedVersions, svData)
	}

	if len(sigAlgs) > 0 {
		saData := make([]byte, 2+len(sigAlgs)*2)
		binary.BigEndian.PutUint16(saData[0:2], uint16(len(sigAlgs)*2))
		for i, s := range sigAlgs {
			binary.BigEndian.PutUint16(saData[2+i*2:4+i*2], s)
		}
		appendExt(extSignatureAlgorithms, saData)
	}

	for _, extType := range extraExts {
		appendExt(extType, nil)
	}

	extLenBytes := make([]byte, 2)
	binary.BigEndian.PutUint16(extLenBytes, uint16(len(exts)))
	body = append(body, extLenBytes...)
	body = append(body, exts...)

	// Handshake header (type 0x01 + 3-byte length)
	hs := make([]byte, 4+len(body))
	hs[0] = handshakeTypeClientHello
	hs[1] = byte(len(body) >> 16)
	hs[2] = byte(len(body) >> 8)
	hs[3] = byte(len(body))
	copy(hs[4:], body)

	// TLS Record header (0x16, 0x0301, 2-byte length)
	rec := make([]byte, 5+len(hs))
	rec[0] = recordTypeHandshake
	rec[1] = 0x03
	rec[2] = 0x01
	binary.BigEndian.PutUint16(rec[3:5], uint16(len(hs)))
	copy(rec[5:], hs)

	return rec
}

func TestCompute(t *testing.T) {
	t.Run("TLS 1.3 with SNI, ALPN h2, GREASE filtering, and signature algorithms", func(t *testing.T) {
		raw := buildTestClientHello(
			0x0303, // legacy TLS 1.2
			[]uint16{0x0a0a, 0x1302, 0x1301, 0x1303, 0xfafa}, // includes GREASE 0x0a0a, 0xfafa
			"example.com",
			[]string{"h2", "http/1.1"},
			[]uint16{0x2a2a, 0x0304, 0x0303}, // TLS 1.3 negotiated
			[]uint16{0x0403, 0x0804},
			[]uint16{0x3a3a, extSupportedGroups, extECPointFormats}, // includes GREASE 0x3a3a
		)

		fp, err := Compute(raw)
		require.NoError(t, err)
		// 3 non-GREASE ciphers, 6 non-GREASE extensions (SNI, ALPN, supported_versions, sig_algs, supported_groups, ec_point_formats)
		assert.Equal(t, "t13d0306h2_55b375c5d22e_fb71836bce29", fp)
	})

	t.Run("TLS 1.2 with IP literal SNI and no ALPN", func(t *testing.T) {
		raw := buildTestClientHello(
			0x0303,
			[]uint16{0xc02f, 0xc030},
			"192.168.1.10", // IP literal must be treated as 'i' per JA4 spec
			nil,
			nil,
			nil,
			nil,
		)

		fp, err := Compute(raw)
		require.NoError(t, err)
		// SNI is counted as 1 extension in partA, excluded from partC sorted extensions -> 000000000000
		assert.Equal(t, "t12i020100_04659ec43a24_000000000000", fp)
	})

	t.Run("raw ClientHello without TLS record header", func(t *testing.T) {
		rec := buildTestClientHello(0x0303, []uint16{0x1301}, "skipper.zalando.de", []string{"http/1.1"}, []uint16{0x0304}, nil, nil)
		fpWithRecord, err := Compute(rec)
		require.NoError(t, err)

		fpWithoutRecord, err := Compute(rec[5:])
		require.NoError(t, err)
		assert.Equal(t, fpWithRecord, fpWithoutRecord)
	})

	t.Run("invalid and truncated inputs", func(t *testing.T) {
		_, err := Compute(nil)
		assert.ErrorIs(t, err, ErrTruncatedHandshake)

		_, err = Compute([]byte{0x16, 0x03, 0x01, 0x00, 0x10, 0x01})
		assert.ErrorIs(t, err, ErrTruncatedHandshake)

		// ServerHello (handshake type 0x02)
		_, err = Compute([]byte{0x16, 0x03, 0x01, 0x00, 0x04, 0x02, 0x00, 0x00, 0x00})
		assert.ErrorIs(t, err, ErrNotClientHello)
	})
}

func generateSelfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)

	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}
}

func TestWrapListenerAndContextIntegration(t *testing.T) {
	cert := generateSelfSignedCert(t)
	serverTLS := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"h2", "http/1.1"},
	}

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer rawLn.Close()

	wrappedLn := WrapListener(rawLn)

	var seenFPs atomic.Value
	srv := &http.Server{
		TLSConfig:   serverTLS,
		ConnContext: ContextWithConn,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fp := FromContext(r.Context())
			seenFPs.Store(fp)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(fp))
		}),
	}
	defer srv.Close()

	go func() {
		_ = srv.ServeTLS(wrappedLn, "", "")
	}()

	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true,
				NextProtos:         []string{"h2", "http/1.1"},
				ServerName:         "localhost",
			},
			ForceAttemptHTTP2: true,
		},
	}
	defer client.CloseIdleConnections()

	// Make two requests over the same TLS connection to verify reuse
	var firstFP string
	for i := range 2 {
		resp, err := client.Get("https://" + rawLn.Addr().String() + "/test")
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)

		fp := string(body)
		require.NotEmpty(t, fp)
		assert.Regexp(t, `^t13d\d{4}h2_[0-9a-f]{12}_[0-9a-f]{12}$`, fp)
		if i == 0 {
			firstFP = fp
		} else {
			assert.Equal(t, firstFP, fp)
		}
	}
}

func TestNonTLSConnGracefulFallback(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	wc := WrapConn(c1)
	go func() {
		_, _ = c2.Write([]byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"))
	}()

	buf := make([]byte, 35)
	n, err := io.ReadFull(wc, buf)
	require.NoError(t, err)
	assert.Equal(t, "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n", string(buf[:n]))
	assert.Empty(t, FromContext(ContextWithConn(context.Background(), wc)))
}
