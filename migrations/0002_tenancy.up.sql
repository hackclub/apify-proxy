-- Every Actor run that the proxy knows about, and who pays for it.
CREATE TABLE runs (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id     uuid NOT NULL REFERENCES accounts (id),
    api_key_id     uuid REFERENCES api_keys (id),
    -- NULL until Apify confirms the start.
    apify_run_id   text UNIQUE,
    -- Set when another run started this one.
    parent_run_id  text,
    actor_id       text NOT NULL,
    task_id        text NOT NULL DEFAULT '',
    -- starting: the start request may be in flight.
    -- uncertain: the start request went out but its answer was lost.
    state          text NOT NULL CHECK (state IN ('starting', 'running', 'finished', 'uncertain', 'start_failed')),
    apify_status   text NOT NULL DEFAULT '',
    -- The fields that run lists show. Never contains the run input.
    snapshot       jsonb,
    dataset_id     text NOT NULL DEFAULT '',
    store_id       text NOT NULL DEFAULT '',
    queue_id       text NOT NULL DEFAULT '',
    started_at     timestamptz,
    finished_at    timestamptz,
    last_error     text NOT NULL DEFAULT '',
    created_at     timestamptz NOT NULL DEFAULT now(),
    CHECK (state NOT IN ('running', 'finished') OR apify_run_id IS NOT NULL)
);
CREATE INDEX runs_account ON runs (account_id, started_at DESC);
CREATE INDEX runs_state ON runs (state) WHERE state IN ('starting', 'running', 'uncertain');

-- Storages owned by an account.
CREATE TABLE resources (
    kind       text NOT NULL CHECK (kind IN ('dataset', 'key-value-store', 'request-queue')),
    id         text NOT NULL,
    account_id uuid NOT NULL REFERENCES accounts (id),
    run_id     uuid REFERENCES runs (id),
    name       text,
    snapshot   jsonb NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (kind, id)
);
CREATE INDEX resources_account ON resources (account_id, kind, created_at);
CREATE UNIQUE INDEX resources_name ON resources (kind, name) WHERE name IS NOT NULL;

-- Read access to something that the account does not own. Cache hits create
-- expiring grants; an operator creates lasting ones for tasks and private
-- Actors.
CREATE TABLE resource_grants (
    account_id  uuid NOT NULL REFERENCES accounts (id),
    kind        text NOT NULL CHECK (kind IN ('run', 'dataset', 'key-value-store', 'request-queue', 'actor', 'task')),
    resource_id text NOT NULL,
    expires_at  timestamptz,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (account_id, kind, resource_id)
);
