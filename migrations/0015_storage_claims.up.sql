-- Who is creating a named storage right now. Upstream gives an existing storage
-- to everybody who creates its name, so only one request at a time may look a
-- name up, create it and record its owner.
CREATE TABLE storage_claims (
    kind       text NOT NULL CHECK (kind IN ('dataset', 'key-value-store', 'request-queue')),
    name       text NOT NULL,
    account_id uuid NOT NULL REFERENCES accounts (id),
    token      text NOT NULL UNIQUE,
    -- The create request went out but its answer was lost. It can still take
    -- effect, so the name stays closed to other accounts until the claim ends.
    lost       boolean NOT NULL DEFAULT false,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (kind, name)
);
