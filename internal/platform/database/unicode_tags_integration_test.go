//go:build integration

// Unicode tag integration uses the existing owned exact-role fixture to prove
// that governed writes, indexed ingestion and SQL filtering retain the same tags.
package database

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/adapter"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
)

// TestPostgresUnicodeTagRoundTrip covers SQL local/indexed filtering and facets
// with the longest accepted tags, without changing schema or retained evidence.
func TestPostgresUnicodeTagRoundTrip(t *testing.T) {
	tags := []string{strings.Repeat("\u00e9", 80), strings.Repeat("\U0001f642", 80)}
	document := catalog.SearchDocument{Identifier: "urn:air:catalog.example.com:finance:unicode-tags", DisplayName: "Unicode tags", Description: "Synthetic character boundary fixture", Tags: tags}
	db, repository, _, seed := newSearchCostFixture(t, document)
	seed(0)
	remote := document
	remote.Identifier = "urn:air:remote.example:finance:unicode-tags"
	manager := seedLexicalSource(t, db, repository, []catalog.SearchDocument{remote})
	var observedTags []string
	var compatibility, normalized string
	if err := db.operator.QueryRow(t.Context(), `SELECT coalesce(search_tags,'{}'),compatibility::text,coalesce(normalized_entry_digest,'') FROM observations WHERE tenant_id=$1`, housekeepingTenantA).Scan(&observedTags, &compatibility, &normalized); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(observedTags, tags) || normalized == "" {
		t.Fatalf("indexed ingestion tags=%q compatibility=%s normalized=%s", observedTags, compatibility, normalized)
	}
	key := sha256.Sum256([]byte(t.Name()))
	service, err := catalog.NewService(catalog.Options{Repository: repository, Clock: clock.Real{}, IDs: id.Generator{}, Validator: adapter.NewRegistry(), CursorKey: key[:], Policy: "unicode-tag-test"})
	if err != nil {
		t.Fatal(err)
	}
	search, err := catalog.NewSearchService(service, manager)
	if err != nil {
		t.Fatal(err)
	}
	ctx := postgresFixtureContext(t, db, t.Context(), identity.Actor{TenantID: housekeepingTenantA, Subject: "reader", Roles: []identity.Role{identity.RoleReader}})
	query := catalog.SearchQuery{Tags: tags, Limit: 10}
	page, err := search.Search(ctx, query)
	if err != nil || page.Partial || page.DurableTotal != 2 || len(page.Items) != 2 {
		t.Fatalf("Unicode search: %+v, %v", page, err)
	}
	for _, item := range page.Items {
		if !slices.Equal(item.Tags, tags) {
			t.Fatalf("round trip changed tags: %q", item.Tags)
		}
	}
	explored, err := service.Explore(ctx, catalog.ExploreRequest{Query: catalog.SearchQuery{Tags: tags}, Facets: []catalog.FacetRequest{{Field: "tag", Limit: 20}}})
	if err != nil || explored.Matched != 1 || len(explored.Facets["tag"].Buckets) != 2 {
		t.Fatalf("Unicode facets: %+v, %v", explored, err)
	}
	query.Tags = []string{strings.Repeat("\u00e9", 80), "absent"}
	page, err = search.Search(ctx, query)
	if err != nil || page.DurableTotal != 0 {
		t.Fatalf("conjunctive filter changed: %+v, %v", page, err)
	}
	other := postgresFixtureContext(t, db, t.Context(), identity.Actor{TenantID: housekeepingTenantB, Subject: "other", Roles: []identity.Role{identity.RoleReader}})
	page, err = search.Search(other, catalog.SearchQuery{Tags: tags})
	if err != nil || page.DurableTotal != 0 {
		t.Fatalf("cross-tenant Unicode query: %+v, %v", page, err)
	}
}

// A previous complete manifest has an 80-character tag and a healthy sibling.
// Refresh both, add a member with no indexable tags, then rebuild from evidence.
func TestPostgresIndexedTagOmission(t *testing.T) {
	db, repository, _, _ := newSearchCostFixture(t)
	const endpoint = "https://catalog.remote.example/.well-known/ai-catalog.json"
	const mixed = "urn:air:remote.example:finance:mixed"
	const only = "urn:air:remote.example:finance:only"
	const sibling = "urn:air:remote.example:finance:sibling"
	prefix := strings.Repeat("é", 80)
	longTag := prefix + "x"
	longPhrase := prefix + "/unsearchableterm"
	entry := func(identifier, title string, tags ...string) json.RawMessage {
		data, err := json.Marshal(map[string]any{"identifier": identifier, "displayName": title,
			"type": adapter.MediaA2AAgentCard, "version": "1", "data": map[string]string{"name": title}, "tags": tags})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	manifest := func(entries ...json.RawMessage) []byte {
		b, err := json.Marshal(map[string]any{"specVersion": "1.0", "entries": entries})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	first := manifest(entry(mixed, "Mixed", prefix, " "+strings.Repeat("🙂", 81)+" "), entry(sibling, "Earlier title", prefix))
	manager, refresh := connectLexicalSource(t, db, repository, first, "application/ai-catalog+json", endpoint)
	initial, err := refresh(first)
	if err != nil || initial.State != federation.SnapshotComplete || initial.Added != 2 {
		t.Fatalf("initial sync: %+v, %v", initial, err)
	}
	short := "billing"
	mixedEntry := entry(mixed, "Mixed", longTag, longPhrase, " Billing ", "BILLING")
	onlyEntry := entry(only, "Long tags", longTag, longPhrase)
	updated := manifest(mixedEntry, entry(sibling, "Updated title", prefix), onlyEntry)
	current, err := refresh(updated)
	if err != nil || current.State != federation.SnapshotComplete || !current.WithdrawalAuthority || current.ID == initial.ID || current.MemberCount != 3 || current.Added != 1 || current.Updated != 2 || current.Withdrawn != 0 {
		t.Fatalf("mixed refresh: %+v, %v", current, err)
	}

	store, err := NewPostgresFederationStore(repository)
	if err != nil {
		t.Fatal(err)
	}
	reader := postgresFixtureContext(t, db, t.Context(), identity.Actor{TenantID: housekeepingTenantA, Subject: "reader", Roles: []identity.Role{identity.RoleReader}})
	other := postgresFixtureContext(t, db, t.Context(), identity.Actor{TenantID: housekeepingTenantB, Subject: "reader", Roles: []identity.Role{identity.RoleReader}})
	checkSearch := func(ctx context.Context, tenant string, q catalog.SearchQuery, wantID, title string, tags ...string) {
		t.Helper()
		q.Origins = []catalog.SearchResultType{catalog.SearchResultIndexed}
		page, err := store.SearchIndexedCatalog(ctx, tenant, catalog.FederatedCatalogSearchRequest{Query: q, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if wantID == "" {
			if page.IndexedTotal != 0 || len(page.Indexed) != 0 {
				t.Fatalf("unexpected matches for %+v: %+v", q, page)
			}
			return
		}
		if page.IndexedTotal != 1 || len(page.Indexed) != 1 {
			t.Fatalf("expected only %s for %+v: %+v", wantID, q, page)
		}
		item := page.Indexed[0]
		if item.Identifier != wantID || item.DisplayName != title || item.Tags == nil || !slices.Equal(item.Tags, tags) || item.Version != "1" || !item.VersionPresent || item.Kind != catalog.KindAgent || item.Publisher != "remote.example" || item.Indexed == nil || !slices.Equal(item.Indexed.SourceIDs, []string{current.SourceID}) {
			t.Fatalf("wrong indexed result: %+v", item)
		}
	}
	checkCurrent := func() {
		t.Helper()
		checkSearch(reader, housekeepingTenantA, catalog.SearchQuery{Tags: []string{prefix}}, sibling, "Updated title", prefix)
		checkSearch(reader, housekeepingTenantA, catalog.SearchQuery{Tags: []string{short}}, mixed, "Mixed", short)
		checkSearch(reader, housekeepingTenantA, catalog.SearchQuery{Text: short}, mixed, "Mixed", short)
		checkSearch(reader, housekeepingTenantA, catalog.SearchQuery{Text: "unsearchableterm"}, "", "")
		checkSearch(reader, housekeepingTenantA, catalog.SearchQuery{Text: only}, only, "Long tags")
		checkSearch(other, housekeepingTenantB, catalog.SearchQuery{Text: only}, "", "")
	}
	checkCurrent()

	// Read exactly the bytes served and compare the retained tags independently
	// of the SQL projection. NULL would signal a repair obligation even for a
	// member whose entire tag list was omitted.
	readMixed := func() federation.Observation {
		return readProjectedObservation(t, db, current, mixed, mixedEntry, []string{"BILLING", "Billing", longPhrase, longTag}, []string{short})
	}
	readOnly := func() federation.Observation {
		return readProjectedObservation(t, db, current, only, onlyEntry, []string{longPhrase, longTag}, []string{})
	}
	beforeMixed, beforeOnly := readMixed(), readOnly()
	// Forge a current-format tag, verify restore identifies it, then mark the
	// two projections outdated so the normal bounded repair can select them.
	markTagProjectionsOutdated(t, db, beforeMixed.ID, beforeOnly.ID)
	for _, want := range []int64{2, 0} {
		result, err := RepairCatalogSearchProjections(t.Context(), db.operator, housekeepingTenantA, 2, "Recover indexed tags", "test")
		if err != nil || !result.Complete || result.Processed != want {
			t.Fatalf("repair: %+v, %v", result, err)
		}
	}
	checkCurrent()
	if readMixed().NormalizedEntryDigest != beforeMixed.NormalizedEntryDigest || readOnly().NormalizedEntryDigest != beforeOnly.NormalizedEntryDigest {
		t.Fatal("repair changed normalized evidence")
	}
	verify, err := db.operator.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackForCleanup(t.Context(), verify)()
	checkTagRestore(t, verify, beforeOnly.ID, "")
	inspections, more, err := scanRestoreSourceInspections(t.Context(), verify, housekeepingTenantA, "", 1)
	if err != nil || more || len(inspections) != 1 {
		t.Fatalf("restore inspected %d source inspections, more=%v, err=%v", len(inspections), more, err)
	}
	if finding := inspections[0].finding; finding != nil {
		t.Fatalf("restore rejected the initial source inspection: %+v", finding)
	}
	_ = verify.Rollback(t.Context())

	// 101 distinct tags would collapse to one searchable value. Refusal must
	// preserve the complete inventory, including the healthy sibling's title.
	excess := make([]string, 1, 101)
	excess[0] = short
	for i := range 100 {
		excess = append(excess, fmt.Sprintf("%s%d", prefix, i))
	}
	checkSQLTagBudget(t, db, excess)
	failed, err := refresh(manifest(entry(sibling, "Uncommitted title", prefix), entry(mixed, "Mixed", excess...)))
	if catalog.ErrorCodeOf(err) != catalog.CodeInvalidArgument {
		t.Fatalf("over-count refresh was not refused: %v", err)
	}
	recorded, err := store.GetSnapshot(t.Context(), housekeepingTenantA, failed.ID)
	if err != nil || recorded.SourceID != current.SourceID || recorded.State != federation.SnapshotFailed || recorded.MemberCount != 0 || recorded.WithdrawalAuthority || recorded.EnumerationComplete || !slices.ContainsFunc(recorded.Findings, func(f catalog.Finding) bool {
		return f.Code == "SOURCE_SYNC_FAILED" && f.Severity == catalog.SeverityError && f.Message == "Source returned an unsupported or invalid representation."
	}) {
		t.Fatalf("missing failed refresh evidence: %+v, %v", recorded, err)
	}
	checkCurrent()
	source, err := store.GetSource(t.Context(), housekeepingTenantA, current.SourceID)
	if err != nil || source.LastCompleteSnapshotID != current.ID {
		t.Fatalf("last complete membership after refusal: %+v, %v", source, err)
	}
	recovered, err := refresh(manifest(entry(sibling, "Recovered title", prefix), entry(mixed, "Mixed", short), onlyEntry))
	if err != nil || recovered.State != federation.SnapshotComplete || recovered.MemberCount != 3 || recovered.Updated != 2 || recovered.Withdrawn != 0 {
		t.Fatalf("corrected source did not recover: %+v, %v", recovered, err)
	}
	checkSearch(reader, housekeepingTenantA, catalog.SearchQuery{Tags: []string{prefix}}, sibling, "Recovered title", prefix)
	checkSearch(reader, housekeepingTenantA, catalog.SearchQuery{Text: only}, only, "Long tags")

	admin := postgresFixtureContext(t, db, t.Context(), identity.Actor{TenantID: housekeepingTenantA, Subject: "lexical-source", Roles: []identity.Role{identity.RoleSourceAdmin}})
	patch := federation.PatchInput{Scope: &federation.Scope{Tags: []string{short}}, Intent: federation.ChangeUpdate, Reason: "Restrict source to billing"}
	preview, err := manager.PreviewChange(admin, source.ID, patch)
	if err != nil {
		t.Fatal(err)
	}
	patch.ChangePreviewDigest = preview.Digest
	if _, err := manager.UpdateSource(admin, source.ID, patch, source.Revision); err != nil {
		t.Fatal(err)
	}
	checkSearch(reader, housekeepingTenantA, catalog.SearchQuery{Text: only}, "", "")
	checkSearch(reader, housekeepingTenantA, catalog.SearchQuery{Text: mixed}, mixed, "Mixed", short)

	// The declaration limit applies to members selected by the current scope.
	// An unrelated over-budget entry cannot block an update for a selected one.
	const unselected = "urn:air:remote.example:finance:unselected"
	unselectedTags := append([]string{"outside"}, excess[1:]...)
	scoped, err := refresh(manifest(entry(unselected, "Outside scope", unselectedTags...), entry(mixed, "Scoped update", short)))
	if err != nil || scoped.State != federation.SnapshotComplete || !scoped.WithdrawalAuthority || scoped.MemberCount != 1 || scoped.Updated != 1 {
		t.Fatalf("scoped refresh with an excluded over-budget entry: %+v, %v", scoped, err)
	}
	checkSearch(reader, housekeepingTenantA, catalog.SearchQuery{Text: unselected}, "", "")
	checkSearch(reader, housekeepingTenantA, catalog.SearchQuery{Tags: []string{short}}, mixed, "Scoped update", short)
}

// Exercise the installed projection function without Go admission, as during
// a database rebuild. A temporary table keeps immutable observations untouched.
func checkSQLTagBudget(t *testing.T, db *housekeepingDatabase, tags []string) {
	t.Helper()
	tx, err := db.operator.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackForCleanup(t.Context(), tx)()
	if _, err := tx.Exec(t.Context(), `CREATE TEMP TABLE tag_budget_probe AS
SELECT identifier, normalized_entry_digest, normalized_entry_bytes, search_vector_version,
       search_display_name, search_description, search_tags, search_representative_queries, search_publisher, search_vector
FROM observations WITH NO DATA;
CREATE TRIGGER project_tags BEFORE INSERT ON tag_budget_probe FOR EACH ROW EXECUTE FUNCTION project_observation_catalog_search()`); err != nil {
		t.Fatal(err)
	}
	const project = `INSERT INTO tag_budget_probe (identifier,normalized_entry_digest,normalized_entry_bytes)
VALUES ('urn:air:remote.example:finance:budget','present',convert_to(jsonb_build_object('tags',$1::text[])::text,'UTF8'))
RETURNING search_tags`
	var projected []string
	if err := tx.QueryRow(t.Context(), project, tags[:100]).Scan(&projected); err != nil || !slices.Equal(projected, []string{tags[0]}) {
		t.Fatalf("SQL projection at 100 distinct tags: %q, %v", projected, err)
	}
	err = tx.QueryRow(t.Context(), project, tags).Scan(&projected)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.Message != "source observation exceeds the distinct tag limit" {
		t.Fatalf("SQL admitted or misclassified an over-budget declaration: %v", err)
	}
}

func checkTagRestore(t *testing.T, tx pgx.Tx, target, wantFinding string) {
	t.Helper()
	after := ""
	seen := false
	for {
		rows, more, err := scanRestoreObservations(t.Context(), tx, housekeepingTenantA, after, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			after = row.key
			want := ""
			if row.key == target {
				seen = true
				want = wantFinding
			}
			if row.finding == nil && want != "" || row.finding != nil && row.finding.Code != want {
				t.Fatalf("restore finding for %s: %+v, want %q", row.key, row.finding, want)
			}
		}
		if !more {
			break
		}
	}
	if !seen {
		t.Fatalf("restore did not inspect %s", target)
	}
}

func readProjectedObservation(t *testing.T, db *housekeepingDatabase, current federation.Snapshot, identifier string, raw json.RawMessage, declared, projected []string) federation.Observation {
	t.Helper()
	var obsID string
	var tags []string
	if err := db.operator.QueryRow(t.Context(), `SELECT id::text,search_tags FROM observations
WHERE tenant_id=$1 AND source_id=$2 AND snapshot_id=$3 AND identifier=$4 AND freshness='current'`,
		housekeepingTenantA, current.SourceID, current.ID, identifier).Scan(&obsID, &tags); err != nil {
		t.Fatal(err)
	}
	obs, err := db.federation.GetObservation(t.Context(), housekeepingTenantA, obsID)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Tags []string `json:"tags"`
	}
	if err := json.Unmarshal(obs.NormalizedEntry, &doc); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(obs.RawEntry, raw) || obs.ExactEntryDigest != fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) || obs.NormalizedEntryDigest != fmt.Sprintf("sha256:%x", sha256.Sum256(obs.NormalizedEntry)) || !slices.Equal(doc.Tags, declared) || tags == nil || !slices.Equal(tags, projected) {
		t.Fatalf("wrong retained evidence or projection for %s: normalized=%q projected=%q", identifier, doc.Tags, tags)
	}
	var warnings int
	for _, finding := range obs.Compatibility.Findings {
		if finding.Code == "INDEXED_TAG_TOO_LONG" {
			warnings++
			if finding.Severity != catalog.SeverityWarning || finding.Path != "/tags" || slices.ContainsFunc(declared, func(tag string) bool { return strings.Contains(finding.Message, tag) }) {
				t.Fatalf("unexpected tag finding: %+v", finding)
			}
		}
	}
	if warnings != 1 {
		t.Fatalf("%s has %d tag omission warnings", identifier, warnings)
	}
	return obs
}

func markTagProjectionsOutdated(t *testing.T, db *housekeepingDatabase, mixedID, onlyID string) {
	t.Helper()
	tx, err := db.operator.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackForCleanup(t.Context(), tx)()
	if _, err = tx.Exec(t.Context(), `ALTER TABLE observations DISABLE TRIGGER observations_catalog_search_projection`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(t.Context(), `UPDATE observations SET search_tags=ARRAY['invented'] WHERE tenant_id=$1 AND id=$2`, housekeepingTenantA, onlyID); err != nil {
		t.Fatal(err)
	}
	checkTagRestore(t, tx, onlyID, "RESTORE_OBSERVATION_EVIDENCE_INVALID")
	if _, err = tx.Exec(t.Context(), `UPDATE observations SET search_vector_version=1 WHERE tenant_id=$1 AND id IN ($2,$3)`, housekeepingTenantA, onlyID, mixedID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(t.Context(), `ALTER TABLE observations ENABLE TRIGGER observations_catalog_search_projection`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
}
