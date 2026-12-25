package shop

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"deskpilot/internal/models"
)

// IntentStore is the minimal persistence contract required by the executor.
type IntentStore interface {
	TransitionAction(ctx context.Context, id int64, from, to, reason string) (*models.Action, error)
	ConfirmActionSucceeded(ctx context.Context, id int64, reason string) (*models.Action, error)
	RecordActionAttempt(ctx context.Context, a models.ActionAttempt) error
}

// Executor guarantees that a shop action is attempted at most once per intent
// and that its outcome is confirmed against the authoritative ledger.
type Executor struct {
	Shop          Client
	Store         IntentStore
	LedgerChecks  int
	LedgerWait    time.Duration
	LedgerTimeout time.Duration
}

func NewExecutor(shopClient Client, store IntentStore, ledgerTimeout time.Duration) *Executor {
	return &Executor{
		Shop:          shopClient,
		Store:         store,
		LedgerChecks:  3,
		LedgerWait:    250 * time.Millisecond,
		LedgerTimeout: ledgerTimeout,
	}
}

// Execute performs one external call only after atomically transitioning the
// persisted intent from pending to executing. A 504 NEVER triggers a blind retry:
// the ledger decides success; if still uncertain, state becomes unknown.
func (e *Executor) Execute(ctx context.Context, a models.Action) (*models.Action, error) {
	if _, err := e.Store.TransitionAction(ctx, a.ID, models.ActionPending, models.ActionExecuting,
		"intent persisted before external call"); err != nil {
		return nil, fmt.Errorf("claim action intent: %w", err)
	}

	req := FromAction(a)
	status, body, callErr := e.Shop.Execute(ctx, req)
	if ctx.Err() != nil {
		// Context cancelled mid-call: do not assume non-execution; park as unknown.
		if _, err := e.Store.TransitionAction(ctx, a.ID, models.ActionExecuting, models.ActionUnknown,
			"context cancelled during shop call; ledger reconciliation required"); err != nil {
			return nil, err
		}
		return nil, ctx.Err()
	}

	confirmed, ledgerErr := e.reconcile(ctx, req)
	finalState, reason := classifyOutcome(status, callErr, confirmed, ledgerErr)

	var httpStatus *int
	if status > 0 {
		httpStatus = &status
	}
	var ledgerFlag *bool
	if ledgerErr == nil {
		ledgerFlag = &confirmed
	}
	var respBody, errStr *string
	if body != "" {
		b := truncate(body, 1024)
		respBody = &b
	}
	if callErr != nil {
		s := callErr.Error()
		errStr = &s
	} else if ledgerErr != nil {
		s := "ledger check failed: " + ledgerErr.Error()
		errStr = &s
	}
	attempt := models.ActionAttempt{
		ActionID: a.ID, AttemptNo: 1, HTTPStatus: httpStatus,
		RequestPayload: fmt.Sprintf(`{"reference":%q,"action":%q,"order_id":%q,"amount_bdt":%d}`,
			req.Reference, req.Action, req.OrderID, req.AmountBDT),
		ResponseBody: respBody, LedgerConfirmed: ledgerFlag, Error: errStr,
	}
	if err := e.Store.RecordActionAttempt(ctx, attempt); err != nil {
		return nil, fmt.Errorf("record action attempt: %w", err)
	}

	updated, err := e.Store.TransitionAction(ctx, a.ID, models.ActionExecuting, finalState, reason)
	if err != nil {
		return nil, fmt.Errorf("finalize action state: %w", err)
	}
	return updated, nil
}

// Reconcile re-checks an uncertain action against the ledger without executing.
// Returns the updated action and true if it became succeeded.
func (e *Executor) Reconcile(ctx context.Context, a models.Action) (*models.Action, bool, error) {
	confirmed, ledgerErr := e.reconcile(ctx, FromAction(a))
	if ledgerErr != nil {
		return nil, false, ledgerErr
	}
	if !confirmed {
		return nil, false, nil
	}
	updated, err := e.Store.ConfirmActionSucceeded(ctx, a.ID, "ledger reconciliation confirmed execution")
	if err != nil {
		return nil, false, err
	}
	return updated, true, nil
}

func (e *Executor) reconcile(ctx context.Context, req ExecuteRequest) (bool, error) {
	checks := e.LedgerChecks
	if checks < 1 {
		checks = 1
	}
	var lastErr error
	for i := 0; i < checks; i++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		qctx, cancel := context.WithTimeout(ctx, e.LedgerTimeout)
		entries, err := e.Shop.LedgerByReference(qctx, req.Reference)
		cancel()
		if err == nil {
			if ConfirmEntry(entries, req) {
				return true, nil
			}
			// ledger responded with no matching entry; a short wait covers
			// in-flight shop execution before the response was lost.
			if i+1 < checks {
				select {
				case <-ctx.Done():
					return false, ctx.Err()
				case <-time.After(e.LedgerWait):
				}
			}
			continue
		}
		lastErr = err
		if i+1 < checks {
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-time.After(e.LedgerWait):
			}
		}
	}
	if lastErr != nil {
		return false, lastErr
	}
	return false, nil
}

func classifyOutcome(status int, callErr error, confirmed bool, ledgerErr error) (string, string) {
	if confirmed {
		return models.ActionSucceeded, "ledger confirmed execution"
	}
	if ledgerErr != nil {
		return models.ActionUnknown, "ledger unavailable; execution outcome uncertain"
	}
	if status == http.StatusGatewayTimeout {
		return models.ActionUnknown, "ambiguous 504 and ledger has no matching entry"
	}
	if callErr != nil {
		return models.ActionFailed, "shop transport error and ledger has no matching entry"
	}
	if status >= 400 {
		return models.ActionFailed, fmt.Sprintf("shop HTTP %d and ledger has no matching entry", status)
	}
	// The simulator can return 200 {"status":"done"} without executing.
	return models.ActionFailed, "shop reported done but ledger has no matching entry"
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
