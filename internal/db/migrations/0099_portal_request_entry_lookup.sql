-- Replay identity includes the portal request fulfilled by an invoice-bearing
-- entry. Ordinary entries have no request and make up most of this table's lookups.
CREATE INDEX idx_neighbor_portal_requests_entry ON neighbor_portal_requests(entry_id)
    WHERE entry_id IS NOT NULL;
