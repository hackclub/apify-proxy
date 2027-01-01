-- An agent's request for a limited token. A person who manages the paying HCB
-- organization approves it in a browser.
CREATE TABLE token_requests (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    -- SHA-256 of the secret that only the requester has. It collects the token.
    claim_hash       bytea NOT NULL UNIQUE CHECK (length(claim_hash) = 32),
    -- denied and claimed are final. The token itself is made when it is
    -- collected, so it is never stored.
    status           text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'denied', 'claimed')),
    name             text NOT NULL CHECK (name <> ''),
    reason           text NOT NULL DEFAULT '',
    -- What was asked for, and after the approval what the person allowed.
    max_spend_micros bigint NOT NULL CHECK (max_spend_micros > 0),
    run_max_micros   bigint CHECK (run_max_micros > 0),
    ttl_seconds      bigint CHECK (ttl_seconds > 0),
    account_id       uuid REFERENCES accounts (id),
    org_name         text NOT NULL DEFAULT '',
    org_slug         text NOT NULL DEFAULT '',
    api_key_id       uuid REFERENCES api_keys (id),
    created_at       timestamptz NOT NULL DEFAULT now(),
    decided_at       timestamptz,
    -- The end of the time to decide, and after the approval to collect.
    expires_at       timestamptz NOT NULL,
    CHECK (status NOT IN ('approved', 'claimed') OR account_id IS NOT NULL),
    CHECK (status <> 'claimed' OR api_key_id IS NOT NULL)
);
CREATE INDEX token_requests_pending ON token_requests (expires_at) WHERE status = 'pending';

-- A browser in which a person signs in with HCB to choose an organization. The
-- browser holds the secret in a cookie. The tokens are in the connection, which
-- pays for nothing until the person chooses an organization.
CREATE TABLE hcb_sessions (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    secret_hash   bytea NOT NULL UNIQUE CHECK (length(secret_hash) = 32),
    -- The request that this session may decide. NULL for the admin site.
    request_id    uuid REFERENCES token_requests (id) ON DELETE CASCADE,
    -- NULL until the person has signed in.
    connection_id uuid REFERENCES hcb_connections (id),
    -- A code that the person can carry into an MCP App. Encrypted.
    code          bytea,
    code_failures int NOT NULL DEFAULT 0,
    created_at    timestamptz NOT NULL DEFAULT now(),
    expires_at    timestamptz NOT NULL
);
CREATE INDEX hcb_sessions_request ON hcb_sessions (request_id);

ALTER TABLE oauth_states
    ADD COLUMN session_id uuid REFERENCES hcb_sessions (id) ON DELETE CASCADE,
    -- The PKCE verifier. Encrypted.
    ADD COLUMN verifier   bytea;
