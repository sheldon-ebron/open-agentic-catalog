package database

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/personal"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/ratings"
	"github.com/open-agentic-catalog/open-agentic-catalog/test/identityfixture"
)

func TestArtworkSaveStopsAfterFailedRevisionOrHeadWrite(t *testing.T) {
	value, raw := retainedArtworkUnitValue(t)
	priorDigest := audit.DigestBytes([]byte("retained artwork revision 1"))
	record, err := audit.NewRecord("00000000-0000-7000-8000-000000000052", value.TenantID,
		audit.Principal{ID: "catalog-api", Type: audit.PrincipalServiceExecutor},
		audit.ActionSourceArtworkRevised, "source_artwork", value.ID, value.Reason, audit.Execution{},
		map[string]any{"sourceId": value.Target.SourceID, "generation": value.Target.PresentationGeneration, "revision": value.Revision,
			"iconMode": string(value.Icon.Mode), "screenshotsMode": string(value.Screenshots.Mode)}, value.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	record.BeforeDigest, record.AfterDigest = priorDigest, value.Digest
	evidence := federation.MutationEvidence{Audit: record}
	cause := errors.New("artwork storage unavailable")
	for _, test := range []struct {
		name      string
		execErrs  []error
		attempts  int
		operation string
	}{
		{name: "complete", attempts: 3},
		{name: "revision write failure", execErrs: []error{cause}, attempts: 1, operation: "append artwork revision"},
		{name: "head write failure", execErrs: []error{nil, cause}, attempts: 2, operation: "advance artwork head"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, tx, ctx, source := federationAdapterFixture(t)
			source.PresentationGeneration = value.Target.PresentationGeneration
			tx.queryRows = []pgx.Row{federationSourceRow(t, source), scriptedValueRow([]any{int64(1), priorDigest})}
			tx.execErrors = test.execErrs
			got, err := store.SaveArtworkOverride(ctx, value, 1, source.Revision, evidence)
			key := federation.ArtworkTargetKey(value.Target)
			boundTarget := []any{value.TenantID, source.ID, value.Target.PresentationGeneration, key}
			if !reflect.DeepEqual(tx.queryRowArguments, [][]any{{value.TenantID, source.ID}, boundTarget}) {
				t.Fatalf("artwork source/head binding: %v, error=%v", tx.queryRowArguments, err)
			}
			if len(tx.statements) != test.attempts || tx.commits != 0 {
				t.Fatalf("artwork executed unexpected writes or committed the caller's transaction: %v, error=%v", tx.statements, err)
			}
			wantRevision := []any{value.TenantID, value.ID, source.ID, value.Target.PresentationGeneration, key, value.Target.Identifier, value.Target.VersionPresent,
				value.Target.Version, value.Target.Kind, value.Revision, raw, value.Digest, value.CreatedBy, value.CreatedAt}
			if !strings.HasPrefix(tx.statements[0], "INSERT INTO source_artwork_revisions") || !reflect.DeepEqual(tx.arguments[0], wantRevision) {
				t.Fatalf("immutable revision lost its exact target or evidence: %v", tx.statements[0])
			}
			if len(tx.statements) > 1 {
				wantHead := []any{value.TenantID, source.ID, value.Target.PresentationGeneration, key, value.Revision, value.ID}
				if !strings.HasPrefix(tx.statements[1], "UPDATE source_artwork_heads") || !reflect.DeepEqual(tx.arguments[1], wantHead) {
					t.Fatalf("head write lost its exact target or revision: %v", tx.arguments[1])
				}
			}
			if test.operation == "" {
				if err != nil || !reflect.DeepEqual(got, value) || tx.rollbacks != 0 || !strings.HasPrefix(strings.TrimSpace(tx.statements[2]), "INSERT INTO audit_events") ||
					tx.arguments[2][4] != record.Action || tx.arguments[2][6] != value.ID {
					t.Fatalf("successful revision lost its result or subsequent audit: artwork=%+v, error=%v, writes=%v", got, err, tx.statements)
				}
				return
			}
			var domain *catalog.DomainError
			if !errors.Is(err, cause) || !errors.As(err, &domain) || domain.Code != catalog.CodeDependencyUnavailable || domain.Message != test.operation ||
				!reflect.DeepEqual(got, federation.ArtworkOverride{}) || tx.rollbacks != 1 {
				t.Fatalf("failed transition returned state or lost cause: artwork=%+v, error=%v, rollbacks=%d", got, err, tx.rollbacks)
			}
		})
	}
}

func TestRatingSaveStopsBeforeAuditAfterTargetOrVoteFailure(t *testing.T) {
	actor := authorizationUnitActor()
	actor.Issuer = "https://issuer.example"
	principal, err := ratings.PrincipalKey(actor)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC)
	record := ratings.Record{
		ID: "00000000-0000-7000-8000-000000000052", TenantID: actor.TenantID, PrincipalKey: principal, SubmittedBy: actor.MembershipID,
		Target: ratingDecodeTarget(), ReleaseID: "00000000-0000-7000-8000-000000000053", Score: 4, Consent: true, State: "active", Revision: 1,
		CreatedAt: now, UpdatedAt: now,
	}
	ns := "00000000-0000-7000-8000-000000000030"
	admission := ratings.Admission{Target: record.Target, ReleaseID: record.ReleaseID, NamespaceID: ns}
	evidence, err := audit.NewRecord("00000000-0000-7000-8000-000000000054", actor.TenantID,
		audit.Principal{ID: actor.MembershipID, Type: audit.PrincipalCatalogMembership, ActorType: "human", RealmID: actor.RealmID},
		"rating.submit", "rating", record.ID, "", audit.Execution{}, map[string]any{"revision": record.Revision, "state": record.State}, now)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(record.Target)
	if err != nil {
		t.Fatal(err)
	}
	key := ratings.Key(record.Target)
	failure := errors.New("rating storage unavailable")
	for _, test := range []struct {
		name          string
		reads, writes int
		code          catalog.ErrorCode
		cause         error
	}{
		{name: "complete", reads: 4, writes: 3},
		{name: "target insert failure", reads: 2, writes: 1, code: catalog.CodeDependencyUnavailable, cause: failure},
		{name: "target query failure", reads: 3, writes: 1, code: catalog.CodeDependencyUnavailable, cause: failure},
		{name: "invalid retained target", reads: 3, writes: 1, code: catalog.CodeConflict},
		{name: "vote insert failure", reads: 4, writes: 2, code: catalog.CodeDependencyUnavailable, cause: failure},
	} {
		t.Run(test.name, func(t *testing.T) {
			targetRow := scriptedValueRow([]any{raw})
			var writeErrors []error
			switch test.name {
			case "target insert failure":
				writeErrors = []error{failure}
			case "target query failure":
				targetRow = scannerFunc(func(...any) error { return failure })
			case "invalid retained target":
				// The SQL constraint casts the JSON text value to boolean.
				// Go requires a JSON boolean for the same field.
				invalid := bytes.Replace(raw, []byte(`"versionPresent":true`), []byte(`"versionPresent":"true"`), 1)
				if bytes.Equal(raw, invalid) {
					t.Fatal("rating target fixture did not contain a typed version flag")
				}
				targetRow = scriptedValueRow([]any{invalid})
			case "vote insert failure":
				writeErrors = []error{nil, failure}
			}
			tx := &identityScriptedTx{
				fakeCommandTx: &fakeCommandTx{execErrors: writeErrors},
				queryRows: []pgx.Row{
					scriptedValueRow([]any{true}), scriptedValueRow([]any{ns}), targetRow, scannerFunc(func(...any) error { return pgx.ErrNoRows }),
				},
			}
			pool := &pgxpool.Pool{}
			store := &PostgresRatingsStore{repository: &PostgresRepository{pool: pool}}
			ctx := identity.WithActor(identityRepositoryContext(pool, tx), actor)
			got, err := store.Save(ctx, record, 0, admission, evidence)
			readArgs := [][]any{{actor.TenantID, actor.MembershipID}, {actor.TenantID, record.ReleaseID, record.Target.VersionRevisionID, record.Target.ResourceID},
				{actor.TenantID, key}, {actor.TenantID, key, principal}}
			if !reflect.DeepEqual(tx.queryRowArguments, readArgs[:test.reads]) || len(tx.statements) != test.writes || tx.commits != 0 {
				t.Fatalf("rating admission or stop boundary changed: reads=%v, writes=%v, error=%v", tx.queryRowArguments, tx.statements, err)
			}
			wantTarget := []any{actor.TenantID, key, raw, record.Target.ResourceID, record.Target.VersionRevisionID, ""}
			if !strings.HasPrefix(tx.statements[0], "INSERT INTO rating_targets") || !reflect.DeepEqual(tx.arguments[0], wantTarget) {
				t.Fatalf("target insertion lost exact target fields: %v", tx.statements[0])
			}
			if test.writes > 1 {
				wantVote := []any{actor.TenantID, record.ID, key, principal, actor.MembershipID, record.Score, record.Consent, record.State,
					record.ReleaseID, record.EntryDigest, record.Revision, record.CreatedAt, record.UpdatedAt}
				if !strings.HasPrefix(tx.statements[1], "INSERT INTO item_ratings") || !reflect.DeepEqual(tx.arguments[1], wantVote) {
					t.Fatalf("vote insertion lost tenant, target, or principal: %v", tx.statements[1])
				}
			}
			if test.code == "" {
				if err != nil || got != record || tx.rollbacks != 0 || !strings.HasPrefix(strings.TrimSpace(tx.statements[2]), "INSERT INTO audit_events") ||
					tx.arguments[2][4] != evidence.Action || tx.arguments[2][6] != record.ID {
					t.Fatalf("successful vote lost its result or subsequent audit: rating=%+v, error=%v, writes=%v", got, err, tx.statements)
				}
				return
			}
			if catalog.ErrorCodeOf(err) != test.code || test.cause != nil && !errors.Is(err, test.cause) || got != (ratings.Record{}) || tx.rollbacks != 1 {
				t.Fatalf("failed vote returned state or lost cause: rating=%+v, error=%v, rollbacks=%d", got, err, tx.rollbacks)
			}
		})
	}
}

func TestFollowSaveDoesNotTreatFailedDuplicateReadAsAbsent(t *testing.T) {
	const ns = "00000000-0000-7000-8000-000000000030"
	const release = "00000000-0000-7000-8000-000000000031"
	item := personalStorageItem()
	item.Input = personal.Input{Type: "follow", Label: "Requested label", ListingID: "00000000-0000-7000-8000-000000000036"}
	item.Acknowledged = &catalog.ReleaseObservation{ReleaseID: release, Revision: 4}
	existing := item
	existing.ID = "00000000-0000-7000-8000-000000000037"
	existing.Label = "Previously stored label"
	retained, err := json.Marshal(personal.RetainedInput{Input: existing.Input, Acknowledged: existing.Acknowledged})
	if err != nil {
		t.Fatal(err)
	}
	existing.Existing = true
	cause := errors.New("duplicate follow lookup interrupted")
	for _, test := range []struct {
		name string
		row  pgx.Row
	}{
		{name: "existing follow", row: scriptedValueRow(personalStorageValues(existing, string(retained)))},
		{name: "failed duplicate read", row: scannerFunc(func(...any) error { return cause })},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx := &identityScriptedTx{fakeCommandTx: &fakeCommandTx{}}
			store, ctx, actor, command := personalStorageControl(t, tx)
			actor.Subject = "follow-reader"
			actor.Namespaces = map[string][]identity.Role{ns: {identity.RoleReader}}
			ctx = identity.WithPermissionContext(identityfixture.WithActor(ctx, actor))
			if _, err := identity.RequirePermission(ctx, "resource.read", ns); err != nil {
				t.Fatal(err)
			}
			// The coordinator already retains its shared fence. The
			// repository still reevaluates the recorded scoped permission.
			command.authorizationShared = true
			tx.queryRows = []pgx.Row{
				scriptedValueRow([]any{int64(9), []bool{true}}), scriptedValueRow([]any{actor.MembershipID}),
				scriptedValueRow([]any{ns, release, int64(4)}), test.row,
			}
			evidence, err := audit.NewRecord("00000000-0000-7000-8000-000000000038", actor.TenantID,
				audit.Principal{ID: actor.MembershipID, Type: audit.PrincipalCatalogMembership, ActorType: "human", RealmID: actor.RealmID},
				"personal.item.created", "personal_item", item.ID, "", audit.Execution{}, map[string]any{"revision": item.Revision}, item.UpdatedAt)
			if err != nil {
				t.Fatal(err)
			}
			got, err := store.Save(ctx, actor, item, 0, false, evidence)
			wantArgs := [][]any{
				{actor.TenantID, actor.MembershipID, actor.RealmID, actor.Subject, actor.ActorType, []string{"resource.read"}, []string{ns}},
				{actor.TenantID, actor.MembershipID, actor.RealmID}, {actor.TenantID, item.ListingID},
				{actor.TenantID, actor.MembershipID, actor.RealmID, item.ListingID},
			}
			if !reflect.DeepEqual(tx.queryRowArguments, wantArgs) || len(tx.statements) != 0 || tx.commits != 0 {
				t.Fatalf("duplicate lookup lost scope or reached quota/write/audit: reads=%v, writes=%v, error=%v", tx.queryRowArguments, tx.statements, err)
			}
			if test.name == "existing follow" {
				if err != nil || !reflect.DeepEqual(got, existing) || tx.rollbacks != 0 || command.failed != nil {
					t.Fatalf("duplicate did not return the existing follow: item=%+v, error=%v", got, err)
				}
			} else if !errors.Is(err, cause) || catalog.ErrorCodeOf(err) != catalog.CodeDependencyUnavailable || !reflect.DeepEqual(got, personal.Item{}) ||
				tx.rollbacks != 1 || !errors.Is(command.failed, cause) {
				t.Fatalf("failed duplicate read disclosed a follow or lost cause: item=%+v, error=%v, rollbacks=%d", got, err, tx.rollbacks)
			}
		})
	}
}
