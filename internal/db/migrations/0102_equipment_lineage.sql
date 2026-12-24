-- The item that a tractor, machine or rig was first copied from, so that a
-- printed QR label finds its item in every later price basis, also after a
-- rename. Unknown (NULL) for originals and for copies made before this
-- migration; those are found by name. No foreign key: the copies keep belonging
-- together when the original is deleted.
ALTER TABLE tractors ADD COLUMN lineage_id BIGINT;
ALTER TABLE machines ADD COLUMN lineage_id BIGINT;
ALTER TABLE gespanne ADD COLUMN lineage_id BIGINT;
