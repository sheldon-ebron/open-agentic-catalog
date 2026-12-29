CREATE TABLE mcp_registry_selections (
  tenant_id uuid NOT NULL REFERENCES tenants(id),
  host text COLLATE "C" NOT NULL CHECK (octet_length(host) BETWEEN 1 AND 253 AND host ~ '^[a-z0-9.:-]+$'),
  listing_id uuid NOT NULL,
  release_id uuid NOT NULL,
  representation_id uuid NOT NULL,
  digest text NOT NULL CHECK (digest ~ '^sha256:[a-f0-9]{64}$'),
  revision bigint NOT NULL CHECK (revision > 0),
  selected boolean NOT NULL,
  PRIMARY KEY (tenant_id,host,listing_id),
  FOREIGN KEY (tenant_id,listing_id,release_id) REFERENCES listing_releases(tenant_id,listing_id,id),
  FOREIGN KEY (tenant_id,representation_id) REFERENCES representations(tenant_id,id)
);

CREATE INDEX mcp_registry_selected_by_host ON mcp_registry_selections (tenant_id,host,listing_id) WHERE selected;
ALTER TABLE mcp_registry_selections ENABLE ROW LEVEL SECURITY;
ALTER TABLE mcp_registry_selections FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON mcp_registry_selections
  USING (tenant_id=nullif(current_setting('app.tenant_id',true),'')::uuid)
  WITH CHECK (tenant_id=nullif(current_setting('app.tenant_id',true),'')::uuid);

CREATE FUNCTION guard_mcp_registry_selection() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $function$
DECLARE
  exact_binding boolean;
BEGIN
  IF TG_OP = 'INSERT' AND (NEW.revision <> 1 OR NOT NEW.selected) THEN
    RAISE EXCEPTION 'new Registry selection must start as selected at revision one';
  ELSIF TG_OP = 'UPDATE' AND (
    (NEW.tenant_id,NEW.host,NEW.listing_id) IS DISTINCT FROM (OLD.tenant_id,OLD.host,OLD.listing_id)
    OR NEW.revision <> OLD.revision+1
    OR NOT NEW.selected AND (NOT OLD.selected OR (NEW.release_id,NEW.representation_id,NEW.digest) IS DISTINCT FROM (OLD.release_id,OLD.representation_id,OLD.digest))
  ) THEN
    RAISE EXCEPTION 'Registry selection revision or removal is invalid';
  END IF;
  EXECUTE format($query$
    SELECT EXISTS (
      SELECT 1 FROM %1$I.listing_releases release
      JOIN %1$I.representations rep ON rep.tenant_id=release.tenant_id AND rep.version_revision_id=release.version_revision_id
      WHERE release.tenant_id=$1 AND release.listing_id=$2 AND release.id=$3 AND rep.id=$4
        AND rep.content_digest=$5 AND rep.role='distribution' AND rep.profile_id='mcp-registry-server-1.8.1-f52dc85'
        AND rep.validation_state='valid' AND rep.size_bytes BETWEEN 2 AND 262144
    )
  $query$,TG_TABLE_SCHEMA) INTO exact_binding USING NEW.tenant_id,NEW.listing_id,NEW.release_id,NEW.representation_id,NEW.digest;
  IF NOT exact_binding THEN
    RAISE EXCEPTION 'Registry selection does not match a sealed distribution';
  END IF;
  RETURN NEW;
END
$function$;

CREATE TRIGGER mcp_registry_selection_guard BEFORE INSERT OR UPDATE ON mcp_registry_selections
  FOR EACH ROW EXECUTE FUNCTION guard_mcp_registry_selection();
CREATE TRIGGER mcp_registry_selection_no_delete BEFORE DELETE ON mcp_registry_selections
  FOR EACH ROW EXECUTE FUNCTION reject_catalog_immutable_history_mutation();
REVOKE ALL ON FUNCTION guard_mcp_registry_selection() FROM PUBLIC;
