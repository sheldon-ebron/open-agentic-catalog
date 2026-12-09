package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOIDCScopeClaimConfiguration(t *testing.T) {
	clearRuntimeEnvironment(t)
	const oidc = `{"mode":"oidc","issuer":"https://issuer.example","audience":"catalog","tenancyMode":"dedicated","dedicatedTenantId":"00000000-0000-7000-8000-000000000001"`
	for _, tc := range []struct {
		name, fields, env, want, failure string
		enforce                          bool
	}{
		{name: "omitted", want: "scope"},
		{name: "explicit scope", fields: `,"scopeClaim":"scope"`, want: "scope"},
		{name: "explicit scp", fields: `,"scopeClaim":"scp"`, want: "scp"},
		{name: "enforced default", fields: `,"enforceScopes":true`, want: "scope", enforce: true},
		{name: "enforced explicit scp", fields: `,"scopeClaim":"scp","enforceScopes":true`, want: "scp", enforce: true},
		{name: "enforced override", fields: `,"scopeClaim":"scope","enforceScopes":true`, env: "scp", want: "scp", enforce: true},
		{name: "environment scope", env: "scope", want: "scope"},
		{name: "environment scp", env: "scp", want: "scp"},
		{name: "override", fields: `,"scopeClaim":"scp"`, env: "scope", want: "scope"},
		{name: "malformed override", fields: `,"scopeClaim":"scp"`, env: "scope ", failure: "auth.scopeClaim"},
		{name: "empty", fields: `,"scopeClaim":""`, failure: "auth.scopeClaim"},
		{name: "wrong case", fields: `,"scopeClaim":"SCP"`, failure: "auth.scopeClaim"},
		{name: "unknown", fields: `,"scopeClaim":"roles"`, failure: "auth.scopeClaim"},
		{name: "null", fields: `,"scopeClaim":null`, failure: "null values"},
		{name: "null before override", fields: `,"scopeClaim":null`, env: "scp", failure: "null values"},
		{name: "array", fields: `,"scopeClaim":["scp"]`, failure: "cannot unmarshal array"},
		{name: "duplicate", fields: `,"scopeClaim":"scp","scopeClaim":"scope"`, failure: "duplicate object member"},
		{name: "wrongly cased field", fields: `,"ScopeClaim":"scp"`, failure: "unknown field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "catalog.json")
			if err := os.WriteFile(path, []byte(`{"auth":`+oidc+tc.fields+`}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.env != "" {
				t.Setenv("CATALOG_AUTH_SCOPE_CLAIM", tc.env)
			}
			cfg, err := LoadFor(path, RoleAPI)
			if tc.failure != "" {
				if err == nil || !strings.Contains(err.Error(), tc.failure) {
					t.Fatalf("load scope setting: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if report := cfg.Report().Auth; report.ScopeClaim != tc.want || report.EnforceScopes != tc.enforce {
				t.Fatalf("scope report = %#v", report)
			}
		})
	}
	t.Run("empty environment value", func(t *testing.T) {
		t.Setenv("CATALOG_AUTH_SCOPE_CLAIM", "")
		if _, err := LoadFor("", RoleAPI); err == nil || !strings.Contains(err.Error(), "CATALOG_AUTH_SCOPE_CLAIM must not be empty") {
			t.Fatalf("empty scope environment setting: %v", err)
		}
	})
	t.Run("development", func(t *testing.T) {
		cfg := validTestConfig()
		if err := cfg.ValidateFor(RoleAPI); err != nil || cfg.Report().Auth.ScopeClaim != "" {
			t.Fatalf("ordinary development scope configuration: %v", err)
		}
		cfg.Auth.ScopeClaim = new("scp")
		if err := cfg.ValidateFor(RoleAPI); err == nil || !strings.Contains(err.Error(), "OIDC-only") {
			t.Fatalf("development selector returned %v", err)
		}
	})
	t.Run("unused by worker and migration", func(t *testing.T) {
		const invalid = "private-unrecognized-selector-fixture"
		cfg := validTestConfig()
		makeProductionConfig(&cfg)
		cfg.Auth.ScopeClaim = new(invalid)
		for _, role := range []Role{RoleWorker, RoleMigration} {
			if err := cfg.ValidateFor(role); err != nil {
				t.Errorf("%s validated unused OIDC selector: %v", role, err)
			}
		}
		if raw, err := json.Marshal(cfg.Report().Auth); err != nil || strings.Contains(string(raw), "scopeClaim") || strings.Contains(string(raw), invalid) {
			t.Fatalf("redacted report did not omit the invalid selector: %v", err)
		}
	})
}
