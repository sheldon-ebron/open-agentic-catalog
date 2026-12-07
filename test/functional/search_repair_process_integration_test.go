//go:build integration

package functional_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/database"
)

func qualifyProcessSearchRepair(ctx context.Context, t *testing.T, f processFixture, owner *pgx.Conn, cfg config.Config, apiDSN, workerDSN string) {
	t.Helper()
	f.t = t
	const (
		profile  = "process-search-repair"
		manifest = "/repair-projection"
		reason   = "Repair old filter projection in the owned fixture"
		firstID  = "urn:air:fixture.example:agents:repair-first"
		secondID = "urn:air:fixture.example:agents:repair-second"
	)
	peer := &sourcePeer{replies: make(map[string]sourcePeerReply), requests: make(map[string][]sourcePeerRequest)}
	peer.set(manifest, sourcePeerReply{status: http.StatusOK, manifest: fmt.Sprintf(`{"entries":[
 {"identifier":%q,"version":"1.0","displayName":"Repair first","tags":["repair-projection"],"type":"application/a2a-agent-card+json","data":{"name":"Repair first","version":"1.0"},"metadata":{"license":"Apache-2.0"}},
 {"identifier":%q,"version":"1.0","displayName":"Repair second","tags":["repair-projection"],"type":"application/a2a-agent-card+json","data":{"name":"Repair second","version":"1.0"},"metadata":{"license":"Apache-2.0"}}
]}`, firstID, secondID)})
	server := httptest.NewTLSServer(peer)
	t.Cleanup(server.Close)
	configureProcessFederationPolicy(t, f, &cfg, server, profile, []string{f.tenantID})
	cfg.Jobs.MaxAttempts = 1
	configuration := f.configuration("search-repair", cfg)
	startAPI := func() func() { return f.start(ctx, "api", apiDSN, configuration, cfg.HTTP.Address) }
	stopAPI := startAPI()
	defer func() { stopAPI() }()
	stopWorker := f.start(ctx, "worker", workerDSN, configuration, cfg.Worker.OperationsAddress)
	defer func() { stopWorker() }()
	sourceFixture := processSourceFixture{processFixture: f, owner: owner, api: cfg.HTTP.Address, peer: server.URL, profile: profile}
	source := sourceFixture.newSource(ctx, manifest, catalog.KindAgent)
	sourceFixture.awaitSync(ctx, sourceFixture.syncSource(ctx, source, "repair-projection-source-sync"), jobs.StateSucceeded, "")

	query := func(cursor string, want int) settingsExchange {
		t.Helper()
		return processExchange(ctx, t, cfg.HTTP.Address, http.MethodPost, "/api/v1/catalog/search", "local-reader",
			fmt.Sprintf(`{"license":"Apache-2.0","tags":["repair-projection"],"origins":["indexed"],"limit":1,"cursor":%q}`, cursor), "", "", want)
	}
	page := func(cursor string, continuation bool) catalog.CatalogSearchResponse {
		t.Helper()
		var result catalog.CatalogSearchResponse
		decodeProcessJSON(t, query(cursor, http.StatusOK).body, &result)
		if result.DurableTotal != 2 || result.Partial || result.LiveCount != 0 || (result.NextCursor != "") != continuation ||
			len(result.Items) != 1 || result.Items[0].Indexed == nil ||
			result.Items[0].Indexed.PresentationSourceID != source.ID {
			t.Fatalf("unexpected owned filtered page: %+v", result)
		}
		return result
	}
	readPages := func() [2]catalog.CatalogSearchResponse {
		t.Helper()
		first := page("", true)
		second := page(first.NextCursor, false)
		identifiers := []string{first.Items[0].Identifier, second.Items[0].Identifier}
		slices.Sort(identifiers)
		if !slices.Equal(identifiers, []string{firstID, secondID}) {
			t.Fatalf("filtered traversal returned different records: %v", identifiers)
		}
		return [2]catalog.CatalogSearchResponse{first, second}
	}
	beforePages := readPages()

	// The qualification keeps both roles stopped during fault setup and repair.
	stopWorker()
	stopWorker = func() {}
	stopAPI()
	stopAPI = func() {}
	// Prove the captured cursor survives a restart with the same signing inputs.
	stopAPI = startAPI()
	if control := page(beforePages[0].NextCursor, false); control.Generation != beforePages[1].Generation ||
		control.Items[0].ID != beforePages[1].Items[0].ID {
		t.Fatal("restart without repair did not preserve the signed cursor")
	}
	stopAPI()
	stopAPI = func() {}

	type retainedState struct {
		observations, occurrences, snapshots string
		audits, outbox                       int
		generation                           int64
	}
	readRetained := func() retainedState {
		t.Helper()
		var result retainedState
		err := owner.QueryRow(ctx, `SELECT
 (SELECT jsonb_agg(to_jsonb(o)-ARRAY['search_display_name','search_description','search_tags',
 'search_representative_queries','search_publisher','search_vector','search_vector_version',
 'search_license','search_categories','search_filter_version'] ORDER BY o.id)::text FROM observations o WHERE tenant_id=$1 AND source_id=$2),
 (SELECT jsonb_agg(to_jsonb(o) ORDER BY o.snapshot_id,o.retrieval_digest,o.entry_location)::text FROM observation_occurrences o WHERE tenant_id=$1 AND source_id=$2),
 (SELECT jsonb_agg(to_jsonb(s) ORDER BY s.id)::text FROM source_snapshots s WHERE tenant_id=$1 AND source_id=$2),
 (SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND action='repair.search_projection.rebuilt'),
 (SELECT count(*) FROM outbox_events WHERE tenant_id=$1),
 (SELECT generation FROM catalog_search_generations WHERE tenant_id=$1)`, f.tenantID, source.ID).Scan(
			&result.observations, &result.occurrences, &result.snapshots, &result.audits, &result.outbox, &result.generation)
		if err != nil {
			t.Fatal("read owned retained search data", err)
		}
		return result
	}
	control := readRetained()
	// Represent rows awaiting the current derived-filter rebuild, leaving
	// authoritative evidence and the signed cursor's generation untouched.
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal("begin owned projection fault", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `ALTER TABLE observations DISABLE TRIGGER observations_control_filter_projection;
ALTER TABLE observations DISABLE TRIGGER observations_search_generation`); err != nil {
		t.Fatal("suspend derived triggers in the owned fault transaction", err)
	}
	changed, err := tx.Exec(ctx, `UPDATE observations SET search_filter_version=0,search_license=NULL,search_categories=NULL
WHERE tenant_id=$1 AND source_id=$2 AND search_filter_version=1 AND search_license='Apache-2.0'`, f.tenantID, source.ID)
	if err != nil || changed.RowsAffected() != 2 {
		t.Fatalf("owned projection fault changed %d rows: %v", changed.RowsAffected(), err)
	}
	if _, err := tx.Exec(ctx, `ALTER TABLE observations ENABLE TRIGGER observations_control_filter_projection;
ALTER TABLE observations ENABLE TRIGGER observations_search_generation`); err != nil {
		t.Fatal("restore derived triggers in the owned fault transaction", err)
	}
	if err := tx.Commit(ctx); err != nil || readRetained() != control {
		t.Fatalf("owned fault changed generations or retained source evidence: %v", err)
	}

	repair := func() database.CatalogSearchProjectionRepairResult {
		t.Helper()
		var result database.CatalogSearchProjectionRepairResult
		decodeProcessJSON(t, f.run(ctx, f.command(ctx, "catalogctl", f.ownerDSN, "repair", "search-projections", "--config", configuration,
			"--tenant", f.tenantID, "--reason", reason, "--operator-label", "native-search-repair", "--limit", "1"), 0), &result)
		return result
	}
	auditedIDs := make([]string, 0, 2)
	for i := range 2 {
		batch := repair()
		previous := control.generation + int64(i)
		if batch.TenantID != f.tenantID || batch.Processed != 1 || batch.Complete != (i == 1) || batch.HasMore != (i == 0) ||
			batch.BeforeGeneration != previous || batch.AfterGeneration != previous+1 || batch.AuditEventID == "" {
			t.Fatalf("unexpected one-row repair receipt: %+v", batch)
		}
		var observedID string
		err := owner.QueryRow(ctx, `SELECT details->'facts'->>'selectedFirstId' FROM audit_events
 WHERE tenant_id=$1 AND id=$2 AND reason=$3 AND action='repair.search_projection.rebuilt' AND target_type='catalog_search_projection'
 AND target_id=$1::text AND actor=session_user AND details->'facts'->>'selectedFirstId'=details->'facts'->>'selectedLastId'
 AND (details->'facts'->>'processed')::integer=1 AND (details->'facts'->>'beforeGeneration')::bigint=$4
 AND (details->'facts'->>'afterGeneration')::bigint=$5 AND (details->'facts'->>'hasMore')::boolean=$6`,
			f.tenantID, batch.AuditEventID, reason, batch.BeforeGeneration, batch.AfterGeneration, batch.HasMore).Scan(&observedID)
		if err != nil || slices.Contains(auditedIDs, observedID) {
			t.Fatalf("repair receipt lacks a unique matching SQL audit record: %v", err)
		}
		auditedIDs = append(auditedIDs, observedID)
	}
	var rebuilt int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM observations WHERE tenant_id=$1 AND source_id=$2 AND id=ANY($3::uuid[])
 AND search_filter_version=1 AND search_license='Apache-2.0'`, f.tenantID, source.ID, auditedIDs).Scan(&rebuilt); err != nil || rebuilt != 2 {
		t.Fatalf("repair did not restore the expected two filter rows: count=%d err=%v", rebuilt, err)
	}
	want := control
	want.generation += 2
	want.audits += 2
	empty := repair()
	if empty.TenantID != f.tenantID || empty.Processed != 0 || !empty.Complete || empty.HasMore || empty.AuditEventID != "" ||
		empty.BeforeGeneration != want.generation || empty.AfterGeneration != want.generation || readRetained() != want {
		t.Fatal("repair changed authoritative evidence or emitted an event, or repeated an already completed batch")
	}

	beforeContacts := len(peer.observed(manifest))
	stopAPI = startAPI()
	requireProcessStaleSearchCursor(t, query(beforePages[0].NextCursor, http.StatusBadRequest), "catalog cursor is stale")
	after := readPages()
	for i, page := range after {
		if page.Generation == beforePages[i].Generation || page.Items[0].ID != beforePages[i].Items[0].ID {
			t.Fatal("fresh indexed pagination did not preserve identities under the repaired generation")
		}
	}
	if len(peer.observed(manifest)) != beforeContacts || readRetained() != want {
		t.Fatal("repair readback contacted the peer or changed retained evidence")
	}
}
