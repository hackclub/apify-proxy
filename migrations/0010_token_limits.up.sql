ALTER TABLE api_keys
    -- The most that all runs of this key may cost together, ever. NULL means
    -- that only the limits of the account apply.
    ADD COLUMN max_spend_micros bigint CHECK (max_spend_micros > 0),
    -- The most that one run of this key may cost, within the account's limit.
    ADD COLUMN run_max_micros   bigint CHECK (run_max_micros > 0),
    ADD COLUMN expires_at       timestamptz;
-- A limited key sums the cost of its runs at every start.
CREATE INDEX runs_key ON runs (api_key_id);

-- One-off tokens of an HCB organization share one account, apart from the
-- accounts that an operator makes. So a token can neither read the data nor use
-- the private Actors of those.
ALTER TABLE accounts ADD COLUMN token_org_id text UNIQUE;
