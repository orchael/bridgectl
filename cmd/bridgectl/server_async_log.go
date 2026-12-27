package main

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

// The systemd journal can block writes during host memory pressure. Keep the
// daemon's control and shutdown paths independent of that sink, with bounded
// memory use if it stops consuming records. The consumer reports how many
// records were dropped as soon as the sink resumes or a flush is requested.
type asyncLogQueue struct {
	records chan asyncLogRecord
	dropped atomic.Uint64
}

type asyncLogRecord struct {
	handler slog.Handler
	record  slog.Record
	done    chan struct{}
}

type asyncLogHandler struct {
	inner slog.Handler
	queue *asyncLogQueue
}

func newAsyncLogHandler(inner slog.Handler) *asyncLogHandler {
	queue := &asyncLogQueue{records: make(chan asyncLogRecord, 128)}
	go func() {
		for entry := range queue.records {
			if dropped := queue.dropped.Swap(0); dropped > 0 {
				record := slog.NewRecord(time.Now(), slog.LevelWarn, "server log records dropped while journal stalled", 0)
				record.AddAttrs(slog.Uint64("log_records_dropped", dropped))
				_ = inner.Handle(context.Background(), record)
			}
			if entry.done != nil {
				close(entry.done)
				continue
			}
			_ = entry.handler.Handle(context.Background(), entry.record)
		}
	}()
	return &asyncLogHandler{inner: inner, queue: queue}
}

// Flush waits for queued records only up to the deadline. It succeeds when
// the sink is healthy and cannot delay shutdown indefinitely when it stalls.
func (h *asyncLogHandler) Flush(timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	done := make(chan struct{})
	select {
	case h.queue.records <- asyncLogRecord{done: done}:
	case <-timer.C:
		return false
	}
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func (h *asyncLogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *asyncLogHandler) Handle(_ context.Context, record slog.Record) error {
	record = record.Clone()
	select {
	case h.queue.records <- asyncLogRecord{handler: h.inner, record: record}:
	default:
		h.queue.dropped.Add(1)
	}
	return nil
}

func (h *asyncLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &asyncLogHandler{inner: h.inner.WithAttrs(attrs), queue: h.queue}
}

func (h *asyncLogHandler) WithGroup(name string) slog.Handler {
	return &asyncLogHandler{inner: h.inner.WithGroup(name), queue: h.queue}
}
