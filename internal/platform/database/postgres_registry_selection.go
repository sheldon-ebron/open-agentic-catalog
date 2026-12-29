package database

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

const registrySelectionColumns = `listing_id::text,release_id::text,representation_id::text,digest,revision,selected`

func readRegistrySelection(ctx context.Context, tx pgx.Tx, tenant, host, listing string) (publication.RegistrySelection, error) {
	var result publication.RegistrySelection
	err := tx.QueryRow(ctx, `SELECT `+registrySelectionColumns+` FROM mcp_registry_selections WHERE tenant_id=$1 AND host=$2 AND listing_id=$3`, tenant, host, listing).
		Scan(&result.ListingID, &result.ReleaseID, &result.RepresentationID, &result.Digest, &result.Revision, &result.Selected)
	if errors.Is(err, pgx.ErrNoRows) {
		return publication.RegistrySelection{ListingID: listing}, nil
	}
	if err != nil {
		return publication.RegistrySelection{}, translateError("read Registry selection", err)
	}
	return result, nil
}

// RegistryReleaseRecord reads only the publication projection for an exact
// eligible release. The worker does not need private namespace or review data.
func (p *PostgresRepository) RegistryReleaseRecord(ctx context.Context, tenant, domain, releaseID string) (catalog.CatalogRecord, int64, error) {
	type qualified struct {
		record            catalog.CatalogRecord
		publisherRevision int64
	}
	result, err := withTenantRead(ctx, p.pool, tenant, func(tx pgx.Tx) (qualified, error) {
		var result qualified
		r := &result.record
		err := tx.QueryRow(ctx, `SELECT resource.canonical_identifier,resource.kind,listing.id::text,listing.current_release_id::text,release.id::text,release.listing_id::text,release.version_revision_id::text,release.listing_revision_id::text,release.state,publisher.revision
			FROM listing_releases release
			JOIN catalog_listings listing ON listing.tenant_id=$1 AND listing.id=release.listing_id AND listing.current_release_id=release.id
			JOIN resources resource ON resource.tenant_id=$1 AND resource.id=listing.resource_id AND resource.deleted_at IS NULL AND resource.kind='mcp_server'
			JOIN listing_revisions display ON display.tenant_id=$1 AND display.id=release.listing_revision_id AND display.visibility='public'
			JOIN publishers publisher ON publisher.tenant_id=$1 AND publisher.id=display.publisher_id
			JOIN review_submissions review ON review.tenant_id=$1 AND review.id=release.submission_id AND review.state='approved' AND review.listing_id=listing.id AND review.listing_revision_id=display.id AND review.version_revision_id=release.version_revision_id
			WHERE release.tenant_id=$1 AND release.id=$2 AND release.state='published' AND split_part(resource.canonical_identifier,':',3)=$3 AND $3=ANY(publisher.approved_publication_domains)`, tenant, releaseID, domain).Scan(&r.Resource.CanonicalIdentifier, &r.Resource.Kind, &r.Listing.ID, &r.Listing.CurrentReleaseID, &r.Release.ID, &r.Release.ListingID, &r.Release.VersionRevisionID, &r.Release.ListingRevisionID, &r.Release.State, &result.publisherRevision)
		if err != nil {
			return qualified{}, translateError("read eligible Registry release", err)
		}
		r.VersionRevision, r.Evidence, err = readVersionRevision(ctx, tx, tenant, r.Release.VersionRevisionID)
		if err != nil {
			return qualified{}, err
		}
		r.ListingRevision, err = readPublicationListingRevision(ctx, tx, tenant, r.Release.ListingRevisionID)
		return result, err
	})
	return result.record, result.publisherRevision, err
}

// recheckRegistryEligibility binds the prepared bytes to the exact current
// release, publisher approval and validation pointer in the write transaction.
// Serializable isolation also fences competing release and publisher changes.
func recheckRegistryEligibility(ctx context.Context, tx pgx.Tx, tenant, domain string, d catalog.RegistryDefinition) error {
	var matched bool
	var expiresAt *time.Time
	if !d.EvidenceExpiresAt.IsZero() {
		expiresAt = &d.EvidenceExpiresAt
	}
	err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM listing_releases release
		JOIN catalog_listings listing ON listing.tenant_id=$1 AND listing.id=release.listing_id AND listing.current_release_id=release.id
		JOIN resources resource ON resource.tenant_id=$1 AND resource.id=listing.resource_id AND resource.deleted_at IS NULL AND resource.kind='mcp_server'
		JOIN listing_revisions display ON display.tenant_id=$1 AND display.id=release.listing_revision_id AND display.visibility='public'
		JOIN publishers publisher ON publisher.tenant_id=$1 AND publisher.id=display.publisher_id
		JOIN resource_version_revisions version ON version.tenant_id=$1 AND version.id=release.version_revision_id
		JOIN review_submissions review ON review.tenant_id=$1 AND review.id=release.submission_id AND review.state='approved'
		JOIN representations rep ON rep.tenant_id=$1 AND rep.id=$6 AND rep.version_revision_id=version.id AND rep.content_digest=$7
		WHERE release.tenant_id=$1 AND release.id=$2 AND release.state='published' AND listing.id=$3 AND display.id=$4 AND version.id=$5
			AND split_part(resource.canonical_identifier,':',3)=$8 AND $8=ANY(publisher.approved_publication_domains) AND publisher.revision=$9
			AND coalesce((SELECT run.evidence_set_id FROM version_validation_runs run WHERE run.tenant_id=$1 AND run.version_revision_id=version.id ORDER BY run.run_number DESC LIMIT 1),version.evidence_set_id)=$10
			AND ($11::timestamptz IS NULL OR $11>clock_timestamp())
	)`, tenant, d.ReleaseID, d.ListingID, d.ListingRevisionID, d.VersionRevisionID, d.RepresentationID, d.Digest, domain, d.PublisherRevision, d.EvidenceID, expiresAt).Scan(&matched)
	if err != nil {
		return translateError("recheck Registry release eligibility", err)
	}
	if !matched {
		return catalog.E(catalog.CodePublicationNotReady, "Registry release eligibility changed")
	}
	return nil
}

func (p *PostgresRepository) PreviewRegistrySelection(ctx context.Context, host, domain string, definition catalog.RegistryDefinition, record audit.Record) (publication.RegistrySelection, error) {
	return withTenantTx(ctx, p.pool, record.TenantID, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) (publication.RegistrySelection, error) {
		if record.Action != audit.ActionRegistrySelectionPreviewed || record.TargetID != definition.VersionRevisionID {
			return publication.RegistrySelection{}, catalog.E(catalog.CodeInternal, "Registry preview audit does not match its revision")
		}
		if err := recheckRegistryEligibility(ctx, tx, record.TenantID, domain, definition); err != nil {
			return publication.RegistrySelection{}, err
		}
		selection, err := readRegistrySelection(ctx, tx, record.TenantID, host, definition.ListingID)
		if err != nil {
			return publication.RegistrySelection{}, err
		}
		if err = insertAuditEvent(ctx, tx, record); err != nil {
			return publication.RegistrySelection{}, err
		}
		return selection, nil
	})
}

func (p *PostgresRepository) SaveRegistrySelection(ctx context.Context, host, domain string, input publication.RegistrySelection, definition catalog.RegistryDefinition, record audit.Record) (publication.RegistrySelection, error) {
	return withTenantTx(ctx, p.pool, record.TenantID, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) (publication.RegistrySelection, error) {
		tenant := record.TenantID
		if record.Action != audit.ActionRegistrySelectionChanged || record.TargetID != input.ListingID {
			return publication.RegistrySelection{}, catalog.E(catalog.CodeInternal, "Registry selection audit does not match its Listing")
		}
		current, err := readRegistrySelection(ctx, tx, tenant, host, input.ListingID)
		if err != nil {
			return publication.RegistrySelection{}, err
		}
		if input.Revision != current.Revision {
			return publication.RegistrySelection{}, catalog.E(catalog.CodePreconditionFailed, "Registry selection revision changed")
		}
		if input.Selected {
			if definition.ListingID != input.ListingID || definition.ReleaseID != input.ReleaseID || definition.RepresentationID != input.RepresentationID || definition.Digest != input.Digest {
				return publication.RegistrySelection{}, catalog.E(catalog.CodeInternal, "Registry selection does not match its prepared distribution")
			}
			if err := recheckRegistryEligibility(ctx, tx, tenant, domain, definition); err != nil {
				return publication.RegistrySelection{}, err
			}
		} else if !current.Selected || current.ReleaseID != input.ReleaseID || current.RepresentationID != input.RepresentationID || current.Digest != input.Digest {
			return publication.RegistrySelection{}, catalog.E(catalog.CodePreconditionFailed, "Registry selection does not match the current binding")
		}
		var changed int64
		if current.Revision == 0 {
			tag, err := tx.Exec(ctx, `INSERT INTO mcp_registry_selections(tenant_id,host,listing_id,release_id,representation_id,digest,revision,selected) VALUES ($1,$2,$3,$4,$5,$6,1,true) ON CONFLICT DO NOTHING`, tenant, host, input.ListingID, input.ReleaseID, input.RepresentationID, input.Digest)
			if err != nil {
				return publication.RegistrySelection{}, translateError("insert Registry selection", err)
			}
			changed = tag.RowsAffected()
		} else {
			tag, err := tx.Exec(ctx, `UPDATE mcp_registry_selections SET release_id=$4,representation_id=$5,digest=$6,selected=$7,revision=revision+1 WHERE tenant_id=$1 AND host=$2 AND listing_id=$3 AND revision=$8`, tenant, host, input.ListingID, input.ReleaseID, input.RepresentationID, input.Digest, input.Selected, input.Revision)
			if err != nil {
				return publication.RegistrySelection{}, translateError("update Registry selection", err)
			}
			changed = tag.RowsAffected()
		}
		if changed != 1 {
			return publication.RegistrySelection{}, catalog.E(catalog.CodePreconditionFailed, "Registry selection revision changed")
		}
		if err := insertAuditEvent(ctx, tx, record); err != nil {
			return publication.RegistrySelection{}, err
		}
		if current.Selected && (!input.Selected || input.ReleaseID != current.ReleaseID || input.RepresentationID != current.RepresentationID || input.Digest != current.Digest) {
			if err := retireRegistryPublications(ctx, tx, record, current.ReleaseID, host); err != nil {
				return publication.RegistrySelection{}, err
			}
		}
		input.Revision++
		return input, nil
	})
}
