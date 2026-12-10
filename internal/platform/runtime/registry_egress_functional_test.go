//go:build functional

package runtime

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
)

func TestRegistryEgressFencesMountedCredentialAndPolicyAfterTLSFetch(t *testing.T) {
	const listPath = "/ard/agents"
	firstToken, secondToken := rand.Text(), rand.Text()
	var contacts atomic.Int32
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := contacts.Add(1)
		want := firstToken
		if call == 2 {
			want = secondToken
		}
		if r.URL.Path != listPath || r.URL.Query().Get("pageSize") != "100" || r.Header.Get("Authorization") != "Bearer "+want {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"items":[],"total":0}`)
	}))
	t.Cleanup(peer.Close)

	directory := t.TempDir()
	policy := reloadFixturePolicy(t, peer, directory)
	cfg := localRuntimeConfig()
	cfg.EgressPolicyReload = true
	cfg.CredentialResolution = config.CredentialResolution{Enabled: true, Directory: directory}
	cfg.Federation.PolicyFile = filepath.Join(directory, "policy.json")
	writeReloadPolicy(t, cfg.Federation.PolicyFile, policy)

	const binding = "owned-registry"
	writeBinding := func(revision, token string) {
		t.Helper()
		tokenFile := revision + ".token"
		if err := os.WriteFile(filepath.Join(directory, tokenFile), []byte(token), 0600); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(map[string]any{"schemaVersion": 1, "tenantId": reloadTenantA,
			"revision": revision, "origin": peer.URL, "type": "bearer", "secretFile": tokenFile})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(directory, binding+".json")
		if err := os.WriteFile(path+".next", data, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".next", path); err != nil {
			t.Fatal(err)
		}
	}
	writeBinding("one", firstToken)
	instance := buildReloadFixture(t, cfg)
	state, ok := instance.EgressReloaders[0].(*egressPolicy[federationGeneration])
	if !ok {
		t.Fatal("missing active federation policy")
	}
	outbound := reloadingFederation{policy: state}
	source := federation.Source{TenantID: reloadTenantA, RegistryListURL: peer.URL + listPath,
		CredentialBinding: binding, CredentialRevision: "one"}
	fetchPage := func(t *testing.T) fetcher.Result {
		t.Helper()
		result, err := outbound.Fetch(t.Context(), fetcher.Request{URL: source.RegistryListURL + "?pageSize=100",
			TenantID: source.TenantID, NetworkProfile: "peer", CredentialBinding: binding, RejectRedirects: true,
			ExpectedCredentialRevision: source.CredentialRevision, ExpectedPolicyDigest: outbound.PolicyDigest()})
		if err != nil || result.Status != http.StatusOK || result.CredentialRevision != source.CredentialRevision ||
			result.BodyDigest == "" || result.PolicyDigest != outbound.PolicyDigest() {
			t.Fatalf("local Registry TLS evidence lost the approved binding: status %d, credential %q, %v",
				result.Status, result.CredentialRevision, err)
		}
		return result
	}
	completions := 0
	finalize := func(t *testing.T, digest string) error {
		t.Helper()
		return outbound.FinalizeEgress(t.Context(), digest, func() error {
			if err := outbound.ValidateRegistryCredential(t.Context(), source); err != nil {
				return err
			}
			completions++
			return nil
		})
	}
	old := fetchPage(t)
	if err := finalize(t, old.PolicyDigest); err != nil || completions != 1 || contacts.Load() != 1 {
		t.Fatalf("current approval was refused or retried: %v, completions %d, contacts %d", err, completions, contacts.Load())
	}
	writeBinding("two", secondToken)
	if err := finalize(t, old.PolicyDigest); !errors.Is(err, fetcher.ErrCredentialChanged) || completions != 1 || contacts.Load() != 1 {
		t.Fatalf("rotated credential did not fence the old page: %v, completions %d, contacts %d", err, completions, contacts.Load())
	}
	source.CredentialRevision = "two"
	current := fetchPage(t)
	if err := finalize(t, current.PolicyDigest); err != nil || completions != 2 || contacts.Load() != 2 {
		t.Fatalf("current credential did not recover: %v, completions %d, contacts %d", err, completions, contacts.Load())
	}
	policy.Revision++
	writeReloadPolicy(t, cfg.Federation.PolicyFile, policy)
	state.reload(t.Context())
	if outbound.PolicyDigest() == current.PolicyDigest {
		t.Fatal("owned policy reload did not activate a new generation")
	}
	if err := finalize(t, current.PolicyDigest); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed ||
		completions != 2 || contacts.Load() != 2 {
		t.Fatalf("retired generation was still admitted: %v, completions %d, contacts %d", err, completions, contacts.Load())
	}
}
