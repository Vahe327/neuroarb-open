package postgres

import (
	"context"
	"sync"
	"time"

	"neuroarb/pkg/logger"
)

// PoolWriteRequest represents a batch of pools to upsert.
type PoolWriteRequest struct {
	Pools  []*Pool
	Source string     // for logging ("liquidity_filter", "scanner_cache", etc.)
	Done   chan error // if non-nil, send result here (sync mode)
}

// PoolWriter serializes all writes to the pools table through a single goroutine
// to eliminate PostgreSQL deadlocks caused by concurrent UPSERT transactions.
type PoolWriter struct {
	repo   *PoolRepository
	ch     chan PoolWriteRequest
	wg     sync.WaitGroup
	ctx    context.Context
	cancel context.CancelFunc
}

const (
	poolWriterChanSize = 32 // buffer for write requests
)

// NewPoolWriter creates a new PoolWriter that serializes writes to the pools table.
func NewPoolWriter(repo *PoolRepository) *PoolWriter {
	ctx, cancel := context.WithCancel(context.Background())
	return &PoolWriter{
		repo:   repo,
		ch:     make(chan PoolWriteRequest, poolWriterChanSize),
		ctx:    ctx,
		cancel: cancel,
	}
}

// Start begins the writer goroutine.
func (w *PoolWriter) Start() {
	w.wg.Add(1)
	go w.loop()
	logger.Info("PoolWriter started")
}

// Stop signals the writer to stop and waits for completion.
func (w *PoolWriter) Stop() {
	w.cancel()
	w.wg.Wait()
	logger.Info("PoolWriter stopped")
}

// WriteAsync sends a batch to the writer without waiting for completion.
func (w *PoolWriter) WriteAsync(pools []*Pool, source string) {
	select {
	case w.ch <- PoolWriteRequest{Pools: pools, Source: source}:
	case <-w.ctx.Done():
	default:
		logger.Warn("PoolWriter channel full, dropping write",
			logger.String("source", source),
			logger.Int("pools", len(pools)),
		)
	}
}

// WriteSync sends a batch and waits for completion. Used at startup.
func (w *PoolWriter) WriteSync(ctx context.Context, pools []*Pool, source string) error {
	done := make(chan error, 1)
	select {
	case w.ch <- PoolWriteRequest{Pools: pools, Source: source, Done: done}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *PoolWriter) loop() {
	defer w.wg.Done()
	for {
		select {
		case <-w.ctx.Done():
			// Drain remaining requests
			for {
				select {
				case req := <-w.ch:
					w.processRequest(req)
				default:
					return
				}
			}
		case req := <-w.ch:
			w.processRequest(req)
		}
	}
}

func (w *PoolWriter) processRequest(req PoolWriteRequest) {
	start := time.Now()

	ctx, cancel := context.WithTimeout(w.ctx, 60*time.Second)
	err := w.repo.UpsertPoolsBatch(ctx, req.Pools)
	cancel()

	if err != nil {
		logger.Warn("PoolWriter batch failed",
			logger.String("source", req.Source),
			logger.Int("pools", len(req.Pools)),
			logger.Err(err),
		)
	} else {
		elapsed := time.Since(start)
		if elapsed > 5*time.Second {
			logger.Info("PoolWriter batch completed (slow)",
				logger.String("source", req.Source),
				logger.Int("pools", len(req.Pools)),
				logger.String("elapsed", elapsed.String()),
			)
		}
	}

	if req.Done != nil {
		req.Done <- err
	}
}
