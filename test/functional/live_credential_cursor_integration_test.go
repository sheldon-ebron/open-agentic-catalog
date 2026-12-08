//go:build integration

package functional_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jsondoc"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/httpserver"
)

func qualifyProcessLiveCredentialCursor(ctx context.Context, t *testing.T, f processFixture, owner *pgx.Conn, cfg config.Config, apiDSN string) {
	t.Helper()
	f.t = t
	const (
		profile     = "process-live-cursor"
		binding     = "owned-live-search"
		discovery   = "live-cursor.fixture.test"
		peerPath    = "/ard/v1/search"
		controlPath = "/api/v1/catalog/search"
		firstID     = "urn:air:fixture.example:agents:live-alpha"
		secondID    = "urn:air:fixture.example:agents:live-beta"
	)
	// The same Registry response is served for both authorized credentials.
	response := fmt.Sprintf(`{"results":[
		{"identifier":%q,"displayName":"Owned live alpha","type":"application/a2a-agent-card+json","score":90,"source":"https://fixture.example/search"},
		{"identifier":%q,"displayName":"Owned live beta","type":"application/a2a-agent-card+json","score":80,"source":"https://fixture.example/search"}
	]}`, firstID, secondID)
	var contacts [2]atomic.Int64
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var credential int
		switch r.Header.Get("Authorization") {
		case "Bearer owned-cursor-fixture-one":
			credential = 0
		case "Bearer owned-cursor-fixture-two":
			credential = 1
		default:
			t.Error("owned Registry received an unexpected credential")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path != peerPath || r.URL.RawQuery != "" {
			t.Error("unexpected route at the owned Registry")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Method != http.MethodPost {
			t.Error("unexpected method at the owned Registry")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		contacts[credential].Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, response)
	}))
	t.Cleanup(peer.Close)
	configureProcessFederationPolicy(t, f, &cfg, peer, profile, []string{f.tenantID})
	cfg.Discovery.Hosts = append(slices.Clone(cfg.Discovery.Hosts), config.DiscoveryHost{
		Host: discovery, TenantID: f.tenantID, PublisherDomain: discovery, Mode: "authenticated",
	})
	cfg.CredentialResolution = config.CredentialResolution{Enabled: true, Directory: t.TempDir()}
	replaceBinding := func(revision string) {
		t.Helper()
		leaf := "bearer-" + revision
		if err := os.WriteFile(filepath.Join(cfg.CredentialResolution.Directory, leaf), []byte("owned-cursor-fixture-"+revision), 0600); err != nil {
			t.Fatal("write owned credential leaf", err)
		}
		next := filepath.Join(cfg.CredentialResolution.Directory, "binding.next")
		body := fmt.Sprintf(`{"schemaVersion":1,"tenantId":%q,"origin":%q,"type":"bearer","revision":%q,"secretFile":%q}`,
			f.tenantID, peer.URL, revision, leaf)
		if err := os.WriteFile(next, []byte(body), 0600); err != nil {
			t.Fatal("stage owned credential binding", err)
		}
		if err := os.Rename(next, filepath.Join(cfg.CredentialResolution.Directory, binding+".json")); err != nil {
			t.Fatal("replace owned credential binding", err)
		}
	}
	replaceBinding("one")
	stop := f.start(ctx, "api", apiDSN, f.configuration("live-cursor", cfg), cfg.HTTP.Address)
	defer stop()
	post := func(path, token, body, key string, status int) settingsExchange {
		t.Helper()
		return processExchange(ctx, t, cfg.HTTP.Address, http.MethodPost, path, token, body, key, "", status)
	}
	var inspection federation.Inspection
	decodeProcessJSON(t, post("/api/v1/federation/source-inspections", "local-admin",
		fmt.Sprintf(`{"url":%q,"networkProfile":%q,"credentialBinding":%q}`, peer.URL+peerPath, profile, binding),
		"inspect-live-cursor", http.StatusCreated).body, &inspection)
	var source federation.Source
	decodeProcessJSON(t, post("/api/v1/federation/sources", "local-admin",
		fmt.Sprintf(`{"inspectionId":%q,"displayName":"Owned live cursor","networkProfile":%q,"credentialBinding":%q,
			"retrievalMode":"live","updateMode":"manual_review","scope":{"kinds":["agent"]},
			"live":{"enabled":true,"queryPrivacyAcknowledged":true,"federationMode":"none"},
			"discoveryAssignments":[{"host":%q,"audience":"authenticated"}],"reason":"Qualify the live cursor credential binding"}`,
			inspection.ID, profile, binding, discovery), "connect-live-cursor", http.StatusCreated).body, &source)
	if inspection.CredentialRevision != "one" || source.CredentialRevision != "one" || source.RegistrySearchURL != peer.URL+peerPath {
		t.Fatal("Registry was not admitted with the original mounted revision")
	}
	sourcePath := "/api/v1/federation/sources/" + source.ID
	readSource := func() settingsExchange {
		t.Helper()
		return processExchange(ctx, t, cfg.HTTP.Address, http.MethodGet, sourcePath, "local-admin", "", "", "", http.StatusOK)
	}
	readProjectionCounts := func() [2]int {
		t.Helper()
		var result [2]int
		err := owner.QueryRow(ctx, `SELECT
(SELECT count(*) FROM source_snapshots WHERE tenant_id=$1 AND source_id=$2),
(SELECT count(*) FROM observations WHERE tenant_id=$1 AND source_id=$2)`, f.tenantID, source.ID).Scan(&result[0], &result[1])
		if err != nil {
			t.Fatal("read owned live-source persistence", err)
		}
		return result
	}
	query := func(cursor string, status int) settingsExchange {
		t.Helper()
		return post(controlPath, "local-reader", fmt.Sprintf(`{"text":"owned live","origins":["live"],"limit":1,"cursor":%q}`, cursor), "", status)
	}
	page := func(cursor, identifier string, continuation bool) catalog.CatalogSearchResponse {
		t.Helper()
		var result catalog.CatalogSearchResponse
		decodeProcessJSON(t, query(cursor, http.StatusOK).body, &result)
		if result.Tier != "core" || result.Partial || result.DurableTotal != 0 || result.LiveCount != 1 ||
			(result.NextCursor != "") != continuation || len(result.Items) != 1 ||
			result.Items[0].Type != catalog.SearchResultLive || result.Items[0].Identifier != identifier ||
			result.Items[0].Live == nil || result.Items[0].Live.SourceID != source.ID {
			t.Fatalf("unexpected owned live page: %+v", result)
		}
		return result
	}
	before := readSource()
	beforeContacts := contacts[0].Load()
	first := page("", firstID, true)
	second := page(first.NextCursor, secondID, false)
	if readProjectionCounts() != [2]int{} || contacts[0].Load() != beforeContacts+2 || contacts[1].Load() != 0 {
		t.Fatal("positive control did not traverse the live Registry with the first credential")
	}

	replaceBinding("two")
	requireProcessStaleSearchCursor(t, query(first.NextCursor, http.StatusBadRequest), "live search window changed; restart the search")
	if contacts[1].Load() != 1 || contacts[0].Load() != beforeContacts+2 {
		t.Fatal("old cursor did not reach the live-window guard under the new credential")
	}

	fresh := page("", firstID, true)
	freshSecond := page(fresh.NextCursor, secondID, false)
	for _, item := range []catalog.CatalogSearchResult{second.Items[0], freshSecond.Items[0]} {
		if item.Ratings == nil || item.Ratings.Receipt == "" || item.Artwork == nil || item.Artwork.Receipt == "" {
			t.Fatal("owned live result is missing a rating or artwork receipt")
		}
		// Each response signs fresh receipts with their own expiration time.
		item.Ratings.Receipt = ""
		item.Artwork.Receipt = ""
	}
	if fresh.NextCursor == first.NextCursor || !reflect.DeepEqual(freshSecond, second) {
		t.Fatal("live cursor recovery did not replace the cursor and preserve the page")
	}
	if contacts[1].Load() != 3 || contacts[0].Load() != beforeContacts+2 {
		t.Fatal("live cursor recovery did not use the new credential for both pages")
	}
	after := readSource()
	if before.headers.Get("ETag") == "" ||
		after.headers.Get("ETag") != before.headers.Get("ETag") || !bytes.Equal(before.body, after.body) || readProjectionCounts() != [2]int{} {
		t.Fatal("live cursor recovery changed retained source state")
	}
}

func requireProcessStaleSearchCursor(t *testing.T, response settingsExchange, detail string) {
	t.Helper()
	var problem httpserver.Problem
	err := jsondoc.Decode(response.body, &problem)
	if err != nil || problem.Status != http.StatusBadRequest || problem.Code != catalog.CodeInvalidArgument ||
		problem.Detail != detail || len(problem.Errors) != 0 {
		t.Fatalf("expected a closed stale-cursor problem without a page: status=%d code=%s detail=%q err=%v",
			problem.Status, problem.Code, problem.Detail, err)
	}
}
