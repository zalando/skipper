package ratelimit

import (
	"fmt"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/zalando/skipper/net"
	"github.com/zalando/skipper/net/redistest"
	"github.com/zalando/skipper/net/valkeytest"
)

func Test_newClusterRateLimiter(t *testing.T) {
	redisAddr, done := redistest.NewTestRedis(t)
	defer done()
	valkeyAddr, done2 := valkeytest.NewTestValkey(t)
	defer done2()

	redisRing := net.NewRedisRingClient(
		&net.RedisOptions{
			Addrs: []string{redisAddr},
		},
	)
	defer redisRing.Close()

	valkeyRing, err := net.NewValkeyRingClient(&net.ValkeyOptions{
		Addrs: []string{valkeyAddr},
	})
	if err != nil {
		t.Fatalf("Failed to create valkey ring client: %v", err)
	}
	defer valkeyRing.Close()

	for _, tt := range []struct {
		name       string
		settings   Settings
		redisRing  *net.RedisRingClient
		valkeyRing *net.ValkeyRingClient
		group      string
		want       limiter
	}{
		{
			name:      "no ring",
			settings:  Settings{},
			redisRing: nil,
			group:     "",
			want:      voidRatelimit{},
		},
		{
			name: "a redis ring",
			settings: Settings{
				MaxHits:    10,
				TimeWindow: 3 * time.Second,
			},
			redisRing: redisRing,
			group:     "mygroup",
			want: &clusterLimitRedis{
				group:      "mygroup",
				maxHits:    10,
				window:     3 * time.Second,
				ringClient: redisRing,
			},
		},
		{
			name: "a valkey ring",
			settings: Settings{
				MaxHits:    10,
				TimeWindow: 3 * time.Second,
			},
			valkeyRing: valkeyRing,
			group:      "mygroup",
			want: &clusterLimitValkey{
				group:      "mygroup",
				maxHits:    10,
				window:     3 * time.Second,
				ringClient: valkeyRing,
			},
		},
		{
			name: "a redis and valkey ring",
			settings: Settings{
				MaxHits:    10,
				TimeWindow: 3 * time.Second,
			},
			redisRing:  redisRing,
			valkeyRing: valkeyRing,
			group:      "mygroup",
			want: &clusterLimitValkey{
				group:      "mygroup",
				maxHits:    10,
				window:     3 * time.Second,
				ringClient: valkeyRing,
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			defer tt.want.Close()

			got := newClusterRateLimiter(tt.settings, tt.redisRing, tt.valkeyRing, tt.group)
			defer got.Close()

			gotT := fmt.Sprintf("%T", got)
			wantT := fmt.Sprintf("%T", tt.want)
			if gotT != wantT {
				t.Errorf("Failed to get clusterRatelimiter want %v, got %v", tt.want, got)
			}
		})
	}
}

func TestNextSlidingWindowNanos(t *testing.T) {
	var last atomic.Int64
	base := int64(1_700_000_000_000_000_000)

	assert.Equal(t, base, nextSlidingWindowNanos(&last, base))
	assert.Equal(t, base+1, nextSlidingWindowNanos(&last, base))
	assert.Equal(t, base+2, nextSlidingWindowNanos(&last, base-500))
	assert.Equal(t, base+100, nextSlidingWindowNanos(&last, base+100))

	backwardStep := base - int64(5*time.Second)
	assert.Equal(t, backwardStep, nextSlidingWindowNanos(&last, backwardStep))
	assert.Equal(t, backwardStep+1, nextSlidingWindowNanos(&last, backwardStep))
}

func TestSlidingWindowTTLSec(t *testing.T) {
	for _, tt := range []struct {
		window time.Duration
		want   int64
	}{
		{window: -5 * time.Second, want: 1},
		{window: 0, want: 1},
		{window: 200 * time.Millisecond, want: 2},
		{window: time.Second, want: 2},
		{window: 1500 * time.Millisecond, want: 3},
		{window: 10 * time.Second, want: 11},
		{window: time.Duration(math.MaxInt64) - 1500*time.Millisecond, want: 9223372037},
	} {
		t.Run(tt.window.String(), func(t *testing.T) {
			assert.Equal(t, tt.want, slidingWindowTTLSec(tt.window))
		})
	}
}
