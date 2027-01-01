ALTER TABLE token_requests
    -- Where an open request came from: an IPv4 address or a /48 of IPv6. Each
    -- network may have only so many. NULL once the request is closed, and for
    -- requests from before this column.
    ADD COLUMN network text;
