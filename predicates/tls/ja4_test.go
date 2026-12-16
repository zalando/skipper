package tls

import (
	"context"
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zalando/skipper/net/ja4"
	"github.com/zalando/skipper/predicates"
)

type stubJA4Conn struct {
	net.Conn
	fp string
}

func (c *stubJA4Conn) JA4() string {
	return c.fp
}

func TestJA4Predicate(t *testing.T) {
	spec := NewJA4()
	assert.Equal(t, predicates.JA4Name, spec.Name())

	t.Run("invalid parameters", func(t *testing.T) {
		invalidArgs := [][]any{
			{},
			{""},
			{123},
			{"t13d1516h2_8daaf6152771_b186095e22b6", 456},
			{"t13d1516h2_8daaf6152771_b186095e22b6", ""},
		}
		for _, args := range invalidArgs {
			p, err := spec.Create(args)
			assert.ErrorIs(t, err, predicates.ErrInvalidPredicateParameters)
			assert.Nil(t, p)
		}
	})

	t.Run("single and multiple fingerprint matching", func(t *testing.T) {
		fp1 := "t13d1516h2_8daaf6152771_b186095e22b6"
		fp2 := "t12i020100_3289d762912b_000000000000"
		fpOther := "t13d0306h2_9a3501207c95_b055e132b4f2"

		p, err := spec.Create([]any{fp1, fp2})
		require.NoError(t, err)

		reqWithFP := func(fp string) *http.Request {
			ctx := ja4.ContextWithConn(context.Background(), &stubJA4Conn{fp: fp})
			return (&http.Request{}).WithContext(ctx)
		}

		assert.True(t, p.Match(reqWithFP(fp1)))
		assert.True(t, p.Match(reqWithFP(fp2)))
		assert.False(t, p.Match(reqWithFP(fpOther)))
		assert.False(t, p.Match(reqWithFP("")))
		assert.False(t, p.Match(&http.Request{}))
		assert.False(t, p.Match(nil))
	})
}
