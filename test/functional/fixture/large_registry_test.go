package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func checkLargeRegistryState(t *testing.T, mux *http.ServeMux, pages []int, dataRequests int) {
	t.Helper()
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/large-registry/control", nil))
	want, err := json.Marshal(map[string]any{"requests": pages, "dataRequests": dataRequests})
	if err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != string(want) {
		t.Fatalf("Registry progress: %d %s, want %s", response.Code, response.Body, want)
	}
}

func TestLargeRegistryFixtureRetainsProgressAcrossBarrierRelease(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	registerLargeRegistry(mux)
	call := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), method, "/large-registry/"+path, strings.NewReader(body)))
		return response
	}
	if response := call(http.MethodPost, "control", `{"mode":"hold"}`); response.Code != http.StatusOK {
		t.Fatalf("select barrier: %d %s", response.Code, response.Body)
	}
	probe := call(http.MethodGet, "agents?pageSize=1", "")
	if probe.Code != http.StatusOK || !strings.Contains(probe.Body.String(), "Previous Inventory Sentinel") {
		t.Fatalf("capability probe: %d %s", probe.Code, probe.Body)
	}
	blocked := call(http.MethodGet, fmt.Sprintf("agents?pageSize=100&pageToken=fixture-page-%d", largeFixtureBarrier), "")
	if blocked.Code != http.StatusServiceUnavailable || blocked.Header().Get("Retry-After") != "5" {
		t.Fatalf("restart barrier: %d %v", blocked.Code, blocked.Header())
	}
	if response := call(http.MethodPost, "control", `{"mode":"release"}`); response.Code != http.StatusOK {
		t.Fatalf("release barrier: %d %s", response.Code, response.Body)
	}
	last := call(http.MethodGet, "agents?pageSize=100&pageToken=fixture-page-127", "")
	var page struct {
		Items     []map[string]any `json:"items"`
		PageToken string           `json:"pageToken"`
		Total     int              `json:"total"`
	}
	if err := json.Unmarshal(last.Body.Bytes(), &page); err != nil || last.Code != http.StatusOK ||
		len(page.Items) != 100 || page.Total != largeFixtureEntries || page.PageToken != "" {
		t.Fatalf("terminal page: status %d, items %d, total %d, token %q, error %v", last.Code, len(page.Items), page.Total, page.PageToken, err)
	}
	checkLargeRegistryState(t, mux, []int{largeFixtureBarrier, 127}, 3)
	if response := call(http.MethodPost, "control", `{"mode":"overflow"}`); response.Code != http.StatusOK {
		t.Fatalf("change fixture mode: %d %s", response.Code, response.Body)
	}
	checkLargeRegistryState(t, mux, nil, 3)
}

func TestLargeRegistryFixtureServesSelectedFaultWithExactPageProgress(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode         string
		page         int
		wantStatus   int
		retryAfter   string
		total        int
		firstMember  string
		continuation string
	}{
		{mode: "baseline", wantStatus: http.StatusOK, total: 2, firstMember: "Previous Inventory Sentinel"},
		{mode: "overflow", wantStatus: http.StatusOK, total: 12801, firstMember: "Large Inventory 00000", continuation: "fixture-page-1"},
		{mode: "duplicate", page: 1, wantStatus: http.StatusOK, total: 12800, firstMember: "Large Inventory 00000", continuation: "fixture-page-2"},
		{mode: "expired", page: 1, wantStatus: http.StatusBadRequest},
		{mode: "inconsistent", page: 1, wantStatus: http.StatusOK, total: 12799, firstMember: "Large Inventory 00100", continuation: "fixture-page-2"},
		{mode: "repeat-token", page: 1, wantStatus: http.StatusOK, total: 12800, firstMember: "Large Inventory 00100", continuation: "fixture-page-1"},
		{mode: "malformed", page: 1, wantStatus: http.StatusOK},
		{mode: "throttle", wantStatus: http.StatusTooManyRequests, retryAfter: "2"},
		{mode: "retry-beyond-run", wantStatus: http.StatusTooManyRequests, retryAfter: "3600"},
		{mode: "revise", page: 8, wantStatus: http.StatusServiceUnavailable, retryAfter: "15"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			registry := largeRegistryFixture{mode: tc.mode}
			path := "/large-registry/agents?pageSize=100"
			if tc.page != 0 {
				path += fmt.Sprintf("&pageToken=fixture-page-%d", tc.page)
			}
			response := httptest.NewRecorder()
			registry.list(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
			if response.Code != tc.wantStatus || response.Header().Get("Retry-After") != tc.retryAfter ||
				!reflect.DeepEqual(registry.requests, []int{tc.page}) {
				t.Fatalf("fault response %d, retry %q, requests %v", response.Code, response.Header().Get("Retry-After"), registry.requests)
			}
			if tc.wantStatus != http.StatusOK {
				return
			}
			var page struct {
				Items []struct {
					Name string `json:"displayName"`
				} `json:"items"`
				Total     int    `json:"total"`
				PageToken string `json:"pageToken"`
			}
			err := json.Unmarshal(response.Body.Bytes(), &page)
			if err != nil || page.Total != tc.total || page.PageToken != tc.continuation ||
				tc.total == 0 && page.Items != nil ||
				tc.total > 0 && (len(page.Items) != min(100, tc.total) || page.Items[0].Name != tc.firstMember) {
				t.Fatalf("fault page total %d, entries %d, cursor %q, decode %v", page.Total, len(page.Items), page.PageToken, err)
			}
		})
	}
}

func TestLargeRegistryFixtureRejectsInvalidControlAndListInputs(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	registerLargeRegistry(mux)
	for _, tc := range []struct {
		method, path, body string
	}{
		{method: http.MethodPost, path: "/control", body: `{"mode":`},
		{method: http.MethodPost, path: "/control", body: `{"mode":"unknown"}`},
		{method: http.MethodGet, path: "/agents?pageSize=100&pageSize=1"},
		{method: http.MethodGet, path: "/agents?pageSize=100&unknown=true"},
		{method: http.MethodGet, path: "/agents?pageSize=100&pageToken=fixture-page-128"},
		{method: http.MethodGet, path: "/agents?pageSize=22"},
	} {
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), tc.method, "/large-registry"+tc.path, strings.NewReader(tc.body)))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("fixture accepted invalid %s %s: %d", tc.method, tc.path, response.Code)
		}
	}
	checkLargeRegistryState(t, mux, nil, 4)
	for _, tc := range []struct {
		method, path, fragment string
	}{
		{method: http.MethodGet, path: "/manifest.json", fragment: `"type":"application/ai-registry+json"`},
		{method: http.MethodPost, path: "/search", fragment: `"results":[]`},
	} {
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), tc.method, "/large-registry"+tc.path, nil))
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), tc.fragment) {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, response.Code, response.Body)
		}
	}
	checkLargeRegistryState(t, mux, nil, 6)
}

func TestLargeRegistryFixtureExposesForbiddenSecondaryCalls(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"redirect", "context-required", "oversize"} {
		t.Run(mode, func(t *testing.T) {
			mux := http.NewServeMux()
			registerLargeRegistry(mux)
			call := func(method, path, body string) *httptest.ResponseRecorder {
				t.Helper()
				response := httptest.NewRecorder()
				mux.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), method, "/large-registry/"+path, strings.NewReader(body)))
				return response
			}
			if response := call(http.MethodPost, "control", fmt.Sprintf(`{"mode":%q}`, mode)); response.Code != http.StatusOK {
				t.Fatalf("select failure mode: %d %s", response.Code, response.Body)
			}
			response := call(http.MethodGet, "agents?pageSize=100", "")
			switch mode {
			case "redirect":
				if response.Code != http.StatusTemporaryRedirect || response.Header().Get("Location") != "/large-registry/unexpected" {
					t.Fatalf("redirect failure control: %d %v", response.Code, response.Header())
				}
			case "context-required":
				var page struct {
					Items []struct {
						Context string `json:"@context"`
					} `json:"items"`
				}
				err := json.Unmarshal(response.Body.Bytes(), &page)
				if err != nil || response.Code != http.StatusOK || len(page.Items) != 1 || page.Items[0].Context != fixtureOrigin+"/large-registry/unexpected" {
					t.Fatalf("remote context failure control: %d, %+v, %v", response.Code, page, err)
				}
			case "oversize":
				if response.Code != http.StatusOK || response.Body.Len() <= 512<<10 {
					t.Fatalf("oversize response fits the Catalog budget: %d, %d bytes", response.Code, response.Body.Len())
				}
			}
			if mode == "oversize" {
				return
			}
			if response := call(http.MethodGet, "unexpected", ""); response.Code != http.StatusBadRequest {
				t.Fatalf("forbidden secondary call: %d %s", response.Code, response.Body)
			}
			checkLargeRegistryState(t, mux, []int{0, -1}, 2)
		})
	}
}
