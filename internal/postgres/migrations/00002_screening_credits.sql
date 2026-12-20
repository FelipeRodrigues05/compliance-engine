-- +goose Up

-- A split payment: one payer, several recipients. The screening keeps the total and the
-- payer; each recipient and what it receives is a row here (credit_* stay NULL).
CREATE TABLE screening_credits (
    screening_id UUID           NOT NULL REFERENCES screenings (id) ON DELETE CASCADE,
    account_id   BIGINT         NOT NULL,
    user_id      BIGINT         NOT NULL,
    amount       NUMERIC(19, 2) NOT NULL CHECK (amount > 0),
    PRIMARY KEY (screening_id, account_id)
);

-- A pre-approval of a split payment matches only the same recipients and amounts:
-- "accountId=amount" pairs sorted by account and joined by ';'. NULL for a single credit.
ALTER TABLE pre_approvals ADD COLUMN credits_fingerprint TEXT;

-- +goose Down
ALTER TABLE pre_approvals DROP COLUMN credits_fingerprint;
DROP TABLE screening_credits;
