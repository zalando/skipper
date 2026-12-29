package cache

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zalando/skipper/filters"
)

// Force mode is cache(ttl, errorTTL[, staleIfError[, keyHeaders]]). The
// swrWindow argument that used to sit before staleIfError is gone.
func TestCreateFilter_ForceModeSignature(t *testing.T) {
	spec := NewCacheFilter(Options{MaxBytes: 1 << 20})
	t.Cleanup(func() { spec.(*cacheSpec).Close() })

	for _, tc := range []struct {
		name         string
		args         []any
		staleIfError time.Duration
		keyHeaders   []string
	}{
		{"ttl and errorTTL", []any{"5m", "15s"}, 0, nil},
		{"with staleIfError", []any{"5m", "15s", "60s"}, 60 * time.Second, nil},
		{"with staleIfError and keyHeaders", []any{"5m", "15s", "60s", "X-Tenant-ID"}, 60 * time.Second, []string{"X-Tenant-Id"}},
		{"zero staleIfError and keyHeaders", []any{"5m", "15s", "0s", "Authorization"}, 0, []string{"Authorization"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := spec.CreateFilter(tc.args)
			if err != nil {
				t.Fatalf("CreateFilter(%v): %v", tc.args, err)
			}
			cf := f.(*cacheFilter)
			if cf.rfcMode {
				t.Fatal("expected force mode")
			}
			if cf.ttl != 5*time.Minute || cf.errorTTL != 15*time.Second {
				t.Fatalf("ttl, errorTTL = %v, %v", cf.ttl, cf.errorTTL)
			}
			if cf.staleIfError != tc.staleIfError {
				t.Fatalf("staleIfError = %v, want %v", cf.staleIfError, tc.staleIfError)
			}
			if strings.Join(cf.keyHeaders, ",") != strings.Join(tc.keyHeaders, ",") {
				t.Fatalf("keyHeaders = %v, want %v", cf.keyHeaders, tc.keyHeaders)
			}
		})
	}
}

// The old form has an swrWindow as the third argument. It must fail to load
// with an error that names the new signature, not be read with the arguments
// shifted by one.
func TestCreateFilter_OldSignatureIsRejected(t *testing.T) {
	spec := NewCacheFilter(Options{MaxBytes: 1 << 20})
	t.Cleanup(func() { spec.(*cacheSpec).Close() })

	for _, tc := range []struct {
		name string
		args []any
	}{
		{"swrWindow, staleIfError and keyHeaders", []any{"5m", "15s", "30s", "60s", "X-Tenant-ID"}},
		{"swrWindow and staleIfError", []any{"5m", "15s", "0s", "60s"}},
		{"too many arguments", []any{"5m", "15s", "60s", "X-Tenant-ID", "extra"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := spec.CreateFilter(tc.args)
			if err == nil {
				t.Fatalf("CreateFilter(%v): expected an error", tc.args)
			}
			if !errors.Is(err, filters.ErrInvalidFilterParameters) {
				t.Fatalf("error %v does not wrap ErrInvalidFilterParameters", err)
			}
			if !strings.Contains(err.Error(), "swrWindow") || !strings.Contains(err.Error(), "ttl, errorTTL[, staleIfError[, keyHeaders]]") {
				t.Fatalf("error does not explain the new signature: %v", err)
			}
		})
	}
}

// In force mode an entry is kept for ttl + staleIfError and nothing else.
func TestForceModeRetentionIsStaleIfError(t *testing.T) {
	spec := NewCacheFilter(Options{MaxBytes: 1 << 20})
	t.Cleanup(func() { spec.(*cacheSpec).Close() })

	f, err := spec.CreateFilter([]any{"5m", "15s", "60s"})
	if err != nil {
		t.Fatal(err)
	}
	cf := f.(*cacheFilter)

	if got := cf.resolveSWR(200, cacheDirectives{staleWhileRevalidate: -1}); got != 0 {
		t.Fatalf("force mode must not set a stale-while-revalidate window, got %v", got)
	}
}
