//go:build functional

package web

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/adapter"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
	platformruntime "github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/runtime"
)

func TestAuthoringVersionReplayAfterUIResponseLimit(t *testing.T) {
	runtime, err := platformruntime.Build(t.Context(), platformruntime.BuildOptions{ConfigPath: "../../../config/local.json", Role: config.RoleAll, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	api := httptest.NewServer(runtime.HTTP.Handler())
	defer api.Close()
	c := fixtureConfig(t, api.URL)
	c.ResponseBytes = 2 << 20
	if err := os.WriteFile(c.DevelopmentUsersFile, []byte(`[{"alias":"reader","label":"Author","token":"local-admin"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	normal := newFixture(t, c)
	cookie := loginFixture(t, normal)
	write := func(host *Server, path, key, body string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, c.Origin+"/_catalog"+path, strings.NewReader(body))
		request.Header.Set("Origin", c.Origin)
		request.Header.Set("X-Catalog-Request", "1")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", key)
		request.AddCookie(cookie)
		result := httptest.NewRecorder()
		host.ServeHTTP(result, request)
		return result
	}
	success := func(response *httptest.ResponseRecorder, value any) {
		t.Helper()
		if response.Code != http.StatusCreated {
			t.Fatalf("unexpected status=%d body=%s", response.Code, response.Body.String())
		}
		if err := json.Unmarshal(response.Body.Bytes(), value); err != nil {
			t.Fatal(err)
		}
	}
	var namespace catalog.Namespace
	success(write(normal, "/api/v1/namespaces", "namespace", `{"slug":"input-limit-probe","displayName":"Input limit probe"}`), &namespace)
	resourceBody, err := json.Marshal(map[string]string{"namespaceId": namespace.ID, "kind": "skill", "canonicalIdentifier": "urn:air:catalog.example.com:input-limit-probe:sample"})
	if err != nil {
		t.Fatal(err)
	}
	var resource catalog.Resource
	success(write(normal, "/api/v1/resources", "resource", string(resourceBody)), &resource)
	raw, err := json.Marshal(catalog.CreateVersionInput{Version: "1.0.0", Representations: []catalog.RepresentationInput{{
		Role: "primary", MediaType: adapter.MediaSkillMarkdown, Content: "---\nname: sample\ndescription: A local response budget control.\n---\n" + strings.Repeat("ordinary instruction text\n", 1200),
	}}})
	if err != nil || len(raw) >= int(c.RequestBytes) {
		t.Fatal("invalid request budget control", err, len(raw))
	}
	// Both hosts share the exact cookie keys and selected upstream.
	c.ResponseBytes = 1 << 10
	limited := newFixture(t, c)
	path := "/api/v1/resources/" + resource.ID + "/versions"
	hidden := write(limited, path, "original-version", string(raw))
	if hidden.Code != http.StatusBadGateway || !strings.Contains(hidden.Body.String(), "catalog_unavailable") || len(hidden.Body.Bytes()) > 1024 {
		t.Fatalf("unexpected response-budget refusal: %d bytes=%d", hidden.Code, len(hidden.Body.Bytes()))
	}
	list := func() []catalog.ResourceVersion {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, api.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer local-admin")
		response, err := api.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		var result struct {
			Items []catalog.ResourceVersion `json:"items"`
		}
		if err := json.NewDecoder(response.Body).Decode(&result); err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("Version readback: %d %v", response.StatusCode, err)
		}
		return result.Items
	}
	before := list()
	if len(before) != 1 {
		t.Fatalf("Version count after gateway error: %d", len(before))
	}
	again := write(limited, path, "original-version", string(raw))
	if again.Code != http.StatusBadGateway {
		t.Fatalf("same response cap unexpectedly admitted result: %d", again.Code)
	}
	requestLimited := c
	requestLimited.RequestBytes = 1 << 10
	rejected := write(newFixture(t, requestLimited), path, "original-version", string(raw))
	if rejected.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rejected.Body.String(), "request_too_large") {
		t.Fatalf("unexpected retry request-budget refusal: %d", rejected.Code)
	}
	c.ResponseBytes = 2 << 20
	raised := newFixture(t, c)
	replayed := write(raised, path, "original-version", string(raw))
	var ack struct {
		Version  catalog.ResourceVersion `json:"version"`
		Revision catalog.VersionRevision `json:"revision"`
		Evidence catalog.EvidenceSet     `json:"evidence"`
	}
	success(replayed, &ack)
	after := list()
	if replayed.Header().Get("Idempotency-Replayed") != "true" || replayed.Header().Get("ETag") == "" ||
		len(after) != 1 || ack.Version.ID != before[0].ID || after[0].Revision != before[0].Revision ||
		ack.Revision.ID != before[0].CandidateRevisionID || after[0].CandidateRevisionID != before[0].CandidateRevisionID ||
		ack.Evidence.State != catalog.EvidenceComplete {
		t.Fatal("original logical save was not recovered exactly")
	}
	if replayed.Body.Len() <= 1<<10 {
		t.Fatal("recovered response does not cross the original ceiling")
	}
}
