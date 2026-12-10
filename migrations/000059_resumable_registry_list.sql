-- A waiting source sync may represent productive checkpoint progress.
ALTER TABLE jobs DROP CONSTRAINT jobs_failure_shape_check;
ALTER TABLE jobs ADD CONSTRAINT jobs_failure_shape_check CHECK (
  (safe_error = '') = (failure_class = '') AND
  (failure_class = '' OR failure_class IN (
    'invalid_input','policy_denied','authentication','rate_limited','transient_upstream',
    'permanent_upstream','dependency','internal','cancelled'
  )) AND
  (state NOT IN ('failed','dead_letter') OR safe_error <> '') AND
  (state <> 'waiting' OR kind = 'source.sync' OR safe_error <> '') AND
  (state NOT IN ('queued','running') OR safe_error = '')
);

-- Private, bounded checkpoints for a single source.sync Job. Published evidence
-- remains in the existing immutable snapshot and retrieval-attempt tables.
CREATE TABLE source_registry_runs (
  tenant_id uuid NOT NULL,
  job_id uuid NOT NULL,
  source_id uuid NOT NULL,
  source_revision bigint NOT NULL CHECK (source_revision > 0),
  snapshot_id uuid NOT NULL,
  binding_digest text NOT NULL CHECK (binding_digest ~ '^sha256:[0-9a-f]{64}$'),
  started_at timestamptz NOT NULL,
  next_token text NOT NULL DEFAULT '' CHECK (octet_length(next_token) <= 2048),
  pages int NOT NULL DEFAULT 0 CHECK (pages BETWEEN 0 AND 128),
  requests int NOT NULL DEFAULT 0 CHECK (requests BETWEEN 0 AND 192),
  observed int NOT NULL DEFAULT 0 CHECK (observed BETWEEN 0 AND 12800),
  expected_total int CHECK (expected_total BETWEEN 0 AND 12800),
  stored_bytes bigint NOT NULL DEFAULT 0 CHECK (stored_bytes BETWEEN 0 AND 67108864),
  terminal boolean NOT NULL DEFAULT false,
  committed boolean NOT NULL DEFAULT false,
  failures int NOT NULL DEFAULT 0 CHECK (failures BETWEEN 0 AND 5),
  PRIMARY KEY (tenant_id, job_id),
  FOREIGN KEY (tenant_id, job_id) REFERENCES jobs (tenant_id, id) ON DELETE CASCADE,
  FOREIGN KEY (tenant_id, source_id) REFERENCES federation_sources (tenant_id, id),
  FOREIGN KEY (tenant_id, source_id, source_revision) REFERENCES federation_source_revisions (tenant_id, source_id, revision),
  CHECK (NOT terminal OR (pages > 0 AND next_token = '')),
  CHECK (NOT committed OR terminal)
);

CREATE TABLE source_registry_pages (
  tenant_id uuid NOT NULL,
  job_id uuid NOT NULL,
  page_number int NOT NULL CHECK (page_number BETWEEN 1 AND 128),
  next_token_digest text CHECK (next_token_digest ~ '^sha256:[0-9a-f]{64}$'),
  exact_digests text[] NOT NULL CHECK (cardinality(exact_digests) <= 100),
  canonical_digests text[] NOT NULL CHECK (cardinality(canonical_digests) <= 100),
  normalized_digests text[] NOT NULL CHECK (cardinality(normalized_digests) <= 100),
  evidence jsonb NOT NULL CHECK (jsonb_typeof(evidence) = 'object'),
  members bytea NOT NULL CHECK (octet_length(members) <= 4194304),
  PRIMARY KEY (tenant_id, job_id, page_number),
  UNIQUE (tenant_id, job_id, next_token_digest),
  FOREIGN KEY (tenant_id, job_id) REFERENCES source_registry_runs (tenant_id, job_id) ON DELETE CASCADE
);

ALTER TABLE source_registry_runs ENABLE ROW LEVEL SECURITY;
ALTER TABLE source_registry_runs FORCE ROW LEVEL SECURITY;
ALTER TABLE source_registry_pages ENABLE ROW LEVEL SECURITY;
ALTER TABLE source_registry_pages FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON source_registry_runs
  USING (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY tenant_isolation ON source_registry_pages
  USING (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
REVOKE ALL ON source_registry_runs, source_registry_pages FROM PUBLIC;
