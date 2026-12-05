//go:build functional

package httpserver

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
)

type healthCredentialResolver func(context.Context, fetcher.CredentialRequest) (fetcher.ResolvedCredential, error)

func (r healthCredentialResolver) Resolve(ctx context.Context, request fetcher.CredentialRequest) (fetcher.ResolvedCredential, error) {
	return r(ctx, request)
}

func TestHTTPSourceHealthOwnedHTTPS(t *testing.T) {
	const tenant = "00000000-0000-7000-8000-000000000001"
	const foreign = "00000000-0000-7000-8000-000000000002"
	const endpointPath = "/exact/peer?selection=fixture"
	var contacts, resolutions, mode, revision atomic.Int64
	mode.Store(200)
	revision.Store(1)
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contacts.Add(1)
		if r.Method != http.MethodGet || r.URL.RequestURI() != endpointPath {
			t.Errorf("unexpected health target %s %s", r.Method, r.URL.RequestURI())
		}
		if got := r.Header.Get("Authorization"); got != fmt.Sprintf("Bearer fixture-credential-%d", revision.Load()) {
			t.Error("health did not use the current origin-bound credential")
		}
		for _, name := range []string{"If-None-Match", "If-Modified-Since", "If-Match", "Idempotency-Key", "X-Request-ID", "Traceparent", "Cookie"} {
			if r.Header.Get(name) != "" {
				t.Errorf("forwarded inbound %s", name)
			}
		}
		w.Header().Set("X-Private-Fixture", "private-peer-header")
		switch status := int(mode.Load()); status {
		case 0:
			<-r.Context().Done()
		case http.StatusOK:
			// These headers alone must establish reachability. The body exceeds
			// the fetch policy, and the handler waits for the connection to close.
			w.Header().Set("Content-Length", "65536")
			w.WriteHeader(status)
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		case http.StatusFound:
			w.Header().Set("Location", "/%bad%location")
			w.WriteHeader(status)
		case http.StatusTemporaryRedirect:
			w.Header().Set("Location", "/redirect-target")
			w.WriteHeader(status)
		default:
			w.WriteHeader(status)
			_, _ = w.Write([]byte("private peer body"))
		}
	}))
	t.Cleanup(peer.Close)
	origin, err := fetcher.NormalizeOrigin(peer.URL, false)
	if err != nil {
		t.Fatal(err)
	}
	resolver := healthCredentialResolver(func(_ context.Context, request fetcher.CredentialRequest) (fetcher.ResolvedCredential, error) {
		resolutions.Add(1)
		if request != (fetcher.CredentialRequest{TenantID: tenant, Origin: origin, Binding: "health-fixture"}) {
			t.Errorf("credential binding admission = %+v", request)
		}
		current := revision.Load()
		if current == 0 {
			return fetcher.ResolvedCredential{}, errors.New("private resolver failure")
		}
		return fetcher.ResolvedCredential{Origin: origin, Revision: fmt.Sprint(current), Headers: map[string]string{"Authorization": fmt.Sprintf("Bearer fixture-credential-%d", current)}}, nil
	})
	policyDigest := "sha256:" + strings.Repeat("d", 64)
	router, err := fetcher.NewRouter(fetcher.RoutingPolicy{
		ID: "health-fixture", Revision: 1, Digest: policyDigest, Public: fetcher.PublicRoute{Mode: fetcher.PublicDisabled},
		Timeout: 250 * time.Millisecond, MaxResponseBytes: 1024, MaxRedirects: 2,
		PrivateRoutes: []fetcher.PrivateRoute{{Name: "health-fixture", Origins: []string{origin}, AddressPrefixes: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
			AssignedTenantIDs: []string{tenant}, TrustBundlePEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: peer.Certificate().Raw}), AllowTestAddresses: true}},
	}, resolver)
	if err != nil {
		t.Fatal(err)
	}
	store := federation.NewMemoryStore()
	source := federation.Source{ID: "00000000-0000-7000-8000-000000000011", TenantID: tenant, Endpoint: peer.URL + endpointPath,
		Revision: 4, Status: federation.SourcePaused, RetrievalMode: federation.RetrievalLive, NetworkProfile: "health-fixture", CredentialBinding: "health-fixture", CredentialRevision: "original", PolicyDigest: policyDigest}
	removed := source
	removed.ID, removed.Endpoint, removed.Status = "00000000-0000-7000-8000-000000000012", peer.URL+"/removed", federation.SourceRemoved
	stale := source
	stale.ID, stale.Endpoint, stale.PolicyDigest = "00000000-0000-7000-8000-000000000013", peer.URL+"/stale", "sha256:"+strings.Repeat("e", 64)
	denied := source
	denied.ID, denied.Endpoint, denied.NetworkProfile = "00000000-0000-7000-8000-000000000014", peer.URL+"/denied", ""
	for _, value := range []federation.Source{source, removed, stale, denied} {
		if _, err := store.CreateSource(t.Context(), value); err != nil {
			t.Fatal(err)
		}
	}
	server := newConfiguredHTTPServer(t, func(d *Dependencies) {
		serviceClock := clock.NewFake(d.Now())
		d.RequestTimeout = 4 * time.Second
		d.EnforceOAuthScopes = true
		d.CORSOrigins = []string{"https://console.example"}
		authenticator, identityService := newTestIdentity(t, serviceClock, map[string]config.DevelopmentUser{
			"admin":     {Subject: "admin", TenantID: tenant, Roles: []identity.Role{identity.RoleTenantAdmin}},
			"inspector": {Subject: "inspector", TenantID: tenant, Roles: []identity.Role{identity.RoleSourceAdmin}},
			"metadata":  {Subject: "metadata", TenantID: tenant},
			"foreign":   {Subject: "foreign", TenantID: foreign, Roles: []identity.Role{identity.RoleSourceAdmin}},
		})
		d.Identity = identityService
		d.Authenticator = discoveryAdmissionAuthenticator(func(ctx context.Context, token string) (identity.Actor, error) {
			name, scope, _ := strings.Cut(token, "/")
			actor, err := authenticator.Authenticate(ctx, name)
			actor.Claims = map[string]string{"scope:" + scope: "true"}
			return actor, err
		})
		manager, err := federation.NewManager(store, router, serviceClock, id.Generator{})
		if err != nil {
			t.Fatal(err)
		}
		d.Federation = manager
	})
	t.Cleanup(server.Close)
	configureSourceMetadataReader(t, server.URL)

	const inspector = "inspector/sources.manage"
	detailPath := "/api/v1/federation/sources/" + source.ID
	path := detailPath + "/health"
	before := requestJSON(t, server.URL, http.MethodGet, detailPath, "metadata/sources.read", "", "", nil)
	requireStatus(t, before, http.StatusOK)
	for _, test := range []struct {
		name, token, path string
		body              any
		status            int
		code              catalog.ErrorCode
	}{
		{"unauthenticated", "", path, nil, 401, catalog.CodeUnauthenticated},
		{"oauth read only", "inspector/sources.read", path, nil, 403, catalog.CodeForbidden},
		{"source metadata only", "metadata/sources.manage", path, nil, 403, catalog.CodeForbidden},
		{"foreign", "foreign/sources.manage", path, nil, 404, catalog.CodeNotFound},
		{"removed", inspector, "/api/v1/federation/sources/" + removed.ID + "/health", nil, 404, catalog.CodeNotFound},
		{"unknown", inspector, "/api/v1/federation/sources/00000000-0000-7000-8000-000000000015/health", nil, 404, catalog.CodeNotFound},
		{"invalid ID", inspector, "/api/v1/federation/sources/not-a-uuid/health", nil, 400, catalog.CodeInvalidArgument},
		{"query", inspector, path + "?endpoint=ignored", nil, 400, catalog.CodeInvalidArgument},
		{"body", inspector, path, map[string]any{}, 400, catalog.CodeInvalidArgument},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := requestJSON(t, server.URL, http.MethodGet, test.path, test.token, "", "", test.body)
			requireControlProblem(t, got, test.status, test.code)
			if test.status == 404 && !strings.Contains(string(got.body), `"detail":"federation source was not found"`) {
				t.Fatalf("source visibility problem changed: %s", got.body)
			}
		})
	}
	head := requestJSON(t, server.URL, http.MethodHead, path, inspector, "", "", nil)
	requireStatus(t, head, http.StatusMethodNotAllowed)
	if head.header.Get("Allow") != "GET" || len(head.body) != 0 {
		t.Fatalf("HEAD=%+v", head)
	}
	for _, token := range []string{"inspector/sources.read", "metadata/sources.manage"} {
		requireStatus(t, requestJSON(t, server.URL, http.MethodHead, path, token, "", "", nil), http.StatusForbidden)
	}
	preflight, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, server.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	preflight.Header.Set("Origin", "https://console.example")
	preflight.Header.Set("Access-Control-Request-Method", "GET")
	response, err := server.Client().Do(preflight)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent || contacts.Load() != 0 || resolutions.Load() != 0 {
		t.Fatalf("refusal caused upstream work: preflight=%d contacts=%d resolutions=%d", response.StatusCode, contacts.Load(), resolutions.Load())
	}
	check := func(sourceID, state, reason string, upstreamStatus int) {
		t.Helper()
		got := requestJSON(t, server.URL, http.MethodGet, "/api/v1/federation/sources/"+sourceID+"/health", inspector, "ignored-local-key", `"rev-99"`, nil)
		requireStatus(t, got, http.StatusOK)
		requireControlSchema(t, "FederationSourceHealth", got.body)
		var result federation.SourceHealth
		decodeResult(t, got, &result)
		if result.SourceID != sourceID || result.SourceRevision != 4 || result.SourceStatus != federation.SourcePaused || result.State != state || result.ReasonCode != reason || result.HTTPStatus != upstreamStatus || result.Reachable != (upstreamStatus != 0) || result.CheckedAt.IsZero() || result.CheckedAt.Location() != time.UTC || result.LatencyMS < 0 {
			t.Fatalf("health result = %+v", result)
		}
		if containsJSONKey(got.body, "httpStatus") != (upstreamStatus != 0) || containsJSONKey(got.body, "reasonCode") != (reason != "") || got.header.Get("ETag") != "" || got.header.Get("X-Request-ID") == "" || got.header.Get("Cache-Control") != "no-store" || got.header.Get("X-Private-Fixture") != "" || strings.Contains(string(got.body), "private") {
			t.Fatalf("health disclosed unexpected fields: %s", got.body)
		}
	}
	check(stale.ID, "failed", "policy_changed", 0)
	check(denied.ID, "failed", "policy_denied", 0)
	if resolutions.Load() != 0 || contacts.Load() != 0 {
		t.Fatal("local policy outcomes started credential resolution or egress")
	}
	check(source.ID, "healthy", "", 200)
	revision.Store(2)
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect, 401, 403, 405, 503, 0} {
		mode.Store(int64(status))
		switch status {
		case 0:
			check(source.ID, "failed", "timeout", 0)
		case 401, 403:
			check(source.ID, "degraded", "auth_failed", status)
		default:
			check(source.ID, "degraded", "http_error", status)
		}
	}
	revision.Store(0)
	check(source.ID, "failed", "credential_unavailable", 0)
	if contacts.Load() != 8 || resolutions.Load() != 9 {
		t.Fatalf("unexpected probe counts: contacts=%d resolutions=%d", contacts.Load(), resolutions.Load())
	}
	grants := requestJSON(t, server.URL, http.MethodGet, "/api/v1/role-assignments", "admin/tenant.admin", "", "", nil)
	requireStatus(t, grants, 200)
	var assignments cursorPage[identity.RoleAssignment]
	decodeResult(t, grants, &assignments)
	revoked := false
	for _, assignment := range assignments.Items {
		if assignment.Subject == "inspector" && assignment.Role == identity.RoleSourceAdmin {
			requireStatus(t, requestJSON(t, server.URL, http.MethodPost, "/api/v1/role-assignments/"+assignment.ID+":revoke", "admin/tenant.admin", "health-revoke", fmt.Sprintf(`"rev-%d"`, assignment.Revision), map[string]string{"reason": "Revoke fixture inspection authority"}), 200)
			revoked = true
		}
	}
	if !revoked {
		t.Fatal("inspection grant was not found")
	}
	requireControlProblem(t, requestJSON(t, server.URL, http.MethodGet, path, inspector, "", "", nil), 403, catalog.CodeForbidden)
	after := requestJSON(t, server.URL, http.MethodGet, detailPath, "metadata/sources.read", "", "", nil)
	requireStatus(t, after, http.StatusOK)
	if contacts.Load() != 8 || resolutions.Load() != 9 || before.header.Get("ETag") != after.header.Get("ETag") || string(before.body) != string(after.body) {
		t.Fatal("revoked probe contacted the peer or a probe changed retained source configuration")
	}
}

func configureSourceMetadataReader(t *testing.T, origin string) {
	t.Helper()
	const admin = "admin/tenant.admin"
	role := requestJSON(t, origin, http.MethodPost, "/api/v1/access/roles", admin, "health-read-role", "", map[string]any{"name": "Health metadata only", "permissions": []string{"source.read"}, "reason": "Test health admission"})
	requireStatus(t, role, 201)
	var definition identity.RoleDefinition
	decodeResult(t, role, &definition)
	members := requestJSON(t, origin, http.MethodGet, "/api/v1/memberships", admin, "", "", nil)
	requireStatus(t, members, 200)
	var page cursorPage[identity.Membership]
	decodeResult(t, members, &page)
	for _, member := range page.Items {
		if member.Subject == "metadata" {
			grant := requestJSON(t, origin, http.MethodPost, "/api/v1/access/assignments", admin, "health-read-grant", "", map[string]string{"roleDefinitionId": definition.ID, "membershipId": member.ID, "reason": "Grant metadata only"})
			requireStatus(t, grant, 201)
			return
		}
	}
	t.Fatal("metadata reader fixture membership missing")
}
