package ratelimit

import (
	_ "embed"
	"sync/atomic"
	"time"

	"github.com/zalando/skipper/net"
)

const (
	swarmPrefix          = `ratelimit.`
	swarmKeyFormat       = swarmPrefix + "%s.%s"
	maxBackwardClockBump = int64(time.Millisecond)
)

//go:embed slidingwindow.lua
var slidingWindowScript string

func nextSlidingWindowNanos(last *atomic.Int64, now int64) int64 {
	for {
		prev := last.Load()
		next := now
		if next <= prev && prev-next < maxBackwardClockBump {
			next = prev + 1
		}
		if last.CompareAndSwap(prev, next) {
			return next
		}
	}
}

func slidingWindowTTLSec(window time.Duration) int64 {
	if window <= 0 {
		return 1
	}
	sec := int64(window / time.Second)
	if window%time.Second != 0 {
		sec++
	}
	return sec + 1
}

// newClusterRateLimiter will return a limiter instance, that has a
// cluster wide knowledge of ongoing requests. Settings are the normal
// ratelimit settings. redisRing to configure Redis ring shard cluster
// rate limit. valkeyRing to configure a Valkey ring shard cluster rate
// limit. group is the ratelimit group that can span one or multiple
// routes.
func newClusterRateLimiter(s Settings, redisRing *net.RedisRingClient, valkeyRing *net.ValkeyRingClient, group string) limiter {
	if valkeyRing != nil {
		if l := newClusterRateLimiterValkey(s, valkeyRing, group); l != nil {
			return l
		}
	}
	if redisRing != nil {
		if l := newClusterRateLimiterRedis(s, redisRing, group); l != nil {
			return l
		}
	}
	return voidRatelimit{}
}
