package database

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
)

// registryFinalizationFenceKey requires a current lease at admission without
// locking it until publication. Only the standalone Registry commit sets it.
type registryFinalizationFenceKey struct{}

// registryClaim locks the job in the same transaction as the checkpoint write.
// A concurrent cancellation or replacement claim cannot race the durable write.
func registryClaim(ctx context.Context, tx pgx.Tx, source federation.Source) (identity.InternalLease, error) {
	lease, ok := identity.InternalLeaseFrom(ctx)
	if !ok || lease.Kind != "source.sync" || lease.TenantID != source.TenantID || lease.Target != source.ID {
		return lease, catalog.E(catalog.CodeForbidden, "Registry checkpoint requires the current source Job")
	}
	var owned string
	err := tx.QueryRow(ctx, `SELECT id::text FROM jobs
	 WHERE tenant_id=$1 AND id=$2 AND kind='source.sync' AND state='running'
	 AND payload_version=2 AND payload->>'sourceId'=$3 AND payload->>'sourceRevision'=($4::bigint)::text
	 AND lease_owner=$5 AND attempt=$6 AND lease_expires_at>clock_timestamp() AND NOT cancellation_requested
	 FOR UPDATE`, lease.TenantID, lease.JobID, source.ID, source.Revision, lease.Owner, lease.Attempt).Scan(&owned)
	if errors.Is(err, pgx.ErrNoRows) {
		return lease, catalog.E(catalog.CodePreconditionFailed, "Registry checkpoint Job lease is no longer current")
	}
	return lease, translateError("verify Registry checkpoint Job lease", err)
}

func registryCheckpointTx[T any](ctx context.Context, store *PostgresFederationStore, source federation.Source, apply func(pgx.Tx, identity.InternalLease) (T, error)) (T, error) {
	return withTenantTx(ctx, store.repository.pool, source.TenantID, pgx.TxOptions{}, func(tx pgx.Tx) (T, error) {
		var zero T
		current, err := readFederationSource(ctx, tx, source.TenantID, source.ID, true)
		if err != nil {
			return zero, err
		}
		if current.Revision != source.Revision || current.Status != federation.SourceActive && current.Status != federation.SourceError {
			return zero, catalog.E(catalog.CodePreconditionFailed, "Registry checkpoint source revision or status changed")
		}
		lease, err := registryClaim(ctx, tx, source)
		if err != nil {
			return zero, err
		}
		return apply(tx, lease)
	})
}

func (p *PostgresFederationStore) HasRegistryCheckpoint(ctx context.Context, source federation.Source) (bool, error) {
	return registryCheckpointTx(ctx, p, source, func(tx pgx.Tx, lease identity.InternalLease) (bool, error) {
		var exists bool
		err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM source_registry_runs WHERE tenant_id=$1 AND job_id=$2)", lease.TenantID, lease.JobID).Scan(&exists)
		return exists, translateError("check Registry checkpoint", err)
	})
}

func (p *PostgresFederationStore) OpenRegistryCheckpoint(ctx context.Context, source federation.Source, initial federation.RegistryCheckpoint) (federation.RegistryCheckpoint, error) {
	return registryCheckpointTx(ctx, p, source, func(tx pgx.Tx, lease identity.InternalLease) (federation.RegistryCheckpoint, error) {
		if _, err := tx.Exec(ctx, `INSERT INTO source_registry_runs
		 (tenant_id,job_id,source_id,source_revision,snapshot_id,binding_digest,started_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (tenant_id,job_id) DO NOTHING`,
			lease.TenantID, lease.JobID, source.ID, source.Revision, initial.SnapshotID, initial.BindingDigest, initial.StartedAt); err != nil {
			return federation.RegistryCheckpoint{}, translateError("open Registry checkpoint", err)
		}
		var checkpoint federation.RegistryCheckpoint
		err := tx.QueryRow(ctx, `SELECT snapshot_id::text,binding_digest,started_at,next_token,pages,requests,observed,expected_total,terminal
		 FROM source_registry_runs WHERE tenant_id=$1 AND job_id=$2 AND source_id=$3 AND source_revision=$4 AND binding_digest=$5`,
			lease.TenantID, lease.JobID, source.ID, source.Revision, initial.BindingDigest).Scan(&checkpoint.SnapshotID, &checkpoint.BindingDigest,
			&checkpoint.StartedAt, &checkpoint.NextToken, &checkpoint.Pages, &checkpoint.Requests, &checkpoint.Observed, &checkpoint.ExpectedTotal, &checkpoint.Terminal)
		if errors.Is(err, pgx.ErrNoRows) {
			return federation.RegistryCheckpoint{}, catalog.E(catalog.CodePreconditionFailed, "Registry checkpoint authority or request identity changed")
		}
		return checkpoint, translateError("read Registry checkpoint", err)
	})
}

func (p *PostgresFederationStore) ReserveRegistryRequest(ctx context.Context, source federation.Source, checkpoint federation.RegistryCheckpoint) error {
	_, err := registryCheckpointTx(ctx, p, source, func(tx pgx.Tx, lease identity.InternalLease) (struct{}, error) {
		tag, err := tx.Exec(ctx, `UPDATE source_registry_runs SET requests=requests+1
		 WHERE tenant_id=$1 AND job_id=$2 AND binding_digest=$3 AND pages=$4 AND requests=$5
		 AND NOT terminal AND requests<$6 AND failures<$7 AND started_at>clock_timestamp()-interval '30 minutes'`,
			lease.TenantID, lease.JobID, checkpoint.BindingDigest, checkpoint.Pages, checkpoint.Requests,
			federation.MaxResumableRegistryRequests, federation.MaxRegistryConsecutiveFailures)
		if err != nil {
			return struct{}{}, translateError("reserve Registry List request", err)
		}
		if tag.RowsAffected() != 1 {
			return struct{}{}, catalog.E(catalog.CodeWorkLimitExceeded, "Registry checkpoint request, retry or age limit was reached")
		}
		return struct{}{}, nil
	})
	return err
}

// DeferRegistryRequest records retry accounting and releases the Job together.
// An expired waiting window exhausts the durable budget even if the worker
// stops before it records the terminal Job outcome.
func (p *PostgresFederationStore) DeferRegistryRequest(ctx context.Context, source federation.Source, checkpoint federation.RegistryCheckpoint, now, deadline time.Time, retryAfter time.Duration) (time.Duration, error) {
	return registryCheckpointTx(ctx, p, source, func(tx pgx.Tx, lease identity.InternalLease) (time.Duration, error) {
		var failures int
		err := tx.QueryRow(ctx, `UPDATE source_registry_runs SET failures=failures+1
		 WHERE tenant_id=$1 AND job_id=$2 AND binding_digest=$3 AND pages=$4 AND requests=$5
		   AND NOT terminal AND failures<$6 RETURNING failures`,
			lease.TenantID, lease.JobID, checkpoint.BindingDigest, checkpoint.Pages, checkpoint.Requests,
			federation.MaxRegistryConsecutiveFailures).Scan(&failures)
		if err != nil {
			return 0, translateError("retain Registry retry accounting", err)
		}
		if failures == federation.MaxRegistryConsecutiveFailures {
			return 0, nil
		}
		delay := max(time.Second<<failures, retryAfter)
		due := now.Add(delay)
		if !due.Before(deadline) {
			_, err := tx.Exec(ctx, "UPDATE source_registry_runs SET failures=$3 WHERE tenant_id=$1 AND job_id=$2",
				lease.TenantID, lease.JobID, federation.MaxRegistryConsecutiveFailures)
			return 0, translateError("exhaust Registry retry budget", err)
		}
		if _, err := continueSourceSync(ctx, tx, lease.TenantID, lease.JobID, lease.Owner, lease.Attempt, now, due); err != nil {
			return 0, err
		}
		return delay, nil
	})
}

// Staging retains the same observation projection plus the private fields that
// the public observation JSON intentionally omits. Byte slices preserve exact
// source documents through round trips rather than JSONB normalization.
type stagedRegistryMember struct {
	federation.Observation
	Raw         []byte                           `json:"raw"`
	Normalized  []byte                           `json:"normalized,omitempty"`
	Artwork     []byte                           `json:"artwork,omitempty"`
	Ratings     []byte                           `json:"ratings,omitempty"`
	Display     string                           `json:"display"`
	Description string                           `json:"description,omitempty"`
	Publisher   string                           `json:"publisher,omitempty"`
	Tags        []string                         `json:"searchTags,omitempty"`
	Queries     []string                         `json:"searchQueries,omitempty"`
	Occurrence  federation.ObservationOccurrence `json:"occurrence"`
}

func registryMembersJSON(members []federation.Observation) ([]byte, error) {
	staged := make([]stagedRegistryMember, 0, len(members))
	for _, member := range members {
		staged = append(staged, stagedRegistryMember{Observation: member,
			Raw: member.RawEntry, Normalized: member.NormalizedEntry, Artwork: member.ArtworkMetadata, Ratings: member.RatingsMetadata,
			Display: member.SearchDisplayName, Description: member.SearchDescription, Publisher: member.SearchPublisher,
			Tags: member.SearchTags, Queries: member.SearchQueries, Occurrence: member.Occurrence})
	}
	return json.Marshal(staged)
}

func registryDuplicateKeys(keys []string) bool {
	seen := make(map[string]bool, len(keys))
	for _, key := range keys {
		if seen[key] {
			return true
		}
		seen[key] = true
	}
	return false
}

func (p *PostgresFederationStore) SaveRegistryPage(ctx context.Context, source federation.Source, checkpoint federation.RegistryCheckpoint, page federation.RegistryCheckpointPage) error {
	if page.Number != checkpoint.Pages+1 || page.Observed < 0 || page.Observed > 100 || len(page.Members) > page.Observed || len(page.ExactDigests) != page.Observed {
		return catalog.E(catalog.CodeInvalidArgument, "Registry List page accounting is invalid")
	}
	for _, digests := range [][]string{page.ExactDigests, page.CanonicalDigests, page.NormalizedDigests} {
		if registryDuplicateKeys(digests) {
			return catalog.E(catalog.CodeInvalidArgument, "Registry List repeated a member")
		}
	}
	members, err := registryMembersJSON(page.Members)
	if err != nil || len(members) > 4<<20 {
		return catalog.E(catalog.CodeWorkLimitExceeded, "Registry List page exceeds retained staging budget")
	}
	evidence, err := json.Marshal(page.Evidence)
	if err != nil {
		return err
	}
	storedBytes := len(members) + len(evidence) + len(page.NextToken) + 71*(len(page.ExactDigests)+len(page.CanonicalDigests)+len(page.NormalizedDigests))
	_, err = registryCheckpointTx(ctx, p, source, func(tx pgx.Tx, lease identity.InternalLease) (struct{}, error) {
		var zero struct{}
		var duplicate bool
		var tokenDigest string
		if page.NextToken != "" {
			tokenDigest = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(page.NextToken)))
		}
		err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM source_registry_pages
		 WHERE tenant_id=$1 AND job_id=$2 AND (next_token_digest=nullif($3,'') OR exact_digests && $4 OR canonical_digests && $5 OR normalized_digests && $6))`,
			lease.TenantID, lease.JobID, tokenDigest, page.ExactDigests, page.CanonicalDigests, page.NormalizedDigests).Scan(&duplicate)
		if err != nil {
			return zero, translateError("check Registry List page uniqueness", err)
		}
		if duplicate {
			return zero, catalog.E(catalog.CodeInvalidArgument, "Registry List repeated a continuation or member")
		}
		tag, err := tx.Exec(ctx, `UPDATE source_registry_runs
		 SET pages=pages+1, observed=observed+$6, expected_total=$7, next_token=$8, terminal=($8=''), stored_bytes=stored_bytes+$9, failures=0
		 WHERE tenant_id=$1 AND job_id=$2 AND binding_digest=$3 AND pages=$4 AND requests=$5 AND NOT terminal
		 AND started_at>clock_timestamp()-interval '30 minutes' AND stored_bytes+$9<=$10`,
			lease.TenantID, lease.JobID, checkpoint.BindingDigest, checkpoint.Pages, checkpoint.Requests,
			page.Observed, page.ExpectedTotal, page.NextToken, storedBytes, federation.MaxRegistryStagedBytes)
		if err != nil {
			return zero, translateError("advance Registry checkpoint", err)
		}
		if tag.RowsAffected() != 1 {
			return zero, catalog.E(catalog.CodeWorkLimitExceeded, "Registry checkpoint changed or reached its staging or age limit")
		}
		_, err = tx.Exec(ctx, `INSERT INTO source_registry_pages
		 (tenant_id,job_id,page_number,next_token_digest,exact_digests,canonical_digests,normalized_digests,evidence,members)
		 VALUES ($1,$2,$3,nullif($4,''),coalesce($5::text[],'{}'),coalesce($6::text[],'{}'),coalesce($7::text[],'{}'),$8,$9)`,
			lease.TenantID, lease.JobID, page.Number, tokenDigest, page.ExactDigests, page.CanonicalDigests, page.NormalizedDigests, evidence, members)
		return zero, translateError("stage Registry List page", err)
	})
	return err
}

func (p *PostgresFederationStore) LoadRegistrySnapshot(ctx context.Context, source federation.Source, checkpoint federation.RegistryCheckpoint) ([]federation.Observation, []federation.RetrievalEvidence, error) {
	lease, ok := identity.InternalLeaseFrom(ctx)
	if !ok || lease.Kind != "source.sync" || lease.TenantID != source.TenantID || lease.Target != source.ID || !checkpoint.Terminal || checkpoint.Pages < 1 || checkpoint.Pages > federation.MaxResumableRegistryPages {
		return nil, nil, catalog.E(catalog.CodeForbidden, "Registry snapshot requires current terminal Job evidence")
	}
	type retained struct {
		members    []federation.Observation
		retrievals []federation.RetrievalEvidence
	}
	result, err := withTenantRead(ctx, p.repository.pool, source.TenantID, func(tx pgx.Tx) (retained, error) {
		var result retained
		rows, err := tx.Query(ctx, `SELECT page_number,evidence,members FROM source_registry_pages page
		 JOIN source_registry_runs run USING (tenant_id,job_id)
		 WHERE page.tenant_id=$1 AND page.job_id=$2 AND run.binding_digest=$3 AND run.terminal AND NOT run.committed
		 ORDER BY page_number LIMIT $4`, lease.TenantID, lease.JobID, checkpoint.BindingDigest, checkpoint.Pages+1)
		if err != nil {
			return result, translateError("read ordered Registry staging pages", err)
		}
		defer rows.Close()
		stored := 0
		for rows.Next() {
			var page int
			var evidence, raw []byte
			if err := rows.Scan(&page, &evidence, &raw); err != nil {
				return result, translateError("read staged Registry snapshot page", err)
			}
			stored += len(raw) + len(evidence)
			var retrieval federation.RetrievalEvidence
			var members []stagedRegistryMember
			if page != len(result.retrievals)+1 || stored > federation.MaxRegistryStagedBytes || json.Unmarshal(evidence, &retrieval) != nil || json.Unmarshal(raw, &members) != nil || len(members) > 100 || len(result.members)+len(members) > checkpoint.Observed {
				return result, catalog.E(catalog.CodeDependencyUnavailable, "Registry staging page evidence is inconsistent")
			}
			result.retrievals = append(result.retrievals, retrieval)
			for _, staged := range members {
				member := staged.Observation
				member.SnapshotID, member.Occurrence = checkpoint.SnapshotID, staged.Occurrence
				member.RawEntry, member.NormalizedEntry, member.ArtworkMetadata, member.RatingsMetadata = staged.Raw, staged.Normalized, staged.Artwork, staged.Ratings
				member.SearchDisplayName, member.SearchDescription, member.SearchPublisher = staged.Display, staged.Description, staged.Publisher
				member.SearchTags, member.SearchQueries = staged.Tags, staged.Queries
				result.members = append(result.members, member)
			}
		}
		return result, translateError("iterate Registry staging pages", rows.Err())
	})
	return result.members, result.retrievals, err
}

// completeRegistryJob retains the terminal checkpoint and clears private pages
// while the caller owns the source lock. Acquire the Job lock after pruning so
// heartbeat and cancellation can proceed during the heavier database work.
func completeRegistryJob(ctx context.Context, tx pgx.Tx, source federation.Source, snapshot federation.Snapshot) error {
	lease, ok := identity.InternalLeaseFrom(ctx)
	if !ok || lease.Kind != "source.sync" || lease.TenantID != source.TenantID || lease.Target != source.ID {
		return catalog.E(catalog.CodeForbidden, "Registry completion requires the current source Job")
	}
	tag, err := tx.Exec(ctx, `UPDATE source_registry_runs SET committed=true
	 WHERE tenant_id=$1 AND job_id=$2 AND source_id=$3 AND source_revision=$4 AND snapshot_id=$5
	 AND terminal AND NOT committed AND pages=$6 AND started_at>clock_timestamp()-interval '30 minutes'`,
		lease.TenantID, lease.JobID, source.ID, source.Revision, snapshot.ID, len(snapshot.Retrievals))
	if err != nil {
		return translateError("commit Registry checkpoint receipt", err)
	}
	if tag.RowsAffected() != 1 {
		return catalog.E(catalog.CodePreconditionFailed, "Registry checkpoint is no longer eligible for completion")
	}
	if _, err := tx.Exec(ctx, `DELETE FROM source_registry_pages WHERE tenant_id=$1 AND job_id=$2`, lease.TenantID, lease.JobID); err != nil {
		return translateError("remove finalized private Registry staging pages", err)
	}
	result, err := json.Marshal(jobs.SnapshotReference{ID: snapshot.ID, SourceID: snapshot.SourceID, State: string(snapshot.State)})
	if err != nil {
		return err
	}
	// Acquire the Job lock only at the visibility boundary. Cancellation or
	// replacement before this point rolls back the entire transaction.
	if _, err := registryClaim(ctx, tx, source); err != nil {
		return err
	}
	tag, err = tx.Exec(ctx, `UPDATE jobs SET state='succeeded',progress=100,result=$4,
	 lease_owner=NULL,lease_expires_at=NULL,updated_at=greatest(updated_at,$5)
	 WHERE tenant_id=$1 AND id=$2 AND kind='source.sync' AND state='running' AND attempt=$3
	 AND lease_owner=$6 AND lease_expires_at>clock_timestamp() AND NOT cancellation_requested
	 AND payload_version=2 AND payload->>'sourceId'=$7 AND payload->>'sourceRevision'=($8::bigint)::text
	 AND EXISTS (SELECT 1 FROM source_registry_runs WHERE tenant_id=$1 AND job_id=$2
	   AND committed AND started_at<=$5 AND started_at>clock_timestamp()-interval '30 minutes')`,
		lease.TenantID, lease.JobID, lease.Attempt, result, *snapshot.CompletedAt, lease.Owner, source.ID, source.Revision)
	if err != nil {
		return translateError("complete Registry synchronization Job", err)
	}
	if tag.RowsAffected() != 1 {
		return catalog.E(catalog.CodePreconditionFailed, "Registry Job lease, cancellation, or finalization deadline changed")
	}
	return nil
}

const sourceObservationUpsertSQL = `
	        INSERT INTO observations(id,tenant_id,source_id,snapshot_id,source_key,identifier,version,version_present,kind,media_type,completeness,compatibility,semantic_digest,identity_digest,exact_entry_digest,normalized_entry_digest,normalization_profile,raw_entry_bytes,normalized_entry_bytes,freshness,first_seen_at,last_seen_at,search_display_name,search_description,search_tags,search_representative_queries,search_publisher,search_vector,artwork_metadata,ratings_metadata)
	        VALUES ($1,$2,$3,$4,$5,nullif($6,''),CASE WHEN $8 THEN $7 ELSE NULL END,$8,nullif($9,''),nullif($10,''),$11,$12,$13,$13,$14,nullif($15,''),nullif($16,''),$17,$18,$19,$20,$21,
	          CASE WHEN $15<>'' THEN $22 ELSE NULL END,CASE WHEN $15<>'' THEN $23 ELSE NULL END,CASE WHEN $15<>'' THEN $24::text[] ELSE NULL END,CASE WHEN $15<>'' THEN $25::text[] ELSE NULL END,CASE WHEN $15<>'' THEN $26 ELSE NULL END,
	          CASE WHEN $15<>'' THEN catalog_core_lexical_vector_v1($6) || catalog_core_lexical_vector_v1($22) || catalog_core_lexical_vector_v1($23) || catalog_core_lexical_vector_v1(array_to_string($24::text[],' ')) || catalog_core_lexical_vector_v1(array_to_string($25::text[],' ')) ELSE NULL END,$28,$29)
	        ON CONFLICT (tenant_id,source_id,source_key,semantic_digest) DO UPDATE SET
	          freshness=CASE WHEN excluded.freshness=$27 THEN excluded.freshness ELSE observations.freshness END,
	          last_seen_at=GREATEST(observations.last_seen_at,excluded.last_seen_at),
 artwork_metadata=excluded.artwork_metadata,ratings_metadata=excluded.ratings_metadata
	        RETURNING id::text`

func sourceObservationInsertArguments(observation federation.Observation) ([]any, error) {
	compatibility, err := json.Marshal(observation.Compatibility)
	if err != nil {
		return nil, catalog.Wrap(catalog.CodeInternal, "encode observation compatibility", err)
	}
	return []any{observation.ID, observation.TenantID, observation.SourceID, observation.SnapshotID, observation.SourceKey, observation.Identifier,
		observation.Version, observation.VersionPresent, observation.Kind, observation.MediaType, observation.Completeness, compatibility,
		observation.IdentityDigest, observation.ExactEntryDigest, observation.NormalizedEntryDigest, observation.NormalizationProfile, observation.RawEntry, observation.NormalizedEntry, observation.Freshness, observation.FirstSeenAt, observation.LastSeenAt,
		observation.SearchDisplayName, observation.SearchDescription, observation.SearchTags, observation.SearchQueries, observation.SearchPublisher, federation.FreshCurrent, nullableArtworkMetadata(observation.ArtworkMetadata), nullableArtworkMetadata(observation.RatingsMetadata)}, nil
}

// A resumable run has already reconciled every old current member with the
// complete new inventory. Batch observation and occurrence writes together so
// the atomic visibility transaction has no per-member network round trip.
func writeRegistryObservations(ctx context.Context, tx pgx.Tx, observations []federation.Observation) error {
	const statement = `WITH retained AS (` + sourceObservationUpsertSQL + `)
 INSERT INTO observation_occurrences(tenant_id,observation_id,source_id,snapshot_id,source_revision,retrieval_digest,entry_location,exact_entry_digest,normalized_entry_digest,evidence_complete,observed_at,normalization_input_digest)
 SELECT $2,retained.id::uuid,$3,$4,$30,$31,$32,$14,nullif($15,''),$33,$34,nullif($35,'') FROM retained`
	for start := 0; start < len(observations); start += 100 {
		var batch pgx.Batch
		for _, observation := range observations[start:min(start+100, len(observations))] {
			arguments, err := sourceObservationInsertArguments(observation)
			if err != nil {
				return err
			}
			occurrence := observation.Occurrence
			batch.Queue(statement, append(arguments, occurrence.SourceRevision, occurrence.RetrievalDigest, occurrence.EntryLocation,
				occurrence.EvidenceComplete, occurrence.ObservedAt, occurrence.NormalizationInputDigest)...)
		}
		if err := tx.SendBatch(ctx, &batch).Close(); err != nil {
			return translateError("commit staged Registry observations and occurrences", err)
		}
	}
	return nil
}
