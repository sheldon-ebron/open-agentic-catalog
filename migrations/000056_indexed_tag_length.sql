-- Previously accepted tags already fit the index. Preserve retained rows and grants.
DO $definitions$
DECLARE schema_name text := '"' || replace(current_schema(), '"', '""') || '"';
BEGIN
  EXECUTE format($ddl$
    CREATE OR REPLACE FUNCTION project_observation_catalog_search() RETURNS trigger
    LANGUAGE plpgsql SET search_path = pg_catalog
    AS $function$
    DECLARE document jsonb;
            tag_count integer;
    BEGIN
      NEW.search_vector_version := 2;
      IF NEW.normalized_entry_digest IS NULL OR NEW.normalized_entry_bytes IS NULL THEN
        NEW.search_display_name := NULL;
        NEW.search_description := NULL;
        NEW.search_tags := NULL;
        NEW.search_representative_queries := NULL;
        NEW.search_publisher := NULL;
        NEW.search_vector := NULL;
        RETURN NEW;
      END IF;
      document := convert_from(NEW.normalized_entry_bytes,'UTF8')::jsonb;
      NEW.search_display_name := coalesce(document->>'displayName','');
      NEW.search_description := coalesce(document->>'description','');
      SELECT count(*), coalesce(array_agg(tag ORDER BY tag) FILTER (WHERE char_length(tag)<=80), ARRAY[]::text[])
        INTO tag_count, NEW.search_tags
        FROM (SELECT DISTINCT lower(btrim(value) COLLATE pg_catalog.pg_c_utf8) COLLATE "C" AS tag
                FROM jsonb_array_elements_text(CASE WHEN jsonb_typeof(document->'tags')='array' THEN document->'tags' ELSE '[]'::jsonb END)
               WHERE btrim(value)<>'') AS declared;
      IF tag_count>100 THEN
        RAISE EXCEPTION 'source observation exceeds the distinct tag limit' USING ERRCODE='23514';
      END IF;
      SELECT coalesce(array_agg(value ORDER BY ordinality),ARRAY[]::text[])
        INTO NEW.search_representative_queries
        FROM jsonb_array_elements_text(CASE WHEN jsonb_typeof(document->'representativeQueries')='array' THEN document->'representativeQueries' ELSE '[]'::jsonb END) WITH ORDINALITY AS queries(value,ordinality);
      NEW.search_publisher := split_part(NEW.identifier,':',3);
      NEW.search_vector := %s.catalog_core_lexical_vector_v1(
        concat_ws(' ',NEW.identifier,NEW.search_display_name,NEW.search_description,
          array_to_string(NEW.search_tags,' '),array_to_string(NEW.search_representative_queries,' ')));
      RETURN NEW;
    END
    $function$
  $ddl$, schema_name);
END
$definitions$;
