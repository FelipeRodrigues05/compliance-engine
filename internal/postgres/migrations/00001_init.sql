-- +goose Up

-- Projections of the bank's data, fed by its events (user.created, account.opened,
-- account.balance-changed). The compliance engine never reads the bank's database.
CREATE TABLE users (
    id         BIGINT      PRIMARY KEY,
    created_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE accounts (
    id        BIGINT         PRIMARY KEY,
    user_id   BIGINT         NOT NULL,
    opened_at TIMESTAMPTZ    NOT NULL,
    balance   NUMERIC(19, 2) NOT NULL DEFAULT 0,
    -- The bank's optimistic-lock version of the account: events can arrive out of
    -- order, and only a newer version may overwrite the balance.
    version   BIGINT         NOT NULL DEFAULT -1
);
CREATE INDEX ix_accounts_user ON accounts (user_id);

-- Executed balance changes: the user's real transaction history.
CREATE TABLE account_movements (
    event_id       UUID           PRIMARY KEY,
    account_id     BIGINT         NOT NULL,
    user_id        BIGINT         NOT NULL,
    amount         NUMERIC(19, 2) NOT NULL, -- signed: negative leaves the account
    balance_after  NUMERIC(19, 2) NOT NULL,
    transaction_id BIGINT,
    occurred_at    TIMESTAMPTZ    NOT NULL
);
CREATE INDEX ix_account_movements_user_time ON account_movements (user_id, occurred_at);

CREATE TABLE kyc_records (
    id               BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id          BIGINT      NOT NULL UNIQUE,
    status           VARCHAR(20) NOT NULL CHECK (status IN ('PENDING', 'APPROVED', 'REJECTED')),
    document_type    VARCHAR(10) NOT NULL CHECK (document_type IN ('CPF', 'CNPJ')),
    submitted_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    reviewed_at      TIMESTAMPTZ,
    rejection_reason VARCHAR(500)
);

CREATE TABLE aml_flags (
    id                BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id        BIGINT         NOT NULL,
    user_id           BIGINT         NOT NULL,
    transaction_id    BIGINT,
    -- The balance event that raised the flag: one flag per movement.
    movement_event_id UUID           UNIQUE,
    reason            VARCHAR(500)   NOT NULL,
    amount            NUMERIC(19, 2) NOT NULL,
    status            VARCHAR(20)    NOT NULL CHECK (status IN ('PENDING_REVIEW', 'CLEARED', 'REPORTED')),
    created_at        TIMESTAMPTZ    NOT NULL DEFAULT now(),
    reviewed_at       TIMESTAMPTZ,
    reviewed_by       VARCHAR(255)
);
CREATE INDEX ix_aml_flags_status ON aml_flags (status, created_at);
CREATE INDEX ix_aml_flags_user ON aml_flags (user_id, status);

-- One row per screening request from the bank; the id is the request's eventId, so a
-- redelivered request gets the stored answer instead of a second decision.
CREATE TABLE screenings (
    id                UUID           PRIMARY KEY,
    correlation_id    VARCHAR(255),
    debit_account_id  BIGINT,
    debit_user_id     BIGINT,
    credit_account_id BIGINT,
    credit_user_id    BIGINT,
    amount            NUMERIC(19, 2) NOT NULL,
    score             INT            NOT NULL CHECK (score BETWEEN 0 AND 100),
    decision          VARCHAR(20)    NOT NULL CHECK (decision IN ('APPROVED', 'REVIEW', 'REJECTED')),
    reasons           JSONB          NOT NULL,
    -- Only for decision = REVIEW: the analyst's case.
    review_status     VARCHAR(20)    CHECK (review_status IN ('PENDING', 'APPROVED', 'REJECTED')),
    reviewed_at       TIMESTAMPTZ,
    reviewed_by       VARCHAR(255),
    review_note       VARCHAR(500),
    created_at        TIMESTAMPTZ    NOT NULL DEFAULT now(),
    CHECK ((decision = 'REVIEW') = (review_status IS NOT NULL))
);
-- Velocity and daily-volume rules read the payer's approved screenings.
CREATE INDEX ix_screenings_debit_user_approved ON screenings (debit_user_id, created_at)
    WHERE decision = 'APPROVED';
CREATE INDEX ix_screenings_review_pending ON screenings (created_at)
    WHERE review_status = 'PENDING';

-- An analyst's approval of a held movement: the same movement, retried by the customer
-- before it expires, is approved once.
CREATE TABLE pre_approvals (
    screening_id      UUID           PRIMARY KEY REFERENCES screenings (id),
    debit_account_id  BIGINT,
    credit_account_id BIGINT,
    amount            NUMERIC(19, 2) NOT NULL,
    expires_at        TIMESTAMPTZ    NOT NULL,
    consumed_at       TIMESTAMPTZ,
    consumed_by       UUID           REFERENCES screenings (id)
);
CREATE INDEX ix_pre_approvals_open ON pre_approvals (debit_account_id, credit_account_id, amount)
    WHERE consumed_at IS NULL;

-- Transactional outbox and idempotent consumers, same design as the bank's.
CREATE TABLE outbox_events (
    id           UUID          PRIMARY KEY,
    exchange     VARCHAR(255)  NOT NULL,
    routing_key  VARCHAR(255)  NOT NULL,
    event_type   VARCHAR(100)  NOT NULL,
    payload      JSONB         NOT NULL,
    created_at   TIMESTAMPTZ   NOT NULL DEFAULT now(),
    published_at TIMESTAMPTZ,
    attempts     INT           NOT NULL DEFAULT 0,
    last_error   VARCHAR(1000)
);
CREATE INDEX ix_outbox_events_unpublished ON outbox_events (created_at) WHERE published_at IS NULL;

CREATE TABLE processed_events (
    consumer     VARCHAR(100) NOT NULL,
    event_id     UUID         NOT NULL,
    processed_at TIMESTAMPTZ  NOT NULL DEFAULT now(),
    PRIMARY KEY (consumer, event_id)
);
CREATE INDEX ix_processed_events_processed_at ON processed_events (processed_at);

-- +goose Down
DROP TABLE processed_events;
DROP TABLE outbox_events;
DROP TABLE pre_approvals;
DROP TABLE screenings;
DROP TABLE aml_flags;
DROP TABLE kyc_records;
DROP TABLE account_movements;
DROP TABLE accounts;
DROP TABLE users;
