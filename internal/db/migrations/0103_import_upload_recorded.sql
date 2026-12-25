-- The recorded payments that the preview of a bank statement is based on, so that
-- the commit can tell which of them came later. They are kept with the uploaded
-- file, because in the page the list would grow with the data and run into the
-- body cap, like the file itself before 0065.
--
-- Additive only. The rows are transient and go with the upload.
ALTER TABLE import_uploads ADD COLUMN recorded TEXT NOT NULL DEFAULT '';
