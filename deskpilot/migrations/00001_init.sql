-- +goose Up
-- +goose StatementBegin
CREATE TABLE IF NOT EXISTS orders (
    order_id             TEXT PRIMARY KEY,
    customer_id          TEXT NOT NULL,
    paid_bdt             BIGINT NOT NULL CHECK (paid_bdt >= 0),
    initially_refunded_bdt BIGINT NOT NULL DEFAULT 0 CHECK (initially_refunded_bdt >= 0),
    status               TEXT NOT NULL CHECK (status IN ('processing', 'shipped', 'delivered', 'cancelled')),
    delivered_at         TIMESTAMPTZ,
    CHECK (initially_refunded_bdt <= paid_bdt)
);
CREATE INDEX IF NOT EXISTS idx_orders_customer ON orders (customer_id);

CREATE TABLE IF NOT EXISTS messages (
    id                   TEXT PRIMARY KEY,
    customer_id          TEXT NOT NULL,
    text                 TEXT NOT NULL,
    received_at          TIMESTAMPTZ NOT NULL,
    delivery_seq         BIGSERIAL NOT NULL UNIQUE,
    -- lifecycle: queued | running | awaiting_approval | terminal
    status               TEXT NOT NULL DEFAULT 'queued'
                         CHECK (status IN ('queued', 'running', 'awaiting_approval', 'terminal')),
    -- final result: refund | cancel_order | change_address | reply | human | failed
    outcome              TEXT,
    intent_action        TEXT,
    intent_order_id      TEXT,
    intent_amount_bdt    BIGINT,
    intent_flags         JSONB NOT NULL DEFAULT '{}'::jsonb,
    final_amount_bdt     BIGINT NOT NULL DEFAULT 0 CHECK (final_amount_bdt >= 0),
    review_reviewer      TEXT,
    review_reason        TEXT,
    error_code           TEXT,
    error_message        TEXT,
    attempt_count        INT NOT NULL DEFAULT 0,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    processed_at         TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_messages_status_order ON messages (status, received_at, delivery_seq);
CREATE INDEX IF NOT EXISTS idx_messages_customer_order ON messages (customer_id, received_at, delivery_seq);

CREATE TABLE IF NOT EXISTS ai_suggestions (
    id                   BIGSERIAL PRIMARY KEY,
    message_id           TEXT NOT NULL UNIQUE REFERENCES messages(id) ON DELETE CASCADE,
    action               TEXT,
    order_id             TEXT,
    amount_bdt           BIGINT,
    confidence           DOUBLE PRECISION,
    reason               TEXT,
    tokens               INT NOT NULL DEFAULT 0,
    raw_response         TEXT,
    validation_status    TEXT NOT NULL
                         CHECK (validation_status IN ('valid', 'invalid_json', 'invalid_action', 'invalid_amount', 'failed')),
    error_code           TEXT,
    error_message        TEXT,
    latency_ms           BIGINT NOT NULL DEFAULT 0,
    attempts             INT NOT NULL DEFAULT 0,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS policy_checks (
    id                   BIGSERIAL PRIMARY KEY,
    message_id           TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    rule_key             TEXT NOT NULL,
    passed               BOOLEAN NOT NULL,
    severity             TEXT NOT NULL CHECK (severity IN ('block', 'approval_required', 'review', 'info')),
    detail               TEXT NOT NULL,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (message_id, rule_key)
);
CREATE INDEX IF NOT EXISTS idx_policy_checks_message ON policy_checks (message_id);

-- One action intent per message. This does NOT forbid sequential partial refunds:
-- refunds on the same order come from distinct messages. A UNIQUE(order_id, action)
-- constraint would incorrectly forbid legitimate partial refunds.
CREATE TABLE IF NOT EXISTS actions (
    id                   BIGSERIAL PRIMARY KEY,
    message_id           TEXT NOT NULL UNIQUE REFERENCES messages(id) ON DELETE CASCADE,
    reference            TEXT NOT NULL UNIQUE,
    action               TEXT NOT NULL CHECK (action IN ('refund', 'cancel_order', 'change_address')),
    order_id             TEXT NOT NULL REFERENCES orders(order_id),
    amount_bdt           BIGINT NOT NULL DEFAULT 0 CHECK (amount_bdt >= 0),
    state                TEXT NOT NULL
                         CHECK (state IN ('pending', 'executing', 'unknown', 'succeeded', 'failed', 'needs_review')),
    state_reason         TEXT NOT NULL DEFAULT '',
    requested_by         TEXT NOT NULL DEFAULT 'auto',
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at          TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_actions_order_state ON actions (order_id, action, state);
CREATE INDEX IF NOT EXISTS idx_actions_state ON actions (state);

CREATE TABLE IF NOT EXISTS action_attempts (
    id                   BIGSERIAL PRIMARY KEY,
    action_id            BIGINT NOT NULL REFERENCES actions(id) ON DELETE CASCADE,
    attempt_no           INT NOT NULL,
    http_status          INT,
    request_payload      JSONB,
    response_body        TEXT,
    ledger_confirmed     BOOLEAN,
    error                TEXT,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (action_id, attempt_no)
);

CREATE TABLE IF NOT EXISTS audit_events (
    id                   BIGSERIAL PRIMARY KEY,
    message_id           TEXT REFERENCES messages(id) ON DELETE CASCADE,
    event_type           TEXT NOT NULL,
    detail               JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_audit_message ON audit_events (message_id, created_at);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS audit_events;
DROP TABLE IF EXISTS action_attempts;
DROP TABLE IF EXISTS actions;
DROP TABLE IF EXISTS policy_checks;
DROP TABLE IF EXISTS ai_suggestions;
DROP TABLE IF EXISTS messages;
DROP TABLE IF EXISTS orders;
-- +goose StatementEnd
