CREATE TABLE mcp_registry_hosts (
  host text COLLATE "C" PRIMARY KEY CHECK (
    octet_length(host) BETWEEN 1 AND 253 AND host ~ '^[a-z0-9.:-]+$'
  ),
  tenant_id uuid NOT NULL REFERENCES tenants(id),
  UNIQUE (tenant_id,host)
);

CREATE TABLE mcp_registry_versions (
  tenant_id uuid NOT NULL,
  host text COLLATE "C" NOT NULL,
  name text COLLATE "C" NOT NULL CHECK (
    octet_length(name) <= 200 AND name ~ '^[a-zA-Z0-9.-]+/[a-zA-Z0-9._-]+$'
  ),
  version text COLLATE "C" NOT NULL CHECK (
    version <> 'latest' AND version ~ '^[A-Za-z0-9][A-Za-z0-9._+-]{0,254}$'
  ),
  digest text COLLATE "C" NOT NULL CHECK (digest ~ '^sha256:[a-f0-9]{64}$'),
  PRIMARY KEY (tenant_id,host,name,version),
  FOREIGN KEY (tenant_id,host) REFERENCES mcp_registry_hosts(tenant_id,host)
);

ALTER TABLE mcp_registry_hosts ENABLE ROW LEVEL SECURITY;
ALTER TABLE mcp_registry_hosts FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON mcp_registry_hosts
  USING (tenant_id=nullif(current_setting('app.tenant_id',true),'')::uuid)
  WITH CHECK (tenant_id=nullif(current_setting('app.tenant_id',true),'')::uuid);

ALTER TABLE mcp_registry_versions ENABLE ROW LEVEL SECURITY;
ALTER TABLE mcp_registry_versions FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON mcp_registry_versions
  USING (tenant_id=nullif(current_setting('app.tenant_id',true),'')::uuid)
  WITH CHECK (tenant_id=nullif(current_setting('app.tenant_id',true),'')::uuid);

CREATE TRIGGER mcp_registry_hosts_immutable BEFORE UPDATE OR DELETE ON mcp_registry_hosts
  FOR EACH ROW EXECUTE FUNCTION reject_catalog_immutable_history_mutation();
CREATE TRIGGER mcp_registry_versions_immutable BEFORE UPDATE OR DELETE ON mcp_registry_versions
  FOR EACH ROW EXECUTE FUNCTION reject_catalog_immutable_history_mutation();

-- The existing lifecycle trigger still owns every state and timestamp change.
-- This guard adds the new family's input checks and reserves its exact URLs.
CREATE FUNCTION guard_mcp_registry_snapshot() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $function$
DECLARE
  member jsonb;
  bytes bytea;
  definition jsonb;
  total_bytes integer := 0;
  prior_name text := '';
  binding_matches boolean;
BEGIN
  IF TG_OP = 'INSERT' THEN
    IF NEW.profile_id <> 'mcp-registry-http-v0.1-f52dc85' OR NEW.generation < 1 OR
       NEW.document->>'registryProfile' IS DISTINCT FROM NEW.profile_id OR
       NEW.document->>'audience' IS DISTINCT FROM 'anonymous' OR
       jsonb_typeof(NEW.document->'members') IS DISTINCT FROM 'array' OR
       octet_length(NEW.document::text) > 37748736 THEN
      RAISE EXCEPTION 'Registry publication candidate metadata is invalid';
    END IF;
    IF jsonb_array_length(NEW.document->'members') > 1000 THEN
      RAISE EXCEPTION 'Registry publication member count exceeds its limit';
    END IF;
    FOR member IN SELECT value FROM jsonb_array_elements(NEW.document->'members') LOOP
      IF (member->>'name') COLLATE "C" <= prior_name COLLATE "C" OR
         NOT coalesce(octet_length(member->>'name') <= 200 AND
           (member->>'name') COLLATE "C" ~ '^[a-zA-Z0-9.-]+/[a-zA-Z0-9._-]+$',false) OR
         NOT coalesce(member->>'version' <> 'latest' AND
           (member->>'version') COLLATE "C" ~ '^[A-Za-z0-9][A-Za-z0-9._+-]{0,254}$',false) OR
         NOT coalesce(octet_length(member->>'definition') BETWEEN 4 AND 349528,false) OR
         NOT coalesce((member->>'releaseId')::uuid IS NOT NULL AND (member->>'listingRevisionId')::uuid IS NOT NULL AND
           (member->>'versionRevisionId')::uuid IS NOT NULL AND (member->>'representationId')::uuid IS NOT NULL,false) THEN
        RAISE EXCEPTION 'Registry publication member identity or order is invalid';
      END IF;
      prior_name := member->>'name';
      bytes := decode(member->>'definition','base64');
      total_bytes := total_bytes + octet_length(bytes);
      IF octet_length(bytes) NOT BETWEEN 2 AND 262144 OR total_bytes > 16777216 OR
         member->>'digest' IS DISTINCT FROM 'sha256:' || encode(sha256(bytes),'hex') THEN
        RAISE EXCEPTION 'Registry publication definition exceeds its limit or differs from its digest';
      END IF;
      definition := convert_from(bytes,'UTF8')::jsonb;
      IF definition->'name' IS DISTINCT FROM member->'name' OR
         definition->'version' IS DISTINCT FROM member->'version' OR
         jsonb_typeof(member->'name') IS DISTINCT FROM 'string' OR
         jsonb_typeof(member->'version') IS DISTINCT FROM 'string' THEN
        RAISE EXCEPTION 'Registry publication definition and member identity differ';
      END IF;
    END LOOP;
  ELSIF NEW.state = 'active' THEN
    EXECUTE format('INSERT INTO %I.mcp_registry_hosts(tenant_id,host) VALUES ($1,$2) ON CONFLICT (host) DO NOTHING',TG_TABLE_SCHEMA)
      USING NEW.tenant_id,NEW.host;
    EXECUTE format('SELECT EXISTS(SELECT 1 FROM %I.mcp_registry_hosts WHERE tenant_id=$1 AND host=$2)',TG_TABLE_SCHEMA)
      INTO binding_matches USING NEW.tenant_id,NEW.host;
    IF NOT binding_matches THEN
      RAISE EXCEPTION 'Registry publication host is already bound';
    END IF;
    EXECUTE format($query$
      INSERT INTO %I.mcp_registry_versions(tenant_id,host,name,version,digest)
      SELECT $1,$2,member->>'name',member->>'version',member->>'digest'
      FROM jsonb_array_elements($3) member
      ORDER BY (member->>'name') COLLATE "C"
      ON CONFLICT (tenant_id,host,name,version) DO NOTHING
    $query$,TG_TABLE_SCHEMA) USING NEW.tenant_id,NEW.host,NEW.document->'members';
    EXECUTE format($query$
      SELECT NOT EXISTS (
        SELECT 1 FROM jsonb_array_elements($3) member
        LEFT JOIN %I.mcp_registry_versions binding
          ON binding.tenant_id=$1 AND binding.host=$2 AND binding.name=member->>'name' AND binding.version=member->>'version'
        WHERE binding.digest IS DISTINCT FROM member->>'digest'
      )
    $query$,TG_TABLE_SCHEMA) INTO binding_matches USING NEW.tenant_id,NEW.host,NEW.document->'members';
    IF NOT binding_matches THEN
      RAISE EXCEPTION 'Registry publication exact version is already bound';
    END IF;
  END IF;
  RETURN NEW;
END
$function$;

-- Sort after publication_snapshots_lifecycle, which checks legal transitions and immutability.
CREATE TRIGGER registry_snapshot_guard BEFORE INSERT OR UPDATE ON publication_snapshots
  FOR EACH ROW WHEN (NEW.document_family='mcp_registry') EXECUTE FUNCTION guard_mcp_registry_snapshot();
REVOKE ALL ON FUNCTION guard_mcp_registry_snapshot() FROM PUBLIC;

CREATE OR REPLACE FUNCTION guard_publication_snapshot_lifecycle() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $function$
BEGIN
  IF TG_OP = 'INSERT' THEN
    IF NEW.state <> 'candidate' OR NEW.activated_at IS NOT NULL OR
       NEW.document->>'state' IS DISTINCT FROM 'candidate' OR NEW.document ? 'activatedAt' THEN
      RAISE EXCEPTION 'new publication snapshot must be a candidate';
    END IF;
    IF NEW.document->>'id' IS DISTINCT FROM NEW.id::text OR
       NEW.document->>'tenantId' IS DISTINCT FROM NEW.tenant_id::text OR
       NEW.document->>'host' IS DISTINCT FROM NEW.host OR
       NEW.document->'generation' IS DISTINCT FROM to_jsonb(NEW.generation) OR
       (CASE WHEN NEW.document_family='mcp_registry' THEN NEW.document->>'registryProfile'
             ELSE (NEW.document->>'ardProfile') || '+' || (NEW.document->>'aiCatalogProfile') END) IS DISTINCT FROM NEW.profile_id OR
       NEW.document->>'etag' IS DISTINCT FROM NEW.etag OR
       (NEW.document->>'createdAt')::timestamptz IS DISTINCT FROM NEW.created_at THEN
      RAISE EXCEPTION 'publication snapshot row and immutable document metadata are inconsistent';
    END IF;
    RETURN NEW;
  END IF;
  IF ROW(NEW.id,NEW.tenant_id,NEW.host,NEW.document_family,NEW.profile_id,NEW.generation,NEW.etag,NEW.created_at)
       IS DISTINCT FROM ROW(OLD.id,OLD.tenant_id,OLD.host,OLD.document_family,OLD.profile_id,OLD.generation,OLD.etag,OLD.created_at) THEN
    RAISE EXCEPTION 'publication snapshot identity is immutable';
  END IF;
  IF NOT (
    OLD.state = 'candidate' AND NEW.state = 'active' OR
    OLD.state = 'active' AND NEW.state = 'retired' OR
    OLD.state = 'retired' AND NEW.state = 'active'
  ) THEN
    RAISE EXCEPTION 'publication snapshot state transition is invalid';
  END IF;
  IF NEW.document->>'state' IS DISTINCT FROM NEW.state OR
     (NEW.document - ARRAY['state','activatedAt']) IS DISTINCT FROM (OLD.document - ARRAY['state','activatedAt']) THEN
    RAISE EXCEPTION 'publication snapshot document mutation is invalid';
  END IF;
  IF NEW.state = 'active' AND (
       NEW.activated_at IS NULL OR NEW.document->>'activatedAt' IS NULL OR
       (NEW.document->>'activatedAt')::timestamptz IS DISTINCT FROM NEW.activated_at OR
       NEW.activated_at < NEW.created_at
     ) THEN
    RAISE EXCEPTION 'active publication snapshot activation time is inconsistent';
  END IF;
  IF NEW.state = 'active' AND OLD.activated_at IS NOT NULL AND NEW.activated_at <= OLD.activated_at THEN
    RAISE EXCEPTION 'publication snapshot activation time cannot move backwards';
  END IF;
  IF NEW.state = 'retired' AND (
       NEW.activated_at IS DISTINCT FROM OLD.activated_at OR
       NEW.document->'activatedAt' IS DISTINCT FROM OLD.document->'activatedAt'
     ) THEN
    RAISE EXCEPTION 'retiring a publication snapshot cannot rewrite its activation time';
  END IF;
  RETURN NEW;
END
$function$;
