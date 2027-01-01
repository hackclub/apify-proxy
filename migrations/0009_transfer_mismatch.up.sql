-- What HCB once said about a transfer that does not fit the payment. Money may
-- have gone somewhere that the parent's ledger does not show, so only a verified
-- match or an operator clears it. Empty for a transfer whose answer was just lost.
ALTER TABLE hcb_transfers ADD COLUMN mismatch text NOT NULL DEFAULT '';

-- Keep the holds that were made before this column.
UPDATE hcb_transfers
SET mismatch = CASE WHEN last_error LIKE 'HCB reports %' THEN last_error ELSE attention END
WHERE state = 'unknown'
  AND (last_error LIKE 'HCB reports %' OR attention LIKE 'HCB answered with %' OR attention LIKE 'The parent''s ledger has %');
UPDATE hcb_transfers SET attention = mismatch WHERE mismatch <> '';
