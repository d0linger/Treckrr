-- A notification whose text names a neighbour (overdue payment, blocked
-- series, objection, portal request) is linked to that neighbour, so that an
-- erasure removes it. Until now such a notification kept the name after the
-- neighbour was anonymized.
ALTER TABLE notifications
    ADD COLUMN neighbor_id BIGINT REFERENCES neighbors(id) ON DELETE CASCADE;
CREATE INDEX idx_notifications_neighbor
    ON notifications (neighbor_id)
    WHERE neighbor_id IS NOT NULL;

-- Link what exists already; nothing is deleted or rewritten here. An erasure
-- that ran before this migration is completed by repeating it for that
-- neighbour. The keys and targets written so far are
--   due:<year>:<neighbour>:<invoice no>
--   recurring:<series>:<time>
--   feedback:...               -> /neighbors/<neighbour>...
--   request:<request>:<revision>
-- A notification whose series or request no longer exists stays unlinked.
UPDATE notifications n
   SET neighbor_id = nb.id
  FROM neighbors nb
 WHERE n.kind = 'due'
   AND split_part(n.dedupe_key, ':', 3) = nb.id::text;

UPDATE notifications n
   SET neighbor_id = r.neighbor_id
  FROM recurring_entries r
 WHERE n.kind = 'recurring'
   AND split_part(n.dedupe_key, ':', 2) = r.id::text;

UPDATE notifications n
   SET neighbor_id = nb.id
  FROM neighbors nb
 WHERE n.kind = 'feedback'
   AND substring(n.href from '^/neighbors/([0-9]+)') = nb.id::text;

UPDATE notifications n
   SET neighbor_id = q.neighbor_id
  FROM neighbor_portal_requests q
 WHERE n.kind = 'request'
   AND split_part(n.dedupe_key, ':', 2) = q.id::text;
