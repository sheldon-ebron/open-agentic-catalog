//go:build functional

package httpserver

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/adapter"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
)

func TestHTTPListingNormalizationAndRefusal(t *testing.T) {
	const ceiling = 2 << 20
	server := newConfiguredHTTPServer(t, func(deps *Dependencies) { deps.MaxBodyBytes = ceiling })
	defer server.Close()
	post := func(path, key, etag string, body any) httpResult {
		return requestJSON(t, server.URL, http.MethodPost, path, "admin", key, etag, body)
	}
	get := func(path string) httpResult {
		return requestJSON(t, server.URL, http.MethodGet, path, "admin", "", "", nil)
	}
	namespaceResponse := post("/api/v1/namespaces", "namespace", "", map[string]any{"slug": "input-probe", "displayName": "Input probe"})
	requireStatus(t, namespaceResponse, 201)
	var namespace catalog.Namespace
	decodeResult(t, namespaceResponse, &namespace)
	resourceResponse := post("/api/v1/resources", "resource", "", map[string]any{"namespaceId": namespace.ID, "canonicalIdentifier": "urn:air:catalog.example.com:input-probe:sample", "kind": "skill"})
	requireStatus(t, resourceResponse, 201)
	var resource catalog.Resource
	decodeResult(t, resourceResponse, &resource)
	publisherResponse := post("/api/v1/publishers", "publisher", "", map[string]any{"displayName": "Probe", "domains": []string{"catalog.example.com"}})
	requireStatus(t, publisherResponse, 201)
	var publisher catalog.Publisher
	decodeResult(t, publisherResponse, &publisher)

	versionPath := "/api/v1/resources/" + resource.ID + "/versions"
	versionBody := map[string]any{"version": "1.0.0", "representations": []map[string]any{{"role": "primary", "mediaType": adapter.MediaSkillMarkdown, "content": "---\nname: sample\ndescription: A disposable input-limit control.\n---\nInstructions."}}}
	versionResponse := post(versionPath, "first-version", "", versionBody)
	requireStatus(t, versionResponse, 201)
	var version versionEvidenceResponse
	decodeResult(t, versionResponse, &version)
	if version.Evidence.State != catalog.EvidenceComplete {
		t.Fatalf("positive Version control evidence state: %s", version.Evidence.State)
	}
	listingResponse := post("/api/v1/catalog-listings", "listing", "", map[string]any{"namespaceId": namespace.ID, "resourceId": resource.ID})
	requireStatus(t, listingResponse, 201)
	var listing catalog.CatalogListing
	decodeResult(t, listingResponse, &listing)
	listingPath := "/api/v1/catalog-listings/" + listing.ID
	base := get(listingPath)
	requireStatus(t, base, 200)
	etag := base.header.Get("ETag")
	editPath := listingPath + "/revisions"
	candidate := func() map[string]any {
		return map[string]any{
			"versionRevisionId": version.Revision.ID, "publisherId": publisher.ID, "visibility": "private",
			"displayName":           " " + strings.Repeat("é", 160) + " ",
			"description":           " " + strings.Repeat("é", 4000) + " ",
			"tags":                  []string{" " + strings.Repeat("é", 80) + " ", " ", " Report ", "report"},
			"categories":            []string{" " + strings.Repeat("é", 80) + " "},
			"representativeQueries": []string{strings.Repeat("a", 100) + strings.Repeat(" ", 60) + strings.Repeat("é", 139)},
		}
	}
	largeTag := strings.Repeat("N", 1_000_000)
	for _, tc := range []struct {
		key, field string
		value      any
	}{
		{"blank-display", "displayName", "   "},
		{"blank-description", "description", "\t\u00a0"},
		{"long-display", "displayName", strings.Repeat("é", 161)},
		{"long-description", "description", strings.Repeat("é", 4001)},
		{"short-query", "representativeQueries", []string{" x "}},
		{"nul-tag", "tags", []string{"sample\x00value"}},
		{"nul-category", "categories", []string{"sample\x00value"}},
		{"raw-tags", "tags", slices.Repeat([]string{"same"}, 33)},
		{"raw-categories", "categories", slices.Repeat([]string{"same"}, 17)},
		{"raw-queries", "representativeQueries", slices.Repeat([]string{"same"}, 6)},
		{"long-tag", "tags", []string{largeTag}},
	} {
		body := candidate()
		body[tc.field] = tc.value
		raw, err := json.Marshal(body)
		if err != nil || len(raw) >= ceiling {
			t.Fatalf("invalid field control exceeds wire limit: %s", tc.key)
		}
		refusal := post(editPath, tc.key, etag, body)
		requireControlProblem(t, refusal, 400, catalog.CodeInvalidArgument)
		if len(refusal.body) > 1024 || bytes.Contains(refusal.body, []byte(strings.Repeat("N", 100))) {
			t.Fatalf("unbounded diagnostic: %s", tc.key)
		}
		after := get(listingPath)
		if after.status != 200 || after.header.Get("ETag") != etag || !bytes.Equal(after.body, base.body) {
			t.Fatalf("refusal changed Listing: %s", tc.key)
		}
		t.Logf("%s refused at field validation, encoded bytes=%d", tc.key, len(raw))
	}
	bound := post(editPath, "long-tag", etag, candidate())
	requireControlProblem(t, bound, 409, catalog.CodeIdempotencyKeyReused)
	rawCandidate, err := json.Marshal(candidate())
	if err != nil {
		t.Fatal(err)
	}
	requireControlSchema(t, "CreateListingRevision", rawCandidate)
	accepted := post(editPath, "corrected-listing", etag, candidate())
	requireStatus(t, accepted, 201)
	requireControlSchema(t, "ListingRevisionCreated", accepted.body)
	var newListing listingRevisionCreatedResponse
	decodeResult(t, accepted, &newListing)
	readback := get("/api/v1/listing-revisions/" + newListing.Revision.ID)
	requireStatus(t, readback, 200)
	var revision catalog.ListingRevision
	decodeResult(t, readback, &revision)
	if revision.ID != newListing.Revision.ID || revision.Digest != newListing.Revision.Digest {
		t.Fatal("Listing readback changed the acknowledged revision")
	}
	if revision.DisplayName != strings.Repeat("é", 160) ||
		revision.Description != strings.Repeat("é", 4000) ||
		!slices.Equal(revision.Tags, []string{"report", strings.Repeat("é", 80)}) ||
		!slices.Equal(revision.Categories, []string{strings.Repeat("é", 80)}) ||
		!slices.Equal(revision.RepresentativeQueries, []string{strings.Repeat("a", 100) + " " + strings.Repeat("é", 139)}) ||
		accepted.header.Get("ETag") == etag {
		t.Fatal("corrected Listing did not preserve the exact normalized maxima")
	}
	t.Log("fresh key saved normalized Listing; changing the refused request under its bound key was refused")

}
