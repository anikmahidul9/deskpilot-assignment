package ai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"deskpilot/internal/models"
)

var testOrders = []models.Order{{OrderID: "DP-1007", PaidBDT: 1850}}

func validBody() string {
	return `{"action":"refund","order_id":"DP-1007","amount_bdt":1850,"confidence":0.95,"reason":"damaged","tokens":200}`
}

func TestAISuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(validBody()))
	}))
	defer srv.Close()

	c := New(srv.URL, 2*time.Second, 5, 2)
	res := c.Decide(context.Background(), "I want a refund for DP-1007", testOrders)
	if res.ValidationStatus != "valid" || res.Decision == nil || res.Decision.AmountBDT != 1850 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.Attempts != 1 || res.LatencyMS < 0 {
		t.Fatalf("unexpected attempts/latency: %+v", res)
	}
}

func TestAITimeoutAndCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(400 * time.Millisecond):
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	c := New(srv.URL, 80*time.Millisecond, 5, 0)
	res := c.Decide(context.Background(), "hello", testOrders)
	if res.ValidationStatus != "valid" && res.ErrorCode != "ai_transport_error" {
		t.Fatalf("expected transport error, got %+v", res)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res = c.Decide(ctx, "hello", testOrders)
	if res.ErrorCode != "context_cancelled" {
		t.Fatalf("expected context_cancelled, got %+v", res)
	}
}

func TestAIRetryableStatuses(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) < 3 {
					http.Error(w, `{"error":"overloaded"}`, status)
					return
				}
				w.Write([]byte(validBody()))
			}))
			defer srv.Close()

			c := New(srv.URL, time.Second, 5, 2)
			c.backoffBase = 5 * time.Millisecond
			res := c.Decide(context.Background(), "refund", testOrders)
			if res.ValidationStatus != "valid" || calls.Load() != 3 {
				t.Fatalf("expected success on 3rd attempt, got %+v calls=%d", res, calls.Load())
			}
		})
	}
}

func TestAIInvalidResponses(t *testing.T) {
	cases := []struct {
		name, body, wantCode string
	}{
		{"malformed JSON", `Sure! Here is the decision: {"action": "refund"`, "invalid_json"},
		{"missing fields", `{"action":"refund"}`, "invalid_json"},
		{"trailing content", validBody() + ` {"extra":1}`, "invalid_json"},
		{"invalid action", `{"action":"wire_money","order_id":"DP-1007","amount_bdt":100,"confidence":0.9,"reason":"x","tokens":1}`, "invalid_action"},
		{"negative amount", `{"action":"refund","order_id":"DP-1007","amount_bdt":-5,"confidence":0.9,"reason":"x","tokens":1}`, "invalid_amount"},
		{"amount exceeds paid", `{"action":"refund","order_id":"DP-1007","amount_bdt":99999,"confidence":0.9,"reason":"x","tokens":1}`, "invalid_amount"},
		{"non-refund with amount", `{"action":"reply","order_id":"DP-1007","amount_bdt":100,"confidence":0.9,"reason":"x","tokens":1}`, "invalid_amount"},
		{"unowned order", `{"action":"refund","order_id":"DP-9999","amount_bdt":100,"confidence":0.9,"reason":"x","tokens":1}`, "invalid_action"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := New(srv.URL, time.Second, 5, 2)
			res := c.Decide(context.Background(), "refund", testOrders)
			if res.ErrorCode != tc.wantCode || res.ValidationStatus != "failed" {
				t.Fatalf("got %+v, want code %s", res, tc.wantCode)
			}
		})
	}
}

func TestAIMaxConcurrency(t *testing.T) {
	var active, max atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := active.Add(1)
		for {
			prev := max.Load()
			if cur <= prev || max.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
		active.Add(-1)
		w.Write([]byte(validBody()))
	}))
	defer srv.Close()

	c := New(srv.URL, 2*time.Second, 5, 0)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.Decide(context.Background(), "refund", testOrders)
		}()
	}
	wg.Wait()
	if max.Load() > 5 {
		t.Fatalf("AI concurrency exceeded 5: %d", max.Load())
	}
}
