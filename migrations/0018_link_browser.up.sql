ALTER TABLE oauth_states
    -- SHA-256 of the secret in the cookie of the browser that started a service
    -- or ledger link. Only that browser can finish it. NULL for the links that
    -- are sent to another person, and for sign-ins, which have a session. A
    -- service or ledger link from before this column has none and cannot be
    -- finished.
    ADD COLUMN browser_hash bytea CHECK (length(browser_hash) = 32);
