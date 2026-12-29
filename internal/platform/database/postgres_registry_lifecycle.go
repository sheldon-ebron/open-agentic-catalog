package database

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

func selectedRegistryBindings(ctx context.Context, tx pgx.Tx, tenant, host string) ([]publication.RegistrySelection, error) {
	rows, err := tx.Query(ctx, `SELECT `+registrySelectionColumns+` FROM mcp_registry_selections WHERE tenant_id=$1 AND host=$2 AND selected ORDER BY listing_id LIMIT $3`, tenant, host, catalog.MaxPublicationRecords+1)
	if err != nil {
		return nil, translateError("select Registry bindings", err)
	}
	bindings, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (publication.RegistrySelection, error) {
		var item publication.RegistrySelection
		err := row.Scan(&item.ListingID, &item.ReleaseID, &item.RepresentationID, &item.Digest, &item.Revision, &item.Selected)
		return item, err
	})
	if err != nil {
		return nil, translateError("read Registry bindings", err)
	}
	if len(bindings) > catalog.MaxPublicationRecords {
		return nil, catalog.E(catalog.CodeWorkLimitExceeded, "Registry selection count exceeds the publication limit")
	}
	return bindings, nil
}

func (p *PostgresRepository) ReadRegistryBuildInputs(ctx context.Context, tenant, host string) (publication.RegistryBuildInputs, error) {
	return withTenantRead(ctx, p.pool, tenant, func(tx pgx.Tx) (publication.RegistryBuildInputs, error) {
		var input publication.RegistryBuildInputs
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(generation),0)+1 FROM publication_snapshots WHERE tenant_id=$1 AND host=$2 AND document_family='mcp_registry'`, tenant, host).Scan(&input.Generation); err != nil {
			return input, translateError("read next Registry generation", err)
		}
		var err error
		input.Selections, err = selectedRegistryBindings(ctx, tx, tenant, host)
		return input, err
	})
}

func (p *PostgresRepository) ReadRegistrySnapshot(ctx context.Context, tenant, host, id string) (publication.RegistrySnapshot, error) {
	return withTenantRead(ctx, p.pool, tenant, func(tx pgx.Tx) (publication.RegistrySnapshot, error) {
		var raw []byte
		query := `SELECT document FROM publication_snapshots WHERE tenant_id=$1 AND host=$2 AND id=$3 AND document_family='mcp_registry'`
		args := []any{tenant, host, id}
		if id == "active" {
			query = `SELECT document FROM publication_snapshots WHERE tenant_id=$1 AND host=$2 AND document_family='mcp_registry' AND state='active'`
			args = args[:2]
		}
		if err := tx.QueryRow(ctx, query, args...).Scan(&raw); err != nil {
			return publication.RegistrySnapshot{}, translateError("read Registry snapshot", err)
		}
		snapshot, err := publication.DecodeRegistrySnapshot(raw)
		if err != nil {
			return publication.RegistrySnapshot{}, catalog.Wrap(catalog.CodeInternal, "decode retained Registry snapshot", err)
		}
		return snapshot, nil
	})
}

func (p *PostgresRepository) InsertRegistryCandidate(ctx context.Context, snapshot publication.RegistrySnapshot, domain string, expected []publication.RegistrySelection, proofs []catalog.RegistryDefinition, record audit.Record) error {
	lease, ok := identity.InternalLeaseFrom(ctx)
	if !ok || lease.JobID != snapshot.ID || lease.TenantID != snapshot.TenantID || lease.Kind != "publication.generate" {
		return catalog.E(catalog.CodeForbidden, "Registry candidate requires the exact claimed publication Job")
	}
	if record.TenantID != snapshot.TenantID || record.TargetID != snapshot.ID || record.Action != audit.ActionRegistryCandidateCreated || snapshot.State != publication.SnapshotCandidate || len(expected) != len(proofs) || len(proofs) != len(snapshot.Members) {
		return catalog.E(catalog.CodeInternal, "Registry candidate does not match its selection or audit")
	}
	document, err := json.Marshal(snapshot)
	if err != nil {
		return catalog.Wrap(catalog.CodeInternal, "encode Registry candidate", err)
	}
	if err = publication.ValidateEncodedSnapshotBounds(document); err != nil {
		return err
	}
	_, err = withTenantTx(ctx, p.pool, snapshot.TenantID, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) (struct{}, error) {
		var exact int
		err := tx.QueryRow(ctx, `SELECT 1 FROM jobs WHERE tenant_id=$1 AND id=$2 AND lease_owner=$3 AND attempt=$4 AND kind='publication.generate' AND state='running' AND NOT cancellation_requested AND lease_expires_at>clock_timestamp() AND payload_version=1 AND payload->>'host'=$5 AND payload->>'family'='mcp_registry'`, snapshot.TenantID, snapshot.ID, lease.Owner, lease.Attempt, snapshot.Host).Scan(&exact)
		if errors.Is(err, pgx.ErrNoRows) {
			return struct{}{}, catalog.E(catalog.CodeForbidden, "claimed Registry Job is no longer current")
		}
		if err != nil {
			return struct{}{}, translateError("check Registry Job binding", err)
		}
		current, err := selectedRegistryBindings(ctx, tx, snapshot.TenantID, snapshot.Host)
		if err != nil {
			return struct{}{}, err
		}
		if !slices.Equal(current, expected) {
			return struct{}{}, catalog.E(catalog.CodePublicationNotReady, "Registry selections changed during construction")
		}
		for _, proof := range proofs {
			if err := recheckRegistryEligibility(ctx, tx, snapshot.TenantID, domain, proof); err != nil {
				return struct{}{}, err
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO publication_snapshots(id,tenant_id,host,document_family,profile_id,generation,state,etag,document,created_at) VALUES ($1,$2,$3,'mcp_registry',$4,$5,'candidate',$6,$7,$8)`, snapshot.ID, snapshot.TenantID, snapshot.Host, snapshot.RegistryProfile, snapshot.Generation, snapshot.ETag, document, snapshot.CreatedAt)
		if err != nil {
			return struct{}{}, translateError("insert Registry candidate", err)
		}
		return struct{}{}, insertAuditEvent(ctx, tx, record)
	})
	return err
}

func (p *PostgresRepository) TransitionRegistrySnapshot(ctx context.Context, snapshot publication.RegistrySnapshot, domain, expectedActive string, proofs []catalog.RegistryDefinition, record audit.Record) error {
	tenant, host := snapshot.TenantID, snapshot.Host
	if record.TenantID != tenant || record.TargetID != snapshot.ID {
		return catalog.E(catalog.CodeInternal, "Registry transition audit does not match the snapshot")
	}
	unpublish := record.Action == audit.ActionRegistryUnpublished
	if !unpublish && (len(proofs) != len(snapshot.Members) || record.Action != audit.ActionRegistryActivated && record.Action != audit.ActionRegistryRolledBack) {
		return catalog.E(catalog.CodeInternal, "Registry activation requires exact member proofs")
	}
	_, err := withTenantTx(ctx, p.pool, tenant, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) (struct{}, error) {
		if unpublish {
			if err := lockTenantState(ctx, tx, tenant, "lock tenant Registry publication state"); err != nil {
				return struct{}{}, err
			}
		} else if err := lockTenantPublicationActivation(ctx, tx, tenant); err != nil {
			return struct{}{}, err
		}
		var active string
		err := tx.QueryRow(ctx, `SELECT id::text FROM publication_snapshots WHERE tenant_id=$1 AND host=$2 AND document_family='mcp_registry' AND state='active'`, tenant, host).Scan(&active)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return struct{}{}, translateError("read active Registry identity", err)
		}
		if active != expectedActive {
			return struct{}{}, catalog.E(catalog.CodePreconditionFailed, "active Registry identity changed")
		}
		if !unpublish {
			if active == "" {
				var atLimit bool
				err = tx.QueryRow(ctx, `SELECT count(*) >= $2 FROM (SELECT 1 FROM publication_snapshots WHERE tenant_id=$1 AND document_family='mcp_registry' AND state='active' LIMIT $2) limited`, tenant, maxActiveRegistryPublications).Scan(&atLimit)
				if err != nil {
					return struct{}{}, translateError("check active Registry limit", err)
				}
				if atLimit {
					return struct{}{}, catalog.E(catalog.CodeWorkLimitExceeded, "active Registry publication limit reached")
				}
			}
			selected, err := selectedRegistryBindings(ctx, tx, tenant, host)
			if err != nil {
				return struct{}{}, err
			}
			if len(selected) != len(proofs) {
				return struct{}{}, catalog.E(catalog.CodePublicationNotReady, "Registry selection set changed")
			}
			byListing := make(map[string]publication.RegistrySelection, len(selected))
			for _, item := range selected {
				byListing[item.ListingID] = item
			}
			for _, proof := range proofs {
				item := byListing[proof.ListingID]
				if item.ReleaseID != proof.ReleaseID || item.RepresentationID != proof.RepresentationID || item.Digest != proof.Digest {
					return struct{}{}, catalog.E(catalog.CodePublicationNotReady, "Registry selection binding changed")
				}
				if err := recheckRegistryEligibility(ctx, tx, tenant, domain, proof); err != nil {
					return struct{}{}, err
				}
			}
		}
		if active != "" {
			changed, err := tx.Exec(ctx, `UPDATE publication_snapshots SET state='retired',document=jsonb_set(document,'{state}','"retired"') WHERE tenant_id=$1 AND host=$2 AND id=$3 AND document_family='mcp_registry' AND state='active'`, tenant, host, active)
			if err != nil {
				return struct{}{}, translateError("retire active Registry snapshot", err)
			}
			if changed.RowsAffected() != 1 {
				return struct{}{}, catalog.E(catalog.CodePreconditionFailed, "active Registry identity changed")
			}
		}
		if !unpublish {
			at := record.At.UTC().Truncate(time.Microsecond)
			changed, err := tx.Exec(ctx, `UPDATE publication_snapshots SET state='active',activated_at=$4,document=jsonb_set(jsonb_set(document,'{state}','"active"'),'{activatedAt}',to_jsonb($4::timestamptz)) WHERE tenant_id=$1 AND host=$2 AND id=$3 AND document_family='mcp_registry' AND state=$5 AND etag=$6 AND activated_at IS NOT DISTINCT FROM $7`, tenant, host, snapshot.ID, at, snapshot.State, snapshot.ETag, snapshot.ActivatedAt)
			if err != nil {
				return struct{}{}, translateError("activate Registry snapshot", err)
			}
			if changed.RowsAffected() != 1 {
				return struct{}{}, catalog.E(catalog.CodePreconditionFailed, "Registry snapshot changed")
			}
		}
		return struct{}{}, insertAuditEvent(ctx, tx, record)
	})
	return err
}
