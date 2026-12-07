// Metadata preview units use synthetic revisions and injected read-only transports.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/artwork"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
)

// metadataTestCandidates creates valid synthetic A/B/C candidates without starting a service.
func metadataTestCandidates(t *testing.T) ([]catalog.CatalogListing, []catalog.ListingRevision) {
	t.Helper()
	plan := metadataTestPlan(t)
	listings := make([]catalog.CatalogListing, 3)
	revisions := make([]catalog.ListingRevision, 3)
	for i, item := range plan.Items {
		listings[i] = catalog.CatalogListing{ID: item.ListingID, TenantID: plan.Principal.TenantID, NamespaceID: item.NamespaceID, ResourceID: item.ResourceID, CandidateRevisionID: item.Base.CandidateRevisionID, Revision: 7}
		r := catalog.ListingRevision{ID: item.Base.CandidateRevisionID, TenantID: plan.Principal.TenantID, ListingID: item.ListingID, VersionRevisionID: metadataTestID(50 + i), DisplayName: "Private name", Description: "Preserved description", PublisherID: metadataTestID(60), Visibility: catalog.VisibilityTenant, Extensions: map[string]any{"test": json.Number("9007199254740993")}}
		r.Tags = [][]string{{"agent"}, {"orders", "tooling"}, {"orders", "skill"}}[i]
		r.Categories = [][]string{{"support"}, {"integration"}, {"operations"}}[i]
		metadataTestBindDigest(t, &r)
		revisions[i] = r
	}
	return listings, revisions
}

// metadataTestBindDigest builds known synthetic service digest input with integer-only extensions.
// It validates fixture integrity through the domain validator, not the plan checksum.
func metadataTestBindDigest(t *testing.T, r *catalog.ListingRevision) {
	t.Helper()
	fields := map[string]any{"versionRevisionId": r.VersionRevisionID, "displayName": r.DisplayName, "description": r.Description, "tags": r.Tags, "categories": r.Categories, "representativeQueries": r.RepresentativeQueries, "publisherId": r.PublisherID, "documentationUrl": r.DocumentationURL, "supportUrl": r.SupportURL, "license": r.License, "termsUrl": r.TermsURL, "visibility": r.Visibility, "relationships": r.Relationships, "extensions": r.Extensions}
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	r.Digest = fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
	if err := catalog.ValidateListingRevisionDigest(*r); err != nil {
		t.Fatal("invalid test digest", err)
	}
}

// metadataTestSession injects API replies and faults while refusing mutation headers, wrong origins and unexpected requests.
func metadataTestSession(t *testing.T, fault string) (*remoteSession, *[]string, []string) {
	t.Helper()
	listings, revisions := metadataTestCandidates(t)
	principal := metadataTestPlan(t).Principal
	ids := []string{listings[0].ID, listings[1].ID, listings[2].ID}
	paths := []string{}
	reads := map[string]int{}
	client := &http.Client{Transport: catalogctlRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.Header.Get("Idempotency-Key") != "" || r.Header.Get("If-Match") != "" || r.Header.Get("Authorization") != "Bearer snapshot-token" {
			t.Fatal("preview attempted a command or changed credentials", r.Method, r.URL.Path)
		}
		if r.URL.Host != "catalog.example" {
			t.Fatal("origin changed")
		}
		paths = append(paths, r.URL.RequestURI())
		var value any
		etag := ""
		switch r.URL.Path {
		case "/api/v1/capabilities":
			budget := metadataMaxRequestBytes
			switch fault {
			case "server budget":
				budget = 1
			case "zero server budget":
				budget = 0
			case "missing server budget":
				return exportTestResponse([]byte(`{"limits":{}}`), http.StatusOK), nil
			}
			value = map[string]any{"limits": map[string]any{"requestBodyBytes": budget}}
		case "/api/v1/me":
			if r.URL.Query().Get("namespaceId") != listings[0].NamespaceID {
				t.Fatal("missing exact Namespace query")
			}
			permissions := []string{"resource.read", "resource.read_content"}
			if fault == "content permission" {
				permissions = permissions[:1]
			}
			ns := listings[0].NamespaceID
			if fault == "other Namespace" {
				ns = metadataTestID(999)
			}
			scopes := []string{"catalog.read"}
			if fault == "OAuth read ceiling" {
				scopes = []string{"catalog.write"}
			}
			p := principal
			if fault == "principal changed" && len(paths) > 5 {
				p.Subject = "different"
			}
			value = map[string]any{"tenantId": p.TenantID, "realmId": p.RealmID, "membershipId": p.MembershipID, "subject": p.Subject, "scopeEnforcement": true, "scopes": scopes, "permissions": []string{}, "namespaceGrants": []any{map[string]any{"namespaceId": ns, "permissions": permissions}}}
		default:
			found := false
			for i, listing := range listings {
				if r.URL.Path == "/api/v1/catalog-listings/"+listing.ID {
					reads[listing.ID]++
					etag = `"rev-7"`
					if reads[listing.ID] == 2 {
						switch fault {
						case "second consistency read unavailable":
							if i == 1 {
								return exportTestResponse([]byte(`{}`), http.StatusServiceUnavailable), nil
							}
						case "candidate changed":
							listing.CandidateRevisionID = metadataTestID(900)
						case "ETag changed":
							listing.Revision = 8
							etag = `"rev-8"`
						case "parent changed":
							listing.ResourceID = metadataTestID(900)
						}
					}
					if fault == "missing candidate" {
						listing.CandidateRevisionID = ""
					}
					if fault == "bad ETag" {
						etag = `W/"rev-7"`
					}
					if fault == "tenant" {
						listing.TenantID = metadataTestID(900)
					}
					value, found = listing, true
				}
				if r.URL.Path == "/api/v1/listing-revisions/"+listing.CandidateRevisionID {
					revision := revisions[i]
					switch fault {
					case "digest":
						revision.DisplayName = "corrupted"
					case "wrong revision parent":
						revision.ListingID = metadataTestID(900)
					case "artwork no-op":
						if i == 2 {
							revision.Extensions[artwork.IRI] = map[string]any{"icon": "https://images.example/private"}
							metadataTestBindDigest(t, &revision)
						}
					}
					value, found = revision, true
				}
			}
			if !found {
				t.Fatalf("unexpected API/image request %s", r.URL.Path)
			}
		}
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		response := exportTestResponse(raw, http.StatusOK)
		response.Header.Set("ETag", etag)
		return response, nil
	})}
	return &remoteSession{client: client, origin: "https://catalog.example", token: "snapshot-token"}, &paths, ids
}

// TestMetadataPreviewExactReadOnlyCandidates requires exact current-candidate reads, a consistency reread and private-request omission.
func TestMetadataPreviewExactReadOnlyCandidates(t *testing.T) {
	session, paths, ids := metadataTestSession(t, "")
	op := metadataTestPlan(t).Operation
	plan, err := previewMetadata(t.Context(), session, ids, op)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Items) != 3 || plan.Items[0].IsNoOp || plan.Items[1].IsNoOp || !plan.Items[2].IsNoOp || plan.Principal != metadataTestPlan(t).Principal || plan.Origin != session.origin {
		t.Fatal("incorrect preview", plan)
	}
	for i, id := range ids {
		var got []string
		for _, path := range *paths {
			if strings.HasSuffix(path, id) || strings.HasSuffix(path, metadataTestID(40+i)) {
				got = append(got, path)
			}
		}
		want := []string{"/api/v1/catalog-listings/" + id, "/api/v1/listing-revisions/" + metadataTestID(40+i), "/api/v1/catalog-listings/" + id}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("not exact current-candidate reads: %v", got)
		}
	}
	raw, err := encodeMetadataPlan(plan)
	if err != nil || !bytes.Contains(raw, []byte(`9007199254740993`)) {
		t.Fatal("preview lost valid plan or extension number", err)
	}
	summary, err := encodeMetadataPreview(plan, "/private/plans/metadata.json")
	if err != nil || bytes.Contains(summary, []byte("Private name")) || bytes.Contains(summary, []byte("proposedRequest")) || bytes.Contains(summary, []byte("9007199254740993")) {
		t.Fatal("summary leaked private request", err)
	}
}

// TestMetadataPreviewRefusals stops on base, identity, permission, budget, integrity or artwork failures without mutation.
func TestMetadataPreviewRefusals(t *testing.T) {
	for _, fault := range []string{"candidate changed", "ETag changed", "parent changed", "missing candidate", "bad ETag", "tenant", "digest", "wrong revision parent", "content permission", "other Namespace", "OAuth read ceiling", "principal changed", "server budget", "artwork no-op"} {
		t.Run(fault, func(t *testing.T) {
			session, _, ids := metadataTestSession(t, fault)
			if _, err := previewMetadata(t.Context(), session, ids, metadataTestPlan(t).Operation); err == nil {
				t.Fatal("preview accepted", fault)
			}
		})
	}
	session, paths, ids := metadataTestSession(t, "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := previewMetadata(ctx, session, ids, metadataTestPlan(t).Operation); err == nil || len(*paths) != 0 {
		t.Fatal("canceled preview did work")
	}
}

func TestMetadataPreviewStopsAtSelectionBudgetAndConsistencyFences(t *testing.T) {
	const listingPath = "/api/v1/catalog-listings/"
	for _, fault := range []string{"duplicate selection", "noncanonical selection", "zero server budget", "missing server budget", "second consistency read unavailable"} {
		t.Run(fault, func(t *testing.T) {
			session, paths, ids := metadataTestSession(t, fault)
			var wantPaths []string
			wantError := "metadata: preview requires a canonical finite selection"
			switch fault {
			case "duplicate selection":
				ids[1] = ids[0]
			case "noncanonical selection":
				ids[0] = "00000000-0000-7000-8000-000000000ABC"
			case "zero server budget", "missing server budget":
				wantPaths = []string{"/api/v1/capabilities"}
				wantError = "metadata: API must advertise a positive request byte budget"
			case "second consistency read unavailable":
				wantPaths = make([]string, 1, 1+2*4)
				wantPaths[0] = "/api/v1/capabilities"
				for i, id := range ids[:2] {
					wantPaths = append(wantPaths, listingPath+id, "/api/v1/me?namespaceId="+metadataTestID(20),
						"/api/v1/listing-revisions/"+metadataTestID(40+i), listingPath+id)
				}
			}
			plan, err := previewMetadata(t.Context(), session, ids, metadataTestPlan(t).Operation)
			if !slices.Equal(*paths, wantPaths) {
				t.Fatalf("read sequence = %v, want %v", *paths, wantPaths)
			}
			if fault == "second consistency read unavailable" {
				if err == nil || err.Error() != "metadata: required Catalog read failed; check current access and Listing availability" ||
					len(plan.Items) != 1 || plan.Items[0].ListingID != ids[0] {
					t.Fatalf("late refusal lost its stage or returned unverified items: items=%v, error=%v", plan.Items, err)
				}
				return
			}
			if err == nil || err.Error() != wantError || len(plan.Items) != 0 {
				t.Fatalf("preflight error = %v, want %q and no prepared items", err, wantError)
			}
		})
	}
}

// TestMetadataCandidateOmittedEmptyCollections preserves ordinary-creation digests across omission but refuses corruption and explicit nulls.
func TestMetadataCandidateOmittedEmptyCollections(t *testing.T) {
	_, revisions := metadataTestCandidates(t)
	for _, extensions := range []map[string]any{nil, {}, {"test": json.Number("9007199254740993")}} {
		revision := revisions[0]
		revision.Tags = []string{}
		revision.Categories = []string{}
		revision.RepresentativeQueries = []string{}
		revision.Relationships = []catalog.Relationship{}
		revision.Extensions = extensions
		metadataTestBindDigest(t, &revision)
		raw, err := json.Marshal(revision)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := decodeMetadataCandidate(raw)
		if err != nil || catalog.ValidateListingRevisionDigest(decoded) != nil {
			t.Fatal("omitted service-normalized empty values lost their digest", err)
		}
		corrupted := bytes.Replace(raw, []byte(`"Private name"`), []byte(`"changed"`), 1)
		if _, err := decodeMetadataCandidate(corrupted); err == nil {
			t.Fatal("real metadata corruption accepted as an empty-value omission")
		}
		explicitNull := bytes.Replace(raw, []byte(`"displayName"`), []byte(`"tags":null,"displayName"`), 1)
		if _, err := decodeMetadataCandidate(explicitNull); err == nil {
			t.Fatal("explicit null collection accepted")
		}
	}
}

// TestMetadataCandidateControlCodec refuses ambiguous or malformed controls even when other candidate data is valid.
func TestMetadataCandidateControlCodec(t *testing.T) {
	_, revisions := metadataTestCandidates(t)
	raw, err := json.Marshal(revisions[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, mutation := range []struct{ from, to string }{
		{`"id":`, `"extra":true,"id":`},
		{`"id":`, `"ID":`},
		{`"tags":`, `"Tags":`},
		{`"digest":`, `"digest":null,"digest":`},
	} {
		changed := bytes.Replace(raw, []byte(mutation.from), []byte(mutation.to), 1)
		if _, err := decodeMetadataCandidate(changed); err == nil {
			t.Fatal("invalid candidate controls accepted")
		}
	}
}

// TestMetadataPreviewResponseBoundAndMidReadCancellation prevents later-item reads after overflow or cancellation.
func TestMetadataPreviewResponseBoundAndMidReadCancellation(t *testing.T) {
	for _, fault := range []string{"oversize", "cancel"} {
		session, paths, ids := metadataTestSession(t, "")
		transport := session.client.Transport
		ctx, cancel := context.WithCancel(t.Context())
		session.client.Transport = catalogctlRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			response, err := transport.RoundTrip(r)
			if err != nil {
				return response, err
			}
			if strings.HasPrefix(r.URL.Path, "/api/v1/listing-revisions/") {
				if fault == "cancel" {
					cancel()
				} else {
					_ = response.Body.Close()
					response.Body = io.NopCloser(strings.NewReader(strings.Repeat(" ", metadataMaxResponseBytes+1)))
				}
			}
			return response, nil
		})
		if _, err := previewMetadata(ctx, session, ids, metadataTestPlan(t).Operation); err == nil {
			t.Fatal("unsafe read accepted", fault)
		}
		cancel()
		for _, id := range ids[1:] {
			for _, path := range *paths {
				if strings.Contains(path, id) {
					t.Fatal("continued after refusal")
				}
			}
		}
	}
}

// TestMetadataCandidateAdoptionDigest preserves adoption's nil relationships
// while recovering its omitted normalized discovery arrays.
func TestMetadataCandidateAdoptionDigest(t *testing.T) {
	_, revisions := metadataTestCandidates(t)
	for _, source := range []string{"ordinary creation", "adoption"} {
		t.Run(source, func(t *testing.T) {
			revision := revisions[0]
			revision.Tags, revision.Categories, revision.RepresentativeQueries = []string{}, []string{}, []string{}
			revision.Extensions = nil
			revision.Relationships = []catalog.Relationship{}
			if source == "adoption" {
				revision.Relationships = nil
			}
			metadataTestBindDigest(t, &revision)
			raw, err := json.Marshal(revision)
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := decodeMetadataCandidate(raw)
			if err != nil || catalog.ValidateListingRevisionDigest(decoded) != nil {
				t.Fatal("valid writer shape refused", err)
			}
			if (decoded.Relationships == nil) != (source == "adoption") || decoded.Digest != revision.Digest {
				t.Fatal("decoder changed the digest-bound relationship shape")
			}
			corrupted := bytes.Replace(raw, []byte(`"Private name"`), []byte(`"changed"`), 1)
			if _, err := decodeMetadataCandidate(corrupted); err == nil {
				t.Fatal("metadata corruption accepted")
			}
		})
	}
}

// TestMetadataPreviewSavedPlanLocation requires the exact escaped location beside the digest and differences, not private requests.
func TestMetadataPreviewSavedPlanLocation(t *testing.T) {
	const location = "/private/plans/orders \"review\"\n\u202e😀.json"
	const term = "agent\u202e😀"
	plan := metadataTestPlan(t)
	listings, revisions := metadataTestCandidates(t)
	revisions[0].Tags = []string{term}
	metadataTestBindDigest(t, &revisions[0])
	item, err := prepareMetadataItem(listings[0], revisions[0], `"rev-7"`, plan.Operation)
	if err != nil {
		t.Fatal(err)
	}
	plan.Items[0] = item
	raw, err := encodeMetadataPreview(plan, location)
	var report struct {
		PlanFile string         `json:"planFile"`
		Items    []metadataItem `json:"items"`
	}
	if err != nil || json.Unmarshal(raw, &report) != nil || report.PlanFile != location || len(report.Items) != 3 || !reflect.DeepEqual(report.Items[0].Diff.Tags.Before, []string{term}) || len(raw) > metadataMaxPreviewBytes {
		t.Fatal("preview lost the saved-plan location or original term", err)
	}
	for _, value := range raw[:len(raw)-1] {
		if value < ' ' || value > '~' {
			t.Fatal("preview contains unescaped terminal Unicode")
		}
	}
}

// TestMetadataPreviewLocationBounds charges path escaping to the stdout budget and refuses lossy JSON paths.
func TestMetadataPreviewLocationBounds(t *testing.T) {
	plan := metadataTestPlan(t)
	for _, location := range []string{"", string([]byte{255}), "/private/\x00", "/" + strings.Repeat("x", metadataMaxPreviewBytes)} {
		if _, err := encodeMetadataPreview(plan, location); err == nil {
			t.Fatal("invalid or over-budget saved-plan location accepted")
		}
	}
}
