//go:build functional

package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
)

type observationDisplayItem struct {
	Display *map[string]json.RawMessage `json:"display"`
}

func decodeObservationDisplays(t *testing.T, page rawAdministrationPage, search bool) []*map[string]json.RawMessage {
	t.Helper()
	displays := make([]*map[string]json.RawMessage, len(page.Items))
	for index, raw := range page.Items {
		var item observationDisplayItem
		if search {
			var result struct {
				Observation observationDisplayItem `json:"observation"`
			}
			if err := json.Unmarshal(raw, &result); err != nil {
				t.Fatal(err)
			}
			item = result.Observation
		} else if err := json.Unmarshal(raw, &item); err != nil {
			t.Fatal(err)
		}
		displays[index] = item.Display
	}
	return displays
}

// requireObservationDisplayAudits reads the tenant audit API and requires one
// record per page that selected fields, as "fields/count", without any of the
// display values those pages returned.
func requireObservationDisplayAudits(t *testing.T, fixture administrationPaginationFixture, want ...string) {
	t.Helper()
	page := invokeAdministrationHandler(t, fixture.actor, fixture.server.handleAuditEvents, http.MethodGet, "/api/v1/audit-events?action=evidence.observation_display.read&limit=100", nil, nil)
	got := make([]string, len(page.Items))
	for index, raw := range page.Items {
		var event struct {
			TargetType string `json:"targetType"`
			TargetID   string `json:"targetId"`
			Details    struct {
				Facts struct {
					Fields           []string `json:"fields"`
					ObservationCount int      `json:"observationCount"`
				} `json:"facts"`
			} `json:"details"`
		}
		if err := json.Unmarshal(raw, &event); err != nil {
			t.Fatal(err)
		}
		if event.TargetType != "observation_page" || event.TargetID != fixture.actor.TenantID || strings.Contains(string(raw), "Agent") || strings.Contains(string(raw), "Pagination test") {
			t.Fatalf("observation-display audit = %s", raw)
		}
		got[index] = strings.Join(event.Details.Facts.Fields, ",") + "/" + strconv.Itoa(event.Details.Facts.ObservationCount)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("observation-display audits = %v, want %v", got, want)
	}
}

func TestObservationListSelectsDisplayFieldsAndBindsThemIntoTheCursor(t *testing.T) {
	fixture := newAdministrationPaginationFixture(t)
	base := "/api/v1/observations?sourceId=" + fixture.sourceID + "&freshness=current&limit=1"
	withFields := func(target, fields string) string { return addAdministrationQuery(t, target, "fields", fields) }

	plain := invokeAdministrationHandler(t, fixture.actor, fixture.server.handleObservations, http.MethodGet, base, nil, nil)
	for _, display := range decodeObservationDisplays(t, plain, false) {
		if display != nil {
			t.Fatalf("unselected observation carries display: %v", *display)
		}
	}

	first := invokeAdministrationHandler(t, fixture.actor, fixture.server.handleObservations, http.MethodGet, withFields(base, "description,displayName"), nil, nil)
	displays := decodeObservationDisplays(t, first, false)
	if len(displays) != 1 || displays[0] == nil || string((*displays[0])["displayName"]) != `"Alpha Agent"` || string((*displays[0])["description"]) != `"Pagination test"` || len(*displays[0]) != 2 || first.NextCursor == "" {
		t.Fatalf("selected first page = %#v", first)
	}
	// The cursor binds the canonical set, so another order resumes it.
	resumed := invokeAdministrationHandler(t, fixture.actor, fixture.server.handleObservations, http.MethodGet, addAdministrationQuery(t, withFields(base, "displayName,description"), "cursor", first.NextCursor), nil, nil)
	if displays := decodeObservationDisplays(t, resumed, false); len(displays) != 1 || displays[0] == nil || string((*displays[0])["displayName"]) != `"Beta Agent"` {
		t.Fatalf("resumed page = %#v", resumed)
	}
	// A selected entry field without a usable value leaves an empty display.
	empty := invokeAdministrationHandler(t, fixture.actor, fixture.server.handleObservations, http.MethodGet, withFields(base, "url,capabilities"), nil, nil)
	if displays := decodeObservationDisplays(t, empty, false); len(displays) != 1 || displays[0] == nil || len(*displays[0]) != 0 {
		t.Fatalf("empty display page = %#v", empty)
	}
	// Import fields: tags from the entry, queries from the search projection;
	// the entry has no updatedAt or metadata, so those selected fields are absent.
	imported := invokeAdministrationHandler(t, fixture.actor, fixture.server.handleObservations, http.MethodGet, withFields(base, "updatedAt,representativeQueries,tags,transport,endpoint"), nil, nil)
	if displays := decodeObservationDisplays(t, imported, false); len(displays) != 1 || displays[0] == nil || len(*displays[0]) != 2 || string((*displays[0])["tags"]) != `["pagination"]` || string((*displays[0])["representativeQueries"]) != `["Find agent"]` {
		t.Fatalf("import display page = %#v", imported)
	}

	for name, target := range map[string]string{
		"changed fields":          addAdministrationQuery(t, withFields(base, "displayName"), "cursor", first.NextCursor),
		"fields dropped":          addAdministrationQuery(t, base, "cursor", first.NextCursor),
		"fields added":            addAdministrationQuery(t, withFields(base, "displayName,description"), "cursor", plain.NextCursor),
		"unknown field":           withFields(base, "displayName,trustManifest"),
		"wrong case":              withFields(base, "DisplayName"),
		"empty value":             withFields(base, ""),
		"empty element":           withFields(base, "displayName,"),
		"repeated field":          withFields(base, "url,url"),
		"repeated parameter":      base + "&fields=url&fields=description",
		"JSON array":              withFields(base, `["url"]`),
		"unrelated configuration": base + "&field=url",
	} {
		t.Run(name, func(t *testing.T) {
			requireAdministrationHandlerBadRequest(t, fixture.actor, fixture.server.handleObservations, http.MethodGet, target, nil, nil)
		})
	}
	// One record per selected page, in canonical field order; plain and
	// rejected pages leave none.
	requireObservationDisplayAudits(t, fixture, "displayName,description/1", "displayName,description/1", "url,capabilities/1", "endpoint,transport,tags,representativeQueries,updatedAt/1")
}

func TestObservationSearchSelectsDisplayFieldsAndBindsThemIntoTheCursor(t *testing.T) {
	fixture := newAdministrationPaginationFixture(t)
	search := func(body map[string]any) rawAdministrationPage {
		return invokeAdministrationHandler(t, fixture.actor, fixture.server.handleObservationSearch, http.MethodPost, "/api/v1/observations:search", body, nil)
	}
	first := search(map[string]any{"text": "agent", "limit": 1, "fields": []string{"displayName"}})
	displays := decodeObservationDisplays(t, first, true)
	if len(displays) != 1 || displays[0] == nil || len(*displays[0]) != 1 || first.NextCursor == "" {
		t.Fatalf("selected search page = %#v", first)
	}
	second := search(map[string]any{"text": "agent", "limit": 1, "fields": []string{"displayName"}, "cursor": first.NextCursor})
	if displays := decodeObservationDisplays(t, second, true); len(displays) != 1 || displays[0] == nil || second.NextCursor != "" {
		t.Fatalf("resumed search page = %#v", second)
	}
	plain := search(map[string]any{"text": "agent", "limit": 1})
	if displays := decodeObservationDisplays(t, plain, true); len(displays) != 1 || displays[0] != nil {
		t.Fatalf("unselected search page = %#v", plain)
	}
	for name, body := range map[string]map[string]any{
		"changed fields": {"text": "agent", "limit": 1, "fields": []string{"description"}, "cursor": first.NextCursor},
		"fields dropped": {"text": "agent", "limit": 1, "cursor": first.NextCursor},
		"fields added":   {"text": "agent", "limit": 1, "fields": []string{"displayName"}, "cursor": plain.NextCursor},
		"empty":          {"text": "agent", "fields": []string{}},
		"unknown":        {"text": "agent", "fields": []string{"rawEntry"}},
		"repeated":       {"text": "agent", "fields": []string{"url", "url"}},
		"not a list":     {"text": "agent", "fields": "url"},
	} {
		t.Run(name, func(t *testing.T) {
			requireAdministrationHandlerBadRequest(t, fixture.actor, fixture.server.handleObservationSearch, http.MethodPost, "/api/v1/observations:search", body, nil)
		})
	}
	requireObservationDisplayAudits(t, fixture, "displayName/1", "displayName/1")
}

// TestObservationRouteAcceptsTheFieldsParameter drives the registered route, so
// its query-parameter allow-list is exercised as well as the handler.
func TestObservationRouteAcceptsTheFieldsParameter(t *testing.T) {
	fixture := newAdministrationPaginationFixture(t)
	router := http.NewServeMux()
	fixture.server.routes(router)
	for target, want := range map[string]int{
		"/api/v1/observations?sourceId=" + fixture.sourceID + "&fields=displayName,url": http.StatusOK,
		"/api/v1/observations?sourceId=" + fixture.sourceID + "&fields=rawEntry":        http.StatusBadRequest,
		"/api/v1/observations?sourceId=" + fixture.sourceID + "&field=displayName":      http.StatusBadRequest,
	} {
		request := httptest.NewRequestWithContext(identity.WithActor(context.Background(), fixture.actor), http.MethodGet, target, nil)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != want {
			t.Fatalf("%s returned %d, want %d: %s", target, response.Code, want, response.Body.String())
		}
	}
}
