package shop

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"deskpilot/internal/models"
)

// ExecuteRequest matches the simulator's /v1/execute contract.
type ExecuteRequest struct {
	Reference string `json:"reference"`
	Action    string `json:"action"`
	OrderID   string `json:"order_id"`
	AmountBDT int64  `json:"amount_bdt"`
}

// LedgerEntry is one record returned by GET /v1/ledger.
type LedgerEntry struct {
	Reference string    `json:"reference"`
	Action    string    `json:"action"`
	OrderID   string    `json:"order_id"`
	AmountBDT int64     `json:"amount_bdt"`
	At        time.Time `json:"at"`
}

// Client abstracts shop execution and ledger queries for testability.
type Client interface {
	Execute(ctx context.Context, req ExecuteRequest) (int, string, error)
	LedgerByReference(ctx context.Context, reference string) ([]LedgerEntry, error)
}

// HTTPClient uses net/http with separate execute and ledger timeouts.
type HTTPClient struct {
	baseURL string
	exec    *http.Client
	ledger  *http.Client
}

func New(baseURL string, execTimeout, ledgerTimeout time.Duration) *HTTPClient {
	return &HTTPClient{
		baseURL: baseURL,
		exec:    &http.Client{Timeout: execTimeout},
		ledger:  &http.Client{Timeout: ledgerTimeout},
	}
}

func (c *HTTPClient) Execute(ctx context.Context, req ExecuteRequest) (int, string, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return 0, "", fmt.Errorf("marshal execute request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/execute", bytes.NewReader(payload))
	if err != nil {
		return 0, "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.exec.Do(httpReq)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if err != nil {
		return resp.StatusCode, "", fmt.Errorf("read execute response: %w", err)
	}
	return resp.StatusCode, string(body), nil
}

func (c *HTTPClient) LedgerByReference(ctx context.Context, reference string) ([]LedgerEntry, error) {
	reqURL := c.baseURL + "/v1/ledger?reference=" + url.QueryEscape(reference)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.ledger.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ledger status %d", resp.StatusCode)
	}
	var entries []LedgerEntry
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&entries); err != nil {
		return nil, fmt.Errorf("decode ledger: %w", err)
	}
	return entries, nil
}

// ConfirmEntry checks that the ledger entry matches the intended action intent.
func ConfirmEntry(entries []LedgerEntry, req ExecuteRequest) bool {
	for _, e := range entries {
		if e.Reference == req.Reference && e.Action == req.Action &&
			e.OrderID == req.OrderID && e.AmountBDT == req.AmountBDT {
			return true
		}
	}
	return false
}

// Use ExecutorRequest alias for callers holding domain actions.
func FromAction(a models.Action) ExecuteRequest {
	return ExecuteRequest{
		Reference: a.Reference, Action: a.Action, OrderID: a.OrderID, AmountBDT: a.AmountBDT,
	}
}
