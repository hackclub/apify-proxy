-- Each run remembers the HCB organization that its account had: an ID or slug,
-- or '' for none. The cost of a run is billed to no other one. NULL means that
-- nobody knows, and then corrections wait until an operator decides.
ALTER TABLE runs ADD COLUMN payer_org_id text;

-- Until now an account could change its organization without a trace. It is only
-- certain that it did not if nobody edited it since the run. The minute is for
-- edits that had to wait for the run to start.
UPDATE runs r SET payer_org_id = coalesce(a.hcb_org_id, '')
    FROM accounts o JOIN accounts a ON a.id = coalesce(o.pool_id, o.id)
    WHERE o.id = r.account_id
    AND (a.token_org_id IS NOT NULL OR a.updated_at = a.created_at OR r.created_at > a.updated_at + interval '1 minute');

-- Otherwise it belongs to the organization that paid for it. A free run or one
-- that a credit covered has no such proof.
UPDATE runs r SET payer_org_id = (
        SELECT CASE WHEN EXISTS (SELECT 1 FROM hcb_connection_orgs c WHERE c.org_id = t.from_org_id AND c.slug = a.hcb_org_id) THEN a.hcb_org_id ELSE t.from_org_id END
        FROM ledger_entries l JOIN ledger_entries p ON p.account_id = l.account_id AND p.id > l.id AND p.kind = 'payment'
        JOIN hcb_transfers t ON t.id = p.transfer_id JOIN accounts a ON a.id = l.account_id
        WHERE l.run_id = r.id AND l.amount_micros > 0 ORDER BY p.id LIMIT 1)
    WHERE r.payer_org_id IS NULL;
CREATE INDEX runs_unclear_payer ON runs (account_id) WHERE payer_org_id IS NULL;
