//go:build integration

package functional_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
)

func qualifyProcessListingLimits(ctx context.Context, t *testing.T, fixture processFixture, owner *pgx.Conn, address, peer string, release catalog.ListingRelease) {
	t.Helper()
	const contributor = "local-contributor"
	listingPath := "/api/v1/catalog-listings/" + release.ListingID
	readListing := func() catalog.CatalogListing {
		t.Helper()
		var listing catalog.CatalogListing
		decodeProcessJSON(t, fixture.request(ctx, peer, "GET", listingPath, contributor, "", 200), &listing)
		return listing
	}
	readRevision := func(id string) catalog.ListingRevision {
		t.Helper()
		var revision catalog.ListingRevision
		decodeProcessJSON(t, fixture.request(ctx, peer, "GET", "/api/v1/listing-revisions/"+id, contributor, "", 200), &revision)
		return revision
	}
	counts := func() [3]int {
		t.Helper()
		var got [3]int
		err := owner.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM listing_revisions WHERE tenant_id=$1 AND listing_id=$2),
			(SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND target_id=$2::text AND action='catalog_listing.revised'),
			(SELECT count(*) FROM outbox_events WHERE tenant_id=$1 AND subject=$2::text AND event_type='com.open.agentic.catalog.catalog.listing.revised.v1')`,
			release.TenantID, release.ListingID).Scan(&got[0], &got[1], &got[2])
		if err != nil {
			t.Fatal("read Listing limit evidence", err)
		}
		return got
	}
	base := readListing()
	revision := readRevision(base.CandidateRevisionID)
	before := counts()
	text := strings.Repeat("é", 80)
	query := strings.Repeat("🙂", 120) + " " + strings.Repeat("文", 119)
	valid := catalog.CreateListingRevisionInput{
		VersionRevisionID: revision.VersionRevisionID, PublisherID: revision.PublisherID, Visibility: revision.Visibility,
		DisplayName: " " + strings.Repeat("文", 160) + " ", Description: " " + strings.Repeat("é", 4000) + " ",
		Tags: []string{" " + text + " ", " Orders ", "orders"}, Categories: []string{" " + text + " "},
		RepresentativeQueries: []string{strings.Replace(query, " ", "\u00a0\t  ", 1), " Find orders "},
	}
	post := func(key string, input catalog.CreateListingRevisionInput, status int) []byte {
		t.Helper()
		raw, err := json.Marshal(input)
		if err != nil || len(raw) >= 2<<20 {
			t.Fatalf("expected an in-budget Listing command: %d bytes: %v", len(raw), err)
		}
		return fixture.request(ctx, address, "POST", listingPath+"/revisions", contributor, string(raw), status, map[string]string{
			"Idempotency-Key": key, "If-Match": fmt.Sprintf(`"rev-%d"`, base.Revision),
		})
	}
	for _, invalid := range []struct {
		key    string
		change func(*catalog.CreateListingRevisionInput)
	}{
		{"listing-blank-name", func(in *catalog.CreateListingRevisionInput) { in.DisplayName = "  " }},
		{"listing-short-query", func(in *catalog.CreateListingRevisionInput) { in.RepresentativeQueries = []string{" x "} }},
		{"listing-nul-tag", func(in *catalog.CreateListingRevisionInput) { in.Tags = []string{"abc\x00def"} }},
		{"listing-nul-category", func(in *catalog.CreateListingRevisionInput) { in.Categories = []string{"abc\x00def"} }},
		{"listing-million-tag", func(in *catalog.CreateListingRevisionInput) { in.Tags = []string{strings.Repeat("N", 1_000_000)} }},
	} {
		body := valid
		invalid.change(&body)
		var problem struct{ Code string }
		decodeProcessJSON(t, post(invalid.key, body, 400), &problem)
		if problem.Code != "INVALID_ARGUMENT" || counts() != before || readListing() != base {
			t.Fatalf("refusal changed retained Listing or transition evidence: %s", invalid.key)
		}
	}
	var reused struct{ Code string }
	decodeProcessJSON(t, post("listing-million-tag", valid, 409), &reused)
	if reused.Code != "IDEMPOTENCY_KEY_REUSED" || counts() != before {
		t.Fatal("corrected input reused the refused command's key")
	}
	post("listing-normalized-maximum", valid, 201)
	changed := readListing()
	stored := readRevision(changed.CandidateRevisionID)
	if changed.Revision != base.Revision+1 || changed.CurrentReleaseID != release.ID || stored.VersionRevisionID != revision.VersionRevisionID ||
		stored.DisplayName != strings.TrimSpace(valid.DisplayName) || stored.Description != strings.TrimSpace(valid.Description) ||
		!slices.Equal(stored.Tags, []string{"orders", text}) || !slices.Equal(stored.Categories, []string{text}) ||
		!slices.Equal(stored.RepresentativeQueries, []string{query, "Find orders"}) || counts() != [3]int{before[0] + 1, before[1] + 1, before[2] + 1} {
		t.Fatal("normalized maximum did not retain the exact candidate and one set of transition evidence")
	}
}
