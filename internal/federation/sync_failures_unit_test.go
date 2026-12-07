package federation

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
)

type syncFailureStore struct {
	Store
	current func(string, string, int) ([]Observation, bool, error)
	commit  func(Snapshot, []Observation, Source, int64, []MutationEvidence) (Snapshot, Source, error)
}

func (s syncFailureStore) ListCurrentObservations(_ context.Context, tenant, source string, limit int) ([]Observation, bool, error) {
	return s.current(tenant, source, limit)
}

func (s syncFailureStore) CommitSync(_ context.Context, snapshot Snapshot, observations []Observation, source Source, revision int64, evidence ...MutationEvidence) (Snapshot, Source, error) {
	return s.commit(snapshot, observations, source, revision, evidence)
}

func TestSyncPreparationFailuresPreserveLastCompleteMembership(t *testing.T) {
	const member = "urn:air:remote.example:agents:one"
	body := []byte(`{"entries":[{"identifier":"` + member + `","displayName":"One","type":"application/a2a-agent-card+json","data":{"name":"One"}}]}`)
	for _, mode := range []string{"current observations unavailable", "current observations overflow", "failed snapshot commit"} {
		t.Run(mode, func(t *testing.T) {
			manager, store, clk, evidence, source, _ := newChangePreviewTest(t)
			ctx := audit.WithJobExecution(auditEvidenceContext(), audit.JobExecution{
				ID: "00000000-0000-7000-8000-000000000910", Kind: "source.sync", Attempt: 1, Initiator: auditEvidenceMembershipID, Trigger: "manual",
			})
			manager.fetcher = fixedAuditFetcher{result: fetcher.Result{Status: 200, FinalURL: source.Endpoint, MediaType: "application/ard+json", Body: body}}
			baseline, err := manager.Sync(ctx, source.ID)
			if err != nil || baseline.State != SnapshotComplete || baseline.MemberCount != 1 {
				t.Fatalf("healthy synchronization: %+v, %v", baseline, err)
			}
			current, err := store.GetSource(ctx, source.TenantID, source.ID)
			if err != nil || current.LastCompleteSnapshotID != baseline.ID {
				t.Fatalf("healthy synchronization did not activate membership: %+v, %v", current, err)
			}
			initial, _, err := store.ListCurrentObservations(ctx, source.TenantID, source.ID, 10)
			if err != nil || len(initial) != 1 || initial[0].Identifier != member {
				t.Fatalf("healthy synchronization did not retain the observation: %+v, %v", initial, err)
			}
			audits, outbox := len(evidence.audit), len(evidence.outbox)
			clk.Advance(time.Minute)
			readErr := errors.New("current observation view unavailable")
			fetchErr := errors.New("outbound enumeration unavailable")
			commitErr := errors.New("failed snapshot persistence unavailable")
			reads, commits := 0, 0
			manager.store = syncFailureStore{
				Store: store,
				current: func(tenant, sourceID string, limit int) ([]Observation, bool, error) {
					reads++
					if tenant != source.TenantID || sourceID != source.ID || limit != MaxSynchronizationEntries {
						t.Fatalf("lost current observation boundary: %q %q %d", tenant, sourceID, limit)
					}
					if mode == "current observations overflow" {
						return nil, true, nil
					}
					return nil, false, readErr
				},
				commit: func(snapshot Snapshot, items []Observation, attempted Source, revision int64, evidence []MutationEvidence) (Snapshot, Source, error) {
					commits++
					if mode != "failed snapshot commit" {
						t.Fatal("incomplete current view reached synchronization commit")
					}
					if snapshot.State != SnapshotFailed || snapshot.EnumerationComplete || snapshot.WithdrawalAuthority || len(items) != 0 ||
						attempted.LastCompleteSnapshotID != baseline.ID || revision != source.Revision || len(evidence) != 1 || evidence[0].Audit.Action != audit.ActionSourceSyncFailed {
						t.Fatalf("failed attempt did not preserve membership or audit scope: snapshot=%+v source=%+v", snapshot, attempted)
					}
					return Snapshot{}, Source{}, commitErr
				},
			}
			if mode == "failed snapshot commit" {
				manager.fetcher = fixedAuditFetcher{err: fetchErr}
			}
			attempt, err := manager.Sync(ctx, source.ID)
			switch mode {
			case "current observations unavailable":
				if !errors.Is(err, readErr) || attempt.ID != "" || reads != 1 || commits != 0 {
					t.Fatalf("current observation failure returned %+v, %v, reads=%d commits=%d", attempt, err, reads, commits)
				}
			case "current observations overflow":
				if catalog.ErrorCodeOf(err) != catalog.CodeWorkLimitExceeded || attempt.ID != "" || reads != 1 || commits != 0 {
					t.Fatalf("current observation overflow returned %+v, %v, reads=%d commits=%d", attempt, err, reads, commits)
				}
			case "failed snapshot commit":
				if !errors.Is(err, fetchErr) || !errors.Is(err, commitErr) || attempt.State != SnapshotFailed || reads != 0 || commits != 1 {
					t.Fatalf("failed attempt lost its causes: %+v, %v, reads=%d commits=%d", attempt, err, reads, commits)
				}
			}
			retained, err := store.GetSource(ctx, source.TenantID, source.ID)
			if err != nil || !reflect.DeepEqual(retained, current) || len(store.snapshots) != 1 || len(evidence.audit) != audits || len(evidence.outbox) != outbox {
				t.Fatalf("failed synchronization changed durable state: source=%+v, %v, snapshots=%d, audit=%d outbox=%d", retained, err, len(store.snapshots), len(evidence.audit), len(evidence.outbox))
			}
			got, _, err := store.ListCurrentObservations(ctx, source.TenantID, source.ID, 10)
			if err != nil || !reflect.DeepEqual(got, initial) {
				t.Fatalf("failed synchronization changed retained observations: %+v, %v", got, err)
			}
		})
	}
}
