-- Paybill consumer schema. Safe to run more than once.
-- Money is always BIGINT cents (KES 1,500.00 = 150000). Never FLOAT.

CREATE TABLE IF NOT EXISTS orders (
    id                      bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    reference               text   NOT NULL UNIQUE
                            CHECK (reference <> '' AND reference = upper(btrim(reference))),
    amount_expected_cents   bigint NOT NULL CHECK (amount_expected_cents > 0),
    amount_paid_cents       bigint NOT NULL DEFAULT 0 CHECK (amount_paid_cents >= 0),
    status                  text   NOT NULL DEFAULT 'PENDING'
                            CHECK (status IN ('PENDING', 'PARTIAL', 'PAID')),
    created_at              timestamptz NOT NULL DEFAULT now(),
    updated_at              timestamptz NOT NULL DEFAULT now(),
    paid_at                 timestamptz
);

-- Every callback exactly as it arrived, valid or not, written BEFORE any parsing.
-- A malformed callback is still real money: it must never disappear.
CREATE TABLE IF NOT EXISTS webhook_events (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source          text NOT NULL,                 -- e.g. daraja_confirmation, generic
    remote_addr     text,
    raw_body        text NOT NULL,                 -- text, not jsonb: invalid JSON must still be stored
    parse_error     text,                          -- NULL when it became a payment job
    tx_id           text,                          -- filled in when parsing succeeded
    received_at     timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS payment_jobs (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tx_id           text   NOT NULL UNIQUE,        -- provider receipt code: the idempotency key
    account_ref     text   NOT NULL,               -- normalised (trimmed, upper-case)
    amount_cents    bigint NOT NULL CHECK (amount_cents > 0),
    msisdn          text,                          -- may be masked or hashed by the provider
    payer_name      text,
    paid_at         timestamptz,                   -- provider's transaction time
    source          text   NOT NULL,
    status          text   NOT NULL DEFAULT 'pending'
                    CHECK (status IN ('pending', 'done', 'unmatched', 'failed')),
    attempts        int    NOT NULL DEFAULT 0,
    last_error      text,
    order_id        bigint REFERENCES orders,
    raw_payload     jsonb  NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    processed_at    timestamptz
);

-- The queue index stays tiny forever: only pending rows are in it.
CREATE INDEX IF NOT EXISTS ix_payment_jobs_pending
    ON payment_jobs (created_at) WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS ix_payment_jobs_order ON payment_jobs (order_id);

-- Side effects (alerts, receipts) are queued in the same transaction as the payment and sent later,
-- so a slow SMS or webhook can never delay or roll back a payment.
CREATE TABLE IF NOT EXISTS receipt_outbox (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    payment_job_id  bigint NOT NULL REFERENCES payment_jobs,
    kind            text   NOT NULL,               -- unmatched_alert, overpayment_alert, receipt
    payload         jsonb  NOT NULL,
    status          text   NOT NULL DEFAULT 'pending'
                    CHECK (status IN ('pending', 'sent', 'failed', 'skipped')),
    attempts        int    NOT NULL DEFAULT 0,
    last_error      text,
    created_at      timestamptz NOT NULL DEFAULT now(),
    sent_at         timestamptz
);
CREATE INDEX IF NOT EXISTS ix_outbox_pending ON receipt_outbox (created_at) WHERE status = 'pending';
