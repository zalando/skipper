package tls

import (
	"context"
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zalando/skipper/filters"
	"github.com/zalando/skipper/filters/filtertest"
	"github.com/zalando/skipper/net/ja4"
)

type stubJA4Conn struct {
	net.Conn
	fp string
}

func (c *stubJA4Conn) JA4() string {
	return c.fp
}

func TestJA4FingerprintFilter(t *testing.T) {
	spec := NewJA4Fingerprint()
	assert.Equal(t, filters.JA4FingerprintName, spec.Name())

	t.Run("invalid parameters", func(t *testing.T) {
		invalidArgs := [][]any{
			{""},
			{123},
			{"ja4", "extra"},
		}
		for _, args := range invalidArgs {
			f, err := spec.CreateFilter(args)
			assert.ErrorIs(t, err, filters.ErrInvalidFilterParameters)
			assert.Nil(t, f)
		}
	})

	t.Run("default stateBag key", func(t *testing.T) {
		f, err := spec.CreateFilter(nil)
		require.NoError(t, err)

		fp := "t13d1516h2_8daaf6152771_b186095e22b6"
		ctx := ja4.ContextWithConn(context.Background(), &stubJA4Conn{fp: fp})
		req := (&http.Request{}).WithContext(ctx)

		fc := &filtertest.Context{
			FRequest:  req,
			FStateBag: make(map[string]any),
		}

		f.Request(fc)
		f.Response(fc)
		assert.Equal(t, fp, fc.StateBag()["ja4"])
	})

	t.Run("custom stateBag key", func(t *testing.T) {
		f, err := spec.CreateFilter([]any{"custom_ja4"})
		require.NoError(t, err)

		fp := "t12i020100_3289d762912b_000000000000"
		ctx := ja4.ContextWithConn(context.Background(), &stubJA4Conn{fp: fp})
		req := (&http.Request{}).WithContext(ctx)

		fc := &filtertest.Context{
			FRequest:  req,
			FStateBag: make(map[string]any),
		}

		f.Request(fc)
		assert.Equal(t, fp, fc.StateBag()["custom_ja4"])
		_, hasDefault := fc.StateBag()["ja4"]
		assert.False(t, hasDefault)
	})

	t.Run("no fingerprint in context leaves stateBag untouched", func(t *testing.T) {
		f, err := spec.CreateFilter(nil)
		require.NoError(t, err)

		fc := &filtertest.Context{
			FRequest:  &http.Request{},
			FStateBag: make(map[string]any),
		}

		f.Request(fc)
		assert.Empty(t, fc.StateBag())
	})
}
