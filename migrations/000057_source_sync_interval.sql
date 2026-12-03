-- An absent override inherits the tenant or deployment cadence.
ALTER TABLE federation_source_revisions
    ADD COLUMN sync_interval_ns bigint
    CHECK (sync_interval_ns BETWEEN 60000000000 AND 86400000000000);
