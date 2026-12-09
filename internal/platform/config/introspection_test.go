package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testIntrospectionConfig(t *testing.T) Config {
	t.Helper()
	cfg := validTestConfig()
	makeProductionConfig(&cfg)
	cfg.Auth.Mode = "introspection"
	cfg.Auth.Introspection = &Introspection{
		Endpoint: "https://identity.example.test/introspect", ClientID: "catalog-api",
		ClientSecretFile: filepath.Join(t.TempDir(), "client-secret"),
	}
	return cfg
}

func TestIntrospectionConfigurationModes(t *testing.T) {
	for _, tc := range []struct {
		name, failure string
		change        func(*Config)
	}{
		{name: "dedicated"},
		{name: "shared", change: func(c *Config) {
			c.Auth.TenancyMode, c.Auth.DedicatedTenantID, c.Auth.OrganizationClaim = "shared", "", "company"
		}},
		{name: "anonymous MCP", change: func(c *Config) {
			c.Discovery.Hosts = []DiscoveryHost{{Host: "discovery.example.test", TenantID: c.Auth.DedicatedTenantID, PublisherDomain: "discovery.example.test", Mode: "anonymous", MCPEnabled: true}}
		}},
		{name: "HTTPS IPv6 endpoint", change: func(c *Config) { c.Auth.Introspection.Endpoint = "https://[::1]:9443/oauth/introspect" }},
		{name: "unknown mode", failure: "auth.mode must be", change: func(c *Config) { c.Auth.Mode = "automatic" }},
		{name: "missing introspection", failure: "requires auth.introspection", change: func(c *Config) { c.Auth.Introspection = nil }},
		{name: "JWT selector", failure: "only in OIDC", change: func(c *Config) { c.Auth.ScopeClaim = new("scope") }},
		{name: "retained development identities", failure: "development identities are forbidden", change: func(c *Config) { c.Auth.DevelopmentTokens = validTestConfig().Auth.DevelopmentTokens }},
		{name: "OIDC with introspection", failure: "requires introspection mode", change: func(c *Config) { c.Auth.Mode = "oidc" }},
		{name: "development with introspection", failure: "requires introspection mode", change: func(c *Config) {
			c.Auth = Auth{Mode: "development", Introspection: c.Auth.Introspection}
		}},
		{name: "HTTP issuer", failure: "issuer must be", change: func(c *Config) { c.Auth.Issuer = "http://identity.example.test" }},
		{name: "missing client", failure: "clientId", change: func(c *Config) { c.Auth.Introspection.ClientID = "" }},
		{name: "relative secret path", failure: "clientSecretFile", change: func(c *Config) { c.Auth.Introspection.ClientSecretFile = "client-secret" }},
		{name: "unclean secret path", failure: "clientSecretFile", change: func(c *Config) { c.Auth.Introspection.ClientSecretFile = "/etc/private/../secret" }},
		{name: "relative trust path", failure: "trustBundleFile", change: func(c *Config) { c.Auth.TrustBundleFile = "trust.pem" }},
		{name: "Control MCP", failure: "Control HTTP MCP", change: func(c *Config) { c.MCP.Enabled = true }},
		{name: "authenticated ARD MCP", failure: "ARD HTTP MCP", change: func(c *Config) {
			c.Discovery.Hosts = []DiscoveryHost{
				{Host: "anonymous.example.test", TenantID: c.Auth.DedicatedTenantID, PublisherDomain: "anonymous.example.test", Mode: "anonymous", MCPEnabled: true},
				{Host: "discovery.example.test", TenantID: c.Auth.DedicatedTenantID, PublisherDomain: "discovery.example.test", Mode: "authenticated", MCPEnabled: true},
			}
		}},
		{name: "reserved organization claim", failure: "distinct provider extension", change: func(c *Config) {
			c.Auth.TenancyMode, c.Auth.DedicatedTenantID, c.Auth.OrganizationClaim = "shared", "", "scope"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testIntrospectionConfig(t)
			if tc.change != nil {
				tc.change(&cfg)
			}
			err := cfg.ValidateFor(RoleAPI)
			if tc.failure == "" && err != nil || tc.failure != "" && (err == nil || !strings.Contains(err.Error(), tc.failure)) {
				t.Fatalf("API validation = %v, want %q", err, tc.failure)
			}
		})
	}
	for _, endpoint := range []string{
		"", "/introspect", "http://localhost/introspect", "https:///introspect", "https://user@issuer.test/introspect",
		"https://issuer.test/introspect?", "https://issuer.test/introspect?x=1", "https://issuer.test/introspect#",
		"https://issuer.test:0/introspect", "https://issuer.test:65536/introspect", "https://issuer.test/%zz",
	} {
		cfg := testIntrospectionConfig(t)
		cfg.Auth.Introspection.Endpoint = endpoint
		if err := cfg.ValidateFor(RoleAPI); err == nil || !strings.Contains(err.Error(), "introspection.endpoint") {
			t.Errorf("unexpected validation for %q: %v", endpoint, err)
		}
	}
}

func TestIntrospectionConfigurationFileIsClosed(t *testing.T) {
	t.Parallel()
	const valid = `"endpoint":"https://identity.example.test/introspect","clientId":"catalog-api","clientSecretFile":"/run/secrets/introspection"`
	for _, tc := range []struct {
		name, fields, failure string
	}{
		{name: "exact file fields", fields: valid},
		{name: "inline secret", fields: valid + `,"clientSecret":"synthetic-private-value"`, failure: `unknown field "clientSecret"`},
		{name: "wrong key case", fields: strings.Replace(valid, `"clientSecretFile"`, `"ClientSecretFile"`, 1), failure: `unknown field "ClientSecretFile"`},
		{name: "duplicate endpoint", fields: valid + `,"endpoint":"https://other.example.test/check"`, failure: "duplicate"},
		{name: "explicit null", fields: strings.Replace(valid, `"/run/secrets/introspection"`, `null`, 1), failure: "null values"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			raw := []byte(`{"auth":{"mode":"introspection","introspection":{` + tc.fields + `}}}`)
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := Defaults()
			err := decodeFile(path, &cfg)
			if tc.failure != "" {
				if err == nil || !strings.Contains(err.Error(), tc.failure) || strings.Contains(err.Error(), "synthetic-private-value") {
					t.Fatalf("configuration file failure was not safely classified: %v", err)
				}
				return
			}
			want := Introspection{Endpoint: "https://identity.example.test/introspect", ClientID: "catalog-api", ClientSecretFile: "/run/secrets/introspection"}
			if err != nil || cfg.Auth.Mode != "introspection" || cfg.Auth.Introspection == nil || *cfg.Auth.Introspection != want {
				t.Fatalf("valid configuration file did not load exactly: %v", err)
			}
		})
	}
}

func TestIntrospectionRuntimeSecretIsolationAndReport(t *testing.T) {
	clearRuntimeEnvironment(t)
	cfg := testIntrospectionConfig(t)
	t.Setenv("CATALOG_CURSOR_SIGNING_KEY", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	const credential = "private+fixture!client:secret"
	path := cfg.Auth.Introspection.ClientSecretFile
	if err := ValidateRuntimeSecrets(cfg, RoleAPI); err == nil || strings.Contains(err.Error(), path) {
		t.Fatalf("missing API secret was not safely rejected: %v", err)
	}
	for _, role := range []Role{RoleWorker, RoleMigration} {
		withoutVerifier := cfg
		withoutVerifier.Auth.Introspection = nil
		if err := withoutVerifier.ValidateFor(role); err != nil {
			t.Fatalf("%s required the API-only verifier configuration: %v", role, err)
		}
		if err := ValidateRuntimeSecrets(cfg, role); err != nil {
			t.Fatalf("%s attempted to load an API credential: %v", role, err)
		}
	}
	for _, value := range []string{"", " ", "embedded\nnewline", "bad\x00credential", "unicode-é", strings.Repeat("a", 4097), credential + "\n\n"} {
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := cfg.Auth.Introspection.ClientSecret(); err == nil {
			t.Fatal("accepted malformed credential input")
		}
	}
	if err := os.WriteFile(path, []byte(credential+"\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := cfg.Auth.Introspection.ClientSecret(); err != nil || got != credential {
		t.Fatal("valid mounted credential did not round-trip")
	}
	if err := ValidateRuntimeSecrets(cfg, RoleAPI); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "config.json")
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CATALOG_AUTH_INTROSPECTION_CLIENT_ID", "overridden-client")
	t.Setenv("CATALOG_AUTH_INTROSPECTION_ENDPOINT", "https://override.example.test/check")
	overridePath := filepath.Join(t.TempDir(), "override-secret")
	t.Setenv("CATALOG_AUTH_INTROSPECTION_CLIENT_SECRET_FILE", overridePath)
	loaded, err := LoadFor(file, RoleAPI)
	if err != nil {
		t.Fatalf("introspection environment precedence: %v", err)
	}
	want := Introspection{
		ClientID: "overridden-client", Endpoint: "https://override.example.test/check",
		ClientSecretFile: overridePath,
	}
	if loaded.Auth.Introspection == nil || *loaded.Auth.Introspection != want {
		t.Fatal("introspection environment inputs did not replace the file configuration")
	}
	report := loaded.Report().Auth
	raw, err = json.Marshal(report)
	if err != nil || report.Mode != "introspection" || !report.IntrospectionConfigured || report.ScopeClaim != "" {
		t.Fatalf("unexpected introspection report: %+v", report)
	}
	for _, private := range []string{credential, want.ClientSecretFile, want.ClientID, want.Endpoint} {
		if strings.Contains(string(raw), private) {
			t.Fatal("configuration report disclosed private introspection inputs")
		}
	}
}

func TestIntrospectionEnvironmentCreatesConfiguration(t *testing.T) {
	t.Parallel()
	cfg := testIntrospectionConfig(t)
	want := *cfg.Auth.Introspection
	cfg.Auth.Introspection = nil
	values := map[string]string{
		"CATALOG_AUTH_INTROSPECTION_ENDPOINT":           want.Endpoint,
		"CATALOG_AUTH_INTROSPECTION_CLIENT_ID":          want.ClientID,
		"CATALOG_AUTH_INTROSPECTION_CLIENT_SECRET_FILE": want.ClientSecretFile,
	}
	if err := applyEnvironment(&cfg, func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ValidateFor(RoleAPI); err != nil || cfg.Auth.Introspection == nil || *cfg.Auth.Introspection != want {
		t.Fatalf("environment-only introspection did not configure the API: %v", err)
	}
	partial := cfg
	partial.Auth.Introspection = nil
	if err := applyEnvironment(&partial, func(name string) (string, bool) {
		return want.ClientID, name == "CATALOG_AUTH_INTROSPECTION_CLIENT_ID"
	}); err != nil {
		t.Fatal(err)
	}
	if err := partial.ValidateFor(RoleAPI); err == nil || !strings.Contains(err.Error(), "introspection.endpoint") {
		t.Fatalf("partial introspection environment bypassed startup validation: %v", err)
	}
}

func TestIntrospectionClientSecretFileContract(t *testing.T) {
	t.Parallel()
	if _, err := (*Introspection)(nil).ClientSecret(); err == nil {
		t.Fatal("accepted an absent verifier configuration")
	}
	dir := t.TempDir()
	if _, err := (&Introspection{ClientSecretFile: dir}).ClientSecret(); err == nil || !strings.Contains(err.Error(), "bounded regular file") {
		t.Fatalf("accepted a directory as a verifier credential: %v", err)
	}
	file := filepath.Join(dir, "current")
	projected := filepath.Join(dir, "projected")
	if err := os.Symlink("current", projected); err != nil {
		t.Fatal(err)
	}
	settings := Introspection{ClientSecretFile: projected}
	credential := strings.Repeat("a", 4096)
	for _, tc := range []struct {
		name, suffix string
		valid        bool
	}{
		{name: "no line ending", valid: true},
		{name: "LF", suffix: "\n", valid: true},
		{name: "CRLF", suffix: "\r\n", valid: true},
		{name: "lone CR", suffix: "\r"},
		{name: "one byte over limit", suffix: "x\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(file, []byte(credential+tc.suffix), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := settings.ClientSecret()
			if tc.valid {
				if err != nil || got != credential {
					t.Fatalf("could not read the bounded projected credential: %v", err)
				}
			} else if err == nil || got != "" {
				t.Fatal("invalid credential bytes were admitted")
			}
		})
	}
}
