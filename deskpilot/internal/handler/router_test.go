package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"deskpilot/internal/models"
	"deskpilot/internal/repository"
	"deskpilot/internal/service"
)

type fakeBackend struct {
	msgs      map[string]models.Message
	detail    models.MessageDetail
	stats     repository.Stats
	pingErr   error
	approved  []string
	rejected  []string
	notified  int
	approveFn func() error
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{msgs: map[string]models.Message{}}
}

func (f *fakeBackend) Ping(context.Context) error { return f.pingErr }

func (f *fakeBackend) SubmitMessage(_ context.Context, req service.SubmitRequest) (models.Message, error) {
	if _, ok := f.msgs[req.MessageID]; ok {
		return models.Message{}, repository.ErrDuplicate
	}
	if req.MessageID == "" || req.CustomerID == "" || req.Text == "" {
		return models.Message{}, service.ErrInvalidInput
	}
	m := models.Message{
		ID: req.MessageID, CustomerID: req.CustomerID, Text: req.Text,
		Status: models.StatusQueued,
	}
	f.msgs[m.ID] = m
	return m, nil
}

func (f *fakeBackend) NotifyWorkers() { f.notified++ }

func (f *fakeBackend) ListMessages(_ context.Context, status string, page, limit int) ([]models.Message, int, error) {
	out := []models.Message{}
	for _, m := range f.msgs {
		if status == "" || m.Status == status {
			out = append(out, m)
		}
	}
	total := len(out)
	start := (page - 1) * limit
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}
	return out[start:end], total, nil
}

func (f *fakeBackend) GetMessageDetail(_ context.Context, id string) (models.MessageDetail, error) {
	if f.detail.Message.ID == id {
		return f.detail, nil
	}
	if m, ok := f.msgs[id]; ok {
		return models.MessageDetail{Message: m}, nil
	}
	return models.MessageDetail{}, repository.ErrNotFound
}

func (f *fakeBackend) Approve(_ context.Context, id, reviewer, reason string) error {
	if reviewer == "" {
		return service.ErrInvalidInput
	}
	if f.approveFn != nil {
		return f.approveFn()
	}
	f.approved = append(f.approved, id+":"+reviewer+":"+reason)
	return nil
}

func (f *fakeBackend) Reject(_ context.Context, id, reviewer, reason string) error {
	if reviewer == "" || reason == "" {
		return service.ErrInvalidInput
	}
	f.rejected = append(f.rejected, id+":"+reviewer+":"+reason)
	return nil
}

func (f *fakeBackend) ComputeStats(context.Context) (repository.Stats, error) {
	return f.stats, nil
}

func testEngine(b Backend) http.Handler {
	return NewRouter(b, slog.New(slog.NewTextHandler(io.Discard, nil))).Engine()
}

func doRequest(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestHealthAndSubmitRoutes(t *testing.T) {
	b := newFakeBackend()
	h := testEngine(b)

	if w := doRequest(t, h, http.MethodGet, "/healthz", ""); w.Code != http.StatusOK {
		t.Fatalf("healthz: %d %s", w.Code, w.Body.String())
	}
	b.pingErr = errors.New("db down")
	if w := doRequest(t, h, http.MethodGet, "/healthz", ""); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("healthz db down: %d", w.Code)
	}
	b.pingErr = nil

	valid := `{"message_id":"M-1","customer_id":"C-1","received_at":"2026-12-20T10:00:04","text":"hello"}`
	w := doRequest(t, h, http.MethodPost, "/messages", valid)
	if w.Code != http.StatusAccepted || b.notified != 1 {
		t.Fatalf("submit: %d notify=%d body=%s", w.Code, b.notified, w.Body.String())
	}
	var submitted map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &submitted)
	if submitted["status"] != models.StatusQueued {
		t.Fatalf("unexpected submit response: %v", submitted)
	}

	// Duplicate message_id must not create a second job.
	if w := doRequest(t, h, http.MethodPost, "/messages", valid); w.Code != http.StatusConflict {
		t.Fatalf("duplicate: %d", w.Code)
	}
	if w := doRequest(t, h, http.MethodPost, "/messages", `{"message_id":"M-2","unknown":1}`); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d", w.Code)
	}
	if w := doRequest(t, h, http.MethodPost, "/messages", `not json`); w.Code != http.StatusBadRequest {
		t.Fatalf("malformed json: %d", w.Code)
	}
}

func TestListGetAndValidation(t *testing.T) {
	b := newFakeBackend()
	h := testEngine(b)
	_, _ = b.SubmitMessage(context.Background(), service.SubmitRequest{MessageID: "M-1", CustomerID: "C-1", Text: "one"})
	_, _ = b.SubmitMessage(context.Background(), service.SubmitRequest{MessageID: "M-2", CustomerID: "C-1", Text: "two"})

	w := doRequest(t, h, http.MethodGet, "/messages?page=1&limit=1", "")
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	var listed struct {
		Data       []models.Message `json:"data"`
		Pagination map[string]int   `json:"pagination"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &listed)
	if len(listed.Data) != 1 || listed.Pagination["total"] != 2 || listed.Pagination["total_pages"] != 2 {
		t.Fatalf("unexpected pagination: %+v", listed)
	}
	if w := doRequest(t, h, http.MethodGet, "/messages?status=bogus", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("bad status: %d", w.Code)
	}
	if w := doRequest(t, h, http.MethodGet, "/messages?limit=101", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("bad limit: %d", w.Code)
	}
	if w := doRequest(t, h, http.MethodGet, "/messages/M-1", ""); w.Code != http.StatusOK {
		t.Fatalf("get: %d", w.Code)
	}
	if w := doRequest(t, h, http.MethodGet, "/messages/M-missing", ""); w.Code != http.StatusNotFound {
		t.Fatalf("missing: %d", w.Code)
	}
}

func TestApproveRejectAndStats(t *testing.T) {
	b := newFakeBackend()
	h := testEngine(b)
	outcome := models.OutcomeRefund
	b.detail = models.MessageDetail{Message: models.Message{ID: "M-9", Status: models.StatusTerminal, Outcome: &outcome}}
	b.stats = repository.Stats{TotalMessages: 9, AIOverrideRate: 0.25,
		Definitions: map[string]string{"ai_override_rate": "valid AI suggestions overridden"}}

	w := doRequest(t, h, http.MethodPost, "/messages/M-9/approve", `{"reviewer":"alice","reason":"verified"}`)
	if w.Code != http.StatusOK || len(b.approved) != 1 || b.approved[0] != "M-9:alice:verified" {
		t.Fatalf("approve: %d %v %s", w.Code, b.approved, w.Body.String())
	}
	if w := doRequest(t, h, http.MethodPost, "/messages/M-9/approve", `{}`); w.Code != http.StatusBadRequest {
		t.Fatalf("approve missing reviewer: %d", w.Code)
	}
	b.approveFn = func() error { return service.ErrApprovalDenied }
	if w := doRequest(t, h, http.MethodPost, "/messages/M-9/approve", `{"reviewer":"alice"}`); w.Code != http.StatusConflict {
		t.Fatalf("approval denied: %d", w.Code)
	}
	b.approveFn = nil
	if w := doRequest(t, h, http.MethodPost, "/messages/M-9/reject", `{"reviewer":"bob","reason":"too risky"}`); w.Code != http.StatusOK {
		t.Fatalf("reject: %d", w.Code)
	}
	if len(b.rejected) != 1 || b.rejected[0] != "M-9:bob:too risky" {
		t.Fatalf("unexpected rejected calls: %v", b.rejected)
	}
	w = doRequest(t, h, http.MethodGet, "/ai/stats", "")
	if w.Code != http.StatusOK {
		t.Fatalf("stats: %d", w.Code)
	}
	var stats repository.Stats
	_ = json.Unmarshal(w.Body.Bytes(), &stats)
	if stats.TotalMessages != 9 || stats.AIOverrideRate != 0.25 || stats.Definitions["ai_override_rate"] == "" {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}
