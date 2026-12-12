package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"math/big"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestMappingLimitsAndNormalizedBinding(t *testing.T) {
	mappings := make([]mapping, 32)
	for i := range mappings {
		mappings[i] = testMapping
		mappings[i].ResourceID = fmt.Sprintf("00000000-0000-4000-8000-%012d", 100+i)
		mappings[i].NamespaceID = fmt.Sprintf("00000000-0000-4000-8000-%012d", 200+i%8)
	}
	load := func(items []mapping) (configuration, string, error) {
		return loadConfiguration(writePrivate(t, "mapping.json", fixtureJSON(configuration{Resources: items})))
	}
	_, original, err := load(mappings)
	if err != nil || original == "" {
		t.Fatal("32 resources in eight namespaces refused", err)
	}
	reversed := slices.Clone(mappings)
	slices.Reverse(reversed)
	if got, digest, err := load(reversed); err != nil || digest != original || !slices.Equal(got.Resources, mappings) {
		t.Fatal("input order changed the normalized mapping", err)
	}
	changed := slices.Clone(mappings)
	changed[0].Endpoint += "/v2"
	if _, digest, err := load(changed); err != nil || digest == "" || digest == original {
		t.Fatal("new destination must change the binding", err)
	}
	extra := testMapping
	extra.NamespaceID = mappings[0].NamespaceID
	for _, tc := range []struct {
		name  string
		items []mapping
		code  string
	}{
		{"33 resources", slices.Concat(mappings, []mapping{extra}), "invalid_mapping"},
		{"nine namespaces", slices.Concat(mappings[:8], []mapping{testMapping}), "mapping_namespace_limit"},
	} {
		if _, digest, err := load(tc.items); err == nil || err.Error() != tc.code || digest != "" {
			t.Errorf("%s: want %s and no binding, got %v and %q", tc.name, tc.code, err, digest)
		}
	}
	invalid := testMapping
	invalid.Endpoint = "http://127.0.0.1/mcp"
	if _, digest, err := load([]mapping{invalid}); err == nil || err.Error() != "invalid_mcp_endpoint" || digest != "" {
		t.Fatal("insecure endpoint produced a usable mapping", err)
	}
}

func TestInitChecksCapacityBeforeReadingDatabaseInput(t *testing.T) {
	other := testMapping
	other.ResourceID = release
	config := writePrivate(t, "mapping.json", fixtureJSON(configuration{Resources: []mapping{testMapping, other}}))
	// Input validation must complete before creating a pool. Keep pgx defaults
	// independent of any certificates in the developer's home directory.
	t.Setenv("HOME", t.TempDir())
	missing := filepath.Join(t.TempDir(), "missing.dsn")
	malformed := writePrivate(t, "private.dsn", []byte("postgres://127.0.0.1:0/%zz"))
	for _, tc := range []struct{ capacity, file, code string }{
		{"0", missing, "invalid_receiver_inputs"},
		{"1", missing, "invalid_mapping"},
		{"2", missing, "private_input_unavailable"},
		{"2", malformed, "invalid_database_input"},
	} {
		err := run(t.Context(), []string{"init", "--origin", "https://catalog.example.test", "--tenant", tenant,
			"--config-file", config, "--capacity", tc.capacity, "--database-file", tc.file})
		if err == nil || err.Error() != tc.code {
			t.Errorf("capacity %s: got %v, want %s", tc.capacity, err, tc.code)
		}
	}
}

func TestReceiverPrivateTrustIsScopedToConfiguredPool(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true, NotBefore: fixed, NotAfter: fixed.AddDate(1, 0, 0)}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	system, err := x509.SystemCertPool()
	if err != nil {
		system = x509.NewCertPool()
	}
	want := system.Clone()
	want.AddCert(cert)
	file := writePrivate(t, "ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	got, err := roots(file)
	if err != nil || !got.Equal(want) {
		t.Fatal("private CA must extend only the selected trust pool", err)
	}
	defaults, err := roots("")
	if err != nil || !defaults.Equal(system) || got.Equal(defaults) {
		t.Fatal("private CA changed the default trust pool", err)
	}
}

func TestCollectorRejectsConfigurationBeforeConnecting(t *testing.T) {
	badCA := writePrivate(t, "bad.pem", []byte("not PEM"))
	missingToken := filepath.Join(t.TempDir(), "missing.token")
	collector := &mcpCollector{catalogTokenFile: writePrivate(t, "catalog.token", []byte("catalog-only")), now: func() time.Time { return fixed }}
	for _, tc := range []struct{ endpoint, ca, code string }{
		{"http://127.0.0.1/mcp", "", "invalid_mcp_endpoint"},
		{testMapping.Endpoint, filepath.Join(t.TempDir(), "missing.pem"), "mcp_trust_unavailable"},
		{testMapping.Endpoint, badCA, "mcp_trust_unavailable"},
		// With valid trust, the missing runtime credential must stop initialization
		// in the request boundary before the underlying transport is used.
		{"https://127.0.0.1:0/mcp", "", "mcp_setup_failed"},
	} {
		m := testMapping
		m.TokenFile = missingToken
		m.Endpoint, m.CAFile = tc.endpoint, tc.ca
		got, err := collector.Collect(t.Context(), m)
		requirePermanentScannerFailure(t, err, tc.code)
		if got.Complete || len(got.Document) != 0 || got.Digest != "" {
			t.Fatal("rejected configuration produced capture evidence")
		}
	}
}

func TestReceiverDiagnosticsOmitUnderlyingErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{fmt.Errorf("private database detail: %w", errFull), "receiver_work_failed"},
		{fmt.Errorf("private endpoint detail: %w", failed("mcp_tools_read_failed", true)), "mcp_tools_read_failed"},
	} {
		if got := errorCode(tc.err); got != tc.code {
			t.Errorf("diagnostic = %q, want %q", got, tc.code)
		}
	}
}
