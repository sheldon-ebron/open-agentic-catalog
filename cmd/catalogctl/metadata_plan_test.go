// Metadata plan units fix independent fixtures, strict codecs and normalization budgets.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/artwork"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
)

const metadataTestFixedPayload = `{"format":1,"origin":"https://catalog.example","principal":{"tenantId":"00000000-0000-7000-8000-000000000001","realmId":"00000000-0000-7000-8000-000000000002","membershipId":"00000000-0000-7000-8000-000000000003","subject":"contributor"},"operation":{"mode":"add","tags":["orders"],"categories":["operations"]},"items":[{"listingId":"00000000-0000-7000-8000-000000000012","namespaceId":"00000000-0000-7000-8000-000000000020","resourceId":"00000000-0000-7000-8000-000000000032","base":{"candidateRevisionId":"00000000-0000-7000-8000-000000000042","candidateDigest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","listingETag":"\"rev-7\""},"isNoOp":true,"diff":{}}]}`

// metadataTestID supplies stable UUID-shaped identities for independent fixtures.
func metadataTestID(n int) string { return fmt.Sprintf("00000000-0000-7000-8000-%012d", n) }

// metadataTestPlan builds ordered A/B/C inputs with two executable requests and one no-op.
func metadataTestPlan(t *testing.T) metadataPlan {
	t.Helper()
	operation, err := normalizeMetadataOperation([]string{" Orders ", "ORDERS", " "}, nil, []string{" OPERATIONS "}, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan := metadataPlan{Format: 1, Origin: "https://catalog.example", Principal: remotePrincipal{TenantID: metadataTestID(1), RealmID: metadataTestID(2), MembershipID: metadataTestID(3), Subject: "contributor"}, Operation: operation}
	tags := [][]string{{"agent"}, {"orders", "tooling"}, {"orders", "skill"}}
	categories := [][]string{{"support"}, {"integration"}, {"operations"}}
	for i := range 3 {
		listing := catalog.CatalogListing{ID: metadataTestID(10 + i), TenantID: plan.Principal.TenantID, NamespaceID: metadataTestID(20), ResourceID: metadataTestID(30 + i), CandidateRevisionID: metadataTestID(40 + i), Revision: 7}
		revision := catalog.ListingRevision{ID: listing.CandidateRevisionID, TenantID: listing.TenantID, ListingID: listing.ID, VersionRevisionID: metadataTestID(50 + i), DisplayName: "Private name", Description: "Preserved description", Tags: tags[i], Categories: categories[i], RepresentativeQueries: []string{"find orders"}, PublisherID: metadataTestID(60), DocumentationURL: "https://example.com/docs", SupportURL: "https://example.com/support", License: "Apache-2.0", TermsURL: "https://example.com/terms", Visibility: catalog.VisibilityTenant, Relationships: []catalog.Relationship{{Type: "recommended_with", TargetIdentifier: "https://example.com/other", TargetVersion: "1.0.0"}}, Extensions: map[string]any{"https://example.com/catalog-metadata": map[string]any{"externalId": json.Number("9007199254740993"), "decimal": json.Number("1.2300e-9"), "flags": []any{true, nil}}}, Digest: "sha256:" + strings.Repeat("a", 64)}
		item, err := prepareMetadataItem(listing, revision, `"rev-7"`, operation)
		if err != nil {
			t.Fatal(err)
		}
		plan.Items = append(plan.Items, item)
	}
	return plan
}

// TestMetadataPlanABC fixes exact differences, content bindings and preservation of other writable metadata.
func TestMetadataPlanABC(t *testing.T) {
	plan := metadataTestPlan(t)
	wantTags := [][]string{{"agent", "orders"}, {"orders", "tooling"}}
	wantCategories := [][]string{{"operations", "support"}, {"integration", "operations"}}
	for i, item := range plan.Items {
		if item.ListingID != metadataTestID(10+i) || item.Base.CandidateRevisionID != metadataTestID(40+i) || item.Base.ListingETag != `"rev-7"` {
			t.Fatalf("item %d lost its base: %+v", i, item)
		}
		if i == 2 {
			raw, err := json.Marshal(item)
			if err != nil || !item.IsNoOp || item.ProposedRequest != nil || item.Diff.Tags != nil || item.Diff.Categories != nil || bytes.Contains(raw, []byte("proposedRequest")) {
				t.Fatalf("C must be a non-executable no-op: %s %v", raw, err)
			}
			continue
		}
		request := item.ProposedRequest
		if item.IsNoOp || request == nil || !reflect.DeepEqual(request.Tags, wantTags[i]) || !reflect.DeepEqual(request.Categories, wantCategories[i]) {
			t.Fatalf("incorrect correction %d: %+v", i, item)
		}
		if (item.Diff.Tags != nil) != (i == 0) || item.Diff.Categories == nil {
			t.Fatalf("incorrect diff %d: %+v", i, item.Diff)
		}
		if request.VersionRevisionID != metadataTestID(50+i) || request.DisplayName != "Private name" || request.Description != "Preserved description" || request.PublisherID != metadataTestID(60) || request.Visibility != catalog.VisibilityTenant || request.DocumentationURL != "https://example.com/docs" || request.SupportURL != "https://example.com/support" || request.TermsURL != "https://example.com/terms" || request.License != "Apache-2.0" || !reflect.DeepEqual(request.RepresentativeQueries, []string{"find orders"}) || !reflect.DeepEqual(request.Relationships, []catalog.Relationship{{Type: "recommended_with", TargetIdentifier: "https://example.com/other", TargetVersion: "1.0.0"}}) {
			t.Fatalf("lost writable metadata: %+v", request)
		}
	}
}

// TestMetadataNormalizationAndBounds preserves distinct Unicode spellings and refuses invalid terms, overflows and duplicate selections.
func TestMetadataNormalizationAndBounds(t *testing.T) {
	op, err := normalizeMetadataOperation([]string{" É ", "é", "e\u0301", " ", "B"}, nil, nil, nil)
	if err != nil || !reflect.DeepEqual(op.Tags, []string{"b", "e\u0301", "é"}) || op.Mode != "add" {
		t.Fatalf("normalization changed Unicode semantics: %+v %v", op, err)
	}
	for _, tc := range []struct {
		name                  string
		add, remove, category []string
	}{
		{name: "empty", add: []string{" "}}, {name: "mixed fields", add: []string{"x"}, category: []string{"y"}}, {name: "too long", add: []string{strings.Repeat("é", 81)}}, {name: "NUL", add: []string{"a\x00b"}}, {name: "invalid UTF8", add: []string{string([]byte{255})}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := normalizeMetadataOperation(tc.add, tc.remove, nil, tc.category); err == nil {
				t.Fatal("accepted invalid correction")
			}
		})
	}
	if _, err := normalizeMetadataOperation([]string{strings.Repeat("é", 80)}, nil, nil, nil); err != nil {
		t.Fatal("80 code points must fit", err)
	}
	for _, limit := range []int{16, 32} {
		values := make([]string, limit)
		for i := range values {
			values[i] = fmt.Sprintf("term-%02d", i)
		}
		got, err := correctMetadataTerms(values, []string{values[0]}, "add", limit)
		if err != nil || !reflect.DeepEqual(got, values) {
			t.Fatal("exact bound/no-op refused", err)
		}
		if _, err := correctMetadataTerms(values, []string{"extra"}, "add", limit); err == nil {
			t.Fatal("overflow must refuse, never truncate")
		}
	}
	remove, err := normalizeMetadataOperation(nil, []string{" ORDERS "}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := correctMetadataTerms([]string{"orders", "tooling"}, remove.Tags, remove.Mode, 32)
	if err != nil || !reflect.DeepEqual(got, []string{"tooling"}) {
		t.Fatal("normalized removal failed", got, err)
	}
	upper := "ABCDEFAB-1234-7000-8000-000000000001"
	ids, err := normalizeMetadataSelection([]string{upper})
	if err != nil || !reflect.DeepEqual(ids, []string{strings.ToLower(upper)}) {
		t.Fatal("UUID case admission", ids, err)
	}
	if _, err := normalizeMetadataSelection([]string{upper, strings.ToLower(upper)}); err == nil {
		t.Fatal("duplicate identity accepted")
	}
	if _, err := normalizeMetadataSelection(nil); err == nil {
		t.Fatal("empty selection accepted")
	}
	ids = make([]string, 17)
	for i := range ids {
		ids[i] = metadataTestID(i + 1)
	}
	if _, err := normalizeMetadataSelection(ids); err == nil {
		t.Fatal("17 selected items accepted")
	}
}

// TestMetadataPlanCodec checks deterministic, lossless encoding and rejects malformed or contradictory controls.
func TestMetadataPlanCodec(t *testing.T) {
	plan := metadataTestPlan(t)
	raw, err := encodeMetadataPlan(plan)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeMetadataPlan(raw)
	if err != nil {
		t.Fatal(err)
	}
	again, err := encodeMetadataPlan(decoded.Plan)
	if err != nil || !bytes.Equal(raw, again) {
		t.Fatal("encoding is not deterministic", err)
	}
	request := decoded.Plan.Items[0].ProposedRequest
	extension, ok := request.Extensions["https://example.com/catalog-metadata"].(map[string]any)
	if !ok {
		t.Fatal("preserved extension is not an object")
	}
	if extension["externalId"] != json.Number("9007199254740993") || extension["decimal"] != json.Number("1.2300e-9") || !reflect.DeepEqual(extension["flags"], []any{true, nil}) {
		t.Fatalf("lossy extensions: %#v", extension)
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, raw, "", "  "); err != nil {
		t.Fatal(err)
	}
	if _, err := decodeMetadataPlan(indented.Bytes()); err != nil {
		t.Fatal("formatting must not invalidate payload checksum", err)
	}
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"version", bytes.Replace(raw, []byte(`"format":1`), []byte(`"format":2`), 1)},
		{"unknown", bytes.Replace(raw, []byte(`"format":1`), []byte(`"format":1,"unknown":true`), 1)},
		{"duplicate", bytes.Replace(raw, []byte(`"format":1`), []byte(`"format":1,"format":1`), 1)},
		{"case", bytes.Replace(raw, []byte(`"format":1`), []byte(`"Format":1`), 1)},
		{"null", bytes.Replace(raw, []byte(`"isNoOp":true`), []byte(`"isNoOp":null`), 1)},
		{"missing discriminator", bytes.Replace(raw, []byte(`"isNoOp":false,`), nil, 1)},
		{"noop request null", bytes.Replace(raw, []byte(`"isNoOp":true`), []byte(`"isNoOp":true,"proposedRequest":null`), 1)},
		{"checksum", bytes.Replace(raw, []byte(`Private name`), []byte(`Changed name`), 1)},
		{"trailing", append(append([]byte(nil), raw...), []byte(` {}`)...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeMetadataPlan(tc.raw); err == nil {
				t.Fatal("accepted invalid plan")
			}
		})
	}
	// Re-encoding recomputes a valid checksum; shape validation must still refuse.
	invalid := metadataTestPlan(t)
	invalid.Items[2].ProposedRequest = invalid.Items[0].ProposedRequest
	if _, err := encodeMetadataPlan(invalid); err == nil {
		t.Fatal("contradictory no-op accepted with a fresh checksum")
	}
	if _, err := decodeMetadataPlan(bytes.Repeat([]byte(" "), metadataMaxPlanBytes+1)); err == nil {
		t.Fatal("unbounded plan accepted")
	}
}

func TestMetadataPlanChecksNormalizedListingText(t *testing.T) {
	plan := metadataTestPlan(t)
	request := plan.Items[0].ProposedRequest
	request.DisplayName = " " + strings.Repeat("界", 160) + " "
	request.Description = " " + strings.Repeat("é", 4000) + " "
	request.RepresentativeQueries = []string{strings.Repeat("界", 119) + "\t  " + strings.Repeat("é", 120)}
	raw, err := encodeMetadataPlan(plan)
	if err != nil {
		t.Fatal("encode plan with padded boundary values", err)
	}
	if _, err := decodeMetadataPlan(raw); err != nil {
		t.Fatal("decode plan with padded boundary values", err)
	}
	for _, test := range []struct{ name, from, to string }{
		{"display name above its bound", request.DisplayName, strings.Repeat("界", 161)},
		{"description above its bound", request.Description, strings.Repeat("é", 4001)},
		{"query below its bound after folding", request.RepresentativeQueries[0], " x "},
	} {
		t.Run(test.name, func(t *testing.T) {
			from, to := []byte(fmt.Sprintf("%q", test.from)), []byte(fmt.Sprintf("%q", test.to))
			modified := bytes.Replace(raw, from, to, 1)
			if bytes.Equal(modified, raw) {
				t.Fatal("fixture did not replace the target field")
			}
			if _, err := decodeMetadataPlan(metadataTestRechecksum(t, modified)); err == nil {
				t.Fatal("accepted an invalid field in a plan with a valid checksum")
			}
		})
	}
}

// TestMetadataPlanFixedEncoding binds format 1 to independent literal bytes and a fixed payload digest.
func TestMetadataPlanFixedEncoding(t *testing.T) {
	plan := metadataTestPlan(t)
	plan.Items = plan.Items[2:]

	const digest = "sha256:f8a3f556719825ffb2fdb1250fb84fa8db495cff3deb4e12fdeaae270899c1b4"
	want := []byte(`{"plan":` + metadataTestFixedPayload + `,"digest":"` + digest + `"}`)
	raw, err := encodeMetadataPlan(plan)
	if err != nil || !bytes.Equal(raw, want) {
		t.Fatalf("format-1 encoding changed: %s %v", raw, err)
	}
	if _, err := decodeMetadataPlan(want); err != nil {
		t.Fatal("independent fixed fixture refused", err)
	}
}

// metadataTestRechecksum updates only the checksum without production validation.
// Invalid raw controls remain intact so checksum rejection cannot mask a defect.
func metadataTestRechecksum(t *testing.T, raw []byte) []byte {
	t.Helper()
	var file metadataPlanFile
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&file); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(file.Plan)
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(payload))
	return bytes.Replace(raw, []byte(file.Digest), []byte(digest), 1)
}

// TestMetadataPlanStructuralRejectionsWithValidChecksum isolates structural refusals from checksum failures.
func TestMetadataPlanStructuralRejectionsWithValidChecksum(t *testing.T) {
	raw, err := encodeMetadataPlan(metadataTestPlan(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, from, to string }{
		{"version", `"format":1`, `"format":2`},
		{"unknown", `"format":1`, `"format":1,"unknown":true`},
		{"duplicate", `"format":1`, `"format":1,"format":1`},
		{"case", `"format":1`, `"Format":1`},
		{"missing false discriminator", `"isNoOp":false,`, ``},
		{"missing diff", `"isNoOp":true,"diff":{}`, `"isNoOp":true`},
		{"missing principal subject", `,"subject":"contributor"`, ``},
		{"missing base ETag", `,"listingETag":"\"rev-7\""`, ``},
		{"weak base ETag", `"listingETag":"\"rev-7\""`, `"listingETag":"W/\"rev-7\""`},
		{"noop null request", `"isNoOp":true`, `"isNoOp":true,"proposedRequest":null`},
		{"diff missing before", `"before":["agent"],`, ``},
		{"request missing field", `"description":"Preserved description",`, ``},
		{"contradictory diff", `"after":["agent","orders"]`, `"after":["orders"]`},
		{"diff does not follow correction", `"before":["agent"]`, `"before":["unrelated"]`},
		{"noncanonical terms", `"tags":["orders"]`, `"tags":["ORDERS"]`},
		{"nested unknown", `"type":"recommended_with"`, `"type":"recommended_with","extra":true`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := bytes.Replace(raw, []byte(tc.from), []byte(tc.to), 1)
			if bytes.Equal(changed, raw) {
				t.Fatal("test did not change its input")
			}
			if _, err := decodeMetadataPlan(metadataTestRechecksum(t, changed)); err == nil {
				t.Fatal("structurally invalid plan accepted with a valid checksum")
			}
		})
	}
}

// A valid checksum and a schema-valid Listing request do not authorize apply.
func TestMetadataApplyRejectsInvalidChecksummedPlan(t *testing.T) {
	t.Setenv("CATALOG_REMOTE_TOKEN", "")
	t.Setenv("CATALOG_REMOTE_TOKEN_FILE", "")
	for _, tc := range []struct {
		name   string
		change func(*metadataPlan)
	}{
		{"unknown mode", func(p *metadataPlan) { p.Operation.Mode = "replace" }},
		{"reserved artwork", func(p *metadataPlan) {
			p.Items[1].ProposedRequest.Extensions[artwork.IRI] = map[string]any{"schemaVersion": 1}
		}},
		// The second item changes only categories. There is no tag diff to
		// independently reject either change to the proposed tags.
		{"unsorted proposed tags", func(p *metadataPlan) {
			p.Items[1].ProposedRequest.Tags = []string{"tooling", "orders"}
		}},
		{"proposed tags omit required addition", func(p *metadataPlan) {
			p.Items[1].ProposedRequest.Tags = []string{"tooling"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, path, statePath := metadataTestWorkflow(t)
			tc.change(&file.Plan)
			request := file.Plan.Items[1].ProposedRequest
			if !metadataRequestValid(importTestJSON(t, request)) || catalog.ValidateListingRevisionText(*request) != nil {
				t.Fatal("fixture would fail ordinary Listing request validation")
			}
			changed := metadataTestRechecksum(t, importTestJSON(t, file))
			if err := os.WriteFile(path, changed, 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"apply", "--plan-file", path, "--state-file", statePath, "--base-url", "not-an-origin"}
			var output bytes.Buffer
			err := runMetadataExecution(t.Context(), args, &output)
			if err == nil || err.Error() != "metadata: invalid or inconsistent format-1 plan" || output.Len() != 0 {
				t.Fatalf("expected rejection before execution, got error=%v output=%q", err, output.String())
			}
			if _, err := os.Lstat(statePath); !os.IsNotExist(err) {
				t.Fatalf("apply must leave the receipt absent, got %v", err)
			}
		})
	}
}

// TestMetadataEmptyDiffArraysAndPreservation requires empty arrays rather than null and refuses reserved artwork.
func TestMetadataEmptyDiffArraysAndPreservation(t *testing.T) {
	plan := metadataTestPlan(t)
	// Removing the last term and adding to an empty field must encode [] rather
	// than null in the required before/after arrays.
	for _, mode := range []string{"add", "remove"} {
		before, after := []string{}, []string{"orders"}
		if mode == "remove" {
			before, after = after, before
		}
		plan.Operation = metadataOperation{Mode: mode, Tags: []string{"orders"}, Categories: []string{}}
		plan.Items = plan.Items[:1]
		item := &plan.Items[0]
		item.Diff = metadataDiff{Tags: &metadataTermsDiff{Before: before, After: after}}
		item.ProposedRequest.Tags = after
		raw, err := encodeMetadataPlan(plan)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decodeMetadataPlan(raw); err != nil {
			t.Fatal("empty diff array refused", err)
		}
	}
	revision := catalog.ListingRevision{Tags: []string{"orders"}, Categories: []string{"operations"}, Extensions: map[string]any{artwork.IRI: nil}}
	if _, err := prepareMetadataItem(catalog.CatalogListing{}, revision, `"rev-1"`, plan.Operation); err == nil {
		t.Fatal("reserved artwork accepted on a no-op")
	}
}

// TestMetadataSelectionCodec requires closed, bounded format-1 selectors rather than implicit discovery.
func TestMetadataSelectionCodec(t *testing.T) {
	id := metadataTestID(1)
	valid := []byte(`{"format":1,"items":[{"listingId":"` + id + `"}]}`)
	ids, err := decodeMetadataSelection(valid)
	if err != nil || !reflect.DeepEqual(ids, []string{id}) {
		t.Fatal(ids, err)
	}
	for _, raw := range []string{
		`{"format":1,"items":[]}`, `{"format":2,"items":[{"listingId":"` + id + `"}]}`,
		`{"items":[{"listingId":"` + id + `"}]}`, `{"format":1,"items":[{}]}`,
		`{"format":1,"items":[{"listingId":"` + id + `","extra":true}]}`,
		`{"format":1,"format":1,"items":[]}`, `{"format":1,"items":null}`,
		`{"format":1,"Items":[{"listingId":"` + id + `"}]}`, string(valid) + ` {}`,
	} {
		if _, err := decodeMetadataSelection([]byte(raw)); err == nil {
			t.Fatal("invalid selection accepted", raw)
		}
	}
	if _, err := decodeMetadataSelection(bytes.Repeat([]byte(" "), metadataMaxSelectionBytes+1)); err == nil {
		t.Fatal("oversized selection accepted")
	}
}

// TestMetadataPrepareEmptyFields requires adding to an empty field to produce a non-null before array.
func TestMetadataPrepareEmptyFields(t *testing.T) {
	op, err := normalizeMetadataOperation([]string{"orders"}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	item, err := prepareMetadataItem(catalog.CatalogListing{}, catalog.ListingRevision{}, `"rev-1"`, op)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(item.Diff)
	if err != nil || string(raw) != `{"tags":{"before":[],"after":["orders"]}}` {
		t.Fatalf("required diff arrays must not be null: %s %v", raw, err)
	}
}

// TestMetadataEncodedBounds distinguishes exact byte/count limits from overflow without truncation.
func TestMetadataEncodedBounds(t *testing.T) {
	plan := metadataTestPlan(t)
	plan.Items = plan.Items[:1]
	request := plan.Items[0].ProposedRequest
	request.Extensions = map[string]any{"padding": ""}
	prefix, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	request.Extensions["padding"] = strings.Repeat("x", metadataMaxRequestBytes-len(prefix))
	raw, err := json.Marshal(request)
	if err != nil || len(raw) != metadataMaxRequestBytes {
		t.Fatal("incorrect boundary fixture", len(raw), err)
	}
	encoded, err := encodeMetadataPlan(plan)
	if err != nil {
		t.Fatal("exact body byte limit refused", err)
	}
	padding, ok := request.Extensions["padding"].(string)
	if !ok {
		t.Fatal("boundary fixture padding is not a string")
	}
	request.Extensions["padding"] = padding + "x"
	if _, err := encodeMetadataPlan(plan); err == nil {
		t.Fatal("over-limit proposed body accepted")
	}
	// Outer formatting counts toward the file budget but not its payload digest.
	padded := append(bytes.Clone(encoded), bytes.Repeat([]byte(" "), metadataMaxPlanBytes-len(encoded))...)
	if _, err := decodeMetadataPlan(padded); err != nil {
		t.Fatal("exact plan byte limit refused", err)
	}
	if _, err := decodeMetadataPlan(append(padded, ' ')); err == nil {
		t.Fatal("plan byte overflow accepted")
	}
	selection := []byte(`{"format":1,"items":[{"listingId":"` + metadataTestID(1) + `"}]}`)
	selection = append(selection, bytes.Repeat([]byte(" "), metadataMaxSelectionBytes-len(selection))...)
	if _, err := decodeMetadataSelection(selection); err != nil {
		t.Fatal("exact selection byte limit refused", err)
	}
	ids := make([]string, metadataMaxItems)
	for i := range ids {
		ids[i] = metadataTestID(i + 1)
	}
	if _, err := normalizeMetadataSelection(ids); err != nil {
		t.Fatal("exact selection count refused", err)
	}
}

// TestMetadataLargestEscapedPreview includes all 16 near-limit items and the saved path within the stdout budget.
func TestMetadataLargestEscapedPreview(t *testing.T) {
	plan := metadataTestPlan(t)
	plan.Items = nil
	for i := range metadataMaxItems {
		item := metadataTestPlan(t).Items[0]
		item.ListingID = metadataTestID(100 + i)
		item.ResourceID = metadataTestID(200 + i)
		item.Base.CandidateRevisionID = metadataTestID(300 + i)
		beforeTags := make([]string, 0, 31)
		beforeCategories := make([]string, 0, 15)
		for n := range 31 {
			beforeTags = append(beforeTags, strings.Repeat("😀", 77)+fmt.Sprintf("%03d", n))
		}
		for n := range 15 {
			beforeCategories = append(beforeCategories, strings.Repeat("😀", 77)+fmt.Sprintf("%03d", n))
		}
		afterTags := append([]string{"orders"}, beforeTags...)
		afterCategories := append([]string{"operations"}, beforeCategories...)
		item.Diff = metadataDiff{Tags: &metadataTermsDiff{Before: beforeTags, After: afterTags}, Categories: &metadataTermsDiff{Before: beforeCategories, After: afterCategories}}
		item.ProposedRequest.Tags, item.ProposedRequest.Categories = afterTags, afterCategories
		plan.Items = append(plan.Items, item)
	}
	raw, err := encodeMetadataPreview(plan, "/private/plans/metadata.json")
	if err != nil || len(raw) <= 1<<20 || len(raw) > metadataMaxPreviewBytes || raw[len(raw)-1] != '\n' {
		t.Fatal("maximum escaping preview exceeds budget or fixture is too small", len(raw), err)
	}
}

// FuzzMetadataPlanCodec requires every accepted bounded plan to retain its payload digest through canonical encoding.
func FuzzMetadataPlanCodec(f *testing.F) {
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"plan":` + metadataTestFixedPayload + `,"digest":"sha256:f8a3f556719825ffb2fdb1250fb84fa8db495cff3deb4e12fdeaae270899c1b4"}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		file, err := decodeMetadataPlan(raw)
		if err != nil {
			return
		}
		encoded, err := encodeMetadataPlan(file.Plan)
		if err != nil {
			t.Fatal("accepted plan cannot be encoded", err)
		}
		again, err := decodeMetadataPlan(encoded)
		if err != nil || again.Digest != file.Digest {
			t.Fatal("canonical plan changed its payload digest", err)
		}
	})
}
