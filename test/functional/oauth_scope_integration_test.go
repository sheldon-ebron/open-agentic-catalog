//go:build integration

package functional_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/jackc/pgx/v5"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/database"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

const (
	scopeAudience      = "scope-qualification"
	scopePrivateHost   = "scope-private.example.test"
	scopePublicHost    = "scope-public.example.test"
	scopeAdminSubject  = "scope-fixture-admin"
	scopeReaderSubject = "scope-fixture-member"
	scopeWorkload      = "spiffe://scope.example.test/catalog/workload"
)

// scopeIssuer owns one TLS listener, a signing key and two OIDC documents. It
// signs controlled claim combinations without contacting an identity provider.
type scopeIssuer struct {
	url, trustFile          string
	signer                  jose.Signer
	metadataReads, keyReads *atomic.Int32
}

func newScopeIssuer(t *testing.T) scopeIssuer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const keyID = "local-scope-key"
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", keyID))
	if err != nil {
		t.Fatal(err)
	}
	var metadataReads, keyReads atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			metadataReads.Add(1)
			origin := "https://" + r.Host
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": origin, "jwks_uri": origin + "/keys",
				"id_token_signing_alg_values_supported": []string{"ES256"},
			})
		case "/keys":
			keyReads.Add(1)
			_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{
				Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: keyID, Use: "sig", Algorithm: "ES256"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	trustFile := filepath.Join(t.TempDir(), "scope-issuer.pem")
	if err := os.WriteFile(trustFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return scopeIssuer{url: server.URL, trustFile: trustFile, signer: signer, metadataReads: &metadataReads, keyReads: &keyReads}
}

func (i scopeIssuer) token(t *testing.T, subject, audience string, extra map[string]any) string {
	t.Helper()
	now := time.Now().UTC()
	claims := map[string]any{
		"iss": i.url, "sub": subject, "aud": audience,
		"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
	}
	for name, value := range extra {
		claims[name] = value
	}
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := i.signer.Sign(raw)
	if err != nil {
		t.Fatal(err)
	}
	token, err := signed.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func prepareProcessAuthPublications(ctx context.Context, t *testing.T, f processFixture, cfg config.Config, apiDSN, prefix string, hosts ...string) (string, [2]string) {
	t.Helper()
	domain := prefix + "-publisher.example.test"
	stop := f.start(ctx, "api", apiDSN, f.configuration(prefix+"-setup", cfg), cfg.HTTP.Address)
	defer stop()
	post := func(route, token, body, key string, status int, headers ...map[string]string) settingsExchange {
		t.Helper()
		return processExchange(ctx, t, cfg.HTTP.Address, http.MethodPost, route, token, body, key, "", status, headers...)
	}
	var namespace catalog.Namespace
	decodeProcessJSON(t, post("/api/v1/namespaces", "local-admin",
		fmt.Sprintf(`{"slug":%q,"displayName":"OAuth qualification"}`, prefix+"-qualification"), prefix+"-namespace", http.StatusCreated).body, &namespace)
	created := post("/api/v1/publishers", "local-admin",
		fmt.Sprintf(`{"displayName":%q,"domains":[%q]}`, prefix+" fixture publisher", domain), prefix+"-publisher", http.StatusCreated)
	var publisher catalog.Publisher
	decodeProcessJSON(t, created.body, &publisher)
	post("/api/v1/publishers/"+publisher.ID+"/publication-domains/"+domain+":approve", "local-admin",
		`{"reason":"Approve the local fixture domain"}`, prefix+"-domain", http.StatusOK, map[string]string{"If-Match": created.headers.Get("ETag")})
	var identifiers [2]string
	for i, name := range []string{prefix + "-fixture-alpha", prefix + "-fixture-beta"} {
		publishProcessAgent(ctx, t, cfg.HTTP.Address, namespace.ID, publisher.ID, domain, name)
		identifiers[i] = "urn:air:" + domain + ":agents:" + name
	}
	for _, host := range hosts {
		const route = "/api/v1/publication/snapshots"
		var snapshot publication.Snapshot
		decodeProcessJSON(t, post(route, "local-publisher", fmt.Sprintf(`{"host":%q}`, host), "build-"+host, http.StatusCreated).body, &snapshot)
		post(route+"/"+snapshot.ID+":activate", "local-publisher",
			fmt.Sprintf(`{"host":%q,"reason":"Activate the local scope fixture"}`, host), "activate-"+host, http.StatusOK,
			map[string]string{"If-Match": snapshot.ETag})
	}
	return namespace.ID, identifiers
}

func qualifyProcessOAuthScopeClaim(ctx context.Context, t *testing.T, f processFixture, owner *pgx.Conn, cfg config.Config, apiDSN string) {
	t.Helper()
	f.t = t
	cfg.HTTP.Address = processAddress(ctx, t)
	cfg.HTTP.PublicBaseURL = "http://" + cfg.HTTP.Address
	cfg.Discovery.Hosts = slices.Clone(cfg.Discovery.Hosts)
	cfg.Discovery.Hosts = append(cfg.Discovery.Hosts,
		config.DiscoveryHost{Host: scopePrivateHost, TenantID: f.tenantID, PublisherDomain: scopePrivateHost, Mode: "authenticated", MCPEnabled: true},
		config.DiscoveryHost{Host: scopePublicHost, TenantID: f.tenantID, PublisherDomain: scopePublicHost, Mode: "anonymous"},
	)
	namespace, identifiers := prepareProcessAuthPublications(ctx, t, f, cfg, apiDSN, "scope", scopePrivateHost, scopePublicHost)

	issuer := newScopeIssuer(t)
	cfg.MCP.Enabled = true
	cfg.Auth = config.Auth{
		Mode: "oidc", Issuer: issuer.url, Audience: scopeAudience, TrustBundleFile: issuer.trustFile,
		TenancyMode: "dedicated", DedicatedTenantID: f.tenantID, ScopeClaim: new("scope"), EnforceScopes: true,
	}
	configuration := f.configuration("scope-oidc", cfg)
	invalid := f
	invalid.environment = []string{"CATALOG_AUTH_SCOPE_CLAIM=SCP"}
	invalid.run(ctx, invalid.command(ctx, "catalogd", apiDSN, "api", "--config", configuration), 1,
		"auth.scopeClaim must be scope or scp")
	if issuer.metadataReads.Load() != 0 || issuer.keyReads.Load() != 0 {
		t.Fatal("an invalid scope selector contacted the issuer during startup")
	}
	selected := f
	selected.environment = []string{"CATALOG_AUTH_SCOPE_CLAIM=scp"}

	var tenantName string
	if err := owner.QueryRow(ctx, "SELECT display_name FROM tenants WHERE id=$1", f.tenantID).Scan(&tenantName); err != nil {
		t.Fatal("read the provisioned fixture tenant")
	}
	var administrator database.IdentityProvisioningResult
	decodeProcessJSON(t, f.run(ctx, f.command(ctx, "catalogctl", f.ownerDSN, "identity", "provision",
		"--config", configuration, "--tenant", f.tenantID, "--tenant-name", tenantName,
		"--issuer", issuer.url, "--subject", scopeAdminSubject, "--roles", "tenant_admin",
		"--operator", "owned-scope-fixture", "--reason", "Qualify scope selection"), 0), &administrator)
	if administrator.Subject != scopeAdminSubject || administrator.MembershipID == "" {
		t.Fatal("administrator bootstrap lost the owned issuer membership")
	}
	var diagnostic struct {
		Configuration config.Report `json:"configuration"`
	}
	decodeProcessJSON(t, selected.run(ctx, selected.command(ctx, "catalogctl", apiDSN, "config", "validate", "--config", configuration, "--role", "api"), 0), &diagnostic)
	if diagnostic.Configuration.Auth.ScopeClaim != "scp" || !diagnostic.Configuration.Auth.EnforceScopes {
		t.Fatal("compiled configuration diagnostic omitted the selected OAuth ceiling")
	}

	stop := selected.start(ctx, "api", apiDSN, configuration, cfg.HTTP.Address)
	defer func() { stop() }()
	if issuer.metadataReads.Load() == 0 {
		t.Fatal("the configured verifier never loaded local issuer metadata")
	}
	exchange := func(method, path, token, body, key, host string, status int, headers ...map[string]string) settingsExchange {
		t.Helper()
		return processExchange(ctx, t, cfg.HTTP.Address, method, path, token, body, key, host, status, headers...)
	}
	read := func(path, token string, status int) settingsExchange {
		t.Helper()
		return exchange(http.MethodGet, path, token, "", "", "", status)
	}
	admin := issuer.token(t, scopeAdminSubject, scopeAudience, map[string]any{"scp": "tenant.admin"})
	good := issuer.token(t, scopeReaderSubject, scopeAudience, map[string]any{"scp": "catalog.read catalog.write issuer.extra"})
	unselected := issuer.token(t, scopeReaderSubject, scopeAudience, map[string]any{"scope": "catalog.read catalog.write", "scp": "tenant.admin"})
	foreignAudience := issuer.token(t, scopeReaderSubject, "other-resource", map[string]any{"scp": "catalog.read"})
	workload := issuer.token(t, scopeWorkload, scopeAudience, nil)
	const manifestPath = "/.well-known/ard.json"
	anonymous := exchange(http.MethodGet, manifestPath, good, "", "", scopePublicHost, http.StatusOK)
	if issuer.keyReads.Load() != 0 || !bytes.Contains(anonymous.body, []byte(identifiers[0])) {
		t.Fatal("anonymous discovery verified a bearer or lost the public release")
	}

	addMember := func(subject, actorType, role, key string) identity.RoleAssignment {
		t.Helper()
		body := fmt.Sprintf(`{"subject":%q,"actorType":%q,"role":%q,"namespaceId":%q,"reason":"Qualify the current scope fixture grant"}`,
			subject, actorType, role, namespace)
		var assignment identity.RoleAssignment
		decodeProcessJSON(t, exchange(http.MethodPost, "/api/v1/role-assignments", admin, body, key, "", http.StatusCreated).body, &assignment)
		if assignment.Subject != subject || assignment.NamespaceID != namespace || assignment.MembershipID == "" || string(assignment.ActorType) != actorType {
			t.Fatal("scope fixture grant was not bound to the intended identity and namespace")
		}
		return assignment
	}
	contributor := addMember(scopeReaderSubject, "human", "contributor", "scope-contributor")
	addMember(scopeWorkload, "service", "reader", "scope-workload-reader")
	discovery := grantProcessScopeRole(t, exchange, admin, contributor.MembershipID, "discovery_reader")
	if issuer.keyReads.Load() == 0 {
		t.Fatal("the compiled API never used the local signing key")
	}
	checkSelf := func(token, subject string, enforce bool, scopes []string) {
		t.Helper()
		var self struct {
			Subject     string   `json:"subject"`
			Enforcement bool     `json:"scopeEnforcement"`
			Scopes      []string `json:"scopes"`
		}
		decodeProcessJSON(t, read("/api/v1/me", token, http.StatusOK).body, &self)
		if self.Subject != subject || self.Enforcement != enforce || self.Scopes == nil || !slices.Equal(self.Scopes, scopes) {
			t.Fatalf("scope projection differs: %+v", self)
		}
	}
	checkSelf(good, scopeReaderSubject, true, []string{"catalog.read", "catalog.write"})
	checkAssignments := func(token string, expected ...string) int64 {
		t.Helper()
		var access identity.AuthorizationPage[identity.EffectiveAssignment]
		decodeProcessJSON(t, read("/api/v1/access/self?limit=100", token, http.StatusOK).body, &access)
		ids := make([]string, 0, len(access.Items))
		for _, item := range access.Items {
			if item.Assignment.MembershipID != contributor.MembershipID || item.Assignment.TenantID != f.tenantID || item.Assignment.State != identity.AssignmentActive {
				t.Fatal("scope fixture disclosed an assignment outside the caller's current membership")
			}
			ids = append(ids, item.Assignment.ID)
		}
		slices.Sort(ids)
		slices.Sort(expected)
		if !slices.Equal(ids, expected) || access.NextCursor != "" || access.AuthorizationRevision <= 0 {
			t.Fatal("scope fixture returned different effective assignments")
		}
		return access.AuthorizationRevision
	}
	accessRevision := checkAssignments(good, contributor.ID, discovery.ID)
	rolesOnly := issuer.token(t, scopeWorkload, scopeAudience, map[string]any{"roles": []string{"catalog.read", "tenant.admin"}})
	checkSelf(rolesOnly, scopeWorkload, true, nil)

	namespacePath := "/api/v1/namespaces/" + namespace
	var granted catalog.Namespace
	decodeProcessJSON(t, read(namespacePath, good, http.StatusOK).body, &granted)
	if granted.ID != namespace {
		t.Fatal("scope fixture read returned a different namespace")
	}
	requireScopeChallenge(t, read(namespacePath, rolesOnly, http.StatusForbidden), "catalog.read", "")
	requireScopeChallenge(t, read(namespacePath, workload, http.StatusForbidden), "catalog.read", "")
	requireScopeChallenge(t, read(namespacePath, unselected, http.StatusForbidden), "catalog.read", "")
	for _, shape := range []struct {
		name  string
		claim any
	}{
		{name: "array", claim: []string{"catalog.read"}},
		{name: "null", claim: nil},
		{name: "blank", claim: " \t"},
	} {
		token := issuer.token(t, scopeReaderSubject, scopeAudience, map[string]any{"scope": "catalog.read", "scp": shape.claim})
		t.Logf("checking signed token with a %s selected scope claim", shape.name)
		checkSelf(token, scopeReaderSubject, true, nil)
		requireScopeChallenge(t, read(namespacePath, token, http.StatusForbidden), "catalog.read", "")
		if checkAssignments(token, contributor.ID, discovery.ID) != accessRevision {
			t.Fatal("an unusable selected claim changed the caller's authorization revision")
		}
	}
	literalVariants := issuer.token(t, scopeReaderSubject, scopeAudience, map[string]any{"scp": "api://issuer/catalog.read Catalog.read catalog.* prefixcatalog.read"})
	checkSelf(literalVariants, scopeReaderSubject, true, nil)
	requireScopeChallenge(t, read(namespacePath, literalVariants, http.StatusForbidden), "catalog.read", "")
	if challenge := read(namespacePath, foreignAudience, http.StatusUnauthorized).headers.Get("WWW-Authenticate"); !strings.Contains(challenge, `error="invalid_token"`) {
		t.Fatal("wrong-audience token did not receive the invalid-token challenge")
	}
	// Both replicas use the same public origin and retained database. Only the
	// scoped verifier setting differs, as during an incomplete selector rollout.
	replica := cfg
	replica.HTTP.Address = processAddress(ctx, t)
	stopReplica := f.start(ctx, "api", apiDSN, f.configuration("scope-oidc-default-replica", replica), replica.HTTP.Address)
	defer stopReplica()
	defaultScope := func(method, path, token, body, key, host string, status int, headers ...map[string]string) settingsExchange {
		t.Helper()
		return processExchange(ctx, t, replica.HTTP.Address, method, path, token, body, key, host, status, headers...)
	}
	conflicting := issuer.token(t, scopeReaderSubject, scopeAudience, map[string]any{
		"scope": "catalog.read issuer.extra", "scp": "catalog.read catalog.write issuer.extra",
	})
	qualifyScopeSearchCursor(t, exchange, defaultScope, issuer, namespace, conflicting, identifiers)
	qualifyScopeDiscovery(t, exchange, cfg.HTTP.Address, good, unselected, foreignAudience, identifiers[0])

	const resourcePath = "/api/v1/resources"
	const mutationKey = "scope-qualification-resource"
	const canonicalID = "urn:air:scope-publisher.example.test:agents:scope-replay-draft"
	input := fmt.Sprintf(`{"namespaceId":%q,"kind":"agent","canonicalIdentifier":%q}`, namespace, canonicalID)
	var resource catalog.Resource
	decodeProcessJSON(t, exchange(http.MethodPost, resourcePath, good, input, mutationKey, "", http.StatusCreated).body, &resource)
	replay := exchange(http.MethodPost, resourcePath, good, input, mutationKey, "", http.StatusCreated)
	if resource.ID == "" || replay.headers.Get("Idempotency-Replayed") != "true" || !bytes.Contains(replay.body, []byte(resource.ID)) {
		t.Fatal("authorized replay did not return the original resource")
	}
	denied := exchange(http.MethodPost, resourcePath, unselected, input, mutationKey, "", http.StatusForbidden)
	requireScopeChallenge(t, denied, "catalog.write", "")
	requireScopeReplayRefusal(t, denied, resource.ID)

	denied = defaultScope(http.MethodPost, resourcePath, conflicting, input, mutationKey, "", http.StatusForbidden)
	requireScopeChallenge(t, denied, "catalog.write", "")
	requireScopeReplayRefusal(t, denied, resource.ID)
	replay = exchange(http.MethodPost, resourcePath, conflicting, input, mutationKey, "", http.StatusCreated)
	if replay.headers.Get("Idempotency-Replayed") != "true" || !bytes.Contains(replay.body, []byte(resource.ID)) {
		t.Fatal("the same signed token lost its retained receipt on the replica that still authorizes it")
	}

	revoke := func(collection, id string, revision int64) {
		t.Helper()
		exchange(http.MethodPost, collection+"/"+id+":revoke", admin,
			`{"reason":"Revoke the owned scope fixture grant"}`, "revoke-"+id, "", http.StatusOK,
			map[string]string{"If-Match": fmt.Sprintf(`"rev-%d"`, revision)})
	}
	revoke("/api/v1/role-assignments", contributor.ID, contributor.Revision)
	checkSelf(good, scopeReaderSubject, true, []string{"catalog.read", "catalog.write"})
	if checkAssignments(good, discovery.ID) <= accessRevision {
		t.Fatal("the grant revocation did not advance the caller's current authorization revision")
	}
	grantRefused := read(namespacePath, good, http.StatusForbidden)
	var grantProblem struct {
		Code   catalog.ErrorCode `json:"code"`
		Detail string            `json:"detail"`
	}
	decodeProcessJSON(t, grantRefused.body, &grantProblem)
	if grantRefused.headers.Get("WWW-Authenticate") != "" || grantRefused.headers.Get("ETag") != "" ||
		grantProblem.Code != catalog.CodeForbidden || grantProblem.Detail != "Catalog permission admission failed" {
		t.Fatal("namespace grant refusal disclosed the target or falsely reported insufficient scope")
	}
	requireScopeReplayRefusal(t, exchange(http.MethodPost, resourcePath, good, input, mutationKey, "", http.StatusForbidden), resource.ID)
	var count, auditCount, outboxCount int
	if err := owner.QueryRow(ctx, `SELECT
	    (SELECT count(*) FROM resources WHERE tenant_id=$1 AND canonical_identifier=$2),
	    (SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND target_id=$3 AND action='resource.created'),
	    (SELECT count(*) FROM outbox_events WHERE tenant_id=$1 AND subject=$3 AND event_type='com.open.agentic.catalog.resource.created.v1')`,
		f.tenantID, canonicalID, resource.ID).Scan(&count, &auditCount, &outboxCount); err != nil || count != 1 || auditCount != 1 || outboxCount != 1 {
		t.Fatalf("refused replays changed retained success evidence: resource=%d audit=%d outbox=%d, error=%v", count, auditCount, outboxCount, err)
	}
	revoke("/api/v1/access/assignments", discovery.ID, discovery.Revision)
	grantDenied := exchange(http.MethodGet, manifestPath, good, "", "", scopePrivateHost, http.StatusForbidden)
	if grantDenied.headers.Get("WWW-Authenticate") != "" || bytes.Contains(grantDenied.body, []byte(identifiers[0])) {
		t.Fatal("discovery grant refusal disclosed a result or falsely reported insufficient scope")
	}
	stop()
	stop = func() {}

	// The same provisioned signed workload has no scope claim. Prove that the
	// independent enforcement switch controls admission under either selector.
	cfg.Auth.ScopeClaim = nil
	stop = f.start(ctx, "api", apiDSN, f.configuration("scope-default", cfg), cfg.HTTP.Address)
	defaultToken := issuer.token(t, scopeWorkload, scopeAudience, map[string]any{"scope": "catalog.read", "scp": "tenant.admin"})
	read(namespacePath, defaultToken, http.StatusOK)
	requireScopeChallenge(t, read(namespacePath, workload, http.StatusForbidden), "catalog.read", "")
	stop()
	stop = func() {}
	cfg.Auth.ScopeClaim = new("scp")
	cfg.Auth.EnforceScopes = false
	stop = f.start(ctx, "api", apiDSN, f.configuration("scope-unenforced", cfg), cfg.HTTP.Address)
	read(namespacePath, workload, http.StatusOK)
	checkSelf(issuer.token(t, scopeWorkload, scopeAudience, map[string]any{"scp": "catalog.read"}), scopeWorkload, false, nil)
}

type scopeProcessExchange func(method, path, token, body, key, host string, status int, headers ...map[string]string) settingsExchange

func grantProcessScopeRole(t *testing.T, exchange scopeProcessExchange, admin, membership, role string) identity.AccessAssignment {
	t.Helper()
	var roles identity.AuthorizationPage[identity.RoleDefinition]
	decodeProcessJSON(t, exchange(http.MethodGet, "/api/v1/access/roles?limit=100", admin, "", "", "", http.StatusOK).body, &roles)
	index := slices.IndexFunc(roles.Items, func(item identity.RoleDefinition) bool { return item.Key == role })
	if index < 0 {
		t.Fatalf("missing fixture role %s", role)
	}
	input := map[string]string{"roleDefinitionId": roles.Items[index].ID, "membershipId": membership, "reason": "Qualify the current scope fixture grant"}
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var grant identity.AccessAssignment
	decodeProcessJSON(t, exchange(http.MethodPost, "/api/v1/access/assignments", admin, string(body), "scope-grant-"+role, "", http.StatusCreated).body, &grant)
	return grant
}

func qualifyScopeSearchCursor(t *testing.T, selected, defaultScope scopeProcessExchange, issuer scopeIssuer, namespace, token string, identifiers [2]string) {
	t.Helper()
	query := func(exchange scopeProcessExchange, cursor, bearer string, status int) settingsExchange {
		t.Helper()
		return exchange(http.MethodPost, "/api/v1/catalog/search", bearer,
			fmt.Sprintf(`{"namespaceId":%q,"origins":["local"],"limit":1,"cursor":%q}`, namespace, cursor), "", "", status)
	}
	page := func(exchange scopeProcessExchange, cursor, bearer string, more bool) catalog.CatalogSearchResponse {
		t.Helper()
		var result catalog.CatalogSearchResponse
		decodeProcessJSON(t, query(exchange, cursor, bearer, http.StatusOK).body, &result)
		if result.DurableTotal != 2 || result.Partial || len(result.Items) != 1 || (result.NextCursor != "") != more ||
			!slices.Contains(identifiers[:], result.Items[0].Identifier) {
			t.Fatalf("unexpected local scope search page: %+v", result)
		}
		return result
	}
	first := page(selected, "", token, true)
	second := page(selected, first.NextCursor, token, false)
	if first.Items[0].Identifier == second.Items[0].Identifier {
		t.Fatal("search continuation repeated the first page")
	}
	renewed := issuer.token(t, scopeReaderSubject, scopeAudience, map[string]any{
		"scope": "catalog.read catalog.write issuer.extra", "scp": "issuer.extra catalog.write catalog.read catalog.read",
	})
	for _, exchange := range []scopeProcessExchange{selected, defaultScope} {
		if got := page(exchange, first.NextCursor, renewed, false); got.Items[0].Identifier != second.Items[0].Identifier {
			t.Fatal("equivalent verified scope facts changed the second page across replicas")
		}
	}
	narrow := issuer.token(t, scopeReaderSubject, scopeAudience, map[string]any{"scp": "catalog.read"})
	if got := page(selected, "", narrow, true); got.Items[0].Identifier != first.Items[0].Identifier {
		t.Fatal("narrower read grant changed the fresh search")
	}
	const stale = "live search cursor is invalid or expired; restart the search"
	requireProcessStaleSearchCursor(t, query(selected, first.NextCursor, narrow, http.StatusBadRequest), stale)
	requireProcessStaleSearchCursor(t, query(defaultScope, first.NextCursor, token, http.StatusBadRequest), stale)
	fresh := page(defaultScope, "", token, true)
	if fresh.Items[0].Identifier != first.Items[0].Identifier ||
		page(defaultScope, fresh.NextCursor, token, false).Items[0].Identifier != second.Items[0].Identifier {
		t.Fatal("the same token could not restart and complete its search under the other scope selector")
	}
}

func qualifyScopeDiscovery(t *testing.T, exchange scopeProcessExchange, address, good, unselected, foreign, identifier string) {
	t.Helper()
	const manifest = "/.well-known/ard.json"
	active := exchange(http.MethodGet, manifest, good, "", "", scopePrivateHost, http.StatusOK)
	tag := active.headers.Get("ETag")
	if tag == "" || !bytes.Contains(active.body, []byte(identifier)) {
		t.Fatal("private manifest did not contain the owned release")
	}
	conditional := map[string]string{"If-None-Match": tag}
	refused := exchange(http.MethodGet, manifest, unselected, "", "", scopePrivateHost, http.StatusForbidden, conditional)
	requireScopeChallenge(t, refused, "catalog.read", "")
	var problem struct {
		ErrorCode string `json:"errorCode"`
	}
	decodeProcessJSON(t, refused.body, &problem)
	if problem.ErrorCode != "FORBIDDEN" || refused.headers.Get("ETag") != "" || bytes.Contains(refused.body, []byte(identifier)) {
		t.Fatal("conditional ARD refusal exposed snapshot evidence")
	}
	if response := exchange(http.MethodGet, manifest, good, "", "", scopePrivateHost, http.StatusNotModified, conditional); len(response.body) != 0 {
		t.Fatal("admitted conditional ARD read returned a body")
	}

	const control = "/mcp"
	const ard = "/ard/v1/mcp"
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	controlSearch := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"catalog_control_search","arguments":{"text":"scope-fixture-alpha","origins":["local"]}}}`
	ardSearch := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search","arguments":{"query":{"text":"scope-fixture-alpha"},"federation":"none"}}}`
	mcp := func(route, host, token, body string, status int) settingsExchange {
		t.Helper()
		return exchange(http.MethodPost, route, token, body, "", host, status,
			map[string]string{"Accept": "application/json, text/event-stream", "Mcp-Protocol-Version": "2025-11-25"})
	}
	result := func(response settingsExchange, value string) {
		t.Helper()
		var reply struct {
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		decodeProcessJSON(t, response.body, &reply)
		if len(reply.Error) != 0 || !bytes.Contains(reply.Result, []byte(value)) || bytes.Contains(reply.Result, []byte(`"isError":true`)) {
			t.Fatalf("admitted MCP call did not return %q", value)
		}
	}
	refusal := func(response settingsExchange, requestID string) {
		t.Helper()
		var reply struct {
			Version string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Result  json.RawMessage `json:"result"`
			Error   struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		decodeProcessJSON(t, response.body, &reply)
		if reply.Version != "2.0" || string(reply.ID) != requestID || reply.Error.Code != -32600 || len(reply.Result) != 0 {
			t.Fatal("MCP refusal did not return the expected JSON-RPC error")
		}
	}
	port := address[strings.LastIndex(address, ":"):]
	const metadataPrefix = "/.well-known/oauth-protected-resource"
	controlOrigin, ardOrigin := "http://"+address, "http://"+scopePrivateHost+port
	controlMetadata, ardMetadata := controlOrigin+metadataPrefix+control, ardOrigin+metadataPrefix+ard
	result(mcp(control, "", unselected, list, http.StatusOK), "catalog_control_search")
	result(mcp(ard, scopePrivateHost, good, list, http.StatusOK), `"name":"search"`)
	listRefused := mcp(ard, scopePrivateHost, unselected, list, http.StatusForbidden)
	requireScopeChallenge(t, listRefused, "catalog.read", ardMetadata)
	refusal(listRefused, "null")
	for _, endpoint := range []struct{ route, host, query, origin, metadata, refusalID string }{
		{control, "", controlSearch, controlOrigin, controlMetadata, "1"},
		{ard, scopePrivateHost, ardSearch, ardOrigin, ardMetadata, "null"},
	} {
		var metadata struct {
			Resource string   `json:"resource"`
			Scopes   []string `json:"scopes_supported"`
		}
		decodeProcessJSON(t, exchange(http.MethodGet, metadataPrefix+endpoint.route, "", "", "", endpoint.host, http.StatusOK).body, &metadata)
		if metadata.Resource != endpoint.origin+endpoint.route || !slices.Equal(metadata.Scopes, []string{"catalog.read"}) {
			t.Fatal("protected-resource metadata advertises a different resource or scope")
		}
		result(mcp(endpoint.route, endpoint.host, good, endpoint.query, http.StatusOK), identifier)
		callRefused := mcp(endpoint.route, endpoint.host, unselected, endpoint.query, http.StatusForbidden)
		requireScopeChallenge(t, callRefused, "catalog.read", endpoint.metadata)
		refusal(callRefused, endpoint.refusalID)
		wrong := mcp(endpoint.route, endpoint.host, foreign, endpoint.query, http.StatusUnauthorized)
		if challenge := wrong.headers.Get("WWW-Authenticate"); !strings.Contains(challenge, `error="invalid_token"`) || !strings.Contains(challenge, endpoint.metadata) {
			t.Fatal("wrong-audience MCP token did not receive the endpoint's challenge")
		}
		refusal(wrong, "null")
	}
}

func requireScopeChallenge(t *testing.T, response settingsExchange, scope, metadata string) {
	t.Helper()
	challenge := response.headers.Get("WWW-Authenticate")
	if !strings.Contains(challenge, `error="insufficient_scope"`) || !strings.Contains(challenge, `scope="`+scope+`"`) ||
		metadata != "" && !strings.Contains(challenge, `resource_metadata="`+metadata+`"`) {
		t.Fatalf("unexpected scope challenge %q for scope %q", challenge, scope)
	}
}

func requireScopeReplayRefusal(t *testing.T, response settingsExchange, resourceID string) {
	t.Helper()
	if response.headers.Get("Idempotency-Replayed") != "" || bytes.Contains(response.body, []byte(resourceID)) {
		t.Fatal("a refused scope or grant disclosed the retained command response")
	}
}
