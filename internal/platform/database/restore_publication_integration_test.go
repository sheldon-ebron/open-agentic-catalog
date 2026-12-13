//go:build integration

package database

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

func TestPostgresRestoreChecksManagedArtifactIdentity(t *testing.T) {
	f := newMCPToolFixture(t)
	f.seed(t, 0, "Restored publication", "", false)
	const host = "catalog.example.com"
	store, err := NewPostgresPublicationStore(f.repo, host)
	if err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte(t.Name()))
	manager, err := publication.NewManager(publication.Options{
		Records: f.service, Store: store, Clock: clock.Real{}, IDs: id.Generator{},
		BaseURL: "https://" + host, Host: host, PublisherDomain: host, CursorKey: key[:],
		ARDProfile: "ard-test", AICatalogProfile: "ai-test", Audience: publication.AudienceAuthenticated,
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := manager.BuildCandidate(f.author(t), housekeepingTenantA)
	if err != nil || len(snapshot.AICatalog.Entries) != 1 || len(snapshot.ARD.Entries) != 1 {
		t.Fatalf("expected one AI-only entry and the ARD Registry: %v", err)
	}

	// Insert two new candidates directly at the storage boundary. The URL,
	// inventory and document digests agree in both, even for the invalid ID.
	entry := &snapshot.AICatalog.Entries[0]
	documentID := fmt.Sprintf("%x", sha256.Sum256(entry.Data))
	entry.Data = nil
	for _, artifactID := range []string{documentID, strings.ToUpper(documentID)} {
		entry.URL = "https://" + host + "/public/v1/artifacts/" + artifactID
		snapshot.ArtifactIDs = []string{artifactID}
		raw, err := json.Marshal(snapshot.AICatalog)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(raw)
		snapshot.AICatalogETag = fmt.Sprintf(`"%x"`, sum)
		snapshot.AIContentDigest = "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
		snapshot.Generation++
		snapshot.ID, err = (id.Generator{}).New(snapshot.CreatedAt)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SaveCandidate(t.Context(), snapshot); err != nil {
			t.Fatal(err)
		}
	}

	options := RestoreVerificationOptions{
		TenantID: housekeepingTenantA, RecoveryPoint: "publication-artifact", Limit: MaxRestoreVerificationLimit,
		APIRole: f.db.api.Config().ConnConfig.User, WorkerRole: f.db.worker.Config().ConnConfig.User,
	}
	var invalid []string
	for range 64 {
		report, err := VerifyRestoredCatalog(t.Context(), f.db.operator, options)
		if err != nil {
			t.Fatal(err)
		}
		for _, finding := range report.Findings {
			if finding.Code == "RESTORE_PUBLICATION_SNAPSHOT_INVALID" {
				if report.Integrity != restoreIntegrityInvalid || finding.Class != "integrity" {
					t.Fatalf("unexpected publication finding %q on %q page", finding.Class, report.Integrity)
				}
				invalid = append(invalid, finding.RecordID)
			}
		}
		if report.Traversal == restoreTraversalDone {
			if len(invalid) != 1 || invalid[0] != snapshot.ID {
				t.Fatalf("invalid publications %v, want only %s", invalid, snapshot.ID)
			}
			return
		}
		if report.Traversal != restoreTraversalMore || report.Continuation == "" {
			t.Fatalf("unexpected restore traversal %q", report.Traversal)
		}
		options.Cursor = report.Continuation
	}
	t.Fatal("restore traversal did not finish")
}
