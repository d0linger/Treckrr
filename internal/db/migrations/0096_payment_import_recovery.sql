-- NULL identifies historical requests whose original discount cannot be proven.
ALTER TABLE payments ADD COLUMN request_skonto_pct NUMERIC;

-- Older unfinished imports fall back to their creation time during reconciliation.
ALTER TABLE payment_import_batches ADD COLUMN last_progress_at TIMESTAMPTZ;
