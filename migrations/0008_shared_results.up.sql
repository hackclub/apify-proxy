-- Counts the changes of a run that was shared. A cache hit is only good for the
-- version that it was found with.
ALTER TABLE runs ADD COLUMN result_version bigint NOT NULL DEFAULT 0;

-- The run whose cached result a grant belongs to. Its end is the end of the
-- grant. NULL for grants that an operator made.
ALTER TABLE resource_grants
    ADD COLUMN cached_run uuid REFERENCES runs (id),
    DROP CONSTRAINT resource_grants_pkey;
-- Older cache grants do not say which run they came from. The next hit makes
-- new ones.
DELETE FROM resource_grants WHERE expires_at IS NOT NULL;
CREATE UNIQUE INDEX resource_grants_source ON resource_grants (account_id, kind, resource_id, cached_run) NULLS NOT DISTINCT;
CREATE INDEX resource_grants_run ON resource_grants (cached_run) WHERE cached_run IS NOT NULL;
