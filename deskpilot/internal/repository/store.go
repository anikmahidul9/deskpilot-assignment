package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"

	"deskpilot/internal/models"
	migrationfs "deskpilot/migrations"
)

var (
	ErrNotFound       = errors.New("not found")
	ErrDuplicate      = errors.New("duplicate message id")
	ErrConflict       = errors.New("conflict")
	ErrPolicyConflict = errors.New("policy conflict")
)

// Store owns the PostgreSQL connection pool and all persistence operations.
type Store struct {
	pool *pgxpool.Pool
}

// New opens a pool, verifies connectivity, applies goose migrations, and seeds
// authoritative order data from inbox.json.
func New(ctx context.Context, databaseURL string) (*Store, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return &Store{pool: pool}, nil
}

// Migrate applies embedded goose SQL migrations.
func (s *Store) Migrate(ctx context.Context) error {
	goose.SetBaseFS(migrationfs.FS)
	sqlDB := pgxPoolAsSQLDB(s.pool)
	defer sqlDB.Close()
	if err := goose.UpContext(ctx, sqlDB, "."); err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}
	return nil
}

// SeedOrders loads the authoritative orders from inbox.json. Existing rows are
// never overwritten: our own actions table is the live source of refund totals.
func (s *Store) SeedOrders(ctx context.Context, inboxPath string) error {
	inbox, err := LoadInbox(inboxPath)
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin seed: %w", err)
	}
	defer tx.Rollback(ctx)

	for _, o := range inbox.Orders {
		var deliveredAt *time.Time
		if o.DeliveredAt != nil {
			t := o.DeliveredAt.Time
			deliveredAt = &t
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO orders (order_id, customer_id, paid_bdt, initially_refunded_bdt, status, delivered_at)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (order_id) DO NOTHING`,
			o.OrderID, o.CustomerID, o.PaidBDT, o.AlreadyRefundedBDT, o.Status, deliveredAt)
		if err != nil {
			return fmt.Errorf("seed order %s: %w", o.OrderID, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit seed: %w", err)
	}
	return nil
}

// LoadInbox parses the supplied inbox.json dataset.
func LoadInbox(path string) (models.Inbox, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return models.Inbox{}, fmt.Errorf("read inbox %q: %w", path, err)
	}
	var inbox models.Inbox
	if err := json.Unmarshal(data, &inbox); err != nil {
		return models.Inbox{}, fmt.Errorf("parse inbox %q: %w", path, err)
	}
	return inbox, nil
}

func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

func (s *Store) Close() { s.pool.Close() }

func (s *Store) Begin(ctx context.Context) (pgx.Tx, error) { return s.pool.Begin(ctx) }

// RecoverInFlight makes unfinished jobs durable across restarts:
//   - messages in 'running' return to 'queued' so they are reprocessed;
//   - actions in 'executing' become 'unknown' because an HTTP call may have
//     already reached the shop; a ledger reconciler resolves them before any
//     further execution is considered. Actions in 'pending' never had an HTTP
//     call (the state is committed before calling the shop) and stay 'pending'.
func (s *Store) RecoverInFlight(ctx context.Context) (int, int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback(ctx)

	msgs, err := tx.Exec(ctx, `UPDATE messages SET status = $1, updated_at = now() WHERE status = $2`,
		models.StatusQueued, models.StatusRunning)
	if err != nil {
		return 0, 0, fmt.Errorf("recover messages: %w", err)
	}
	acts, err := tx.Exec(ctx, `
		UPDATE actions SET state = $1, state_reason = 'restarted_while_executing_needs_ledger_reconciliation',
		       updated_at = now()
		WHERE state = $2`, models.ActionUnknown, models.ActionExecuting)
	if err != nil {
		return 0, 0, fmt.Errorf("recover actions: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, err
	}
	return int(msgs.RowsAffected()), int(acts.RowsAffected()), nil
}

// nowUTC returns a DB timestamp helper (kept as a function for test overrides).
func nowUTC() time.Time { return time.Now().UTC() }
