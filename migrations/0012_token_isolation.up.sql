-- Each one-off token has an account of its own, which owns its runs and data.
-- It points to the token account of the HCB organization. That one has the
-- limits, the suspension and the bill of all its tokens together.
ALTER TABLE accounts
    ADD COLUMN pool_id uuid REFERENCES accounts (id),
    ADD CONSTRAINT accounts_pool_only CHECK (pool_id IS NULL OR (pool_id <> id AND token_org_id IS NULL AND hcb_org_id IS NULL));
CREATE INDEX accounts_pool ON accounts (pool_id) WHERE pool_id IS NOT NULL;

-- What the runs of a limited key cost above its limit is not billed. An
-- "excess" entry takes it off the balance, and puts it back when the cost of a
-- run is corrected downwards.
ALTER TABLE ledger_entries DROP CONSTRAINT ledger_entries_kind_check;
ALTER TABLE ledger_entries ADD CONSTRAINT ledger_entries_kind_check
    CHECK (kind IN ('usage', 'adjustment', 'excess', 'payment', 'payment_reversal', 'credit', 'charge'));
CREATE INDEX ledger_run ON ledger_entries (run_id) WHERE run_id IS NOT NULL;

-- Whether HCB lets the connection's user move money out of the organization. A
-- service user can be in organizations that it cannot pay from.
ALTER TABLE hcb_connection_orgs ADD COLUMN can_pay boolean NOT NULL DEFAULT true;
