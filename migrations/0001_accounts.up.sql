-- An account is one child organization whose Apify usage is billed back to it.
CREATE TABLE accounts (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name               text NOT NULL UNIQUE CHECK (name <> ''),
    hcb_org_id         text,
    status             text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'suspended')),
    suspended_reason   text NOT NULL DEFAULT '',
    -- Maximum spend per UTC calendar month, in micro-USD.
    spend_limit_micros bigint NOT NULL CHECK (spend_limit_micros >= 0),
    -- Maximum charge of one run. NULL uses the service default.
    run_max_micros     bigint CHECK (run_max_micros > 0),
    -- NULL uses the service default. Zero turns the cache off.
    cache_ttl_seconds  bigint CHECK (cache_ttl_seconds BETWEEN 0 AND 31536000),
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE api_keys (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id        uuid NOT NULL REFERENCES accounts (id),
    name              text NOT NULL CHECK (name <> ''),
    -- SHA-256 of the key. The key itself is shown once and never stored.
    key_hash          bytea NOT NULL UNIQUE CHECK (length(key_hash) = 32),
    key_hint          text NOT NULL,
    cache_ttl_seconds bigint CHECK (cache_ttl_seconds BETWEEN 0 AND 31536000),
    created_at        timestamptz NOT NULL DEFAULT now(),
    last_used_at      timestamptz,
    revoked_at        timestamptz
);
CREATE INDEX api_keys_account ON api_keys (account_id);
