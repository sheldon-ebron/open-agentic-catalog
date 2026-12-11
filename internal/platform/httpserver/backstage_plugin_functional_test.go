//go:build functional

package httpserver

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

const backstagePublicationHost = "peer-b.open-agentic-catalog-e2e.svc.cluster.local"

// captureBackstagePublication runs ordinary Catalog review and activation on the
// real Plugin archive fixture for the owned Minikube replay.
func captureBackstagePublication(t *testing.T, httpServer *httptest.Server, destination, archiveURL string, ns catalog.Namespace, resource catalog.Resource, revision catalog.VersionRevision) {
	t.Helper()
	t.Run("capture-Backstage-publication", func(t *testing.T) {
		change := func(actor, path, key, etag string, body any, status int) httpResult {
			result := requestJSON(t, httpServer.URL, http.MethodPost, path, actor, key, etag, body)
			requireStatus(t, result, status)
			return result
		}
		var publisher catalog.Publisher
		ce := change("admin", "/api/v1/publishers", "capture-publisher", "", map[string]any{"displayName": "Sandbox publisher", "domains": []string{"catalog.example.com"}}, 201)
		decodeResult(t, ce, &publisher)
		change("admin", "/api/v1/publishers/"+publisher.ID+"/publication-domains/catalog.example.com:approve", "capture-domain", ce.header.Get("ETag"), map[string]any{"reason": "Fixture ownership"}, 200)
		var listing catalog.CatalogListing
		ce = change("admin", "/api/v1/catalog-listings", "capture-listing", "", map[string]any{"namespaceId": ns.ID, "resourceId": resource.ID}, 201)
		decodeResult(t, ce, &listing)
		lp := "/api/v1/catalog-listings/" + listing.ID
		ce = change("admin", lp+"/revisions", "capture-listing-revision", ce.header.Get("ETag"), map[string]any{"versionRevisionId": revision.ID, "displayName": "Reviewed Plugin", "description": "Synthetic published Plugin metadata", "publisherId": publisher.ID, "visibility": "public", "license": "Apache-2.0", "representativeQueries": []string{"Find the Plugin", "Find synthetic tool metadata"}}, 201)
		listingETag := ce.header.Get("ETag")
		ce = change("admin", lp+"/submissions", "capture-submit", "", map[string]any{}, 201)
		var submitted struct {
			ID string `json:"id"`
		}
		decodeResult(t, ce, &submitted)
		change("reviewer", "/api/v1/review-submissions/"+submitted.ID+":approve", "capture-review", ce.header.Get("ETag"), map[string]any{"reason": "Independent fixture review"}, 200)
		change("publisher", lp+":publish", "capture-publish", listingETag, map[string]any{"submissionId": submitted.ID}, 201)
		ce = change("publisher", "/api/v1/publication/snapshots", "capture-build", "", map[string]any{"host": backstagePublicationHost}, 201)
		var candidate publication.Snapshot
		decodeResult(t, ce, &candidate)
		change("publisher", "/api/v1/publication/snapshots/"+candidate.ID+":activate", "capture-activate", ce.header.Get("ETag"), map[string]any{"host": backstagePublicationHost, "reason": "Activate fixture"}, 200)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, httpServer.URL+"/.well-known/ard.json", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = backstagePublicationHost + ":8443"
		resp, err := httpServer.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		closeErr := resp.Body.Close()
		if err != nil || closeErr != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("manifest HTTP %d: %s (%v, %v)", resp.StatusCode, body, err, closeErr)
		}
		requireControlSchema(t, "ARDManifest", body)
		if !bytes.Contains(body, []byte(catalog.PluginMediaZIP)) || !bytes.Contains(body, []byte(archiveURL)) {
			t.Fatal("published Plugin metadata missing", string(body))
		}
		capture, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600) // #nosec G304 G703 -- the harness supplies an explicit owned output path; create exclusively.
		if err != nil {
			t.Fatal(err)
		}
		if _, err := capture.Write(body); err != nil {
			_ = capture.Close()
			t.Fatal(err)
		}
		if err := capture.Close(); err != nil {
			t.Fatal(err)
		}
	})

}
