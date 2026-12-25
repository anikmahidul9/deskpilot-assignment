package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"deskpilot/internal/models"
	"deskpilot/internal/repository"
	"deskpilot/internal/service"
)

// Pool is a durable, DB-backed worker pool. Job claims are serialised so
// per-customer chronological ordering is preserved while up to maxWorkers
// jobs (and therefore AI calls) execute concurrently.
type Pool struct {
	svc      *service.Service
	log      *slog.Logger
	workers  int
	interval time.Duration
	grace    time.Duration

	claimMu sync.Mutex
	nudge   chan struct{}
	stopCh  chan struct{}
	wg      sync.WaitGroup
	ctx     context.Context
	cancel  context.CancelFunc
	once    sync.Once
}

func New(svc *service.Service, log *slog.Logger, workers int) *Pool {
	if workers < 1 || workers > 5 {
		workers = 5
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Pool{
		svc: svc, log: log, workers: workers,
		interval: 300 * time.Millisecond, grace: 12 * time.Second,
		nudge: make(chan struct{}, 1), stopCh: make(chan struct{}),
		ctx: ctx, cancel: cancel,
	}
}

// Start launches the worker goroutines.
func (p *Pool) Start() {
	for i := 0; i < p.workers; i++ {
		p.wg.Add(1)
		go p.run(i)
	}
	p.log.Info("worker pool started", "workers", p.workers)
}

// Notify wakes idle workers when a new message is accepted.
func (p *Pool) Notify() {
	select {
	case p.nudge <- struct{}{}:
	default:
	}
}

// Stop stops claiming new jobs, waits for in-flight work up to grace, then
// cancels remaining contexts. Unfinished jobs remain recoverable in PostgreSQL.
func (p *Pool) Stop(ctx context.Context) error {
	p.once.Do(func() { close(p.stopCh) })
	done := make(chan struct{})
	go func() { p.wg.Wait(); close(done) }()
	select {
	case <-done:
		p.cancel()
		return nil
	case <-ctx.Done():
		p.cancel()
		select {
		case <-done:
			return ctx.Err()
		case <-time.After(2 * time.Second):
			return fmt.Errorf("workers did not exit after cancellation: %w", ctx.Err())
		}
	}
}

func (p *Pool) run(id int) {
	defer p.wg.Done()
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.stopCh:
			return
		case <-p.ctx.Done():
			return
		default:
		}
		msg, err := p.claim()
		if err != nil {
			if errors.Is(err, repository.ErrNotFound) {
				select {
				case <-p.stopCh:
					return
				case <-p.ctx.Done():
					return
				case <-p.nudge:
				case <-ticker.C:
				}
				continue
			}
			p.log.Error("job_claim_failed", "worker", id, "error", err.Error())
			select {
			case <-p.ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		p.process(msg, id)
		p.Notify()
	}
}

func (p *Pool) claim() (models.Message, error) {
	p.claimMu.Lock()
	defer p.claimMu.Unlock()
	select {
	case <-p.stopCh:
		return models.Message{}, repository.ErrNotFound
	case <-p.ctx.Done():
		return models.Message{}, p.ctx.Err()
	default:
	}
	return p.svc.Store.ClaimNextJob(p.ctx)
}

func (p *Pool) process(msg models.Message, workerID int) {
	defer func() {
		if r := recover(); r != nil {
			// Never leave a panicked job stuck in 'running'.
			p.log.Error("worker_panic", "worker", workerID, "message_id", msg.ID, "panic", fmt.Sprint(r))
			code, reason := "worker_panic", fmt.Sprintf("recovered worker panic: %v", r)
			if err := p.svc.Store.FinishMessage(context.Background(), msg.ID,
				models.OutcomeHuman, 0, nil, nil, nil, map[string]bool{"worker_panic": true},
				&code, &reason); err != nil {
				p.log.Error("panic_recovery_write_failed", "message_id", msg.ID, "error", err.Error())
			}
		}
	}()
	if err := p.svc.ProcessMessage(p.ctx, msg); err != nil {
		if p.ctx.Err() != nil {
			// Shutdown cancellation: leave 'running' for startup recovery.
			p.log.Warn("job_cancelled_on_shutdown", "message_id", msg.ID)
			return
		}
		p.log.Error("job_failed", "worker", workerID, "message_id", msg.ID, "error", err.Error())
		code, reason := "processing_error", err.Error()
		if err := p.svc.Store.FinishMessage(context.Background(), msg.ID,
			models.OutcomeHuman, 0, nil, nil, nil, map[string]bool{"processing_error": true},
			&code, &reason); err != nil {
			p.log.Error("error_write_failed", "message_id", msg.ID, "error", err.Error())
		}
	}
}

// ReconcileLoop periodically checks ambiguous actions against the shop ledger.
func (p *Pool) ReconcileLoop(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := p.svc.ReconcileUnknown(ctx)
			if err != nil {
				p.log.Warn("reconcile_failed", "error", err.Error())
			} else if n > 0 {
				p.log.Info("reconciled_actions", "count", n)
			}
		}
	}
}
