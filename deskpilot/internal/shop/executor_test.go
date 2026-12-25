package shop

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"deskpilot/internal/models"
)

type fakeStore struct {
	mu      sync.Mutex
	actions map[int64]*models.Action
	attempt []models.ActionAttempt
}

func newFakeStore(a *models.Action) *fakeStore {
	return &fakeStore{actions: map[int64]*models.Action{a.ID: a}}
}

func (s *fakeStore) TransitionAction(_ context.Context, id int64, from, to, reason string) (*models.Action, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.actions[id]
	if a == nil || a.State != from {
		return nil, fmt.Errorf("expected state %s, got %v", from, a)
	}
	a.State, a.StateReason = to, reason
	cp := *a
	return &cp, nil
}

func (s *fakeStore) ConfirmActionSucceeded(_ context.Context, id int64, reason string) (*models.Action, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.actions[id]
	if a == nil || a.State == models.ActionFailed || a.State == models.ActionSucceeded {
		return nil, fmt.Errorf("not reconcilable")
	}
	a.State, a.StateReason = models.ActionSucceeded, reason
	cp := *a
	return &cp, nil
}

func (s *fakeStore) RecordActionAttempt(_ context.Context, a models.ActionAttempt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempt = append(s.attempt, a)
	return nil
}

type fakeShop struct {
	mu        sync.Mutex
	calls     int
	status    int
	executed  bool
	ledger    []LedgerEntry
	ledgerErr error
}

func (f *fakeShop) Execute(_ context.Context, req ExecuteRequest) (int, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.executed {
		f.ledger = append(f.ledger, LedgerEntry{
			Reference: req.Reference, Action: req.Action, OrderID: req.OrderID,
			AmountBDT: req.AmountBDT, At: time.Now(),
		})
	}
	if f.status == 0 {
		return 200, `{"status":"done"}`, nil
	}
	if f.status >= 400 {
		return f.status, `{"error":"gateway_timeout"}`, nil
	}
	return f.status, `{"status":"done"}`, nil
}

func (f *fakeShop) LedgerByReference(_ context.Context, ref string) ([]LedgerEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ledgerErr != nil {
		return nil, f.ledgerErr
	}
	out := []LedgerEntry{}
	for _, e := range f.ledger {
		if e.Reference == ref {
			out = append(out, e)
		}
	}
	return out, nil
}

func testAction() *models.Action {
	return &models.Action{
		ID: 1, MessageID: "M-001", Reference: "M-001-refund",
		Action: "refund", OrderID: "DP-1007", AmountBDT: 1850,
		State: models.ActionPending,
	}
}

func fastExecutor(shop Client, store IntentStore) *Executor {
	e := NewExecutor(shop, store, time.Second)
	e.LedgerChecks = 1
	e.LedgerWait = time.Millisecond
	return e
}

func TestShopSuccess(t *testing.T) {
	a := testAction()
	s := newFakeStore(a)
	sh := &fakeShop{executed: true, status: 200}
	got, err := fastExecutor(sh, s).Execute(context.Background(), *a)
	if err != nil || got.State != models.ActionSucceeded {
		t.Fatalf("got %+v err=%v", got, err)
	}
	if sh.calls != 1 || len(s.attempt) != 1 || s.attempt[0].LedgerConfirmed == nil || !*s.attempt[0].LedgerConfirmed {
		t.Fatalf("expected single confirmed attempt: calls=%d attempts=%+v", sh.calls, s.attempt)
	}
}

func TestShop504AfterExecution(t *testing.T) {
	a := testAction()
	s := newFakeStore(a)
	sh := &fakeShop{executed: true, status: 504}
	got, err := fastExecutor(sh, s).Execute(context.Background(), *a)
	if err != nil || got.State != models.ActionSucceeded {
		t.Fatalf("504 with ledger entry must succeed, got %+v err=%v", got, err)
	}
	if sh.calls != 1 {
		t.Fatalf("must not retry, calls=%d", sh.calls)
	}
}

func TestShop504WithoutExecution(t *testing.T) {
	a := testAction()
	s := newFakeStore(a)
	sh := &fakeShop{executed: false, status: 504}
	got, err := fastExecutor(sh, s).Execute(context.Background(), *a)
	if err != nil || got.State != models.ActionUnknown {
		t.Fatalf("504 without ledger entry must be unknown, got %+v err=%v", got, err)
	}
	if sh.calls != 1 {
		t.Fatalf("ambiguous 504 must never be retried blindly, calls=%d", sh.calls)
	}
}

func TestShop200WithoutExecution(t *testing.T) {
	a := testAction()
	s := newFakeStore(a)
	sh := &fakeShop{executed: false, status: 200}
	got, err := fastExecutor(sh, s).Execute(context.Background(), *a)
	if err != nil || got.State != models.ActionFailed {
		t.Fatalf("200 with empty ledger must not be reported as success: %+v err=%v", got, err)
	}
}

func TestLedgerReconciliationAndDuplicatePrevention(t *testing.T) {
	a := testAction()
	s := newFakeStore(a)
	sh := &fakeShop{executed: false, status: 504}
	ex := fastExecutor(sh, s)

	first, err := ex.Execute(context.Background(), *a)
	if err != nil || first.State != models.ActionUnknown {
		t.Fatalf("expected unknown, got %+v err=%v", first, err)
	}
	// Second attempt must be refused because action is no longer pending.
	if _, err := ex.Execute(context.Background(), *a); err == nil {
		t.Fatal("expected duplicate execution to be refused")
	}
	if sh.calls != 1 {
		t.Fatalf("duplicate execution occurred: calls=%d", sh.calls)
	}

	// Late ledger entry from the shop resolves the ambiguity safely.
	sh.mu.Lock()
	sh.ledger = append(sh.ledger, LedgerEntry{
		Reference: a.Reference, Action: a.Action, OrderID: a.OrderID, AmountBDT: a.AmountBDT,
	})
	sh.mu.Unlock()
	resolved, ok, err := ex.Reconcile(context.Background(), *first)
	if err != nil || !ok || resolved.State != models.ActionSucceeded {
		t.Fatalf("reconciliation failed: %+v ok=%v err=%v", resolved, ok, err)
	}
	if sh.calls != 1 {
		t.Fatalf("reconciliation must not call execute, calls=%d", sh.calls)
	}
}

func TestLedgerUnavailableLeavesUnknown(t *testing.T) {
	a := testAction()
	s := newFakeStore(a)
	sh := &fakeShop{executed: true, status: 504, ledgerErr: fmt.Errorf("ledger down")}
	got, err := fastExecutor(sh, s).Execute(context.Background(), *a)
	if err != nil || got.State != models.ActionUnknown {
		t.Fatalf("ledger outage must stay unknown: %+v err=%v", got, err)
	}
}
