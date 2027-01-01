-- The highest cost seen while the run is open. It counts against the monthly
-- limit before the cost is final, and is never billed.
ALTER TABLE runs ADD COLUMN observed_micros bigint NOT NULL DEFAULT 0 CHECK (observed_micros >= 0);
