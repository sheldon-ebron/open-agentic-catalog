package database

import (
	"context"
	"maps"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

const maxActiveRegistryPublications = 64

// PreviewRegistryReleaseWithdrawal includes retained active hosts absent from
// deployment configuration, just as the release write does.
func (p *PostgresRepository) PreviewRegistryReleaseWithdrawal(ctx context.Context, tenant, release string) ([]catalog.ReleaseWithdrawalSnapshot, error) {
	return withTenantRead(ctx, p.pool, tenant, func(tx pgx.Tx) ([]catalog.ReleaseWithdrawalSnapshot, error) {
		rows, err := tx.Query(ctx, `WITH active AS MATERIALIZED (
			SELECT id,host,generation,etag FROM publication_snapshots WHERE tenant_id=$1 AND document_family='mcp_registry' AND state='active' ORDER BY host,id LIMIT $2
		) SELECT active.id::text,active.host,active.generation,active.etag,
			CASE WHEN (SELECT count(*) FROM active)<$2 THEN s.document->'members' @> jsonb_build_array(jsonb_build_object('releaseId',$3::text)) ELSE false END
		FROM active JOIN publication_snapshots s ON s.tenant_id=$1 AND s.id=active.id ORDER BY active.host,active.id`, tenant, maxActiveRegistryPublications+1, release)
		if err != nil {
			return nil, translateError("select Registry withdrawal preview", err)
		}
		defer rows.Close()
		var total int
		var affected []catalog.ReleaseWithdrawalSnapshot
		for rows.Next() {
			var matches bool
			item := catalog.ReleaseWithdrawalSnapshot{Audience: string(publication.AudienceAnonymous), DocumentFamily: publication.RegistrySnapshotFamily}
			if err := rows.Scan(&item.SnapshotID, &item.Host, &item.Generation, &item.ETag, &matches); err != nil {
				return nil, translateError("scan Registry withdrawal preview", err)
			}
			total++
			if matches {
				affected = append(affected, item)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, translateError("read Registry withdrawal preview", err)
		}
		if total > maxActiveRegistryPublications {
			return nil, catalog.E(catalog.CodeWorkLimitExceeded, "Registry withdrawal preview exceeds its active publication limit")
		}
		return affected, nil
	})
}

// retireRegistryPublications joins the originating serializable write and uses
// retained membership, not current host configuration.
func retireRegistryPublications(ctx context.Context, tx pgx.Tx, origin audit.Record, priorReleaseOrDomain string, selectionHost ...string) error {
	const releaseMatch = `snapshot.document->'members' @> jsonb_build_array(jsonb_build_object('releaseId',$3::text))`
	predicate, subject := releaseMatch, origin.TargetID
	var cause string
	switch origin.Action {
	case "listing_release.published":
		subject, cause = priorReleaseOrDomain, "release_replaced"
	case "listing_release.retired":
		cause = "release_retired"
	case "listing_release.revoked":
		cause = "release_revoked"
	case "listing_release.superseded":
		cause = "release_superseded"
	case audit.ActionRegistrySelectionChanged:
		if len(selectionHost) != 1 || selectionHost[0] == "" {
			return catalog.E(catalog.CodeInternal, "Registry selection withdrawal requires its exact host")
		}
		subject, cause = priorReleaseOrDomain, "registry_selection_changed"
		predicate = releaseMatch + ` AND snapshot.host=$4`
	case "version_revision.validated":
		cause = "external_representation_revalidation_blocked"
		predicate = `snapshot.document->'members' @> jsonb_build_array(jsonb_build_object('versionRevisionId',$3::text))`
	case "publisher.publication_domain_revoked":
		cause = "publisher_domain_revoked"
		predicate = `EXISTS (
			SELECT 1 FROM jsonb_array_elements(snapshot.document->'members') member
			JOIN listing_releases release ON release.tenant_id=$1 AND release.id=(member->>'releaseId')::uuid
			JOIN listing_revisions revision ON revision.tenant_id=$1 AND revision.id=release.listing_revision_id
			JOIN catalog_listings listing ON listing.tenant_id=$1 AND listing.id=release.listing_id
			JOIN resources resource ON resource.tenant_id=$1 AND resource.id=listing.resource_id
			WHERE revision.publisher_id=$3::uuid AND split_part(resource.canonical_identifier,':',3)=$4
		)`
	default:
		return catalog.E(catalog.CodeInternal, "Registry withdrawal origin is invalid")
	}
	args := []any{origin.TenantID, maxActiveRegistryPublications + 1, subject}
	if origin.Action == "publisher.publication_domain_revoked" {
		args = append(args, priorReleaseOrDomain)
	} else if origin.Action == audit.ActionRegistrySelectionChanged {
		args = append(args, selectionHost[0])
	}
	rows, err := tx.Query(ctx, `
		WITH active AS MATERIALIZED (
			SELECT id,host,generation FROM publication_snapshots
			WHERE tenant_id=$1 AND document_family='mcp_registry' AND state='active'
			ORDER BY host,id LIMIT $2
		)
		SELECT active.id::text,active.host,active.generation,
			CASE WHEN (SELECT count(*) FROM active)<$2 THEN (`+predicate+`) ELSE false END
		FROM active JOIN publication_snapshots snapshot ON snapshot.tenant_id=$1 AND snapshot.id=active.id
		ORDER BY active.host,active.id`, args...)
	if err != nil {
		return translateError("select active Registry publications", err)
	}
	type activeSnapshot struct {
		id, host   string
		generation int64
		matches    bool
	}
	active, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (activeSnapshot, error) {
		var item activeSnapshot
		err := row.Scan(&item.id, &item.host, &item.generation, &item.matches)
		return item, err
	})
	if err != nil {
		return translateError("read active Registry publications", err)
	}
	if len(active) > maxActiveRegistryPublications {
		return catalog.E(catalog.CodeWorkLimitExceeded, "Registry withdrawal exceeds its active publication limit")
	}
	for _, snapshot := range active {
		if !snapshot.matches {
			continue
		}
		changed, err := tx.Exec(ctx, `
			UPDATE publication_snapshots SET state='retired',document=jsonb_set(document,'{state}','"retired"')
			WHERE tenant_id=$1 AND id=$2 AND document_family='mcp_registry' AND state='active'`, origin.TenantID, snapshot.id)
		if err != nil {
			return translateError("retire Registry publication", err)
		}
		if changed.RowsAffected() != 1 {
			return catalog.E(catalog.CodeConflict, "active Registry publication changed during withdrawal")
		}
		// Retain the original command and principal attribution. This storage-only
		// action is audit-only; the origin retains its own outbox notification.
		record := origin
		record.ID, err = (id.Generator{}).New(origin.At)
		if err != nil {
			return catalog.Wrap(catalog.CodeInternal, "create Registry withdrawal audit identifier", err)
		}
		record.Action, record.TargetType, record.TargetID = audit.ActionPublicationUnpublished, "publication_snapshot", snapshot.id
		record.BeforeDigest, record.AfterDigest = "", ""
		record.Details = maps.Clone(origin.Details)
		record.Details["facts"], err = audit.Facts(struct {
			Host                string `json:"host"`
			Generation          int64  `json:"generation"`
			Family              string `json:"documentFamily"`
			Cause               string `json:"cause"`
			OriginatingAction   string `json:"originatingAction"`
			OriginatingTargetID string `json:"originatingTargetId"`
			OriginatingAuditID  string `json:"originatingAuditId"`
		}{snapshot.host, snapshot.generation, publication.RegistrySnapshotFamily, cause, origin.Action, origin.TargetID, origin.ID})
		if err != nil {
			return catalog.Wrap(catalog.CodeInternal, "construct Registry withdrawal audit facts", err)
		}
		if err := insertAuditEvent(ctx, tx, record); err != nil {
			return err
		}
	}
	return nil
}
