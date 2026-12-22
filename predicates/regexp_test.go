package predicates

import (
	"regexp"
	"sync"
	"testing"
)

func TestCompileRegexpCacheHit(t *testing.T) {
	const expr = `^test-cache-hit-[0-9]+\.example\.org$`

	rx1, err := CompileRegexp(expr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	rx2, err := CompileRegexp(expr)
	if err != nil {
		t.Fatalf("unexpected error on second compile: %v", err)
	}

	if rx1 != rx2 {
		t.Fatal("expected cached *regexp.Regexp pointer to be reused")
	}

	if !rx1.MatchString("test-cache-hit-42.example.org") {
		t.Fatal("expected compiled regexp to match")
	}
}

func TestCompileRegexpInvalidNotCached(t *testing.T) {
	const expr = "[invalid-regexp"

	for i := range 2 {
		rx, err := CompileRegexp(expr)
		if err == nil {
			t.Fatalf("attempt %d: expected error for invalid regexp, got nil", i)
		}
		if rx != nil {
			t.Fatalf("attempt %d: expected nil regexp on error, got %v", i, rx)
		}
	}
}

func TestCompileRegexpConcurrent(t *testing.T) {
	const (
		validExpr   = `^concurrent-[a-z]+-[0-9]+$`
		invalidExpr = `(**invalid`
		workers     = 32
	)

	results := make([]*regexp.Regexp, workers)
	errs := make([]error, workers)

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = CompileRegexp(validExpr)
			if rx, err := CompileRegexp(invalidExpr); err == nil || rx != nil {
				t.Errorf("expected error for invalid regexp, got rx=%v err=%v", rx, err)
			}
		}(i)
	}

	close(start)
	wg.Wait()

	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if results[i] != results[0] {
			t.Fatalf("worker %d got different *regexp.Regexp pointer", i)
		}
	}
}

func BenchmarkCompileRegexp(b *testing.B) {
	const expr = `^(api|www)[.]example[.]org[.]?(:[0-9]+)?$`

	b.Run("uncached", func(b *testing.B) {
		for b.Loop() {
			if _, err := regexp.Compile(expr); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("cached", func(b *testing.B) {
		if _, err := CompileRegexp(expr); err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		for b.Loop() {
			if _, err := CompileRegexp(expr); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("cached_parallel", func(b *testing.B) {
		if _, err := CompileRegexp(expr); err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if _, err := CompileRegexp(expr); err != nil {
					b.Fatal(err)
				}
			}
		})
	})
}
