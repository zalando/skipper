package ratelimit

import (
	"context"
	"net/http"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/zalando/skipper/net"
)

const (
	DefaultMaxhits       = 20
	DefaultTimeWindow    = 1 * time.Second
	DefaultCleanInterval = 60 * time.Second
)

// Registry objects hold the active ratelimiters, ensure synchronized
// access to them, apply default settings and recycle the idle
// ratelimiters.
type Registry struct {
	sync.Mutex
	once       sync.Once
	global     Settings
	lookup     map[Settings]*Ratelimit
	redisRing  *net.RedisRingClient
	valkeyRing *net.ValkeyRingClient
	closed     bool
	ownRing    bool // true only when this registry created the ring
}

// NewRegistry initializes a registry with the provided default settings.
func NewRegistry(settings ...Settings) *Registry {
	r := &Registry{
		once:   sync.Once{},
		global: getRegistryDefaultSettings(),
		lookup: make(map[Settings]*Ratelimit),
	}

	if len(settings) > 0 {
		r.global = settings[0]
	}

	return r
}

func getRegistryDefaultSettings() Settings {
	return Settings{
		Type:          DisableRatelimit,
		MaxHits:       DefaultMaxhits,
		TimeWindow:    DefaultTimeWindow,
		CleanInterval: DefaultCleanInterval,
	}
}

// NewRedisSwarmRegistry initializes a registry with Redis shards and
// the optional provided default settings.
func NewRedisSwarmRegistry(ro *net.RedisOptions, settings ...Settings) *Registry {
	if ro != nil && ro.MetricsPrefix == "" {
		ro.MetricsPrefix = RedisMetricsPrefix
	}

	r := NewRatelimitRegistryRedis(net.NewRedisRingClient(ro), settings...)
	r.ownRing = true
	return r
}

// NewValkeySwarmRegistry initializes a registry with Valkey shards
// and the optional provided default settings.
func NewValkeySwarmRegistry(vo *net.ValkeyOptions, settings ...Settings) (*Registry, error) {
	if vo != nil && vo.MetricsPrefix == "" {
		vo.MetricsPrefix = ValkeyMetricsPrefix
	}

	ring, err := net.NewValkeyRingClient(vo)
	if err != nil {
		return nil, err
	}

	r := NewRatelimitRegistryValkey(ring, settings...)
	r.ownRing = true
	return r, nil
}

// NewRatelimitRegistryRedis creates a registry for the given redis ring client.
func NewRatelimitRegistryRedis(ring *net.RedisRingClient, settings ...Settings) *Registry {
	r := &Registry{
		once:      sync.Once{},
		global:    getRegistryDefaultSettings(),
		lookup:    make(map[Settings]*Ratelimit),
		redisRing: ring,
		ownRing:   false,
	}

	if ring != nil {
		ring.StartMetricsCollection()
	}

	if len(settings) > 0 {
		r.global = settings[0]
	}

	return r
}

// NewRatelimitRegistryValkey creates a registry for the given valkey ring client.
func NewRatelimitRegistryValkey(ring *net.ValkeyRingClient, settings ...Settings) *Registry {
	r := &Registry{
		once:       sync.Once{},
		global:     getRegistryDefaultSettings(),
		lookup:     make(map[Settings]*Ratelimit),
		valkeyRing: ring,
		ownRing:    false,
	}

	if len(settings) > 0 {
		r.global = settings[0]
	}

	return r
}

// Close stops the cleanup goroutines and closes any owned ring.
// Lookups still share limiters, but those created after shutdown are closed
// before they are returned.
func (r *Registry) Close() {
	r.once.Do(func() {
		if r.ownRing {
			if r.redisRing != nil {
				r.redisRing.Close()
			}
			if r.valkeyRing != nil {
				r.valkeyRing.Close()
			}
		}
		r.Lock()
		defer r.Unlock()
		r.closed = true
		for _, rl := range r.lookup {
			rl.Close()
		}
	})
}

type closedLimiter struct{ limiter }

// The client limiter closes its quit channel on every Close call.
func (closedLimiter) Close() {}

func (r *Registry) get(s Settings) *Ratelimit {
	r.Lock()
	defer r.Unlock()

	rl, ok := r.lookup[s]
	if !ok {
		rl = newRatelimit(s, r.redisRing, r.valkeyRing)
		if r.closed {
			rl.Close()
			rl.impl = closedLimiter{rl.impl}
		}
		r.lookup[s] = rl
	}

	return rl
}

// Get returns a Ratelimit instance for provided Settings
func (r *Registry) Get(s Settings) *Ratelimit {
	if s.Type == DisableRatelimit || s.Type == NoRatelimit {
		return nil
	}
	return r.get(s)
}

// Check returns Settings used and the retry-after duration in case of
// request is ratelimited. Otherwise, return the Settings and 0. It is
// only used in the global ratelimit facility.
func (r *Registry) Check(req *http.Request) (Settings, int) {
	if r == nil {
		return Settings{}, 0
	}

	s := r.global

	rlimit := r.Get(s)

	switch s.Type {
	case ClusterServiceRatelimit:
		fallthrough
	case ServiceRatelimit:
		if rlimit.Allow(context.Background(), "") {
			return s, 0
		}
		return s, rlimit.RetryAfter("")

	case LocalRatelimit:
		log.Warning("LocalRatelimit is deprecated, please use ClientRatelimit instead")
		fallthrough
	case ClusterClientRatelimit:
		fallthrough
	case ClientRatelimit:
		ip := net.RemoteHost(req)
		if !rlimit.Allow(context.Background(), ip.String()) {
			return s, rlimit.RetryAfter(ip.String())
		}
	}

	return Settings{}, 0
}
