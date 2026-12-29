//go:build integration

package database

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

// This storage fixture intentionally bypasses governance. The lifecycle fixture
// separately exercises candidate admission and activation with real selections.
func TestPostgresRegistryPageBoundsAtPublicationLimit(t *testing.T) {
	db := newHousekeepingDatabase(t)
	const tenant = housekeepingTenantA
	const host = "registry-budget.example.test"
	const snapshotID = "00000000-0000-7000-8000-000000001981"
	at := time.Now().UTC().Truncate(time.Microsecond)
	snapshot := publication.RegistrySnapshot{ID: snapshotID, TenantID: tenant, Host: host, Audience: publication.AudienceAnonymous, RegistryProfile: publication.RegistryPublicationProfile, Generation: 1, State: publication.SnapshotCandidate, ETag: `"fixture"`, CreatedAt: at, Members: make([]publication.RegistryMember, 0, catalog.MaxPublicationRecords)}
	total := 0
	for i := range catalog.MaxPublicationRecords {
		length := publication.MaxPublicationDocumentBytes / catalog.MaxPublicationRecords
		if i < 64 {
			length = 250000
		} else {
			length /= 24
		}
		padding := make([]byte, ((length-128)/4)*3)
		if _, err := rand.Read(padding); err != nil {
			t.Fatal(err)
		}
		name := fmt.Sprintf("com.example/server-%04d", i)
		definition := []byte(fmt.Sprintf(`{"name":%q,"version":"1.0.0","fixture":%q}`, name, base64.RawStdEncoding.EncodeToString(padding)))
		total += len(definition)
		snapshot.Members = append(snapshot.Members, publication.RegistryMember{Name: name, Version: "1.0.0", Digest: audit.DigestBytes(definition), Definition: definition, ReleaseID: "00000000-0000-7000-8000-000000001971", ListingRevisionID: "00000000-0000-7000-8000-000000001972", VersionRevisionID: "00000000-0000-7000-8000-000000001973", RepresentationID: "00000000-0000-7000-8000-000000001974"})
	}
	if total < publication.MaxPublicationDocumentBytes*98/100 || total > publication.MaxPublicationDocumentBytes {
		t.Fatalf("fixture missed the Registry byte ceiling: %d", total)
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err = execMCPRegistrySQL(t.Context(), db.worker, tenant, `INSERT INTO publication_snapshots(id,tenant_id,host,document_family,profile_id,generation,state,etag,document,created_at) VALUES ($1,$2,$3,'mcp_registry',$4,1,'candidate',$5,$6,$7)`, snapshotID, tenant, host, snapshot.RegistryProfile, snapshot.ETag, raw, at); err != nil {
		t.Fatal(err)
	}
	activeAt := at.Add(time.Second)
	if err = execMCPRegistrySQL(t.Context(), db.api, tenant, `UPDATE publication_snapshots SET state='active', activated_at=$3,document=jsonb_set(jsonb_set(document,'{state}','"active"'),'{activatedAt}',to_jsonb($3::timestamptz)) WHERE tenant_id=$1 AND id=$2`, tenant, snapshotID, activeAt); err != nil {
		t.Fatal(err)
	}
	repo, err := NewPostgresRepository(db.api)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []struct {
		name  string
		input publication.RegistryRead
		count int
		more  bool
	}{
		{"byte-limited-page", publication.RegistryRead{Limit: 25}, 4, true},
		{"late-exact", publication.RegistryRead{Limit: 1, Name: "com.example/server-0999", Version: "1.0.0"}, 1, false},
		{"no-match", publication.RegistryRead{Limit: 25, Search: "absent"}, 0, false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			elapsed := make([]time.Duration, 0, 12)
			for range 12 {
				start := time.Now()
				page, err := repo.ReadRegistryPage(t.Context(), tenant, host, mode.input)
				elapsed = append(elapsed, time.Since(start))
				if err != nil || len(page.Members) != mode.count || page.More != mode.more {
					t.Fatalf("Registry page count=%d more=%t error=%v", len(page.Members), page.More, err)
				}
				var pageBytes int
				for _, member := range page.Members {
					pageBytes += len(member.Definition)
				}
				if pageBytes > publication.RegistryPageByteLimit-publication.RegistryPageEnvelopeBudget {
					t.Fatalf("page transferred %d definition bytes", pageBytes)
				}
			}
			slices.Sort(elapsed)
			t.Logf("single-client PostgreSQL query, %d members, %d definition bytes, %d candidate JSON bytes, median %s, max %s (n=%d)", len(snapshot.Members), total, len(raw), elapsed[len(elapsed)/2], elapsed[len(elapsed)-1], len(elapsed))
		})
	}
	page, err := repo.ReadRegistryPage(t.Context(), tenant, host, publication.RegistryRead{Limit: 25, After: "com.example/server-0003", SnapshotID: snapshotID, ActivatedAt: activeAt})
	if err != nil || len(page.Members) != 4 || page.Members[0].Name != "com.example/server-0004" {
		t.Fatalf("byte-limited continuation: %d %v", len(page.Members), err)
	}
}
