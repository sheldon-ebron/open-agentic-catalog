package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

type registryReadFixture struct {
	publication.RegistryLifecycleStore
	publication.RegistryDefinitionReader
	calls int
	last  publication.RegistryRead
	at    time.Time
	err   error
}

const registryTestSnapshot = "00000000-0000-7000-8000-000000000101"
const registryTestDefinition = "{\n  \"name\": \"com.example/Test\", \"version\": \"2.4.0+build.7\"\n}"

func (f *registryReadFixture) ReadRegistryPage(_ context.Context, _, _ string, input publication.RegistryRead) (publication.RegistryPage, error) {
	f.calls++
	f.last = input
	if f.err != nil {
		return publication.RegistryPage{}, f.err
	}
	if input.SnapshotID != "" && !input.ActivatedAt.Equal(f.at) {
		return publication.RegistryPage{}, catalog.E(catalog.CodeConflict, "Registry publication changed")
	}
	result := publication.RegistryPage{SnapshotID: registryTestSnapshot, ActivatedAt: f.at}
	if input.After == "" && (input.Version == "" || input.Version == "2.4.0+build.7") {
		result.Members = []publication.RegistryPublicDefinition{{Name: "com.example/Test", Definition: []byte(registryTestDefinition)}}
		result.More = input.Name == ""
	}
	return result, nil
}

func TestRegistryReadExactBytesAndBoundContinuation(t *testing.T) {
	fixture := &registryReadFixture{at: time.Unix(100, 0).UTC()}
	const tenant = "00000000-0000-7000-8000-000000000001"
	const host = "registry.example.test"
	manager, err := publication.NewRegistryManager(tenant, host, "example.test", fixture, fixture, clock.Real{}, id.Generator{})
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{cursorKey: []byte("01234567890123456789012345678901"), discovery: map[string]DiscoveryHost{
		host:                 {Mode: DiscoveryAnonymous, Host: host, TenantID: tenant, Registry: manager},
		"other.example.test": {Mode: DiscoveryAnonymous, Host: "other.example.test", TenantID: tenant, Registry: manager},
	}}
	mux := http.NewServeMux()
	mux.HandleFunc(registryListPath, server.handleRegistryRead)
	mux.HandleFunc(registryDetailPath, server.handleRegistryRead)
	handler := cors([]string{"https://browser.example.test"}, mux)
	request := func(method, requestHost, path string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), method, "https://"+requestHost+path, nil)
		for key, value := range headers {
			r.Header.Set(key, value)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	const exact = "/v0.1/servers/com.example%2FTest/versions/2.4.0%2Bbuild.7"
	got := request(http.MethodGet, host, exact, nil)
	if got.Code != http.StatusOK || got.Body.String() != `{"server":`+registryTestDefinition+`,"_meta":{}}` || fixture.last.Name != "com.example/Test" || fixture.last.Version != "2.4.0+build.7" {
		t.Fatalf("exact Registry read: %d %s %+v", got.Code, got.Body, fixture.last)
	}
	got = request(http.MethodGet, host, registryListPath+"?limit=50&search=TEST&version=latest", nil)
	var page struct {
		Metadata struct {
			Count      int    `json:"count"`
			NextCursor string `json:"nextCursor"`
		} `json:"metadata"`
	}
	if got.Code != http.StatusOK || json.Unmarshal(got.Body.Bytes(), &page) != nil || page.Metadata.Count != 1 || page.Metadata.NextCursor == "" || fixture.last.Limit != 25 {
		t.Fatalf("first Registry page: %d %s", got.Code, got.Body)
	}
	continuation := registryListPath + "?cursor=" + page.Metadata.NextCursor
	got = request(http.MethodGet, host, continuation, nil)
	if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"servers":[]`) || fixture.last.Search != "test" || fixture.last.After != "com.example/Test" {
		t.Fatalf("continued Registry page: %d %s %+v", got.Code, got.Body, fixture.last)
	}
	for _, check := range []struct{ host, path string }{{host, continuation + "&limit=2"}, {host, continuation + "A"}, {"other.example.test", continuation}, {host, registryListPath + "?include_deleted=true"}, {host, registryListPath + "?search=test&search=test"}, {host, strings.Replace(exact, "%2F", "%252F", 1)}} {
		before := fixture.calls
		if got = request(http.MethodGet, check.host, check.path, nil); got.Code != http.StatusBadRequest || fixture.calls != before {
			t.Fatalf("invalid Registry read %q: %d %s", check.path, got.Code, got.Body)
		}
	}
	fixture.at = fixture.at.Add(time.Second)
	if got = request(http.MethodGet, host, continuation, nil); got.Code != http.StatusConflict {
		t.Fatalf("continuation after reactivation: %d %s", got.Code, got.Body)
	}
	before := fixture.calls
	preflight := map[string]string{"Origin": "https://browser.example.test", "Access-Control-Request-Method": "GET", "Access-Control-Request-Headers": "Authorization, Content-Type"}
	for _, path := range []string{registryListPath, exact} {
		for _, method := range []string{http.MethodGet, http.MethodOptions} {
			got = request(method, host, path+"?undeclared=true", preflight)
			if got.Code != http.StatusBadRequest || fixture.calls != before {
				t.Fatalf("Registry accepted undeclared query parameter for %s %s: %d", method, path, got.Code)
			}
		}
	}
	got = request(http.MethodOptions, host, exact, preflight)
	if got.Code != http.StatusNoContent || got.Header().Get("Access-Control-Allow-Origin") != "*" || got.Header().Get("Access-Control-Allow-Credentials") != "" || got.Header().Get("Access-Control-Max-Age") != "" || fixture.calls != before {
		t.Fatalf("Registry preflight: %d %v", got.Code, got.Header())
	}
	preflight["Access-Control-Request-Headers"] = "If-Match"
	if got = request(http.MethodOptions, host, exact, preflight); got.Code != http.StatusBadRequest || fixture.calls != before {
		t.Fatalf("Registry preflight invalid header: %d", got.Code)
	}
	if got = request(http.MethodPost, host, exact, nil); got.Code != http.StatusMethodNotAllowed || got.Header().Get("Allow") != "GET, OPTIONS" || fixture.calls != before {
		t.Fatalf("Registry method refusal: %d %v", got.Code, got.Header())
	}
	fixture.err = catalog.E(catalog.CodeNotFound, "withdrawn")
	got = request(http.MethodGet, host, exact, map[string]string{"If-None-Match": `"old"`})
	if got.Code != http.StatusNotFound || got.Header().Get("Cache-Control") != "no-store" || got.Header().Get("ETag") != "" || got.Body.String() != "{\"error\":\"Server not found\"}\n" {
		t.Fatalf("withdrawn conditional Registry read: %d %v %s", got.Code, got.Header(), got.Body)
	}
}
