//go:build integration

package database

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
)

func registryIntegrationID(t *testing.T, at time.Time) string {
	t.Helper()
	value, err := (id.Generator{}).New(at)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func registryIntegrationClaim(t *testing.T, claim jobs.Job, target string) context.Context {
	t.Helper()
	ctx, err := identity.WithInternalJobAuthority(t.Context(), claim.Kind, claim.TenantID, target, claim.ID,
		claim.LeaseOwner, claim.Attempt, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	return ctx
}

func openRegistryIntegrationRun(t *testing.T, db *housekeepingDatabase, worker *PostgresFederationStore, source federation.Source, now time.Time, initial federation.RegistryCheckpoint) (jobs.Job, context.Context, federation.RegistryCheckpoint) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"sourceId": source.ID, "sourceRevision": source.Revision, "trigger": "manual"})
	if err != nil {
		t.Fatal(err)
	}
	queued := jobs.Job{ID: registryIntegrationID(t, now), TenantID: source.TenantID, Kind: "source.sync",
		PayloadVersion: 2, Payload: payload, State: jobs.StateQueued, AttemptLimit: 7, NotBefore: now, CreatedAt: now, UpdatedAt: now}
	if _, existing, err := db.apiJobs.Enqueue(t.Context(), queued); err != nil || existing {
		t.Fatalf("enqueue Registry Job: existing %t, %v", existing, err)
	}
	claim, err := db.workerJobs.Claim(t.Context(), "registry-worker", now, time.Minute)
	if err != nil || claim.ID != queued.ID || claim.Attempt != 1 {
		t.Fatalf("initial claim = %s/%d, %v", claim.ID, claim.Attempt, err)
	}
	leased := registryIntegrationClaim(t, claim, source.ID)
	checkpoint, err := worker.OpenRegistryCheckpoint(leased, source, initial)
	if err != nil || checkpoint.SnapshotID != initial.SnapshotID || checkpoint.Requests != 0 {
		t.Fatalf("open checkpoint: %+v, %v", checkpoint, err)
	}
	return claim, leased, checkpoint
}

func registryIntegrationEvidence(t *testing.T, snapshot federation.Snapshot, job jobs.Job) federation.MutationEvidence {
	t.Helper()
	facts := map[string]any{
		"sourceId": snapshot.SourceID, "sourceRevision": snapshot.SourceRevision, "state": string(snapshot.State),
		"policyDigest": snapshot.PolicyDigest, "memberCount": snapshot.MemberCount, "added": 0, "updated": 0, "withdrawn": 0,
		"jobId": job.ID, "jobKind": job.Kind, "jobAttempt": job.Attempt, "trigger": "manual",
	}
	at := *snapshot.CompletedAt
	record, err := audit.NewRecord(registryIntegrationID(t, at), snapshot.TenantID,
		audit.Principal{ID: audit.PrincipalIDCatalogWorker, Type: audit.PrincipalServiceExecutor},
		audit.ActionSourceSyncCompleted, "source_snapshot", snapshot.ID, "", audit.Execution{}, facts, at)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := federation.FinalizeSyncEvidence(federation.MutationEvidence{
		Audit: record, Outbox: &catalog.OutboxEvent{ID: registryIntegrationID(t, at), CreatedAt: at},
	}, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return evidence
}

type registryPublicationState struct {
	current                          string
	snapshots, attempts, occurrences int
	audits, outbox, stagedPages      int
	added                            int
	committed                        bool
	jobState                         jobs.State
}

func readRegistryPublication(t *testing.T, db *housekeepingDatabase, snapshot federation.Snapshot, jobID string) registryPublicationState {
	t.Helper()
	var got registryPublicationState
	err := db.operator.QueryRow(t.Context(), `
SELECT source.last_complete_snapshot_id::text,
 (SELECT count(*) FROM source_snapshots WHERE tenant_id=$1 AND id=$3),
 (SELECT count(*) FROM source_retrieval_attempts WHERE tenant_id=$1 AND snapshot_id=$3),
 (SELECT count(*) FROM observation_occurrences WHERE tenant_id=$1 AND snapshot_id=$3),
 (SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND target_id=$3::uuid::text AND action='source.sync.completed'),
 (SELECT count(*) FROM outbox_events WHERE tenant_id=$1 AND subject=$3::uuid::text),
 (SELECT count(*) FROM source_registry_pages WHERE tenant_id=$1 AND job_id=$4),
 coalesce((SELECT (details->>'added')::int FROM source_snapshots WHERE tenant_id=$1 AND id=$3),0),
 run.committed, job.state
FROM federation_sources source
JOIN source_registry_runs run ON run.tenant_id=source.tenant_id AND run.source_id=source.id
JOIN jobs job ON job.tenant_id=run.tenant_id AND job.id=run.job_id
WHERE source.tenant_id=$1 AND source.id=$2 AND run.job_id=$4`,
		snapshot.TenantID, snapshot.SourceID, snapshot.ID, jobID).Scan(&got.current, &got.snapshots, &got.attempts,
		&got.occurrences, &got.audits, &got.outbox, &got.stagedPages, &got.added, &got.committed, &got.jobState)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestPostgresRegistryPublicationAndAbandonedStaging(t *testing.T) {
	db := newHousekeepingDatabase(t)
	repo, err := NewPostgresRepository(db.worker)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewPostgresFederationStore(repo)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Microsecond)
	source := housekeepingSource(registryIntegrationID(t, at), housekeepingTenantA, at.Add(-time.Minute))
	source.Type, source.RegistryListURL, source.UpdateMode = federation.SourceRegistry, "https://registry.example/ard/agents", federation.UpdateManual
	if _, err := db.federation.CreateSource(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	baseline := commitComparisonFixture(t, db, source, at.Add(-time.Second), []comparisonSeedEntry{{identifier: "previous", value: "published"}})
	foreign := housekeepingSource(registryIntegrationID(t, at), housekeepingTenantB, at)
	if _, err := db.federation.CreateSource(t.Context(), foreign); err != nil {
		t.Fatal(err)
	}

	for _, publish := range []bool{false, true} {
		name := "cancellation rolls back publication"
		if publish {
			name = "replacement claim publishes atomically"
		}
		t.Run(name, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Microsecond)
			snapshot, member := federationSyncFixture(t, source)
			snapshot.ID = registryIntegrationID(t, now)
			snapshot.RegistryCheckpointCommit, snapshot.ReconcileCurrentView, snapshot.WithdrawalAuthority = true, true, false
			snapshot.StartedAt, snapshot.CompletedAt, snapshot.Added = now, &now, 0
			snapshot.RetrievalStates, snapshot.RetrievalInvalidations = nil, nil
			snapshot.Retrievals[0].ID, snapshot.Retrievals[0].FetchedAt = registryIntegrationID(t, now), now
			member.ID, member.SnapshotID = registryIntegrationID(t, now), snapshot.ID
			member.FirstSeenAt, member.LastSeenAt = now, now
			member.Completeness = federation.Unresolved
			member.Compatibility = federation.Compatibility{Structural: "invalid", ProfileID: source.ProfileID, Support: "unknown"}
			member.Occurrence.ObservationID, member.Occurrence.SnapshotID, member.Occurrence.ObservedAt = member.ID, snapshot.ID, now
			members := []federation.Observation{member}
			claim, original, checkpoint := openRegistryIntegrationRun(t, db, worker, source, now, federation.RegistryCheckpoint{
				SnapshotID: snapshot.ID, BindingDigest: audit.DigestBytes([]byte("exact Registry source binding")), StartedAt: now,
			})
			if _, err := worker.HasRegistryCheckpoint(original, foreign); catalog.ErrorCodeOf(err) != catalog.CodeForbidden {
				t.Fatalf("foreign source reached checkpoint: %v", err)
			}
			pages := 1
			if publish {
				pages = federation.MaxResumableRegistryPages
			}
			for index := range pages {
				page := federation.RegistryCheckpointPage{Number: index + 1, Evidence: snapshot.Retrievals[0]}
				if index == 0 {
					page.Observed, page.Members, page.ExactDigests = 1, members, []string{member.ExactEntryDigest}
				} else {
					page.Evidence.ID = registryIntegrationID(t, now)
					page.Evidence.RequestKey = audit.DigestBytes([]byte(fmt.Sprintf("Registry page %d", index+1)))
					page.Evidence.RequestedURLDigest, page.Evidence.FinalURLDigest = page.Evidence.RequestKey, page.Evidence.RequestKey
					page.Evidence.RepresentationDigest = audit.DigestBytes([]byte(`{"items":[]}`))
					snapshot.Retrievals = append(snapshot.Retrievals, page.Evidence)
				}
				if index+1 < pages {
					page.NextToken = fmt.Sprintf("cursor-%d", index+1)
				}
				if err := worker.ReserveRegistryRequest(original, source, checkpoint); err != nil {
					t.Fatal(err)
				}
				checkpoint.Requests++
				if err := worker.SaveRegistryPage(original, source, checkpoint, page); err != nil {
					t.Fatal(err)
				}
				saved, err := worker.OpenRegistryCheckpoint(original, source, checkpoint)
				if err != nil || saved.Pages != index+1 {
					t.Fatalf("read durable page %d: %+v, %v", index+1, saved, err)
				}
				checkpoint = saved
			}
			for _, table := range []string{"source_registry_runs", "source_registry_pages"} {
				// The production API login must not read worker-private staging, even for its own tenant.
				_, err := db.api.Exec(t.Context(), "SELECT tenant_id FROM "+pgx.Identifier{table}.Sanitize()+" WHERE tenant_id=$1 AND job_id=$2", source.TenantID, claim.ID)
				requireInsufficientPrivilege(t, err)
			}
			due := now.Add(time.Second)
			state, err := db.workerJobs.ContinueSourceSync(t.Context(), claim, claim.LeaseOwner, now, due)
			if err != nil || state != jobs.StateWaiting {
				t.Fatalf("productive handoff: %s, %v", state, err)
			}
			if _, err := db.workerJobs.Claim(t.Context(), "premature-worker", due.Add(-time.Millisecond), time.Minute); catalog.ErrorCodeOf(err) != catalog.CodeNotFound {
				t.Fatalf("checkpoint reclaimed before due: %v", err)
			}
			replacement, err := db.workerJobs.Claim(t.Context(), claim.LeaseOwner, due, time.Minute)
			if err != nil || replacement.ID != claim.ID || replacement.Attempt != 2 {
				t.Fatalf("replacement claim = %s/%d, %v", replacement.ID, replacement.Attempt, err)
			}
			if err := worker.ReserveRegistryRequest(original, source, checkpoint); catalog.ErrorCodeOf(err) != catalog.CodeForbidden {
				t.Fatalf("old attempt retained access after replacement: %v", err)
			}
			leased := registryIntegrationClaim(t, replacement, source.ID)
			changed := checkpoint
			changed.BindingDigest = audit.DigestBytes([]byte("superseded credential or policy"))
			if _, err := worker.OpenRegistryCheckpoint(leased, source, changed); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
				t.Fatalf("changed authority was allowed to reuse staged pages: %v", err)
			}
			retained, err := worker.OpenRegistryCheckpoint(leased, source, checkpoint)
			if err != nil || !retained.Terminal || retained.Pages != pages || retained.Requests != pages || retained.SnapshotID != snapshot.ID {
				t.Fatalf("replacement lost terminal checkpoint: %+v, %v", retained, err)
			}
			pending, evidence, err := worker.LoadRegistrySnapshot(leased, source, retained)
			if err != nil || len(pending) != 1 || len(evidence) != pages || pending[0].ID != member.ID || evidence[pages-1] != snapshot.Retrievals[pages-1] {
				t.Fatalf("loaded staged snapshot: %d members, %d pages, %v", len(pending), len(evidence), err)
			}

			during := registryPublicationState{current: baseline.ID, stagedPages: pages, jobState: jobs.StateRunning}
			if got := readRegistryPublication(t, db, snapshot, replacement.ID); got != during {
				t.Fatalf("private staging changed published state: %+v", got)
			}
			if !publish {
				cancelled, err := db.apiJobs.RequestCancellation(t.Context(), source.TenantID, replacement.ID, due)
				if err != nil || cancelled.State != jobs.StateRunning || !cancelled.CancellationRequested {
					t.Fatalf("cancel running Job: %s, %t, %v", cancelled.State, cancelled.CancellationRequested, err)
				}
			}
			proposed := source
			proposed.LastCompleteSnapshotID, proposed.LastSyncAt, proposed.UpdatedAt = snapshot.ID, snapshot.CompletedAt, now
			got, updated, err := worker.CommitSync(leased, snapshot, pending, proposed, source.Revision, registryIntegrationEvidence(t, snapshot, replacement))
			if publish {
				if err != nil || got.ID != snapshot.ID || updated.LastCompleteSnapshotID != snapshot.ID {
					t.Fatalf("publish completed inventory: %s, %s, %v", got.ID, updated.LastCompleteSnapshotID, err)
				}
				want := registryPublicationState{current: snapshot.ID, snapshots: 1, attempts: pages, occurrences: 1,
					audits: 1, outbox: 1, added: 1, committed: true, jobState: jobs.StateSucceeded}
				if got := readRegistryPublication(t, db, snapshot, replacement.ID); got != want {
					t.Fatalf("publication did not commit evidence and Job together: got %+v, want %+v", got, want)
				}
				current, overflow, err := db.federation.ListCurrentObservations(t.Context(), source.TenantID, source.ID, 10)
				if err != nil || overflow || len(current) != 1 || current[0].ID != member.ID {
					t.Fatalf("complete publication did not replace previous current members: %d, %t, %v", len(current), overflow, err)
				}
				tx, err := db.operator.BeginTx(t.Context(), pgx.TxOptions{AccessMode: pgx.ReadOnly})
				if err != nil {
					t.Fatal(err)
				}
				defer rollbackForCleanup(t.Context(), tx)()
				records, more, err := scanRestoreSourceSnapshots(t.Context(), tx, source.TenantID, "", 10)
				if err != nil || more || len(records) != 2 {
					t.Fatalf("restore evidence scan: %d snapshots, more %t, %v", len(records), more, err)
				}
				for _, record := range records {
					if record.finding != nil {
						t.Fatalf("restore refused retained snapshot %s: %+v", record.key, record.finding)
					}
				}
				return
			}

			if catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed || got.ID != "" || updated.ID != "" ||
				!strings.Contains(err.Error(), "Registry checkpoint Job lease is no longer current") {
				t.Fatalf("cancellation lost the last publication fence: %s, %s, %v", got.ID, updated.ID, err)
			}
			if got := readRegistryPublication(t, db, snapshot, replacement.ID); got != during {
				t.Fatalf("late cancellation leaked uncommitted state: %+v", got)
			}
			terminated, err := db.workerJobs.Fail(t.Context(), source.TenantID, replacement.ID, replacement.LeaseOwner, due,
				jobs.FailureCancelled, "Fixture acknowledged cancellation.", time.Time{})
			if err != nil || terminated.State != jobs.StateCancelled {
				t.Fatalf("acknowledge cancellation: %v", err)
			}
			deadline := time.Now().Add(time.Second)
			for {
				result, err := db.housekeeper.ReclaimTerminalJobs(t.Context(), time.Millisecond, 1)
				if err != nil {
					t.Fatal(err)
				}
				if result.Reclaimed == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("terminal Registry Job was not reclaimed")
				}
				time.Sleep(time.Millisecond)
			}
			_, err = db.apiJobs.Get(t.Context(), source.TenantID, replacement.ID)
			if catalog.ErrorCodeOf(err) != catalog.CodeNotFound {
				t.Fatalf("reclaimed Job is still readable: %v", err)
			}
			var residue int
			err = db.operator.QueryRow(t.Context(), `
SELECT (SELECT count(*) FROM source_registry_runs WHERE tenant_id=$1 AND job_id=$2)
     + (SELECT count(*) FROM source_registry_pages WHERE tenant_id=$1 AND job_id=$2)`, source.TenantID, replacement.ID).Scan(&residue)
			if err != nil || residue != 0 {
				t.Fatalf("terminal retention left private staging: %d, %v", residue, err)
			}
			if _, err := db.federation.GetSnapshot(t.Context(), source.TenantID, baseline.ID); err != nil {
				t.Fatalf("retention changed baseline snapshot: %v", err)
			}
			if _, err := db.federation.GetSnapshot(t.Context(), source.TenantID, snapshot.ID); catalog.ErrorCodeOf(err) != catalog.CodeNotFound {
				t.Fatalf("aborted snapshot read returned %v", err)
			}
		})
	}
}

func TestPostgresRegistryCheckpointBudgets(t *testing.T) {
	db := newHousekeepingDatabase(t)
	repo, err := NewPostgresRepository(db.worker)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewPostgresFederationStore(repo)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	source := housekeepingSource(registryIntegrationID(t, now), housekeepingTenantA, now.Add(-time.Hour))
	source.Type, source.RegistryListURL, source.UpdateMode = federation.SourceRegistry, "https://registry.example/ard/agents", federation.UpdateManual
	if _, err := db.federation.CreateSource(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	snapshot, _ := federationSyncFixture(t, source)
	claim, leased, checkpoint := openRegistryIntegrationRun(t, db, worker, source, now, federation.RegistryCheckpoint{
		SnapshotID: snapshot.ID, BindingDigest: audit.DigestBytes([]byte("Registry budget fixture")), StartedAt: now,
	})
	page := federation.RegistryCheckpointPage{Number: 1, Evidence: snapshot.Retrievals[0], NextToken: "second-page"}
	evidenceJSON, err := json.Marshal(page.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	// Seed the byte counter so one valid empty page reaches the documented cap exactly.
	// This exercises the real write predicate without retaining a 64 MiB fixture.
	const byteLimit = 64 << 20
	remaining := len("[]") + len(evidenceJSON) + len(page.NextToken)
	if _, err := db.operator.Exec(t.Context(), `UPDATE source_registry_runs SET stored_bytes=$3 WHERE tenant_id=$1 AND job_id=$2`,
		source.TenantID, claim.ID, byteLimit-remaining); err != nil {
		t.Fatal(err)
	}
	if err := worker.ReserveRegistryRequest(leased, source, checkpoint); err != nil {
		t.Fatal(err)
	}
	checkpoint.Requests++
	if err := worker.SaveRegistryPage(leased, source, checkpoint, page); err != nil {
		t.Fatalf("page at exact staging limit was refused: %v", err)
	}
	checkpoint, err = worker.OpenRegistryCheckpoint(leased, source, checkpoint)
	if err != nil || checkpoint.Pages != 1 || checkpoint.NextToken != page.NextToken || checkpoint.Requests != 1 || checkpoint.Terminal {
		t.Fatalf("read back page at exact staging limit: %+v, %v", checkpoint, err)
	}
	const requestLimit = 192
	for checkpoint.Requests < requestLimit {
		if err := worker.ReserveRegistryRequest(leased, source, checkpoint); err != nil {
			t.Fatalf("reserve request %d: %v", checkpoint.Requests+1, err)
		}
		checkpoint.Requests++
	}
	if err := worker.ReserveRegistryRequest(leased, source, checkpoint); catalog.ErrorCodeOf(err) != catalog.CodeWorkLimitExceeded {
		t.Fatalf("request above limit: %v", err)
	}
	if err := worker.SaveRegistryPage(leased, source, checkpoint, federation.RegistryCheckpointPage{
		Number: 2, Evidence: snapshot.Retrievals[0],
	}); catalog.ErrorCodeOf(err) != catalog.CodeWorkLimitExceeded {
		t.Fatalf("page above staging limit: %v", err)
	}
	var requests, pages, staged, stored, failures int
	var terminal bool
	err = db.operator.QueryRow(t.Context(), `
SELECT requests,pages,stored_bytes,failures,terminal,
 (SELECT count(*) FROM source_registry_pages WHERE tenant_id=$1 AND job_id=$2)
FROM source_registry_runs WHERE tenant_id=$1 AND job_id=$2`, source.TenantID, claim.ID).
		Scan(&requests, &pages, &stored, &failures, &terminal, &staged)
	if err != nil || requests != requestLimit || pages != 1 || staged != 1 || stored != byteLimit || failures != 0 || terminal {
		t.Fatalf("budget refusal changed checkpoint: requests=%d pages=%d stored=%d failures=%d terminal=%t staged=%d, %v",
			requests, pages, stored, failures, terminal, staged, err)
	}

	// Give a fresh Job a valid reservation, then advance its checkpoint age
	// while its lease is still current to exercise both database time guards.
	if _, err := db.workerJobs.Fail(t.Context(), source.TenantID, claim.ID, claim.LeaseOwner, now, jobs.FailurePermanentUpstream,
		"Fixture exhausted work budget.", time.Time{}); err != nil {
		t.Fatal(err)
	}
	claim, leased, checkpoint = openRegistryIntegrationRun(t, db, worker, source, now, federation.RegistryCheckpoint{
		SnapshotID: registryIntegrationID(t, now), BindingDigest: checkpoint.BindingDigest, StartedAt: now,
	})
	if err := worker.ReserveRegistryRequest(leased, source, checkpoint); err != nil {
		t.Fatal(err)
	}
	checkpoint.Requests++
	started := now.Add(-31 * time.Minute)
	if _, err := db.operator.Exec(t.Context(), `UPDATE source_registry_runs SET started_at=$3 WHERE tenant_id=$1 AND job_id=$2`,
		source.TenantID, claim.ID, started); err != nil {
		t.Fatal(err)
	}
	if err := worker.ReserveRegistryRequest(leased, source, checkpoint); catalog.ErrorCodeOf(err) != catalog.CodeWorkLimitExceeded {
		t.Fatalf("request after checkpoint age limit: %v", err)
	}
	if err := worker.SaveRegistryPage(leased, source, checkpoint, page); catalog.ErrorCodeOf(err) != catalog.CodeWorkLimitExceeded {
		t.Fatalf("page after checkpoint age limit: %v", err)
	}
	var expiredPages int
	err = db.operator.QueryRow(t.Context(), `SELECT count(*) FROM source_registry_pages WHERE tenant_id=$1 AND job_id=$2`,
		source.TenantID, claim.ID).Scan(&expiredPages)
	retained, openErr := worker.OpenRegistryCheckpoint(leased, source, checkpoint)
	if err != nil || openErr != nil || expiredPages != 0 || retained.Pages != 0 || retained.Requests != 1 || retained.Terminal || !retained.StartedAt.Equal(started) {
		t.Fatalf("age refusal changed checkpoint: %+v, staged=%d, read errors %v, %v", retained, expiredPages, err, openErr)
	}
}
