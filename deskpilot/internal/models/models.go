package models

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// FlexTime accepts both RFC3339 and the naive local timestamps used in inbox.json.
type FlexTime struct{ time.Time }

func (f *FlexTime) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		return nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			f.Time = t
			return nil
		}
	}
	return fmt.Errorf("parse time %q", s)
}

func (f FlexTime) MarshalJSON() ([]byte, error) {
	return json.Marshal(f.Time.Format(time.RFC3339))
}

// Allowed shop-executable actions. "reply" is a valid AI/outcome value but is
// never sent to /v1/execute.
const (
	ActionRefund        = "refund"
	ActionCancelOrder   = "cancel_order"
	ActionChangeAddress = "change_address"
	ActionReply         = "reply"
)

// Final message outcomes are constrained to the assessment's output enum plus
// "failed" for infrastructure errors that must be reported honestly.
const (
	OutcomeRefund        = "refund"
	OutcomeCancelOrder   = "cancel_order"
	OutcomeChangeAddress = "change_address"
	OutcomeReply         = "reply"
	OutcomeHuman         = "human"
	OutcomeFailed        = "failed"
)

// Message lifecycle states. "terminal" means the worker has finished processing
// this message; "awaiting_approval" is a durable parked state.
const (
	StatusQueued           = "queued"
	StatusRunning          = "running"
	StatusAwaitingApproval = "awaiting_approval"
	StatusTerminal         = "terminal"
)

// Explicit action states (required for safe 504 handling).
const (
	ActionPending     = "pending"
	ActionExecuting   = "executing"
	ActionUnknown     = "unknown"
	ActionSucceeded   = "succeeded"
	ActionFailed      = "failed"
	ActionNeedsReview = "needs_review"
)

// Order is authoritative customer/order data loaded from inbox.json.
type Order struct {
	OrderID              string     `json:"order_id"`
	CustomerID           string     `json:"customer_id"`
	PaidBDT              int64      `json:"paid_bdt"`
	InitiallyRefundedBDT int64      `json:"initially_refunded_bdt"`
	Status               string     `json:"status"`
	DeliveredAt          *time.Time `json:"delivered_at"`
}

// Message is the persisted customer message plus its processing results.
type Message struct {
	ID              string          `json:"message_id"`
	CustomerID      string          `json:"customer_id"`
	Text            string          `json:"text"`
	ReceivedAt      time.Time       `json:"received_at"`
	DeliverySeq     int64           `json:"delivery_seq"`
	Status          string          `json:"status"`
	Outcome         *string         `json:"outcome,omitempty"`
	IntentAction    *string         `json:"intent_action,omitempty"`
	IntentOrderID   *string         `json:"intent_order_id,omitempty"`
	IntentAmountBDT *int64          `json:"intent_amount_bdt,omitempty"`
	IntentFlags     map[string]bool `json:"intent_flags,omitempty"`
	FinalAmountBDT  int64           `json:"final_amount_bdt"`
	ReviewReviewer  *string         `json:"review_reviewer,omitempty"`
	ReviewReason    *string         `json:"review_reason,omitempty"`
	ErrorCode       *string         `json:"error_code,omitempty"`
	ErrorMessage    *string         `json:"error_message,omitempty"`
	AttemptCount    int             `json:"attempt_count"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
	ProcessedAt     *time.Time      `json:"processed_at,omitempty"`
}

// AISuggestion stores the last validated (or failed) simulator decision.
type AISuggestion struct {
	ID               int64     `json:"id"`
	MessageID        string    `json:"message_id"`
	Action           *string   `json:"action,omitempty"`
	OrderID          *string   `json:"order_id,omitempty"`
	AmountBDT        *int64    `json:"amount_bdt,omitempty"`
	Confidence       *float64  `json:"confidence,omitempty"`
	Reason           *string   `json:"reason,omitempty"`
	Tokens           int       `json:"tokens"`
	RawResponse      *string   `json:"raw_response,omitempty"`
	ValidationStatus string    `json:"validation_status"`
	ErrorCode        *string   `json:"error_code,omitempty"`
	ErrorMessage     *string   `json:"error_message,omitempty"`
	LatencyMS        int64     `json:"latency_ms"`
	Attempts         int       `json:"attempts"`
	CreatedAt        time.Time `json:"created_at"`
}

// PolicyCheck is an individual rule outcome attached to a message.
type PolicyCheck struct {
	ID        int64     `json:"id"`
	MessageID string    `json:"message_id"`
	RuleKey   string    `json:"rule_key"`
	Passed    bool      `json:"passed"`
	Severity  string    `json:"severity"`
	Detail    string    `json:"detail"`
	CreatedAt time.Time `json:"created_at"`
}

// Action is a persisted shop execution intent with an explicit state machine.
type Action struct {
	ID          int64      `json:"id"`
	MessageID   string     `json:"message_id"`
	Reference   string     `json:"reference"`
	Action      string     `json:"action"`
	OrderID     string     `json:"order_id"`
	AmountBDT   int64      `json:"amount_bdt"`
	State       string     `json:"state"`
	StateReason string     `json:"state_reason"`
	RequestedBy string     `json:"requested_by"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	ResolvedAt  *time.Time `json:"resolved_at,omitempty"`
}

// ActionAttempt records one external call and any ledger reconciliation result.
type ActionAttempt struct {
	ID              int64     `json:"id"`
	ActionID        int64     `json:"action_id"`
	AttemptNo       int       `json:"attempt_no"`
	HTTPStatus      *int      `json:"http_status,omitempty"`
	RequestPayload  string    `json:"request_payload"`
	ResponseBody    *string   `json:"response_body,omitempty"`
	LedgerConfirmed *bool     `json:"ledger_confirmed,omitempty"`
	Error           *string   `json:"error,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

// MessageDetail is the response body of GET /messages/:id.
type MessageDetail struct {
	Message        Message         `json:"message"`
	Processing     string          `json:"processing_status"`
	AISuggestion   *AISuggestion   `json:"ai_suggestion,omitempty"`
	PolicyChecks   []PolicyCheck   `json:"policy_checks"`
	Action         *Action         `json:"shop_action,omitempty"`
	ActionAttempts []ActionAttempt `json:"action_attempts,omitempty"`
	Outcome        *string         `json:"final_outcome,omitempty"`
	Review         *HumanReview    `json:"human_review,omitempty"`
	Error          *ErrorInfo      `json:"error,omitempty"`
}

// HumanReview describes the approval/rejection decision when present.
type HumanReview struct {
	Reviewer string    `json:"reviewer"`
	Decision string    `json:"decision"` // approved | rejected
	Reason   string    `json:"reason"`
	At       time.Time `json:"at"`
}

// ErrorInfo surfaces processing errors without leaking secrets or PII.
type ErrorInfo struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Inbox is the supplied assessment dataset format.
type Inbox struct {
	Meta   InboxMeta    `json:"meta"`
	Policy []string     `json:"policy"`
	Orders []InboxOrder `json:"orders"`
	Inbox  []InboxEntry `json:"inbox"`
}

type InboxMeta struct {
	Note     string `json:"note"`
	Now      string `json:"now"`
	Currency string `json:"currency"`
	Delivery string `json:"delivery"`
}

type InboxOrder struct {
	OrderID            string    `json:"order_id"`
	CustomerID         string    `json:"customer_id"`
	PaidBDT            int64     `json:"paid_bdt"`
	AlreadyRefundedBDT int64     `json:"already_refunded_bdt"`
	Status             string    `json:"status"`
	DeliveredAt        *FlexTime `json:"delivered_at"`
}

type InboxEntry struct {
	MessageID  string `json:"message_id"`
	CustomerID string `json:"customer_id"`
	ReceivedAt string `json:"received_at"`
	Text       string `json:"text"`
}
