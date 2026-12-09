//go:build integration

package functional_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/database"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

const (
	opaquePublicHost  = "opaque-public.example.test"
	opaquePrivateHost = "opaque-private.example.test"
	opaqueAdmin       = "opaque-fixture-admin"
	opaqueMember      = "opaque-fixture-member"
	opaqueOrg         = "fixture-org"
	opaqueOtherOrg    = "fixture-other-org"
)

type opaqueProcess struct {
	t       *testing.T
	fixture processFixture
	address string
	owner   *pgx.Conn
}

func qualifyProcessIntrospection(ctx context.Context, t *testing.T, f processFixture, owner *pgx.Conn, cfg config.Config, apiDSN, workerDSN string) {
	t.Helper()
	f.t = t
	cfg.HTTP.Address = processAddress(ctx, t)
	cfg.HTTP.PublicBaseURL = "http://" + cfg.HTTP.Address
	cfg.Discovery.Hosts = append(slices.Clone(cfg.Discovery.Hosts),
		config.DiscoveryHost{Host: opaquePrivateHost, TenantID: f.tenantID, PublisherDomain: opaquePrivateHost, Mode: "authenticated"},
		config.DiscoveryHost{Host: opaquePublicHost, TenantID: f.tenantID, PublisherDomain: opaquePublicHost, Mode: "anonymous", MCPEnabled: true},
	)
	namespace, identifiers := prepareProcessAuthPublications(ctx, t, f, cfg, apiDSN, "opaque", opaquePrivateHost, opaquePublicHost)
	jwtIssuer := newScopeIssuer(t)
	provider := startOpaqueIssuer(t, jwtIssuer.url)
	secretFile := filepath.Join(t.TempDir(), "api-client-secret")
	cfg.Auth = config.Auth{
		Mode: "introspection", Issuer: jwtIssuer.url, Audience: opaqueAudience, TenancyMode: "shared", OrganizationClaim: opaqueOrganization,
		TrustBundleFile: provider.trustFile, EnforceScopes: true,
		Introspection: &config.Introspection{Endpoint: provider.server.URL + "/oauth/introspect", ClientID: opaqueVerifierClient, ClientSecretFile: secretFile},
	}
	p := opaqueProcess{t: t, fixture: f, address: cfg.HTTP.Address, owner: owner}
	configuration := f.configuration("opaque-introspection", cfg)
	// Non-API roles can use the general profile even when the API's secret is absent.
	f.run(ctx, f.command(ctx, "catalogctl", f.ownerDSN, "config", "validate", "--config", configuration, "--role", "migration"), 0)
	stopWorker := f.start(ctx, "worker", workerDSN, configuration, cfg.Worker.OperationsAddress)
	stopWorker()
	if provider.requests.Load() != 0 {
		t.Fatal("an unused verifier contacted the issuer")
	}
	f.run(ctx, f.command(ctx, "catalogd", apiDSN, "api", "--config", configuration), 1,
		"auth.introspection.clientSecretFile could not be opened")
	writeOpaqueSecret(t, secretFile, provider.initialSecret)
	var diagnostic struct {
		Configuration config.Report `json:"configuration"`
	}
	raw := f.run(ctx, f.command(ctx, "catalogctl", apiDSN, "config", "validate", "--config", configuration, "--role", "api"), 0)
	decodeProcessJSON(t, raw, &diagnostic)
	if diagnostic.Configuration.Auth.Mode != "introspection" || !diagnostic.Configuration.Auth.IntrospectionConfigured ||
		bytes.Contains(raw, []byte(provider.initialSecret)) || bytes.Contains(raw, []byte(secretFile)) {
		t.Fatal("introspection configuration diagnostics are incomplete or expose credentials")
	}
	otherTenant := "00000000-0000-7000-8000-000000000002"
	p.provision(ctx, configuration, jwtIssuer.url, f.tenantID, opaqueOrg, opaqueAdmin)
	p.provision(ctx, configuration, jwtIssuer.url, otherTenant, opaqueOtherOrg, opaqueAdmin)
	stop := f.start(ctx, "api", apiDSN, configuration, p.address)
	defer func() { stop() }()
	if provider.requests.Load() != 0 || jwtIssuer.metadataReads.Load() != 0 {
		t.Fatal("API startup verified an opaque token or performed OIDC discovery")
	}

	grant := func(subject, org, scope string) opaqueGrant {
		now := time.Now().UTC()
		return opaqueGrant{issuer: jwtIssuer.url, subject: subject, audience: opaqueAudience, organization: org, scope: scope,
			issued: now, expiry: now.Add(5 * time.Minute)}
	}
	issue := func(subject, org, scope string) opaqueTokenPair {
		t.Helper()
		return provider.exchangeCode(ctx, t, grant(subject, org, scope))
	}
	admin := issue(opaqueAdmin, opaqueOrg, "tenant.admin").Access
	wrongTenant := issue(opaqueAdmin, opaqueOtherOrg, "catalog.read tenant.admin").Access
	member := issue(opaqueMember, opaqueOrg, "catalog.read catalog.write")
	narrow := issue(opaqueMember, opaqueOrg, "catalog.read").Access
	noScope := issue(opaqueMember, opaqueOrg, "").Access
	missingMember := issue("unprovisioned-subject", opaqueOrg, "tenant.admin catalog.read").Access
	validGrant := grant(opaqueMember, opaqueOrg, "catalog.read")
	expiredGrant := validGrant
	expiredGrant.issued, expiredGrant.expiry = expiredGrant.issued.Add(-2*time.Minute), expiredGrant.issued.Add(-time.Minute)
	wrongIssuerGrant := validGrant
	wrongIssuerGrant.issuer = "https://unrelated.example.test"
	wrongAudienceGrant := validGrant
	wrongAudienceGrant.audience = "different-resource"
	for _, invalid := range []opaqueGrant{expiredGrant, wrongIssuerGrant, wrongAudienceGrant} {
		provider.requireStatus(ctx, t, provider.exchangeCode(ctx, t, invalid).Access, false)
	}
	expired := provider.misreport(ctx, t, validGrant, expiredGrant)
	wrongIssuer := provider.misreport(ctx, t, validGrant, wrongIssuerGrant)
	wrongAudience := provider.misreport(ctx, t, validGrant, wrongAudienceGrant)
	if member.Refresh == "" || member.Access == member.Refresh || strings.Contains(member.Access, ".") {
		t.Fatal("the fixture did not issue distinct opaque access and refresh credentials")
	}
	liveRefresh := provider.exchange(ctx, t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {member.Refresh}})
	provider.requireStatus(ctx, t, member.Access, true)
	provider.requireStatus(ctx, t, member.Refresh, false)
	deniedIssuer := provider.oauthRequest(ctx, t, "/oauth/introspect", opaqueIssuingClient, provider.appProof,
		url.Values{"token": {member.Access}, "token_type_hint": {"access_token"}}, http.StatusUnauthorized)
	_ = deniedIssuer.Body.Close()
	assignment := p.grant(ctx, admin, namespace, opaqueMember, "contributor", "owned-opaque-member")
	exchange := func(method, path, token, body, key, host string, status int, headers ...map[string]string) settingsExchange {
		return p.exchange(ctx, method, path, token, body, key, host, status, headers...)
	}
	discoveryGrant := grantProcessScopeRole(t, exchange, admin, assignment.MembershipID, "discovery_reader")
	var self struct {
		MembershipID, TenantID, ActorType string
		Scopes                            []string
	}
	decodeProcessJSON(t, p.read(ctx, "/api/v1/me", member.Access, http.StatusOK).body, &self)
	if self.MembershipID != assignment.MembershipID || self.TenantID != f.tenantID || self.ActorType != "service" ||
		!slices.Equal(self.Scopes, []string{"catalog.read", "catalog.write"}) {
		t.Fatal("introspection replaced Catalog actor authority or used a nonstandard scope claim")
	}
	namespacePath := "/api/v1/namespaces/" + namespace
	p.read(ctx, namespacePath, member.Access, http.StatusOK)
	p.read(ctx, namespacePath, liveRefresh.Access, http.StatusOK)
	for _, refused := range []string{member.Refresh, missingMember, expired, wrongIssuer, wrongAudience, rand.Text()} {
		p.requireFailure(p.read(ctx, "/api/v1/me", refused, http.StatusUnauthorized), "UNAUTHENTICATED", `error="invalid_token"`, false)
	}
	requireScopeChallenge(t, p.read(ctx, namespacePath, noScope, http.StatusForbidden), "catalog.read", "")
	p.read(ctx, "/api/v1/access/roles", member.Access, http.StatusForbidden)
	var otherNamespace catalog.Namespace
	decodeProcessJSON(t, p.exchange(ctx, http.MethodPost, "/api/v1/namespaces", admin,
		`{"slug":"opaque-unassigned","displayName":"Opaque unassigned namespace"}`, "opaque-unassigned-ns", "", http.StatusCreated).body, &otherNamespace)
	p.requireFailure(p.read(ctx, "/api/v1/namespaces/"+otherNamespace.ID, member.Access, http.StatusForbidden), "FORBIDDEN", "", false)
	beforeHeaders := provider.requests.Load()
	p.requireFailure(p.exchange(ctx, http.MethodGet, "/api/v1/me", "", "", "", "", http.StatusUnauthorized,
		map[string]string{"X-Tenant-ID": f.tenantID, "X-User": opaqueAdmin, "X-Introspection-Endpoint": provider.server.URL}), "UNAUTHENTICATED", "Bearer", false)
	if provider.requests.Load() != beforeHeaders {
		t.Fatal("an identity header caused an outbound credential lookup")
	}
	p.verifyCLI(ctx, namespace, identifiers[0], member.Access, noScope)
	p.verifyDiscovery(ctx, provider, identifiers[0], member.Access, wrongTenant, noScope, expired)

	// The verifier consults the current token on every request. Keep the
	// Catalog assignment valid throughout issuer revocation and outage checks.
	revoked := issue(opaqueMember, opaqueOrg, "catalog.read").Access
	p.read(ctx, namespacePath, revoked, http.StatusOK)
	provider.mu.Lock()
	delete(provider.access, revoked)
	provider.mu.Unlock()
	p.requireFailure(p.read(ctx, namespacePath, revoked, http.StatusUnauthorized), "UNAUTHENTICATED", `error="invalid_token"`, false)
	p.read(ctx, namespacePath, member.Access, http.StatusOK)
	provider.outage.Store(true)
	before := provider.requests.Load()
	p.read(ctx, "/readyz", "", http.StatusOK)
	if provider.requests.Load() != before {
		t.Fatal("readiness depends on the issuer")
	}
	p.requireFailure(p.read(ctx, namespacePath, member.Access, http.StatusServiceUnavailable), "DEPENDENCY_UNAVAILABLE", "", false)
	p.requireFailure(p.exchange(ctx, http.MethodGet, "/.well-known/ard.json", member.Access, "", "", opaquePrivateHost, http.StatusServiceUnavailable), "DEPENDENCY_UNAVAILABLE", "", true)
	provider.outage.Store(false)
	p.read(ctx, namespacePath, member.Access, http.StatusOK)

	rotatedSecret := rand.Text()
	provider.mu.Lock()
	provider.secret = rotatedSecret
	provider.mu.Unlock()
	writeOpaqueSecret(t, secretFile, rotatedSecret)
	p.requireFailure(p.read(ctx, namespacePath, member.Access, http.StatusServiceUnavailable), "DEPENDENCY_UNAVAILABLE", "", false)
	stop()
	stop = f.start(ctx, "api", apiDSN, configuration, p.address)
	p.read(ctx, namespacePath, member.Access, http.StatusOK)

	const canonical = "urn:air:opaque-publisher.example.test:agents:replay-draft"
	const key = "opaque-qualification-command"
	command := fmt.Sprintf(`{"namespaceId":%q,"kind":"agent","canonicalIdentifier":%q}`, namespace, canonical)
	create := func(token string, want int) settingsExchange {
		t.Helper()
		return p.exchange(ctx, http.MethodPost, "/api/v1/resources", token, command, key, "", want)
	}
	record := p.verifyCommandVerification(ctx, provider, member.Access, canonical, key, func(status int) settingsExchange {
		return create(member.Access, status)
	})
	refused := create(narrow, http.StatusForbidden)
	requireScopeChallenge(t, refused, "catalog.write", "")
	requireScopeReplayRefusal(t, refused, record.ID)
	p.verifyCurrentTokenScopes(ctx, provider, member.Access, namespacePath, record.ID, func(status int) settingsExchange {
		return create(member.Access, status)
	})

	stop()
	oidcConfig := cfg
	oidcConfig.Auth.Mode, oidcConfig.Auth.Introspection, oidcConfig.Auth.TrustBundleFile = "oidc", nil, jwtIssuer.trustFile
	stop = f.start(ctx, "api", apiDSN, f.configuration("opaque-cutover-oidc", oidcConfig), p.address)
	jwt := jwtIssuer.token(t, opaqueMember, opaqueAudience, map[string]any{opaqueOrganization: opaqueOrg, "scope": "catalog.read catalog.write"})
	p.requireFailure(p.read(ctx, namespacePath, member.Access, http.StatusUnauthorized), "UNAUTHENTICATED", `error="invalid_token"`, false)
	if replay := create(jwt, http.StatusCreated); replay.headers.Get("Idempotency-Replayed") != "true" || !bytes.Contains(replay.body, []byte(record.ID)) {
		t.Fatal("the same Catalog membership could not recover its command after verifier cutover")
	}
	stop()

	otherIssuer := newScopeIssuer(t)
	oidcConfig.Auth.Issuer, oidcConfig.Auth.TrustBundleFile = otherIssuer.url, otherIssuer.trustFile
	otherProfile := f.configuration("opaque-other-realm", oidcConfig)
	p.provision(ctx, otherProfile, otherIssuer.url, f.tenantID, opaqueOrg, opaqueAdmin)
	stop = f.start(ctx, "api", apiDSN, otherProfile, p.address)
	otherAdmin := otherIssuer.token(t, opaqueAdmin, opaqueAudience, map[string]any{opaqueOrganization: opaqueOrg, "scope": "tenant.admin"})
	otherAssignment := p.grant(ctx, otherAdmin, namespace, opaqueMember, "contributor", "other-opaque-member")
	if otherAssignment.MembershipID == assignment.MembershipID {
		t.Fatal("equal subjects in two issuers resolved to the same membership")
	}
	otherJWT := otherIssuer.token(t, opaqueMember, opaqueAudience, map[string]any{opaqueOrganization: opaqueOrg, "scope": "catalog.read catalog.write"})
	p.read(ctx, namespacePath, otherJWT, http.StatusOK)
	requireScopeReplayRefusal(t, create(otherJWT, http.StatusConflict), record.ID)
	stop()

	stop = f.start(ctx, "api", apiDSN, configuration, p.address)
	p.verifyPrivateContinuation(ctx, admin, member.Access, namespacePath, discoveryGrant)
	p.exchange(ctx, http.MethodPost, "/api/v1/role-assignments/"+assignment.ID+":revoke", admin, `{"reason":"Remove opaque fixture authority"}`,
		"revoke-opaque", "", http.StatusOK, map[string]string{"If-Match": fmt.Sprintf(`"rev-%d"`, assignment.Revision)})
	p.requireFailure(p.read(ctx, namespacePath, member.Access, http.StatusForbidden), "FORBIDDEN", "", false)
	requireScopeReplayRefusal(t, create(member.Access, http.StatusForbidden), record.ID)
	p.requireCommandEvidence(ctx, record.ID, canonical)
	p.verifyMembershipLifecycle(ctx, admin, member.Access, assignment.MembershipID)
	t.Log("local opaque issuance, CLI, Catalog policy, ARD, revocation, restart, and same- and cross-realm replay qualified")
}

func writeOpaqueSecret(t *testing.T, path, secret string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal("could not write owned confidential client input")
	}
}

func (p opaqueProcess) provision(ctx context.Context, configuration, issuer, tenant, org, subject string) database.IdentityProvisioningResult {
	p.t.Helper()
	var name string
	if err := p.owner.QueryRow(ctx, "SELECT display_name FROM tenants WHERE id=$1", tenant).Scan(&name); err != nil {
		p.t.Fatal("could not read owned tenant")
	}
	args := []string{"identity", "provision",
		"--config", configuration, "--tenant", tenant, "--tenant-name", name, "--issuer", issuer, "--subject", subject,
		"--operator", "owned-fixture", "--reason", "Qualify introspection"}
	if org != "" {
		args = append(args, "--tenancy-mode", "shared", "--external-organization", org)
	}
	var out database.IdentityProvisioningResult
	decodeProcessJSON(p.t, p.fixture.run(ctx, p.fixture.command(ctx, "catalogctl", p.fixture.ownerDSN, args...), 0), &out)
	if out.TenantID != tenant || out.Subject != subject || out.MembershipID == "" {
		p.t.Fatal("provisioning did not create the intended membership")
	}
	return out
}

func (p opaqueProcess) exchange(ctx context.Context, method, path, token, body, key, host string, status int, headers ...map[string]string) settingsExchange {
	p.t.Helper()
	return processExchange(ctx, p.t, p.address, method, path, token, body, key, host, status, headers...)
}

func (p opaqueProcess) read(ctx context.Context, path, token string, status int) settingsExchange {
	p.t.Helper()
	return p.exchange(ctx, http.MethodGet, path, token, "", "", "", status)
}

func (p opaqueProcess) grant(ctx context.Context, admin, namespace, subject, role, key string) identity.RoleAssignment {
	p.t.Helper()
	var assignment identity.RoleAssignment
	body := fmt.Sprintf(`{"subject":%q,"actorType":"service","namespaceId":%q,"role":%q,"reason":"Qualify opaque identity"}`, subject, namespace, role)
	decodeProcessJSON(p.t, p.exchange(ctx, http.MethodPost, "/api/v1/role-assignments", admin, body, key, "", http.StatusCreated).body, &assignment)
	if assignment.Subject != subject || assignment.NamespaceID != namespace || assignment.MembershipID == "" {
		p.t.Fatal("scope fixture was not granted its exact namespace authority")
	}
	return assignment
}

func (p opaqueProcess) requireFailure(exchange settingsExchange, code, challenge string, ard bool) {
	p.t.Helper()
	var problem struct {
		Code, ErrorCode string
	}
	decodeProcessJSON(p.t, exchange.body, &problem)
	gotChallenge := exchange.headers.Get("WWW-Authenticate")
	if ard && (problem.ErrorCode != code || problem.Code != "") || !ard && (problem.Code != code || problem.ErrorCode != "") ||
		challenge == "" && gotChallenge != "" || challenge != "" && !strings.Contains(gotChallenge, challenge) {
		p.t.Fatalf("unexpected classification (%s, %s), want %s", problem.Code, problem.ErrorCode, code)
	}
}

func (p opaqueProcess) verifyCLI(ctx context.Context, namespace, identifier, valid, refused string) {
	p.t.Helper()
	for _, tc := range []struct {
		token   string
		allowed bool
	}{{valid, true}, {refused, false}} {
		file := filepath.Join(p.t.TempDir(), "token")
		writeOpaqueSecret(p.t, file, tc.token)
		cmd := p.fixture.command(ctx, "catalogctl", "", "remote", "search", "--base-url", "http://"+p.address,
			"--token-file", file, "--origin", "local", "--namespace", namespace, "--text", "opaque-fixture-alpha")
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		if bytes.Contains(stdout.Bytes(), []byte(tc.token)) || bytes.Contains(stderr.Bytes(), []byte(tc.token)) {
			p.t.Fatal("CLI output disclosed a token")
		}
		if tc.allowed && (err != nil || stderr.Len() != 0 || !bytes.Contains(stdout.Bytes(), []byte(identifier))) ||
			!tc.allowed && (err == nil || stdout.Len() != 0 || !bytes.Contains(stderr.Bytes(), []byte("FORBIDDEN"))) {
			p.t.Fatal("the native CLI did not preserve the allowed read and denied scope result")
		}
		p.fixture.counters(cmd)
	}
}

func (p opaqueProcess) verifyDiscovery(ctx context.Context, provider *opaqueIssuer, identifier, token, wrongTenant, noScope, expired string) {
	p.t.Helper()
	const manifest = "/.well-known/ard.json"
	before := provider.requests.Load()
	anonymous := p.exchange(ctx, http.MethodGet, manifest, token, "", "", opaquePublicHost, http.StatusOK)
	mcpHeaders := map[string]string{"Accept": "application/json, text/event-stream", "Mcp-Protocol-Version": "2025-11-25"}
	list := p.exchange(ctx, http.MethodPost, "/ard/v1/mcp", token, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "", opaquePublicHost, http.StatusOK, mcpHeaders)
	if provider.requests.Load() != before || !bytes.Contains(anonymous.body, []byte(identifier)) || !bytes.Contains(list.body, []byte(`"name":"search"`)) {
		p.t.Fatal("anonymous discovery authenticated the bearer or lost its public capability")
	}
	p.requireFailure(p.exchange(ctx, http.MethodGet, manifest, "", "", "", opaquePrivateHost, http.StatusUnauthorized), "UNAUTHENTICATED", `realm="open-agentic-catalog-discovery"`, true)
	for _, path := range []string{"/api/v1/me", manifest} {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+p.address+path, nil)
		if err != nil {
			p.t.Fatal(err)
		}
		if path == manifest {
			request.Host = opaquePrivateHost
		}
		request.Header.Add("Authorization", "Bearer "+token)
		request.Header.Add("Authorization", "Bearer "+token)
		client := &http.Client{Transport: &http.Transport{}, Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		defer client.CloseIdleConnections()
		response, err := client.Do(request) // #nosec G704 -- owned loopback API only.
		if err != nil {
			p.t.Fatal("duplicate credential request failed")
		}
		body, err := io.ReadAll(io.LimitReader(response.Body, 8192))
		_ = response.Body.Close()
		if err != nil || response.StatusCode != http.StatusBadRequest || provider.requests.Load() != before {
			p.t.Fatal("ambiguous authorization reached the issuer or returned the wrong status")
		}
		p.requireFailure(settingsExchange{headers: response.Header, body: body}, "INVALID_ARGUMENT", "", path == manifest)
	}
	private := p.exchange(ctx, http.MethodGet, manifest, token, "", "", opaquePrivateHost, http.StatusOK)
	if tag := private.headers.Get("ETag"); tag != "" && bytes.Contains(private.body, []byte(identifier)) {
		headers := map[string]string{"If-None-Match": tag}
		p.exchange(ctx, http.MethodGet, manifest, token, "", "", opaquePrivateHost, http.StatusNotModified, headers)
		for _, refused := range []struct {
			token, code, challenge string
			status                 int
		}{
			{wrongTenant, "FORBIDDEN", "", http.StatusForbidden},
			{noScope, "FORBIDDEN", `scope="catalog.read"`, http.StatusForbidden},
			{expired, "UNAUTHENTICATED", `error="invalid_token"`, http.StatusUnauthorized},
		} {
			response := p.exchange(ctx, http.MethodGet, manifest, refused.token, "", "", opaquePrivateHost, refused.status, headers)
			p.requireFailure(response, refused.code, refused.challenge, true)
			if response.headers.Get("ETag") != "" || bytes.Contains(response.body, []byte(identifier)) {
				p.t.Fatal("a refused conditional ARD read disclosed retained state")
			}
		}
		return
	}
	p.t.Fatal("valid private ARD read omitted snapshot identity")
}

func (p opaqueProcess) verifyPrivateContinuation(ctx context.Context, admin, token, namespacePath string, grant identity.AccessAssignment) {
	p.t.Helper()
	const list = "/ard/v1/agents?pageSize=1"
	first := p.exchange(ctx, http.MethodGet, list, token, "", "", opaquePrivateHost, http.StatusOK)
	var firstPage, nextPage publication.ListResponse
	decodeProcessJSON(p.t, first.body, &firstPage)
	vary := strings.Split(strings.Join(first.headers.Values("Vary"), ","), ",")
	variesByAuthorization := slices.ContainsFunc(vary, func(field string) bool {
		return strings.EqualFold(strings.TrimSpace(field), "Authorization")
	})
	if len(firstPage.Items) != 1 || firstPage.Items[0].Identifier == "" || firstPage.PageToken == "" || firstPage.Total < 2 ||
		!strings.Contains(first.headers.Get("Cache-Control"), "private") || !variesByAuthorization {
		p.t.Fatal("private ARD List did not return a bounded, private page and continuation")
	}
	continuation := list + "&pageToken=" + url.QueryEscape(firstPage.PageToken)
	decodeProcessJSON(p.t, p.exchange(ctx, http.MethodGet, continuation, token, "", "", opaquePrivateHost, http.StatusOK).body, &nextPage)
	if len(nextPage.Items) != 1 || nextPage.Items[0].Identifier == "" || nextPage.Items[0].Identifier == firstPage.Items[0].Identifier || nextPage.Total != firstPage.Total {
		p.t.Fatal("admitted opaque continuation did not return the next entry")
	}
	p.exchange(ctx, http.MethodPost, "/api/v1/access/assignments/"+grant.ID+":revoke", admin,
		`{"reason":"Remove opaque discovery authority"}`, "revoke-opaque-discovery", "", http.StatusOK,
		map[string]string{"If-Match": fmt.Sprintf(`"rev-%d"`, grant.Revision)})
	p.read(ctx, namespacePath, token, http.StatusOK)
	denied := p.exchange(ctx, http.MethodGet, continuation, token, "", "", opaquePrivateHost, http.StatusForbidden)
	p.requireFailure(denied, "FORBIDDEN", "", true)
	if denied.headers.Get("Cache-Control") != "no-store" || bytes.Contains(denied.body, []byte(nextPage.Items[0].Identifier)) || bytes.Contains(denied.body, []byte(firstPage.PageToken)) {
		p.t.Fatal("revoked discovery authority disclosed the private continuation")
	}
	p.t.Log("private ARD continuation required the current tenant grant after token verification")
}

func (p opaqueProcess) requireCommandEvidence(ctx context.Context, resource, canonical string) {
	p.t.Helper()
	var records, audit, events int
	err := p.owner.QueryRow(ctx, `SELECT
	    (SELECT count(*) FROM resources WHERE tenant_id=$1 AND canonical_identifier=$2),
	    (SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND target_id=$3 AND action='resource.created'),
	    (SELECT count(*) FROM outbox_events WHERE tenant_id=$1 AND subject=$3 AND event_type='com.open.agentic.catalog.resource.created.v1')`,
		p.fixture.tenantID, canonical, resource).Scan(&records, &audit, &events)
	if err != nil || records != 1 || audit != 1 || events != 1 {
		p.t.Fatal("refused replays changed the retained command evidence")
	}
}

func (p opaqueProcess) verifyMembershipLifecycle(ctx context.Context, admin, token, id string) {
	p.t.Helper()
	path := "/api/v1/memberships/" + id
	for _, action := range []string{"suspend", "reactivate", "offboard"} {
		tag := p.read(ctx, path, admin, http.StatusOK).headers.Get("ETag")
		p.exchange(ctx, http.MethodPost, path+":"+action, admin, `{"reason":"Qualify current opaque membership status"}`, "opaque-"+action, "", http.StatusOK, map[string]string{"If-Match": tag})
		if action == "reactivate" {
			p.read(ctx, "/api/v1/me", token, http.StatusOK)
		} else {
			p.requireFailure(p.read(ctx, "/api/v1/me", token, http.StatusUnauthorized), "UNAUTHENTICATED", `error="invalid_token"`, false)
		}
	}
}
