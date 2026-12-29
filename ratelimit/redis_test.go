package ratelimit

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"
	"github.com/zalando/skipper/metrics"
	"github.com/zalando/skipper/metrics/metricstest"
	"github.com/zalando/skipper/net"
	"github.com/zalando/skipper/net/redistest"
	"github.com/zalando/skipper/otel/oteltest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_clusterLimitRedis_WithPass(t *testing.T) {
	const redisPassword = "pass"

	redisAddr, done := redistest.NewTestRedisWithPassword(t, redisPassword)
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
	}{
		{
			name:       "correct password",
			settings:   clusterClientLimit,
			args:       "clientAuth",
			addrs:      []string{redisAddr},
			password:   redisPassword,
			iterations: 6,
			want:       append(repeat(true, 5), false),
		},
		{
			name:       "wrong password, fail open",
			settings:   clusterClientLimit,
			args:       "clientAuth",
			addrs:      []string{redisAddr},
			password:   "wrong",
			iterations: 6,
			want:       repeat(true, 6),
		},
		{
			name:       "no password, fail open",
			settings:   clusterClientLimit,
			args:       "clientAuth",
			addrs:      []string{redisAddr},
			password:   "",
			iterations: 6,
			want:       repeat(true, 6),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ringClient := net.NewRedisRingClient(&net.RedisOptions{
				Addrs:    []string{redisAddr},
				Password: tt.password,
			})
			defer ringClient.Close()
			c := newClusterRateLimiterRedis(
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

func Benchmark_clusterLimitRedis_Allow(b *testing.B) {
	redisAddr, done := redistest.NewTestRedis(b)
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

			ringClient := net.NewRedisRingClient(&net.RedisOptions{Addrs: []string{redisAddr}})
			defer ringClient.Close()
			c := newClusterRateLimiterRedis(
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

func Test_clusterLimitRedis_Allow(t *testing.T) {
	redisAddr, done := redistest.NewTestRedis(t)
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
			ringClient := net.NewRedisRingClient(&net.RedisOptions{Addrs: []string{redisAddr}})
			defer ringClient.Close()
			c := newClusterRateLimiterRedis(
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

func Test_clusterLimitRedis_AllowCanceledContext(t *testing.T) {
	for _, failClosed := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail closed %t", failClosed), func(t *testing.T) {
			tracer := oteltest.NewTracer()
			defer tracer.Shutdown(context.Background())
			ringClient := net.NewRedisRingClient(&net.RedisOptions{
				Addrs:  []string{"127.0.0.1:1"},
				Tracer: tracer,
			})
			defer ringClient.Close()

			m := &metricstest.MockMetrics{}
			c := newClusterRateLimiterRedis(Settings{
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

			span := tracer.FindSpan(redisAllowSpanName)
			require.NotNil(t, span)
			_, hasErr := oteltest.Attribute(span, "error")
			assert.False(t, hasErr)
			_, hasRedisErr := oteltest.Attribute(span, redisErrorTag)
			assert.False(t, hasRedisErr)
			_, hasAllowed := oteltest.Attribute(span, "allowed")
			assert.False(t, hasAllowed)
			assert.Empty(t, span.Events)

			m.WithCounters(func(counters map[string]int64) {
				assert.Equal(t, int64(1), counters[RedisMetricsPrefix+"total"])
				assert.NotContains(t, counters, RedisMetricsPrefix+"allows")
				assert.NotContains(t, counters, RedisMetricsPrefix+"forbids")
			})
			m.WithMeasures(func(measures map[string][]time.Duration) {
				assert.Empty(t, measures)
			})
		})
	}
}

func Test_clusterLimitRedis_Delta(t *testing.T) {
	redisAddr, done := redistest.NewTestRedis(t)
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
			ringClient := net.NewRedisRingClient(&net.RedisOptions{Addrs: []string{redisAddr}})
			defer ringClient.Close()
			c := newClusterRateLimiterRedis(
				tt.settings,
				ringClient,
				tt.settings.Group,
			)

			for i := 0; i < tt.iterations; i++ {
				_ = c.Allow(context.Background(), tt.args)
			}
			got := c.Delta(tt.args)
			if tt.want-100*time.Millisecond < got && got < tt.want+100*time.Millisecond {
				t.Errorf("clusterLimitRedis.Delta() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_clusterLimitRedis_Oldest(t *testing.T) {
	redisAddr, done := redistest.NewTestRedis(t)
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
			ringClient := net.NewRedisRingClient(&net.RedisOptions{Addrs: []string{redisAddr}})
			defer ringClient.Close()
			c := newClusterRateLimiterRedis(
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
				t.Errorf("clusterLimitRedis.Oldest() = %v, not within +/- %v from now %v", got, tt.want, now)
			}
		})
	}
}

func Test_clusterLimitRedis_RetryAfter(t *testing.T) {
	redisAddr, done := redistest.NewTestRedis(t)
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
			ringClient := net.NewRedisRingClient(&net.RedisOptions{Addrs: []string{redisAddr}})
			defer ringClient.Close()
			c := newClusterRateLimiterRedis(
				tt.settings,
				ringClient,
				tt.settings.Group,
			)

			for i := 0; i < tt.iterations; i++ {
				_ = c.Allow(context.Background(), tt.args)
			}
			if got := c.RetryAfter(tt.args); got != tt.want {
				t.Errorf("clusterLimitRedis.RetryAfter() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFailOpenOnRedisError(t *testing.T) {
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
	// redis unavailable
	ringClient := net.NewRedisRingClient(&net.RedisOptions{})
	defer ringClient.Close()

	c := newClusterRateLimiterRedis(
		settings,
		ringClient,
		settings.Group,
	)

	allow := c.Allow(context.Background(), "akey")
	if !allow {
		t.Error("expected allow on error")
	}
	m.WithCounters(func(counters map[string]int64) {
		if counters["swarm.redis.total"] != 1 {
			t.Error("expected 1 total")
		}
		if counters["swarm.redis.allows"] != 1 {
			t.Error("expected 1 allow on error")
		}
		if counters["swarm.redis.forbids"] != 0 {
			t.Error("expected no forbids on error")
		}
	})
	m.WithMeasures(func(measures map[string][]time.Duration) {
		if _, ok := measures["swarm.redis.query.allow.failure.agroup"]; !ok {
			t.Error("expected query allow failure on error")
		}
	})
}

func newInspectorRedisClient(t *testing.T, addr string) *redis.Client {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{
		Addr: addr,
		MaintNotificationsConfig: &maintnotifications.Config{
			Mode: maintnotifications.ModeDisabled,
		},
	})
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func Test_clusterLimitRedis_AllowConcurrent(t *testing.T) {
	redisAddr, done := redistest.NewTestRedis(t)
	defer done()

	rdb := newInspectorRedisClient(t, redisAddr)
	ringClient := net.NewRedisRingClient(&net.RedisOptions{Addrs: []string{redisAddr}})
	defer ringClient.Close()

	const (
		maxHits = 2
		workers = 20
		rounds  = 10
	)

	c := newClusterRateLimiterRedis(Settings{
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
		card, err := rdb.ZCard(context.Background(), fullKey).Result()
		require.NoError(t, err)

		assert.Equal(t, int64(maxHits), allowed.Load(), "round %d admitted more than maxHits", round)
		assert.Equal(t, int64(maxHits), card, "round %d ZCARD exceeded maxHits", round)
	}
}

func Test_clusterLimitRedis_AllowNoPersistentKeyOnExpireFailure(t *testing.T) {
	redisAddr, done := redistest.NewTestRedis(t)
	defer done()

	rdb := newInspectorRedisClient(t, redisAddr)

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

			proxy := newRespFaultProxy(t, redisAddr, func(data []byte) bool {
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

			ringClient := net.NewRedisRingClient(&net.RedisOptions{Addrs: []string{proxy.Addr()}})
			defer ringClient.Close()

			c := newClusterRateLimiterRedis(Settings{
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
			pttl, err := rdb.Do(context.Background(), "PTTL", fullKey).Int64()
			require.NoError(t, err)
			assert.Greater(t, pttl, int64(0), "key %s missing or leaked with persistent TTL=%d", fullKey, pttl)
		})
	}
}

func Test_clusterLimitRedis_AllowRetryAfterLostReply(t *testing.T) {
	redisAddr, done := redistest.NewTestRedis(t)
	defer done()

	rdb := newInspectorRedisClient(t, redisAddr)

	var armed atomic.Bool
	var dropNextReply atomic.Bool
	var dropped atomic.Int64
	var evalshaCalls atomic.Int64

	proxy := newRespFaultProxy(t, redisAddr, func(data []byte) bool {
		if armed.Load() && containsRespCommand(data, "evalsha") {
			if evalshaCalls.Add(1) == 1 {
				dropNextReply.Store(true)
			}
		}
		return false
	}, func(_ []byte) bool {
		if dropNextReply.CompareAndSwap(true, false) {
			dropped.Add(1)
			return true
		}
		return false
	})

	ringClient := net.NewRedisRingClient(&net.RedisOptions{Addrs: []string{proxy.Addr()}})
	defer ringClient.Close()

	c := newClusterRateLimiterRedis(Settings{
		Type:       ClusterClientRatelimit,
		MaxHits:    1,
		TimeWindow: 10 * time.Second,
		Group:      "retry-lost-reply",
	}, ringClient, "retry-lost-reply")

	require.True(t, c.Allow(context.Background(), "warmup"))
	armed.Store(true)

	allowed, err := c.allow(context.Background(), "retry-client")
	require.NoError(t, err)
	assert.True(t, allowed)
	assert.Equal(t, int64(1), dropped.Load())
	assert.Equal(t, int64(2), evalshaCalls.Load())

	fullKey := c.prefixKey(getHashedKey("retry-client"))
	card, err := rdb.ZCard(context.Background(), fullKey).Result()
	require.NoError(t, err)
	assert.Equal(t, int64(1), card)

	pttl, err := rdb.Do(context.Background(), "PTTL", fullKey).Int64()
	require.NoError(t, err)
	assert.Greater(t, pttl, int64(0))

	allowed, err = c.allow(context.Background(), "retry-client")
	require.NoError(t, err)
	assert.False(t, allowed)
}

func Test_clusterLimitRedis_AllowTTLAndEdgeCases(t *testing.T) {
	redisAddr, done := redistest.NewTestRedis(t)
	defer done()

	rdb := newInspectorRedisClient(t, redisAddr)
	ringClient := net.NewRedisRingClient(&net.RedisOptions{Addrs: []string{redisAddr}})
	defer ringClient.Close()

	t.Run("sub-second window sets rounded-up TTL and expires", func(t *testing.T) {
		c := newClusterRateLimiterRedis(Settings{
			Type:       ClusterClientRatelimit,
			MaxHits:    5,
			TimeWindow: 200 * time.Millisecond,
			Group:      "subsec",
		}, ringClient, "subsec")

		require.True(t, c.Allow(context.Background(), "client-subsec"))

		fullKey := c.prefixKey(getHashedKey("client-subsec"))
		pttl, err := rdb.Do(context.Background(), "PTTL", fullKey).Int64()
		require.NoError(t, err)
		assert.Greater(t, pttl, int64(1000))
		assert.LessOrEqual(t, pttl, int64(2000))

		require.Eventually(t, func() bool {
			v, err := rdb.Do(context.Background(), "PTTL", fullKey).Int64()
			return err == nil && v == -2
		}, 3500*time.Millisecond, 50*time.Millisecond)
	})

	t.Run("maxHits zero creates no key", func(t *testing.T) {
		c := newClusterRateLimiterRedis(Settings{
			Type:       ClusterClientRatelimit,
			MaxHits:    0,
			TimeWindow: time.Second,
			Group:      "zero",
		}, ringClient, "zero")

		assert.False(t, c.Allow(context.Background(), "client-zero"))

		fullKey := c.prefixKey(getHashedKey("client-zero"))
		pttl, err := rdb.Do(context.Background(), "PTTL", fullKey).Int64()
		require.NoError(t, err)
		assert.Equal(t, int64(-2), pttl)
	})

	t.Run("old and new writers interoperate for Oldest and RetryAfter", func(t *testing.T) {
		c := newClusterRateLimiterRedis(Settings{
			Type:       ClusterClientRatelimit,
			MaxHits:    10,
			TimeWindow: 5 * time.Second,
			Group:      "oldest-burst",
		}, ringClient, "oldest-burst")

		oldTs := time.Now().Add(-time.Second).UnixNano()
		fullKey := c.prefixKey(getHashedKey("client-burst"))
		_, err := ringClient.ZAdd(context.Background(), fullKey, oldTs, float64(oldTs))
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

		_, err = ringClient.ZRem(context.Background(), fullKey, oldTs)
		require.NoError(t, err)

		newOldest := c.Oldest("client-burst")
		assert.False(t, newOldest.IsZero())
		assert.WithinDuration(t, beforeNew, newOldest, time.Second)
		assert.Equal(t, 5, c.RetryAfter("client-burst"))
	})

	t.Run("respects maxmemory OOM on new key", func(t *testing.T) {
		c := newClusterRateLimiterRedis(Settings{
			Type:       ClusterClientRatelimit,
			MaxHits:    5,
			TimeWindow: 10 * time.Second,
			Group:      "oom",
		}, ringClient, "oom")

		require.True(t, c.Allow(context.Background(), "warmup-oom"))

		require.NoError(t, rdb.ConfigSet(context.Background(), "maxmemory-policy", "noeviction").Err())
		require.NoError(t, rdb.ConfigSet(context.Background(), "maxmemory", "1").Err())
		t.Cleanup(func() {
			_ = rdb.ConfigSet(context.Background(), "maxmemory", "0").Err()
		})

		_, err := c.allow(context.Background(), "client-oom")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "OOM")

		fullKey := c.prefixKey(getHashedKey("client-oom"))
		card, err := rdb.ZCard(context.Background(), fullKey).Result()
		require.NoError(t, err)
		assert.Equal(t, int64(0), card)
	})
}

func Benchmark_clusterLimitRedis_AllowAndDeny(b *testing.B) {
	redisAddr, done := redistest.NewTestRedis(b)
	defer done()

	ringClient := net.NewRedisRingClient(&net.RedisOptions{Addrs: []string{redisAddr}})
	defer ringClient.Close()

	b.Run("allow", func(b *testing.B) {
		c := newClusterRateLimiterRedis(Settings{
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
		c := newClusterRateLimiterRedis(Settings{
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
