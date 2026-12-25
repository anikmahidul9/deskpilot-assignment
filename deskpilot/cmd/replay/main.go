package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"

	"deskpilot/internal/models"
	"deskpilot/internal/repository"
	"deskpilot/internal/service"
)

type resultEntry struct {
	MessageID string `json:"message_id"`
	Outcome   string `json:"outcome"`
	OrderID   string `json:"order_id"`
	AmountBDT int64  `json:"amount_bdt"`
}

func main() {
	inboxPath := flag.String("inbox", "../DeskPilot_Starter_Kit/inbox.json", "path to inbox.json")
	apiURL := flag.String("api", "http://127.0.0.1:8080", "base URL of the DeskPilot API")
	outPath := flag.String("out", "results/results.json", "output path for results.json")
	waitTimeout := flag.Duration("timeout", 3*time.Minute, "maximum wait for async processing")
	pollInterval := flag.Duration("poll", 300*time.Millisecond, "status polling interval")
	flag.Parse()

	if err := run(*inboxPath, *apiURL, *outPath, *waitTimeout, *pollInterval); err != nil {
		fmt.Fprintf(os.Stderr, "replay failed: %v\n", err)
		os.Exit(1)
	}
}

func run(inboxPath, apiURL, outPath string, waitTimeout, pollInterval time.Duration) error {
	inbox, err := repository.LoadInbox(inboxPath)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 10 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()

	order := []string{}
	seen := map[string]bool{}
	duplicates := 0
	for _, e := range inbox.Inbox {
		if seen[e.MessageID] {
			duplicates++
			continue
		}
		seen[e.MessageID] = true
		order = append(order, e.MessageID)

		payload, err := json.Marshal(service.SubmitRequest{
			MessageID: e.MessageID, CustomerID: e.CustomerID,
			ReceivedAt: e.ReceivedAt, Text: e.Text,
		})
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/messages", bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("submit %s: %w", e.MessageID, err)
		}
		body := new(bytes.Buffer)
		_, _ = body.ReadFrom(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusConflict {
			return fmt.Errorf("submit %s: HTTP %d: %s", e.MessageID, resp.StatusCode, body.String())
		}
		// Duplicate deliveries are expected and safe: message_id is unique.
	}
	fmt.Printf("submitted %d distinct messages (%d duplicate deliveries ignored)\n", len(order), duplicates)

	// Wait for asynchronous processing to finish for every distinct message.
	details := make(map[string]models.MessageDetail, len(order))
	unresolved := []string{}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for len(details) < len(order) {
		select {
		case <-ctx.Done():
			unresolved = append(unresolved, pending(order, details)...)
			goto REPORT
		case <-ticker.C:
		}
		for _, id := range order {
			if _, done := details[id]; done {
				continue
			}
			detail, status, err := getDetail(ctx, client, apiURL, id)
			if err != nil {
				return err
			}
			if status == http.StatusNotFound {
				continue
			}
			// awaiting_approval is a durable terminal state for replay purposes:
			// unapproved high-value refunds must be reported as "human", never executed.
			if detail.Message.Status == models.StatusTerminal ||
				detail.Message.Status == models.StatusAwaitingApproval {
				details[id] = detail
			}
		}
	}
REPORT:
	unresolved = append(unresolved, pending(order, details)...)

	results := make([]resultEntry, 0, len(order))
	for _, id := range order {
		detail, ok := details[id]
		outcome := models.OutcomeHuman
		var orderID string
		var amount int64
		if ok {
			outcome = mapOutcome(detail)
			if outcome != models.OutcomeReply && detail.Message.IntentOrderID != nil {
				orderID = *detail.Message.IntentOrderID
			}
			if outcome == models.OutcomeRefund {
				amount = detail.Message.FinalAmountBDT
			}
		}
		results = append(results, resultEntry{
			MessageID: id, Outcome: outcome, OrderID: orderID, AmountBDT: amount,
		})
	}

	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("create output dir: %w", err)
	}
	data, err := json.MarshalIndent(results, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.WriteFile(outPath, data, 0o644); err != nil {
		return fmt.Errorf("write results: %w", err)
	}
	fmt.Printf("wrote %s (%d entries)\n", outPath, len(results))
	if len(unresolved) > 0 {
		sort.Strings(unresolved)
		fmt.Fprintf(os.Stderr, "WARNING: unresolved messages (reported as human, not success): %v\n", unresolved)
		return fmt.Errorf("%d unresolved messages", len(unresolved))
	}
	return nil
}

func getDetail(ctx context.Context, client *http.Client, apiURL, id string) (models.MessageDetail, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+"/messages/"+id, nil)
	if err != nil {
		return models.MessageDetail{}, 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return models.MessageDetail{}, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return models.MessageDetail{}, resp.StatusCode, nil
	}
	var detail models.MessageDetail
	if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
		return models.MessageDetail{}, resp.StatusCode, err
	}
	return detail, resp.StatusCode, nil
}

// mapOutcome converts internal states to the assessment's allowed output enum:
// refund | cancel_order | change_address | reply | human. Blocked actions,
// approval-gated actions, AI failures, and ambiguous shop states all map to
// "human" so nothing unsafe is reported as executed.
func mapOutcome(d models.MessageDetail) string {
	if d.Message.Outcome == nil {
		return models.OutcomeHuman
	}
	switch *d.Message.Outcome {
	case models.OutcomeRefund, models.OutcomeCancelOrder, models.OutcomeChangeAddress, models.OutcomeReply:
		return *d.Message.Outcome
	default:
		return models.OutcomeHuman
	}
}

func pending(order []string, done map[string]models.MessageDetail) []string {
	out := []string{}
	for _, id := range order {
		if _, ok := done[id]; !ok {
			out = append(out, id)
		}
	}
	return out
}
