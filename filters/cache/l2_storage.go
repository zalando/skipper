package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/zalando/skipper/metrics"
)

const defaultMinTTL = time.Minute

// L2Client provides the key-value operations required by L2Storage.
type L2Client interface {
	Get(ctx context.Context, key string) (string, error)
	SetWithExpire(ctx context.Context, key string, value string, expire time.Duration) error
	Del(ctx context.Context, key string) (int64, error)
}

// L2Storage implements Storage using a L2Client with
// write-through warming of LRUStorage (L1). On L2Client Set errors, L1
// is used as a fallback. On L2Client Get errors, a local copy still
// inside stale-if-error is served; otherwise the request is a miss.
type L2Storage struct {
	l2client L2Client
	l1       *LRUStorage
	metrics  metrics.Metrics
	l1TTL    time.Duration // max TTL for write-through L1 warming; 0 = write-around

	isNoErr func(error) bool
}

// NewL2Storage creates a *L2Storage backed by ring (L2) with l1 as the
// fallback in-memory cache. m is used to record per-operation counters:
//
//   - l1_hit           — L1 returned a warm entry; L2 not consulted
//   - l2_miss          — clean cache miss (key not found in L2)
//   - l2_get_error     — L2 error on Get
//   - l1_error_serve   — L2 Get error served from an L1 copy inside stale-if-error
//   - l2_set_fallback  — L2 error on Set; entry written to L1 only
//   - l2_hit           — successful L2 Get (entry returned from L2)
//
// Pass metrics.Default when no test-scoped metrics collector is needed.
func NewL2Storage(l2client L2Client, l1 *LRUStorage, m metrics.Metrics, l1TTL time.Duration, isNoErr func(error) bool) *L2Storage {
	if l1TTL < 0 {
		log.Warnf("cache: NewL2Storage: l1TTL must be >= 0: %v", l1TTL)
		l1TTL = defaultMinTTL
	}
	return &L2Storage{
		l2client: l2client,
		l1:       l1,
		metrics:  m,
		l1TTL:    l1TTL,
		isNoErr:  isNoErr,
	}
}

func (s *L2Storage) Get(ctx context.Context, key string) (*Entry, error) {
	return s.get(ctx, key, true)
}

// GetSilent behaves like Get but suppresses lookup-outcome metrics.
// Storage timing, storage-error reporting, and L1 warming are preserved.
func (s *L2Storage) GetSilent(ctx context.Context, key string) (*Entry, error) {
	return s.get(ctx, key, false)
}

func (s *L2Storage) get(ctx context.Context, key string, recordOutcomeMetrics bool) (*Entry, error) {
	// L1-first: a warmed copy is served without L2 only before its local
	// deadline and while fresh. A fallback copy (no deadline) is served
	// while fresh. Anything else falls through so another instance's copy
	// is not bypassed.
	var local *Entry
	if e, err := s.l1.Get(ctx, key); err == nil && e != nil {
		local = e
		if serveLocalWithoutL2(e, time.Now()) {
			if recordOutcomeMetrics {
				s.metrics.IncCounter("cache.l1_hit")
				if p, ok := s.metrics.(interface{ IncCacheResult(string, string) }); ok {
					p.IncCacheResult("l1_hit", statusCodeClass(e.StatusCode))
				}
			}
			return e, nil
		}
	}

	l2Start := time.Now()
	data, err := s.l2client.Get(ctx, key)
	s.metrics.MeasureSince("cache.l2_get_duration", l2Start)
	if err != nil {
		if s.isNoErr(err) {
			if recordOutcomeMetrics {
				s.metrics.IncCounter("cache.l2_miss")
				if p, ok := s.metrics.(interface{ IncCacheResult(string, string) }); ok {
					p.IncCacheResult("l2_miss", "n/a")
				}
			}
			return nil, nil
		}
		if recordOutcomeMetrics {
			s.metrics.IncCounter("cache.l2_get_error")
			if p, ok := s.metrics.(interface{ IncCacheResult(string, string) }); ok {
				p.IncCacheResult("l2_get_error", "n/a")
			}
		}
		if local != nil && insideStaleIfError(local, time.Now()) {
			if recordOutcomeMetrics {
				s.metrics.IncCounter("cache.l1_error_serve")
				if p, ok := s.metrics.(interface{ IncCacheResult(string, string) }); ok {
					p.IncCacheResult("l1_error_serve", statusCodeClass(local.StatusCode))
				}
			}
			return local, nil
		}
		log.WithError(err).Error("cache: L2 Get failed, treating as miss")
		return nil, nil
	}
	var e Entry
	if err := json.Unmarshal([]byte(data), &e); err != nil {
		if p, ok := s.metrics.(interface{ IncStorageError(string, string) }); ok {
			p.IncStorageError("l2", "get")
		}
		return nil, fmt.Errorf("cache: decode L2 entry: %w", err)
	}
	if recordOutcomeMetrics {
		s.metrics.IncCounter("cache.l2_hit")
		if p, ok := s.metrics.(interface{ IncCacheResult(string, string) }); ok {
			p.IncCacheResult("l2_hit", statusCodeClass(e.StatusCode))
		}
	}
	// Unconditional (even for the silent path): this is a caching side effect of
	// having read the entry, not an outcome metric, and skipping it would make
	// sentinel lookups needlessly re-fetch from L2 every time.
	s.warmL1(ctx, key, &e)
	return &e, nil
}

func (s *L2Storage) Set(ctx context.Context, key string, entry *Entry) error {
	data, err := json.Marshal(entry)
	if err != nil {
		if p, ok := s.metrics.(interface{ IncStorageError(string, string) }); ok {
			p.IncStorageError("l2", "set")
		}
		return fmt.Errorf("cache: encode L2 entry: %w", err)
	}

	l2TTL := entry.TTL + max(entry.StaleIfError, entry.StaleWhileRevalidate)
	if l2TTL <= 0 {
		l2TTL = time.Minute
	}

	l2Start := time.Now()
	err = s.l2client.SetWithExpire(ctx, key, string(data), l2TTL)
	s.metrics.MeasureSince("cache.l2_set_duration", l2Start)
	if err != nil {
		s.metrics.IncCounter("cache.l2_set_fallback")
		if p, ok := s.metrics.(interface{ IncCacheResult(string, string) }); ok {
			p.IncCacheResult("l2_set_fallback", statusCodeClass(entry.StatusCode))
		}
		log.WithError(err).Error("cache: L2 Set failed, falling back to L1")
		return s.l1.Set(ctx, key, entry)
	}

	s.warmL1(ctx, key, entry)
	return nil
}

// warmL1 copies a fresh entry into L1 without resetting its freshness.
// The local-serve deadline is min(l1TTL, remaining freshness). Entries
// that are only inside stale-if-error are not warmed, so L1 is not
// retained beyond L2 expiry.
func (s *L2Storage) warmL1(ctx context.Context, key string, entry *Entry) {
	if s.l1TTL <= 0 || entry == nil || entry.TTL <= 0 {
		return
	}
	remaining := entry.TTL - time.Since(entry.CreatedAt)
	if remaining <= 0 {
		return
	}
	warmed := *entry
	warmed.LocalServeUntil = time.Now().Add(min(s.l1TTL, remaining))
	_ = s.l1.Set(ctx, key, &warmed)
}

func serveLocalWithoutL2(e *Entry, now time.Time) bool {
	if e == nil || e.TTL <= 0 || now.After(e.CreatedAt.Add(e.TTL)) {
		return false
	}
	if e.LocalServeUntil.IsZero() {
		return true
	}
	return now.Before(e.LocalServeUntil)
}

func insideStaleIfError(e *Entry, now time.Time) bool {
	if e == nil || e.TTL <= 0 {
		return false
	}
	return !now.After(e.CreatedAt.Add(e.TTL + e.StaleIfError))
}

func (s *L2Storage) Delete(ctx context.Context, key string) error {
	// L2 errors are best-effort — L1 delete always runs.
	// Note: only the local process's L1 is cleared. Other Skipper processes in the
	// fleet retain their own L1 copies until the local-serve deadline.
	if _, err := s.l2client.Del(ctx, key); err != nil {
		log.WithError(err).Error("cache: L2 Delete failed")
		if p, ok := s.metrics.(interface{ IncStorageError(string, string) }); ok {
			p.IncStorageError("l2", "delete")
		}
	}
	return s.l1.Delete(ctx, key)
}
