package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"deskpilot/internal/models"
	"deskpilot/internal/policy"
)

// InsertMessage persists a customer message once. Duplicate IDs return ErrDuplicate.
func (s *Store) InsertMessage(ctx context.Context, m models.Message) (models.Message, error) {
	var flags []byte
	if m.IntentFlags == nil {
		flags = []byte("{}")
	} else {
		var err error
		flags, err = json.Marshal(m.IntentFlags)
		if err != nil {
			return models.Message{}, fmt.Errorf("marshal intent flags: %w", err)
		}
	}

	err := s.pool.QueryRow(ctx, `
		INSERT INTO messages (id, customer_id, text, received_at, status)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (id) DO NOTHING
		RETURNING id, customer_id, text, received_at, delivery_seq, status, outcome,
		          intent_action, intent_order_id, intent_amount_bdt, intent_flags,
		          final_amount_bdt, review_reviewer, review_reason, error_code,
		          error_message, attempt_count, created_at, updated_at, processed_at`,
		m.ID, m.CustomerID, m.Text, m.ReceivedAt, models.StatusQueued).Scan(
		&m.ID, &m.CustomerID, &m.Text, &m.ReceivedAt, &m.DeliverySeq, &m.Status,
		&m.Outcome, &m.IntentAction, &m.IntentOrderID, &m.IntentAmountBDT, &flags,
		&m.FinalAmountBDT, &m.ReviewReviewer, &m.ReviewReason, &m.ErrorCode,
		&m.ErrorMessage, &m.AttemptCount, &m.CreatedAt, &m.UpdatedAt, &m.ProcessedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return models.Message{}, ErrDuplicate
		}
		return models.Message{}, fmt.Errorf("insert message: %w", err)
	}
	if err := json.Unmarshal(flags, &m.IntentFlags); err != nil {
		return models.Message{}, fmt.Errorf("decode intent flags: %w", err)
	}
	return m, nil
}

// GetMessage fetches one message by ID.
func (s *Store) GetMessage(ctx context.Context, id string) (models.Message, error) {
	return scanMessage(ctx, s.pool, id)
}

func scanMessage(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id string) (models.Message, error) {
	var m models.Message
	var flags []byte
	err := q.QueryRow(ctx, `
		SELECT id, customer_id, text, received_at, delivery_seq, status, outcome,
		       intent_action, intent_order_id, intent_amount_bdt, intent_flags,
		       final_amount_bdt, review_reviewer, review_reason, error_code,
		       error_message, attempt_count, created_at, updated_at, processed_at
		FROM messages WHERE id = $1`, id).Scan(
		&m.ID, &m.CustomerID, &m.Text, &m.ReceivedAt, &m.DeliverySeq, &m.Status,
		&m.Outcome, &m.IntentAction, &m.IntentOrderID, &m.IntentAmountBDT, &flags,
		&m.FinalAmountBDT, &m.ReviewReviewer, &m.ReviewReason, &m.ErrorCode,
		&m.ErrorMessage, &m.AttemptCount, &m.CreatedAt, &m.UpdatedAt, &m.ProcessedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.Message{}, ErrNotFound
	}
	if err != nil {
		return models.Message{}, fmt.Errorf("get message %s: %w", id, err)
	}
	if err := json.Unmarshal(flags, &m.IntentFlags); err != nil {
		return models.Message{}, fmt.Errorf("decode intent flags: %w", err)
	}
	return m, nil
}

// ListMessages returns a page of messages (ordered by chronological delivery)
// and the total count matching the optional status filter.
func (s *Store) ListMessages(ctx context.Context, status string, page, limit int) ([]models.Message, int, error) {
	where := ""
	args := []any{}
	if status != "" {
		where = "WHERE status = $1"
		args = append(args, status)
	}
	var total int
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM messages "+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count messages: %w", err)
	}

	offset := (page - 1) * limit
	query := `
		SELECT id, customer_id, text, received_at, delivery_seq, status, outcome,
		       intent_action, intent_order_id, intent_amount_bdt, intent_flags,
		       final_amount_bdt, review_reviewer, review_reason, error_code,
		       error_message, attempt_count, created_at, updated_at, processed_at
		FROM messages ` + where + `
		ORDER BY received_at ASC, delivery_seq ASC
		LIMIT $` + itoa(len(args)+1) + ` OFFSET $` + itoa(len(args)+2)
	args = append(args, limit, offset)

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("list messages: %w", err)
	}
	defer rows.Close()

	out := []models.Message{}
	for rows.Next() {
		var m models.Message
		var flags []byte
		if err := rows.Scan(
			&m.ID, &m.CustomerID, &m.Text, &m.ReceivedAt, &m.DeliverySeq, &m.Status,
			&m.Outcome, &m.IntentAction, &m.IntentOrderID, &m.IntentAmountBDT, &flags,
			&m.FinalAmountBDT, &m.ReviewReviewer, &m.ReviewReason, &m.ErrorCode,
			&m.ErrorMessage, &m.AttemptCount, &m.CreatedAt, &m.UpdatedAt, &m.ProcessedAt); err != nil {
			return nil, 0, fmt.Errorf("scan message: %w", err)
		}
		if err := json.Unmarshal(flags, &m.IntentFlags); err != nil {
			return nil, 0, fmt.Errorf("decode intent flags: %w", err)
		}
		out = append(out, m)
	}
	return out, total, rows.Err()
}

// ClaimNextJob atomically claims the oldest eligible 'queued' message whose
// customer has no earlier unfinished message. This enforces chronological
// per-customer intent order even when workers run concurrently.
func (s *Store) ClaimNextJob(ctx context.Context) (models.Message, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return models.Message{}, fmt.Errorf("begin claim: %w", err)
	}
	defer tx.Rollback(ctx)

	var id string
	err = tx.QueryRow(ctx, `
		SELECT m.id
		FROM messages m
		WHERE m.status = 'queued'
		  AND NOT EXISTS (
		      SELECT 1 FROM messages prev
		      WHERE prev.customer_id = m.customer_id
		        AND prev.status <> 'terminal'
		        AND (prev.received_at, prev.delivery_seq) < (m.received_at, m.delivery_seq)
		  )
		ORDER BY m.received_at ASC, m.delivery_seq ASC
		FOR UPDATE OF m SKIP LOCKED
		LIMIT 1`).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.Message{}, ErrNotFound
	}
	if err != nil {
		return models.Message{}, fmt.Errorf("find next job: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE messages
		SET status = 'running', attempt_count = attempt_count + 1, updated_at = now()
		WHERE id = $1`, id); err != nil {
		return models.Message{}, fmt.Errorf("mark running: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return models.Message{}, fmt.Errorf("commit claim: %w", err)
	}
	return scanMessage(ctx, s.pool, id)
}

// FinishMessage marks a message terminal and stores its outcome and metadata.
func (s *Store) FinishMessage(ctx context.Context, id, outcome string, finalAmount int64,
	intentAction, intentOrderID *string, intentAmount *int64, flags map[string]bool,
	errorCode, errorMessage *string) error {
	var flagsJSON []byte
	if flags == nil {
		flagsJSON = []byte("{}")
	} else {
		var err error
		flagsJSON, err = json.Marshal(flags)
		if err != nil {
			return fmt.Errorf("marshal flags: %w", err)
		}
	}
	now := nowUTC()
	_, err := s.pool.Exec(ctx, `
		UPDATE messages
		SET status = 'terminal', outcome = $2, final_amount_bdt = $3,
		    intent_action = $4, intent_order_id = $5, intent_amount_bdt = $6,
		    intent_flags = $7, error_code = $8, error_message = $9,
		    processed_at = $10, updated_at = $10
		WHERE id = $1`,
		id, outcome, finalAmount, intentAction, intentOrderID, intentAmount,
		flagsJSON, errorCode, errorMessage, now)
	if err != nil {
		return fmt.Errorf("finish message %s: %w", id, err)
	}
	return nil
}

// ParkForApproval keeps the message durable while a human reviews it.
func (s *Store) ParkForApproval(ctx context.Context, id string, flags map[string]bool,
	intentAction, intentOrderID *string, intentAmount *int64) error {
	flagsJSON, err := json.Marshal(flags)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		UPDATE messages
		SET status = $2, intent_flags = $3, intent_action = $4,
		    intent_order_id = $5, intent_amount_bdt = $6, updated_at = now()
		WHERE id = $1`,
		id, models.StatusAwaitingApproval, flagsJSON, intentAction, intentOrderID, intentAmount)
	if err != nil {
		return fmt.Errorf("park message %s: %w", id, err)
	}
	return nil
}

// MarkApprovalInProgress atomically takes ownership of a reviewable case.
// Hard-blocked or already-executed messages can enter this path only to be
// revalidated and explicitly denied by the policy engine.
func (s *Store) MarkApprovalInProgress(ctx context.Context, id string) error {
	res, err := s.pool.Exec(ctx, `
		UPDATE messages SET status = $2, updated_at = now()
		WHERE id = $1
		  AND status IN ('awaiting_approval', 'terminal')
		  AND (outcome = 'human' OR outcome IS NULL)
		  AND NOT EXISTS (SELECT 1 FROM actions WHERE message_id = $1)`, id, models.StatusRunning)
	if err != nil {
		return fmt.Errorf("mark approval in progress: %w", err)
	}
	if res.RowsAffected() == 0 {
		return ErrConflict
	}
	return nil
}

// RejectMessage records a rejection without ever executing a shop action.
func (s *Store) RejectMessage(ctx context.Context, id, reviewer, reason string) error {
	now := nowUTC()
	res, err := s.pool.Exec(ctx, `
		UPDATE messages
		SET status = 'terminal', outcome = 'human', review_reviewer = $2,
		    review_reason = $3, processed_at = $4, updated_at = $4
		WHERE id = $1 AND status = 'awaiting_approval'`, id, reviewer, reason, now)
	if err != nil {
		return fmt.Errorf("reject message: %w", err)
	}
	if res.RowsAffected() == 0 {
		return ErrConflict
	}
	return nil
}

// SetReview records a human approve/reject decision on a message.
func (s *Store) SetReview(ctx context.Context, id, reviewer, decision, reason string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE messages SET review_reviewer = $2, review_reason = $3, updated_at = now()
		WHERE id = $1`, id, reviewer, reason)
	if err != nil {
		return fmt.Errorf("record review: %w", err)
	}
	return nil
}

// FindWithdrawalAfter looks ahead for a later message from the same customer
// that withdraws or replaces an earlier request. All inbox messages are
// submitted before processing begins, so this prevents executing a stale
// request that a newer message has cancelled.
func (s *Store) FindWithdrawalAfter(ctx context.Context, customerID string,
	receivedAt time.Time, seq int64, orderID string) (string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, text FROM messages
		WHERE customer_id = $1
		  AND (received_at, delivery_seq) > ($2, $3)
		ORDER BY received_at, delivery_seq`, customerID, receivedAt, seq)
	if err != nil {
		return "", fmt.Errorf("lookahead withdrawal: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, text string
		if err := rows.Scan(&id, &text); err != nil {
			return "", fmt.Errorf("scan lookahead: %w", err)
		}
		if !policy.IsWithdrawalText(text) {
			continue
		}
		ids := policy.ExtractOrderIDs(text)
		if len(ids) == 0 || (orderID != "" && contains(ids, orderID)) {
			return id, nil
		}
	}
	return "", rows.Err()
}

func contains(ss []string, target string) bool {
	for _, s := range ss {
		if s == target {
			return true
		}
	}
	return false
}

// GetMessageDetail assembles the complete audit view for GET /messages/:id.
func (s *Store) GetMessageDetail(ctx context.Context, id string) (models.MessageDetail, error) {
	msg, err := s.GetMessage(ctx, id)
	if err != nil {
		return models.MessageDetail{}, err
	}
	detail := models.MessageDetail{Message: msg, Processing: msg.Status, Outcome: msg.Outcome}
	detail.PolicyChecks = []models.PolicyCheck{}

	detail.AISuggestion, err = s.GetAISuggestion(ctx, id)
	if err != nil {
		return models.MessageDetail{}, err
	}
	detail.PolicyChecks, err = s.GetPolicyChecks(ctx, id)
	if err != nil {
		return models.MessageDetail{}, err
	}
	detail.Action, err = s.FindActionByMessage(ctx, id)
	if err != nil {
		return models.MessageDetail{}, err
	}
	if detail.Action != nil {
		detail.ActionAttempts, err = s.GetActionAttempts(ctx, detail.Action.ID)
		if err != nil {
			return models.MessageDetail{}, err
		}
	}
	if msg.ReviewReviewer != nil {
		detail.Review = &models.HumanReview{
			Reviewer: *msg.ReviewReviewer,
			Decision: "rejected",
			Reason:   strPtrVal(msg.ReviewReason),
		}
		if msg.Outcome != nil && *msg.Outcome != models.OutcomeHuman {
			detail.Review.Decision = "approved"
		}
		if msg.ProcessedAt != nil {
			detail.Review.At = *msg.ProcessedAt
		} else {
			detail.Review.At = msg.UpdatedAt
		}
	}
	if msg.ErrorCode != nil {
		detail.Error = &models.ErrorInfo{Code: *msg.ErrorCode, Message: strPtrVal(msg.ErrorMessage)}
	}
	return detail, nil
}

func strPtrVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
