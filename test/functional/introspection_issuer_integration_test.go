//go:build integration

package functional_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	opaqueVerifierClient = "catalog-introspection"
	opaqueIssuingClient  = "fixture-caller"
	opaqueAudience       = "opaque-catalog"
	opaqueOrganization   = "organization"
)

type opaqueGrant struct {
	issuer, subject, audience, organization, scope string
	issued, expiry                                 time.Time
}

type opaqueTokenPair struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token,omitempty"`
	Type    string `json:"token_type"`
}

// opaqueIssuer models the independent authority on an owned HTTPS listener.
// Test-created authorization codes stand in for consent by a synthetic subject.
// Only the registered resource verifier may introspect, and it sees active
// access tokens only. The issuing client can separately exercise refresh.
type opaqueIssuer struct {
	server                                     *httptest.Server
	issuer, trustFile, initialSecret, appProof string
	mu                                         sync.Mutex
	secret                                     string
	codes, access, refresh                     map[string]opaqueGrant
	responseOverrides                          map[string]opaqueGrant
	responseFaults                             map[string]http.HandlerFunc
	requests                                   atomic.Int32
	outage                                     atomic.Bool
}

func startOpaqueIssuer(t *testing.T, issuer string) *opaqueIssuer {
	t.Helper()
	fixture := &opaqueIssuer{issuer: issuer, initialSecret: rand.Text(), appProof: rand.Text(),
		codes: make(map[string]opaqueGrant), access: make(map[string]opaqueGrant), refresh: make(map[string]opaqueGrant),
		responseOverrides: make(map[string]opaqueGrant), responseFaults: make(map[string]http.HandlerFunc)}
	fixture.secret = fixture.initialSecret
	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth/token", fixture.issue)
	mux.HandleFunc("POST /oauth/introspect", fixture.introspect)
	fixture.server = httptest.NewTLSServer(mux)
	t.Cleanup(fixture.server.Close)
	fixture.trustFile = filepath.Join(t.TempDir(), "opaque-ca.pem")
	if err := os.WriteFile(fixture.trustFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: fixture.server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func (i *opaqueIssuer) issue(w http.ResponseWriter, r *http.Request) {
	user, pass, basic := r.BasicAuth()
	if !basic || user != opaqueIssuingClient || pass != i.appProof {
		writeOAuthFixture(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	if err := r.ParseForm(); err != nil {
		writeOAuthFixture(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	var grant opaqueGrant
	var known bool
	var pair opaqueTokenPair
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		code := r.PostForm.Get("code")
		grant, known = i.codes[code]
		delete(i.codes, code)
		if known {
			pair.Refresh = rand.Text()
			i.refresh[pair.Refresh] = grant
		}
	case "refresh_token":
		grant, known = i.refresh[r.PostForm.Get("refresh_token")]
	}
	if !known {
		writeOAuthFixture(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	pair.Access, pair.Type = rand.Text(), "Bearer"
	i.access[pair.Access] = grant
	w.Header().Set("Cache-Control", "no-store")
	writeOAuthFixture(w, http.StatusOK, pair)
}

func (i *opaqueIssuer) introspect(w http.ResponseWriter, r *http.Request) {
	i.requests.Add(1)
	user, pass, basic := r.BasicAuth()
	i.mu.Lock()
	secret := i.secret
	i.mu.Unlock()
	if !basic || user != opaqueVerifierClient || pass != secret {
		writeOAuthFixture(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	if i.outage.Load() {
		writeOAuthFixture(w, http.StatusServiceUnavailable, map[string]string{"error": "temporarily_unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil || len(r.PostForm["token"]) != 1 || r.PostForm.Get("token_type_hint") != "access_token" || len(r.PostForm) != 2 {
		writeOAuthFixture(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	token := r.PostForm.Get("token")
	i.mu.Lock()
	grant, known := i.access[token]
	override, overridden := i.responseOverrides[token]
	fault := i.responseFaults[token]
	i.mu.Unlock()
	if !known || grant.issuer != i.issuer || grant.audience != opaqueAudience || !time.Now().Before(grant.expiry) {
		writeOAuthFixture(w, http.StatusOK, map[string]bool{"active": false})
		return
	}
	if fault != nil {
		fault(w, r)
		return
	}
	if overridden {
		grant = override
	}
	writeOAuthFixture(w, http.StatusOK, map[string]any{
		"active": true, "token_type": "Bearer", "iss": grant.issuer, "sub": grant.subject, "aud": []string{grant.audience},
		"exp": grant.expiry.Unix(), "iat": grant.issued.Unix(), opaqueOrganization: grant.organization, "scope": grant.scope,
		"roles": []string{"tenant_admin"}, "groups": []string{"administrators"}, "scp": "tenant.admin",
		"tenant_id": "00000000-0000-7000-8000-000000000001",
	})
}

// faultResponse changes the reply only after the fixture admits the credential.
func (i *opaqueIssuer) faultResponse(token string, fault http.HandlerFunc) func() {
	i.mu.Lock()
	i.responseFaults[token] = fault
	i.mu.Unlock()
	return func() {
		i.mu.Lock()
		delete(i.responseFaults, token)
		i.mu.Unlock()
	}
}

// requireStatus exercises the issuer's resource and token-use policy directly.
func (i *opaqueIssuer) requireStatus(ctx context.Context, t *testing.T, token string, wantActive bool) {
	t.Helper()
	response := i.oauthRequest(ctx, t, "/oauth/introspect", opaqueVerifierClient, i.initialSecret,
		url.Values{"token": {token}, "token_type_hint": {"access_token"}}, http.StatusOK)
	defer func() { _ = response.Body.Close() }()
	var result struct {
		Active *bool `json:"active"`
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil || result.Active == nil || *result.Active != wantActive {
		t.Fatalf("issuer did not return active=%t for its owned credential", wantActive)
	}
}

// misreport changes only the response for an admitted fixture access token.
// This models a faulty issuer without weakening ordinary fixture admission.
func (i *opaqueIssuer) misreport(ctx context.Context, t *testing.T, grant, response opaqueGrant) string {
	t.Helper()
	token := i.exchangeCode(ctx, t, grant).Access
	i.mu.Lock()
	i.responseOverrides[token] = response
	i.mu.Unlock()
	i.requireStatus(ctx, t, token, true)
	return token
}

// setAccessScope changes the provider's scope for the same stored access token.
func (i *opaqueIssuer) setAccessScope(t *testing.T, token, scope string) string {
	t.Helper()
	i.mu.Lock()
	defer i.mu.Unlock()
	grant, ok := i.access[token]
	if !ok {
		t.Fatal("scope change requires an issued opaque access token")
	}
	previous := grant.scope
	grant.scope = scope
	i.access[token] = grant
	return previous
}

func writeOAuthFixture(w http.ResponseWriter, status int, value any) {
	raw, err := json.Marshal(value)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func (i *opaqueIssuer) oauthRequest(ctx context.Context, t *testing.T, path, client, proof string, values url.Values, status int) *http.Response {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, i.server.URL+path, strings.NewReader(values.Encode()))
	if err != nil {
		t.Fatal("could not construct owned issuer request")
	}
	request.SetBasicAuth(client, proof)
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := i.server.Client().Do(request) // #nosec G704 -- request targets the owned loopback TLS listener.
	if err != nil {
		t.Fatal("owned OAuth issuer exchange failed")
	}
	if response.StatusCode != status {
		_ = response.Body.Close()
		t.Fatalf("owned issuer returned %d, want %d", response.StatusCode, status)
	}
	return response
}

func (i *opaqueIssuer) exchangeCode(ctx context.Context, t *testing.T, grant opaqueGrant) opaqueTokenPair {
	t.Helper()
	code := rand.Text()
	i.mu.Lock()
	i.codes[code] = grant
	i.mu.Unlock()
	return i.exchange(ctx, t, url.Values{"grant_type": {"authorization_code"}, "code": {code}})
}

func (i *opaqueIssuer) exchange(ctx context.Context, t *testing.T, values url.Values) opaqueTokenPair {
	t.Helper()
	response := i.oauthRequest(ctx, t, "/oauth/token", opaqueIssuingClient, i.appProof, values, http.StatusOK)
	defer func() { _ = response.Body.Close() }()
	var pair opaqueTokenPair
	if err := json.NewDecoder(response.Body).Decode(&pair); err != nil || pair.Access == "" || pair.Type != "Bearer" {
		t.Fatal("local OAuth token exchange did not return an opaque Bearer access token")
	}
	return pair
}
