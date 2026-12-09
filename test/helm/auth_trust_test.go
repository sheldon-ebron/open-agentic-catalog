//go:build helm

package helm_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
)

func TestIntrospectionProfileProjectsOnlyItsAPISecret(t *testing.T) {
	const mountedPath = "/etc/open-agentic-catalog/introspection/client-secret"
	const endpoint = "https://identity.example.test/introspect"
	const mode = "configEnv.CATALOG_AUTH_MODE=introspection"
	const credentialRef = "auth.introspection.clientSecret.name=owned-introspection,auth.introspection.clientSecret.key=verifier" // #nosec G101 -- Synthetic Helm object and key names.
	selection := []string{"--set-string", mode, "--set-string", "auth.introspection.endpoint=" + endpoint,
		"--set-string", "auth.introspection.clientId=owned-client", "--set-string", credentialRef,
		"--set-string", "auth.trustBundleConfigMap=owned-introspection-ca"}
	objects := renderChart(t, selection...)
	private := filepath.Join(t.TempDir(), "client-secret")
	if err := os.WriteFile(private, []byte("owned-private-fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixtures := renderedConfigFixtures{files: map[string]string{mountedPath: private}}
	validateRenderedConfigurationWithFixtures(t, objects, fixtures)
	loaded, err := loadRenderedConfiguration(t, objects, config.RoleAPI, fixtures)
	if err != nil || loaded.Auth.Introspection == nil || loaded.Auth.Introspection.Endpoint != endpoint || loaded.Auth.Introspection.ClientID != "owned-client" {
		t.Fatalf("rendered API lost the configured introspection endpoint: %v", err)
	}
	for _, role := range []config.Role{config.RoleAPI, config.RoleWorker, config.RoleMigration} {
		kind := "Deployment"
		if role == config.RoleMigration {
			kind = "Job"
		}
		pod := mapAt(t, oneObject(t, objects, kind, string(role)), "spec", "template", "spec")
		container := asMap(t, sliceAt(t, pod, "containers")[0])
		for _, key := range []string{"CATALOG_AUTH_INTROSPECTION_ENDPOINT", "CATALOG_AUTH_INTROSPECTION_CLIENT_ID", "CATALOG_AUTH_INTROSPECTION_CLIENT_SECRET_FILE", "CATALOG_AUTH_TRUST_BUNDLE_FILE"} {
			if _, present := environmentEntry(t, container, key); present != (role == config.RoleAPI) {
				t.Fatalf("%s received wrong introspection input %s", role, key)
			}
		}
		for _, field := range []struct {
			values []any
			mount  bool
		}{
			{sliceAt(t, pod, "volumes"), false}, {sliceAt(t, container, "volumeMounts"), true},
		} {
			found := false
			for _, item := range field.values {
				entry := asMap(t, item)
				if entry["name"] != "introspection-credential" {
					continue
				}
				found = true
				if field.mount {
					if entry["readOnly"] != true || stringAt(t, entry, "mountPath")+"/client-secret" != mountedPath {
						t.Fatal("introspection credential is not projected read-only at the configured path")
					}
				} else {
					items := sliceAt(t, entry, "secret", "items")
					if stringAt(t, entry, "secret", "secretName") != "owned-introspection" || len(items) != 1 ||
						stringAt(t, items[0], "key") != "verifier" || stringAt(t, items[0], "path") != "client-secret" {
						t.Fatal("introspection projection did not select the configured Secret key")
					}
				}
			}
			if found != (role == config.RoleAPI) {
				t.Fatalf("%s had the wrong introspection credential projection", role)
			}
		}
	}
	for _, tc := range []struct {
		flags   []string
		message string
	}{
		{[]string{"--set-string", mode}, "auth.introspection is required"},
		{append(slices.Clone(selection), "--set-string", "configEnv.CATALOG_AUTH_SCOPE_CLAIM=scp"), "introspection mode forbids"},
		{append(slices.Clone(selection), "--set-string", "configEnv.CATALOG_MCP_ENABLED=true"), "introspection mode forbids"},
		{append(slices.Clone(selection), "--set-literal", `configEnv.CATALOG_DISCOVERY_HOSTS=[{"host":"catalog.example.test","tenantId":"00000000-0000-7000-8000-000000000001","publisherDomain":"catalog.example.test","mode":"authenticated","mcpEnabled":true}]`), "introspection mode forbids authenticated ARD HTTP MCP"},
	} {
		output, err := helm(t, append([]string{"template", testRelease, chartPath(t)}, tc.flags...)...)
		if err == nil || !strings.Contains(output, tc.message) {
			t.Fatalf("helm did not reject invalid introspection values with %q: %v", tc.message, err)
		}
	}
}

func TestOIDCTrustMountIsAPIOnly(t *testing.T) {
	baseline := renderChart(t)
	objects := renderChart(t, "--set-string", "auth.trustBundleConfigMap=issuer-roots-v1")
	for _, role := range []string{"api", "worker", "migration"} {
		kind := "Deployment"
		if role == "migration" {
			kind = "Job"
		}
		resource := oneObject(t, objects, kind, role)
		pod := mapAt(t, resource, "spec", "template", "spec")
		container := asMap(t, asSlice(t, pod["containers"])[0])
		entry, present := environmentEntry(t, container, "CATALOG_AUTH_TRUST_BUNDLE_FILE")
		if present != (role == "api") {
			t.Fatalf("%s trust environment presence = %t", role, present)
		}
		mountFound, volumeFound := false, false
		for _, item := range asSlice(t, container["volumeMounts"]) {
			mount := asMap(t, item)
			if stringAt(t, mount, "name") == "oidc-trust" {
				mountFound = true
				if mount["readOnly"] != true || stringAt(t, mount, "mountPath") != "/etc/open-agentic-catalog/oidc/trust" {
					t.Fatal("OIDC trust mount is not fixed and read-only")
				}
			}
		}
		for _, item := range asSlice(t, pod["volumes"]) {
			volume := asMap(t, item)
			if stringAt(t, volume, "name") == "oidc-trust" {
				volumeFound = true
				if stringAt(t, volume, "configMap", "name") != "issuer-roots-v1" {
					t.Fatal("OIDC trust references the wrong ConfigMap")
				}
				items := sliceAt(t, volume, "configMap", "items")
				if len(items) != 1 || stringAt(t, asMap(t, items[0]), "key") != "ca.pem" || stringAt(t, asMap(t, items[0]), "path") != "ca.pem" {
					t.Fatal("OIDC trust must project only ca.pem")
				}
			}
		}
		if mountFound != (role == "api") || volumeFound != (role == "api") {
			t.Fatalf("%s trust mount = %t, volume = %t", role, mountFound, volumeFound)
		}
		if role == "api" && stringAt(t, entry, "value") != "/etc/open-agentic-catalog/oidc/trust/ca.pem" {
			t.Fatal("API trust path and mount disagree")
		}
		if role != "migration" {
			before := stringAt(t, oneObject(t, baseline, kind, role), "spec", "template", "metadata", "annotations", "checksum/config")
			after := stringAt(t, resource, "spec", "template", "metadata", "annotations", "checksum/config")
			if (before != after) != (role == "api") {
				t.Fatalf("%s configuration digest did not preserve API-only trust rollout", role)
			}
		}
	}
	if _, found := mapAt(t, oneObject(t, objects, "ConfigMap", "configuration"), "data")["CATALOG_AUTH_TRUST_BUNDLE_FILE"]; found {
		t.Fatal("shared configuration must not distribute the API-only trust path")
	}
	validateRenderedConfiguration(t, objects)
}

func TestSPIREValuesSelectOnlyTheConfiguredIssuer(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		issuer    string
		privateCA bool
	}{
		{name: "default", issuer: "https://identity.example.com"},
		{name: "workload issuer", args: []string{"--values", chartPath(t, "examples", "spire-values.yaml")}, issuer: "https://identity.test:8447", privateCA: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := renderChart(t, tc.args...)
			validateRenderedConfiguration(t, objects)
			data := mapAt(t, oneObject(t, objects, "ConfigMap", "configuration"), "data")
			if data["CATALOG_AUTH_MODE"] != "oidc" || data["CATALOG_AUTH_ISSUER"] != tc.issuer {
				t.Fatalf("unexpected authentication mode or issuer: %v, %v", data["CATALOG_AUTH_MODE"], data["CATALOG_AUTH_ISSUER"])
			}
			if data["CATALOG_CREDENTIAL_RESOLUTION_ENABLED"] != "false" {
				t.Fatal("selecting the inbound issuer enabled outbound credentials")
			}
			api := oneObject(t, objects, "Deployment", "api")
			mounted := false
			for _, item := range sliceAt(t, api, "spec", "template", "spec", "volumes") {
				volume := asMap(t, item)
				if volume["name"] == "oidc-trust" {
					mounted = true
					if stringAt(t, volume, "configMap", "name") != "spire-issuer-ca" {
						t.Fatal("API would load a different issuer CA")
					}
				}
			}
			if mounted != tc.privateCA {
				t.Fatalf("issuer CA mounted = %t", mounted)
			}
		})
	}
}

func TestSPIRESourceValuesKeepOperatorAuthentication(t *testing.T) {
	operator := filepath.Join(t.TempDir(), "operator.yaml")
	const values = `auth:
  trustBundleConfigMap: operator-ca
configEnv:
  CATALOG_AUTH_ISSUER: https://operator.example
  CATALOG_AUTH_AUDIENCE: operator-api
  CATALOG_AUTH_TENANCY_MODE: shared
  CATALOG_AUTH_ORGANIZATION_CLAIM: tenant
  CATALOG_AUTH_SCOPE_CLAIM: scp
  CATALOG_AUTH_ENFORCE_SCOPES: "true"
`
	if err := os.WriteFile(operator, []byte(values), 0o600); err != nil {
		t.Fatal(err)
	}
	objects := renderChart(t, "--values", operator, "--values", chartPath(t, "examples", "spire-source-values.yaml"))
	validateRenderedConfigurationWithFixtures(t, objects, renderedConfigFixtures{
		externalPolicies: map[string]map[string]string{"spire-source-policy": {"policy.json": testExternalPolicy}},
	})
	data := mapAt(t, oneObject(t, objects, "ConfigMap", "configuration"), "data")
	for key, want := range map[string]string{
		"CATALOG_AUTH_ISSUER": "https://operator.example", "CATALOG_AUTH_AUDIENCE": "operator-api",
		"CATALOG_AUTH_TENANCY_MODE": "shared", "CATALOG_AUTH_ORGANIZATION_CLAIM": "tenant",
		"CATALOG_AUTH_SCOPE_CLAIM":    "scp",
		"CATALOG_AUTH_ENFORCE_SCOPES": "true", "CATALOG_CREDENTIAL_RESOLUTION_ENABLED": "true",
	} {
		if data[key] != want {
			t.Errorf("%s = %v, want %s", key, data[key], want)
		}
	}
	for _, role := range []string{"api", "worker"} {
		volumes := sliceAt(t, oneObject(t, objects, "Deployment", role), "spec", "template", "spec", "volumes")
		secret := namedMap(t, volumes, "federation-credentials")
		trust := namedMap(t, volumes, "federation-trust")
		if stringAt(t, secret, "secret", "secretName") != "catalog-a-reader" || stringAt(t, trust, "configMap", "name") != "spire-source-ca" {
			t.Fatalf("%s does not reference the selected source credential and upstream CA", role)
		}
		if role == "api" && stringAt(t, namedMap(t, volumes, "oidc-trust"), "configMap", "name") != "operator-ca" {
			t.Fatal("importer replaced its operator issuer CA")
		}
	}
}
