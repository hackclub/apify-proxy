-- A unique token sent with each start in the User-Agent, which Apify keeps on
-- the run. It finds the run again when the answer to the start was lost.
ALTER TABLE runs ADD COLUMN start_token text UNIQUE;
