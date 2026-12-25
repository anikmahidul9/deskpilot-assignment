package repository

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"deskpilot/internal/models"
)

// Integration tests run when TEST_DATABASE_URL points at a disposable
// PostgreSQL database. They exercise real transactions and row locking, which
// an in-memory fake cannot reproduce faithfully.
func openTestStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL to run PostgreSQL integration tests")
	}
	ctx := context.Background()
	store, err := New(ctx, dsn)
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	t.Cleanup(store.Close)
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// Clean domain data but keep goose_db_version.
	_, err = store.pool.Exec(ctx, `TRUNCATE audit_events, action_attempts, actions, policy_checks, ai_suggestions, messages, orders CASCADE`)
	if err != nil {
		t.Fatalf("truncate: %v", err)
	}
	return store
}

func seedTestOrder(t *testing.T, s *Store, id, customer string, paid int64, status string, delivered *time.Time) {
	t.Helper()
	_, err := s.pool.Exec(context.Background(), `
		INSERT INTO orders (order_id, customer_id, paid_bdt, initially_refunded_bdt, status, delivered_at)
		VALUES ($1,$2,$3,0,$4,$5)`, id, customer, paid, status, delivered)
	if err != nil {
		t.Fatalf("seed order: %v", err)
	}
}

func insertTestMessage(t *testing.T, s *Store, id, customer, text string) {
	t.Helper()
	_, err := s.InsertMessage(context.Background(), models.Message{
		ID: id, CustomerID: customer, Text: text, ReceivedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("insert message: %v", err)
	}
}

func TestIntegrationSeedAndRecovery(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if err := s.SeedOrders(ctx, "../../../DeskPilot_Starter_Kit/inbox.json"); err != nil {
		t.Fatalf("seed inbox: %v", err)
	}
	var orders int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM orders`).Scan(&orders); err != nil {
		t.Fatal(err)
	}
	if orders < 50 {
		t.Fatalf("expected authoritative orders seeded, got %d", orders)
	}
	ids, err := s.ListAllOrderIDs(ctx)
	if err != nil || !ids["DP-1007"] {
		t.Fatalf("order catalog: %v %v", ids, err)
	}

	// Simulate an interrupted worker and an interrupted shop call.
	m := models.Message{ID: "R-1", CustomerID: "C-1", Text: "x", ReceivedAt: time.Now().UTC()}
	_, _ = s.InsertMessage(ctx, m)
	delivered := time.Date(2026, 12, 20, 10, 10, 0, 0, time.UTC).Add(-24 * time.Hour)
	seedTestOrder(t, s, "DP-R1", "C-1", 1000, "delivered", &delivered)
	insertTestMessage(t, s, "R-2", "C-1", "test")
	act, err := s.CreateActionIntent(ctx, CreateIntentParams{
		MessageID: "R-2", CustomerID: "C-1", Action: models.ActionRefund,
		OrderID: "DP-R1", AmountBDT: 500, Reference: "R-2-refund",
		RequestedBy: "auto", Now: time.Date(2026, 12, 20, 10, 10, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("create intent: %v", err)
	}
	_, err = s.TransitionAction(ctx, act.ID, models.ActionPending, models.ActionExecuting, "in flight")
	if err != nil {
		t.Fatalf("transition: %v", err)
	}
	_, err = s.pool.Exec(ctx, `UPDATE messages SET status = 'running' WHERE id = 'R-1'`)
	if err != nil {
		t.Fatal(err)
	}
	requeued, uncertain, err := s.RecoverInFlight(ctx)
	if err != nil || requeued != 1 || uncertain != 1 {
		t.Fatalf("recovery: requeued=%d uncertain=%d err=%v", requeued, uncertain, err)
	}
	act, err = s.FindActionByMessage(ctx, "R-2")
	if err != nil || act.State != models.ActionUnknown {
		t.Fatalf("executing intent must become unknown, got %+v err=%v", act, err)
	}
}

func TestIntegrationApprovalCannotBypassHardRules(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 10, 10, 0, 0, time.UTC)
	delivered := now.Add(-24 * time.Hour)
	seedTestOrder(t, s, "DP-A1", "C-1", 9000, "delivered", &delivered)
	insertTestMessage(t, s, "A-1", "C-1", "refund please")

	// Even with Approved=true, ownership is enforced under the order row lock.
	_, err := s.CreateActionIntent(ctx, CreateIntentParams{
		MessageID: "A-1", CustomerID: "C-OTHER", Action: models.ActionRefund,
		OrderID: "DP-A1", AmountBDT: 9000, Reference: "A-1-refund",
		RequestedBy: "admin", Now: now, Approved: true,
	})
	if !errors.Is(err, ErrPolicyConflict) {
		t.Fatalf("expected policy conflict for wrong owner, got %v", err)
	}

	// Approval gate still requires explicit approval for >=5000 refunds.
	_, err = s.CreateActionIntent(ctx, CreateIntentParams{
		MessageID: "A-1", CustomerID: "C-1", Action: models.ActionRefund,
		OrderID: "DP-A1", AmountBDT: 9000, Reference: "A-1-refund",
		RequestedBy: "auto", Now: now, Approved: false,
	})
	if !errors.Is(err, ErrPolicyConflict) {
		t.Fatalf("expected approval-required conflict, got %v", err)
	}

	act, err := s.CreateActionIntent(ctx, CreateIntentParams{
		MessageID: "A-1", CustomerID: "C-1", Action: models.ActionRefund,
		OrderID: "DP-A1", AmountBDT: 9000, Reference: "A-1-refund",
		RequestedBy: "admin", Now: now, Approved: true,
	})
	if err != nil || act.State != models.ActionPending {
		t.Fatalf("approved valid refund: %+v err=%v", act, err)
	}
	if _, err := s.TransitionAction(ctx, act.ID, models.ActionPending, models.ActionSucceeded, "ledger confirmed"); err != nil {
		t.Fatal(err)
	}
	// A second refund on the same order must fail because remaining is 0.
	insertTestMessage(t, s, "A-2", "C-1", "another refund")
	_, err = s.CreateActionIntent(ctx, CreateIntentParams{
		MessageID: "A-2", CustomerID: "C-1", Action: models.ActionRefund,
		OrderID: "DP-A1", AmountBDT: 1, Reference: "A-2-refund",
		RequestedBy: "admin", Now: now, Approved: true,
	})
	if !errors.Is(err, ErrPolicyConflict) {
		t.Fatalf("over-refund must be blocked, got %v", err)
	}
}

func TestIntegrationConcurrentRefundsNeverExceedPaid(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 10, 10, 0, 0, time.UTC)
	delivered := now.Add(-24 * time.Hour)
	const paid = int64(1000)
	seedTestOrder(t, s, "DP-C1", "C-1", paid, "delivered", &delivered)

	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("C-%d", i)
		insertTestMessage(t, s, id, "C-1", "partial refund")
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.CreateActionIntent(ctx, CreateIntentParams{
				MessageID: id, CustomerID: "C-1", Action: models.ActionRefund,
				OrderID: "DP-C1", AmountBDT: 300, Reference: id + "-refund",
				RequestedBy: "auto", Now: now, Approved: false,
			})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	allowed := 0
	for err := range errs {
		if err == nil {
			allowed++
		} else if !errors.Is(err, ErrPolicyConflict) {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if allowed != 3 {
		t.Fatalf("expected exactly 3 partial refunds of 300 within paid=1000, got %d", allowed)
	}
	var sum int64
	if err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(amount_bdt),0) FROM actions
		WHERE order_id = 'DP-C1' AND action = 'refund'`).Scan(&sum); err != nil {
		t.Fatal(err)
	}
	if sum > paid {
		t.Fatalf("concurrent refunds exceeded paid: %d > %d", sum, paid)
	}
}
