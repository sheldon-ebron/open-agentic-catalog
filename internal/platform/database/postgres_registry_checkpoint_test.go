package database

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/events"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
)

const registryDBJob = "00000000-0000-7000-8000-000000000033"
const registryDBSnapshot = "00000000-0000-7000-8000-000000000034"
const registryDBOwner = "registry-worker"

func registryAdapterFixture(t *testing.T) (*PostgresFederationStore, *identityScriptedTx, context.Context, federation.Source, federation.RegistryCheckpoint) {
	t.Helper()
	store, tx, ctx, source := federationAdapterFixture(t)
	source.Type = federation.SourceRegistry
	ctx, err := identity.WithInternalJobAuthority(ctx, "source.sync", source.TenantID, source.ID, registryDBJob, registryDBOwner, 2,
		func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := federation.RegistryCheckpoint{SnapshotID: registryDBSnapshot, BindingDigest: "sha256:" + strings.Repeat("b", 64),
		StartedAt: source.UpdatedAt, Pages: 1, Observed: 1, Requests: 3, NextToken: "private-cursor"}
	return store, tx, ctx, source, checkpoint
}

func registryAdapterRows(rows ...pgx.Row) []pgx.Row {
	return append([]pgx.Row{scriptedValueRow([]any{1})}, rows...)
}

func TestRegistryCheckpointOpenPreservesRetainedIdentityAndFencesRevision(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"resume", "changed binding", "stale claim", "changed source", "disabled source"} {
		t.Run(name, func(t *testing.T) {
			store, tx, ctx, source, retained := registryAdapterFixture(t)
			initial := federation.RegistryCheckpoint{SnapshotID: "different-snapshot", BindingDigest: retained.BindingDigest, StartedAt: retained.StartedAt.Add(time.Minute)}
			total := 4
			retained.ExpectedTotal = &total
			current := source
			if name == "changed source" {
				current.Revision++
			}
			if name == "disabled source" {
				current.Status = federation.SourcePaused
			}
			tx.queryRows = registryAdapterRows(federationSourceRow(t, current))
			if current.Revision == source.Revision && current.Status == source.Status {
				claim := scriptedValueRow([]any{registryDBJob})
				if name == "stale claim" {
					claim = scannerFunc(func(...any) error { return pgx.ErrNoRows })
				}
				tx.queryRows = append(tx.queryRows, claim)
			}
			if name == "resume" || name == "changed binding" {
				result := scriptedValueRow([]any{retained.SnapshotID, retained.BindingDigest, retained.StartedAt, retained.NextToken,
					retained.Pages, retained.Requests, retained.Observed, retained.ExpectedTotal, retained.Terminal})
				if name == "changed binding" {
					result = scannerFunc(func(...any) error { return pgx.ErrNoRows })
				}
				tx.queryRows = append(tx.queryRows, result)
			}
			got, err := store.OpenRegistryCheckpoint(ctx, source, initial)
			if name == "resume" {
				if err != nil || !reflect.DeepEqual(got, retained) || tx.rollbacks != 0 {
					t.Fatalf("resume = %+v, %v", got, err)
				}
			} else if catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed || got.SnapshotID != "" || tx.rollbacks != 1 {
				t.Fatalf("rejected open = %+v, %v, rollbacks %d", got, err, tx.rollbacks)
			}
			if len(tx.queryRows) != 0 {
				t.Fatal("expected query sequence was incomplete")
			}
			if name == "resume" || name == "changed binding" {
				wantInsert := []any{source.TenantID, registryDBJob, source.ID, source.Revision, initial.SnapshotID, initial.BindingDigest, initial.StartedAt}
				wantLookup := []any{source.TenantID, registryDBJob, source.ID, source.Revision, initial.BindingDigest}
				if !reflect.DeepEqual(tx.arguments, [][]any{wantInsert}) || !reflect.DeepEqual(tx.queryRowArguments[3], wantLookup) {
					t.Fatalf("open bindings: writes %v; reads %v", tx.arguments, tx.queryRowArguments)
				}
			} else if len(tx.arguments) != 0 {
				t.Fatalf("stale claim or source staged a run: %v", tx.arguments)
			}
		})
	}
}

func TestRegistryPageStagingRejectsDuplicateOrOverBudgetWithoutInsert(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		code      catalog.ErrorCode
		writes    int
		duplicate bool
	}{
		{name: "accepted", writes: 2},
		{name: "invalid page number", code: catalog.CodeInvalidArgument},
		{name: "duplicate exact keys in page", code: catalog.CodeInvalidArgument},
		{name: "duplicate prior cursor or member", duplicate: true, code: catalog.CodeInvalidArgument},
		{name: "durable staging budget", writes: 1, code: catalog.CodeWorkLimitExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, tx, ctx, source, checkpoint := registryAdapterFixture(t)
			page := federation.RegistryCheckpointPage{Number: 2, NextToken: "cursor+/=", Observed: 2, ExactDigests: []string{"first", "second"},
				CanonicalDigests: []string{"canonical"}, NormalizedDigests: []string{"normalized"}, Evidence: federation.RetrievalEvidence{ID: "page-two"}}
			switch tc.name {
			case "invalid page number":
				page.Number += 2
			case "duplicate exact keys in page":
				page.ExactDigests[1] = page.ExactDigests[0]
			default:
				tx.queryRows = registryAdapterRows(federationSourceRow(t, source), scriptedValueRow([]any{registryDBJob}), scriptedValueRow([]any{tc.duplicate}))
			}
			if tc.code == catalog.CodeWorkLimitExceeded {
				tx.execTags = []pgconn.CommandTag{pgconn.NewCommandTag("UPDATE 0")}
			}
			err := store.SaveRegistryPage(ctx, source, checkpoint, page)
			if (tc.code == "" && err != nil) || (tc.code != "" && catalog.ErrorCodeOf(err) != tc.code) || len(tx.statements) != tc.writes || len(tx.queryRows) != 0 {
				t.Fatalf("save = %v, writes %d, remaining queries %d", err, len(tx.statements), len(tx.queryRows))
			}
			if tc.writes != 0 {
				check := tx.queryRowArguments[3]
				wantCursorDigest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(page.NextToken)))
				if check[0] != source.TenantID || check[1] != registryDBJob || check[2] != wantCursorDigest ||
					!reflect.DeepEqual(check[3:], []any{page.ExactDigests, page.CanonicalDigests, page.NormalizedDigests}) {
					t.Fatalf("duplicate lookup = %v", check)
				}
				advance := tx.arguments[0]
				storedBytes, ok := advance[8].(int)
				if !reflect.DeepEqual(advance[:6], []any{source.TenantID, registryDBJob, checkpoint.BindingDigest, checkpoint.Pages, checkpoint.Requests, page.Observed}) ||
					advance[7] != page.NextToken || advance[9] != federation.MaxRegistryStagedBytes || !ok || storedBytes <= len(page.NextToken) {
					t.Fatalf("advance arguments = %v", advance)
				}
				if tc.writes == 2 {
					insert := tx.arguments[1]
					members, membersOK := insert[8].([]byte)
					evidence, evidenceOK := insert[7].([]byte)
					if insert[2] != page.Number || insert[3] != wantCursorDigest || !membersOK || string(members) != "[]" ||
						!evidenceOK || !strings.Contains(string(evidence), "page-two") {
						t.Fatalf("retained page arguments = %v", insert)
					}
				}
			}
		})
	}
}

func TestRegistryCheckpointBindsExistenceAndReservationToClaim(t *testing.T) {
	t.Parallel()
	for _, reserve := range []bool{false, true} {
		for _, accepted := range []bool{false, true} {
			store, tx, ctx, source, checkpoint := registryAdapterFixture(t)
			tx.queryRows = registryAdapterRows(federationSourceRow(t, source), scriptedValueRow([]any{registryDBJob}))
			wantClaim := []any{source.TenantID, registryDBJob, source.ID, source.Revision, registryDBOwner, 2}
			if reserve {
				if !accepted {
					tx.execTags = []pgconn.CommandTag{pgconn.NewCommandTag("UPDATE 0")}
				}
				err := store.ReserveRegistryRequest(ctx, source, checkpoint)
				if (accepted && err != nil) || (!accepted && catalog.ErrorCodeOf(err) != catalog.CodeWorkLimitExceeded) {
					t.Fatalf("reserve accepted %t: %v", accepted, err)
				}
				want := []any{source.TenantID, registryDBJob, checkpoint.BindingDigest, checkpoint.Pages, checkpoint.Requests,
					federation.MaxResumableRegistryRequests, federation.MaxRegistryConsecutiveFailures}
				if !reflect.DeepEqual(tx.arguments, [][]any{want}) {
					t.Fatalf("reservation parameters = %v", tx.arguments)
				}
			} else {
				tx.queryRows = append(tx.queryRows, scriptedValueRow([]any{accepted}))
				exists, err := store.HasRegistryCheckpoint(ctx, source)
				if err != nil || exists != accepted || !reflect.DeepEqual(tx.queryRowArguments[3], []any{source.TenantID, registryDBJob}) {
					t.Fatalf("exists = %t, %v, reads %v", exists, err, tx.queryRowArguments)
				}
			}
			if !reflect.DeepEqual(tx.queryRowArguments[2], wantClaim) {
				t.Fatalf("Job fence = %v, want %v", tx.queryRowArguments[2], wantClaim)
			}
		}
	}
}

func TestRegistryCheckpointRetryAccountingAndOwnedHandoff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		failures  int
		window    time.Duration
		hint      time.Duration
		delay     time.Duration
		handedOff bool
		exhausted bool
		claimLost bool
	}{
		{name: "exponential delay", failures: 2, window: time.Minute, hint: time.Second, delay: 4 * time.Second, handedOff: true},
		{name: "upstream minimum", failures: 1, window: time.Minute, hint: 13 * time.Second, delay: 13 * time.Second, handedOff: true},
		{name: "deadline equality", failures: 1, window: 2 * time.Second, exhausted: true},
		{name: "last permitted failure", failures: federation.MaxRegistryConsecutiveFailures, window: time.Minute},
		{name: "lost while handing off", failures: 1, window: time.Minute, handedOff: true, claimLost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, tx, ctx, source, checkpoint := registryAdapterFixture(t)
			now := checkpoint.StartedAt.Add(time.Minute)
			tx.queryRows = registryAdapterRows(federationSourceRow(t, source), scriptedValueRow([]any{registryDBJob}), scriptedValueRow([]any{tc.failures}))
			if tc.handedOff {
				row := scriptedValueRow([]any{jobs.StateWaiting})
				if tc.claimLost {
					row = scannerFunc(func(...any) error { return pgx.ErrNoRows })
				}
				tx.queryRows = append(tx.queryRows, row)
			}
			delay, err := store.DeferRegistryRequest(ctx, source, checkpoint, now, now.Add(tc.window), tc.hint)
			if delay != tc.delay || tc.claimLost && catalog.ErrorCodeOf(err) != catalog.CodeConflict || !tc.claimLost && err != nil || len(tx.queryRows) != 0 {
				t.Fatalf("delay %v, error %v, unconsumed queries %d", delay, err, len(tx.queryRows))
			}
			wantRetry := []any{source.TenantID, registryDBJob, checkpoint.BindingDigest, checkpoint.Pages, checkpoint.Requests, federation.MaxRegistryConsecutiveFailures}
			if !reflect.DeepEqual(tx.queryRowArguments[3], wantRetry) {
				t.Fatalf("retry accounting = %v", tx.queryRowArguments[3])
			}
			if tc.handedOff {
				want := []any{source.TenantID, registryDBJob, registryDBOwner, 2, now, now.Add(max(2*time.Second, tc.delay))}
				if !reflect.DeepEqual(tx.queryRowArguments[4], want) {
					t.Fatalf("handoff args = %v, want %v", tx.queryRowArguments[4], want)
				}
			}
			if tc.exhausted {
				want := [][]any{{source.TenantID, registryDBJob, federation.MaxRegistryConsecutiveFailures}}
				if !reflect.DeepEqual(tx.arguments, want) {
					t.Fatalf("missing durable retry exhaustion: %v", tx.arguments)
				}
			} else if len(tx.arguments) != 0 {
				t.Fatalf("unexpected writes: %v", tx.arguments)
			}
		})
	}
}

func TestRegistryCheckpointLoadRebuildsPrivateMembersAndRejectsBadStaging(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"round trip", "out of order", "malformed evidence", "malformed members", "unexpected member", "nonterminal", "foreign claim"} {
		t.Run(name, func(t *testing.T) {
			store, tx, ctx, source, checkpoint := registryAdapterFixture(t)
			checkpoint.Terminal = name != "nonterminal"
			if name == "foreign claim" {
				source.ID = "other-source"
			}
			want := federation.Observation{ID: "member", TenantID: source.TenantID, SourceID: source.ID, SnapshotID: checkpoint.SnapshotID,
				Identifier: "urn:air:registry.example:default:entry", RawEntry: []byte(`{  "a": 1 }`), NormalizedEntry: []byte(`{"a":1}`),
				ArtworkMetadata: []byte(`{"icon":"retained"}`), RatingsMetadata: []byte(`{"count":5}`),
				SearchDisplayName: "display", SearchDescription: "description", SearchPublisher: "publisher", SearchTags: []string{"tag"}, SearchQueries: []string{"query"},
				Occurrence: federation.ObservationOccurrence{SourceRevision: source.Revision, SnapshotID: checkpoint.SnapshotID, EntryLocation: "/items/0", EvidenceComplete: true}}
			evidence := federation.RetrievalEvidence{ID: "page", ReceivedBody: true, RepresentationDigest: "sha256:" + strings.Repeat("a", 64)}
			rawEvidence, err := json.Marshal(evidence)
			if err != nil {
				t.Fatal(err)
			}
			staging, err := registryMembersJSON([]federation.Observation{want})
			if err != nil {
				t.Fatal(err)
			}
			page := 1
			switch name {
			case "out of order":
				page = 2
			case "malformed evidence":
				rawEvidence = []byte(`{"id":{}}`)
			case "malformed members":
				staging = []byte(`{"id":"unexpected object"}`)
			case "unexpected member":
				checkpoint.Observed = 0
			}
			rows := &identityScriptedRows{values: [][]any{{page, rawEvidence, staging}}}
			tx.queryRows = registryAdapterRows()
			tx.queryResults = []identityQueryResult{{rows: rows}}
			members, evidenceList, err := store.LoadRegistrySnapshot(ctx, source, checkpoint)
			if name == "round trip" {
				if err != nil || !reflect.DeepEqual(members, []federation.Observation{want}) || !reflect.DeepEqual(evidenceList, []federation.RetrievalEvidence{evidence}) {
					t.Fatalf("retained round trip = %+v / %+v, %v", members, evidenceList, err)
				}
			} else {
				code := catalog.CodeDependencyUnavailable
				if name == "nonterminal" || name == "foreign claim" {
					code = catalog.CodeForbidden
				}
				if catalog.ErrorCodeOf(err) != code || len(members) != 0 || len(evidenceList) != 0 {
					t.Fatalf("rejected staging = %+v / %+v, %v", members, evidenceList, err)
				}
				if code == catalog.CodeForbidden {
					if len(tx.queryArguments) != 0 {
						t.Fatal("unauthorized load reached staging")
					}
					return
				}
			}
			if !rows.closed || !reflect.DeepEqual(tx.queryArguments, [][]any{{source.TenantID, registryDBJob, checkpoint.BindingDigest, checkpoint.Pages + 1}}) {
				t.Fatalf("staging read parameters = %v, closed = %t", tx.queryArguments, rows.closed)
			}
		})
	}
}

func TestRegistryCheckpointCompletionRequiresEligibleReceiptAndCurrentClaim(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		tags   []pgconn.CommandTag
		stale  bool
		writes int
	}{
		{name: "completed", writes: 3},
		{name: "ineligible receipt", tags: []pgconn.CommandTag{pgconn.NewCommandTag("UPDATE 0")}, writes: 1},
		{name: "cancelled at visibility boundary", stale: true, writes: 2},
		{name: "expired at final write", tags: []pgconn.CommandTag{pgconn.NewCommandTag("UPDATE 1"), pgconn.NewCommandTag("DELETE 1"), pgconn.NewCommandTag("UPDATE 0")}, writes: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, tx, ctx, source, checkpoint := registryAdapterFixture(t)
			completed := checkpoint.StartedAt.Add(time.Minute)
			snapshot := federation.Snapshot{ID: checkpoint.SnapshotID, SourceID: source.ID, State: federation.SnapshotComplete,
				CompletedAt: &completed, Retrievals: []federation.RetrievalEvidence{{ID: "page"}}}
			tx.execTags = tc.tags
			if tc.writes > 1 {
				row := scriptedValueRow([]any{registryDBJob})
				if tc.stale {
					row = scannerFunc(func(...any) error { return pgx.ErrNoRows })
				}
				tx.queryRows = []pgx.Row{row}
			}
			err := completeRegistryJob(ctx, tx, source, snapshot)
			if len(tx.statements) != tc.writes || len(tx.queryRows) != 0 || tc.name == "completed" && err != nil ||
				tc.name != "completed" && catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
				t.Fatalf("completion = %v, writes %v, unconsumed queries %d", err, tx.statements, len(tx.queryRows))
			}
			if !reflect.DeepEqual(tx.arguments[0], []any{source.TenantID, registryDBJob, source.ID, source.Revision, snapshot.ID, 1}) {
				t.Fatalf("receipt binding = %v", tx.arguments[0])
			}
			if tc.writes >= 2 && (!strings.Contains(tx.statements[1], "DELETE FROM source_registry_pages") ||
				!reflect.DeepEqual(tx.arguments[1], []any{source.TenantID, registryDBJob})) {
				t.Fatalf("staging cleanup = %v", tx.arguments[1])
			}
			if tc.writes == 3 {
				args := tx.arguments[2]
				var result jobs.SnapshotReference
				raw, ok := args[3].([]byte)
				if !ok {
					t.Fatalf("invalid result parameter %T", args[3])
				}
				if err := json.Unmarshal(raw, &result); err != nil {
					t.Fatal(err)
				}
				wantResult := jobs.SnapshotReference{ID: snapshot.ID, SourceID: source.ID, State: string(snapshot.State)}
				if result != wantResult || !reflect.DeepEqual(args[:3], []any{source.TenantID, registryDBJob, 2}) ||
					!reflect.DeepEqual(args[4:], []any{completed, registryDBOwner, source.ID, source.Revision}) {
					t.Fatalf("job completion = %+v, parameters %v", result, args)
				}
			}
		})
	}
}

type registryBatchTx struct {
	pgx.Tx
	recorded []*pgx.Batch
	failAt   int
}

type registryBatchResult struct {
	pgx.BatchResults
	err error
}

func (r registryBatchResult) Close() error { return r.err }

func (tx *registryBatchTx) SendBatch(_ context.Context, batch *pgx.Batch) pgx.BatchResults {
	tx.recorded = append(tx.recorded, batch)
	if len(tx.recorded) == tx.failAt {
		return registryBatchResult{err: &pgconn.PgError{Code: "23505", Message: "fixture batch rejected"}}
	}
	return registryBatchResult{}
}

func TestRegistryObservationBatchesBindOccurrenceAndStopOnFailure(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 9, 1, 11, 0, 0, 0, time.UTC)
	members := make([]federation.Observation, 101)
	for i := range members {
		members[i] = federation.Observation{TenantID: restoreTestTenant, SourceID: "source", SnapshotID: registryDBSnapshot,
			ID: "candidate", RawEntry: []byte(`{"entry":1}`), ExactEntryDigest: "raw-digest", NormalizedEntryDigest: "normalized-digest",
			Occurrence: federation.ObservationOccurrence{SourceRevision: 7, RetrievalDigest: "page-digest", EntryLocation: "/items/0",
				EvidenceComplete: true, ObservedAt: at, NormalizationInputDigest: "input-digest"}}
	}
	for _, failAt := range []int{0, 1} {
		tx := &registryBatchTx{failAt: failAt}
		err := writeRegistryObservations(t.Context(), tx, members)
		if failAt != 0 {
			if err == nil || len(tx.recorded) != failAt {
				t.Fatalf("batch failure = %v; writes %d", err, len(tx.recorded))
			}
			continue
		}
		if err != nil || len(tx.recorded) != 2 || tx.recorded[0].Len() != 100 || tx.recorded[1].Len() != 1 {
			t.Fatalf("batching = %v; writes %d", err, len(tx.recorded))
		}
		for _, batch := range tx.recorded {
			query := batch.QueuedQueries[0]
			args := query.Arguments
			if !strings.Contains(query.SQL, "FROM retained") || args[1] != restoreTestTenant || args[2] != "source" || args[3] != registryDBSnapshot ||
				args[13] != "raw-digest" || args[14] != "normalized-digest" ||
				!reflect.DeepEqual(args[29:], []any{int64(7), "page-digest", "/items/0", true, at, "input-digest"}) {
				t.Fatalf("occurrence arguments = %v", args)
			}
		}
	}
}

func TestRegistrySnapshotCommitRequiresStandaloneClaim(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"missing Job claim", "existing command transaction"} {
		t.Run(name, func(t *testing.T) {
			store, tx, ctx, source, checkpoint := registryAdapterFixture(t)
			if name == "missing Job claim" {
				ctx = t.Context()
			}
			snapshot := federation.Snapshot{ID: checkpoint.SnapshotID, TenantID: source.TenantID, SourceID: source.ID,
				SourceRevision: source.Revision, RegistryCheckpointCommit: true}
			gotSnapshot, gotSource, err := store.CommitSync(ctx, snapshot, nil, source, source.Revision)
			if catalog.ErrorCodeOf(err) != catalog.CodeForbidden || gotSnapshot.ID != "" || gotSource.ID != "" ||
				len(tx.queryRowStatements) != 0 || len(tx.statements) != 0 {
				t.Fatalf("rejected publication = %+v, %+v, %v; reads %d, writes %d", gotSnapshot, gotSource, err, len(tx.queryRowStatements), len(tx.statements))
			}
		})
	}
}

func TestRegistryCheckpointWriteFailuresStopAndRollBack(t *testing.T) {
	t.Parallel()
	fault := errors.New("scripted driver failure")
	failedRow := scannerFunc(func(...any) error { return fault })
	for _, tc := range []struct {
		name      string
		operation string
		queryErr  bool
		writes    int
		reads     int
	}{
		{name: "source reread", operation: "open", queryErr: true, reads: 2},
		{name: "initial checkpoint insert", operation: "open", writes: 1, reads: 3},
		{name: "reserve request", operation: "reserve", writes: 1, reads: 3},
		{name: "retry accounting", operation: "defer", queryErr: true, reads: 4},
		{name: "duplicate lookup", operation: "save", queryErr: true, reads: 4},
		{name: "page counter advance", operation: "save", writes: 1, reads: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, tx, ctx, source, checkpoint := registryAdapterFixture(t)
			if tc.name == "source reread" {
				tx.queryRows = registryAdapterRows(failedRow)
			} else {
				tx.queryRows = registryAdapterRows(federationSourceRow(t, source), scriptedValueRow([]any{registryDBJob}))
				if tc.queryErr {
					tx.queryRows = append(tx.queryRows, failedRow)
				} else if tc.operation == "save" {
					tx.queryRows = append(tx.queryRows, scriptedValueRow([]any{false}))
				}
			}
			if !tc.queryErr {
				tx.execErrors = []error{fault}
			}
			var err error
			switch tc.operation {
			case "open":
				_, err = store.OpenRegistryCheckpoint(ctx, source, checkpoint)
			case "reserve":
				err = store.ReserveRegistryRequest(ctx, source, checkpoint)
			case "defer":
				_, err = store.DeferRegistryRequest(ctx, source, checkpoint, checkpoint.StartedAt, checkpoint.StartedAt.Add(time.Minute), 0)
			case "save":
				err = store.SaveRegistryPage(ctx, source, checkpoint, federation.RegistryCheckpointPage{Number: 2})
			}
			if !errors.Is(err, fault) || catalog.ErrorCodeOf(err) != catalog.CodeDependencyUnavailable ||
				len(tx.statements) != tc.writes || len(tx.queryRowStatements) != tc.reads || tx.commits != 0 || tx.rollbacks != 1 {
				t.Fatalf("failed %s: %v, reads %d, writes %d, commits %d, rollbacks %d",
					tc.operation, err, len(tx.queryRowStatements), len(tx.statements), tx.commits, tx.rollbacks)
			}
		})
	}
}

func TestRegistryStagingRefusesOversizeAndUnencodablePageBeforeWrites(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"oversize retained member", "unencodable evidence time"} {
		t.Run(name, func(t *testing.T) {
			store, tx, ctx, source, checkpoint := registryAdapterFixture(t)
			page := federation.RegistryCheckpointPage{Number: checkpoint.Pages + 1}
			if name == "oversize retained member" {
				page.Observed = 1
				page.ExactDigests = []string{"entry"}
				page.Members = []federation.Observation{{RawEntry: []byte(strings.Repeat("x", 4<<20))}}
			} else {
				page.Evidence.FetchedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
			}
			err := store.SaveRegistryPage(ctx, source, checkpoint, page)
			var encodeErr *json.MarshalerError
			if name == "oversize retained member" && catalog.ErrorCodeOf(err) != catalog.CodeWorkLimitExceeded ||
				name == "unencodable evidence time" && !errors.As(err, &encodeErr) ||
				len(tx.queryRowStatements) != 0 || len(tx.statements) != 0 {
				t.Fatalf("invalid page reached database or lost its error: %v", err)
			}
		})
	}
}

func TestRegistryLoadReadAndDecodeFailuresExposeNoStagedInventory(t *testing.T) {
	t.Parallel()
	fault := errors.New("scripted read failure")
	for _, name := range []string{"query", "scan"} {
		t.Run(name, func(t *testing.T) {
			store, tx, ctx, source, checkpoint := registryAdapterFixture(t)
			checkpoint.Terminal = true
			tx.queryRows = registryAdapterRows()
			rows := &identityScriptedRows{values: [][]any{{1, []byte(`{}`), []byte(`[]`)}, {2}}}
			result := identityQueryResult{rows: rows}
			if name == "query" {
				result = identityQueryResult{err: fault}
			}
			tx.queryResults = []identityQueryResult{result}
			members, evidence, err := store.LoadRegistrySnapshot(ctx, source, checkpoint)
			if len(members) != 0 || len(evidence) != 0 || catalog.ErrorCodeOf(err) != catalog.CodeDependencyUnavailable || tx.rollbacks != 1 {
				t.Fatalf("read failure exposed partial staging: %v, %v, %v", members, evidence, err)
			}
			if name == "query" && !errors.Is(err, fault) || name == "scan" && !rows.closed {
				t.Fatalf("read failure lost its cause or leaked rows: %v", err)
			}
		})
	}
}

func TestRegistryFinalizationFailsClosedOnReceiptCleanupAndJobWrite(t *testing.T) {
	t.Parallel()
	fault := errors.New("scripted finalization failure")
	for _, tc := range []struct {
		name   string
		errors []error
		writes int
		reads  int
	}{
		{name: "write receipt", errors: []error{fault}, writes: 1},
		{name: "delete private pages", errors: []error{nil, fault}, writes: 2},
		{name: "write terminal Job state", errors: []error{nil, nil, fault}, writes: 3, reads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, tx, ctx, source, checkpoint := registryAdapterFixture(t)
			completed := checkpoint.StartedAt.Add(time.Minute)
			snapshot := federation.Snapshot{ID: checkpoint.SnapshotID, SourceID: source.ID, State: federation.SnapshotComplete, CompletedAt: &completed}
			tx.execErrors = tc.errors
			if tc.reads > 0 {
				tx.queryRows = []pgx.Row{scriptedValueRow([]any{registryDBJob})}
			}
			if err := completeRegistryJob(ctx, tx, source, snapshot); !errors.Is(err, fault) ||
				catalog.ErrorCodeOf(err) != catalog.CodeDependencyUnavailable || len(tx.statements) != tc.writes || len(tx.queryRowStatements) != tc.reads {
				t.Fatalf("completion stepped past failure %v; writes %d, lease reads %d", err, len(tx.statements), len(tx.queryRowStatements))
			}
		})
	}
}

func TestRegistrySQLHelpersRejectUnboundJobBeforeIO(t *testing.T) {
	t.Parallel()
	_, tx, ctx, source, checkpoint := registryAdapterFixture(t)
	source.ID = "different-source"
	snapshot := federation.Snapshot{ID: checkpoint.SnapshotID, SourceID: source.ID}
	if _, err := registryClaim(ctx, tx, source); catalog.ErrorCodeOf(err) != catalog.CodeForbidden {
		t.Fatalf("foreign lease verified: %v", err)
	}
	if err := completeRegistryJob(ctx, tx, source, snapshot); catalog.ErrorCodeOf(err) != catalog.CodeForbidden {
		t.Fatalf("foreign lease admitted to completion: %v", err)
	}
	if len(tx.statements) != 0 || len(tx.queryRowStatements) != 0 {
		t.Fatal("foreign claim touched SQL")
	}
}

type registryPublicationConnection struct{ tx pgx.Tx }

func (c registryPublicationConnection) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	return c.tx, nil
}

func TestRegistryPublicationCommitsReconciliationEvidenceAndJobTogether(t *testing.T) {
	t.Parallel()
	fault := errors.New("scripted publication failure")
	for _, tc := range []struct {
		name        string
		wantWrites  int
		wantReads   int
		wantCommits int
		wantBatches int
	}{
		{name: "success", wantWrites: 9, wantReads: 5, wantCommits: 1, wantBatches: 1},
		{name: "count read fails", wantWrites: 1, wantReads: 3},
		{name: "snapshot encoding fails", wantWrites: 1, wantReads: 4},
		{name: "batch fails", wantWrites: 2, wantReads: 4, wantBatches: 1},
		{name: "audit fails", wantWrites: 5, wantReads: 4, wantBatches: 1},
		{name: "lease lost at finalization", wantWrites: 8, wantReads: 5, wantBatches: 1},
		{name: "transaction commit fails", wantWrites: 9, wantReads: 5, wantCommits: 1, wantBatches: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, scripted, _, current, _ := registryAdapterFixture(t)
			current.RegistryListURL = "https://registry.example/ard/agents"
			current.LastCompleteSnapshotID = "previous-snapshot"
			snapshot, member := federationSyncFixture(t, current)
			snapshot.RegistryCheckpointCommit, snapshot.ReconcileCurrentView, snapshot.WithdrawalAuthority = true, true, false
			snapshot.RetrievalStates, snapshot.RetrievalInvalidations = nil, nil
			source := current
			source.LastCompleteSnapshotID, source.LastSyncAt, source.UpdatedAt = snapshot.ID, snapshot.CompletedAt, *snapshot.CompletedAt
			ctx, err := identity.WithInternalJobAuthority(t.Context(), "source.sync", source.TenantID, source.ID, registryDBJob, registryDBOwner, 2,
				func(context.Context) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			facts := map[string]any{"sourceId": source.ID, "sourceRevision": source.Revision, "state": string(snapshot.State),
				"policyDigest": source.PolicyDigest, "memberCount": 1, "added": 1, "updated": 0, "withdrawn": 0,
				"jobId": registryDBJob, "jobKind": "source.sync", "jobAttempt": 2, "trigger": "manual"}
			record := currentTestAuditFacts(t, audit.ActionSourceSyncCompleted, "source_snapshot", snapshot.ID, *snapshot.CompletedAt, facts)
			event := &catalog.OutboxEvent{ID: "00000000-0000-7000-8000-000000000099", TenantID: source.TenantID, Type: events.CanonicalType(record.Action),
				Subject: snapshot.ID, CreatedAt: record.At}
			evidence, err := federation.FinalizeSyncEvidence(federation.MutationEvidence{Audit: record, Outbox: event}, snapshot)
			if err != nil {
				t.Fatal(err)
			}
			publicationEvidence := []federation.MutationEvidence{evidence}
			batch := &registryBatchTx{Tx: scripted}
			scripted.queryRows = registryAdapterRows(federationSourceRow(t, current), scriptedValueRow([]any{0, 1}), scriptedValueRow([]any{0}), scriptedValueRow([]any{registryDBJob}))
			switch tc.name {
			case "count read fails":
				scripted.queryRows[2] = scannerFunc(func(...any) error { return fault })
			case "snapshot encoding fails":
				// PostgreSQL accepts years outside the retained JSON timestamp range.
				invalid := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
				snapshot.CompletedAt = &invalid
				publicationEvidence = nil
			case "batch fails":
				batch.failAt = 1
			case "audit fails":
				scripted.execErrors = []error{nil, nil, nil, nil, fault}
			case "lease lost at finalization":
				scripted.queryRows[4] = scannerFunc(func(...any) error { return pgx.ErrNoRows })
			case "transaction commit fails":
				scripted.commitErr = fault
			}
			connection := registryPublicationConnection{tx: batch}
			got, err := commitRegistrySync(ctx, connection, snapshot, []federation.Observation{member}, source, source.Revision,
				publicationEvidence)
			if len(scripted.statements) != tc.wantWrites || len(scripted.queryRowStatements) != tc.wantReads ||
				scripted.commits != tc.wantCommits || len(batch.recorded) != tc.wantBatches || scripted.rollbacks != 1 {
				t.Fatalf("publication %v, writes %d, reads %d, commits %d, batches %d, cleanup %d",
					err, len(scripted.statements), len(scripted.queryRowStatements), scripted.commits, len(batch.recorded), scripted.rollbacks)
			}
			admission := scripted.queryRowStatements[0]
			if strings.Contains(admission, "FOR SHARE") || !reflect.DeepEqual(scripted.queryRowArguments[0],
				[]any{source.TenantID, registryDBJob, registryDBOwner, 2, "source.sync"}) {
				t.Fatalf("initial admission should allow heartbeats: %v", scripted.queryRowArguments[0])
			}
			if !reflect.DeepEqual(scripted.queryRowArguments[2], []any{source.TenantID, source.ID, []string{member.SourceKey}, []string{member.IdentityDigest}}) {
				t.Fatalf("membership counts lost exact inventory binding: %v", scripted.queryRowArguments[2])
			}
			if tc.name != "success" {
				if err == nil || got.snapshot.ID != "" || got.source.ID != "" {
					t.Fatalf("aborted publication yielded success: %+v, %v", got, err)
				}
				switch tc.name {
				case "lease lost at finalization":
					if catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
						t.Fatalf("lost lease returned %v", err)
					}
				case "batch fails":
					var dbErr *pgconn.PgError
					if !errors.As(err, &dbErr) || dbErr.Code != "23505" {
						t.Fatalf("batch failure returned %v", err)
					}
				case "snapshot encoding fails":
					var encodeErr *json.MarshalerError
					if catalog.ErrorCodeOf(err) != catalog.CodeInternal || !errors.As(err, &encodeErr) {
						t.Fatalf("snapshot encoding returned %v", err)
					}
				default:
					if !errors.Is(err, fault) {
						t.Fatalf("publication failure lost its cause: %v", err)
					}
				}
				return
			}
			if err != nil || got.snapshot.ID != snapshot.ID || got.source.LastCompleteSnapshotID != snapshot.ID ||
				got.snapshot.Added != 0 || got.snapshot.Updated != 1 || got.snapshot.Withdrawn != 0 {
				t.Fatalf("committed publication = %+v, %v", got, err)
			}
			if !strings.HasSuffix(scripted.queryRowStatements[4], "FOR UPDATE") || !strings.Contains(scripted.statements[8], "UPDATE jobs") {
				t.Fatal("terminal receipt did not lock and finish its Job")
			}
			raw, ok := scripted.arguments[4][11].([]byte)
			if !ok {
				t.Fatalf("audit details parameter has type %T", scripted.arguments[4][11])
			}
			var auditDetails struct {
				Facts struct {
					JobID   string `json:"jobId"`
					Added   int    `json:"added"`
					Updated int    `json:"updated"`
				} `json:"facts"`
			}
			if err := json.Unmarshal(raw, &auditDetails); err != nil || auditDetails.Facts.JobID != registryDBJob ||
				auditDetails.Facts.Added != 0 || auditDetails.Facts.Updated != 1 {
				t.Fatalf("audit lacks reconciled membership and Job attribution: %s, %v", raw, err)
			}
			digest, ok := scripted.arguments[4][10].(string)
			if !ok {
				t.Fatalf("audit digest parameter has type %T", scripted.arguments[4][10])
			}
			notification, err := events.MarshalReference("source.sync.completed", "source_snapshot", snapshot.ID, digest)
			if err != nil || !reflect.DeepEqual(scripted.arguments[5][4], json.RawMessage(notification)) {
				t.Fatalf("outbox lacks the final snapshot digest: %v", err)
			}
		})
	}
}

func TestPostgresRegistryJobHandoffAndPublicationRespectCancelledContext(t *testing.T) {
	t.Parallel()
	poolConfig, err := pgxpool.ParseConfig("postgres://fixture@registry.invalid/catalog")
	if err != nil {
		t.Fatal(err)
	}
	poolConfig.MinConns, poolConfig.MinIdleConns = 0, 0
	poolConfig.ConnConfig.LookupFunc = func(context.Context, string) ([]string, error) {
		return nil, errors.New("unit fixture refuses DNS")
	}
	poolConfig.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("unit fixture refuses a database connection")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	repository := &PostgresRepository{pool: pool}
	source := federation.Source{TenantID: restoreTestTenant, ID: "source", Revision: 7}
	job := jobs.Job{ID: registryDBJob, TenantID: source.TenantID, Attempt: 2}
	now := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	store := &PostgresJobStore{repository: repository}
	if state, err := store.ContinueSourceSync(ctx, job, registryDBOwner, now, now.Add(time.Second)); state != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled handoff = %q, %v", state, err)
	}
	leased, err := identity.WithInternalJobAuthority(ctx, "source.sync", source.TenantID, source.ID, job.ID, registryDBOwner, job.Attempt,
		func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	federationStore := &PostgresFederationStore{repository: repository}
	snapshot := federation.Snapshot{ID: registryDBSnapshot, TenantID: source.TenantID, SourceID: source.ID, RegistryCheckpointCommit: true}
	got, updated, err := federationStore.CommitSync(leased, snapshot, nil, source, source.Revision)
	if got.ID != "" || updated.ID != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled publication = %+v, %+v, %v", got, updated, err)
	}
}
