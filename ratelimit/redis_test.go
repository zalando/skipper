package ratelimit

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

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
