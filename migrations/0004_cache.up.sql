-- Which run answers which request. The key is a SHA-256 over the Actor, the
-- options and the input. The input itself is never stored.
CREATE TABLE cache_entries (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    key        bytea NOT NULL CHECK (length(key) = 32),
    run_id     uuid NOT NULL REFERENCES runs (id),
    -- pending: the run is in flight, or its result has not been checked yet.
    state      text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'ready', 'dead')),
    created_at timestamptz NOT NULL DEFAULT now()
);
-- One run in flight per key, across every server process.
CREATE UNIQUE INDEX cache_entries_pending ON cache_entries (key) WHERE state = 'pending';
CREATE INDEX cache_entries_key ON cache_entries (key) WHERE state <> 'dead';
CREATE INDEX cache_entries_run ON cache_entries (run_id);
CREATE INDEX runs_dataset ON runs (dataset_id);
CREATE INDEX runs_store ON runs (store_id);

-- One row per request answered from the cache. Savings are the cost of run_id.
CREATE TABLE cache_events (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id uuid NOT NULL REFERENCES accounts (id),
    api_key_id uuid REFERENCES api_keys (id),
    run_id     uuid NOT NULL REFERENCES runs (id),
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX cache_events_account ON cache_events (account_id, created_at);
