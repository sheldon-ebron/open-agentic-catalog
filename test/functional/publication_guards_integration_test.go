//go:build integration

package functional_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/httpserver"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

const processPublicationDomain = "publication-guards.example.test"

func qualifyProcessPublicationGuards(ctx context.Context, t *testing.T, f processFixture, owner *pgx.Conn, cfg config.Config, apiDSN string) {
	t.Helper()
	f.t = t
	const promotePath = "/api/v1/publication/snapshots"
	hosts := [2]string{"a.publication-guards.example.test", "z.publication-guards.example.test"}
	cfg.Discovery.Hosts = slices.Clone(cfg.Discovery.Hosts)
	for _, host := range hosts {
		cfg.Discovery.Hosts = append(cfg.Discovery.Hosts, config.DiscoveryHost{
			Host: host, TenantID: f.tenantID, PublisherDomain: host, Mode: "anonymous",
		})
	}
	stop := f.start(ctx, "api", apiDSN, f.configuration("publication-guards", cfg), cfg.HTTP.Address)
	defer stop()
	post := func(path, token, body, key, tag string, status int) settingsExchange {
		t.Helper()
		headers := map[string]string{}
		if tag != "" {
			headers["If-Match"] = tag
		}
		return processExchange(ctx, t, cfg.HTTP.Address, http.MethodPost, path, token, body, key, "", status, headers)
	}
	var namespace catalog.Namespace
	decodeProcessJSON(t, post("/api/v1/namespaces", "local-admin",
		`{"slug":"publication-guards","displayName":"Publication guards"}`, "publication-guards-namespace", "", http.StatusCreated).body, &namespace)
	created := post("/api/v1/publishers", "local-admin",
		fmt.Sprintf(`{"displayName":"Publication guards publisher","domains":[%q]}`, processPublicationDomain), "publication-guards-publisher", "", http.StatusCreated)
	var publisher catalog.Publisher
	decodeProcessJSON(t, created.body, &publisher)
	publisherPath := "/api/v1/publishers/" + publisher.ID
	domainPath := publisherPath + "/publication-domains/" + processPublicationDomain
	approved := post(domainPath+":approve", "local-admin", `{"reason":"Approve the owned publication fixture domain"}`, "publication-guards-approve-domain",
		created.headers.Get("ETag"), http.StatusOK)
	decodeProcessJSON(t, approved.body, &publisher)
	if namespace.ID == "" || publisher.ID == "" || !slices.Equal(publisher.ApprovedPublicationDomains, []string{processPublicationDomain}) {
		t.Fatal("publication guard fixture has no approved authoring authority")
	}

	build := func(host, key string) publication.Snapshot {
		t.Helper()
		response := post(promotePath, "local-publisher", fmt.Sprintf(`{"host":%q}`, host), key, "", http.StatusCreated)
		var snapshot publication.Snapshot
		decodeProcessJSON(t, response.body, &snapshot)
		if snapshot.ID == "" || snapshot.Host != host || snapshot.State != publication.SnapshotCandidate || snapshot.ETag == "" {
			t.Fatal("generation returned a different or incomplete candidate")
		}
		return snapshot
	}
	activate := func(snapshot publication.Snapshot, key string, status int) settingsExchange {
		t.Helper()
		return post(promotePath+"/"+snapshot.ID+":activate", "local-publisher",
			fmt.Sprintf(`{"host":%q,"reason":"Activate the owned candidate"}`, snapshot.Host), key, snapshot.ETag, status)
	}
	documents := func(host string, status int) [2]settingsExchange {
		t.Helper()
		var result [2]settingsExchange
		for i, path := range [2]string{"/.well-known/ard.json", "/.well-known/ai-catalog.json"} {
			result[i] = processExchange(ctx, t, cfg.HTTP.Address, http.MethodGet, path, "", "", "", host, status)
		}
		return result
	}
	assertUnchanged := func(before, after [2]settingsExchange) {
		t.Helper()
		for i, document := range before {
			if document.headers.Get("ETag") == "" || document.headers.Get("ETag") != after[i].headers.Get("ETag") ||
				document.headers.Get("Content-Digest") != after[i].headers.Get("Content-Digest") || !bytes.Equal(document.body, after[i].body) {
				t.Fatal("refused command changed a retained public document or validator")
			}
		}
	}

	first := publishProcessAgent(ctx, t, cfg.HTTP.Address, namespace.ID, publisher.ID, processPublicationDomain, "guard-first")
	active := [2]publication.Snapshot{
		build(hosts[0], "publication-guards-first-a"),
		build(hosts[1], "publication-guards-first-z"),
	}
	for i, snapshot := range active {
		activate(snapshot, fmt.Sprintf("publication-guards-activate-first-%d", i), http.StatusOK)
		for _, document := range documents(hosts[i], http.StatusOK) {
			if !bytes.Contains(document.body, []byte("guard-first")) {
				t.Fatal("baseline snapshot did not serve its eligible release")
			}
		}
	}
	// Exercise eligibility rechecking before the subsequent withdrawal fault.
	before := documents(hosts[0], http.StatusOK)
	stale := build(hosts[0], "publication-guards-stale-candidate")
	second := publishProcessAgent(ctx, t, cfg.HTTP.Address, namespace.ID, publisher.ID, processPublicationDomain, "guard-second")
	response := activate(stale, "publication-guards-refuse-stale", http.StatusUnprocessableEntity)
	var problem httpserver.Problem
	decodeProcessJSON(t, response.body, &problem)
	if problem.Code != catalog.CodePublicationNotReady {
		t.Fatalf("stale candidate rejection = %s", problem.Code)
	}
	assertUnchanged(before, documents(hosts[0], http.StatusOK))
	var state string
	var auditEvents, notifications int
	err := owner.QueryRow(ctx, `SELECT state,
(SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND target_id=$2::text AND action='publication.activated'),
(SELECT count(*) FROM outbox_events WHERE tenant_id=$1 AND subject=$2::text AND event_type='com.open.agentic.catalog.publication.activated.v1')
FROM publication_snapshots WHERE tenant_id=$1 AND id=$2::uuid`, f.tenantID, stale.ID).Scan(&state, &auditEvents, &notifications)
	if err != nil || state != string(publication.SnapshotCandidate) || auditEvents != 0 || notifications != 0 {
		t.Fatalf("refused candidate changed state or activation evidence: state=%s audit=%d outbox=%d err=%v", state, auditEvents, notifications, err)
	}
	fresh := build(hosts[0], "publication-guards-fresh-candidate")
	freshReply := activate(fresh, "publication-guards-activate-fresh", http.StatusOK)
	if freshReply.headers.Get("ETag") != fresh.ETag {
		t.Fatal("fresh activation returned a different validator")
	}
	after := documents(hosts[0], http.StatusOK)
	for i, document := range after {
		if bytes.Equal(document.body, before[i].body) || document.headers.Get("ETag") == before[i].headers.Get("ETag") ||
			!bytes.Contains(document.body, []byte("guard-second")) {
			t.Fatal("fresh activation did not expose the newly eligible release")
		}
	}
	active[0] = fresh

	// Fail only after the active document on the first host has been retired.
	beforeDocuments := [2][2]settingsExchange{documents(hosts[0], http.StatusOK), documents(hosts[1], http.StatusOK)}
	type effects struct{ revocations, withdrawals, revokeEvents, withdrawEvents int }
	readEffects := func() effects {
		t.Helper()
		var got effects
		err := owner.QueryRow(ctx, `SELECT
(SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND target_id=$2 AND action='publisher.publication_domain_revoked'),
(SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND target_id IN ($3,$4) AND action='publication.unpublished'),
(SELECT count(*) FROM outbox_events WHERE tenant_id=$1 AND subject=$2 AND event_type='com.open.agentic.catalog.publisher.publication.domain.revoked.v1'),
(SELECT count(*) FROM outbox_events WHERE tenant_id=$1 AND subject IN ($3,$4) AND event_type='com.open.agentic.catalog.publication.unpublished.v1')`,
			f.tenantID, publisher.ID, active[0].ID, active[1].ID).Scan(&got.revocations, &got.withdrawals, &got.revokeEvents, &got.withdrawEvents)
		if err != nil {
			t.Fatal("read retained publication evidence counts", err)
		}
		return got
	}
	beforeEffects := readEffects()
	if _, err := owner.Exec(ctx, `CREATE FUNCTION fail_guard_host_withdrawal() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF OLD.host='z.publication-guards.example.test' AND OLD.state='active' AND NEW.state='retired'
     AND NOT EXISTS (
       SELECT 1 FROM publication_snapshots
       WHERE tenant_id=OLD.tenant_id AND host='a.publication-guards.example.test' AND state='active'
     ) THEN
    RAISE EXCEPTION 'owned later-host withdrawal failure';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER fail_guard_host_withdrawal BEFORE UPDATE ON publication_snapshots
FOR EACH ROW EXECUTE FUNCTION fail_guard_host_withdrawal()`); err != nil {
		t.Fatal("install fault in the owned PostgreSQL fixture", err)
	}
	revoke := func(key string, status int) settingsExchange {
		return post(domainPath+":revoke", "local-admin", `{"reason":"Withdraw authority for the owned publisher domain"}`,
			key, approved.headers.Get("ETag"), status)
	}
	refused := revoke("publication-guards-failed-revocation", http.StatusServiceUnavailable)
	var withdrawalProblem httpserver.Problem
	decodeProcessJSON(t, refused.body, &withdrawalProblem)
	if withdrawalProblem.Code != catalog.CodeDependencyUnavailable || bytes.Contains(refused.body, []byte("owned later-host withdrawal failure")) {
		t.Fatal("later-host fault did not return a safe dependency refusal")
	}
	retained := processExchange(ctx, t, cfg.HTTP.Address, http.MethodGet, publisherPath, "local-admin", "", "", "", http.StatusOK)
	if retained.headers.Get("ETag") != approved.headers.Get("ETag") || !bytes.Equal(retained.body, approved.body) ||
		readEffects() != beforeEffects {
		t.Fatal("failed withdrawal retained publisher changes or transition evidence")
	}
	for i, host := range hosts {
		assertUnchanged(beforeDocuments[i], documents(host, http.StatusOK))
	}
	replay := revoke("publication-guards-failed-revocation", http.StatusServiceUnavailable)
	if replay.headers.Get("Idempotency-Replayed") != "true" || !bytes.Equal(replay.body, refused.body) || readEffects() != beforeEffects {
		t.Fatal("failed revocation did not replay without retained effects")
	}

	if _, err := owner.Exec(ctx, "DROP TRIGGER fail_guard_host_withdrawal ON publication_snapshots; DROP FUNCTION fail_guard_host_withdrawal()"); err != nil {
		t.Fatal("remove the owned later-host fault", err)
	}
	success := revoke("publication-guards-revoke-recovery", http.StatusOK)
	var revoked catalog.PublicationDomainRevocation
	decodeProcessJSON(t, success.body, &revoked)
	expectedIDs := []string{first.ID, second.ID}
	slices.Sort(expectedIDs)
	if !slices.Equal(revoked.AffectedReleaseIDs, expectedIDs) || !slices.Equal(revoked.WithdrawnHosts, hosts[:]) ||
		len(revoked.Publisher.ApprovedPublicationDomains) != 0 || revoked.Publisher.Revision != publisher.Revision+1 {
		t.Fatalf("successful revocation did not retain the exact impact: %+v", revoked)
	}
	for _, host := range hosts {
		documents(host, http.StatusNotFound)
	}
	want := effects{beforeEffects.revocations + 1, beforeEffects.withdrawals + 2, beforeEffects.revokeEvents + 1, beforeEffects.withdrawEvents + 2}
	if got := readEffects(); got != want {
		t.Fatalf("success retained the wrong withdrawal evidence: got %+v, want %+v", got, want)
	}
}

func publishProcessAgent(ctx context.Context, t *testing.T, address, namespace, publisher, domain, name string) catalog.ListingRelease {
	t.Helper()
	post := func(path, token, key, body, tag string, status int) settingsExchange {
		t.Helper()
		headers := map[string]string{}
		if tag != "" {
			headers["If-Match"] = tag
		}
		return processExchange(ctx, t, address, http.MethodPost, path, token, body, name+"-"+key, "", status, headers)
	}
	var resource catalog.Resource
	decodeProcessJSON(t, post("/api/v1/resources", "local-contributor", "resource", fmt.Sprintf(
		`{"namespaceId":%q,"canonicalIdentifier":%q,"kind":"agent"}`, namespace, "urn:air:"+domain+":agents:"+name),
		"", http.StatusCreated).body, &resource)
	var version struct{ Revision catalog.VersionRevision }
	decodeProcessJSON(t, post("/api/v1/resources/"+resource.ID+"/versions", "local-contributor", "version", fmt.Sprintf(
		`{"version":"1.0.0","representations":[{"role":"primary","mediaType":"application/a2a-agent-card+json","data":{
  "name":%q,"description":"An owned publication fixture","version":"1.0.0",
  "supportedInterfaces":[{"url":"https://agents.example.test/fixture","protocolBinding":"JSONRPC","protocolVersion":"1.0"}],
  "capabilities":{},"defaultInputModes":["text/plain"],"defaultOutputModes":["text/plain"],
  "skills":[{"id":"fixture","name":"Fixture","description":"Exercises publication eligibility","tags":["fixture"]}]
}}]}`, name),
		"", http.StatusCreated).body, &version)
	var listing catalog.CatalogListing
	response := post("/api/v1/catalog-listings", "local-contributor", "listing",
		fmt.Sprintf(`{"namespaceId":%q,"resourceId":%q}`, namespace, resource.ID), "", http.StatusCreated)
	decodeProcessJSON(t, response.body, &listing)
	path := "/api/v1/catalog-listings/" + listing.ID
	revision := post(path+"/revisions", "local-contributor", "revision", fmt.Sprintf(
		`{"versionRevisionId":%q,"publisherId":%q,"displayName":%q,"description":"Owned publication guard fixture","visibility":"public","license":"Apache-2.0","representativeQueries":[%q,%q]}`,
		version.Revision.ID, publisher, name, "Find the "+name+" agent", "Use "+name+" for publication checks"), response.headers.Get("ETag"), http.StatusCreated)
	var submission catalog.ReviewSubmission
	submitted := post(path+"/submissions", "local-contributor", "submit", "{}", "", http.StatusCreated)
	decodeProcessJSON(t, submitted.body, &submission)
	post("/api/v1/review-submissions/"+submission.ID+":approve", "local-reviewer", "review",
		`{"reason":"Review the owned publication guard fixture"}`, submitted.headers.Get("ETag"), http.StatusOK)
	var published struct{ Release catalog.ListingRelease }
	decodeProcessJSON(t, post(path+":publish", "local-publisher", "publish", fmt.Sprintf(`{"submissionId":%q}`, submission.ID),
		revision.headers.Get("ETag"), http.StatusCreated).body, &published)
	if published.Release.ID == "" || published.Release.ListingID != listing.ID {
		t.Fatal("governed release did not bind the authored listing")
	}
	return published.Release
}
