//go:build functional

// Metadata pending-command tests use the real API middleware and an owned incomplete reservation.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/httpserver"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/idempotency"
)

type metadataPendingReservationStore struct {
	*idempotency.MemoryStore
	mu      sync.Mutex
	keys    []string
	digests []string
}

// Reserve leaves the first exact command pending in the real memory store before the middleware's admission lookup.
func (store *metadataPendingReservationStore) Reserve(ctx context.Context, scope idempotency.Scope, digest string, expires time.Time) (idempotency.Reservation, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.keys = append(store.keys, scope.Key)
	store.digests = append(store.digests, digest)
	if len(store.keys) == 1 {
		if _, err := store.MemoryStore.Reserve(ctx, scope, digest, expires); err != nil {
			return idempotency.Reservation{}, err
		}
	}
	return store.MemoryStore.Reserve(ctx, scope, digest, expires)
}

// TestMetadataCLIPendingAndExpiredOriginalCommands verifies actual pending responses, one explicit retry only, and age refusal without dispatch.
func TestMetadataCLIPendingAndExpiredOriginalCommands(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	binary := buildCatalogctlProcessBinary(t, ctx)
	runtime, backend, archive, _, _ := configuredDemoRuntime(t)
	seed, err := executeExpandedDemo(ctx, backend.URL, filepath.Join(canonicalTempDir(t), "seed.json"), archive, false)
	if err != nil {
		t.Fatal(err)
	}
	actor, err := runtime.Authenticator.Authenticate(ctx, "local-contributor")
	if err != nil {
		t.Fatal(err)
	}
	author := identity.WithActor(ctx, actor)
	token := clientSkillToken(t, "local-contributor")
	listingID := ""
	for _, item := range seed.Items {
		if item.ListingID != "" {
			listingID = item.ListingID
			break
		}
	}
	if listingID == "" {
		t.Fatal("owned sample has no Listing")
	}
	read := func(path string, target any) {
		t.Helper()
		response, err := requestRemote(ctx, remoteOptions{baseURL: backend.URL, tokenFile: token, path: path, timeout: 20 * time.Second, maxResponseBytes: metadataMaxResponseBytes})
		if err != nil || json.Unmarshal(response.Data, target) != nil {
			t.Fatal("owned Catalog read", err)
		}
	}
	var listing catalog.CatalogListing
	read("/api/v1/catalog-listings/"+listingID, &listing)
	var candidate catalog.ListingRevision
	read("/api/v1/listing-revisions/"+listing.CandidateRevisionID, &candidate)
	input := catalog.CreateListingRevisionInput{VersionRevisionID: candidate.VersionRevisionID, PublisherID: candidate.PublisherID, DisplayName: "PENDING_PRIVATE_SENTINEL", Description: "Preserve pending original command", Tags: []string{"before"}, Visibility: catalog.VisibilityTenant}
	listing, _, err = runtime.Catalog.CreateListingRevision(author, listing.ID, input, listing.Revision)
	if err != nil {
		t.Fatal(err)
	}
	pending := &metadataPendingReservationStore{MemoryStore: idempotency.NewMemoryStore()}
	api, err := httpserver.New(httpserver.Dependencies{Catalog: runtime.Catalog, Identity: runtime.Identity, Federation: runtime.Federation, Jobs: runtime.Jobs, Authenticator: runtime.Authenticator, Idempotency: pending, MaxBodyBytes: metadataMaxRequestBytes, RequestTimeout: 30 * time.Second, CursorKey: bytes.Repeat([]byte{0x73}, 32), EnforceOAuthScopes: runtime.Config.Auth.EnforceScopes, Logger: runtime.Logger()})
	if err != nil {
		t.Fatal(err)
	}
	var posts atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodPost {
			posts.Add(1)
		}
		api.Handler().ServeHTTP(writer, request)
	}))
	defer server.Close()
	run := func(success bool, arguments ...string) []byte {
		t.Helper()
		args := append([]string{"metadata"}, arguments...)
		args = append(args, "--base-url", server.URL, "--token-file", token)
		command := exec.CommandContext(ctx, binary, args...) // #nosec G204,G702 -- Owned binary, isolated API and private test paths.
		command.Env = catalogctlProcessEnvironment(t)
		var stdout, stderr bytes.Buffer
		command.Stdout, command.Stderr = &stdout, &stderr
		err := command.Run()
		if (err == nil) != success || success && stderr.Len() != 0 || strings.Contains(stdout.String(), "PENDING_PRIVATE_SENTINEL") || strings.Contains(stderr.String(), "PENDING_PRIVATE_SENTINEL") {
			t.Fatalf("pending CLI err=%v stdout=%s stderr=%s", err, &stdout, &stderr)
		}
		return stdout.Bytes()
	}
	directory := filepath.Join(canonicalTempDir(t), "private")
	planPath := filepath.Join(directory, "plan.json")
	statePath := filepath.Join(directory, "state.json")
	run(true, "preview", "--plan-file", planPath, "--listing-id", listingID, "--add-tag", "after")
	var report metadataExecutionReport
	if json.Unmarshal(run(false, "apply", "--plan-file", planPath, "--state-file", statePath), &report) != nil || report.Disposition != "uncertain" || posts.Load() != 1 {
		t.Fatal(report, posts.Load())
	}
	raw, err := os.ReadFile(statePath) // #nosec G304 -- Invocation-owned original receipt.
	if err != nil {
		t.Fatal(err)
	}
	file, err := decodeMetadataReceiptEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	original := file.Receipt.Commands[0]
	if original.State != "uncertain" || original.Ack != nil {
		t.Fatal("pending work was treated as completed or definitively failed", original.State)
	}
	if json.Unmarshal(run(false, "resume", "--state-file", statePath), &report) != nil || report.Disposition != "uncertain" || posts.Load() != 2 {
		t.Fatal("pending response caused automatic polling or a new command", report, posts.Load())
	}
	pending.mu.Lock()
	same := len(pending.keys) == 2 && pending.keys[0] == original.Key && pending.keys[1] == original.Key && pending.digests[0] == pending.digests[1]
	pending.mu.Unlock()
	if !same {
		t.Fatal("explicit resume changed the original key, path, body or ETag")
	}
	for _, fault := range []string{"expired", "future"} {
		receipt := file.Receipt
		if fault == "expired" {
			receipt.Commands[0].FirstAttempt = time.Now().UTC().Add(-24 * time.Hour)
		} else {
			receipt.Commands[0].FirstAttempt = time.Now().UTC().Add(time.Hour)
		}
		payload, err := json.Marshal(receipt)
		if err != nil {
			t.Fatal(err)
		}
		aged, err := json.Marshal(metadataReceiptFile{Receipt: receipt, Digest: importDigest(payload)})
		if err != nil {
			t.Fatal(err)
		}
		// #nosec G703 -- Deliberately age only the owned fixture; never reconstruct live operator evidence.
		if err = os.WriteFile(statePath, aged, 0600); err != nil {
			t.Fatal(err)
		}
		if json.Unmarshal(run(false, "resume", "--state-file", statePath), &report) != nil || report.Disposition != "uncertain" || report.Stop.ReasonCode != "REPLAY_REFUSED" || posts.Load() != 2 {
			t.Fatal("unsafe original age admitted a POST", fault, report, posts.Load())
		}
		after, err := os.ReadFile(statePath) // #nosec G304 -- Prove invalid-age evidence was not reset or overwritten.
		if err != nil || !bytes.Equal(after, aged) {
			t.Fatal("refused age reset the original evidence", fault, err)
		}
	}
	var after catalog.CatalogListing
	read("/api/v1/catalog-listings/"+listingID, &after)
	if after.Revision != listing.Revision || after.CandidateRevisionID != listing.CandidateRevisionID {
		t.Fatal("a pending command mutated the Catalog")
	}
}
