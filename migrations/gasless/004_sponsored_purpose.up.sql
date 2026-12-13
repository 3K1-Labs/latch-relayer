-- purpose: which sponsorship budget a sponsored submission draws on.
-- setup:       a new wallet's setup; capped per wallet over its lifetime.
-- rule_change: an owner's rule change; capped per wallet over a rolling 24h.
-- Existing rows predate rule-change sponsorship, so they are all setup.
ALTER TABLE sponsored_transactions
    ADD COLUMN IF NOT EXISTS purpose TEXT NOT NULL DEFAULT 'setup'
        CHECK (purpose IN ('setup', 'rule_change'));

-- Rule-change cap: a wallet's rule changes over the last 24 hours.
CREATE INDEX IF NOT EXISTS sponsored_transactions_wallet_purpose_idx
    ON sponsored_transactions (wallet, purpose, created_at) WHERE status <> 'rejected';
