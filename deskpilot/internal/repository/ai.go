package repository

import (
	"context"
	"errors"
	"fmt"

	"deskpilot/internal/models"
	"github.com/jackc/pgx/v5"
)

// UpsertAISuggestion stores the final AI decision or failure for a message.
func (s *Store) UpsertAISuggestion(ctx context.Context, a models.AISuggestion) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO ai_suggestions
		    (message_id, action, order_id, amount_bdt, confidence, reason, tokens,
		     raw_response, validation_status, error_code, error_message, latency_ms, attempts)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
		ON CONFLICT (message_id) DO UPDATE SET
		    action = EXCLUDED.action, order_id = EXCLUDED.order_id,
		    amount_bdt = EXCLUDED.amount_bdt, confidence = EXCLUDED.confidence,
		    reason = EXCLUDED.reason, tokens = EXCLUDED.tokens,
		    raw_response = EXCLUDED.raw_response,
		    validation_status = EXCLUDED.validation_status,
		    error_code = EXCLUDED.error_code, error_message = EXCLUDED.error_message,
		    latency_ms = EXCLUDED.latency_ms, attempts = EXCLUDED.attempts,
		    created_at = now()`,
		a.MessageID, a.Action, a.OrderID, a.AmountBDT, a.Confidence, a.Reason,
		a.Tokens, a.RawResponse, a.ValidationStatus, a.ErrorCode, a.ErrorMessage,
		a.LatencyMS, a.Attempts)
	if err != nil {
		return fmt.Errorf("upsert ai suggestion %s: %w", a.MessageID, err)
	}
	return nil
}

// GetAISuggestion returns the AI suggestion for a message, or nil if none exists.
func (s *Store) GetAISuggestion(ctx context.Context, messageID string) (*models.AISuggestion, error) {
	var a models.AISuggestion
	err := s.pool.QueryRow(ctx, `
		SELECT id, message_id, action, order_id, amount_bdt, confidence, reason, tokens,
		       raw_response, validation_status, error_code, error_message, latency_ms, attempts, created_at
		FROM ai_suggestions WHERE message_id = $1`, messageID).Scan(
		&a.ID, &a.MessageID, &a.Action, &a.OrderID, &a.AmountBDT, &a.Confidence,
		&a.Reason, &a.Tokens, &a.RawResponse, &a.ValidationStatus, &a.ErrorCode,
		&a.ErrorMessage, &a.LatencyMS, &a.Attempts, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get ai suggestion %s: %w", messageID, err)
	}
	return &a, nil
}
