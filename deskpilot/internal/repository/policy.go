package repository

import (
	"context"
	"fmt"

	"deskpilot/internal/models"
)

// ReplacePolicyChecks atomically stores the rule-by-rule explanation of a decision.
func (s *Store) ReplacePolicyChecks(ctx context.Context, messageID string, checks []models.PolicyCheck) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM policy_checks WHERE message_id = $1`, messageID); err != nil {
		return fmt.Errorf("clear policy checks: %w", err)
	}
	for _, c := range checks {
		_, err := tx.Exec(ctx, `
			INSERT INTO policy_checks (message_id, rule_key, passed, severity, detail)
			VALUES ($1,$2,$3,$4,$5)`,
			messageID, c.RuleKey, c.Passed, c.Severity, c.Detail)
		if err != nil {
			return fmt.Errorf("insert policy check %s: %w", c.RuleKey, err)
		}
	}
	return tx.Commit(ctx)
}

// GetPolicyChecks returns all checks for a message in insertion order.
func (s *Store) GetPolicyChecks(ctx context.Context, messageID string) ([]models.PolicyCheck, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, message_id, rule_key, passed, severity, detail, created_at
		FROM policy_checks WHERE message_id = $1 ORDER BY id`, messageID)
	if err != nil {
		return nil, fmt.Errorf("get policy checks: %w", err)
	}
	defer rows.Close()
	out := []models.PolicyCheck{}
	for rows.Next() {
		var c models.PolicyCheck
		if err := rows.Scan(&c.ID, &c.MessageID, &c.RuleKey, &c.Passed, &c.Severity, &c.Detail, &c.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan policy check: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// InsertAuditEvent records a structured, non-sensitive decision event.
func (s *Store) InsertAuditEvent(ctx context.Context, messageID, eventType string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO audit_events (message_id, event_type, detail) VALUES ($1,$2,$3)`,
		messageID, eventType, detail)
	if err != nil {
		return fmt.Errorf("insert audit event: %w", err)
	}
	return nil
}
