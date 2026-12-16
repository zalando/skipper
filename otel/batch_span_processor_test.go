package otel

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

type testSpanExporter struct {
	export   func(context.Context, []sdktrace.ReadOnlySpan) error
	shutdown func(context.Context) error
}

func (e testSpanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	return e.export(ctx, spans)
}

func (e testSpanExporter) Shutdown(ctx context.Context) error {
	if e.shutdown != nil {
		return e.shutdown(ctx)
	}
	return nil
}

func sampledBatchParent(i int) context.Context {
	return trace.ContextWithRemoteSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{8: byte(i), 15: 1},
		SpanID:     trace.SpanID{1},
		TraceFlags: trace.FlagsSampled,
	}))
}

func TestShardedSpanProcessor(t *testing.T) {
	const workers = 4
	for _, op := range []string{"batch full", "flush", "shutdown", "cancelled shutdown"} {
		t.Run(op, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			started := make(chan [2]trace.TraceID, workers)
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			var exported, closed atomic.Int64
			exportErrs := [workers]error{errors.New("export 0"), errors.New("export 1")}
			exporter := testSpanExporter{
				export: func(_ context.Context, spans []sdktrace.ReadOnlySpan) error {
					if len(spans) != 2 {
						t.Errorf("exported %d spans in a batch, want 2", len(spans))
						return nil
					}
					ids := [2]trace.TraceID{spans[0].SpanContext().TraceID(), spans[1].SpanContext().TraceID()}
					started <- ids
					<-release
					exported.Add(int64(len(spans)))
					if op == "flush" {
						return exportErrs[ids[0][8]]
					}
					return nil
				},
				shutdown: func(context.Context) error {
					if got := exported.Load(); got != 2*workers {
						t.Errorf("exporter closed after %d spans, want %d", got, 2*workers)
					}
					closed.Add(1)
					return nil
				},
			}
			p := newShardedSpanProcessor(exporter, workers, func(opts *sdktrace.BatchSpanProcessorOptions) {
				opts.MaxQueueSize = 16
				opts.MaxExportBatchSize = 8
				if op == "batch full" {
					opts.MaxExportBatchSize = 2
				}
				opts.BatchTimeout = time.Hour
			})
			defer func() {
				unblock()
				if err := p.Shutdown(context.Background()); err != nil {
					t.Error(err)
				}
				if got := closed.Load(); got != 1 {
					t.Errorf("exporter closed %d times, want 1", got)
				}
			}()

			tracer := sdktrace.NewTracerProvider(
				sdktrace.WithSampler(sdktrace.AlwaysSample()),
				sdktrace.WithSpanProcessor(p),
			).Tracer("test")
			for i := range workers {
				for range 2 {
					_, span := tracer.Start(sampledBatchParent(i), "span")
					span.End()
				}
			}

			result := make(chan error, 1)
			switch op {
			case "flush":
				go func() { result <- p.ForceFlush(ctx) }()
			case "shutdown", "cancelled shutdown":
				go func() { result <- p.Shutdown(ctx) }()
			}

			seen := make(map[trace.TraceID]bool)
			for range workers {
				select {
				case ids := <-started:
					if ids[0] != ids[1] || seen[ids[0]] {
						t.Errorf("worker exported mixed or repeated trace IDs: %v", ids)
					}
					seen[ids[0]] = true
				case <-ctx.Done():
					t.Fatalf("only %d/%d workers started exporting concurrently", len(seen), workers)
				}
			}
			if op == "batch full" {
				return
			}
			if op == "cancelled shutdown" {
				cancel()
				if err := <-result; !errors.Is(err, context.Canceled) {
					t.Errorf("Shutdown error = %v, want context.Canceled", err)
				}
				if got := closed.Load(); got != 0 {
					t.Errorf("exporter closed %d times while workers were still exporting", got)
				}
				return
			}

			unblock()
			err := <-result
			if op == "flush" {
				if !errors.Is(err, exportErrs[0]) || !errors.Is(err, exportErrs[1]) {
					t.Errorf("ForceFlush error = %v, want both export errors", err)
				}
				if got := exported.Load(); got != 2*workers {
					t.Errorf("ForceFlush exported %d spans, want %d", got, 2*workers)
				}
			} else if err != nil {
				t.Error(err)
			}
		})
	}
}

type shutdownErrorSpanProcessor struct {
	sdktrace.SpanProcessor
	err error
}

func (p shutdownErrorSpanProcessor) Shutdown(ctx context.Context) error {
	return errors.Join(p.SpanProcessor.Shutdown(ctx), p.err)
}

func TestShardedSpanProcessorShutdownErrors(t *testing.T) {
	first := errors.New("first worker shutdown")
	second := errors.New("second worker shutdown")
	exportErr := errors.New("exporter shutdown")
	p := newShardedSpanProcessor(testSpanExporter{
		shutdown: func(context.Context) error { return exportErr },
	}, 2, sdktrace.WithBatchTimeout(time.Hour))
	p.shards[0] = shutdownErrorSpanProcessor{p.shards[0], first}
	p.shards[1] = shutdownErrorSpanProcessor{p.shards[1], second}

	err := p.Shutdown(t.Context())
	for _, want := range []error{first, second, exportErr} {
		if !errors.Is(err, want) {
			t.Errorf("Shutdown error %v is missing %v", err, want)
		}
	}
}

func BenchmarkBatchSpanProcessorExport(b *testing.B) {
	for _, workers := range []int{1, 4} {
		b.Run("workers="+strconv.Itoa(workers), func(b *testing.B) {
			exporter := testSpanExporter{export: func(context.Context, []sdktrace.ReadOnlySpan) error {
				time.Sleep(time.Millisecond)
				return nil
			}}
			options := &Options{BatchSpanProcessor: BatchSpanProcessor{
				Workers:            workers,
				ScheduleDelay:      time.Hour,
				MaxQueueSize:       16,
				MaxExportBatchSize: 1,
			}}
			provider := sdktrace.NewTracerProvider(
				sdktrace.WithSampler(sdktrace.AlwaysSample()),
				withBatcher(exporter, options),
			)
			b.Cleanup(func() {
				if err := provider.Shutdown(context.Background()); err != nil {
					b.Error(err)
				}
			})
			tracer := provider.Tracer("bench")
			parents := make([]context.Context, 4)
			for i := range parents {
				parents[i] = sampledBatchParent(i)
			}
			b.ReportAllocs()
			for b.Loop() {
				for _, parent := range parents {
					_, span := tracer.Start(parent, "span")
					span.End()
				}
				if err := provider.ForceFlush(b.Context()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
