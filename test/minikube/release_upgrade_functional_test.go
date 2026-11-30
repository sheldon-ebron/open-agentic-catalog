//go:build minikube && functional

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
)

// A create and a subsequent GET can consistently return the same wrong record.
// The fixture must compare both with the author's original command.
func TestUpgradeWriteChecksTheRequestedResource(t *testing.T) {
	for _, field := range []string{"valid", "kind", "tenant", "revision", "location"} {
		t.Run(field, func(t *testing.T) {
			h := &harness{ctx: t.Context(), suffix: "test", releaseUpgrade: &releaseUpgrade{namespaceID: "owned"}, tokens: map[string]string{"contributor": "author", "reader": "reader"}}
			record := catalog.Resource{ID: "resource", NamespaceID: "owned", TenantID: primaryTenantID, CanonicalIdentifier: "urn:air:catalog.example.com:upgrade:fresh-test", Kind: catalog.KindSkill, Revision: 1}
			etag, location := `"rev-1"`, "/api/v1/resources/resource"
			switch field {
			case "kind":
				record.Kind = catalog.KindAgent
			case "tenant":
				record.TenantID = otherTenantID
			case "revision":
				record.Revision, etag = 2, `"rev-2"`
			case "location":
				location = "/api/v1/resources/another"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", etag)
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/resources" && r.Header.Get("Authorization") == "Bearer author":
					w.Header().Set("Location", location)
					w.WriteHeader(http.StatusCreated)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/resources/resource" && r.Header.Get("Authorization") == "Bearer reader":
				default:
					http.Error(w, "unexpected request", http.StatusBadRequest)
					return
				}
				if err := json.NewEncoder(w).Encode(record); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(server.Close)
			_, err := h.writeUpgradeResource(server.URL, "fresh")
			if (err != nil) != (field != "valid") {
				t.Fatalf("unexpected %s readback outcome: %v", field, err)
			}
		})
	}
}
