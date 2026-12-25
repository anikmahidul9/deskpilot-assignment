
# DeskPilot — Customer Support API with an AI Assistant

DeskPilot accepts customer messages asynchronously, asks an untrusted AI simulator for an advisory decision, evaluates authoritative business policy **independently of the AI**, and executes approved shop actions exactly once against a failure-prone shop simulator with ledger reconciliation.

The implementation lives in `deskpilot/`; the supplied `DeskPilot_Starter_Kit/simulator.go` and `inbox.json` are **unmodified** and used as-is.

## Architecture

```
POST /messages ──▶ PostgreSQL (messages, orders, ai_suggestions, policy_checks,
                       │       actions, action_attempts, audit_events)
                       │  ClaimNextJob: per-customer chronological order,
                       │  FOR UPDATE OF m SKIP LOCKED
                       ▼
              Worker pool (max 5 jobs / max 5 AI calls)
                       │
        ┌──────────────┴─────────────────────────────┐
        ▼                                            ▼
 AI simulator (/v1/decide)                  Deterministic policy engine
 advisory only; strict validation           owns all authorisation decisions
        └──────────────┬─────────────────────────────┘
                       ▼
       Persist action intent (state=pending, locked policy re-check)
                       ▼
       state=executing (committed BEFORE HTTP call)
                       ▼
       Shop simulator (/v1/execute) ──▶ Ledger (/v1/ledger?reference=...)
                       │                  reconcile EVERY response
                       ▼
       succeeded | failed | unknown | needs_review
```

- **AI is advisory.** `internal/policy` performs its own deterministic intent parsing and validates every rule against the authoritative `orders` table and the live `actions` table. AI `order_id`, `amount_bdt`, `confidence`, and `reason` never authorise an action.
- **Intent before I/O.** An `actions` row with a stable unique `reference` is committed *before* the external `/v1/execute` call. The state transition `pending → executing` claims the single permitted external call.
- **No blind retries.** A 504 (or client timeout) never triggers a second `/v1/execute`; the authoritative ledger decides whether the action happened. Unresolved ambiguity is `unknown`, mapped to `human` in `results.json`.

## Quick start

### Docker Compose (recommended)

Run from the **workspace root** (the compose file uses `..` as build context so `inbox.json` is available to the API image and `simulator.go` is mounted read-only):

```bash
docker compose -f deskpilot/docker-compose.yml up --build
```

This starts PostgreSQL 16.3 (`:5432`), the unmodified simulator (`:9090`), and the API (`:8080`). Migrations and authoritative order seeding run automatically at startup. To start a fresh run, recreate the database:

```bash
docker compose -f deskpilot/docker-compose.yml down -v
docker compose -f deskpilot/docker-compose.yml up --build
```

### Running locally

```bash
cd deskpilot
# Requires PostgreSQL with database deskpilot and the simulator on :9090
go run ./cmd/api
# In another terminal:
go run ./cmd/replay
```

### Configuration

| Variable | Default | Purpose |
| --- | --- | --- |
| `DATABASE_URL` | `postgres://deskpilot:deskpilot@127.0.0.1:5432/deskpilot?sslmode=disable` | PostgreSQL connection |
| `API_ADDR` | `:8080` | Gin HTTP listener |
| `AI_BASE_URL` | `http://127.0.0.1:9090` | AI decision endpoint base |
| `SHOP_BASE_URL` | `http://127.0.0.1:9090` | Shop execute/ledger endpoint base |
| `AI_TIMEOUT` | `3s` | Per-request AI HTTP timeout |
| `SHOP_TIMEOUT` | `4s` | Shop execute timeout |
| `LEDGER_TIMEOUT` | `3s` | Per-ledger-query timeout |
| `AI_MAX_CONCURRENCY` | `5` | Worker count and AI semaphore (1..5 hard cap) |
| `AI_MAX_RETRIES` | `2` | Bounded retries for AI 429/503 and transport errors (0..5) |
| `POLICY_NOW` | `2026-12-20T10:10:00` | Fixed evaluation clock from `inbox.json` |
| `INBOX_PATH` | `../DeskPilot_Starter_Kit/inbox.json` | Authoritative order seed (and replay default) |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |

See `.env.example` for a copyable template. Migrations can also be run directly with the goose CLI:

```bash
cd deskpilot
goose -dir migrations postgres "$DATABASE_URL" up
```

## HTTP API

| Method & path | Behaviour |
| --- | --- |
| `GET /healthz` | `200 {"status":"ok"}` when PostgreSQL responds; `503` otherwise |
| `POST /messages` | Validates and persists a message; `202 {"message_id":"...","status":"queued"}`. Duplicate `message_id` → `409`. Never waits for AI execution |
| `GET /messages?status=&page=1&limit=20` | Chronological list (`received_at`, `delivery_seq`), status filter (`queued`, `running`, `awaiting_approval`, `terminal`), `page >= 1`, `1 <= limit <= 100`; returns `{data, pagination}` |
| `GET /messages/:id` | Full audit view: message, `ai_suggestion`, `policy_checks`, `actions`, `action_attempts`, `audit_events` |
| `POST /messages/:id/approve` | `{"reviewer":"...","reason":"..."}` — revalidates **all** hard rules and current refund state before executing a high-value/refund-gated case; returns the updated audit view or `409` on policy conflict |
| `POST /messages/:id/reject` | `{"reviewer":"...","reason":"..."}` — records a human rejection without creating or executing any action |
| `GET /ai/stats` | Operational metrics plus explicit `definitions` with denominators |

Error responses use a consistent envelope:

```json
{"error": {"code": "policy_conflict", "message": "..."}}
```

Example submission:

```bash
curl -s -X POST http://127.0.0.1:8080/messages \
  -H 'Content-Type: application/json' \
  -d '{"message_id":"M-001","customer_id":"C-001","received_at":"2026-12-20T10:00:04","text":"Hi, the kettle from DP-1007 arrived broken. I would like a full refund please."}'
```

## Replay CLI and `results/results.json`

```bash
cd deskpilot
go run ./cmd/replay
# optional flags: -inbox ../DeskPilot_Starter_Kit/inbox.json
#                -api http://127.0.0.1:8080
#                -out results/results.json
#                -timeout 3m -poll 300ms
```

The CLI submits every entry in `inbox.json` in order (ignoring duplicate `message_id` deliveries, which the API rejects with `409`), polls `GET /messages/:id` until each distinct message reaches a final state, and writes:

```json
[
  {"message_id": "M-001", "outcome": "refund", "order_id": "DP-1007", "amount_bdt": 1850}
]
```

**Outcome enum:** only `refund`, `cancel_order`, `change_address`, `reply`, `human`.

**Blocked → human mapping:** policy blocks, unclear/negated/hypothetical/injection requests, high-value refunds parked in `awaiting_approval`, AI validation failures that degrade to review, shop failures, and unresolved `unknown` / `needs_review` action intents are all reported as `human`. An ambiguous 504 that the ledger cannot confirm is *never* reported as a successful action. Non-actionable messages (questions, thanks, greetings, withdrawals) are `reply`. `order_id` is populated only for unambiguously identified orders (never for `reply`); `amount_bdt` is populated only for executed refunds.

Because the simulator's failure injection is random, exact `results.json` values vary between runs; the committed `results/results.json` is a genuine output of one full run.

## Metrics (`GET /ai/stats`)

| Metric | Definition / denominator |
| --- | --- |
| `total_messages`, `processed_messages` | All submitted messages; those in `terminal` |
| `accepted_suggestions` | Valid AI suggestions whose action equals the final outcome / messages with a valid suggestion |
| `blocked_suggestions` | Valid AI suggestions whose outcome differed / messages with a valid suggestion |
| `accepted_actions` | Action intents in `succeeded` / all persisted action intents |
| `messages_sent_for_human_review` | Messages with outcome `human` or status `awaiting_approval` / all messages |
| `ai_failure_rate` | Final AI suggestion `validation_status != valid` / messages with a suggestion record |
| `average_ai_response_time_ms` | Sum of latency across all AI HTTP attempts / total AI HTTP attempts |
| `total_token_usage` | Sum of `tokens` in successfully validated AI responses |
| `ai_override_rate` **(custom degradation)** | Valid AI suggestions where the executed action/amount differed or no shop action was executed / messages with a valid suggestion |
| `unresolved_ambiguous_actions` **(custom degradation)** | Actions left in `unknown` / `needs_review` after ambiguous shop timeouts / all persisted action intents |
| `deterministic_fallback_actions` **(custom degradation)** | Actions executed by the deterministic engine after AI validation failed / all executed shop actions |

All definitions are also returned in the `definitions` object of `/ai/stats`.

## Tests

```bash
cd deskpilot
go test ./...
go test -race ./...
```

Unit tests cover the policy engine (18 rule cases + a full 58-message intent expectation table), AI client (success, timeout, cancellation, 429/503 bounded retries with backoff, strict JSON/semantic validation, concurrency cap), shop executor (success, 504 with/without ledger entry, false-200-without-execution, duplicate prevention, reconciliation), and HTTP handlers via `httptest`.

PostgreSQL transaction tests (row locking, approval revalidation, concurrent refund caps, restart recovery) run when a disposable database is supplied:

```bash
TEST_DATABASE_URL='postgres://deskpilot:deskpilot@127.0.0.1:5432/deskpilot_test?sslmode=disable' \
  go test -race ./internal/repository -v
```

### Verification on this machine

Run on Go 1.27.1 with Docker Compose PostgreSQL 16.3 and the unmodified simulator:

- `go test ./...` — all packages pass.
- `go test -race ./...` — all packages pass with the race detector.
- `TEST_DATABASE_URL=... go test -race ./internal/repository` — 3/3 PostgreSQL integration tests pass.
- Full `go run ./cmd/replay` against the live API + simulator: 58 distinct messages submitted (5 duplicate deliveries ignored), `results/results.json` written with 58 entries; stats reported 58 total messages, 20 succeeded actions, 4 unresolved ambiguous 504s, `ai_failure_rate ≈ 0.132`, `ai_override_rate ≈ 0.531`.
- Safety invariant checked against the live simulator ledger: 24 persisted action attempts for 24 action intents (20 `succeeded`, 4 `unknown`), 20 ledger entries with 20 distinct references — no duplicate or blind execution.

## Layout

```
deskpilot/
├── cmd/api/main.go             # startup, migration, recovery, graceful shutdown
├── cmd/replay/main.go          # inbox replay + results.json generator
├── migrations/00001_init.sql   # authoritative schema (embedded via embed.go)
├── internal/config             # environment configuration & fixed clock
├── internal/models             # domain types, enums, inbox JSON structs
├── internal/policy             # independent intent parser + rule engine
├── internal/repository         # pgx/v5 persistence, goose migrations, stats
├── internal/ai                 # strict AI client with retries & concurrency cap
├── internal/shop               # executor + ledger reconciliation
├── internal/service            # orchestration, approval/reject, reconciliation
├── internal/worker             # DB-backed worker pool + ledger reconcile loop
├── internal/handler            # Gin routes & JSON error envelope
└── results/results.json        # generated replay output
```

See `DECISIONS.md` for design trade-offs, `AI_WORKFLOW.md` for the end-to-end decision pipeline, and `CLAUDE.md` for contributor/assistant guidance.
