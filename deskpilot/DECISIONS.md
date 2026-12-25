# Design Decisions & Trade-offs

This document records the material engineering choices behind DeskPilot and why they were made. Nothing here assumes the AI is trustworthy or the shop is reliable.

## 1. AI is advisory; policy is independent and deterministic

**Decision:** `internal/ai` validates the simulator response strictly and stores it for audit and stats, but `internal/policy.ParseIntent` + `Evaluate` derive the authoritative intent and authorisation from the customer text, authoritative `orders`, and live `actions`. AI `confidence`, `action`, `order_id`, `amount_bdt`, and `reason` are never used to authorise a shop call.

**Why:** The simulator injects 7% random wrong actions, 6% malformed JSON, 7% 503s, 4% 25-second hangs, and 5-slot 429s. High AI confidence is not evidence of ownership or refund eligibility. Deterministic parsing also makes the 58-message dataset auditable via `TestFullInboxIntent`.

**Trade-off:** The parser is tuned to the supplied English/Bengali phrasing, not an arbitrary natural-language model. On genuinely ambiguous phrasing it deliberately returns `human_review` instead of guessing.

## 2. Degrade on AI failure instead of stopping

**Decision:** When the AI response fails validation (timeout, 429/503 exhaustion, malformed/invalid JSON or amounts), the service records `validation_status != valid`, emits `ai_fallback_deterministic`, tags `intent_flags.ai_failed`, and continues with the deterministic policy engine. The only exception is context cancellation during shutdown, which aborts processing so the job can be recovered.

**Why:** The AI is an assistant, not a hard dependency. A 6% malformed-response rate should not turn obviously valid, low-risk requests into `human` tickets, while still never allowing a failed AI response to *create* an action on its own.

**Trade-off:** A deterministic fallback can execute an action when the AI was merely confused; every such action still passes the exact same hard policy rules and is measurable via `deterministic_fallback_actions`.

## 3. Fixed policy clock and authoritative order catalog

**Decision:** `POLICY_NOW` defaults to `2026-12-20T10:10:00` from `inbox.json`, and `SeedOrders` imports authoritative orders with `ON CONFLICT (order_id) DO NOTHING`. Live refund totals are computed from the `actions` table, not by overwriting `initially_refunded_bdt`.

**Why:** The dataset's 14-day refund window is relative to a fixed `now`; using wall-clock time would break reproducibility. `ON CONFLICT DO NOTHING` ensures restarts never reset refund state or tamper with authoritative orders.

**Trade-off:** A real deployment would use wall-clock time and a payment service's authoritative refund ledger. `POLICY_NOW` is configurable so that change is one environment variable.

## 4. Per-customer chronological processing with withdrawal lookahead

**Decision:** `ClaimNextJob` selects the oldest `queued` message whose customer has no earlier non-terminal message, locks it with `FOR UPDATE OF m SKIP LOCKED`, and marks it `running`. Workers claim under a short mutex so claims are strictly serialised while up to 5 jobs process concurrently. Before processing a request, `FindWithdrawalAfter` checks later messages from the same customer for a withdrawal of the same order.

**Why:** Multiple concurrent workers must not reorder a customer's messages — for example, executing an earlier refund request that a later message withdrew, or cancelling an order after a later address change. Processing all inbox entries before final execution makes lookahead feasible.

**Trade-off (documented assumption):** Lookahead assumes all relevant customer messages have already been ingested (true for the inbox replay). In a live stream where a withdrawal arrives *after* an earlier message is already executing, lookahead cannot prevent that earlier execution. Additionally, a message parked in `awaiting_approval` is non-terminal and therefore blocks later same-customer messages until a human approves or rejects it — a deliberate conservative choice.

## 5. Intent persisted before external I/O; explicit action state machine

**Decision:** `CreateActionIntent` runs a PostgreSQL transaction that locks the order row (`LockOrderAndRemaining`), calls `policy.CheckExecution`, re-checks the approval gate, and inserts `actions` in `pending` with a stable unique `reference = message_id + "-" + action`. `Executor.Execute` then transitions `pending → executing` (committed) *before* calling `/v1/execute`. States are `pending`, `executing`, `unknown`, `succeeded`, `failed`, `needs_review`.

**Why:** If the process crashes after the shop executes, the committed intent and state still exist. `pending` means no HTTP call was made, so it may be resumed; `executing` means an HTTP call may have reached the shop, so on startup `RecoverInFlight` converts `executing → unknown` (never blindly re-executed) and `messages.running → queued`.

**Trade-off:** A crash between the `executing` commit and the HTTP call produces a false `unknown`, resolved by checking the ledger (which will have no entry). That is safe and preferable to executing twice.

## 6. Reconcile every execute response against the ledger; never blind retry

**Decision:** Regardless of the `/v1/execute` status code, the executor queries `GET /v1/ledger?reference=...` (up to 3 checks with a short wait) and requires a matching `(reference, action, order_id, amount_bdt)` entry before marking `succeeded`. An HTTP 504 or transport error with no ledger entry yields `unknown` and exactly one `action_attempts` row. `Pending`/`unknown`/`needs_review` actions are periodically reconciled by `ReconcileLoop` and on demand via `Service.ReconcileUnknown`, which only calls the ledger, never execute.

**Why:** The simulator loses its 504 response on ~12% of requests *after* writing the ledger entry, and returns 504 on ~8% of requests *without* executing. A blind retry would double-charge or double-refund those 12%; trusting a 200 response alone would miss non-execution.

**Trade-off:** Every successful action pays 3 ledger HTTP round trips in the common case (first check succeeds immediately, so normally just 1). Ledger outage leaves actions in `unknown` → `human`, degrading availability rather than safety.

## 7. No `UNIQUE(order_id, action)`; row-locked refund budget

**Decision:** The schema has `UNIQUE(message_id)` and `UNIQUE(reference)` on `actions`, deliberately **no** `UNIQUE(order_id, action)`. `LockOrderAndRemaining` sums `pending`, `executing`, `unknown`, and `succeeded` refunds under `SELECT ... FOR UPDATE` on the order row and enforces `amount <= paid - initially_refunded - already_reserved`. Non-refund actions check `HasActiveNonRefundAction` under the same lock.

**Why:** A customer may legitimately receive two partial refunds on the same order from two distinct messages. A `UNIQUE(order_id, action)` constraint would forbid that. Concurrent refunds must never collectively exceed the paid amount, which requires row-level serialisation rather than application-level checks.

**Trade-off:** Concurrent refund attempts on the same order serialise on the order row. `unknown` refunds reserve budget conservatively until ledger reconciliation proves they did not execute.

## 8. Human approval cannot bypass hard rules

**Decision:** A single-refund `amount >= 5000` BDT is parked in `awaiting_approval` with deterministic intent fields stored for audit and replay. `POST /messages/:id/approve` re-runs `policy.Evaluate` and then `CreateActionIntent` with `Approved: true`; `CreateActionIntent` still enforces ownership, delivered-only, 14-day window, remaining refund budget, duplicate non-refund actions, and withdrawal lookahead inside the locked transaction. Rejection creates no action intent.

**Why:** Approval satisfies only the discretionary high-value threshold; it must never grant permission to refund someone else's order or exceed the paid amount.

**Trade-off:** We interpret "above 5000 BDT" in the supplied policy text strictly as `>= 5000` (M-039 is 5000 BDT and is gated). This is the safer interpretation and is explicit in `policy.HighValueThreshold` and `policy_checks.detail`.

## 9. Bounded AI calls and graceful shutdown

**Decision:** `ai.HTTPClient` uses a channel semaphore of capacity `AI_MAX_CONCURRENCY` (hard-capped at 5, matching worker count), `AI_TIMEOUT` (3s default), and `AI_MAX_RETRIES` (2) with exponential backoff plus jitter only for 429/503 and transport errors. All waits and HTTP calls honour `context.Context`. `worker.Pool.Stop` stops claiming new jobs and drains gracefully; DB-backed jobs remain recoverable.

**Why:** The simulator enforces 5 concurrent `/v1/decide` slots and injects 25-second hangs. Bounding concurrency and retries prevents slot starvation and runaway latency while remaining responsive to shutdown signals.

**Trade-off:** A 25-second hang consumes one AI slot for up to 3s before timing out. No retries are performed for malformed JSON or invalid actions — those are deterministic response defects, not transient failures.

## 10. Replay outcome mapping

**Decision:** `cmd/replay` emits only `refund | cancel_order | change_address | reply | human`. Every blocked, review-gated, approval-parked, AI-failed-to-review, failed, or `unknown` case maps to `human`. `order_id` is emitted only when the deterministic intent unambiguously identified an order (never for `reply`), and `amount_bdt` only for an executed refund.

**Why:** The assessment requires no invented order information and no false claims of execution. Mapping all uncertain or blocked paths to `human` lets a human operator triage them from the audit detail at `GET /messages/:id`.

**Trade-off:** Messages parked in `awaiting_approval` are reported as `human` (not executed); a subsequent human approval via `POST /messages/:id/approve` will execute the action, so replay output reflects the state at replay time.

## 11. Packaging and migrations

**Decision:** Goose SQL is embedded via `migrations/embed.go` (`//go:embed *.sql`) and applied automatically at startup with `goose.SetBaseFS`. Docker build context is the **workspace root** so `DeskPilot_Starter_Kit/inbox.json` is baked into the API image while `simulator.go` is mounted read-only in the simulator container (`-addr 0.0.0.0:9090` so it is reachable from the `api` container).

**Why:** The starter kit stays untouched, the API image is self-contained for order seeding, and `goose` works both automatically and via CLI.

**Trade-off:** Running `docker compose` from inside `deskpilot/` would break the relative `../DeskPilot_Starter_Kit` mount and build context; the README specifies running from the workspace root.
