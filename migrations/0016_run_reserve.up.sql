ALTER TABLE runs
    -- The charge limit of the run, when it is not what the run reserved: a run
    -- with a very small limit reserves more. NULL means that they are the same.
    ADD COLUMN limit_micros bigint CHECK (limit_micros >= 0),
    -- The memory of the run in MB, which decides how fast it can spend. NULL
    -- means that it is not known.
    ADD COLUMN memory_mb    bigint CHECK (memory_mb > 0);

-- Every start counts the open runs of its account.
CREATE INDEX runs_open ON runs (account_id) WHERE state IN ('starting', 'running', 'uncertain');
