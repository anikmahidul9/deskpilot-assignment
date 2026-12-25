package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"deskpilot/internal/models"
	"deskpilot/internal/policy"
)

// CreateIntentParams describes a shop action intent to persist atomically.
type CreateIntentParams struct {
	MessageID   string
	CustomerID  string
	Action      string
	OrderID     string
	AmountBDT   int64
	Reference   string
	RequestedBy string
	Now         time.Time
	Approved    bool // true only when a human reviewer explicitly approved
}

// CreateActionIntent revalidates all hard business rules inside a transaction
// that locks the order row, then persists the action intent BEFORE any external
// shop call. Returns ErrPolicyConflict if any hard rule fails (including when
// called from a human approval path).
func (s *Store) CreateActionIntent(ctx context.Context, p CreateIntentParams) (*models.Action, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin action intent: %w", err)
	}
	defer tx.Rollback(ctx)

	order, remaining, err := LockOrderAndRemaining(ctx, tx, p.OrderID)
	if err != nil {
		return nil, err
	}
	dup := false
	if p.Action != models.ActionRefund {
		dup, err = HasActiveNonRefundAction(ctx, tx, p.OrderID, p.Action)
		if err != nil {
			return nil, err
		}
	}
	checks := policy.CheckExecution(policy.ExecuteInput{
		CustomerID:               p.CustomerID,
		Order:                    order,
		RemainingRefundBDT:       remaining,
		Action:                   p.Action,
		AmountBDT:                p.AmountBDT,
		Now:                      p.Now,
		HasActiveNonRefundAction: dup,
	})
	if policy.HasHardBlock(checks) {
		return nil, fmt.Errorf("%w: %s", ErrPolicyConflict, firstBlockDetail(checks))
	}
	if !p.Approved && policy.RequiresApproval(checks) {
		return nil, fmt.Errorf("%w: approval required for high-value refund", ErrPolicyConflict)
	}

	var a models.Action
	err = tx.QueryRow(ctx, `
		INSERT INTO actions (message_id, reference, action, order_id, amount_bdt, state, requested_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		RETURNING id, message_id, reference, action, order_id, amount_bdt, state, state_reason,
		          requested_by, created_at, updated_at, resolved_at`,
		p.MessageID, p.Reference, p.Action, p.OrderID, p.AmountBDT,
		models.ActionPending, p.RequestedBy).Scan(
		&a.ID, &a.MessageID, &a.Reference, &a.Action, &a.OrderID, &a.AmountBDT,
		&a.State, &a.StateReason, &a.RequestedBy, &a.CreatedAt, &a.UpdatedAt, &a.ResolvedAt)
	if err != nil {
		return nil, fmt.Errorf("insert action intent: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO audit_events (message_id, event_type, detail)
		VALUES ($1, 'action_intent_created', $2)`,
		p.MessageID, map[string]any{"reference": a.Reference, "amount_bdt": a.AmountBDT, "state": a.State}); err != nil {
		return nil, fmt.Errorf("audit intent: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit action intent: %w", err)
	}
	return &a, nil
}

func firstBlockDetail(checks []models.PolicyCheck) string {
	for _, c := range checks {
		if !c.Passed && c.Severity == "block" {
			return c.RuleKey + ": " + c.Detail
		}
	}
	return "hard block"
}

// TransitionAction applies an optimistic state transition. Refusing a stale
// transition prevents two goroutines from executing the same intent.
func (s *Store) TransitionAction(ctx context.Context, id int64, from, to, reason string) (*models.Action, error) {
	var resolved *time.Time
	if isTerminalActionState(to) {
		now := nowUTC()
		resolved = &now
	}
	var a models.Action
	err := s.pool.QueryRow(ctx, `
		UPDATE actions SET state = $3, state_reason = $4, updated_at = now(), resolved_at = $5
		WHERE id = $1 AND state = $2
		RETURNING id, message_id, reference, action, order_id, amount_bdt, state, state_reason,
		          requested_by, created_at, updated_at, resolved_at`,
		id, from, to, reason, resolved).Scan(
		&a.ID, &a.MessageID, &a.Reference, &a.Action, &a.OrderID, &a.AmountBDT,
		&a.State, &a.StateReason, &a.RequestedBy, &a.CreatedAt, &a.UpdatedAt, &a.ResolvedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: action %d not in expected state %s", ErrPolicyConflict, id, from)
	}
	if err != nil {
		return nil, fmt.Errorf("transition action: %w", err)
	}
	return &a, nil
}

func isTerminalActionState(state string) bool {
	return state == models.ActionSucceeded || state == models.ActionFailed || state == models.ActionNeedsReview
}

// ConfirmActionSucceeded finalises an uncertain action once the ledger proves
// execution. It never touches failed or already-succeeded intents.
func (s *Store) ConfirmActionSucceeded(ctx context.Context, id int64, reason string) (*models.Action, error) {
	var a models.Action
	now := nowUTC()
	err := s.pool.QueryRow(ctx, `
		UPDATE actions
		SET state = $2, state_reason = $3, updated_at = now(), resolved_at = $4
		WHERE id = $1 AND state IN ('executing', 'unknown', 'needs_review')
		RETURNING id, message_id, reference, action, order_id, amount_bdt, state, state_reason,
		          requested_by, created_at, updated_at, resolved_at`,
		id, models.ActionSucceeded, reason, now).Scan(
		&a.ID, &a.MessageID, &a.Reference, &a.Action, &a.OrderID, &a.AmountBDT,
		&a.State, &a.StateReason, &a.RequestedBy, &a.CreatedAt, &a.UpdatedAt, &a.ResolvedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: action %d not reconcilable", ErrPolicyConflict, id)
	}
	if err != nil {
		return nil, fmt.Errorf("confirm action succeeded: %w", err)
	}
	return &a, nil
}

// RecordActionAttempt appends one immutable audit record of an external call.
func (s *Store) RecordActionAttempt(ctx context.Context, a models.ActionAttempt) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO action_attempts
		    (action_id, attempt_no, http_status, request_payload, response_body, ledger_confirmed, error)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		a.ActionID, a.AttemptNo, a.HTTPStatus, a.RequestPayload, a.ResponseBody,
		a.LedgerConfirmed, a.Error)
	if err != nil {
		return fmt.Errorf("record action attempt: %w", err)
	}
	return nil
}

// FindActionByMessage returns the persisted action intent for a message, if any.
func (s *Store) FindActionByMessage(ctx context.Context, messageID string) (*models.Action, error) {
	var a models.Action
	err := s.pool.QueryRow(ctx, `
		SELECT id, message_id, reference, action, order_id, amount_bdt, state, state_reason,
		       requested_by, created_at, updated_at, resolved_at
		FROM actions WHERE message_id = $1`, messageID).Scan(
		&a.ID, &a.MessageID, &a.Reference, &a.Action, &a.OrderID, &a.AmountBDT,
		&a.State, &a.StateReason, &a.RequestedBy, &a.CreatedAt, &a.UpdatedAt, &a.ResolvedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find action: %w", err)
	}
	return &a, nil
}

// GetActionAttempts returns all recorded attempts for an action.
func (s *Store) GetActionAttempts(ctx context.Context, actionID int64) ([]models.ActionAttempt, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, action_id, attempt_no, http_status, request_payload, response_body,
		       ledger_confirmed, error, created_at
		FROM action_attempts WHERE action_id = $1 ORDER BY attempt_no`, actionID)
	if err != nil {
		return nil, fmt.Errorf("get action attempts: %w", err)
	}
	defer rows.Close()
	out := []models.ActionAttempt{}
	for rows.Next() {
		var a models.ActionAttempt
		if err := rows.Scan(&a.ID, &a.ActionID, &a.AttemptNo, &a.HTTPStatus,
			&a.RequestPayload, &a.ResponseBody, &a.LedgerConfirmed, &a.Error, &a.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan action attempt: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ListReconcilableActions returns actions whose outcome is not yet definitively
// known (in-flight or ambiguous 504).
func (s *Store) ListReconcilableActions(ctx context.Context) ([]models.Action, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, message_id, reference, action, order_id, amount_bdt, state, state_reason,
		       requested_by, created_at, updated_at, resolved_at
		FROM actions WHERE state IN ('pending', 'executing', 'unknown', 'needs_review')
		ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list reconcilable actions: %w", err)
	}
	defer rows.Close()
	out := []models.Action{}
	for rows.Next() {
		var a models.Action
		if err := rows.Scan(&a.ID, &a.MessageID, &a.Reference, &a.Action, &a.OrderID,
			&a.AmountBDT, &a.State, &a.StateReason, &a.RequestedBy,
			&a.CreatedAt, &a.UpdatedAt, &a.ResolvedAt); err != nil {
			return nil, fmt.Errorf("scan reconcilable action: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
