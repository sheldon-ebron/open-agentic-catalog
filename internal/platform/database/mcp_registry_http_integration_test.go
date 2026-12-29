//go:build integration

package database

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/httpserver"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

type registryFixtureAuth struct{ identities *PostgresIdentityStore }

func (a registryFixtureAuth) Authenticate(ctx context.Context, token string) (identity.Actor, error) {
	principal := identity.Principal{TenantID: housekeepingTenantA, Issuer: "https://identity.performance.example", Subject: "search-author", Claims: map[string]string{"scope:catalog.read": "true"}}
	switch token {
	case "author":
		principal.Claims["scope:catalog.publish"] = "true"
	case "read-only":
	case "reviewer":
		principal.Subject = "search-reviewer"
		principal.Claims["scope:catalog.publish"] = "true"
	default:
		return identity.Actor{}, identity.E(identity.CodeUnauthenticated, "fixture identity not found")
	}
	return a.identities.ResolvePrincipal(ctx, principal)
}

type registryNoFetch struct{}

func (registryNoFetch) PolicyDigest() string { return audit.DigestBytes([]byte("registry-fixture")) }
func (registryNoFetch) Fetch(context.Context, fetcher.Request) (fetcher.Result, error) {
	return fetcher.Result{}, catalog.E(catalog.CodeInternal, "Registry fixture cannot fetch external content")
}

func newRegistryHTTPFixture(t *testing.T, f *mcpToolFixture, manager *publication.RegistryManager, host string) *httptest.Server {
	t.Helper()
	const domain = "catalog.example.com"
	key := []byte("registry-http-test-key-32-length")
	clk := clock.Real{}
	ids := id.Generator{}
	identityStore, err := NewPostgresIdentityStore(f.repo)
	if err != nil {
		t.Fatal(err)
	}
	identities, err := identity.NewService(identity.ServiceOptions{Store: identityStore, Clock: clk, IDs: ids, CursorKey: key})
	if err != nil {
		t.Fatal(err)
	}
	federationManager, err := federation.NewManager(federation.NewMemoryStore(), registryNoFetch{}, clk, ids)
	if err != nil {
		t.Fatal(err)
	}
	jobStore, err := NewPostgresJobStore(f.repo)
	if err != nil {
		t.Fatal(err)
	}
	jobService, err := jobs.NewService(jobStore, clk, ids)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewPostgresIdempotencyStore(f.repo)
	if err != nil {
		t.Fatal(err)
	}
	bundles, err := publication.NewManager(publication.Options{Records: f.service, Store: publication.NewMemoryStore(), Clock: clk, IDs: ids, BaseURL: "https://" + host, PublisherDomain: domain, Host: host, Audience: publication.AudienceAnonymous, ARDProfile: "test-ard", AICatalogProfile: "test-ai", CursorKey: key})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := httpserver.New(httpserver.Dependencies{Catalog: f.service, Identity: identities, Federation: federationManager, Jobs: jobService, Authenticator: registryFixtureAuth{identityStore}, AtomicIdempotency: store, Logger: slog.New(slog.DiscardHandler), EnforceOAuthScopes: true, DiscoveryHosts: []httpserver.DiscoveryHost{{Host: host, TenantID: housekeepingTenantA, Mode: httpserver.DiscoveryAnonymous, PublisherDomain: domain, Publication: bundles, Registry: manager}}, MaxBodyBytes: 1 << 20, RequestTimeout: 5 * time.Second, CursorKey: key})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(handler.Handler())
	t.Cleanup(server.Close)
	return server
}

func registryHTTPRequests(ctx context.Context, t *testing.T, server *httptest.Server) func(method, host, path, token, body string, headers map[string]string) (int, http.Header, string) {
	t.Helper()
	return func(method, requestHost, path, token, body string, headers map[string]string) (int, http.Header, string) {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, method, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Host = requestHost
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		resp, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := resp.Body.Close(); err != nil {
				t.Error(err)
			}
		}()
		out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, resp.Header, string(out)
	}
}

func qualifyRegistryHTTPRemoval(ctx context.Context, t *testing.T, server *httptest.Server, host string, input publication.RegistrySelection, active bool, definition string) {
	t.Helper()
	request := registryHTTPRequests(ctx, t, server)
	const list = "/v0.1/servers"
	const latest = "/v0.1/servers/com.example%2Fdocs-index/versions/latest"
	const exact = "/v0.1/servers/com.example%2Fdocs-index/versions/2.4.0%2Bbuild.7"
	if active {
		for _, path := range []string{latest, exact} {
			status, headers, body := request(http.MethodGet, host, path, "", "", nil)
			if status != 200 || body != `{"server":`+definition+`,"_meta":{}}` || headers.Get("Access-Control-Allow-Origin") != "*" || headers.Get("Cache-Control") != "no-store" {
				t.Fatalf("read exact Registry HTTP %d %v %s", status, headers, body)
			}
		}
		status, _, body := request(http.MethodGet, host, list+"?limit=50&version=latest&search=DOCS", "", "", nil)
		if status != 200 || body != `{"servers":[{"server":`+definition+`,"_meta":{}}],"metadata":{"count":1}}` {
			t.Fatalf("list active Registry HTTP %d %s", status, body)
		}
		for _, path := range []string{"/v0.1/servers/com.example%2Fdocs-index/versions/1.9.0", "/v0.1/servers/com.example%2Fdocs-private/versions/latest"} {
			if status, _, body := request(http.MethodGet, host, path, "", "", nil); status != 404 || !strings.Contains(body, "Server not found") {
				t.Fatalf("Registry exposed an absent definition: %d %s", status, body)
			}
		}
		if status, _, _ := request(http.MethodGet, "other.example.test", exact, "", "", nil); status != 404 {
			t.Fatalf("wrong-host HTTP status %d", status)
		}
	}
	path := "/api/v1/publication/registry/selections/" + input.ListingID + "?host=" + host
	preview := path + "&releaseId=" + input.ReleaseID + "&representationId=" + input.RepresentationID
	if status, _, body := request(http.MethodGet, host, preview, "reviewer", "", nil); status != 403 {
		t.Fatalf("reviewer Registry preview %d %s", status, body)
	}
	if status, headers, body := request(http.MethodGet, host, preview, "read-only", "", nil); status != 200 || headers.Get("ETag") != `"rev-1"` {
		t.Fatalf("administrator Registry preview %d %v %s", status, headers, body)
	}
	encoded, err := json.Marshal(map[string]any{"releaseId": input.ReleaseID, "representationId": input.RepresentationID, "digest": input.Digest, "selected": false})
	if err != nil {
		t.Fatal(err)
	}
	commandHeaders := map[string]string{"Idempotency-Key": "remove-exact-registry-selection", "Content-Type": "application/json", "If-Match": `"rev-1"`}
	if status, headers, body := request(http.MethodPost, host, path, "read-only", string(encoded), commandHeaders); status != 403 || !strings.Contains(headers.Get("WWW-Authenticate"), "catalog.publish") {
		t.Fatalf("OAuth Registry ceiling %d %v %s", status, headers, body)
	}
	status, headers, body := request(http.MethodPost, host, path, "author", string(encoded), commandHeaders)
	var removed publication.RegistrySelection
	if status != 200 || json.Unmarshal([]byte(body), &removed) != nil || removed.Selected || removed.Revision != 2 || removed.Digest != input.Digest || headers.Get("ETag") != `"rev-2"` {
		t.Fatalf("remove Registry selection %d %v %s", status, headers, body)
	}
	status, headers, replay := request(http.MethodPost, host, path, "author", string(encoded), commandHeaders)
	if status != 200 || replay != body || headers.Get("Idempotency-Replayed") != "true" {
		t.Fatalf("replay Registry removal %d %v %s", status, headers, replay)
	}
	if active {
		status, headers, body := request(http.MethodGet, host, exact, "", "", map[string]string{"If-None-Match": `"old"`})
		if status != 404 || headers.Get("Cache-Control") != "no-store" || !strings.Contains(body, "Server not found") {
			t.Fatalf("withdrawn Registry read %d %v %s", status, headers, body)
		}
	}
}
