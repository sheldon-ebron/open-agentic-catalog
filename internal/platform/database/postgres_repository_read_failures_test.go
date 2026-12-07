package database

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
	"github.com/open-agentic-catalog/open-agentic-catalog/test/identityfixture"
)

// secondScanFailure represents a driver failure after one row decoded normally.
type secondScanFailure struct {
	*identityScriptedRows
	cause error
}

func (rows secondScanFailure) Scan(destinations ...any) error {
	if rows.index == 2 {
		return rows.cause
	}
	return rows.identityScriptedRows.Scan(destinations...)
}

// exhaustedRowsFailure surfaces a driver error only after the buffered rows.
type exhaustedRowsFailure struct {
	*identityScriptedRows
	cause     error
	exhausted bool
}

func (rows *exhaustedRowsFailure) Next() bool {
	rows.exhausted = !rows.identityScriptedRows.Next()
	return !rows.exhausted
}

func (rows *exhaustedRowsFailure) Err() error {
	if rows.exhausted {
		return rows.cause
	}
	return nil
}

func TestListingMetadataReadDiscardsResultsAfterDriverFailure(t *testing.T) {
	const namespace = "00000000-0000-7000-8000-000000000030"
	const cursor = "00000000-0000-7000-8000-000000000040"
	reader := authorizationUnitActor()
	reader.Namespaces = map[string][]identity.Role{namespace: {identity.RoleReader}}
	ctx, actor, err := identity.WithCollectionContext(identityfixture.WithActor(t.Context(), reader))
	if err != nil {
		t.Fatal(err)
	}
	revision, _ := identity.CollectionRevision(ctx)
	query := catalog.ListingMetadataQuery{
		Checks: catalog.ListingMetadataChecks{Documentation: true, License: true},
		Kind:   catalog.KindAgent, NamespaceID: namespace, AfterID: cursor, Limit: 3,
	}
	want := catalog.ListingMetadataGap{
		ListingID: "00000000-0000-7000-8000-000000000041", NamespaceID: namespace, ResourceID: "00000000-0000-7000-8000-000000000050",
		ReleaseID: "00000000-0000-7000-8000-000000000060", ListingRevisionID: "00000000-0000-7000-8000-000000000070",
		Kind: catalog.KindAgent, DisplayName: "Example", Version: "1.2.3", State: catalog.ReleasePublished,
		Missing: []string{"documentation", "license"},
	}
	first := []any{want.ListingID, want.NamespaceID, want.ResourceID, want.ReleaseID, want.ListingRevisionID,
		want.Kind, want.DisplayName, want.Version, want.State, true, false, true, false}
	for _, mode := range []string{"complete", "broken join scan", "interrupted iteration"} {
		t.Run(mode, func(t *testing.T) {
			rows := &identityScriptedRows{values: [][]any{first}}
			result := identityQueryResult{rows: rows}
			cause := errors.New("connection dropped after one Listing")
			switch mode {
			case "broken join scan":
				// A broken LEFT JOIN can supply NULL for a required Go field.
				rows.values = append(rows.values, nil)
				result.rows = secondScanFailure{rows, errors.New("cannot scan NULL into required revision ID")}
			case "interrupted iteration":
				result.rows = &exhaustedRowsFailure{identityScriptedRows: rows, cause: cause}
			}
			globals := make([]bool, len(collectionPermissions))
			tx := &identityScriptedTx{
				fakeCommandTx: &fakeCommandTx{},
				queryRows:     []pgx.Row{scriptedValueRow([]any{revision, true, globals})},
				queryResults:  []identityQueryResult{result},
			}
			pool := &pgxpool.Pool{}
			connection := &captureCommandConnection{transaction: tx}
			command := &commandTransaction{pool: pool, conn: connection, tenantID: actor.TenantID}
			repo := &PostgresRepository{pool: pool}
			got, err := repo.ListListingMetadataGaps(withCommandTransaction(ctx, command), actor.TenantID, query)
			wantArgs := [][]any{{actor.TenantID, cursor, namespace, catalog.KindAgent, true, false, true, 3}}
			if !rows.closed || !reflect.DeepEqual(tx.queryArguments, wantArgs) || len(tx.queryRowStatements) != 1 || len(tx.statements) != 2 {
				t.Fatalf("read lost policy admission, query scope, or cleanup: args=%v closed=%t", tx.queryArguments, rows.closed)
			}
			if mode == "complete" {
				if err != nil || !reflect.DeepEqual(got, []catalog.ListingMetadataGap{want}) || tx.commits != 1 {
					t.Fatalf("released metadata=%+v, error=%v, commits=%d", got, err, tx.commits)
				}
				return
			}
			if got != nil || catalog.ErrorCodeOf(err) != catalog.CodeDependencyUnavailable || tx.commits != 0 || tx.rollbacks != 1 {
				t.Fatalf("failed selection exposed a partial page: metadata=%+v, error=%v, commits=%d, rollbacks=%d", got, err, tx.commits, tx.rollbacks)
			}
			if mode == "interrupted iteration" && (!errors.Is(err, cause) || rows.index != 1) {
				t.Fatalf("iterator failure did not follow one row: rows=%d, error=%v", rows.index, err)
			}
		})
	}
}

func TestReleaseRelationshipReadDiscardsResultsAfterDriverFailure(t *testing.T) {
	const release = "00000000-0000-7000-8000-000000000060"
	const identifier = "urn:air:catalog.example.com:agents:example"
	const target = "urn:air:catalog.example.com:agents:helper"
	const generation = "0/9"
	request := catalog.RelationshipPageRequest{View: catalog.OutgoingRelationships, AfterOrdinal: 1, Limit: 2, Generation: generation}
	first := []any{release, 2, "depends_on", target, "1.0", "related-release", "related-revision", "Helper", "1.0"}
	cause := errors.New("relationship driver failure")
	for _, mode := range []string{"complete", "query failure", "late scan failure", "late iteration failure"} {
		t.Run(mode, func(t *testing.T) {
			rows := &identityScriptedRows{values: [][]any{first}}
			result := identityQueryResult{rows: rows}
			switch mode {
			case "query failure":
				result = identityQueryResult{err: cause}
			case "late scan failure":
				rows.values = append(rows.values, nil)
				result.rows = secondScanFailure{rows, cause}
			case "late iteration failure":
				result.rows = &exhaustedRowsFailure{identityScriptedRows: rows, cause: cause}
			}
			tx := &identityScriptedTx{
				fakeCommandTx: &fakeCommandTx{},
				queryRows:     []pgx.Row{scriptedValueRow([]any{identifier, "2.0", "9"})},
				queryResults:  []identityQueryResult{result},
			}
			pool := &pgxpool.Pool{}
			connection := &captureCommandConnection{transaction: tx}
			command := &commandTransaction{pool: pool, conn: connection, tenantID: restoreTestTenant}
			repo := &PostgresRepository{pool: pool}
			got, err := repo.ListReleaseRelationships(withCommandTransaction(t.Context(), command), restoreTestTenant, release, request)
			if !reflect.DeepEqual(tx.queryRowArguments, [][]any{{restoreTestTenant, release}}) ||
				!reflect.DeepEqual(tx.queryArguments, [][]any{{restoreTestTenant, release, 1, 3}}) {
				t.Fatalf("read lost subject, scope, or bound: subject=%v, edges=%v, error=%v", tx.queryRowArguments, tx.queryArguments, err)
			}
			if mode != "query failure" && !rows.closed {
				t.Fatal("relationship cursor remained open")
			}
			if mode == "complete" {
				want := catalog.RelationshipSelection{Generation: generation, Items: []catalog.ReleasedRelationship{{
					SourceReleaseID: release, Ordinal: 2, Declaration: catalog.Relationship{Type: "depends_on", TargetIdentifier: target, TargetVersion: "1.0"},
					Related: &catalog.RelatedRelease{ReleaseID: "related-release", ListingRevisionID: "related-revision", DisplayName: "Helper", Version: "1.0"},
				}}}
				if err != nil || !reflect.DeepEqual(got, want) || tx.commits != 1 {
					t.Fatalf("relationships=%+v, error=%v, commits=%d", got, err, tx.commits)
				}
				return
			}
			if !errors.Is(err, cause) || !reflect.DeepEqual(got, catalog.RelationshipSelection{}) || tx.commits != 0 || tx.rollbacks != 1 {
				t.Fatalf("failed selection exposed a partial page: relationships=%+v, error=%v, commits=%d, rollbacks=%d", got, err, tx.commits, tx.rollbacks)
			}
			if mode == "late iteration failure" && rows.index != 1 {
				t.Fatalf("iterator failure did not follow one row: rows=%d", rows.index)
			}
		})
	}
}

func TestLocalSearchToolDetailsUseSelectedReleasesAndFailClosed(t *testing.T) {
	pool := &pgxpool.Pool{}
	repo := &PostgresRepository{pool: pool}
	cause := errors.New("tool cursor interrupted")
	const tool = `[{"name":"document_search","description":"Search documents"}]`
	document := []byte(`{"tools":` + tool + `}`)
	digest := audit.DigestBytes(document)
	request := catalog.CatalogSearchRepositoryRequest{
		Query: catalog.SearchQuery{Text: "document", Kinds: []catalog.Kind{catalog.KindMCPServer}, Origins: []catalog.SearchResultType{catalog.SearchResultLocal}, IncludeMCPTools: true},
		Limit: 2, ExpectedGeneration: "7",
	}
	for _, mode := range []string{"complete", "malformed retained tool", "interrupted iteration"} {
		t.Run(mode, func(t *testing.T) {
			selection := &identityScriptedRows{values: [][]any{{3, new("release"), new(60)}, {3, new("second-release"), new(10)}, {3, new("excluded-release"), new(3)}}}
			hydration := selectedCatalogHydration()
			// Give each release its own Resource and Version evidence so the
			// first release can retain tools without the second sharing them.
			recordRows, recordsOK := hydration[0].rows.(*identityScriptedRows)
			representations, representationsOK := hydration[1].rows.(*identityScriptedRows)
			if !recordsOK || !representationsOK {
				t.Fatal("expected scripted rows for selected records and representations")
			}
			records := recordRows.values
			records[0][0], records[0][3], records[0][4] = "other-resource", "urn:air:catalog.example.com:mcp-servers:other-tools", catalog.KindMCPServer
			records[0][5], records[0][7], records[0][19] = "other-version", "other-revision", "other-revision"
			records[1][3], records[1][4] = "urn:air:catalog.example.com:mcp-servers:document-tools", catalog.KindMCPServer
			other := append([]any(nil), representations.values[0]...)
			other[0], other[1] = "other-revision", "other-representation"
			// The bindings query reads every representation for the selected revisions.
			// Include the same inline metadata representation as the derived tools query.
			representations.values = append(representations.values, other,
				[]any{"revision", "tool-representation", "", catalog.MCPToolsMediaType, digest, int64(len(document)), false})
			rows := &identityScriptedRows{values: [][]any{{"release", "tool-representation", digest, []byte(tool)}}}
			if mode == "malformed retained tool" {
				const malformed = `[{"name":"other","description":7}]`
				otherDocument := []byte(`{"tools":` + malformed + `}`)
				otherDigest := audit.DigestBytes(otherDocument)
				representations.values = append(representations.values,
					[]any{"other-revision", "other-tools", "", catalog.MCPToolsMediaType, otherDigest, int64(len(otherDocument)), false})
				rows.values = append(rows.values, []any{"second-release", "other-tools", otherDigest, []byte(malformed)})
			}
			result := identityQueryResult{rows: rows}
			if mode == "interrupted iteration" {
				result.rows = &exhaustedRowsFailure{identityScriptedRows: rows, cause: cause}
			}
			results := append([]identityQueryResult{{rows: selection}}, hydration...)
			results = append(results, result)
			tx := &identityScriptedTx{
				fakeCommandTx: &fakeCommandTx{},
				queryRows:     []pgx.Row{scriptedValueRow([]any{int64(7), false})},
				queryResults:  results,
			}
			connection := &captureCommandConnection{transaction: tx}
			command := &commandTransaction{pool: pool, conn: connection, tenantID: restoreTestTenant}
			page, err := repo.SearchCatalog(withCommandTransaction(t.Context(), command), restoreTestTenant, request)
			if len(tx.queryArguments) != 4 || !reflect.DeepEqual(tx.queryArguments[3], []any{restoreTestTenant, []string{"release", "second-release"}}) || !rows.closed {
				t.Fatalf("tool expansion lost selected releases or leaked rows: args=%v, closed=%t, error=%v", tx.queryArguments, rows.closed, err)
			}
			if mode == "complete" {
				if err != nil || len(page.Items) != 2 || !page.HasMore || tx.commits != 1 {
					t.Fatalf("page=%+v, error=%v, commits=%d", page, err, tx.commits)
				}
				match := page.Items[0].ToolMatch
				if page.Items[0].Release.ID != "release" || match == nil || match.RepresentationID != "tool-representation" ||
					match.ContentDigest != digest || match.MatchedToolCount != 1 || len(match.Tools) != 1 || match.Tools[0].Name != "document_search" ||
					page.Items[1].Release.ID != "second-release" || page.Items[1].ToolMatch != nil {
					t.Fatalf("tool details attached to the wrong release or lost evidence: match=%+v", match)
				}
				return
			}
			code := catalog.CodeInternal
			if mode == "interrupted iteration" {
				code = catalog.CodeDependencyUnavailable
				if !errors.Is(err, cause) || rows.index != 1 {
					t.Fatalf("iterator failure did not follow one tool match: rows=%d, error=%v", rows.index, err)
				}
			}
			if catalog.ErrorCodeOf(err) != code || !reflect.DeepEqual(page, catalog.CatalogSearchRepositoryPage{}) || tx.commits != 0 || tx.rollbacks != 1 {
				t.Fatalf("failed tool expansion exposed a partial page: page=%+v, error=%v, commits=%d, rollbacks=%d", page, err, tx.commits, tx.rollbacks)
			}
		})
	}
}

func TestPermissionReadDiscardsDecisionWhenReadOnlyCommitFails(t *testing.T) {
	pool := &pgxpool.Pool{}
	actor := authorizationUnitActor()
	store := &PostgresIdentityStore{repository: &PostgresRepository{pool: pool}}
	check := identity.PermissionCheck{Permission: "resource.read", NamespaceID: "00000000-0000-7000-8000-000000000030"}
	cause := errors.New("authorization read commit interrupted")
	failed := &identityScriptedTx{fakeCommandTx: &fakeCommandTx{commitErr: cause}, queryRows: []pgx.Row{scriptedValueRow([]any{int64(9), []bool{true}})}}
	success := &identityScriptedTx{fakeCommandTx: &fakeCommandTx{}, queryRows: []pgx.Row{scriptedValueRow([]any{int64(10), []bool{true}})}}
	connection := &captureCommandConnection{transactions: []pgx.Tx{failed, success}}
	command := &commandTransaction{pool: pool, conn: connection, tenantID: actor.TenantID}
	ctx := withCommandTransaction(t.Context(), command)

	got, err := store.CheckPermissions(ctx, actor, []identity.PermissionCheck{check})
	if !errors.Is(err, cause) || catalog.ErrorCodeOf(err) != catalog.CodeDependencyUnavailable ||
		!reflect.DeepEqual(got, identity.PermissionDecision{}) || failed.commits != 1 || failed.rollbacks != 1 {
		t.Fatalf("failed commit exposed a decision: decision=%+v, error=%v, commits=%d, rollbacks=%d", got, err, failed.commits, failed.rollbacks)
	}
	got, err = store.CheckPermissions(ctx, actor, []identity.PermissionCheck{check})
	want := identity.PermissionDecision{Revision: 10, Allowed: []bool{true}}
	if err != nil || !reflect.DeepEqual(got, want) || success.commits != 1 || success.rollbacks != 0 {
		t.Fatalf("fresh read after failed commit: decision=%+v, error=%v, commits=%d, rollbacks=%d", got, err, success.commits, success.rollbacks)
	}
	options := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	if !reflect.DeepEqual(connection.options, []pgx.TxOptions{options, options}) {
		t.Fatalf("permission reads used different snapshot options: %v", connection.options)
	}
	wantArgs := [][]any{{actor.TenantID, actor.MembershipID, actor.RealmID, actor.Subject, actor.ActorType, []string{string(check.Permission)}, []string{check.NamespaceID}}}
	for _, tx := range []*identityScriptedTx{failed, success} {
		if !reflect.DeepEqual(tx.queryRowArguments, wantArgs) {
			t.Fatalf("permission read lost principal or scope: %v", tx.queryRowArguments)
		}
	}
}

func TestWithdrawalSnapshotReadWithholdsUnavailableDocuments(t *testing.T) {
	snapshot := publicationScanFixture(t)
	snapshot.State = publication.SnapshotActive
	snapshot.ActivatedAt = new(snapshot.CreatedAt.Add(time.Hour))
	values := publicationScanValues(t, snapshot)
	document, ok := values[6].([]byte)
	if !ok {
		t.Fatal("expected the snapshot row to carry encoded bytes")
	}
	documentBytes := len(document)
	// Retain the SQL-bound snapshot identity and change a document-only field.
	corruptDocument, err := json.Marshal(struct {
		publication.Snapshot
		ArtifactIDs int `json:"artifactIds"`
	}{snapshot, 9})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name      string
		budget    int
		knownSize int
		code      catalog.ErrorCode
	}{
		{name: "exact budget", budget: documentBytes, knownSize: documentBytes},
		{name: "no budget", code: catalog.CodeWorkLimitExceeded},
		{name: "document omitted over budget", budget: documentBytes - 1, knownSize: documentBytes, code: catalog.CodeWorkLimitExceeded},
		{name: "no active row", budget: documentBytes, code: catalog.CodeNotFound},
		{name: "invalid retained document", budget: len(corruptDocument), knownSize: len(corruptDocument), code: catalog.CodePublicationNotReady},
	} {
		t.Run(test.name, func(t *testing.T) {
			rowValues := append(append([]any(nil), values...), test.knownSize)
			switch test.name {
			case "document omitted over budget":
				rowValues[6] = []byte(nil)
			case "invalid retained document":
				rowValues[6] = corruptDocument
			}
			row := scriptedValueRow(rowValues)
			if test.name == "no active row" {
				row = scannerFunc(func(...any) error { return pgx.ErrNoRows })
			}
			tx := &identityScriptedTx{fakeCommandTx: &fakeCommandTx{}, queryRows: []pgx.Row{row}}
			pool := &pgxpool.Pool{}
			store := &PostgresPublicationStore{repository: &PostgresRepository{pool: pool}, host: snapshot.Host}
			ctx := identityRepositoryContext(pool, tx)
			got, size, err := store.ActiveForWithdrawalPreview(ctx, snapshot.TenantID, test.budget)
			if test.code == "" {
				if err != nil || !reflect.DeepEqual(got, snapshot) || size != documentBytes {
					t.Fatalf("snapshot=%+v, size=%d, error=%v", got, size, err)
				}
			} else if catalog.ErrorCodeOf(err) != test.code || !reflect.DeepEqual(got, publication.Snapshot{}) || size != 0 {
				t.Fatalf("failed preview read exposed a document: snapshot=%+v, size=%d, error=%v", got, size, err)
			}
			if test.budget == 0 {
				if len(tx.queryRowStatements) != 0 || tx.rollbacks != 0 {
					t.Fatal("exhausted budget reached the transaction")
				}
				return
			}
			want := [][]any{{snapshot.TenantID, snapshot.Host, publicationBundleFamily, publication.SnapshotActive, test.budget}}
			if !reflect.DeepEqual(tx.queryRowArguments, want) {
				t.Fatalf("snapshot read lost tenant, host, or byte budget: %v", tx.queryRowArguments)
			}
			wantRollback := 0
			if test.code != "" && test.code != catalog.CodeNotFound {
				wantRollback = 1
			}
			if tx.rollbacks != wantRollback || tx.commits != 0 {
				t.Fatalf("snapshot read cleanup: rollbacks=%d, commits=%d", tx.rollbacks, tx.commits)
			}
		})
	}
}

func TestAdoptionProofReadDistinguishesAbsenceFromCorruptEvidence(t *testing.T) {
	record, _, _, _ := catalogRecordReadFixture()
	const resourceID = "00000000-0000-7000-8000-000000000075"
	const revisionID = "00000000-0000-7000-8000-000000000076"
	version := catalog.ResourceVersion{ID: "00000000-0000-7000-8000-000000000077", TenantID: restoreTestTenant, ResourceID: resourceID, Version: "1.2.3"}
	digest := audit.DigestBytes([]byte("exact peer entry"))
	proof := catalog.AdoptionProvenance{
		ObservationID: "00000000-0000-7000-8000-000000000078", SourceID: "00000000-0000-7000-8000-000000000079", SourceRevision: 3,
		SnapshotID: "00000000-0000-7000-8000-000000000080", RetrievalDigest: digest, EntryLocation: "/entries/0", ExactEntryDigest: digest,
		NormalizedEntryDigest: digest, NormalizationProfile: "catalog-observation-v1", AdoptedBy: "author", AdoptedAt: record.Version.CreatedAt,
	}
	raw, err := json.Marshal(proof)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		raw  []byte
		code catalog.ErrorCode
	}{
		{name: "valid proof", raw: raw},
		{name: "no prior proof", code: catalog.CodeNotFound},
		// JSONB accepts the object and string value. The retained Go proof
		// requires an integer revision.
		{name: "invalid retained source revision", raw: bytes.Replace(raw, []byte(`"sourceRevision":3`), []byte(`"sourceRevision":"three"`), 1), code: catalog.CodeDependencyUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			row := scriptedValueRow([]any{version.ID, version.TenantID, resourceID, version.Version, test.raw})
			if test.raw == nil {
				row = scannerFunc(func(...any) error { return pgx.ErrNoRows })
			}
			tx := &identityScriptedTx{fakeCommandTx: &fakeCommandTx{}, queryRows: []pgx.Row{row}}
			pool := &pgxpool.Pool{}
			repo := &PostgresRepository{pool: pool}
			gotVersion, gotProof, err := repo.GetVersionAdoptionProof(identityRepositoryContext(pool, tx), version.TenantID, resourceID, revisionID)
			if !reflect.DeepEqual(tx.queryRowArguments, [][]any{{version.TenantID, resourceID, revisionID}}) {
				t.Fatalf("proof selection lost exact tenant, Resource, or revision: %v", tx.queryRowArguments)
			}
			if test.code == "" {
				if err != nil || gotVersion != version || gotProof != proof {
					t.Fatalf("version=%+v, proof=%+v, error=%v", gotVersion, gotProof, err)
				}
			} else if gotVersion != (catalog.ResourceVersion{}) || gotProof != (catalog.AdoptionProvenance{}) || catalog.ErrorCodeOf(err) != test.code {
				t.Fatalf("failed read exposed prior adoption: version=%+v, proof=%+v, error=%v", gotVersion, gotProof, err)
			}
		})
	}
}
