-- OAuth connections to HCB. Tokens are encrypted with AES-256-GCM and bound to
-- their row and column.
CREATE TABLE hcb_connections (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    -- transfer: one organization that pays. ledger: reads the parent's ledger.
    -- service: a user who is in many organizations and does both.
    purpose           text NOT NULL CHECK (purpose IN ('transfer', 'ledger', 'service')),
    status            text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'invalid', 'removed')),
    access_token      bytea NOT NULL,
    refresh_token     bytea NOT NULL,
    access_expires_at timestamptz NOT NULL,
    scopes            text NOT NULL,
    last_error        text NOT NULL DEFAULT '',
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now()
);

-- The organizations that a connection may be used for.
CREATE TABLE hcb_connection_orgs (
    connection_id uuid NOT NULL REFERENCES hcb_connections (id) ON DELETE CASCADE,
    org_id        text NOT NULL,
    slug          text NOT NULL,
    name          text NOT NULL,
    PRIMARY KEY (connection_id, org_id)
);

CREATE TABLE oauth_states (
    state_hash bytea PRIMARY KEY CHECK (length(state_hash) = 32),
    purpose    text NOT NULL,
    account_id uuid REFERENCES accounts (id),
    expires_at timestamptz NOT NULL
);

CREATE TABLE hcb_transfers (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id      uuid NOT NULL REFERENCES accounts (id),
    from_org_id     text NOT NULL,
    to_org_id       text NOT NULL,
    amount_cents    bigint NOT NULL CHECK (amount_cents > 0),
    -- Part of the transfer's name, so it can be found again at HCB.
    token           text NOT NULL UNIQUE,
    -- pending: the request may be in flight. unknown: its answer was lost, so
    -- it must not be sent again before HCB's ledger shows what happened.
    -- failed: it did not happen.
    state           text NOT NULL CHECK (state IN ('pending', 'completed', 'failed', 'unknown')),
    attempts        int NOT NULL DEFAULT 1,
    next_attempt_at timestamptz,
    -- Why an operator has to look. Blocks new transfers of the account.
    attention       text NOT NULL DEFAULT '',
    last_error      text NOT NULL DEFAULT '',
    hcb_transfer_id text UNIQUE,
    transaction_id  text NOT NULL DEFAULT '',
    -- HCB can still review, and reject, a transfer that it accepted.
    remote_status   text NOT NULL DEFAULT '',
    created_at      timestamptz NOT NULL DEFAULT now(),
    sent_at         timestamptz,
    completed_at    timestamptz
);
CREATE INDEX hcb_transfers_account ON hcb_transfers (account_id, created_at);
-- At most one transfer that may have moved, or may still move, money.
CREATE UNIQUE INDEX hcb_transfers_open ON hcb_transfers (account_id)
    WHERE state IN ('pending', 'unknown') OR (state = 'failed' AND next_attempt_at IS NOT NULL);

ALTER TABLE ledger_entries
    ADD COLUMN transfer_id uuid REFERENCES hcb_transfers (id),
    -- HCB's ID of the transfer.
    ADD COLUMN reference   text NOT NULL DEFAULT '';
-- A transfer is credited once, however often its success is seen. One that HCB
-- rejected later can be sent again and then has a new reference.
CREATE UNIQUE INDEX ledger_transfer ON ledger_entries (transfer_id, kind, reference) WHERE transfer_id IS NOT NULL;
