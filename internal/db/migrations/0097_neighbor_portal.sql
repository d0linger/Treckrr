-- Neighbor portal ("Nachbarportal"). Additive only.
--
-- An invoice link (beleg_shares) shows one frozen document and a statement
-- link (statement_shares) one year's running account. A neighbor who works
-- with the operator for years ends up with a pile of single links and still
-- has to phone for everything else. A portal link is one link per neighbor
-- across all years: balance, invoices, the running statement and the price
-- sheet, plus requests the operator decides on.
--
-- The portal never writes bookings or master data. A job request, a proposed
-- contact change and a machine-use report are rows in neighbor_portal_requests
-- that an operator accepts, answers or declines. Accepting only pre-fills the
-- booking form or, for contact data, applies the fields the operator ticks.
--
-- Like the other links only the SHA-256 of the bearer token is stored,
-- revocation is a hard DELETE and expired rows are pruned on the next create.
-- What a link may do is fixed when it is created.
CREATE TABLE neighbor_portal_shares (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    token_hash    TEXT NOT NULL UNIQUE,
    neighbor_id   BIGINT NOT NULL REFERENCES neighbors(id) ON DELETE CASCADE,
    expires_at    TIMESTAMPTZ NOT NULL,
    allow_jobs    BOOLEAN NOT NULL DEFAULT false,
    allow_contact BOOLEAN NOT NULL DEFAULT false,
    allow_usage   BOOLEAN NOT NULL DEFAULT false,
    created_by    TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at  TIMESTAMPTZ
);
CREATE INDEX idx_neighbor_portal_shares_neighbor ON neighbor_portal_shares (neighbor_id);

-- Data-minimal access log: what happened, never request data or tokens.
CREATE TABLE neighbor_portal_events (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    share_id    BIGINT REFERENCES neighbor_portal_shares(id) ON DELETE SET NULL,
    neighbor_id BIGINT NOT NULL REFERENCES neighbors(id) ON DELETE CASCADE,
    event       TEXT NOT NULL CHECK (event IN ('access', 'download', 'request', 'reply', 'confirm', 'dispute')),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_neighbor_portal_events_neighbor ON neighbor_portal_events (neighbor_id, created_at DESC);
CREATE INDEX idx_neighbor_portal_events_share ON neighbor_portal_events (share_id, event, created_at);

-- One request of a neighbor. The catalog item is kept as a reference for the
-- pre-filled booking form and frozen as item_label and rate, because the
-- catalog can change before the operator decides. proposed_at is the wall
-- clock time the operator typed, so it carries no time zone.
CREATE TABLE neighbor_portal_requests (
    id              BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    share_id        BIGINT REFERENCES neighbor_portal_shares(id) ON DELETE SET NULL,
    neighbor_id     BIGINT NOT NULL REFERENCES neighbors(id) ON DELETE CASCADE,
    billing_year_id BIGINT REFERENCES billing_years(id) ON DELETE SET NULL,
    kind            TEXT NOT NULL CHECK (kind IN ('job', 'contact', 'usage')),
    status          TEXT NOT NULL DEFAULT 'open'
                    CHECK (status IN ('open', 'proposed', 'question', 'agreed', 'done', 'declined')),
    gespann_id      BIGINT REFERENCES gespanne(id) ON DELETE SET NULL,
    tractor_id      BIGINT REFERENCES tractors(id) ON DELETE SET NULL,
    machine_id      BIGINT REFERENCES machines(id) ON DELETE SET NULL,
    item_label      TEXT NOT NULL DEFAULT '' CHECK (char_length(item_label) <= 200),
    rate            NUMERIC(12,2) CHECK (rate IS NULL OR rate >= 0),
    date_from       DATE,
    date_to         DATE,
    field_id        BIGINT REFERENCES neighbor_fields(id) ON DELETE SET NULL,
    field_label     TEXT NOT NULL DEFAULT '' CHECK (char_length(field_label) <= 100),
    hours           NUMERIC(10,2) CHECK (hours IS NULL OR (hours > 0 AND hours <= 9999)),
    meter_start     NUMERIC(10,2),
    meter_end       NUMERIC(10,2),
    new_email       TEXT NOT NULL DEFAULT '' CHECK (char_length(new_email) <= 254),
    new_address     TEXT NOT NULL DEFAULT '' CHECK (char_length(new_address) <= 500),
    note            TEXT NOT NULL DEFAULT '' CHECK (char_length(note) <= 500),
    operator_note   TEXT NOT NULL DEFAULT '' CHECK (char_length(operator_note) <= 500),
    neighbor_reply  TEXT NOT NULL DEFAULT '' CHECK (char_length(neighbor_reply) <= 500),
    proposed_at     TIMESTAMP,
    applied_fields  TEXT NOT NULL DEFAULT '' CHECK (char_length(applied_fields) <= 100),
    entry_id        BIGINT REFERENCES entries(id) ON DELETE SET NULL,
    decided_by      TEXT NOT NULL DEFAULT '',
    decided_at      TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- Counts every action of either side. A reply names the revision it was
    -- written against, so an answer to a replaced appointment is recognized
    -- without relying on a clock. Zero is never a valid revision.
    revision        BIGINT NOT NULL DEFAULT 1 CHECK (revision >= 1),
    CONSTRAINT neighbor_portal_requests_dates CHECK (date_from IS NULL OR date_to IS NULL OR date_to >= date_from),
    CONSTRAINT neighbor_portal_requests_meter CHECK (
        (meter_start IS NULL AND meter_end IS NULL)
        OR (meter_start IS NOT NULL AND meter_end IS NOT NULL AND meter_start >= 0 AND meter_end >= meter_start))
);
CREATE INDEX idx_neighbor_portal_requests_neighbor ON neighbor_portal_requests (neighbor_id, created_at DESC);
CREATE INDEX idx_neighbor_portal_requests_status ON neighbor_portal_requests (status, created_at DESC);
CREATE INDEX idx_neighbor_portal_requests_share ON neighbor_portal_requests (share_id, created_at);

-- Confirmations and objections sent through a portal link land in the existing
-- feedback tables. Their share_id points at the single-purpose link tables, so
-- the portal link gets its own column there.
ALTER TABLE statement_feedback
    ADD COLUMN portal_share_id BIGINT REFERENCES neighbor_portal_shares(id) ON DELETE SET NULL;
ALTER TABLE beleg_feedback
    ADD COLUMN portal_share_id BIGINT REFERENCES neighbor_portal_shares(id) ON DELETE SET NULL;
CREATE INDEX idx_statement_feedback_portal ON statement_feedback (portal_share_id, created_at)
    WHERE portal_share_id IS NOT NULL;
CREATE INDEX idx_beleg_feedback_portal ON beleg_feedback (portal_share_id, created_at)
    WHERE portal_share_id IS NOT NULL;

-- A new request becomes a notification for writers.
ALTER TABLE notifications DROP CONSTRAINT notifications_kind_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_kind_check
    CHECK (kind IN ('due', 'recurring', 'import', 'mail', 'backup', 'feedback', 'security', 'update', 'privacy', 'request'));
