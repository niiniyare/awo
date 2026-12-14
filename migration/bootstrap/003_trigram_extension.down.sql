-- Reversal of bootstrap 003.
--
-- Deliberately NOT "DROP EXTENSION pg_trgm". Dropping it would cascade to
-- every trigram index in the database, including those created by
-- platform/settings/001 and platform/metadata/001 — migrations this one did
-- not apply and must not undo. An extension is shared infrastructure; the
-- only safe reversal of "ensure it exists" is to leave it in place.
--
-- A database being torn down drops the extension with itself.
SELECT 1;
