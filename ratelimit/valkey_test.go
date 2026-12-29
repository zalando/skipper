package ratelimit

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valkey-io/valkey-go"
	"github.com/zalando/skipper/metrics/metricstest"
	"github.com/zalando/skipper/net"
	"github.com/zalando/skipper/net/valkeytest"
	"github.com/zalando/skipper/otel/oteltest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_clusterLimitValkey_WithPass(t *testing.T) {
	const valkeyPassword = "pass"

	valkeyAddr, done := valkeytest.NewTestValkeyWithPassword(t, valkeyPassword)
	defer done()

	clusterClientLimit := Settings{
		Type:       ClusterClientRatelimit,
		Lookuper:   NewHeaderLookuper("X-Test"),
		MaxHits:    5,
		TimeWindow: time.Second,
		Group:      "Auth",
	}

	tests := []struct {
		name       string
		settings   Settings
		iterations int
		args       string
		addrs      []string
		password   string
		want       []bool
		wantErr    bool
	}{
		{
			name:       "correct password",
			settings:   clusterClientLimit,
			args:       "clientAuth",
			addrs:      []string{valkeyAddr},
			password:   valkeyPassword,
			iterations: 6,
			want:       append(repeat(true, 5), false),
		},
		{
			name:     "wrong password, fail",
			addrs:    []string{valkeyAddr},
			password: "wrong",
			wantErr:  true,
		},
		{
			name:     "no password, fail",
			addrs:    []string{valkeyAddr},
			password: "",
			wantErr:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ringClient, err := net.NewValkeyRingClient(&net.ValkeyOptions{
				Addrs:    []string{valkeyAddr},
				Password: tt.password,
			})
			if err != nil && tt.wantErr {
				// valkey client returns an error not as redis which needs special handling to detect errors and ignore errors on creation of the client.
				return
			}
			if err != nil {
				t.Fatalf("Failed to create ValkeyRingClient: %v", err)
			}

			defer ringClient.Close()

			c := newClusterRateLimiterValkey(
				tt.settings,
				ringClient,
				tt.settings.Group,
			)

			var got []bool
			for i := 0; i < tt.iterations; i++ {
				got = append(got, c.Allow(context.Background(), tt.args))
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func Benchmark_clusterLimitValkey_Allow(b *testing.B) {
	valkeyAddr, done := valkeytest.NewTestValkey(b)
	defer done()

	for i := range 21 {
		benchmarkName := fmt.Sprintf("ratelimit with group name of %d symbols", 1<<i)
		b.Run(benchmarkName, func(b *testing.B) {
			groupName := strings.Repeat("a", 1<<i)
			clusterClientLimit := Settings{
				Type:       ClusterClientRatelimit,
				Lookuper:   NewHeaderLookuper("X-Test"),
				MaxHits:    10,
				TimeWindow: time.Second,
				Group:      groupName,
			}

			ringClient, err := net.NewValkeyRingClient(&net.ValkeyOptions{Addrs: []string{valkeyAddr}})
			assert.Nil(b, err, "Failed to create ValkeyRingClient")
			defer ringClient.Close()
			c := newClusterRateLimiterValkey(
				clusterClientLimit,
				ringClient,
				clusterClientLimit.Group,
			)

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				c.Allow(context.Background(), "constant")
			}
		})
	}
}

func Test_clusterLimitValkey_Allow(t *testing.T) {
	valkeyAddr, done := valkeytest.NewTestValkey(t)
	defer done()

	clusterlimit := Settings{
		Type:       ClusterServiceRatelimit,
		Lookuper:   NewHeaderLookuper("X-Test"),
		MaxHits:    10,
		TimeWindow: time.Second,
		Group:      "A",
	}
	clusterClientLimit := Settings{
		Type:       ClusterClientRatelimit,
		Lookuper:   NewHeaderLookuper("X-Test"),
		MaxHits:    10,
		TimeWindow: time.Second,
		Group:      "B",
	}

	tests := []struct {
		name       string
		settings   Settings
		args       string
		iterations int
		want       []bool
	}{
		{
			name:       "simple test clusterRatelimit",
			settings:   clusterlimit,
			args:       "clientA",
			iterations: 1,
			want:       []bool{true},
		},
		{
			name:       "simple test clusterClientRatelimit",
			settings:   clusterClientLimit,
			args:       "clientB",
			iterations: 1,
			want:       []bool{true},
		},
		{
			name:       "simple test clusterRatelimit",
			settings:   clusterlimit,
			args:       "clientA",
			iterations: 20,
			want:       append(repeat(true, 9), repeat(false, 11)...),
		},
		{
			name:       "simple test clusterClientRatelimit",
			settings:   clusterClientLimit,
			args:       "clientB",
			iterations: 12,
			want:       append(repeat(true, 9), repeat(false, 3)...),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ringClient, err := net.NewValkeyRingClient(&net.ValkeyOptions{Addrs: []string{valkeyAddr}})
			assert.Nil(t, err, "Failed to create ValkeyRingClient")
			defer ringClient.Close()
			c := newClusterRateLimiterValkey(
				tt.settings,
				ringClient,
				tt.settings.Group,
			)

			var got []bool
			for i := 0; i < tt.iterations; i++ {
				got = append(got, c.Allow(context.Background(), tt.args))
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func Test_clusterLimitValkey_AllowCanceledContext(t *testing.T) {
	valkeyAddr, done := valkeytest.NewTestValkey(t)
	defer done()

	for _, failClosed := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail closed %t", failClosed), func(t *testing.T) {
			tracer := oteltest.NewTracer()
			defer tracer.Shutdown(context.Background())
			ringClient, err := net.NewValkeyRingClient(&net.ValkeyOptions{
				Addrs:  []string{valkeyAddr},
				Tracer: tracer,
			})
			require.NoError(t, err)
			defer ringClient.Close()

			m := &metricstest.MockMetrics{}
			c := newClusterRateLimiterValkey(Settings{
				Type:       ClusterServiceRatelimit,
				MaxHits:    10,
				TimeWindow: time.Second,
				FailClosed: failClosed,
			}, ringClient, "group")
			c.metrics = m

			parentCtx, parent := tracer.Start(context.Background(), "ingress")
			ctx, cancel := context.WithCancel(parentCtx)
			cancel()

			assert.Equal(t, !failClosed, c.Allow(ctx, "key"))
			parent.End()

			span := tracer.FindSpan(valkeyAllowSpanName)
			require.NotNil(t, span)
			_, hasErr := oteltest.Attribute(span, "error")
			assert.False(t, hasErr)
			_, hasValkeyErr := oteltest.Attribute(span, valkeyErrorTag)
			assert.False(t, hasValkeyErr)
			_, hasAllowed := oteltest.Attribute(span, "allowed")
			assert.False(t, hasAllowed)
			assert.Empty(t, span.Events)

			m.WithCounters(func(counters map[string]int64) {
				assert.Equal(t, int64(1), counters[ValkeyMetricsPrefix+"total"])
				assert.NotContains(t, counters, ValkeyMetricsPrefix+"allows")
				assert.NotContains(t, counters, ValkeyMetricsPrefix+"forbids")
			})
			m.WithMeasures(func(measures map[string][]time.Duration) {
				assert.Empty(t, measures)
			})
		})
	}
}

func Test_clusterLimitValkey_Delta(t *testing.T) {
	valkeyAddr, done := valkeytest.NewTestValkey(t)
	defer done()

	clusterlimit := Settings{
		Type:       ClusterServiceRatelimit,
		Lookuper:   NewHeaderLookuper("X-Test"),
		MaxHits:    10,
		TimeWindow: time.Second,
		Group:      "A",
	}
	clusterClientLimit := Settings{
		Type:       ClusterClientRatelimit,
		Lookuper:   NewHeaderLookuper("X-Test"),
		MaxHits:    10,
		TimeWindow: time.Second,
		Group:      "B",
	}

	tests := []struct {
		name       string
		settings   Settings
		args       string
		iterations int
		want       time.Duration
	}{
		{
			name:       "simple test clusterRatelimit",
			settings:   clusterlimit,
			args:       "clientA",
			iterations: 1,
			want:       200 * time.Millisecond,
		},
		{
			name:       "simple test clusterClientRatelimit",
			settings:   clusterClientLimit,
			args:       "clientB",
			iterations: 1,
			want:       200 * time.Millisecond,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ringClient, err := net.NewValkeyRingClient(&net.ValkeyOptions{Addrs: []string{valkeyAddr}})
			assert.Nil(t, err, "Failed to create ValkeyRingClient")
			defer ringClient.Close()
			c := newClusterRateLimiterValkey(
				tt.settings,
				ringClient,
				tt.settings.Group,
			)

			for i := 0; i < tt.iterations; i++ {
				_ = c.Allow(context.Background(), tt.args)
			}
			got := c.Delta(tt.args)
			if tt.want-100*time.Millisecond < got && got < tt.want+100*time.Millisecond {
				t.Errorf("clusterLimitValkey.Delta() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_clusterLimitValkey_Oldest(t *testing.T) {
	valkeyAddr, done := valkeytest.NewTestValkey(t)
	defer done()

	clusterlimit := Settings{
		Type:       ClusterServiceRatelimit,
		Lookuper:   NewHeaderLookuper("X-Test"),
		MaxHits:    10,
		TimeWindow: time.Second,
		Group:      "A",
	}
	clusterClientLimit := Settings{
		Type:       ClusterClientRatelimit,
		Lookuper:   NewHeaderLookuper("X-Test"),
		MaxHits:    10,
		TimeWindow: time.Second,
		Group:      "B",
	}

	tests := []struct {
		name       string
		settings   Settings
		args       string
		iterations int
		want       time.Duration
	}{
		{
			name:       "simple test clusterRatelimit",
			settings:   clusterlimit,
			args:       "clientA",
			iterations: clusterlimit.MaxHits + 1,
			want:       100 * time.Millisecond,
		},
		{
			name:       "simple test clusterClientRatelimit",
			settings:   clusterClientLimit,
			args:       "clientB",
			iterations: clusterClientLimit.MaxHits,
			want:       100 * time.Millisecond,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ringClient, err := net.NewValkeyRingClient(&net.ValkeyOptions{Addrs: []string{valkeyAddr}})
			assert.Nil(t, err, "Failed to create ValkeyRingClient")
			defer ringClient.Close()
			c := newClusterRateLimiterValkey(
				tt.settings,
				ringClient,
				tt.settings.Group,
			)

			now := time.Now()
			for i := 0; i < tt.iterations; i++ {
				_ = c.Allow(context.Background(), tt.args)
			}
			got := c.Oldest(tt.args)
			if got.Before(now.Add(-tt.want)) && now.Add(tt.want).Before(got) {
				t.Errorf("clusterLimitValkey.Oldest() = %v, not within +/- %v from now %v", got, tt.want, now)
			}
		})
	}
}

func Test_clusterLimitValkey_RetryAfter(t *testing.T) {
	valkeyAddr, done := valkeytest.NewTestValkey(t)
	defer done()

	clusterlimit := Settings{
		Type:       ClusterServiceRatelimit,
		Lookuper:   NewHeaderLookuper("X-Test"),
		MaxHits:    10,
		TimeWindow: 10 * time.Second,
		Group:      "A",
	}
	clusterClientLimit := Settings{
		Type:       ClusterClientRatelimit,
		Lookuper:   NewHeaderLookuper("X-Test"),
		MaxHits:    10,
		TimeWindow: 5 * time.Second,
		Group:      "B",
	}

	tests := []struct {
		name       string
		settings   Settings
		args       string
		iterations int
		want       int
	}{
		{
			name:       "simple test clusterRatelimit",
			settings:   clusterlimit,
			args:       "clientA",
			iterations: clusterlimit.MaxHits + 1,
			want:       10,
		},
		{
			name:       "simple test clusterClientRatelimit",
			settings:   clusterClientLimit,
			args:       "clientB",
			iterations: clusterClientLimit.MaxHits,
			want:       5,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ringClient, err := net.NewValkeyRingClient(&net.ValkeyOptions{Addrs: []string{valkeyAddr}})
			assert.Nil(t, err, "Failed to create ValkeyRingClient")
			defer ringClient.Close()
			c := newClusterRateLimiterValkey(
				tt.settings,
				ringClient,
				tt.settings.Group,
			)

			for i := 0; i < tt.iterations; i++ {
				_ = c.Allow(context.Background(), tt.args)
			}
			if got := c.RetryAfter(tt.args); got != tt.want {
				t.Errorf("clusterLimitValkey.RetryAfter() = %v, want %v", got, tt.want)
			}
		})
	}
}

/* TODO(sszuecs): fail open on rate limit side
func TestFailOpenOnValkeyError(t *testing.T) {
	dm := metrics.Default
	defer func() { metrics.Default = dm }()

	m := &metricstest.MockMetrics{}
	metrics.Default = m

	settings := Settings{
		Type:       ClusterServiceRatelimit,
		MaxHits:    10,
		TimeWindow: 10 * time.Second,
		Group:      "agroup",
	}
	// valkey unavailable
	ringClient, err := net.NewValkeyRingClient(&net.ValkeyOptions{})
	assert.Nil(t, err, "Failed to create ValkeyRingClient")
	defer ringClient.Close()

	c := newClusterRateLimiterValkey(
		settings,
		ringClient,
		settings.Group,
	)

	allow := c.Allow(context.Background(), "akey")
	if !allow {
		t.Error("expected allow on error")
	}
	m.WithCounters(func(counters map[string]int64) {
		if counters["swarm.valkey.total"] != 1 {
			t.Error("expected 1 total")
		}
		if counters["swarm.valkey.allows"] != 1 {
			t.Error("expected 1 allow on error")
		}
		if counters["swarm.valkey.forbids"] != 0 {
			t.Error("expected no forbids on error")
		}
	})
	m.WithMeasures(func(measures map[string][]time.Duration) {
		if _, ok := measures["swarm.valkey.query.allow.failure.agroup"]; !ok {
			t.Error("expected query allow failure on error")
		}
	})
}
*/

func newInspectorValkeyClient(t *testing.T, addr string) valkey.Client {
	t.Helper()
	vdb, err := valkey.NewClient(valkey.ClientOption{
		InitAddress:  []string{addr},
		DisableRetry: true,
	})
	require.NoError(t, err)
	t.Cleanup(vdb.Close)
	return vdb
}

func Test_clusterLimitValkey_AllowConcurrent(t *testing.T) {
	valkeyAddr, done := valkeytest.NewTestValkey(t)
	defer done()

	vdb := newInspectorValkeyClient(t, valkeyAddr)
	ringClient, err := net.NewValkeyRingClient(&net.ValkeyOptions{Addrs: []string{valkeyAddr}})
	require.NoError(t, err)
	defer ringClient.Close()

	const (
		maxHits = 2
		workers = 20
		rounds  = 10
	)

	c := newClusterRateLimiterValkey(Settings{
		Type:       ClusterServiceRatelimit,
		MaxHits:    maxHits,
		TimeWindow: 10 * time.Second,
		Group:      "concurrent",
	}, ringClient, "concurrent")

	for round := range rounds {
		key := fmt.Sprintf("client-%d", round)
		start := make(chan struct{})
		var allowed atomic.Int64
		var wg sync.WaitGroup

		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if c.Allow(context.Background(), key) {
					allowed.Add(1)
				}
			}()
		}

		close(start)
		wg.Wait()

		fullKey := c.prefixKey(getHashedKey(key))
		card, err := vdb.Do(context.Background(), vdb.B().Zcard().Key(fullKey).Build()).AsInt64()
		require.NoError(t, err)

		assert.Equal(t, int64(maxHits), allowed.Load(), "round %d admitted more than maxHits", round)
		assert.Equal(t, int64(maxHits), card, "round %d ZCARD exceeded maxHits", round)
	}
}

func Test_clusterLimitValkey_AllowNoPersistentKeyOnExpireFailure(t *testing.T) {
	valkeyAddr, done := valkeytest.NewTestValkey(t)
	defer done()

	vdb := newInspectorValkeyClient(t, valkeyAddr)

	tests := []struct {
		name            string
		cancelOnCommand bool
	}{
		{
			name:            "drop EXPIRE connection",
			cancelOnCommand: false,
		},
		{
			name:            "cancel context mid-flight",
			cancelOnCommand: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reqCtx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var armed atomic.Bool
			var cancelOnReply atomic.Bool
			var canceled atomic.Bool

			isStandaloneExpire := func(data []byte) bool {
				if containsRespCommand(data, "eval") || containsRespCommand(data, "evalsha") {
					return false
				}
				return containsRespCommand(data, "expire") || containsRespCommand(data, "pexpire")
			}

			proxy := newRespFaultProxy(t, valkeyAddr, func(data []byte) bool {
				if !armed.Load() {
					return false
				}
				if isStandaloneExpire(data) {
					if tt.cancelOnCommand {
						canceled.Store(true)
						cancel()
					}
					return true
				}
				if tt.cancelOnCommand && containsRespCommand(data, "evalsha") {
					cancelOnReply.Store(true)
				}
				return false
			}, func(_ []byte) bool {
				if cancelOnReply.CompareAndSwap(true, false) {
					canceled.Store(true)
					cancel()
					return true
				}
				return false
			})

			ringClient, err := net.NewValkeyRingClient(&net.ValkeyOptions{Addrs: []string{proxy.Addr()}})
			require.NoError(t, err)
			defer ringClient.Close()

			c := newClusterRateLimiterValkey(Settings{
				Type:       ClusterClientRatelimit,
				MaxHits:    5,
				TimeWindow: time.Second,
				Group:      "ttl-leak",
			}, ringClient, "ttl-leak")

			if tt.cancelOnCommand {
				require.True(t, c.Allow(context.Background(), "warmup-"+tt.name))
			}
			armed.Store(true)

			clearText := "transient-client-" + tt.name
			_ = c.Allow(reqCtx, clearText)
			if tt.cancelOnCommand {
				assert.True(t, canceled.Load(), "expected proxy to cancel context mid-flight")
			}

			fullKey := c.prefixKey(getHashedKey(clearText))
			pttl, err := vdb.Do(context.Background(), vdb.B().Pttl().Key(fullKey).Build()).AsInt64()
			require.NoError(t, err)
			assert.Greater(t, pttl, int64(0), "key %s missing or leaked with persistent TTL=%d", fullKey, pttl)
		})
	}
}

func Test_clusterLimitValkey_AllowTTLAndEdgeCases(t *testing.T) {
	valkeyAddr, done := valkeytest.NewTestValkey(t)
	defer done()

	vdb := newInspectorValkeyClient(t, valkeyAddr)
	ringClient, err := net.NewValkeyRingClient(&net.ValkeyOptions{Addrs: []string{valkeyAddr}})
	require.NoError(t, err)
	defer ringClient.Close()

	t.Run("sub-second window sets rounded-up TTL and expires", func(t *testing.T) {
		c := newClusterRateLimiterValkey(Settings{
			Type:       ClusterClientRatelimit,
			MaxHits:    5,
			TimeWindow: 200 * time.Millisecond,
			Group:      "subsec",
		}, ringClient, "subsec")

		require.True(t, c.Allow(context.Background(), "client-subsec"))

		fullKey := c.prefixKey(getHashedKey("client-subsec"))
		pttl, err := vdb.Do(context.Background(), vdb.B().Pttl().Key(fullKey).Build()).AsInt64()
		require.NoError(t, err)
		assert.Greater(t, pttl, int64(1000))
		assert.LessOrEqual(t, pttl, int64(2000))

		require.Eventually(t, func() bool {
			v, err := vdb.Do(context.Background(), vdb.B().Pttl().Key(fullKey).Build()).AsInt64()
			return err == nil && v == -2
		}, 3500*time.Millisecond, 50*time.Millisecond)
	})

	t.Run("maxHits zero creates no key", func(t *testing.T) {
		c := newClusterRateLimiterValkey(Settings{
			Type:       ClusterClientRatelimit,
			MaxHits:    0,
			TimeWindow: time.Second,
			Group:      "zero",
		}, ringClient, "zero")

		assert.False(t, c.Allow(context.Background(), "client-zero"))

		fullKey := c.prefixKey(getHashedKey("client-zero"))
		pttl, err := vdb.Do(context.Background(), vdb.B().Pttl().Key(fullKey).Build()).AsInt64()
		require.NoError(t, err)
		assert.Equal(t, int64(-2), pttl)
	})

	t.Run("old and new writers interoperate for Oldest and RetryAfter", func(t *testing.T) {
		c := newClusterRateLimiterValkey(Settings{
			Type:       ClusterClientRatelimit,
			MaxHits:    10,
			TimeWindow: 5 * time.Second,
			Group:      "oldest-burst",
		}, ringClient, "oldest-burst")

		oldTs := time.Now().Add(-time.Second).UnixNano()
		fullKey := c.prefixKey(getHashedKey("client-burst"))
		_, err := ringClient.ZAdd(context.Background(), fullKey, fmt.Sprintf("%d", oldTs), float64(oldTs))
		require.NoError(t, err)

		beforeNew := time.Now()
		var allowed atomic.Int64
		var wg sync.WaitGroup
		for range 5 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if c.Allow(context.Background(), "client-burst") {
					allowed.Add(1)
				}
			}()
		}
		wg.Wait()
		require.Equal(t, int64(5), allowed.Load())

		oldest := c.Oldest("client-burst")
		assert.Equal(t, time.Unix(0, oldTs), oldest)
		retryAfter := c.RetryAfter("client-burst")
		assert.GreaterOrEqual(t, retryAfter, 4)
		assert.LessOrEqual(t, retryAfter, 5)

		_, err = ringClient.ZRem(context.Background(), fullKey, fmt.Sprintf("%d", oldTs))
		require.NoError(t, err)

		newOldest := c.Oldest("client-burst")
		assert.False(t, newOldest.IsZero())
		assert.WithinDuration(t, beforeNew, newOldest, time.Second)
		assert.Equal(t, 5, c.RetryAfter("client-burst"))
	})

	t.Run("respects maxmemory OOM on new key", func(t *testing.T) {
		c := newClusterRateLimiterValkey(Settings{
			Type:       ClusterClientRatelimit,
			MaxHits:    5,
			TimeWindow: 10 * time.Second,
			Group:      "oom",
		}, ringClient, "oom")

		require.True(t, c.Allow(context.Background(), "warmup-oom"))

		require.NoError(t, vdb.Do(context.Background(), vdb.B().ConfigSet().ParameterValue().ParameterValue("maxmemory-policy", "noeviction").Build()).Error())
		require.NoError(t, vdb.Do(context.Background(), vdb.B().ConfigSet().ParameterValue().ParameterValue("maxmemory", "1").Build()).Error())
		t.Cleanup(func() {
			_ = vdb.Do(context.Background(), vdb.B().ConfigSet().ParameterValue().ParameterValue("maxmemory", "0").Build()).Error()
		})

		_, err := c.allow(context.Background(), "client-oom")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "OOM")

		fullKey := c.prefixKey(getHashedKey("client-oom"))
		card, err := vdb.Do(context.Background(), vdb.B().Zcard().Key(fullKey).Build()).AsInt64()
		require.NoError(t, err)
		assert.Equal(t, int64(0), card)
	})
}

func Benchmark_clusterLimitValkey_AllowAndDeny(b *testing.B) {
	valkeyAddr, done := valkeytest.NewTestValkey(b)
	defer done()

	ringClient, err := net.NewValkeyRingClient(&net.ValkeyOptions{Addrs: []string{valkeyAddr}})
	require.NoError(b, err)
	defer ringClient.Close()

	b.Run("allow", func(b *testing.B) {
		c := newClusterRateLimiterValkey(Settings{
			Type:       ClusterClientRatelimit,
			MaxHits:    1_000_000,
			TimeWindow: time.Minute,
			Group:      "bench-allow",
		}, ringClient, "bench-allow")

		const keyCount = 1024
		keys := make([]string, keyCount)
		for i := range keys {
			keys[i] = fmt.Sprintf("client-%d", i)
		}

		ctx := context.Background()
		i := 0
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if !c.Allow(ctx, keys[i&(keyCount-1)]) {
				b.Fatal("expected allow")
			}
			i++
		}
	})

	b.Run("deny", func(b *testing.B) {
		c := newClusterRateLimiterValkey(Settings{
			Type:       ClusterClientRatelimit,
			MaxHits:    1,
			TimeWindow: time.Minute,
			Group:      "bench-deny",
		}, ringClient, "bench-deny")

		ctx := context.Background()
		_ = c.Allow(ctx, "constant")

		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if c.Allow(ctx, "constant") {
				b.Fatal("expected deny")
			}
		}
	})
}
