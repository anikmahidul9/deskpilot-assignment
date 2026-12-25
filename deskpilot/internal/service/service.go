package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"deskpilot/internal/ai"
	"deskpilot/internal/models"
	"deskpilot/internal/policy"
	"deskpilot/internal/repository"
	"deskpilot/internal/shop"
)

var (
	ErrDuplicate      = repository.ErrDuplicate
	ErrNotFound       = repository.ErrNotFound
	ErrInvalidInput   = errors.New("invalid input")
	ErrConflict       = errors.New("conflict")
	ErrApprovalDenied = errors.New("approval denied by policy")
)

// Service orchestrates AI, deterministic policy, shop execution and persistence.
// Handlers stay thin and only translate HTTP into service calls.
type Service struct {
	Store       *repository.Store
	AI          ai.Client
	Shop        *shop.Executor
	PolicyNow   time.Time
	AllOrderIDs map[string]bool // immutable snapshot of authoritative order IDs
	Log         *slog.Logger
	notifier    func()
}

// SetNotifier registers a wake-up callback invoked after a message is accepted.
func (s *Service) SetNotifier(fn func()) { s.notifier = fn }

func (s *Service) NotifyWorkers() {
	if s.notifier != nil {
		s.notifier()
	}
}

func New(store *repository.Store, aiClient ai.Client, executor *shop.Executor,
	policyNow time.Time, log *slog.Logger) (*Service, error) {
	ids, err := store.ListAllOrderIDs(context.Background())
	if err != nil {
		return nil, fmt.Errorf("load order catalog: %w", err)
	}
	return &Service{
		Store: store, AI: aiClient, Shop: executor,
		PolicyNow: policyNow, AllOrderIDs: ids, Log: log,
	}, nil
}

// SubmitRequest is the validated POST /messages payload.
type SubmitRequest struct {
	MessageID  string `json:"message_id"`
	CustomerID string `json:"customer_id"`
	ReceivedAt string `json:"received_at"`
	Text       string `json:"text"`
}

// SubmitMessage validates and persists a message; processing happens later in
// the worker pool so POST /messages always returns promptly (202 Accepted).
func (s *Service) SubmitMessage(ctx context.Context, req SubmitRequest) (models.Message, error) {
	if req.MessageID == "" || len(req.MessageID) > 128 || req.CustomerID == "" || len(req.CustomerID) > 128 {
		return models.Message{}, fmt.Errorf("%w: message_id and customer_id are required", ErrInvalidInput)
	}
	if req.Text == "" || len(req.Text) > 16000 {
		return models.Message{}, fmt.Errorf("%w: text must be 1..16000 characters", ErrInvalidInput)
	}
	receivedAt, err := parseInboxTime(req.ReceivedAt)
	if err != nil {
		return models.Message{}, fmt.Errorf("%w: invalid received_at: %v", ErrInvalidInput, err)
	}
	return s.Store.InsertMessage(ctx, models.Message{
		ID: req.MessageID, CustomerID: req.CustomerID, Text: req.Text, ReceivedAt: receivedAt,
	})
}

func parseInboxTime(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("expected RFC3339 or 2006-01-02T15:04:05")
}

// evaluateContext gathers authoritative facts for the independent policy engine.
func (s *Service) evaluateContext(ctx context.Context, msg models.Message) (policy.EvaluateInput, error) {
	owned, err := s.Store.GetOrdersByCustomer(ctx, msg.CustomerID)
	if err != nil {
		return policy.EvaluateInput{}, err
	}
	intent := policy.ParseIntent(msg.Text, owned, s.AllOrderIDs)
	in := policy.EvaluateInput{
		Message: msg, OwnedOrders: owned, AllOrderIDs: s.AllOrderIDs, Now: s.PolicyNow,
	}
	if intent.OrderID != "" {
		order, err := s.Store.GetOrder(ctx, intent.OrderID)
		if err != nil && !errors.Is(err, repository.ErrNotFound) {
			return policy.EvaluateInput{}, err
		}
		if err == nil {
			in.Order = &order
			if order.Status == "delivered" {
				in.RemainingRefundBDT, err = s.Store.RemainingRefundBDT(ctx, order.OrderID)
				if err != nil {
					return policy.EvaluateInput{}, err
				}
			}
			in.HasActiveNonRefundAction, err = s.Store.HasActiveNonRefundAction(ctx, order.OrderID, intent.Action)
			if err != nil {
				return policy.EvaluateInput{}, err
			}
		}
	}
	if intent.Action != models.ActionReply && intent.Action != "" {
		superseded, err := s.Store.FindWithdrawalAfter(ctx, msg.CustomerID, msg.ReceivedAt, msg.DeliverySeq, intent.OrderID)
		if err != nil {
			return policy.EvaluateInput{}, err
		}
		in.SupersededBy = superseded
	}
	return in, nil
}

// ProcessMessage is the durable, restart-safe processing pipeline for one job.
func (s *Service) ProcessMessage(ctx context.Context, msg models.Message) error {
	logger := s.Log.With("message_id", msg.ID, "customer_id", msg.CustomerID)

	// Restart safety: reuse any persisted action intent instead of creating a new one.
	existing, err := s.Store.FindActionByMessage(ctx, msg.ID)
	if err != nil {
		return err
	}
	if existing != nil {
		if existing.State == models.ActionPending {
			return s.executeAndFinish(ctx, msg, *existing, nil, nil, nil, nil)
		}
		return s.finishFromActionState(ctx, msg, *existing)
	}

	// 1. Call the AI simulator for advisory input only. Only the customer's own
	// authoritative orders are sent to the model.
	owned, err := s.Store.GetOrdersByCustomer(ctx, msg.CustomerID)
	if err != nil {
		return err
	}
	aiRes := s.AI.Decide(ctx, msg.Text, owned)
	if err := s.Store.UpsertAISuggestion(ctx, toSuggestion(msg.ID, aiRes)); err != nil {
		return err
	}
	aiFailed := aiRes.ValidationStatus != "valid"
	if aiFailed {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// AI is advisory. On timeout, malformed output or an untrustworthy
		// suggestion we degrade to the independent deterministic policy engine
		// rather than trusting AI or giving up on clear, safe requests.
		logger.Warn("ai_fallback_deterministic", "code", aiRes.ErrorCode)
		if err := s.Store.InsertAuditEvent(ctx, msg.ID, "ai_fallback_deterministic",
			map[string]any{"error_code": aiRes.ErrorCode}); err != nil {
			return err
		}
	}

	// 2. Independent deterministic intent + policy evaluation.
	in, err := s.evaluateContext(ctx, msg)
	if err != nil {
		return err
	}
	decision := policy.Evaluate(in)
	if err := s.Store.ReplacePolicyChecks(ctx, msg.ID, decision.Checks); err != nil {
		return err
	}
	flags := decision.Intent.Flags
	if flags == nil {
		flags = map[string]bool{}
	}
	if aiFailed {
		flags["ai_failed"] = true
	}
	intentAction, intentOrder, intentAmount := strPtrOrNil(decision.Intent.Action),
		strPtrOrNil(decision.Intent.OrderID), int64PtrOrNil(decision.Intent.AmountBDT)

	switch {
	case decision.Verdict == policy.VerdictReply:
		return s.Store.FinishMessage(ctx, msg.ID, models.OutcomeReply, 0,
			intentAction, intentOrder, intentAmount, flags, nil, nil)

	case decision.Verdict == policy.VerdictHumanReview && decision.RequiresApproval:
		if err := s.Store.ParkForApproval(ctx, msg.ID, flags, intentAction, intentOrder, intentAmount); err != nil {
			return err
		}
		return s.Store.InsertAuditEvent(ctx, msg.ID, "awaiting_human_approval",
			map[string]any{"action": decision.Action, "order_id": decision.OrderID, "amount_bdt": decision.AmountBDT})

	case decision.Verdict != policy.VerdictAllow:
		return s.Store.FinishMessage(ctx, msg.ID, models.OutcomeHuman, 0,
			intentAction, intentOrder, intentAmount, flags, nil, nil)
	}

	// 3. Persist the action intent atomically after revalidating hard rules
	// against locked authoritative state, then execute exactly once.
	act, err := s.Store.CreateActionIntent(ctx, repository.CreateIntentParams{
		MessageID: msg.ID, CustomerID: msg.CustomerID, Action: decision.Action,
		OrderID: decision.OrderID, AmountBDT: decision.AmountBDT,
		Reference: msg.ID + "-" + decision.Action, RequestedBy: "auto",
		Now: s.PolicyNow, Approved: false,
	})
	if err != nil {
		if errors.Is(err, repository.ErrPolicyConflict) {
			logger.Warn("policy_conflict_at_intent", "detail", err.Error())
			code := "policy_conflict"
			return s.Store.FinishMessage(ctx, msg.ID, models.OutcomeHuman, 0,
				intentAction, intentOrder, intentAmount, flags, &code, strPtr(err.Error()))
		}
		return err
	}
	return s.executeAndFinish(ctx, msg, *act, flags, intentAction, intentOrder, intentAmount)
}

func (s *Service) executeAndFinish(ctx context.Context, msg models.Message, act models.Action,
	flags map[string]bool, intentAction, intentOrder *string, intentAmount *int64) error {
	final, err := s.Shop.Execute(ctx, act)
	if err != nil {
		// If the shop call was cancelled after transitioning to executing, the
		// action stays unknown; re-read its state before deciding the outcome.
		stored, findErr := s.Store.FindActionByMessage(ctx, msg.ID)
		if findErr != nil || stored == nil {
			return err
		}
		final = stored
		if final.State == models.ActionExecuting {
			if updated, trErr := s.Store.TransitionAction(ctx, final.ID,
				models.ActionExecuting, models.ActionUnknown,
				"execution interrupted; ledger reconciliation required"); trErr == nil {
				final = updated
			}
		}
	}
	return s.finishFromActionState(ctx, msg, *final)
}

func (s *Service) finishFromActionState(ctx context.Context, msg models.Message, act models.Action) error {
	amount := int64(0)
	if act.Action == models.ActionRefund && act.State == models.ActionSucceeded {
		amount = act.AmountBDT
	}
	switch act.State {
	case models.ActionSucceeded:
		return s.Store.FinishMessage(ctx, msg.ID, act.Action, amount,
			strPtrOrNil(act.Action), strPtrOrNil(act.OrderID), int64PtrOrNil(act.AmountBDT),
			map[string]bool{"shop_executed": true}, nil, nil)
	case models.ActionPending:
		// Unreachable from executeAndFinish; ProcessMessage resumes pending intents.
		return errors.New("pending action reached finalization")
	case models.ActionFailed:
		code, reason := "shop_execution_failed", act.StateReason
		return s.Store.FinishMessage(ctx, msg.ID, models.OutcomeHuman, 0,
			strPtrOrNil(act.Action), strPtrOrNil(act.OrderID), int64PtrOrNil(act.AmountBDT),
			map[string]bool{"shop_failed": true}, &code, &reason)
	default: // unknown, needs_review, executing
		code, reason := "ambiguous_execution", act.StateReason
		return s.Store.FinishMessage(ctx, msg.ID, models.OutcomeHuman, 0,
			strPtrOrNil(act.Action), strPtrOrNil(act.OrderID), int64PtrOrNil(act.AmountBDT),
			map[string]bool{"needs_reconciliation": true}, &code, &reason)
	}
}

// ReconcileUnknown checks uncertain actions against the ledger and repairs
// message outcomes when execution is proven.
func (s *Service) ReconcileUnknown(ctx context.Context) (int, error) {
	actions, err := s.Store.ListReconcilableActions(ctx)
	if err != nil {
		return 0, err
	}
	resolved := 0
	for _, a := range actions {
		if a.State == models.ActionPending {
			continue // owned by the worker pipeline
		}
		updated, ok, err := s.Shop.Reconcile(ctx, a)
		if err != nil {
			s.Log.Warn("ledger_reconciliation_error", "reference", a.Reference, "error", err.Error())
			continue
		}
		if !ok {
			continue
		}
		amount := int64(0)
		if updated.Action == models.ActionRefund {
			amount = updated.AmountBDT
		}
		if err := s.Store.FinishMessage(ctx, updated.MessageID, updated.Action, amount,
			strPtrOrNil(updated.Action), strPtrOrNil(updated.OrderID), int64PtrOrNil(updated.AmountBDT),
			map[string]bool{"reconciled_from_ledger": true}, nil, nil); err != nil {
			return resolved, err
		}
		if err := s.Store.InsertAuditEvent(ctx, updated.MessageID, "ledger_reconciled",
			map[string]any{"reference": updated.Reference, "state": updated.State}); err != nil {
			return resolved, err
		}
		resolved++
	}
	return resolved, nil
}

func toSuggestion(messageID string, res ai.Result) models.AISuggestion {
	out := models.AISuggestion{
		MessageID: messageID, ValidationStatus: res.ValidationStatus,
		LatencyMS: res.LatencyMS, Attempts: res.Attempts,
		Tokens: 0,
	}
	if res.RawResponse != "" {
		out.RawResponse = strPtr(res.RawResponse)
	}
	if res.ErrorCode != "" {
		out.ErrorCode = strPtr(res.ErrorCode)
	}
	if res.ErrorMessage != "" {
		out.ErrorMessage = strPtr(res.ErrorMessage)
	}
	if res.Decision != nil {
		out.Action = strPtr(res.Decision.Action)
		out.OrderID = strPtr(res.Decision.OrderID)
		out.AmountBDT = int64Ptr(res.Decision.AmountBDT)
		out.Confidence = float64Ptr(res.Decision.Confidence)
		out.Reason = strPtr(res.Decision.Reason)
		out.Tokens = res.Decision.Tokens
	}
	return out
}

func strPtr(s string) *string { return &s }
func strPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
func int64Ptr(v int64) *int64 { return &v }
func int64PtrOrNil(v int64) *int64 {
	if v == 0 {
		return nil
	}
	return &v
}
func float64Ptr(v float64) *float64 { return &v }
