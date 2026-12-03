package federation

import (
	"context"
	"errors"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
	"testing"
	"time"
)

type maintenancePolicy struct {
	enabled  bool
	interval time.Duration
	attempts int
	err      error
}

func (p *maintenancePolicy) WithAutomaticSourcePolicy(_ context.Context, _ string, _ time.Duration, _ int, read func(bool, time.Duration, int) error) error {
	if p.err != nil {
		return p.err
	}
	return read(p.enabled, p.interval, p.attempts)
}
func TestAutomaticAdmissionRechecksPausedOrPostponedSettings(t *testing.T) {
	now := time.Date(2026, 10, 13, 14, 0, 0, 0, time.UTC)
	completed := now.Add(-2 * time.Minute)
	sources := NewMemoryStore()
	source := Source{ID: "00000000-0000-7000-8000-000000000010", TenantID: "00000000-0000-7000-8000-000000000001", Revision: 1, Status: SourceActive, Type: SourceARDManifest, RetrievalMode: RetrievalIndexed, UpdateMode: UpdateAutomatic, PolicyDigest: federationTestPolicyDigest, UpdatedAt: now.Add(-time.Hour), LastCompleteSnapshotID: "snapshot"}
	sources.sources[source.ID] = source
	sources.snapshots["snapshot"] = Snapshot{TenantID: source.TenantID, SourceID: source.ID, SourceRevision: source.Revision, State: SnapshotComplete, EnumerationComplete: true, CompletedAt: &completed}
	work := jobs.NewMemoryStore()
	policy := &maintenancePolicy{enabled: true, interval: time.Minute, attempts: 2}
	store, err := NewMemoryMaintenanceStore(sources, work, policy)
	if err != nil {
		t.Fatal(err)
	}
	candidates, err := store.ListDueAutomaticSources(t.Context(), now, time.Minute, federationTestPolicyDigest, 1)
	if err != nil || len(candidates) != 1 {
		t.Fatal(candidates, err)
	}
	job := jobs.Job{ID: "00000000-0000-7000-8000-000000000011", TenantID: source.TenantID, Kind: "source.sync", State: jobs.StateQueued, AttemptLimit: 5, CreatedAt: now, UpdatedAt: now, NotBefore: now, DeduplicationKey: "automatic"}
	policy.enabled = false
	if selected, err := store.ListDueAutomaticSources(t.Context(), now, time.Minute, federationTestPolicyDigest, 1); err != nil || len(selected) != 0 {
		t.Fatal(selected, err)
	}
	if _, _, err = store.AdmitAutomaticSync(t.Context(), candidates[0], job, time.Minute, federationTestPolicyDigest, 32); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
		t.Fatal("paused admission", err)
	}
	policy.enabled = true
	policy.interval = time.Hour
	if _, _, err = store.AdmitAutomaticSync(t.Context(), candidates[0], job, time.Minute, federationTestPolicyDigest, 32); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
		t.Fatal("postponed admission", err)
	}
	policy.interval = time.Minute
	admitted, reused, err := store.AdmitAutomaticSync(t.Context(), candidates[0], job, time.Minute, federationTestPolicyDigest, 32)
	if err != nil || reused || admitted.AttemptLimit != 2 {
		t.Fatal(admitted, reused, err)
	}
	policy.enabled = false
	policy.attempts = 9
	retained, err := work.Get(t.Context(), source.TenantID, job.ID)
	if err != nil || retained.AttemptLimit != 2 {
		t.Fatal("policy rewrote admitted work", retained, err)
	}
	policy.err = errors.New("policy unavailable")
	if _, err = store.ListDueAutomaticSources(t.Context(), now, time.Minute, federationTestPolicyDigest, 1); !errors.Is(err, policy.err) {
		t.Fatal("read failure inherited", err)
	}
	if _, _, err = store.AdmitAutomaticSync(t.Context(), candidates[0], job, time.Minute, federationTestPolicyDigest, 32); !errors.Is(err, policy.err) {
		t.Fatal("admission failure inherited", err)
	}
}

func TestMemorySourceIntervalAnchors(t *testing.T) {
	manager, sources, _, _, source, _ := newChangePreviewTest(t)
	policy := &maintenancePolicy{enabled: true, interval: 6 * time.Hour, attempts: 2}
	store, err := NewMemoryMaintenanceStore(sources, jobs.NewMemoryStore(), policy)
	if err != nil {
		t.Fatal(err)
	}
	memory, ok := store.(*memoryMaintenanceStore)
	if !ok {
		t.Fatalf("unexpected maintenance store %T", store)
	}
	admissions := memory.last
	fast := source
	fast.ID = "second"
	fast.Endpoint = "https://fast.example/catalog"
	fast.SyncInterval = catalog.SourceSyncInterval(time.Minute)
	fast.UpdateMode = UpdateAutomatic
	if _, err = sources.CreateSource(t.Context(), fast); err != nil {
		t.Fatal(err)
	}
	source.UpdateMode = UpdateAutomatic
	sources.sources[source.ID] = source
	anchor := source.UpdatedAt
	for _, src := range []Source{source, fast} {
		admissions[src.TenantID+"/"+src.ID+"/1"] = anchor
		// A failed attempt can update the source without creating a revision.
		src.UpdatedAt = anchor.Add(time.Minute)
		sources.sources[src.ID] = src
	}
	list := func(now time.Time) []MaintenanceCandidate {
		t.Helper()
		rows, err := store.ListDueAutomaticSources(t.Context(), now, time.Minute, manager.fetcher.PolicyDigest(), 10)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	rows := list(anchor.Add(3 * time.Minute))
	if len(rows) != 1 || rows[0].SourceID != fast.ID {
		t.Fatalf("expected only fast source, got %+v", rows)
	}
	if got := list(anchor.Add(7 * time.Hour)); len(got) != 2 {
		t.Fatal("slow source never due", got)
	}
	// A prior revision's successful snapshot still supplies discovery evidence.
	completed := anchor.Add(time.Minute)
	fast.LastSyncAt, fast.UpdatedAt, fast.LastCompleteSnapshotID = &completed, completed, "previous"
	snapshot := Snapshot{ID: fast.LastCompleteSnapshotID, TenantID: fast.TenantID, SourceID: fast.ID, SourceRevision: 1, State: SnapshotComplete, EnumerationComplete: true, StartedAt: anchor, CompletedAt: &completed}
	if _, _, err := sources.CommitSync(t.Context(), snapshot, nil, fast, 1); err != nil {
		t.Fatal(err)
	}
	fast.Revision++
	fast.UpdatedAt = anchor.Add(2 * time.Minute)
	fast.SyncInterval = catalog.SourceSyncInterval(time.Hour)
	updated, err := sources.UpdateSource(t.Context(), fast, 1)
	if err != nil || updated.LastCompleteSnapshotID != snapshot.ID {
		t.Fatal("revision lost previous enumeration", updated, err)
	}
	rows = list(anchor.Add(10 * time.Minute))
	if len(rows) != 1 || rows[0].SourceID != fast.ID || rows[0].SourceRevision != 2 {
		t.Fatal("previous snapshot delayed new revision", rows)
	}
	admissions[fast.TenantID+"/"+fast.ID+"/2"] = fast.UpdatedAt
	if got := list(anchor.Add(10 * time.Minute)); len(got) != 0 {
		t.Fatal("same-instant admission missed", got)
	}
}
