//go:build integration

package functional_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
)

func qualifyDedicatedOpaqueProcess(ctx context.Context, t *testing.T, f processFixture, owner *pgx.Conn, cfg config.Config, apiDSN string) {
	t.Helper()
	f.t = t
	const issuer = "https://dedicated-opaque.example.test"
	const foreignTenant = "00000000-0000-7000-8000-000000000002"
	provider := startOpaqueIssuer(t, issuer)
	secretFile := filepath.Join(t.TempDir(), "dedicated-client-secret")
	writeOpaqueSecret(t, secretFile, provider.initialSecret)
	cfg.HTTP.Address = processAddress(ctx, t)
	cfg.HTTP.PublicBaseURL = "http://" + cfg.HTTP.Address
	cfg.LogLevel, cfg.LogFormat = "info", "json"
	cfg.Auth = config.Auth{
		Mode: "introspection", Issuer: issuer, Audience: opaqueAudience, TenancyMode: "dedicated", DedicatedTenantID: f.tenantID,
		TrustBundleFile: provider.trustFile, EnforceScopes: true,
		Introspection: &config.Introspection{Endpoint: provider.server.URL + "/oauth/introspect", ClientID: opaqueVerifierClient, ClientSecretFile: secretFile},
	}
	p := opaqueProcess{t: t, fixture: f, address: cfg.HTTP.Address, owner: owner}
	profile := f.configuration("opaque-dedicated", cfg)
	const localSubject = "dedicated-local-member"
	const foreignSubject = "dedicated-foreign-member"
	local := p.provision(ctx, profile, issuer, f.tenantID, "", localSubject)
	foreign := p.provision(ctx, profile, issuer, foreignTenant, "", foreignSubject)
	if local.RealmID == "" || foreign.RealmID == "" || local.RealmID == foreign.RealmID || local.MembershipID == foreign.MembershipID {
		t.Fatal("dedicated fixture did not provision independent tenant memberships")
	}
	issue := func(subject string) string {
		t.Helper()
		now := time.Now().UTC()
		token := provider.exchangeCode(ctx, t, opaqueGrant{issuer: issuer, subject: subject, audience: opaqueAudience,
			organization: opaqueOtherOrg, scope: "catalog.read", issued: now, expiry: now.Add(5 * time.Minute)}).Access
		provider.requireStatus(ctx, t, token, true)
		return token
	}
	valid, foreignOnly := issue(localSubject), issue(foreignSubject)
	command := f.command(ctx, "catalogctl", apiDSN, "diagnostics", "--role", "api", "--config", profile)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	issuedRequests := provider.requests.Load()
	if err := command.Run(); err != nil {
		t.Fatal("compiled API diagnostics failed to load the dedicated verifier")
	}
	f.counters(command)
	var diagnostic struct {
		Status        string
		Configuration config.Report
	}
	decodeProcessJSON(t, stdout.Bytes(), &diagnostic)
	trust, err := os.ReadFile(provider.trustFile)
	if err != nil {
		t.Fatal("could not read owned issuer trust bytes")
	}
	auth := diagnostic.Configuration.Auth
	if diagnostic.Status != "ready" || auth.Mode != "introspection" || !auth.IntrospectionConfigured ||
		!auth.TrustBundleConfigured || auth.TrustBundleDigest != fmt.Sprintf("sha256:%x", sha256.Sum256(trust)) ||
		provider.requests.Load() != issuedRequests || !bytes.Contains(stderr.Bytes(), []byte(`"event":"process.logging_configured"`)) {
		t.Fatal("dedicated diagnostics did not report the loaded trust without an issuer exchange")
	}
	for _, private := range []string{valid, foreignOnly, provider.initialSecret, secretFile, provider.trustFile, cfg.Auth.Introspection.Endpoint, "BEGIN CERTIFICATE"} {
		if bytes.Contains(stdout.Bytes(), []byte(private)) || bytes.Contains(stderr.Bytes(), []byte(private)) {
			t.Fatal("dedicated diagnostics disclosed private verifier inputs")
		}
	}

	const selfPath = "/api/v1/me"
	untrusted := cfg
	untrusted.Auth.TrustBundleFile = ""
	untrustedProfile := f.configuration("opaque-dedicated-system-roots", untrusted)
	for _, check := range []struct {
		name, configPath string
		trusted          bool
	}{
		{name: "private trust selects the configured tenant", configPath: profile, trusted: true},
		{name: "missing private trust", configPath: untrustedProfile},
		{name: "restored configuration after restart", configPath: profile, trusted: true},
	} {
		t.Run(check.name, func(t *testing.T) {
			fixture := f
			fixture.t = t
			process := p
			process.t, process.fixture = t, fixture
			before := provider.requests.Load()
			stop := fixture.start(ctx, "api", apiDSN, check.configPath, p.address)
			defer stop()
			if provider.requests.Load() != before {
				t.Fatal("dedicated API readiness depended on token verification")
			}
			if !check.trusted {
				process.requireFailure(process.read(ctx, selfPath, valid, http.StatusServiceUnavailable), "DEPENDENCY_UNAVAILABLE", "", false)
				if provider.requests.Load() != before {
					t.Fatal("an untrusted TLS issuer received a bearer or verifier credential")
				}
				return
			}
			var self struct {
				TenantID, MembershipID, Subject string
			}
			decodeProcessJSON(t, process.read(ctx, selfPath, valid, http.StatusOK).body, &self)
			if self.TenantID != f.tenantID || self.MembershipID != local.MembershipID || self.Subject != localSubject {
				t.Fatal("issuer organization hints replaced the configured tenant binding")
			}
			denied := process.exchange(ctx, http.MethodGet, selfPath, foreignOnly, "", "", "", http.StatusUnauthorized,
				map[string]string{"X-Tenant-ID": foreignTenant})
			process.requireFailure(denied, "UNAUTHENTICATED", `error="invalid_token"`, false)
			if provider.requests.Load() != before+2 || bytes.Contains(denied.body, []byte(foreign.MembershipID)) {
				t.Fatal("dedicated verification did not preserve the current tenant-only membership boundary")
			}
		})
	}

	t.Run("disabled scope ceiling still requires a valid introspection response", func(t *testing.T) {
		fixture := f
		fixture.t = t
		process := p
		process.t, process.fixture = t, fixture
		withoutCeiling := cfg
		withoutCeiling.Auth.EnforceScopes = false
		stop := fixture.start(ctx, "api", apiDSN, fixture.configuration("opaque-dedicated-without-ceiling", withoutCeiling), p.address)
		defer stop()

		var self struct {
			MembershipID     string
			ScopeEnforcement bool
			Scopes           []string
		}
		decodeProcessJSON(t, process.read(ctx, selfPath, valid, http.StatusOK).body, &self)
		if self.MembershipID != local.MembershipID || self.ScopeEnforcement || self.Scopes == nil || len(self.Scopes) != 0 {
			t.Fatal("disabled scope enforcement changed the caller or reported a scope ceiling")
		}
		previous := provider.setAccessScope(t, valid, "")
		defer provider.setAccessScope(t, valid, previous)
		const path = "/api/v1/namespaces?limit=1"
		process.read(ctx, path, valid, http.StatusOK)
		process.requireFailure(process.read(ctx, path, foreignOnly, http.StatusUnauthorized), "UNAUTHENTICATED", `error="invalid_token"`, false)

		restore := provider.faultResponse(valid, func(w http.ResponseWriter, _ *http.Request) {
			writeOAuthFixture(w, http.StatusOK, map[string]any{
				"active": true, "token_type": "Bearer", "iss": issuer, "sub": localSubject, "aud": opaqueAudience,
				"exp": time.Now().Add(time.Minute).Unix(), "scope": nil,
			})
		})
		process.requireFailure(process.read(ctx, path, valid, http.StatusServiceUnavailable), "DEPENDENCY_UNAVAILABLE", "", false)
		restore()
		process.read(ctx, path, valid, http.StatusOK)
	})
}
