// Demo verification tests use static receipt and discovery evidence without
// seeding a Catalog or opening a network listener.
package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/demodata"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

// demoVerificationReceipt assigns distinct fixed UUIDs without creating records.
func demoVerificationReceipt() demoReceipt {
	next := 10
	id := func() string {
		next++
		return fmt.Sprintf("00000000-0000-7000-8000-%012d", next)
	}
	r := demoReceipt{Dataset: demoID, BaseURL: "https://catalog.invalid", TenantID: demoTenant, NamespaceID: id(), PublisherID: id(), SnapshotID: id()}
	for _, f := range demoFixtures() {
		item := demoUnitItem(f)
		item.ResourceID, item.VersionID, item.VersionRevisionID = id(), id(), id()
		item.ListingID, item.ListingRevisionID = id(), id()
		if item.SubmissionID != "" {
			item.SubmissionID = id()
		}
		if item.ReleaseID != "" {
			item.ReleaseID = id()
		}
		r.Items = append(r.Items, item)
	}
	return r
}

// demoInventoryResponses retains exact request bounds and deliberately reverses
// resource order so receipt matching cannot depend on enumeration order.
func demoInventoryResponses(t *testing.T, r demoReceipt, populated bool) []smokeClientStep {
	t.Helper()
	resources := make([]string, 0, len(r.Items))
	for _, item := range r.Items {
		resources = append(resources, item.ResourceID)
	}
	slices.Reverse(resources)
	collections := []struct {
		path string
		ids  []string
	}{
		{"/api/v1/publication/snapshots?host=catalog.invalid&limit=6", []string{r.SnapshotID}},
		{"/api/v1/resources?limit=6", resources},
		{"/api/v1/namespaces?limit=6", []string{r.NamespaceID}},
		{"/api/v1/publishers?limit=6", []string{r.PublisherID}},
		{"/api/v1/federation/sources?limit=6", nil},
	}
	steps := make([]smokeClientStep, 0, len(collections))
	for _, collection := range collections {
		items := []map[string]string{}
		if populated {
			for _, id := range collection.ids {
				items = append(items, map[string]string{"id": id})
			}
		}
		steps = append(steps, smokeClientStep{name: collection.path, method: "GET", path: collection.path, token: "local-admin", status: 200, body: demoUnitJSON(t, map[string]any{"items": items})})
	}
	return steps
}

// demoDiscoveryDocuments supplies the projections consumed by the demo verifier;
// profile conformance and search ranking remain owned by their existing tests.
func demoDiscoveryDocuments(r demoReceipt) (publication.ARDManifest, publication.AICatalog, catalog.CatalogSearchResponse) {
	manifest := publication.ARDManifest{Entries: []publication.Entry{{Type: "application/ai-registry+json"}}}
	aiCatalog := publication.AICatalog{}
	search := catalog.CatalogSearchResponse{}
	for _, item := range r.Items[:3] {
		manifest.Entries = append(manifest.Entries, publication.Entry{Identifier: item.Identifier, Version: "1.0.0"})
		aiCatalog.Entries = append(aiCatalog.Entries, publication.AICatalogEntry{Identifier: item.Identifier, Version: "1.0.0"})
		search.Items = append(search.Items, catalog.CatalogSearchResult{Identifier: item.Identifier, Kind: item.Kind, Local: new((catalog.CatalogRecord{
			Release:  catalog.ListingRelease{ID: item.ReleaseID},
			Evidence: catalog.EvidenceSet{LegalRights: catalog.LegalRightsSummary{State: catalog.LegalRightsNotAssessed}},
		}).Summary().SearchLocal())})
	}
	return manifest, aiCatalog, search
}

// demoVerificationResponses reuses item evidence while keeping top-level parent,
// publication and discovery responses fixed and independent of server behavior.
func demoVerificationResponses(t *testing.T, r demoReceipt) []smokeClientStep {
	t.Helper()
	steps := demoInventoryResponses(t, r, true)
	add := func(name, path, token string, value any) {
		steps = append(steps, smokeClientStep{name: name, method: "GET", path: path, token: token, status: 200, body: demoUnitJSON(t, value)})
	}
	add("namespace", "/api/v1/namespaces/"+r.NamespaceID, "local-admin", map[string]any{"id": r.NamespaceID, "tenantId": demoTenant, "slug": demoID, "displayName": "Catalog demo", "revision": 1})
	add("publisher", "/api/v1/publishers/"+r.PublisherID, "local-admin", map[string]any{"id": r.PublisherID, "tenantId": demoTenant, "displayName": "Demo Publisher", "domains": []string{demoDomain}, "approvedPublicationDomains": []string{demoDomain}, "revision": 2})
	for i, f := range demoFixtures() {
		for _, step := range demoItemReadResponses(t, f, r, r.Items[i]) {
			step.name = f.Segment + " " + step.name
			steps = append(steps, step)
		}
	}
	manifest, aiCatalog, search := demoDiscoveryDocuments(r)
	add("snapshot", "/api/v1/publication/snapshots/"+r.SnapshotID+"?host=catalog.invalid", "local-admin", publication.Snapshot{ID: r.SnapshotID, TenantID: demoTenant, Host: "catalog.invalid", State: publication.SnapshotActive, Audience: publication.AudienceAnonymous, ARD: manifest, AICatalog: aiCatalog})
	add("ARD", "/.well-known/ard.json", "", manifest)
	add("AI Catalog", "/.well-known/ai-catalog.json", "", aiCatalog)
	steps = append(steps, smokeClientStep{name: "search", method: "POST", path: "/api/v1/catalog/search", token: "local-reader", status: 200, body: demoUnitJSON(t, search)})
	return steps
}

// verifyDemoResponses checks the reader search body as well as every request's
// method, authority and absence of mutation headers through the shared transport.
func verifyDemoResponses(t *testing.T, r demoReceipt, steps []smokeClientStep, failTransport bool) error {
	t.Helper()
	fields := make([]map[string]any, len(steps))
	for i, step := range steps {
		if step.name == "search" {
			fields[i] = map[string]any{"tags": []string{demoID}, "limit": 6}
		}
	}
	return verifyDemo(t.Context(), demoUnitClient(t, steps, failTransport, fields), r)
}

func configuredDemoReadbackFixture(t *testing.T, state publication.SnapshotState) (demoReceipt, demodata.Plan, []smokeClientStep) {
	t.Helper()
	item, searchResult := configuredSearchSample(1, catalog.KindAgent)
	ns := demodata.Namespace{Key: "owned-samples", DisplayName: "Owned samples"}
	primary := demodata.Publisher{Key: "primary", DisplayName: "Original publisher", Domains: []string{"catalog.invalid"}}
	owner := demodata.Publisher{Key: "sample-owner", DisplayName: "Sample publisher", Domains: []string{"example.com", "samples.example.com"}}
	listing := demodata.Listing{Visibility: catalog.VisibilityPublic, Tags: []string{"demo"}, RepresentativeQueries: []string{"Find the demo sample"}}
	const content = "Synthetic configured demo sample"
	const mediaType = "text/plain"
	representation := catalog.RepresentationInput{Role: catalog.RepresentationPrimary, MediaType: mediaType, Content: content}
	sampleDigest := demoHash(representation)
	plan := demodata.Plan{Dataset: "configured-samples", Namespaces: []demodata.Namespace{ns}, Publishers: []demodata.Publisher{primary, owner},
		Resources: []demodata.PreparedResource{{Resource: demodata.Resource{Key: item.Key, Kind: item.Kind, Name: "Sample agent", Description: "Configured demo readback sample",
			Namespace: ns.Key, Publisher: owner.Key, Identifier: item.Identifier, Version: "1.0.0", State: item.State, Listing: listing},
			Representation: representation, Digest: sampleDigest}}}
	r := demoReceipt{Dataset: plan.Dataset, BaseURL: "https://catalog.invalid", TenantID: demoTenant,
		NamespaceID: demoTestUUID(4500), PublisherID: demoTestUUID(4501), SnapshotID: demoTestUUID(4502), Items: []demoItem{item},
		Bindings: &demoBindings{Format: 1, Inputs: map[string]string{item.Key: sampleDigest},
			Namespaces: map[string]string{ns.Key: demoTestUUID(4500)}, Publishers: map[string]string{primary.Key: demoTestUUID(4501), owner.Key: demoTestUUID(4503)},
			Parents: map[string]string{"namespace:owned-samples": demoHash(ns), "publisher:primary": demoHash(primary), "publisher:sample-owner": demoHash(owner)}}}
	if added, err := checkDemoBindings(plan, r); err != nil || added != 0 {
		t.Fatalf("readback fixture does not match the retained plan: additional=%d err=%v", added, err)
	}
	var steps []smokeClientStep
	add := func(name, path, token string, response any) {
		steps = append(steps, smokeClientStep{name: name, method: "GET", path: path, token: token, status: 200, body: demoUnitJSON(t, response)})
	}
	add("namespace", "/api/v1/namespaces/"+r.NamespaceID, "local-admin", map[string]any{"id": r.NamespaceID, "tenantId": demoTenant, "slug": ns.Key, "displayName": ns.DisplayName, "revision": 1})
	for _, pub := range []demodata.Publisher{primary, owner} {
		id := r.Bindings.Publishers[pub.Key]
		add("publisher "+pub.Key, "/api/v1/publishers/"+id, "local-admin", map[string]any{"id": id, "tenantId": demoTenant,
			"displayName": pub.DisplayName, "domains": pub.Domains, "approvedPublicationDomains": pub.Domains, "revision": 1 + len(pub.Domains)})
	}
	fixture := demoFixture{smokeFixture: smokeFixture{Kind: catalog.KindAgent, Name: "Sample agent", Description: "Configured demo readback sample",
		Segment: item.Key, Representation: map[string]any{"content": content, "mediaType": mediaType}}, state: "published", version: plan.Resources[0].Resource.Version, listing: listing}
	scope := r
	scope.PublisherID = demoTestUUID(4503)
	steps = append(steps, demoItemReadResponses(t, fixture, scope, item)...)
	for _, collection := range []struct{ name, path, id string }{
		{"version history", "/api/v1/resources/" + item.ResourceID + "/versions?limit=6", item.VersionID},
		{"listing history", "/api/v1/resources/" + item.ResourceID + "/listings?limit=6", item.ListingID},
		{"version revision history", "/api/v1/resource-versions/" + item.VersionID + "/revisions?limit=6", item.VersionRevisionID},
		{"listing revision history", "/api/v1/catalog-listings/" + item.ListingID + "/revisions?limit=6", item.ListingRevisionID},
		{"submission history", "/api/v1/review-submissions?listingId=" + item.ListingID + "&limit=6", item.SubmissionID},
		{"release history", "/api/v1/catalog-listings/" + item.ListingID + "/releases?limit=6", item.ReleaseID},
	} {
		add(collection.name, collection.path, "local-admin", map[string]any{"items": []map[string]string{{"id": collection.id}}})
	}
	manifest := publication.ARDManifest{Entries: []publication.Entry{{Identifier: item.Identifier, Version: "1.0.0"}}}
	ai := publication.AICatalog{Entries: []publication.AICatalogEntry{{Identifier: item.Identifier, Version: "1.0.0"}}}
	add("snapshot", "/api/v1/publication/snapshots/"+r.SnapshotID+"?host=catalog.invalid", "local-admin", publication.Snapshot{
		ID: r.SnapshotID, TenantID: demoTenant, Host: "catalog.invalid", State: state, Audience: publication.AudienceAnonymous, ARD: manifest, AICatalog: ai})
	if state == publication.SnapshotActive {
		add("public ARD", "/.well-known/ard.json", "", manifest)
		add("public AI Catalog", "/.well-known/ai-catalog.json", "", ai)
	}
	searchResult.Publisher, searchResult.DisplayName = scope.PublisherID, fixture.Name
	search := catalog.CatalogSearchResponse{Items: []catalog.CatalogSearchResult{searchResult}}
	steps = append(steps, smokeClientStep{name: "search", method: "POST", path: "/api/v1/catalog/search", token: "local-reader", status: 200, body: demoUnitJSON(t, search)})
	return r, plan, steps
}

func TestVerifyConfiguredDemoReadback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, step, field string
		retired           bool
		value             any
		want              string
	}{
		{name: "active snapshot"},
		{name: "retired snapshot", retired: true},
		{name: "invalid receipt", want: "invalid configured sample receipt"},
		{name: "namespace revision", step: "namespace", field: "revision", value: 2, want: "fixture field revision differs"},
		{name: "publisher approval differs", step: "publisher sample-owner", field: "approvedPublicationDomains", value: []string{"example.com"}, want: "fixture field approvedPublicationDomains differs"},
		{name: "sample missing from plan", want: "retained sample is missing"},
		{name: "resource namespace differs", step: "resource", field: "namespaceId", value: demoTestUUID(4599), want: "sample sample-1: seed-demo: fixture field namespaceId differs"},
		{name: "listing publisher differs", step: "listing revision", field: "publisherId", value: demoTestUUID(4501), want: "fixture field publisherId differs"},
		{name: "history substituted", step: "version history", field: "items", value: []map[string]string{{"id": demoTestUUID(4599)}}, want: "owned history differs"},
		{name: "snapshot unavailable", step: "snapshot", want: "HTTP 503, expected 200"},
		{name: "snapshot identity differs", step: "snapshot", field: "id", value: demoTestUUID(4599), want: "owned snapshot state differs"},
		{name: "snapshot host differs", step: "snapshot", field: "host", value: "other.catalog.invalid", want: "owned snapshot state differs"},
		{name: "snapshot tenant differs", step: "snapshot", field: "tenantId", value: demoTestUUID(4599), want: "owned snapshot state differs"},
		{name: "snapshot is not anonymous", step: "snapshot", field: "audience", value: "authenticated", want: "owned snapshot state differs"},
		{name: "snapshot state differs", step: "snapshot", field: "state", value: publication.SnapshotRetired, want: "owned snapshot state differs"},
		{name: "snapshot omits retained publication", step: "snapshot", field: "aiCatalog", value: publication.AICatalog{}, want: "snapshot delivery differs"},
		{name: "public ARD unavailable", step: "public ARD", want: "HTTP 503, expected 200"},
		{name: "public AI Catalog unavailable", step: "public AI Catalog", want: "HTTP 503, expected 200"},
		{name: "public ARD differs", step: "public ARD", field: "entries", value: []publication.Entry{}, want: "public documents differ from active snapshot"},
		{name: "public AI Catalog differs", step: "public AI Catalog", field: "entries", value: []publication.AICatalogEntry{}, want: "public documents differ from active snapshot"},
		{name: "retired snapshot still requires Search evidence", retired: true, step: "search", field: "items", value: []catalog.CatalogSearchResult{}, want: "local discovery is missing sample"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := publication.SnapshotActive
			if tc.retired {
				state = publication.SnapshotRetired
			}
			r, plan, steps := configuredDemoReadbackFixture(t, state)
			switch {
			case tc.name == "invalid receipt":
				r.Bindings.Format = 2
				steps = nil
			case tc.name == "sample missing from plan":
				plan.Resources[0].Resource.Key = "unrelated-sample"
				steps = steps[:len(plan.Namespaces)+len(plan.Publishers)]
			case tc.step != "":
				i := slices.IndexFunc(steps, func(step smokeClientStep) bool { return step.name == tc.step })
				if i < 0 {
					t.Fatalf("no response for %q", tc.step)
				}
				if tc.field == "" {
					steps[i].status = 503
				} else {
					var body map[string]any
					if err := json.Unmarshal([]byte(steps[i].body), &body); err != nil {
						t.Fatal(err)
					}
					if _, ok := body[tc.field]; !ok {
						t.Fatalf("response %q does not contain %q", tc.step, tc.field)
					}
					body[tc.field] = tc.value
					steps[i].body = demoUnitJSON(t, body)
				}
				// Both public documents must be available before comparing them.
				if tc.step == "public ARD" && tc.field != "" {
					i++
				}
				steps = steps[:i+1]
			}
			fields := make([]map[string]any, len(steps))
			for i, step := range steps {
				if step.name == "search" {
					fields[i] = map[string]any{"limit": 20}
				}
			}
			err := verifyConfiguredDemo(t.Context(), demoUnitClient(t, steps, false, fields), r, plan, state)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("configured demo readback error=%v, want %q", err, tc.want)
			}
		})
	}
}

// TestDemoInventoryRequiresExactSets rejects missing or substituted records as
// well as excess content, including any federation source on a demo target.
func TestDemoInventoryRequiresExactSets(t *testing.T) {
	t.Parallel()
	r := demoVerificationReceipt()
	for _, populated := range []bool{false, true} {
		t.Run(fmt.Sprintf("populated=%t", populated), func(t *testing.T) {
			baseline := demoInventoryResponses(t, r, populated)
			t.Run("success", func(t *testing.T) {
				if err := demoInventory(t.Context(), demoUnitClient(t, baseline, false, nil), "catalog.invalid", r, populated); err != nil {
					t.Fatal(err)
				}
			})
			for i, step := range baseline {
				faults := []string{"extra"}
				if populated && i < len(baseline)-1 {
					faults = append(faults, "missing", "substituted")
				}
				for _, fault := range faults {
					t.Run(step.name+" "+fault, func(t *testing.T) {
						steps := append([]smokeClientStep(nil), baseline[:i+1]...)
						var page struct {
							Items []map[string]string `json:"items"`
						}
						if err := json.Unmarshal([]byte(step.body), &page); err != nil {
							t.Fatal(err)
						}
						want := "receipt does not match catalog inventory"
						switch fault {
						case "extra":
							page.Items = append(page.Items, map[string]string{"id": "00000000-0000-7000-8000-000000000099"})
							want = "unrelated or partial demo content"
						case "missing":
							page.Items = page.Items[1:]
						case "substituted":
							page.Items[0]["id"] = "00000000-0000-7000-8000-000000000099"
						}
						steps[i].body = demoUnitJSON(t, page)
						err := demoInventory(t.Context(), demoUnitClient(t, steps, false, nil), "catalog.invalid", r, populated)
						if err == nil || !strings.Contains(err.Error(), want) {
							t.Fatalf("rejection=%v, want %q", err, want)
						}
					})
				}
			}
		})
	}
}

// TestVerifyDemoStopsOnReadFailure checks top-level failure propagation, including
// fixture attribution, without repeating every item-level field rejection.
func TestVerifyDemoStopsOnReadFailure(t *testing.T) {
	t.Parallel()
	r := demoVerificationReceipt()
	t.Run("invalid receipt before requests", func(t *testing.T) {
		invalid := r
		invalid.TenantID = "00000000-0000-7000-8000-000000000099"
		if err := verifyDemoResponses(t, invalid, nil, false); err == nil || !strings.Contains(err.Error(), "invalid dataset, target or record IDs") {
			t.Fatalf("invalid receipt: %v", err)
		}
	})
	baseline := demoVerificationResponses(t, r)
	for i, step := range baseline {
		fixture := ""
		for _, item := range r.Items {
			if strings.HasPrefix(step.name, item.Key+" ") {
				fixture = item.Key
			}
		}
		if fixture != "" && step.name != fixture+" resource" {
			continue
		}
		for _, fault := range []string{"transport", "JSON", "status"} {
			t.Run(step.name+" "+fault, func(t *testing.T) {
				steps := append([]smokeClientStep(nil), baseline[:i+1]...)
				want := "request failed or deadline exceeded"
				switch fault {
				case "JSON":
					steps[i].body, want = `[`, "invalid API JSON response"
				case "status":
					steps[i].status, steps[i].body, want = 503, "private-demo-response-body", "HTTP 503, expected 200"
				}
				err := verifyDemoResponses(t, r, steps, fault == "transport")
				if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "private-demo") || fixture != "" && !strings.HasPrefix(err.Error(), fixture+": ") {
					t.Fatalf("rejection=%v, want %q attributed to %q without private details", err, want, fixture)
				}
			})
		}
	}
}

// TestVerifyDemoRequiresConsistentDiscovery protects active anonymous publication,
// the published-only membership of both manifests and exact local search evidence.
func TestVerifyDemoRequiresConsistentDiscovery(t *testing.T) {
	t.Parallel()
	r := demoVerificationReceipt()
	baseline := demoVerificationResponses(t, r)
	type rejection struct{ name, step, body, want string }
	cases := []rejection{{name: "success"}}
	for _, step := range baseline {
		var fields []string
		switch step.name {
		case "namespace":
			fields = []string{"id", "tenantId", "slug", "displayName", "revision"}
		case "publisher":
			fields = []string{"id", "tenantId", "displayName", "domains", "approvedPublicationDomains", "revision"}
		case "snapshot":
			fields = []string{"id", "tenantId", "host", "state", "audience"}
		}
		for _, field := range fields {
			var body map[string]any
			if err := json.Unmarshal([]byte(step.body), &body); err != nil {
				t.Fatal(err)
			}
			body[field] = "wrong"
			switch field {
			case "id", "tenantId":
				body[field] = "00000000-0000-7000-8000-000000000099"
			case "revision":
				body[field] = 99
			case "domains", "approvedPublicationDomains":
				body[field] = []string{"other.catalog.invalid"}
			}
			want := "fixture field " + field + " differs"
			if step.name == "snapshot" {
				want = "active demo snapshot differs"
			}
			cases = append(cases, rejection{step.name + " " + field, step.name, demoUnitJSON(t, body), want})
		}
	}
	for _, fault := range []string{"ARD count", "ARD excess", "Registry absent", "ARD duplicate", "ARD version", "ARD draft", "ARD pending", "AI count", "AI excess", "AI duplicate", "AI draft", "AI pending", "search count", "search excess", "search cursor", "search partial", "search local absent", "search release", "search identifier", "search kind", "search duplicate", "reordered"} {
		manifest, aiCatalog, search := demoDiscoveryDocuments(r)
		step, want := "ARD", "snapshot delivery differs"
		var body any
		switch fault {
		case "ARD count":
			manifest.Entries = manifest.Entries[:3]
			want = "public manifest must contain three Resources and the Registry"
		case "ARD excess":
			manifest.Entries = append(manifest.Entries, publication.Entry{Identifier: "urn:air:demo.catalog.example.com:demo:unrelated"})
			want = "public manifest must contain three Resources and the Registry"
		case "Registry absent":
			manifest.Entries[0].Type = "application/json"
			want = "public manifest must contain three Resources and the Registry"
		case "ARD version":
			manifest.Entries[1].Version = "2.0.1"
		case "ARD duplicate":
			manifest.Entries[1] = manifest.Entries[2]
		case "ARD draft":
			want = "public manifest must contain three Resources and the Registry"
			manifest.Entries[0].Identifier = r.Items[3].Identifier
		case "ARD pending":
			want = "public manifest must contain three Resources and the Registry"
			manifest.Entries[0].Identifier = r.Items[4].Identifier
		case "AI count":
			aiCatalog.Entries = aiCatalog.Entries[:2]
		case "AI excess":
			aiCatalog.Entries = append(aiCatalog.Entries, publication.AICatalogEntry{Identifier: "urn:air:demo.catalog.example.com:demo:unrelated"})
		case "AI duplicate":
			aiCatalog.Entries[0] = aiCatalog.Entries[1]
		case "AI draft":
			aiCatalog.Entries[0].Identifier = r.Items[3].Identifier
		case "AI pending":
			aiCatalog.Entries[0].Identifier = r.Items[4].Identifier
		case "search count":
			search.Items = search.Items[:2]
		case "search excess":
			search.Items = append(search.Items, search.Items[0])
		case "search cursor":
			search.NextCursor = "another-page"
		case "search partial":
			search.Partial = true
		case "search local absent":
			search.Items[0].Local = nil
		case "search release":
			search.Items[0].Local.Release.ID = r.Items[1].ReleaseID
		case "search identifier":
			search.Items[0].Identifier = r.Items[1].Identifier
		case "search kind":
			search.Items[0].Kind = catalog.KindSkill
		case "search duplicate":
			search.Items[0] = search.Items[1]
		case "reordered":
			slices.Reverse(manifest.Entries)
			slices.Reverse(aiCatalog.Entries)
			slices.Reverse(search.Items)
		}
		body = manifest
		if strings.HasPrefix(fault, "AI ") {
			step, body = "AI Catalog", aiCatalog
			if fault == "AI count" || fault == "AI excess" {
				want = "AI Catalog must contain three published Resources"
			}
		} else if strings.HasPrefix(fault, "search ") {
			step, body, want = "search", search, "governed Search identities differ"
			if fault == "search count" || fault == "search excess" || fault == "search cursor" || fault == "search partial" {
				want = "governed Search does not contain exactly three published items"
			}
		}
		if fault == "reordered" {
			t.Run(fault, func(t *testing.T) {
				steps := append([]smokeClientStep(nil), baseline...)
				steps[len(steps)-3].body = demoUnitJSON(t, manifest)
				steps[len(steps)-2].body = demoUnitJSON(t, aiCatalog)
				steps[len(steps)-1].body = demoUnitJSON(t, search)
				if err := verifyDemoResponses(t, r, steps, false); err != nil {
					t.Fatal(err)
				}
			})
			continue
		}
		cases = append(cases, rejection{fault, step, demoUnitJSON(t, body), want})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			steps := append([]smokeClientStep(nil), baseline...)
			if tc.step != "" {
				index := slices.IndexFunc(steps, func(step smokeClientStep) bool { return step.name == tc.step })
				if index < 0 {
					t.Fatal("fault has no matching request")
				}
				steps[index].body = tc.body
				// Membership comparisons require both manifests before deciding.
				if tc.step == "ARD" && tc.want == "snapshot delivery differs" {
					index++
				}
				steps = steps[:index+1]
			}
			err := verifyDemoResponses(t, r, steps, false)
			if tc.step == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("rejection=%v, want %q", err, tc.want)
			}
		})
	}
}

// These are parser and continuation decisions over static bytes. Real HTTP
// pagination qualification remains in the functional demo suite.
func TestDemoInventoryPaginationRefusal(t *testing.T) {
	t.Parallel()
	const first = "00000000-0000-7000-8000-000000000041"
	const second = "00000000-0000-7000-8000-000000000042"
	const base = "/api/v1/publication/snapshots?host=catalog.invalid&limit=6"
	page := func(ids []string, cursor string) string {
		items := make([]map[string]string, 0, len(ids))
		for _, id := range ids {
			items = append(items, map[string]string{"id": id})
		}
		return demoUnitJSON(t, map[string]any{"items": items, "nextCursor": cursor})
	}
	for _, tc := range []struct {
		name         string
		maximum      int
		pages, paths []string
		want         []string
		problem      string
	}{
		{name: "empty zero-bound", maximum: 0, pages: []string{page(nil, "")}},
		{name: "escaped continuation at bound", maximum: 2, pages: []string{page([]string{first}, "a+b /?&"), page([]string{second}, "")}, paths: []string{base, base + "&cursor=a%2Bb+%2F%3F%26"}, want: []string{first, second}},
		{name: "maximum cursor", maximum: 2, pages: []string{page([]string{first}, strings.Repeat("c", 2048)), page([]string{second}, "")}, paths: []string{base, base + "&cursor=" + strings.Repeat("c", 2048)}, want: []string{first, second}},
		{name: "missing items", maximum: 2, pages: []string{`{}`}, problem: "inventory response must contain an items array"},
		{name: "null items", maximum: 2, pages: []string{`{"items":null}`}, problem: "inventory response must contain an items array"},
		{name: "invalid identity", maximum: 2, pages: []string{page([]string{"not-a-uuid"}, "")}, problem: "invalid or repeated inventory ID"},
		{name: "duplicate across pages", maximum: 2, pages: []string{page([]string{first}, "next"), page([]string{first}, "")}, problem: "invalid or repeated inventory ID"},
		{name: "extra after full page", maximum: 1, pages: []string{page([]string{first}, "next"), page([]string{second}, "")}, problem: "unrelated or partial demo content; refusing writes"},
		{name: "empty continued page", maximum: 2, pages: []string{page(nil, "next")}, problem: "inventory pagination exceeded the demo bound"},
		{name: "repeated cursor", maximum: 2, pages: []string{page([]string{first}, "next"), page([]string{second}, "next")}, problem: "inventory pagination exceeded the demo bound"},
		{name: "oversized cursor", maximum: 2, pages: []string{page([]string{first}, strings.Repeat("c", 2049))}, problem: "inventory pagination exceeded the demo bound"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := make([]smokeClientStep, len(tc.pages))
			for i, body := range tc.pages {
				path := base
				if i > 0 {
					path += "&cursor=next"
				}
				if tc.paths != nil {
					path = tc.paths[i]
				}
				steps[i] = smokeClientStep{name: tc.name, method: "GET", path: path, token: "local-admin", status: 200, body: body}
			}
			ids, err := demoPageIDs(t.Context(), demoUnitClient(t, steps, false, nil), "/api/v1/publication/snapshots?host=catalog.invalid", tc.maximum)
			if tc.problem != "" {
				if err == nil || err.Error() != "seed-demo: "+tc.problem || ids != nil {
					t.Fatalf("ids=%v err=%v", ids, err)
				}
			} else if err != nil || !slices.Equal(ids, tc.want) {
				t.Fatalf("ids=%v err=%v want=%v", ids, err, tc.want)
			}
		})
	}
}
