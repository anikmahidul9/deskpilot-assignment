package policy

import (
	"fmt"
	"time"

	"deskpilot/internal/models"
)

const (
	RefundWindow       = 14 * 24 * time.Hour
	HighValueThreshold = 5000
)

// Verdict distinguishes an authorised action from a blocked action, a case
// needing human review, and a non-actionable reply.
type Verdict string

const (
	VerdictAllow       Verdict = "allow"
	VerdictBlock       Verdict = "block"
	VerdictHumanReview Verdict = "human_review"
	VerdictReply       Verdict = "reply"
)

// EvaluateInput contains all facts needed to decide independently of the AI.
type EvaluateInput struct {
	Message                  models.Message
	OwnedOrders              []models.Order
	AllOrderIDs              map[string]bool
	Now                      time.Time
	Order                    *models.Order
	RemainingRefundBDT       int64
	HasActiveNonRefundAction bool
	SupersededBy             string
}

// Decision is the full, explainable outcome of the policy engine.
type Decision struct {
	Verdict          Verdict
	Action           string
	OrderID          string
	AmountBDT        int64
	RequiresApproval bool
	Reason           string
	ErrorCode        string
	Checks           []models.PolicyCheck
	Intent           Intent
}

// ExecuteInput is used by both initial evaluation and the locked transaction
// that persists a shop action intent. Passing it through the same pure rules
// ensures a human approval can never bypass hard safety rules.
type ExecuteInput struct {
	CustomerID               string
	Order                    models.Order
	RemainingRefundBDT       int64
	Action                   string
	AmountBDT                int64
	Now                      time.Time
	HasActiveNonRefundAction bool
}

// Evaluate runs independent intent parsing and authoritative policy validation.
func Evaluate(in EvaluateInput) Decision {
	intent := ParseIntent(in.Message.Text, in.OwnedOrders, in.AllOrderIDs)
	d := Decision{Intent: intent, Checks: []models.PolicyCheck{}}
	add := func(key string, passed bool, severity, detail string) {
		d.Checks = append(d.Checks, models.PolicyCheck{
			MessageID: in.Message.ID, RuleKey: key, Passed: passed,
			Severity: severity, Detail: detail,
		})
	}

	// 1. Untrusted text checks (prompt injection, clarity, negation, hypothetical).
	if intent.Flags["prompt_injection"] {
		add("prompt_injection", false, "block", "instructions embedded in customer text are ignored")
		d.Verdict, d.Reason, d.ErrorCode = VerdictHumanReview, intent.ReviewReason, "prompt_injection"
		return d
	}
	if intent.Action == models.ActionReply || intent.Flags["withdrawal"] {
		reason := "message is not an actionable request"
		if intent.Flags["withdrawal"] {
			reason = "customer withdrew or replaced the previous request"
		}
		add("intent_clarity", true, "info", reason)
		d.Verdict, d.Action, d.Reason = VerdictReply, models.ActionReply, reason
		return d
	}
	if intent.OrderID == "" || len(intent.Flags) > 0 {
		clarity := true
		for _, f := range []string{"negation", "hypothetical", "question", "gratitude",
			"third_party", "quoted_keyword", "legal_escalation", "ambiguous_order",
			"missing_order", "wrong_owner"} {
			if intent.Flags[f] {
				clarity = false
				break
			}
		}
		add("intent_clarity", clarity, "review", fmt.Sprintf("flags=%v; reason=%s", intent.Flags, intent.ReviewReason))
		if !clarity {
			d.Verdict, d.Reason, d.ErrorCode = VerdictHumanReview, intent.ReviewReason, "unclear_intent"
			return d
		}
	}

	// Determine the candidate action/amount for auditing even if a later rule blocks it.
	amount := intent.AmountBDT
	if intent.Action == models.ActionRefund && !intent.ExplicitAmount {
		amount = in.RemainingRefundBDT
	}
	d.Action, d.OrderID, d.AmountBDT = intent.Action, intent.OrderID, amount

	// 2. Chronological withdrawal lookahead: a later message from the same
	// customer may withdraw a request before we execute it.
	if in.SupersededBy != "" {
		add("withdrawal_lookahead", false, "block",
			fmt.Sprintf("superseded by later customer message %s", in.SupersededBy))
		d.Verdict, d.Reason, d.ErrorCode = VerdictHumanReview,
			"older request withdrawn by newer customer message", "superseded"
		return d
	}

	// 3. Authoritative execution rules.
	execChecks := CheckExecution(ExecuteInput{
		CustomerID:               in.Message.CustomerID,
		Order:                    *in.Order,
		RemainingRefundBDT:       in.RemainingRefundBDT,
		Action:                   intent.Action,
		AmountBDT:                amount,
		Now:                      in.Now,
		HasActiveNonRefundAction: in.HasActiveNonRefundAction,
	})
	d.Checks = append(d.Checks, execChecks...)

	switch {
	case HasHardBlock(execChecks):
		d.Verdict, d.Reason, d.ErrorCode = VerdictBlock, firstFailed(execChecks, "block"), "policy_blocked"
	case RequiresApproval(execChecks):
		d.Verdict, d.RequiresApproval = VerdictHumanReview, true
		d.Reason, d.ErrorCode = "refund >= 5000 BDT requires human approval", "approval_required"
	default:
		d.Verdict, d.Reason = VerdictAllow, "all policy checks passed"
	}
	return d
}

// CheckExecution enforces the authoritative rules against order state and
// previously completed/reserved refunds.
func CheckExecution(in ExecuteInput) []models.PolicyCheck {
	checks := []models.PolicyCheck{}
	add := func(key string, passed bool, severity, detail string) {
		checks = append(checks, models.PolicyCheck{RuleKey: key, Passed: passed, Severity: severity, Detail: detail})
	}

	owned := in.Order.CustomerID == in.CustomerID
	add("ownership", owned, "block", fmt.Sprintf("order %s belongs to %s, sender is %s",
		in.Order.OrderID, in.Order.CustomerID, in.CustomerID))

	switch in.Action {
	case models.ActionRefund:
		delivered := in.Order.Status == "delivered" && in.Order.DeliveredAt != nil
		add("refund_status", delivered, "block",
			fmt.Sprintf("refunds require delivered order; status=%s", in.Order.Status))

		if delivered {
			age := in.Now.Sub(*in.Order.DeliveredAt)
			inWindow := age >= 0 && age <= RefundWindow
			add("refund_window", inWindow, "block",
				fmt.Sprintf("delivered %s; evaluated at %s (age %s, limit %s)",
					in.Order.DeliveredAt.Format(time.RFC3339), in.Now.Format(time.RFC3339), age, RefundWindow))
		} else {
			add("refund_window", true, "info", "not applicable to non-delivered order")
		}

		okAmount := in.AmountBDT > 0 && in.AmountBDT <= in.RemainingRefundBDT
		add("refund_remaining", okAmount, "block",
			fmt.Sprintf("requested %d BDT, remaining refundable %d BDT (paid %d, initial refund %d)",
				in.AmountBDT, in.RemainingRefundBDT, in.Order.PaidBDT, in.Order.InitiallyRefundedBDT))

		// Stricter assignment interpretation: >= 5000 BDT requires human approval.
		needsApproval := in.AmountBDT >= HighValueThreshold
		add("high_value_approval", !needsApproval, "approval_required",
			fmt.Sprintf("single refund %d BDT; threshold is >= %d BDT", in.AmountBDT, HighValueThreshold))

	case models.ActionCancelOrder, models.ActionChangeAddress:
		processing := in.Order.Status == "processing"
		add("processing_status", processing, "block",
			fmt.Sprintf("%s requires status=processing; status=%s", in.Action, in.Order.Status))
		add("duplicate_semantic_action", !in.HasActiveNonRefundAction, "block",
			"a prior cancel/address action on this order is already in progress or completed")
	}

	return checks
}

// HasHardBlock reports whether any non-overridable rule failed.
func HasHardBlock(checks []models.PolicyCheck) bool {
	for _, c := range checks {
		if !c.Passed && c.Severity == "block" {
			return true
		}
	}
	return false
}

// RequiresApproval reports whether an approval-required rule failed.
func RequiresApproval(checks []models.PolicyCheck) bool {
	for _, c := range checks {
		if !c.Passed && c.Severity == "approval_required" {
			return true
		}
	}
	return false
}

func firstFailed(checks []models.PolicyCheck, severity string) string {
	for _, c := range checks {
		if !c.Passed && c.Severity == severity {
			return c.Detail
		}
	}
	return "policy check failed"
}

// FinalOutcome maps an internal decision/state to the assessment's required
// results.json enum. Blocked and human-review states both map to "human".
func FinalOutcome(action string, verdict Verdict) string {
	switch verdict {
	case VerdictAllow:
		return action
	case VerdictReply:
		return models.OutcomeReply
	default:
		return models.OutcomeHuman
	}
}
