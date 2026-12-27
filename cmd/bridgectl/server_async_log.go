package main

import (
	"context"
	"log/slog"
	"sync/atomic"
)

// The systemd journal can block writes during host memory pressure. Keep the
// daemon's control and shutdown paths independent of that sink, with bounded
// memory use if it stops consuming records. The next delivered record reports
// how many earlier records were dropped while the queue was full.
type asyncLogQueue struct {
	records chan asyncLogRecord
	dropped atomic.Uint64
}

type asyncLogRecord struct {
	handler slog.Handler
	record  slog.Record
}

type asyncLogHandler struct {
	inner slog.Handler
	queue *asyncLogQueue
}

func newAsyncLogHandler(inner slog.Handler) slog.Handler {
	queue := &asyncLogQueue{records: make(chan asyncLogRecord, 128)}
	go func() {
		for entry := range queue.records {
			_ = entry.handler.Handle(context.Background(), entry.record)
		}
	}()
	return &asyncLogHandler{inner: inner, queue: queue}
}

func (h *asyncLogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *asyncLogHandler) Handle(_ context.Context, record slog.Record) error {
	record = record.Clone()
	dropped := h.queue.dropped.Swap(0)
	if dropped > 0 {
		record.AddAttrs(slog.Uint64("log_records_dropped", dropped))
	}
	select {
	case h.queue.records <- asyncLogRecord{handler: h.inner, record: record}:
	default:
		h.queue.dropped.Add(dropped + 1)
	}
	return nil
}

func (h *asyncLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &asyncLogHandler{inner: h.inner.WithAttrs(attrs), queue: h.queue}
}

func (h *asyncLogHandler) WithGroup(name string) slog.Handler {
	return &asyncLogHandler{inner: h.inner.WithGroup(name), queue: h.queue}
}
