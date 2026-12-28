-- The identifier of this database, which the service also writes next to the files of a remote
-- store. It comes back with a backup, so the service can tell whether the files belong to this
-- database before it deletes those that no object points to. Only the service's own user reads
-- it, as storage.file_removals.
CREATE TABLE storage.store_mark (
    only_row boolean PRIMARY KEY DEFAULT true CHECK (only_row),
    mark uuid NOT NULL DEFAULT gen_random_uuid()
);
ALTER TABLE storage.store_mark ENABLE ROW LEVEL SECURITY;
INSERT INTO storage.store_mark DEFAULT VALUES;
