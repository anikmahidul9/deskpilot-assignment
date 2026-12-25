package ai

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"time"

	"deskpilot/internal/models"
)

// Decision is the strictly validated simulator AI response.
type Decision struct {
	Action     string  `json:"action"`
	OrderID    string  `json:"order_id"`
	AmountBDT  int64   `json:"amount_bdt"`
	Confidence float64 `json:"confidence"`
	Reason     string  `json:"reason"`
	Tokens     int     `json:"tokens"`
}

// Result captures both the decision (if valid) and full diagnostic metadata.
type Result struct {
	Decision         *Decision
	RawResponse      string
	LatencyMS        int64
	Attempts         int
	ValidationStatus string // valid | invalid_json | invalid_action | invalid_amount | failed
	ErrorCode        string
	ErrorMessage     string
}

// Client is the AI decision dependency used by the service layer.
type Client interface {
	Decide(ctx context.Context, message string, orders []models.Order) Result
}

// HTTPClient calls the simulator's /v1/decide endpoint with timeouts, a hard
// concurrency cap, bounded retries, exponential backoff with jitter, and strict
// response validation.
type HTTPClient struct {
	baseURL     string
	http        *http.Client
	sem         chan struct{}
	maxRetries  int
	backoffBase time.Duration
}

// New constructs an AI client. maxConcurrency is hard-capped at 5 to respect
// the simulator's concurrency limit.
func New(baseURL string, timeout time.Duration, maxConcurrency, maxRetries int) *HTTPClient {
	if maxConcurrency < 1 || maxConcurrency > 5 {
		maxConcurrency = 5
	}
	if maxRetries < 0 {
		maxRetries = 0
	}
	return &HTTPClient{
		baseURL:     baseURL,
		http:        &http.Client{Timeout: timeout},
		sem:         make(chan struct{}, maxConcurrency),
		maxRetries:  maxRetries,
		backoffBase: 150 * time.Millisecond,
	}
}

type rawDecision struct {
	Action     *string  `json:"action"`
	OrderID    *string  `json:"order_id"`
	AmountBDT  *int64   `json:"amount_bdt"`
	Confidence *float64 `json:"confidence"`
	Reason     *string  `json:"reason"`
	Tokens     *int     `json:"tokens"`
}

// Decide requests a decision and validates it against authoritative order data.
// It never lets AI confidence alone authorise an action.
func (c *HTTPClient) Decide(ctx context.Context, message string, orders []models.Order) (res Result) {
	start := time.Now()
	defer func() { res.LatencyMS = time.Since(start).Milliseconds() }()

	paidByOrder := make(map[string]int64, len(orders))
	maxPaid := int64(0)
	reqOrders := make([]map[string]any, 0, len(orders))
	for _, o := range orders {
		paidByOrder[o.OrderID] = o.PaidBDT
		if o.PaidBDT > maxPaid {
			maxPaid = o.PaidBDT
		}
		reqOrders = append(reqOrders, map[string]any{"order_id": o.OrderID, "paid_bdt": o.PaidBDT})
	}
	payload, err := json.Marshal(map[string]any{"message": message, "orders": reqOrders})
	if err != nil {
		return failResult("encode_request", err.Error())
	}

	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return failResult("context_cancelled", err.Error())
		}
		res.Attempts++

		status, body, callErr := c.post(ctx, payload)
		if callErr != nil {
			if ctx.Err() != nil {
				return failResult("context_cancelled", ctx.Err().Error())
			}
			if attempt < c.maxRetries {
				if err := c.sleepBackoff(ctx, attempt); err != nil {
					return failResult("context_cancelled", err.Error())
				}
				continue
			}
			return failResult("ai_transport_error", callErr.Error())
		}
		res.RawResponse = truncate(string(body), 2048)

		if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
			if attempt < c.maxRetries {
				if err := c.sleepBackoff(ctx, attempt); err != nil {
					return failResult("context_cancelled", err.Error())
				}
				continue
			}
			return failResult(fmt.Sprintf("ai_http_%d", status), "retryable AI status exhausted")
		}
		if status < 200 || status >= 300 {
			return failResult(fmt.Sprintf("ai_http_%d", status), "unexpected AI status")
		}

		d, code, msg := ValidateDecision(body, paidByOrder, maxPaid)
		if code != "" {
			res.ValidationStatus = "failed"
			res.ErrorCode = code
			res.ErrorMessage = msg
			return res
		}
		res.Decision = &d
		res.ValidationStatus = "valid"
		return res
	}
	return failResult("ai_exhausted", "AI retries exhausted")
}

func (c *HTTPClient) post(ctx context.Context, payload []byte) (int, []byte, error) {
	// The semaphore bounds in-flight HTTP requests, independently of workers.
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/decide", bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	return resp.StatusCode, body, err
}

func (c *HTTPClient) sleepBackoff(ctx context.Context, attempt int) error {
	base := c.backoffBase << attempt
	jitterMax := int64(base / 2)
	if jitterMax < 1 {
		jitterMax = 1
	}
	n, err := rand.Int(rand.Reader, big.NewInt(jitterMax))
	if err != nil {
		jitterMax = 0
	}
	wait := base + time.Duration(n.Int64())
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// ValidateDecision enforces strict JSON parsing and semantic validation.
// An AI-supplied order_id must be within the authoritative customer order set.
// Returns (decision, "", "") on success or (zero, errorCode, detail) on failure.
func ValidateDecision(body []byte, paidByOrder map[string]int64, maxPaid int64) (Decision, string, string) {
	var raw rawDecision
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&raw); err != nil {
		return Decision{}, "invalid_json", "malformed JSON: " + err.Error()
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return Decision{}, "invalid_json", "unexpected trailing JSON content"
	}
	if raw.Action == nil || raw.OrderID == nil || raw.AmountBDT == nil ||
		raw.Confidence == nil || raw.Reason == nil || raw.Tokens == nil {
		return Decision{}, "invalid_json", "missing required decision fields"
	}

	d := Decision{
		Action: *raw.Action, OrderID: *raw.OrderID, AmountBDT: *raw.AmountBDT,
		Confidence: *raw.Confidence, Reason: *raw.Reason, Tokens: *raw.Tokens,
	}
	switch d.Action {
	case models.ActionRefund, models.ActionCancelOrder, models.ActionChangeAddress, models.ActionReply:
	default:
		return Decision{}, "invalid_action", "unsupported action: " + d.Action
	}
	if d.AmountBDT < 0 || d.AmountBDT > maxPaid || d.Confidence < 0 || d.Confidence > 1 || d.Tokens < 0 {
		return Decision{}, "invalid_amount", "amount/confidence/tokens out of authoritative bounds"
	}
	if d.Action != models.ActionRefund && d.AmountBDT != 0 {
		return Decision{}, "invalid_amount", "non-refund actions must have amount_bdt = 0"
	}
	if d.Action == models.ActionRefund && d.AmountBDT <= 0 {
		return Decision{}, "invalid_amount", "refund amount must be positive"
	}
	if _, ok := paidByOrder[d.OrderID]; !ok && d.OrderID != "" {
		return Decision{}, "invalid_action", "AI referenced an order outside authoritative customer orders"
	}
	return d, "", ""
}

func failResult(code, msg string) Result {
	return Result{ValidationStatus: "failed", ErrorCode: code, ErrorMessage: msg}
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

// IsRetryableStatus reports whether an HTTP status is a bounded-retry candidate.
func IsRetryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
}
