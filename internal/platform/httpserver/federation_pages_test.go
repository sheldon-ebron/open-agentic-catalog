package httpserver

import (
	"context"
	"encoding/json"
	"github.com/open-agentic-catalog/open-agentic-catalog/test/identityfixture"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/tenantsettings"
)

func TestFederationPageProjection(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"sources", "snapshots", "observations-current", "observations-all", "occurrences", "search"} {
		for _, outcome := range []string{"pages", "empty", "unavailable"} {
			t.Run(kind+"/"+outcome, func(t *testing.T) {
				actor := projectionActor(identity.RoleSourceAdmin)
				ctx := identityfixture.WithActor(t.Context(), actor)
				reads, parents := 0, 0
				checkBinding := func(c context.Context, tenant string) {
					if !sameProjectionContext(c, ctx) || tenant != actor.TenantID {
						t.Fatal("federation page lost context or tenant")
					}
				}
				check := func(c context.Context, tenant string, got, want any) error {
					checkBinding(c, tenant)
					reads++
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("repository page=%+v want=%+v", got, want)
					}
					if outcome == "unavailable" {
						return catalog.E(catalog.CodeDependencyUnavailable, "private-fixture-store")
					}
					return nil
				}
				source := federationFixtureSource()
				snapshot := federationFixtureSnapshot(t)
				observation := federationFixtureObservation(t, true)
				occurrence := federationFixtureOccurrence(t)
				repo := federationProjectionStore{
					getSource: func(c context.Context, tenant, key string) (federation.Source, error) {
						checkBinding(c, tenant)
						parents++
						if key != source.ID {
							t.Fatal("source parent")
						}
						return source, nil
					},
					getObservationMetadata: func(c context.Context, tenant, key string) (federation.Observation, error) {
						checkBinding(c, tenant)
						parents++
						if key != observation.ID {
							t.Fatal("observation parent")
						}
						return observation, nil
					},
				}
				var first, second any
				query := url.Values{"limit": {"1"}}
				switch kind {
				case "sources":
					next := source
					next.ID = projectionNext
					next.DisplayName = "Next source"
					first, second = source, next
					repo.sources = func(c context.Context, tenant string, p federation.SourceListRequest) ([]federation.Source, error) {
						want := federation.SourceListRequest{Limit: 2}
						if reads > 0 {
							want.AfterDisplayName = source.DisplayName
							want.AfterID = source.ID
						}
						if err := check(c, tenant, p, want); err != nil {
							return nil, err
						}
						if outcome == "empty" {
							return []federation.Source{}, nil
						}
						if reads == 1 {
							return []federation.Source{source, next}, nil
						}
						return []federation.Source{next}, nil
					}
				case "snapshots":
					next := snapshot
					next.ID = projectionNext
					next.StartedAt = projectionTime.Add(-time.Minute)
					first, second = snapshot, next
					repo.snapshots = func(c context.Context, tenant string, p federation.SnapshotListRequest) ([]federation.Snapshot, error) {
						want := federation.SnapshotListRequest{SourceID: source.ID, Limit: 2}
						if reads > 0 {
							want.AfterStartedAt = &snapshot.StartedAt
							want.AfterID = snapshot.ID
						}
						if err := check(c, tenant, p, want); err != nil {
							return nil, err
						}
						if outcome == "empty" {
							return []federation.Snapshot{}, nil
						}
						if reads == 1 {
							return []federation.Snapshot{snapshot, next}, nil
						}
						return []federation.Snapshot{next}, nil
					}
				case "observations-current", "observations-all":
					query.Set("sourceId", source.ID)
					if kind == "observations-all" {
						query.Set("freshness", "all")
					}
					next := federationFixtureObservation(t, false)
					next.ID = projectionNext
					first, second = observation, next
					repo.observations = func(c context.Context, tenant string, p federation.ObservationListRequest) ([]federation.Observation, error) {
						want := federation.ObservationListRequest{SourceID: source.ID, CurrentOnly: kind == "observations-current", Limit: 2}
						if reads > 0 {
							want.AfterIdentifier = observation.Identifier
							want.AfterVersion = observation.Version
							want.AfterVersionPresent = true
							want.AfterID = observation.ID
						}
						if err := check(c, tenant, p, want); err != nil {
							return nil, err
						}
						if outcome == "empty" {
							return []federation.Observation{}, nil
						}
						if reads == 1 {
							return []federation.Observation{observation, next}, nil
						}
						return []federation.Observation{next}, nil
					}
				case "occurrences":
					next := occurrence
					next.SnapshotID = projectionResource
					next.ObservedAt = projectionTime.Add(-time.Minute)
					first, second = occurrence, next
					repo.occurrences = func(c context.Context, tenant string, p federation.OccurrenceListRequest) ([]federation.ObservationOccurrence, error) {
						want := federation.OccurrenceListRequest{ObservationID: observation.ID, Limit: 2}
						if reads > 0 {
							want.AfterObservedAt = &occurrence.ObservedAt
							want.AfterSnapshotID = occurrence.SnapshotID
							want.AfterRetrievalDigest = occurrence.RetrievalDigest
							want.AfterEntryLocation = occurrence.EntryLocation
						}
						if err := check(c, tenant, p, want); err != nil {
							return nil, err
						}
						if outcome == "empty" {
							return []federation.ObservationOccurrence{}, nil
						}
						if reads == 1 {
							return []federation.ObservationOccurrence{occurrence, next}, nil
						}
						return []federation.ObservationOccurrence{next}, nil
					}
				case "search":
					result := federation.SearchResult{Observation: observation, Score: 90}
					next := result
					next.Observation.ID = projectionNext
					next.Score = 80
					first, second = result, next
					repo.search = func(c context.Context, tenant string, p federation.ObservationSearchRequest) ([]federation.SearchResult, error) {
						want := federation.ObservationSearchRequest{Query: federation.SearchQuery{Text: "fixture agent", Kinds: []catalog.Kind{catalog.KindAgent}, Tags: []string{"fixture"}}, Limit: 2}
						if reads > 0 {
							want.AfterScore = result.Score
							want.AfterIdentifier = observation.Identifier
							want.AfterID = observation.ID
						}
						if err := check(c, tenant, p, want); err != nil {
							return nil, err
						}
						if outcome == "empty" {
							return []federation.SearchResult{}, nil
						}
						if reads == 1 {
							return []federation.SearchResult{result, next}, nil
						}
						return []federation.SearchResult{next}, nil
					}
				}
				s := federationProjectionServer(t, repo, nil)
				handler := s.handleSourcesList
				switch kind {
				case "snapshots":
					handler = s.handleSourceSnapshots
				case "observations-current", "observations-all":
					handler = s.handleObservations
				case "occurrences":
					handler = s.handleObservationOccurrences
				case "search":
					handler = s.handleObservationSearch
				}
				token := ""
				invoke := func() *httptest.ResponseRecorder {
					r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/federation?"+query.Encode(), nil)
					r.SetPathValue("sourceId", source.ID)
					r.SetPathValue("observationId", observation.ID)
					if kind == "search" {
						body := map[string]any{"text": "fixture agent", "kinds": []string{"agent"}, "tags": []string{"fixture"}, "limit": 1}
						if token != "" {
							body["cursor"] = token
						}
						raw, err := json.Marshal(body)
						if err != nil {
							t.Fatal(err)
						}
						r = httptest.NewRequestWithContext(ctx, http.MethodPost, "/search", strings.NewReader(string(raw)))
						r.Header.Set("Content-Type", "application/json")
					}
					w := httptest.NewRecorder()
					handler(w, r)
					return w
				}
				w := invoke()
				if outcome == "unavailable" {
					requireProjectionProblem(t, w, 503, catalog.CodeDependencyUnavailable)
					return
				}
				var page cursorPage[json.RawMessage]
				if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
					t.Fatal(err)
				}
				if outcome == "empty" {
					requireFederationJSON(t, w, 200, cursorPage[any]{Items: []any{}})
					return
				}
				if page.NextCursor == "" {
					t.Fatalf("missing continuation: %s", w.Body)
				}
				requireFederationJSON(t, w, 200, cursorPage[any]{Items: []any{first}, NextCursor: page.NextCursor})
				token = page.NextCursor
				query.Set("cursor", token)
				w = invoke()
				requireFederationJSON(t, w, 200, cursorPage[any]{Items: []any{second}})
				wantParents := 2
				if kind == "sources" || kind == "search" {
					wantParents = 0
				}
				if reads != 2 || parents != wantParents {
					t.Fatalf("reads=%d parents=%d", reads, parents)
				}
			})
		}
	}
}

// TestSourceDirectoryIntervalPolicy checks the cost and failure boundary for a
// mixed directory page. All inherited rows must see the same policy decision.
func TestSourceDirectoryIntervalPolicy(t *testing.T) {
	ctx := identityfixture.WithActor(t.Context(), projectionActor(identity.RoleSourceAdmin))
	pinned := federationFixtureSource()
	pinned.SyncInterval = catalog.SourceSyncInterval(time.Hour)
	inherited := federationFixtureSource()
	inherited.ID, inherited.DisplayName = projectionNext, "Next source"
	sourceReads := 0
	s := federationProjectionServer(t, federationProjectionStore{
		sources: func(context.Context, string, federation.SourceListRequest) ([]federation.Source, error) {
			sourceReads++
			return []federation.Source{pinned, inherited}, nil
		},
	}, nil)
	request := func(selector string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/federation/sources?includeSyncInterval="+selector, nil)
		w := httptest.NewRecorder()
		s.handleSourcesList(w, r)
		return w
	}
	requireProjectionProblem(t, request("sometimes"), http.StatusBadRequest, catalog.CodeInvalidArgument)
	if sourceReads != 0 {
		t.Fatal("invalid selector read the source directory")
	}
	requireProjectionProblem(t, request("true"), http.StatusServiceUnavailable, catalog.CodeDependencyUnavailable)
	policy := &settingsHandlerStore{}
	var err error
	s.tenantSettings, err = tenantsettings.New(policy, 15*time.Minute, 5, clock.NewFake(projectionTime), id.Generator{})
	if err != nil {
		t.Fatal(err)
	}
	page := func(selector string) []map[string]any {
		t.Helper()
		w := request(selector)
		var rows cursorPage[map[string]any]
		if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil || w.Code != http.StatusOK || len(rows.Items) != 2 || rows.Items[0]["id"] != pinned.ID || rows.Items[1]["id"] != inherited.ID {
			t.Fatalf("source directory: status %d, body %s, error %v", w.Code, w.Body, err)
		}
		return rows.Items
	}
	rows := page("true")
	if _, saved := rows[1]["syncInterval"]; saved || rows[1]["effectiveSyncInterval"] != "15m0s" || rows[0]["syncInterval"] != "1h0m0s" || rows[0]["effectiveSyncInterval"] != "1h0m0s" || policy.reads != 1 {
		t.Fatalf("expanded page: %v, %d policy reads", rows, policy.reads)
	}
	policy.readErr = catalog.E(catalog.CodeDependencyUnavailable, "private-fixture-policy")
	requireProjectionProblem(t, request("true"), http.StatusServiceUnavailable, catalog.CodeDependencyUnavailable)
	for _, row := range page("false") {
		_, hasSaved := row["syncInterval"]
		_, hasEffective := row["effectiveSyncInterval"]
		if hasSaved || hasEffective || policy.reads != 2 {
			t.Fatalf("legacy page during policy outage: %v, %d policy reads", row, policy.reads)
		}
	}
}

func TestSourceDetailIntervalPolicyOutage(t *testing.T) {
	source := federationFixtureSource()
	source.SyncInterval = catalog.SourceSyncInterval(time.Hour)
	sourceReads := 0
	s := federationProjectionServer(t, federationProjectionStore{
		getSource: func(_ context.Context, tenant, id string) (federation.Source, error) {
			sourceReads++
			if tenant != source.TenantID || id != source.ID {
				t.Fatalf("unexpected source lookup: %q, %q", tenant, id)
			}
			return source, nil
		},
	}, nil)
	policy := &settingsHandlerStore{readErr: catalog.E(catalog.CodeDependencyUnavailable, "private-fixture-policy")}
	var err error
	s.tenantSettings, err = tenantsettings.New(policy, 15*time.Minute, 5, clock.NewFake(projectionTime), id.Generator{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := identityfixture.WithActor(t.Context(), projectionActor(identity.RoleSourceAdmin))
	get := func(query string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/federation/sources/"+source.ID+query, nil)
		r.SetPathValue("sourceId", source.ID)
		w := httptest.NewRecorder()
		s.handleSourceGet(w, r)
		return w
	}
	requireProjectionProblem(t, get("?includeSyncInterval="), http.StatusBadRequest, catalog.CodeInvalidArgument)
	if sourceReads != 0 || policy.reads != 0 {
		t.Fatal("invalid selector reached a store")
	}
	w := get("?includeSyncInterval=true")
	requireProjectionProblem(t, w, http.StatusServiceUnavailable, catalog.CodeDependencyUnavailable)
	if w.Header().Get("ETag") != "" || strings.Contains(w.Body.String(), source.DisplayName) || strings.Contains(w.Body.String(), `"syncInterval"`) || strings.Contains(w.Body.String(), `"effectiveSyncInterval"`) {
		t.Fatalf("policy failure disclosed a partial source: %s, %v", w.Body, w.Header())
	}
	legacy := source
	legacy.SyncInterval = 0
	w = get("")
	requireFederationJSON(t, w, http.StatusOK, legacy)
	if policy.reads != 1 || w.Header().Get("ETag") != `"rev-3"` {
		t.Fatalf("legacy read during outage: settings reads=%d ETag=%q", policy.reads, w.Header().Get("ETag"))
	}
}
