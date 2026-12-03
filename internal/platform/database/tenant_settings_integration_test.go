//go:build integration

package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/tenantsettings"
)

func tenantSettingsFixture(t *testing.T) (*housekeepingDatabase, *tenantsettings.Service, context.Context) {
	t.Helper()
	db := newHousekeepingDatabase(t)
	repo, err := NewPostgresRepository(db.api)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewPostgresTenantSettingsStore(repo)
	if err != nil {
		t.Fatal(err)
	}
	service, err := tenantsettings.New(store, 15*time.Minute, 5, clock.NewFake(time.Now().UTC()), id.Generator{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := postgresFixtureContext(t, db, t.Context(), identity.Actor{TenantID: housekeepingTenantA, Subject: "settings-admin", Roles: []identity.Role{identity.RoleTenantAdmin}})
	return db, service, ctx
}

const seedSettingsReason = "Change owned test tenant operations"

func saveTenantPolicy(t *testing.T, s *tenantsettings.Service, ctx context.Context, o tenantsettings.Overrides) tenantsettings.View {
	t.Helper()
	v, err := s.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	v, err = s.Save(ctx, o, s.Tag(v), seedSettingsReason)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// Read the retained policy as the worker that uses it for Job admission.
func assertWorkerSettings(t *testing.T, db *housekeepingDatabase, ctx context.Context, want tenantsettings.Record) {
	t.Helper()
	got, err := withTenantRead(ctx, db.worker, want.TenantID, func(tx pgx.Tx) (tenantsettings.Record, error) {
		return readTenantSettings(ctx, tx, want.TenantID)
	})
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("worker read settings %+v, want %+v: %v", got, want, err)
	}
}

func assertSettingsAuditReasons(t *testing.T, db *housekeepingDatabase, ctx context.Context, want []string) {
	t.Helper()
	got, err := withTenantRead(ctx, db.api, housekeepingTenantA, func(tx pgx.Tx) ([]string, error) {
		var reasons []string
		err := tx.QueryRow(ctx, `SELECT array_agg(reason ORDER BY (details->'facts'->>'afterRevision')::bigint)
			FROM audit_events WHERE tenant_id=$1 AND action=$2`, housekeepingTenantA, tenantsettings.Action).Scan(&reasons)
		return reasons, err
	})
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("API read settings audit reasons %q, want %q: %v", got, want, err)
	}
}

func TestPostgresTenantSettingsPolicyIsolationAndConstraints(t *testing.T) {
	db, s, ctx := tenantSettingsFixture(t)
	initial, err := s.Get(ctx)
	if err != nil || initial.Revision != 0 {
		t.Fatal(initial, err)
	}
	var count int
	if err = db.operator.QueryRow(ctx, `SELECT count(*) FROM tenant_settings`).Scan(&count); err != nil || count != 0 {
		t.Fatal("read created settings", count, err)
	}
	off := false
	interval := tenantsettings.Duration(90500 * time.Millisecond)
	attempts := 2
	saved := saveTenantPolicy(t, s, ctx, tenantsettings.Overrides{AutomaticSourceSyncEnabled: &off, AutomaticSourceSyncInterval: &interval, NewJobMaxAttempts: &attempts})
	read, err := s.Get(ctx)
	if err != nil || s.Tag(read) != s.Tag(saved) || read.Effective.NewJobMaxAttempts != 2 || read.Effective.AutomaticSourceSyncEnabled {
		t.Fatal("retained policy/tag mismatch", read, err)
	}
	if _, err = s.Save(ctx, tenantsettings.Overrides{}, s.Tag(initial), "Stale first save"); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
		t.Fatal(err)
	}
	other := postgresFixtureContext(t, db, t.Context(), identity.Actor{TenantID: housekeepingTenantB, Subject: "settings-other", Roles: []identity.Role{identity.RoleTenantAdmin}})
	v, err := s.Get(other)
	if err != nil || v.Revision != 0 || v.Effective.NewJobMaxAttempts != 5 {
		t.Fatal("cross-tenant policy", v, err)
	}
	reader := postgresFixtureContext(t, db, t.Context(), identity.Actor{TenantID: housekeepingTenantA, Subject: "settings-reader", Roles: []identity.Role{identity.RoleReader}})
	if _, err = s.Get(reader); catalog.ErrorCodeOf(err) != catalog.CodeForbidden {
		t.Fatal("reader received settings", err)
	}
	tx, err := db.api.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackForCleanup(ctx, tx)()
	if _, err = tx.Exec(ctx, `SELECT set_config('app.tenant_id',$1,true)`, housekeepingTenantB); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM tenant_settings`).Scan(&count); err != nil || count != 0 {
		t.Fatal("RLS exposed another tenant", count, err)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{`UPDATE tenant_settings SET revision=revision+2 WHERE tenant_id=$1`, `UPDATE tenant_settings SET revision=revision+1,new_job_max_attempts=21 WHERE tenant_id=$1`, `UPDATE tenant_settings SET revision=revision+1,automatic_source_sync_interval_ns=59999999999 WHERE tenant_id=$1`, `DELETE FROM tenant_settings WHERE tenant_id=$1`} {
		if _, err = db.operator.Exec(ctx, sql, housekeepingTenantA); err == nil {
			t.Fatalf("invalid transition accepted: %s", sql)
		}
	}
}

func TestPostgresTenantSettingsRollbackAndGrantRepair(t *testing.T) {
	db, s, ctx := tenantSettingsFixture(t)
	attempts := 2
	interval := tenantsettings.Duration(90500 * time.Millisecond)
	initial := saveTenantPolicy(t, s, ctx, tenantsettings.Overrides{NewJobMaxAttempts: &attempts, AutomaticSourceSyncInterval: &interval})
	const resetReason = "Restore the deployment defaults"
	tag := s.Tag(initial)

	apiRole, workerRole := db.api.Config().ConnConfig.User, db.worker.Config().ConnConfig.User
	if _, err := db.operator.Exec(ctx, "REVOKE INSERT (reason) ON audit_events FROM "+pgx.Identifier{apiRole}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.operator.Exec(ctx, "GRANT UPDATE (new_job_max_attempts) ON tenant_settings TO "+pgx.Identifier{workerRole}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyRuntimeRole(ctx, db.api, RuntimeRoleAPI); err == nil || !strings.Contains(err.Error(), "missing INSERT on audit_events.reason") {
		t.Fatalf("API admission after revoking audit INSERT: %v", err)
	}
	if _, err := VerifyRuntimeRole(ctx, db.worker, RuntimeRoleWorker); err == nil || !strings.Contains(err.Error(), "unexpected UPDATE on tenant_settings.new_job_max_attempts") {
		t.Fatalf("worker admission after granting policy UPDATE: %v", err)
	}

	// The settings UPDATE runs before the audited INSERT on the same transaction.
	_, err := s.Save(ctx, tenantsettings.Overrides{}, tag, resetReason)
	requireInsufficientPrivilege(t, err)
	if !strings.Contains(err.Error(), "insert audit event") {
		t.Fatalf("reset did not reach the audit write: %v", err)
	}
	assertWorkerSettings(t, db, ctx, initial.Record)
	assertSettingsAuditReasons(t, db, ctx, []string{seedSettingsReason})

	applied, reports, err := ApplyAndReconcileRuntimePrivileges(ctx, db.operator, apiRole, workerRole)
	if err != nil || len(applied) != 0 || len(reports) != 2 || !reports[0].Compliant || !reports[1].Compliant {
		t.Fatalf("grant repair: applied %v, reports %v, error %v", applied, reports, err)
	}
	if _, err := VerifyRuntimeRole(ctx, db.api, RuntimeRoleAPI); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyRuntimeRole(ctx, db.worker, RuntimeRoleWorker); err != nil {
		t.Fatal(err)
	}
	_, err = db.worker.Exec(ctx, `UPDATE tenant_settings SET new_job_max_attempts=3 WHERE tenant_id=$1`, housekeepingTenantA)
	requireInsufficientPrivilege(t, err)
	reset, err := s.Save(ctx, tenantsettings.Overrides{}, tag, resetReason)
	if err != nil || reset.Revision != initial.Revision+1 || reset.Overrides != (tenantsettings.Overrides{}) ||
		reset.Effective.NewJobMaxAttempts != 5 || reset.Effective.AutomaticSourceSyncInterval != tenantsettings.Duration(15*time.Minute) {
		t.Fatalf("retry with the original ETag: %+v, %v", reset, err)
	}
	assertWorkerSettings(t, db, ctx, reset.Record)
	assertSettingsAuditReasons(t, db, ctx, []string{seedSettingsReason, resetReason})
}

func TestPostgresTenantSettingsNewJobsAndSourcePause(t *testing.T) {
	db, s, ctx := tenantSettingsFixture(t)
	attempts := 2
	saveTenantPolicy(t, s, ctx, tenantsettings.Overrides{NewJobMaxAttempts: &attempts})
	now := time.Now().UTC()
	policy := "sha256:" + strings.Repeat("a", 64)
	sourceID := "00000000-0000-7000-8000-000000000241"
	source := federation.Source{ID: sourceID, TenantID: housekeepingTenantA, DisplayName: "settings source", Type: federation.SourceARDManifest, Endpoint: "https://source.example/manifest", Status: federation.SourceActive, RetrievalMode: federation.RetrievalIndexed, UpdateMode: federation.UpdateAutomatic, Scope: federation.Scope{Kinds: []catalog.Kind{catalog.KindAgent}}, PolicyID: "integration", PolicyRevision: 1, PolicyDigest: policy, Revision: 1, ProfileID: "integration", CreatedBy: "integration", CreatedAt: now.Add(-10 * time.Minute), UpdatedAt: now.Add(-10 * time.Minute)}
	if _, err := db.federation.CreateSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	store, err := NewPostgresSourceMaintenanceStore(db.housekeeper.repository)
	if err != nil {
		t.Fatal(err)
	}
	candidates, err := store.ListDueAutomaticSources(ctx, now, time.Minute, policy, 1)
	if err != nil || len(candidates) != 1 {
		t.Fatal(candidates, err)
	}
	off := false
	saveTenantPolicy(t, s, ctx, tenantsettings.Overrides{NewJobMaxAttempts: &attempts, AutomaticSourceSyncEnabled: &off})
	if got, err := store.ListDueAutomaticSources(ctx, now, time.Minute, policy, 1); err != nil || len(got) != 0 {
		t.Fatal("paused selection", got, err)
	}
	payload := json.RawMessage(fmt.Sprintf(`{"sourceId":%q,"sourceRevision":1,"trigger":"automatic"}`, sourceID))
	job := jobs.Job{ID: "00000000-0000-7000-8000-000000000243", TenantID: housekeepingTenantA, Kind: "source.sync", Actor: audit.InitiatorSourceMaintainer, State: jobs.StateQueued, PayloadVersion: 2, Payload: payload, AttemptLimit: 5, DeduplicationKey: "source.sync:" + sourceID + ":1", NotBefore: now, CreatedAt: now, UpdatedAt: now}
	if _, _, err = store.AdmitAutomaticSync(ctx, candidates[0], job, time.Minute, policy, 32); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
		t.Fatal("stale candidate admitted after pause", err)
	}
	saveTenantPolicy(t, s, ctx, tenantsettings.Overrides{NewJobMaxAttempts: &attempts})
	admitted, reused, err := store.AdmitAutomaticSync(ctx, candidates[0], job, time.Minute, policy, 32)
	if err != nil || reused || admitted.AttemptLimit != 2 {
		t.Fatal("automatic limit", admitted, reused, err)
	}
	// Manual producers use omitted intent; exact internal budgets remain authoritative.
	service, err := jobs.NewService(db.apiJobs, clock.NewFake(now), id.Generator{}, jobs.WithMaxAttempts(5))
	if err != nil {
		t.Fatal(err)
	}
	in := jobs.EnqueueInput{Kind: "source.sync", PayloadVersion: 2, Payload: json.RawMessage(fmt.Sprintf(`{"sourceId":%q,"sourceRevision":1,"trigger":"manual"}`, sourceID)), DeduplicationKey: job.DeduplicationKey}
	existing, reused, err := service.Enqueue(ctx, in)
	if err != nil || !reused || existing.ID != admitted.ID || existing.AttemptLimit != 2 {
		t.Fatal("dedup changed budget", existing, reused, err)
	}
	attempts = 7
	saveTenantPolicy(t, s, ctx, tenantsettings.Overrides{NewJobMaxAttempts: &attempts, AutomaticSourceSyncEnabled: &off})
	// A newly admitted independent Job adopts the policy; an explicit 5 does not.
	for _, tc := range []struct {
		limit, want int
		key         string
	}{{0, 7, "new-default"}, {5, 5, "explicit-old-default"}} {
		in.DeduplicationKey = tc.key
		in.AttemptLimit = tc.limit
		got, _, err := service.Enqueue(ctx, in)
		if err != nil || got.AttemptLimit != tc.want || got.DefaultAttemptLimit {
			t.Fatal(tc, got, err)
		}
	}
	retained, err := db.apiJobs.Get(ctx, housekeepingTenantA, admitted.ID)
	if err != nil || retained.AttemptLimit != 2 {
		t.Fatal("policy rewrote retained Job", retained, err)
	}
}

func TestPostgresTenantSettingsWaitedAdmissionSeesCommittedPolicy(t *testing.T) {
	db, _, ctx := tenantSettingsFixture(t)
	held, err := db.operator.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackForCleanup(ctx, held)()
	if err = lockTenantSettings(ctx, held, housekeepingTenantA, false); err != nil {
		t.Fatal(err)
	}
	var pid int
	if err = held.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	job := jobs.Job{ID: "00000000-0000-7000-8000-000000000281", TenantID: housekeepingTenantA, Kind: "test-policy", Actor: "test", State: jobs.StateQueued, PayloadVersion: 1, Payload: json.RawMessage(`{}`), AttemptLimit: 5, DefaultAttemptLimit: true, DeduplicationKey: "waited-policy", CreatedAt: now, UpdatedAt: now, NotBefore: now}
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		got, _, err := db.workerJobs.Enqueue(waitCtx, job)
		if err == nil && got.AttemptLimit != 3 {
			err = fmt.Errorf("waited admission used %d attempts", got.AttemptLimit)
		}
		result <- err
	}()
	waitForSettingsWaiters(t, db, ctx, pid, 1)
	if _, err = held.Exec(ctx, `INSERT INTO tenant_settings(tenant_id,revision,new_job_max_attempts,updated_at) VALUES($1,1,3,clock_timestamp())`, housekeepingTenantA); err != nil {
		t.Fatal(err)
	}
	if err = held.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-result; err != nil {
		t.Fatal(err)
	}
	// Fresh connections remain usable after lock cleanup.
	if err = db.worker.Ping(ctx); err != nil {
		t.Fatal(err)
	}
}

func waitForSettingsWaiters(t *testing.T, db *housekeepingDatabase, ctx context.Context, pid, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting int
		if err := db.operator.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid))`, pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d settings operations waiting on the tenant lock, want %d", waiting, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
func TestPostgresTenantSettingsConcurrentSaves(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing bool
	}{{"first save", false}, {"update existing policy", true}} {
		t.Run(tc.name, func(t *testing.T) {
			db, s, ctx := tenantSettingsFixture(t)
			var reasons []string
			if tc.existing {
				attempts := 7
				saveTenantPolicy(t, s, ctx, tenantsettings.Overrides{NewJobMaxAttempts: &attempts})
				reasons = append(reasons, seedSettingsReason)
			}
			before, err := s.Get(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// A worker admitting a Job holds the shared lock. Both writers must
			// have read the same revision before either can acquire its write lock.
			held, err := db.worker.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackForCleanup(ctx, held)()
			if err := lockTenantSettings(ctx, held, housekeepingTenantA, true); err != nil {
				t.Fatal(err)
			}
			pid := int(held.Conn().PgConn().PID())
			type proposal struct {
				attempts int
				reason   string
				err      error
			}
			replies := make(chan proposal, 2)
			waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			for _, attempts := range []int{2, 3} {
				go func() {
					reason := fmt.Sprintf("Set the Job attempt limit to %d", attempts)
					_, err := s.Save(waitCtx, tenantsettings.Overrides{NewJobMaxAttempts: &attempts}, s.Tag(before), reason)
					replies <- proposal{attempts, reason, err}
				}()
			}
			waitForSettingsWaiters(t, db, ctx, pid, 2)
			if err := held.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			winner, stale := <-replies, <-replies
			if winner.err != nil {
				winner, stale = stale, winner
			}
			if winner.err != nil || catalog.ErrorCodeOf(stale.err) != catalog.CodePreconditionFailed {
				t.Fatalf("expected one committed save and one stale ETag, got %v and %v", winner.err, stale.err)
			}
			got, err := s.Get(ctx)
			if err != nil || got.Revision != before.Revision+1 || got.Overrides.NewJobMaxAttempts == nil ||
				*got.Overrides.NewJobMaxAttempts != winner.attempts {
				t.Fatalf("API read %+v after the save for %d attempts won: %v", got, winner.attempts, err)
			}
			assertWorkerSettings(t, db, ctx, got.Record)
			reasons = append(reasons, winner.reason)
			assertSettingsAuditReasons(t, db, ctx, reasons)
		})
	}
}

func TestPostgresTenantSettingsSaveWaitsForAdmissionAndCancels(t *testing.T) {
	for _, cancelSave := range []bool{false, true} {
		t.Run(fmt.Sprint(cancelSave), func(t *testing.T) {
			db, s, ctx := tenantSettingsFixture(t)
			initial, err := s.Get(ctx)
			if err != nil {
				t.Fatal(err)
			}
			held, err := db.worker.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackForCleanup(ctx, held)()
			if err = lockTenantSettings(ctx, held, housekeepingTenantA, true); err != nil {
				t.Fatal(err)
			}
			var pid int
			if err = held.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			replies := make(chan error, 1)
			go func() {
				off := false
				_, err := s.Save(waitCtx, tenantsettings.Overrides{AutomaticSourceSyncEnabled: &off}, s.Tag(initial), "Pause after owned admission")
				replies <- err
			}()
			waitForSettingsWaiters(t, db, ctx, pid, 1)
			if cancelSave {
				cancel()
				if err = <-replies; !errors.Is(err, context.Canceled) {
					t.Fatal("cancelled save", err)
				}
			}
			if err = held.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if !cancelSave {
				if err = <-replies; err != nil {
					t.Fatal(err)
				}
			}
			current, err := s.Get(ctx)
			want := int64(1)
			if cancelSave {
				want = 0
			}
			if err != nil || current.Revision != want {
				t.Fatal("waited/cancelled save state", current, err)
			}
		})
	}
}

// Paused tenants must be excluded before LIMIT, rather than occupy the worker's
// entire batch and starve another tenant. Plan timings are evidence, not an SLA.
func TestPostgresTenantSettingsSelectionFairnessAndPlans(t *testing.T) {
	db, s, ctx := tenantSettingsFixture(t)
	off := false
	saveTenantPolicy(t, s, ctx, tenantsettings.Overrides{AutomaticSourceSyncEnabled: &off})
	var now time.Time
	if err := db.operator.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	policy := "sha256:" + strings.Repeat("a", 64)
	other := postgresFixtureContext(t, db, t.Context(), identity.Actor{TenantID: housekeepingTenantB, Subject: "settings-fairness", Roles: []identity.Role{identity.RoleTenantAdmin}})
	var expected string
	for i := 0; i < 36; i++ {
		tenant, sourceCtx := housekeepingTenantA, ctx
		recordedAt := now.Add(-time.Hour)
		if i == 35 {
			tenant, sourceCtx = housekeepingTenantB, other
			// Every paused candidate is older even after its bounded jitter.
			// A LIMIT-before-filter regression must exclude this eligible source.
			recordedAt = now.Add(-30 * time.Minute)
		}
		identifier := fmt.Sprintf("00000000-0000-7000-8000-%012d", 3000+i)
		source := federation.Source{ID: identifier, TenantID: tenant, DisplayName: "Owned fairness fixture", Type: federation.SourceARDManifest, Endpoint: "https://source.example/manifest/" + identifier, Status: federation.SourceActive, RetrievalMode: federation.RetrievalIndexed, UpdateMode: federation.UpdateAutomatic, Scope: federation.Scope{Kinds: []catalog.Kind{catalog.KindAgent}}, PolicyID: "integration", PolicyRevision: 1, PolicyDigest: policy, Revision: 1, ProfileID: "integration", CreatedBy: "integration", CreatedAt: recordedAt, UpdatedAt: recordedAt}
		if _, err := db.federation.CreateSource(sourceCtx, source); err != nil {
			t.Fatal(err)
		}
		if i == 35 {
			expected = identifier
		}
	}
	store, err := NewPostgresSourceMaintenanceStore(db.housekeeper.repository)
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.ListDueAutomaticSources(ctx, now, time.Minute, policy, 32)
	if err != nil || len(got) != 1 || got[0].TenantID != housekeepingTenantB || got[0].SourceID != expected {
		t.Fatal("paused tenant filled bounded candidate selection", got, err)
	}
	var raw json.RawMessage
	if err := db.worker.QueryRow(ctx, `EXPLAIN(ANALYZE,BUFFERS,FORMAT JSON) `+automaticSourceDueCTE+`SELECT tenant_id,source_id,revision,due_at FROM due WHERE due_at<=clock_timestamp() ORDER BY due_at,tenant_id,source_id LIMIT $3`, time.Minute.String(), policy, 32).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plans []struct {
		Plan struct {
			NodeType   string  `json:"Node Type"`
			ActualRows float64 `json:"Actual Rows"`
		} `json:"Plan"`
		PlanningTime  float64 `json:"Planning Time"`
		ExecutionTime float64 `json:"Execution Time"`
	}
	if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 || plans[0].Plan.NodeType != "Limit" || plans[0].Plan.ActualRows != 1 {
		t.Fatal("unbounded or incorrect due-selection plan", err)
	}
	started := time.Now()
	for range 16 {
		record, err := withTenantRead(ctx, db.api, housekeepingTenantA, func(tx pgx.Tx) (tenantsettings.Record, error) {
			return readTenantSettings(ctx, tx, housekeepingTenantA)
		})
		if err != nil || record.Revision != 1 || record.Overrides.AutomaticSourceSyncEnabled == nil || *record.Overrides.AutomaticSourceSyncEnabled {
			t.Fatal("exact singleton policy read", record, err)
		}
	}
	t.Logf("tenant-settings selection: paused=35 eligible=1 limit=32 actual_rows=1 planning_ms=%.3f execution_ms=%.3f singleton_reads=16 singleton_duration=%s", plans[0].PlanningTime, plans[0].ExecutionTime, time.Since(started))
}

// Use the later of a completed sync and an admission. Recheck the effective
// interval under lock when the tenant policy changes after selection.
func TestPostgresPerSourceAutomaticInterval(t *testing.T) {
	db, settings, ctx := tenantSettingsFixture(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	policy := "sha256:" + strings.Repeat("a", 64)
	inherited := tenantsettings.Duration(time.Minute)
	saveTenantPolicy(t, settings, ctx, tenantsettings.Overrides{AutomaticSourceSyncInterval: &inherited})
	source := federation.Source{ID: "00000000-0000-7000-8000-000000000240", TenantID: housekeepingTenantA, DisplayName: "Inheriting source", Type: federation.SourceARDManifest, Endpoint: "https://slow.example/manifest", Status: federation.SourceActive, RetrievalMode: federation.RetrievalIndexed, UpdateMode: federation.UpdateAutomatic, Scope: federation.Scope{Kinds: []catalog.Kind{catalog.KindAgent}}, PolicyID: "integration", PolicyRevision: 1, PolicyDigest: policy, Revision: 1, ProfileID: "integration", CreatedBy: "integration", CreatedAt: now.Add(-8 * time.Hour), UpdatedAt: now.Add(-8 * time.Hour)}
	fast := source
	fast.ID = "00000000-0000-7000-8000-000000000241"
	fast.Endpoint = "https://fast.example/manifest"
	fast.SyncInterval = catalog.SourceSyncInterval(90*time.Second + 500*time.Millisecond)
	markers := map[string]time.Time{source.ID: now.Add(-4 * time.Minute), fast.ID: now.Add(-2 * time.Minute)}
	for _, src := range []federation.Source{source, fast} {
		if _, err := db.federation.CreateSource(ctx, src); err != nil {
			t.Fatal(err)
		}
		got, err := db.federation.GetSource(ctx, src.TenantID, src.ID)
		if err != nil || got.SyncInterval != src.SyncInterval {
			t.Fatalf("persisted cadence for %s: %v, %v", src.ID, got.SyncInterval, err)
		}
		if _, err := db.worker.Exec(ctx, `INSERT INTO source_maintenance_state(tenant_id,source_id,source_revision,last_admitted_at) VALUES($1,$2,1,$3)`, src.TenantID, src.ID, markers[src.ID]); err != nil {
			t.Fatal(err)
		}
	}
	store, err := NewPostgresSourceMaintenanceStore(db.housekeeper.repository)
	if err != nil {
		t.Fatal(err)
	}
	candidates, err := store.ListDueAutomaticSources(ctx, now, time.Minute, policy, 5)
	if err != nil || len(candidates) != 2 || candidates[0].SourceID != source.ID || candidates[1].SourceID != fast.ID {
		t.Fatalf("initial due sources: %v, %v", candidates, err)
	}
	// The same completion is newer than one admission and older than the other.
	// Within each unchanged revision the jitter is stable across both reads.
	worker, err := NewPostgresFederationStore(db.housekeeper.repository)
	if err != nil {
		t.Fatal(err)
	}
	completed := now.Add(-3 * time.Minute)
	for index, src := range []federation.Source{source, fast} {
		snapshot := federation.Snapshot{
			ID:       fmt.Sprintf("00000000-0000-7000-8000-%012d", 250+index),
			TenantID: src.TenantID, SourceID: src.ID, SourceRevision: src.Revision,
			State: federation.SnapshotComplete, EnumerationComplete: true, StartedAt: src.CreatedAt, CompletedAt: &completed,
			PolicyID: src.PolicyID, PolicyRevision: src.PolicyRevision, PolicyDigest: src.PolicyDigest,
		}
		src.LastCompleteSnapshotID, src.LastSyncAt, src.UpdatedAt = snapshot.ID, &completed, completed
		if _, _, err := worker.CommitSync(ctx, snapshot, nil, src, src.Revision); err != nil {
			t.Fatal(err)
		}
	}
	after, err := store.ListDueAutomaticSources(ctx, now, time.Minute, policy, 5)
	if err != nil || len(after) != 2 || after[0].SourceID != source.ID || after[1].SourceID != fast.ID ||
		!after[0].DueAt.Equal(candidates[0].DueAt.Add(completed.Sub(markers[source.ID]))) || !after[1].DueAt.Equal(candidates[1].DueAt) {
		t.Fatalf("later sync or admission must anchor each source: before=%v, after=%v, err=%v", candidates, after, err)
	}
	inherited = tenantsettings.Duration(24 * time.Hour)
	saveTenantPolicy(t, settings, ctx, tenantsettings.Overrides{AutomaticSourceSyncInterval: &inherited})
	if due, err := store.ListDueAutomaticSources(ctx, now, time.Minute, policy, 5); err != nil || len(due) != 1 || due[0].SourceID != fast.ID {
		t.Fatalf("due sources after tenant policy changed: %v, %v", due, err)
	}
	refused := sourceIntervalJob("00000000-0000-7000-8000-000000000242", source)
	if _, _, err := store.AdmitAutomaticSync(ctx, candidates[0], refused, time.Minute, policy, 32); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
		t.Fatal("admitted a candidate after its inherited interval changed", err)
	}
	if _, err := db.apiJobs.Get(ctx, source.TenantID, refused.ID); catalog.ErrorCodeOf(err) != catalog.CodeNotFound {
		t.Fatal("refusal persisted a Job", err)
	}
	job := sourceIntervalJob("00000000-0000-7000-8000-000000000243", fast)
	got, reused, err := store.AdmitAutomaticSync(ctx, candidates[1], job, time.Minute, policy, 32)
	if err != nil || reused || got.ID != job.ID {
		t.Fatalf("override admission: %+v %v %v", got, reused, err)
	}
	retained, err := db.apiJobs.Get(ctx, fast.TenantID, job.ID)
	if err != nil || retained.State != jobs.StateQueued || retained.DeduplicationKey != job.DeduplicationKey {
		t.Fatalf("persisted automatic Job: %+v, %v", retained, err)
	}
	for sourceID, want := range map[string]time.Time{source.ID: markers[source.ID], fast.ID: retained.CreatedAt} {
		var marker time.Time
		if err := db.worker.QueryRow(ctx, `SELECT last_admitted_at FROM source_maintenance_state WHERE tenant_id=$1 AND source_id=$2 AND source_revision=1`, source.TenantID, sourceID).Scan(&marker); err != nil || !marker.Equal(want) {
			t.Fatalf("admission marker for %s: got %v, want %v, err %v", sourceID, marker, want, err)
		}
	}
	if got, err := store.ListDueAutomaticSources(ctx, now, time.Minute, policy, 5); err != nil || len(got) != 0 {
		t.Fatal("duplicate admission", got, err)
	}
	invalid := source
	invalid.Endpoint = "https://invalid.example/manifest"
	invalid.ID = "00000000-0000-7000-8000-000000000244"
	invalid.SyncInterval = catalog.SourceSyncInterval(59 * time.Second)
	if _, err := db.federation.CreateSource(ctx, invalid); err == nil {
		t.Fatal("out-of-range SQL interval accepted")
	}
	if _, err := db.federation.GetSource(ctx, invalid.TenantID, invalid.ID); catalog.ErrorCodeOf(err) != catalog.CodeNotFound {
		t.Fatal("invalid source survived rollback", err)
	}
}

func sourceIntervalJob(id string, source federation.Source) jobs.Job {
	return jobs.Job{
		ID: id, TenantID: source.TenantID, Kind: "source.sync", Actor: audit.InitiatorSourceMaintainer,
		State: jobs.StateQueued, PayloadVersion: 2, AttemptLimit: 5,
		Payload:          json.RawMessage(fmt.Sprintf(`{"sourceId":%q,"sourceRevision":%d,"trigger":"automatic"}`, source.ID, source.Revision)),
		DeduplicationKey: fmt.Sprintf("source.sync:%s:%d", source.ID, source.Revision),
	}
}

func TestPostgresAutomaticSyncAnchorsBelongToCurrentRevision(t *testing.T) {
	db := newHousekeepingDatabase(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	source := housekeepingSource("00000000-0000-7000-8000-000000000245", housekeepingTenantA, now.Add(-10*time.Hour))
	if _, err := db.federation.CreateSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	worker, err := NewPostgresFederationStore(db.housekeeper.repository)
	if err != nil {
		t.Fatal(err)
	}
	completed := now.Add(-2 * time.Hour)
	snapshot := federation.Snapshot{ID: "00000000-0000-7000-8000-000000000246", TenantID: source.TenantID, SourceID: source.ID,
		SourceRevision: source.Revision, State: federation.SnapshotComplete, EnumerationComplete: true, StartedAt: source.CreatedAt, CompletedAt: &completed,
		PolicyID: source.PolicyID, PolicyRevision: source.PolicyRevision, PolicyDigest: source.PolicyDigest}
	workerSource := source
	workerSource.LastCompleteSnapshotID, workerSource.UpdatedAt, workerSource.LastSyncAt = snapshot.ID, completed, &completed
	if _, _, err := worker.CommitSync(ctx, snapshot, nil, workerSource, source.Revision); err != nil {
		t.Fatal(err)
	}

	recorded := now.Add(-time.Hour)
	source.Revision++
	source.UpdatedAt, source.SyncInterval = recorded, catalog.SourceSyncInterval(6*time.Hour)
	// The API prepared the revision before seeing the worker's snapshot.
	if _, err := db.federation.UpdateSource(ctx, source, 1, federation.MutationEvidence{ExpectedStatus: source.Status}); err != nil {
		t.Fatal(err)
	}
	current, err := db.federation.GetSource(ctx, source.TenantID, source.ID)
	if err != nil || current.Revision != 2 || current.SyncInterval != source.SyncInterval || current.LastCompleteSnapshotID != snapshot.ID || current.LastSyncAt == nil || !current.LastSyncAt.Equal(completed) {
		t.Fatalf("revised source lost prior successful enumeration: %+v, %v", current, err)
	}

	store, err := NewPostgresSourceMaintenanceStore(db.housekeeper.repository)
	if err != nil {
		t.Fatal(err)
	}
	list := func() []federation.MaintenanceCandidate {
		t.Helper()
		rows, err := store.ListDueAutomaticSources(ctx, now, time.Minute, source.PolicyDigest, 5)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	due := list()
	if len(due) != 1 || due[0].SourceID != source.ID || due[0].SourceRevision != current.Revision || due[0].DueAt.Before(recorded) || !due[0].DueAt.Before(recorded.Add(36*time.Minute)) {
		t.Fatalf("new revision's first admission should use its recorded time plus spread: %+v", due)
	}
	if _, err := db.worker.Exec(ctx, `INSERT INTO source_maintenance_state(tenant_id,source_id,source_revision,last_admitted_at) VALUES($1,$2,$3,$4)`, source.TenantID, source.ID, current.Revision, recorded); err != nil {
		t.Fatal(err)
	}
	if got := list(); len(got) != 0 {
		t.Fatalf("repeat admission ignored same-instant marker: %+v", got)
	}
	job := sourceIntervalJob("00000000-0000-7000-8000-000000000247", current)
	if _, _, err := store.AdmitAutomaticSync(ctx, due[0], job, time.Minute, source.PolicyDigest, 32); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
		t.Fatalf("stale candidate admission: %v", err)
	}
	if _, err := db.apiJobs.Get(ctx, source.TenantID, job.ID); catalog.ErrorCodeOf(err) != catalog.CodeNotFound {
		t.Fatalf("refused admission wrote a job: %v", err)
	}
	var marker time.Time
	if err := db.worker.QueryRow(ctx, `SELECT last_admitted_at FROM source_maintenance_state WHERE tenant_id=$1 AND source_id=$2 AND source_revision=$3`, source.TenantID, source.ID, current.Revision).Scan(&marker); err != nil || !marker.Equal(recorded) {
		t.Fatalf("refused admission changed marker: %v, %v", marker, err)
	}

	// The worker can also change status without advancing the source revision.
	failed := snapshot
	failed.ID, failed.State, failed.EnumerationComplete = "00000000-0000-7000-8000-000000000248", federation.SnapshotFailed, false
	failed.SourceRevision, failed.StartedAt, failed.CompletedAt = current.Revision, recorded, &now
	workerSource = current
	workerSource.Status, workerSource.LastError, workerSource.LastSyncAt, workerSource.UpdatedAt = federation.SourceError, "Source sync failed.", &now, now
	if _, _, err := worker.CommitSync(ctx, failed, nil, workerSource, current.Revision); err != nil {
		t.Fatal(err)
	}
	source.Revision++
	source.SyncInterval, source.UpdatedAt = catalog.SourceSyncInterval(time.Hour), now
	if _, err := db.federation.UpdateSource(ctx, source, current.Revision, federation.MutationEvidence{ExpectedStatus: current.Status}); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
		t.Fatalf("stale edit overwrote concurrent failure: %v", err)
	}
	retained, err := db.federation.GetSource(ctx, source.TenantID, source.ID)
	if err != nil || retained.Revision != current.Revision || retained.Status != federation.SourceError || retained.LastError != workerSource.LastError || retained.SyncInterval != current.SyncInterval || retained.LastCompleteSnapshotID != snapshot.ID || retained.LastSyncAt == nil || !retained.LastSyncAt.Equal(now) {
		t.Fatalf("refused edit lost worker state: %+v, %v", retained, err)
	}
}
