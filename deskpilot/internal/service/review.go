package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"deskpilot/internal/models"
	"deskpilot/internal/policy"
	"deskpilot/internal/repository"
)

// Approve revalidates every hard policy rule and current order/refund state
// before executing a high-value or review-gated suggestion. A reviewer can
// satisfy the approval gate, but can NEVER override ownership, status, window,
// remaining amount, or duplicate-action rules.
func (s *Service) Approve(ctx context.Context, id, reviewer, reason string) error {
	reviewer = strings.TrimSpace(reviewer)
	if reviewer == "" {
		return fmt.Errorf("%w: reviewer is required", ErrInvalidInput)
	}
	msg, err := s.Store.GetMessage(ctx, id)
	if err != nil {
		return err
	}
	if msg.Status != models.StatusAwaitingApproval &&
		!(msg.Status == models.StatusTerminal && msg.Outcome != nil && *msg.Outcome == models.OutcomeHuman) {
		return fmt.Errorf("%w: message is not reviewable", ErrConflict)
	}

	in, err := s.evaluateContext(ctx, msg)
	if err != nil {
		return err
	}
	decision := policy.Evaluate(in)
	if policy.HasHardBlock(decision.Checks) {
		msgID := msg.ID
		_ = s.Store.InsertAuditEvent(ctx, msgID, "approval_denied_by_policy",
			map[string]any{"checks": decision.Checks})
		return fmt.Errorf("%w: %s", ErrApprovalDenied, firstBlockDetail(decision.Checks))
	}
	if decision.Action == "" || decision.OrderID == "" || decision.AmountBDT <= 0 {
		return fmt.Errorf("%w: no authorised action can be inferred", ErrApprovalDenied)
	}

	if err := s.Store.MarkApprovalInProgress(ctx, id); err != nil {
		return err
	}
	act, err := s.Store.CreateActionIntent(ctx, repository.CreateIntentParams{
		MessageID: msg.ID, CustomerID: msg.CustomerID, Action: decision.Action,
		OrderID: decision.OrderID, AmountBDT: decision.AmountBDT,
		Reference: msg.ID + "-" + decision.Action, RequestedBy: reviewer,
		Now: s.PolicyNow, Approved: true,
	})
	if err != nil {
		if errors.Is(err, repository.ErrPolicyConflict) {
			return fmt.Errorf("%w: %s", ErrApprovalDenied, err.Error())
		}
		return err
	}
	if err := s.executeAndFinish(ctx, msg, *act, decision.Intent.Flags,
		strPtrOrNil(decision.Action), strPtrOrNil(decision.OrderID), int64PtrOrNil(decision.AmountBDT)); err != nil {
		return err
	}
	if err := s.Store.SetReview(ctx, id, reviewer, "approved", reason); err != nil {
		return err
	}
	return s.Store.InsertAuditEvent(ctx, id, "approved", map[string]any{"reviewer": reviewer, "reason": reason})
}

// Reject parks a suggestion as human-rejected; no shop action is ever created.
func (s *Service) Reject(ctx context.Context, id, reviewer, reason string) error {
	reviewer = strings.TrimSpace(reviewer)
	reason = strings.TrimSpace(reason)
	if reviewer == "" || reason == "" {
		return fmt.Errorf("%w: reviewer and reason are required", ErrInvalidInput)
	}
	msg, err := s.Store.GetMessage(ctx, id)
	if err != nil {
		return err
	}
	if msg.Status != models.StatusAwaitingApproval {
		return fmt.Errorf("%w: message is not awaiting approval", ErrConflict)
	}
	if err := s.Store.RejectMessage(ctx, id, reviewer, reason); err != nil {
		return err
	}
	return s.Store.InsertAuditEvent(ctx, id, "rejected", map[string]any{"reviewer": reviewer, "reason": reason})
}

func firstBlockDetail(checks []models.PolicyCheck) string {
	for _, c := range checks {
		if !c.Passed && c.Severity == "block" {
			return c.RuleKey + ": " + c.Detail
		}
	}
	return "policy block"
}
