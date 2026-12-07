package main

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/demodata"
)

func demoCollisionClient(t *testing.T, inventory map[string][]map[string]string, reads *[]string) *smokeHTTPClient {
	t.Helper()
	return &smokeHTTPClient{baseURL: "http://127.0.0.1:8080", safeErrors: true,
		client: &http.Client{Transport: catalogctlRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer local-admin" ||
				r.Header.Get("Idempotency-Key") != "" || r.Header.Get("If-Match") != "" {
				t.Fatalf("preflight made a non-read-only request: %s %s", r.Method, r.URL.Path)
			}
			*reads = append(*reads, r.URL.Path)
			var body any
			if objects, ok := inventory[r.URL.Path]; ok {
				if r.URL.Query().Get("limit") != "6" {
					t.Fatalf("preflight inventory lost its bounded page: %s", r.URL.RequestURI())
				}
				items := make([]map[string]string, 0, len(objects))
				for _, object := range objects {
					items = append(items, map[string]string{"id": object["id"]})
				}
				body = map[string]any{"items": items}
			} else {
				path, _ := strings.CutPrefix(r.URL.Path, "/api/v1/")
				collection, id, _ := strings.Cut(path, "/")
				for _, object := range inventory["/api/v1/"+collection] {
					if object["id"] == id {
						body = object
						break
					}
				}
				if body == nil {
					t.Fatalf("unexpected inventory lookup: %s", r.URL.RequestURI())
				}
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Etag": {`"rev-2"`}},
				Body: io.NopCloser(strings.NewReader(demoUnitJSON(t, body)))}, nil
		})}}
}

func TestDemoCollisionPreflightRequiresExactNamespaceOwnership(t *testing.T) {
	const nsCollection = "/api/v1/namespaces"
	const wantedSlug = "ide-plugins"
	const resource = "urn:air:fixture.example:coverage:example"
	owned := map[string]string{"id": demoTestUUID(5001), "slug": wantedSlug}
	foreign := map[string]string{"id": demoTestUUID(5002), "slug": wantedSlug}
	unrelated := map[string]string{"id": demoTestUUID(5003), "slug": "unrelated"}
	plan := demodata.Plan{
		Namespaces: []demodata.Namespace{{Key: wantedSlug}},
		Resources:  []demodata.PreparedResource{{Resource: demodata.Resource{Identifier: resource}}},
	}
	for _, variant := range []struct {
		name, refusal string
		check         func(context.Context, *smokeHTTPClient, *demoProgress) error
	}{
		{"configured", "seed-demo: unowned sample or parent collision; refusing writes", func(ctx context.Context, c *smokeHTTPClient, p *demoProgress) error {
			return preflightConfiguredCollisions(ctx, c, p, plan)
		}},
		{"expanded", "seed-demo: expanded fixture collision; refusing writes", preflightDemoCollisions},
	} {
		for _, tc := range []struct {
			name       string
			objects    []map[string]string
			journal    bool
			wantRefuse bool
		}{
			{name: "empty inventory"},
			{name: "journal owns exact match", objects: []map[string]string{owned, unrelated}, journal: true},
			{name: "unowned match", objects: []map[string]string{owned}, wantRefuse: true},
			{name: "matching slug with wrong ID", objects: []map[string]string{foreign}, journal: true, wantRefuse: true},
			{name: "ambiguous match includes owned ID", objects: []map[string]string{owned, foreign}, journal: true, wantRefuse: true},
		} {
			t.Run(variant.name+"/"+tc.name, func(t *testing.T) {
				p := &demoProgress{Origin: "https://archives.example"}
				if tc.journal {
					p.Steps = []demoStep{{Path: nsCollection, Body: json.RawMessage(`{"slug":"ide-plugins"}`),
						Response: json.RawMessage(demoUnitJSON(t, owned))}}
				}
				var reads []string
				c := demoCollisionClient(t, map[string][]map[string]string{nsCollection: tc.objects, "/api/v1/resources": nil}, &reads)
				err := variant.check(t.Context(), c, p)
				if tc.wantRefuse {
					if err == nil || err.Error() != variant.refusal || len(reads) != 1+len(tc.objects) || reads[0] != nsCollection {
						t.Fatalf("collision did not stop at the exact ownership check: err=%v reads=%v", err, reads)
					}
				} else if err != nil || !slices.Contains(reads, "/api/v1/resources") {
					t.Fatalf("valid namespace did not admit the resource preflight: err=%v reads=%v", err, reads)
				}
			})
		}
	}
}

func TestConfiguredDemoCollisionPreflightUsesRetainedAndJournalBindings(t *testing.T) {
	const nsCollection = "/api/v1/namespaces"
	const pubCollection = "/api/v1/publishers"
	const resourceCollection = "/api/v1/resources"
	namespace := map[string]string{"id": demoTestUUID(5004), "slug": "bound-namespace"}
	publisher := map[string]string{"id": demoTestUUID(5005), "displayName": "Human readable publisher"}
	resource := map[string]string{"id": demoTestUUID(5006), "canonicalIdentifier": "urn:air:fixture.example:configured:bound"}
	plan := demodata.Plan{
		Namespaces: []demodata.Namespace{{Key: "bound-namespace"}},
		Publishers: []demodata.Publisher{{Key: "publisher-key", DisplayName: "Human readable publisher"}},
		Resources:  []demodata.PreparedResource{{Resource: demodata.Resource{Identifier: resource["canonicalIdentifier"]}}},
	}
	for _, change := range []string{"none", "namespace", "publisher", "resource"} {
		t.Run(change, func(t *testing.T) {
			p := &demoProgress{Original: &demoReceipt{
				Bindings: &demoBindings{Namespaces: map[string]string{"bound-namespace": namespace["id"]}},
				Items:    []demoItem{{Identifier: resource["canonicalIdentifier"], ResourceID: resource["id"]}},
			}, Steps: []demoStep{{Path: pubCollection, Body: json.RawMessage(`{"displayName":"Human readable publisher"}`),
				Response: json.RawMessage(demoUnitJSON(t, publisher))}}}
			inventory := map[string][]map[string]string{nsCollection: {maps.Clone(namespace)}, pubCollection: {maps.Clone(publisher)}, resourceCollection: {maps.Clone(resource)}}
			want := []string{nsCollection, nsCollection + "/" + namespace["id"], pubCollection, pubCollection + "/" + publisher["id"],
				resourceCollection, resourceCollection + "/" + resource["id"]}
			if change != "none" {
				collection := map[string]string{"namespace": nsCollection, "publisher": pubCollection, "resource": resourceCollection}[change]
				id := demoTestUUID(5007)
				inventory[collection][0]["id"] = id
				end := slices.Index(want, collection) + 2
				want = want[:end]
				want[end-1] = collection + "/" + id
			}
			var reads []string
			err := preflightConfiguredCollisions(t.Context(), demoCollisionClient(t, inventory, &reads), p, plan)
			if !slices.Equal(reads, want) {
				t.Fatalf("preflight read order = %v, want %v", reads, want)
			}
			if change == "none" {
				if err != nil {
					t.Fatalf("valid receipt or publisher journal binding refused: %v", err)
				}
			} else if err == nil || err.Error() != "seed-demo: unowned sample or parent collision; refusing writes" {
				t.Fatalf("mismatched %s binding admitted: %v", change, err)
			}
		})
	}
}

func TestExpandedDemoCollisionPreflightChecksTheLastExtensionResource(t *testing.T) {
	const nsCollection = "/api/v1/namespaces"
	const resourceCollection = "/api/v1/resources"
	const firstMinimal = "urn:air:demo.catalog.example.com:demo:order-agent"
	const lastExtension = "urn:air:demo.catalog.example.com:ide-plugins:release-workflow"
	for _, tc := range []struct {
		name, identifier            string
		resourceReads               int
		extend, journal, wantRefuse bool
	}{
		{name: "fresh run checks the first minimal identifier", identifier: firstMinimal, resourceReads: 1, wantRefuse: true},
		{name: "extension skips the existing minimal identifiers", identifier: firstMinimal, resourceReads: 9, extend: true},
		{name: "unowned final extension identifier blocks work", identifier: lastExtension, resourceReads: 9, extend: true, wantRefuse: true},
		{name: "journal owns final extension identifier", identifier: lastExtension, resourceReads: 9, extend: true, journal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &demoProgress{Origin: "https://archives.example"}
			if tc.extend {
				p.Original = &demoReceipt{Dataset: demoID}
			}
			id := demoTestUUID(5008)
			resource := map[string]string{"id": id, "canonicalIdentifier": tc.identifier}
			if tc.journal {
				p.Steps = []demoStep{{Path: resourceCollection,
					Body:     json.RawMessage(demoUnitJSON(t, map[string]string{"canonicalIdentifier": tc.identifier})),
					Response: json.RawMessage(demoUnitJSON(t, resource))}}
			}
			var reads []string
			c := demoCollisionClient(t, map[string][]map[string]string{nsCollection: nil, resourceCollection: {resource}}, &reads)
			err := preflightDemoCollisions(t.Context(), c, p)
			if tc.wantRefuse {
				if err == nil || err.Error() != "seed-demo: expanded fixture collision; refusing writes" {
					t.Fatalf("unowned resource %s was not refused: %v", tc.identifier, err)
				}
			} else if err != nil {
				t.Fatalf("owned inventory was refused: %v", err)
			}
			want := make([]string, 1, 1+2*tc.resourceReads)
			want[0] = nsCollection
			for range tc.resourceReads {
				want = append(want, resourceCollection, resourceCollection+"/"+id)
			}
			if !slices.Equal(reads, want) {
				t.Fatalf("preflight reads = %v, want %v", reads, want)
			}
		})
	}
}
