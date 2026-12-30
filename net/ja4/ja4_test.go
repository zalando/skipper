package ja4

import (
	"context"
	"crypto/tls"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFromClientHelloInfo(t *testing.T) {
	testCases := []struct {
		name  string
		hello *tls.ClientHelloInfo
		want  string
	}{
		{
			name:  "nil client hello",
			hello: nil,
			want:  "",
		},
		{
			name: "tls 1.3 with sni alpn and grease",
			hello: &tls.ClientHelloInfo{
				ServerName:        "example.org",
				SupportedVersions: []uint16{0x0a0a, tls.VersionTLS13, tls.VersionTLS12},
				CipherSuites: []uint16{
					0x1a1a, // GREASE
					tls.TLS_AES_256_GCM_SHA384,
					tls.TLS_AES_128_GCM_SHA256,
				},
				Extensions: []uint16{
					0x2a2a, // GREASE
					extServerName,
					0x000b, // ec_point_formats
					extALPN,
					0x002b, // supported_versions
				},
				SupportedProtos:  []string{"h2", "http/1.1"},
				SignatureSchemes: []tls.SignatureScheme{tls.ECDSAWithP256AndSHA256, tls.PSSWithSHA256},
			},
			want: "t13d0204h2_",
		},
		{
			name: "tls 1.2 without sni or alpn",
			hello: &tls.ClientHelloInfo{
				SupportedVersions: []uint16{tls.VersionTLS12},
				CipherSuites:      []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256},
				Extensions:        []uint16{0x000a},
			},
			want: "t12i010100_",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := FromClientHelloInfo(tc.hello)
			if tc.want == "" {
				assert.Empty(t, got)
				return
			}
			assert.True(t, len(got) > len(tc.want), "expected full JA4 string, got %q", got)
			assert.Equal(t, tc.want, got[:len(tc.want)])
		})
	}
}

func TestStoreConnContextAndWrapGetConfigForClient(t *testing.T) {
	store := NewStore()
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	ctx, cancel := context.WithCancel(context.Background())
	connCtx := store.ConnContext(ctx, serverConn)

	// Before handshake, fingerprint is empty.
	assert.Empty(t, FromContext(connCtx))

	calledNext := false
	getCfg := store.WrapGetConfigForClient(func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		calledNext = true
		return nil, nil
	})

	hello := &tls.ClientHelloInfo{
		Conn:              serverConn,
		ServerName:        "example.org",
		SupportedVersions: []uint16{tls.VersionTLS13},
		CipherSuites:      []uint16{tls.TLS_AES_128_GCM_SHA256},
		Extensions:        []uint16{extServerName, extALPN, 0x002b},
		SupportedProtos:   []string{"h2"},
		SignatureSchemes:  []tls.SignatureScheme{tls.ECDSAWithP256AndSHA256},
	}

	cfg, err := getCfg(hello)
	assert.NoError(t, err)
	assert.Nil(t, cfg)
	assert.True(t, calledNext)

	got := FromContext(connCtx)
	assert.NotEmpty(t, got)
	assert.Equal(t, FromClientHelloInfo(hello), got)

	// Canceling ctx cleans up the map entry.
	cancel()
}

func TestContextWithFingerprint(t *testing.T) {
	assert.Empty(t, FromContext(context.TODO()))
	assert.Empty(t, FromContext(context.Background()))

	const fp = "t13d1516h2_8daaf6152771_b186095e22b6"
	ctx := ContextWithFingerprint(context.Background(), fp)
	assert.Equal(t, fp, FromContext(ctx))
}
