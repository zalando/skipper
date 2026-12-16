package otel

import (
	"context"
	"encoding/binary"
	"errors"
	"sync"

	"go.opentelemetry.io/otel/sdk/trace"
)

type shardedSpanProcessor struct {
	shards   []trace.SpanProcessor
	exporter trace.SpanExporter

	shutdownOnce sync.Once
	shutdownDone chan struct{}
	shutdownErr  error
}

type nonClosingSpanExporter struct {
	trace.SpanExporter
}

func (nonClosingSpanExporter) Shutdown(context.Context) error { return nil }

func newShardedSpanProcessor(exporter trace.SpanExporter, workers int, opt trace.BatchSpanProcessorOption) *shardedSpanProcessor {
	p := &shardedSpanProcessor{
		shards:       make([]trace.SpanProcessor, workers),
		exporter:     exporter,
		shutdownDone: make(chan struct{}),
	}
	workerExporter := nonClosingSpanExporter{exporter}
	for i := range p.shards {
		p.shards[i] = trace.NewBatchSpanProcessor(workerExporter, opt)
	}
	return p
}

func (*shardedSpanProcessor) OnStart(context.Context, trace.ReadWriteSpan) {}

func (p *shardedSpanProcessor) OnEnd(span trace.ReadOnlySpan) {
	id := span.SpanContext().TraceID()
	// Padded 64-bit trace IDs have an all-zero upper half.
	hash := binary.LittleEndian.Uint64(id[:8]) ^ binary.LittleEndian.Uint64(id[8:])
	p.shards[hash%uint64(len(p.shards))].OnEnd(span)
}

func (p *shardedSpanProcessor) ForceFlush(ctx context.Context) error {
	return p.runOnShards(ctx, trace.SpanProcessor.ForceFlush)
}

func (p *shardedSpanProcessor) Shutdown(ctx context.Context) error {
	p.shutdownOnce.Do(func() {
		go func() {
			defer close(p.shutdownDone)
			// SDK workers can return on cancellation before they finish draining.
			drainErr := p.runOnShards(context.WithoutCancel(ctx), trace.SpanProcessor.Shutdown)
			p.shutdownErr = errors.Join(drainErr, p.exporter.Shutdown(ctx))
		}()
	})
	select {
	case <-p.shutdownDone:
		return p.shutdownErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *shardedSpanProcessor) runOnShards(ctx context.Context, fn func(trace.SpanProcessor, context.Context) error) error {
	errs := make([]error, len(p.shards))
	var wg sync.WaitGroup
	for i, shard := range p.shards {
		wg.Go(func() {
			errs[i] = fn(shard, ctx)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}
