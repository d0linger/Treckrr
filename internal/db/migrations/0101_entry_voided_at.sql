-- When a booking was voided. Bookings voided by one action share the time, which
-- is how a restore finds the ones that belong together. Unknown (NULL) for
-- bookings voided before this migration; those are restored one by one.
ALTER TABLE entries ADD COLUMN voided_at TIMESTAMPTZ;
