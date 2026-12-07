package database

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
)

func TestAdoptExternalVersionChecksExactPriorAdoptionBeforeWriting(t *testing.T) {
	version := versionWriteParams(t, false)
	proof := &catalog.AdoptionProvenance{
		SourceID: "00000000-0000-7000-8000-000000000323", SourceRevision: 3,
		ObservationID: "00000000-0000-7000-8000-000000000324",
		SnapshotID:    "00000000-0000-7000-8000-000000000325", EntryLocation: "/entries/0",
		RetrievalDigest:       "sha256:" + strings.Repeat("a", 64),
		ExactEntryDigest:      "sha256:" + strings.Repeat("b", 64),
		NormalizedEntryDigest: "sha256:" + strings.Repeat("c", 64),
		NormalizationProfile:  "synthetic-profile",
	}
	version.VersionRevision.Adoption = proof
	resource := catalog.Resource{
		ID: version.Version.ResourceID, TenantID: version.Version.TenantID,
		CanonicalIdentifier: "urn:air:peer.example:agents:remote", Kind: catalog.KindAgent,
	}
	params := catalog.AdoptExternalVersionParams{
		CreateVersionParams: version, Resource: resource,
		PriorVersionRevisionID: "00000000-0000-7000-8000-000000000326", SourceAdmissionRevision: 4,
	}
	priorReadFailure := errors.New("fixture prior adoption read failure")
	for _, tc := range []struct {
		name     string
		prior    pgx.Row
		wantCode catalog.ErrorCode
		cause    error
	}{
		{name: "eligible proof reaches child writer", prior: scriptedValueRow([]any{true})},
		{name: "ineligible proof stops before writes", prior: scriptedValueRow([]any{false}), wantCode: catalog.CodePreconditionFailed},
		{
			name:     "prior proof read failure stops before writes",
			prior:    scannerFunc(func(...any) error { return priorReadFailure }),
			wantCode: catalog.CodeDependencyUnavailable, cause: priorReadFailure,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &identityScriptedTx{
				fakeCommandTx: &fakeCommandTx{},
				queryRows: []pgx.Row{
					scriptedValueRow([]any{resource.ID}), // Lock the selected Resource.
					scriptedValueRow([]any{int64(4)}),    // Source policy at command admission.
					scriptedValueRow([]any{false}),       // Exact retained occurrence is conflict-free.
					tc.prior,
				},
			}
			if tc.wantCode == "" {
				tx.queryRows = append(tx.queryRows, scriptedValueRow([]any{resource.ID}))
			}
			pool := &pgxpool.Pool{}
			repo, err := NewPostgresRepository(pool)
			if err != nil {
				t.Fatal(err)
			}
			ctx := identityRepositoryContext(pool, tx)
			got, err := repo.AdoptExternalVersion(ctx, params)
			if tc.wantCode == "" {
				want := catalog.ExternalVersionAdoption{
					ResourceID: resource.ID, Version: version.Version, VersionRevision: version.VersionRevision, Evidence: version.Evidence,
				}
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("eligible adoption = %+v, %v, want %+v", got, err, want)
				}
				if len(tx.statements) == 0 || !strings.HasPrefix(tx.statements[0], "INSERT INTO resource_versions(") {
					t.Fatalf("eligible adoption did not reach the Version writer: writes=%v", tx.statements)
				}
				if tx.rollbacks != 0 || commandTransactionFrom(ctx).failed != nil {
					t.Fatalf("successful write aborted the command: rollbacks=%d", tx.rollbacks)
				}
			} else if catalog.ErrorCodeOf(err) != tc.wantCode || (tc.cause != nil && !errors.Is(err, tc.cause)) ||
				!reflect.DeepEqual(got, catalog.ExternalVersionAdoption{}) || len(tx.statements) != 0 ||
				tx.rollbacks != 1 || commandTransactionFrom(ctx).failed == nil {
				t.Fatalf("rejected adoption: result=%+v err=%v writes=%d rollbacks=%d", got, err, len(tx.statements), tx.rollbacks)
			}
			wantReads := [][]any{
				{resource.TenantID, resource.ID},
				{resource.TenantID, proof.SourceID, true},
				{resource.TenantID, proof.ObservationID, proof.SourceID, proof.SnapshotID, proof.SourceRevision,
					proof.RetrievalDigest, proof.EntryLocation, proof.ExactEntryDigest, proof.NormalizedEntryDigest, proof.NormalizationProfile},
				{resource.TenantID, resource.ID, resource.CanonicalIdentifier, resource.Kind, params.PriorVersionRevisionID, proof.SourceID, version.Version.Version},
			}
			if tc.wantCode == "" {
				wantReads = append(wantReads, []any{resource.TenantID, resource.ID})
			}
			if tx.commits != 0 || !reflect.DeepEqual(tx.queryRowArguments, wantReads) {
				t.Fatalf("adoption lost exact read bindings or committed the caller's command: reads=%v commits=%d", tx.queryRowArguments, tx.commits)
			}
		})
	}
}
