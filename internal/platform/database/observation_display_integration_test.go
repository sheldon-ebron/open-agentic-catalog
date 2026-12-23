//go:build integration

package database

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/adapter"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
)

// Pages decode display values from the normalized entries PostgreSQL returns,
// for entries ingested through real synchronization. Entries with a NUL escape
// are covered by unit tests: the search-projection trigger rejects them here.
func TestPostgresObservationDisplayMatchesTheNormalizedEntry(t *testing.T) {
	db, repository, _, _ := newSearchCostFixture(t)
	principal, err := ProvisionIdentity(t.Context(), db.operator, IdentityProvisioningInput{TenantID: housekeepingTenantA, TenantDisplayName: "Housekeeping tenant A", Issuer: "https://identity.performance.example", TenancyMode: "dedicated", Subject: "display-admin", ActorType: identity.ActorHuman, Roles: []identity.Role{identity.RoleSourceAdmin}, Operator: "display-test", Reason: "synthetic display fixture", AcknowledgeOutbox: true})
	if err != nil {
		t.Fatal(err)
	}
	actor := postgresFixtureContext(t, db, t.Context(), identity.Actor{TenantID: housekeepingTenantA, Subject: "display-admin", Roles: []identity.Role{identity.RoleSourceAdmin}, MembershipID: principal.MembershipID, RealmID: principal.RealmID, ActorType: principal.ActorType})
	queries := []string{"Find display fixtures", "Show display values"}
	entries := []map[string]any{
		{"identifier": "urn:air:catalog.remote.example:agents:invoice", "displayName": "Invoice   agent", "description": "Reconciles disputed invoices", "type": adapter.MediaA2AAgentCard, "url": "https://catalog.remote.example/agents/invoice.json", "capabilities": []string{"InvoiceTool", "DisputeTool"}, "tags": []string{"finance", " ledger "}, "representativeQueries": queries, "updatedAt": "2025-03-04T05:06:07Z", "metadata": map[string]any{"endpoint": "https://catalog.remote.example/mcp/invoice", "transport": "streamable-http", "docs": "https://catalog.remote.example/docs"}},
		{"identifier": "urn:air:catalog.remote.example:agents:large", "displayName": "Large agent", "type": adapter.MediaA2AAgentCard, "data": map[string]any{"name": "Large agent", "private": strings.Repeat("x", 512*1024), "escaped": "quote \" backslash \\ tab \t"}, "capabilities": []string{"LargeTool"}, "representativeQueries": queries},
		{"identifier": "urn:air:catalog.remote.example:agents:unusable", "displayName": "Unusable agent", "type": adapter.MediaA2AAgentCard, "url": "ftp://catalog.remote.example/agents/unusable.json", "capabilities": []string{"Tool", ""}, "representativeQueries": queries},
		{"identifier": "urn:air:catalog.remote.example:agents:plain", "displayName": "Plain agent", "type": adapter.MediaA2AAgentCard, "data": map[string]any{"name": "Plain agent"}, "representativeQueries": queries},
	}
	body, err := json.Marshal(map[string]any{"entries": entries})
	if err != nil {
		t.Fatal(err)
	}
	sourceClock := clock.NewFake(time.Now().UTC().Truncate(time.Microsecond))
	outbound := &postgresFederationFetcher{policyDigest: "sha256:" + strings.Repeat("a", 64), result: fetcher.Result{Status: 200, MediaType: "application/ard+json", FetchedAt: sourceClock.Now(), Body: body}}
	store, err := NewPostgresFederationStore(repository)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := federation.NewManager(store, outbound, sourceClock, id.Generator{}, federation.WithEvidenceSink(repository, true))
	if err != nil {
		t.Fatal(err)
	}
	inspection, err := manager.Inspect(actor, "https://catalog.remote.example/.well-known/ard.json")
	if err != nil {
		t.Fatal(err)
	}
	source, err := manager.Connect(actor, federation.ConnectInput{InspectionID: inspection.ID, DisplayName: "Display fixture", Scope: federation.Scope{Kinds: []catalog.Kind{catalog.KindAgent}}, RetrievalMode: federation.RetrievalIndexed, Reason: "synthetic display fixture"})
	if err != nil {
		t.Fatal(err)
	}
	workerRepository, err := NewPostgresRepository(db.worker)
	if err != nil {
		t.Fatal(err)
	}
	workerStore, err := NewPostgresFederationStore(workerRepository)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := federation.NewManager(workerStore, outbound, sourceClock, id.Generator{})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot, err := syncClaimedFixture(t, db, actor, worker, source.ID); err != nil || snapshot.State != federation.SnapshotComplete {
		t.Fatalf("complete display fixture: %v", err)
	}

	fields := []federation.ObservationField{federation.ObservationFieldDisplayName, federation.ObservationFieldDescription, federation.ObservationFieldURL, federation.ObservationFieldEndpoint, federation.ObservationFieldTransport, federation.ObservationFieldCapabilities, federation.ObservationFieldTags, federation.ObservationFieldRepresentativeQueries, federation.ObservationFieldUpdatedAt}
	want := map[string]federation.ObservationDisplay{
		"urn:air:catalog.remote.example:agents:invoice":  {DisplayName: "Invoice agent", Description: "Reconciles disputed invoices", URL: "https://catalog.remote.example/agents/invoice.json", Endpoint: "https://catalog.remote.example/mcp/invoice", Transport: "streamable-http", Capabilities: []string{"InvoiceTool", "DisputeTool"}, Tags: []string{"finance", "ledger"}, RepresentativeQueries: queries, UpdatedAt: "2025-03-04T05:06:07Z"},
		"urn:air:catalog.remote.example:agents:large":    {DisplayName: "Large agent", Capabilities: []string{"LargeTool"}, RepresentativeQueries: queries},
		"urn:air:catalog.remote.example:agents:unusable": {DisplayName: "Unusable agent", RepresentativeQueries: queries},
		"urn:air:catalog.remote.example:agents:plain":    {DisplayName: "Plain agent", RepresentativeQueries: queries},
	}
	parity := func(t *testing.T, observation federation.Observation) {
		t.Helper()
		if observation.Display == nil || len(observation.RawEntry)+len(observation.NormalizedEntry) != 0 {
			t.Fatalf("%s page display=%#v or hydrated documents", observation.Identifier, observation.Display)
		}
		full, err := store.GetObservation(actor, housekeepingTenantA, observation.ID)
		if err != nil {
			t.Fatal(err)
		}
		if decoded := federation.ObservationDisplayFromEntry(fields, full, full.NormalizedEntry); !reflect.DeepEqual(*observation.Display, *decoded) {
			t.Fatalf("%s page display %#v differs from the exact read %#v", observation.Identifier, observation.Display, decoded)
		}
		if expected, ok := want[observation.Identifier]; !ok || !reflect.DeepEqual(*observation.Display, expected) {
			t.Fatalf("%s display = %#v", observation.Identifier, observation.Display)
		}
	}

	page, err := manager.ObservationPage(actor, federation.ObservationListRequest{SourceID: source.ID, CurrentOnly: true, Limit: 100, Fields: fields})
	if err != nil || len(page) != len(want) {
		t.Fatalf("selected page: %d %v", len(page), err)
	}
	for _, observation := range page {
		parity(t, observation)
	}
	results, err := manager.SearchObservationPage(actor, federation.ObservationSearchRequest{Limit: 100, Fields: fields})
	if err != nil || len(results) != len(want) {
		t.Fatalf("selected search: %d %v", len(results), err)
	}
	for _, result := range results {
		parity(t, result.Observation)
	}
	columnsOnly, err := manager.ObservationPage(actor, federation.ObservationListRequest{SourceID: source.ID, CurrentOnly: true, Limit: 100, Fields: []federation.ObservationField{federation.ObservationFieldDisplayName}})
	if err != nil || len(columnsOnly) != len(want) {
		t.Fatalf("search-column page: %d %v", len(columnsOnly), err)
	}
	for _, observation := range columnsOnly {
		if observation.Display == nil || !reflect.DeepEqual(*observation.Display, federation.ObservationDisplay{DisplayName: want[observation.Identifier].DisplayName}) {
			t.Fatalf("%s search-column display = %#v", observation.Identifier, observation.Display)
		}
	}
	plain, err := manager.ObservationPage(actor, federation.ObservationListRequest{SourceID: source.ID, CurrentOnly: true, Limit: 100})
	if err != nil || len(plain) != len(want) {
		t.Fatalf("plain page: %d %v", len(plain), err)
	}
	for _, observation := range plain {
		if observation.Display != nil {
			t.Fatalf("%s unselected display = %#v", observation.Identifier, observation.Display)
		}
	}
	// The three selected pages each committed one tenant audit row before they
	// were returned. No row copies a display value; the plain page added none.
	var records int
	var copied bool
	if err := db.operator.QueryRow(t.Context(), `SELECT count(*), coalesce(bool_or(details::text ~ '(Invoice agent|Reconciles|agents/invoice\.json|InvoiceTool|ledger|Find display fixtures|2025-03-04T05:06:07Z|mcp/invoice|streamable-http)'), false) FROM audit_events WHERE tenant_id=$1 AND action=$2 AND target_type='observation_page' AND target_id=$1::text AND details->'facts'->>'observationCount'='4'`, housekeepingTenantA, audit.ActionObservationDisplayRead).Scan(&records, &copied); err != nil || records != 3 || copied {
		t.Fatalf("observation-display audit rows = %d, copied values = %v, %v", records, copied, err)
	}
}
