-- Contents that no object points to any more, because it was replaced or deleted, and when to
-- delete them: a download that started before may still read them. Only the service's own user
-- reads this table: no API role has any grant on it, and RLS without a policy shuts it to them
-- twice over.
CREATE TABLE storage.file_removals (
    file_id uuid PRIMARY KEY,
    remove_after timestamptz NOT NULL
);
ALTER TABLE storage.file_removals ENABLE ROW LEVEL SECURITY;
