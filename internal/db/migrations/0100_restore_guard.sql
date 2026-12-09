-- Raw restore writes this marker before publishing an archive. Boot consumes
-- it only in the transaction that quarantines mail from that archive.
CREATE TABLE IF NOT EXISTS treckrr_restore_guard (
    pending boolean PRIMARY KEY CHECK (pending)
);
