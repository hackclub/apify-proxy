ALTER TABLE runs
    -- The most the run may still cost. It counts against the monthly limit
    -- until the real cost is known.
    ADD COLUMN reserved_micros bigint NOT NULL DEFAULT 0 CHECK (reserved_micros >= 0),
    -- The last known cost, equal to the sum of the run's ledger entries.
    ADD COLUMN cost_micros     bigint CHECK (cost_micros >= 0),
    -- The month that the run counts against.
    ADD COLUMN counted_at      timestamptz NOT NULL DEFAULT now(),
    -- When the run last started again. Its cost is final only some time later.
    ADD COLUMN reopened_at     timestamptz,
    -- When to read the run upstream again. NULL once its cost is final.
    ADD COLUMN check_at        timestamptz,
    -- Why an operator has to look at the run.
    ADD COLUMN problem         text NOT NULL DEFAULT '';
CREATE INDEX runs_check ON runs (check_at) WHERE check_at IS NOT NULL;
CREATE INDEX runs_counted ON runs (account_id, counted_at);
CREATE INDEX runs_parent ON runs (parent_run_id);
UPDATE runs SET check_at = now() WHERE apify_run_id IS NOT NULL;

-- What each account owes. The balance is the sum of its entries.
CREATE TABLE ledger_entries (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id    uuid NOT NULL REFERENCES accounts (id),
    kind          text NOT NULL CHECK (kind IN ('usage', 'adjustment', 'payment', 'payment_reversal', 'credit', 'charge')),
    amount_micros bigint NOT NULL,
    run_id        uuid REFERENCES runs (id),
    note          text NOT NULL DEFAULT '',
    created_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ledger_account ON ledger_entries (account_id, id);

CREATE FUNCTION forbid_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END $$;
CREATE TRIGGER ledger_entries_immutable BEFORE UPDATE OR DELETE ON ledger_entries
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER ledger_entries_no_truncate BEFORE TRUNCATE ON ledger_entries
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();

-- Runs in the shared Apify account that no account started through the proxy.
CREATE TABLE unattributed_runs (
    apify_run_id  text PRIMARY KEY,
    actor_id      text NOT NULL,
    parent_run_id text NOT NULL DEFAULT '',
    started_at    timestamptz,
    cost_micros   bigint,
    seen_at       timestamptz NOT NULL DEFAULT now(),
    resolved_at   timestamptz,
    resolution    text NOT NULL DEFAULT '' CHECK (resolution IN ('', 'assigned', 'dismissed'))
);

-- Upstream runs that started before this moment have been looked at.
CREATE TABLE reconcile_cursor (
    only_row      boolean PRIMARY KEY DEFAULT true CHECK (only_row),
    covered_until timestamptz NOT NULL
);
INSERT INTO reconcile_cursor (covered_until) VALUES (now());
