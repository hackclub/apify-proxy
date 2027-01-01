-- Between two reconciliations the run checks look for runs that open runs have
-- started. All processes share this row, so that they look once per poll.
CREATE TABLE child_scan (
    only_row      boolean PRIMARY KEY DEFAULT true CHECK (only_row),
    next_at       timestamptz NOT NULL DEFAULT now(),
    -- Every upstream run that started before this moment was looked at. It
    -- proves nothing about runs that are missing. Only reconcile_cursor does.
    covered_until timestamptz NOT NULL
);
INSERT INTO child_scan (covered_until) SELECT covered_until FROM reconcile_cursor;

-- Finds the runs that have just ended.
CREATE INDEX runs_finished ON runs (finished_at) WHERE finished_at IS NOT NULL;
