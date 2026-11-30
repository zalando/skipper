package cache

import (
	"net/http"
	"testing"
)

func TestBehaviorFor(t *testing.T) {
	for _, tt := range []struct {
		method string
		want   methodBehavior
	}{
		{http.MethodGet, methodCacheable},
		{http.MethodHead, methodCacheable},
		{http.MethodPut, methodInvalidate},
		{http.MethodPost, methodInvalidate},
		{http.MethodDelete, methodInvalidate},
		{http.MethodPatch, methodInvalidate},
		{http.MethodOptions, methodBypass},
	} {
		t.Run(tt.method, func(t *testing.T) {
			if got := behaviorFor(tt.method); got != tt.want {
				t.Errorf("behaviorFor(%q) = %d, want %d", tt.method, got, tt.want)
			}
		})
	}
}
