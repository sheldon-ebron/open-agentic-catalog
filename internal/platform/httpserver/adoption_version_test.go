package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/test/identityfixture"
)

// No listener or idempotency store: check the outer admission which must run
// even when an inner cache could otherwise disclose a completed response.
func TestVersionAdoptionOuterAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, method, path                  string
		enabled, enforce, sourceScope, pass bool
	}{
		{"default off append", "POST", "/api/v1/resources/00000000-0000-7000-8000-000000000001/versions:adopt", false, false, false, false},
		{"default off lookup", "GET", "/api/v1/observations/00000000-0000-7000-8000-000000000001/adoption-target", false, false, false, false},
		{"default off HEAD lookup", "HEAD", "/api/v1/observations/00000000-0000-7000-8000-000000000001/adoption-target", false, false, false, false},
		{"enabled development", "POST", "/api/v1/resources/00000000-0000-7000-8000-000000000001/versions:adopt", true, false, false, true},
		{"missing source ceiling", "POST", "/api/v1/resources/00000000-0000-7000-8000-000000000001/versions:adopt", true, true, false, false},
		{"missing HEAD source ceiling", "HEAD", "/api/v1/observations/00000000-0000-7000-8000-000000000001/adoption-target", true, true, false, false},
		{"HEAD source ceiling", "HEAD", "/api/v1/observations/00000000-0000-7000-8000-000000000001/adoption-target", true, true, true, true},
		{"source ceiling", "POST", "/api/v1/resources/00000000-0000-7000-8000-000000000001/versions:adopt", true, true, true, true},
		{"ordinary version unaffected", "POST", "/api/v1/resources/00000000-0000-7000-8000-000000000001/versions", false, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := new(federation.Manager)
			if err := federation.WithVersionAdoption(tc.enabled)(manager); err != nil {
				t.Fatal(err)
			}
			s := Server{federation: manager, enforceOAuthScopes: tc.enforce}
			actor := identity.Actor{Claims: map[string]string{}}
			if tc.sourceScope {
				actor.Claims["scope:sources.read"] = "true"
			}
			request := httptest.NewRequestWithContext(identity.WithActor(t.Context(), actor), tc.method, tc.path, nil)
			response := httptest.NewRecorder()
			called := false
			s.versionAdoptionAdmission(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })).ServeHTTP(response, request)
			if called != tc.pass || (!tc.pass && response.Code != 403) {
				t.Fatal("outer admission", called, response.Code)
			}
		})
	}
}

// A syntactically valid request can reach the proof lookup. Neither request
// validation nor the read-only target lookup may create a local Version.
type adoptionProofReader struct {
	federation.ObservationAdopter
	proof func(string, string) (catalog.AdoptionProvenance, error)
}

func (a adoptionProofReader) AdoptionVersionProof(_ context.Context, resource, revision string) (catalog.Resource, catalog.ResourceVersion, catalog.AdoptionProvenance, error) {
	proof, err := a.proof(resource, revision)
	return catalog.Resource{}, catalog.ResourceVersion{}, proof, err
}

func (adoptionProofReader) AdoptExternalVersion(context.Context, catalog.ExternalVersionAdoptionInput) (catalog.ExternalVersionAdoption, error) {
	panic("unexpected Version adoption")
}

func versionAdoptionServer(t *testing.T, store federation.Store, reader adoptionProofReader) *Server {
	t.Helper()
	s := federationProjectionServer(t, store, nil)
	if err := federation.WithObservationAdopter(reader)(s.federation); err != nil {
		t.Fatal(err)
	}
	if err := federation.WithVersionAdoption(true)(s.federation); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestVersionAdoptionRequestValidation(t *testing.T) {
	const prior = "00000000-0000-7000-8000-000000000033"
	digest := "sha256:" + strings.Repeat("a", 64)
	location := "/items/" + strings.Repeat("1", 1024-len("/items/"))
	valid := `{"observationId":"` + projectionItem + `","snapshotId":"` + projectionNext + `","priorVersionRevisionId":"` + prior +
		`","retrievalDigest":"` + digest + `","entryLocation":"/entries/0"}`
	for _, tc := range []struct {
		name, body string
		wantLookup bool
	}{
		{"first entry", valid, true},
		{"maximum location", strings.Replace(valid, "/entries/0", location, 1), true},
		{"truncated JSON", strings.TrimSuffix(valid, "}"), false},
		{"observation reference", strings.Replace(valid, projectionItem, "bad", 1), false},
		{"snapshot reference", strings.Replace(valid, projectionNext, "bad", 1), false},
		{"prior revision reference", strings.Replace(valid, prior, "bad", 1), false},
		{"short digest", strings.Replace(valid, digest, digest[:len(digest)-1], 1), false},
		{"uppercase hexadecimal", strings.Replace(valid, digest, "sha256:"+strings.Repeat("A", 64), 1), false},
		{"unknown collection", strings.Replace(valid, "/entries/0", "/results/0", 1), false},
		{"leading zero", strings.Replace(valid, "/entries/0", "/items/01", 1), false},
		{"location over limit", strings.Replace(valid, "/entries/0", location+"1", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookups := 0
			reader := adoptionProofReader{proof: func(resource, revision string) (catalog.AdoptionProvenance, error) {
				lookups++
				if resource != projectionResource || revision != prior {
					t.Fatalf("wrong prior adoption lookup %q %q", resource, revision)
				}
				return catalog.AdoptionProvenance{}, catalog.E(catalog.CodeNotFound, "prior adoption was not found")
			}}
			s := versionAdoptionServer(t, federationProjectionStore{}, reader)
			s.maxBodyBytes = 2048 // Even the longest location must reach field validation.
			if int64(len(tc.body)) > s.maxBodyBytes {
				t.Fatal("fixture exceeds the request body budget")
			}
			ctx := identityfixture.WithActor(t.Context(), projectionActor(identity.RoleTenantAdmin))
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/resources/"+projectionResource+"/versions:adopt", strings.NewReader(tc.body))
			r.SetPathValue("resourceId", projectionResource)
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.handleVersionAdoption(w, r)
			want := 0
			if tc.wantLookup {
				want = 1
				requireProjectionProblem(t, w, http.StatusNotFound, catalog.CodeNotFound)
			} else {
				requireProjectionProblem(t, w, http.StatusBadRequest, catalog.CodeInvalidArgument)
			}
			if location := w.Result().Header.Get("Location"); lookups != want || location != "" {
				t.Fatalf("proof lookups=%d want %d, Location=%q", lookups, want, location)
			}
		})
	}
}

type adoptionTargetStore struct {
	federation.Store
	selected, prior federation.Observation
	target          catalog.AdoptionTarget
}

func (s adoptionTargetStore) GetObservationMetadata(_ context.Context, tenant, key string) (federation.Observation, error) {
	for _, o := range []federation.Observation{s.selected, s.prior} {
		if tenant == o.TenantID && key == o.ID {
			return o, nil
		}
	}
	return federation.Observation{}, catalog.E(catalog.CodeNotFound, "observation not found")
}

func (s adoptionTargetStore) FindVersionAdoptionTarget(_ context.Context, tenant, source, identifier string, kind catalog.Kind, version string) (catalog.AdoptionTarget, error) {
	o := s.selected
	if tenant != o.TenantID || source != o.SourceID || identifier != o.Identifier || kind != o.Kind || version != o.Version {
		return catalog.AdoptionTarget{}, catalog.E(catalog.CodeNotFound, "adoption target not found")
	}
	return s.target, nil
}

func TestVersionAdoptionTargetProjectsOnlyReferences(t *testing.T) {
	const resource = "00000000-0000-7000-8000-000000000031"
	const namespace = "00000000-0000-7000-8000-000000000032"
	const revision = "00000000-0000-7000-8000-000000000033"
	for _, tc := range []struct {
		name                string
		versioned, editable bool
	}{
		{"same source destination", true, true},
		{"unversioned selection", false, true},
		{"edit authority lost", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := federationFixtureObservation(t, tc.versioned)
			o.RawEntry, o.NormalizedEntry = nil, nil
			store := adoptionTargetStore{
				selected: o,
				prior: federation.Observation{
					ID: "00000000-0000-7000-8000-000000000034", TenantID: o.TenantID, SourceID: o.SourceID, Identifier: o.Identifier, Kind: o.Kind,
					VersionPresent: true, Version: "0.9-RC", Freshness: federation.FreshWithdrawn,
				},
				target: catalog.AdoptionTarget{ResourceID: resource, NamespaceID: namespace, PriorVersionRevisionID: revision, Version: "0.9-RC"},
			}
			lookups := 0
			reader := adoptionProofReader{proof: func(id, prior string) (catalog.AdoptionProvenance, error) {
				lookups++
				if !tc.versioned || id != resource || prior != revision {
					t.Fatalf("unexpected prior adoption lookup %q %q", id, prior)
				}
				if !tc.editable {
					return catalog.AdoptionProvenance{}, catalog.E(catalog.CodeForbidden, "edit permission is required")
				}
				return catalog.AdoptionProvenance{ObservationID: store.prior.ID, SourceID: o.SourceID}, nil
			}}
			s := versionAdoptionServer(t, store, reader)
			ctx := identityfixture.WithActor(t.Context(), projectionActor(identity.RoleTenantAdmin))
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/observations/"+o.ID+"/adoption-target", nil)
			r.SetPathValue("observationId", o.ID)
			w := httptest.NewRecorder()
			s.handleVersionAdoptionTarget(w, r)
			if !tc.versioned {
				requireProjectionProblem(t, w, http.StatusPreconditionFailed, catalog.CodePreconditionFailed)
				return
			}
			if lookups != 1 {
				t.Fatalf("prior adoption proof lookups=%d want 1", lookups)
			}
			if !tc.editable {
				requireProjectionProblem(t, w, http.StatusForbidden, catalog.CodeForbidden)
				if strings.Contains(w.Body.String(), resource) || strings.Contains(w.Body.String(), revision) {
					t.Fatal("prior adoption disclosed after loss of edit authority")
				}
				return
			}
			requireFederationJSON(t, w, http.StatusOK, map[string]string{
				"resourceId": resource, "namespaceId": namespace, "priorVersionRevisionId": revision,
				"version": "0.9-RC", "upstreamVersion": "1.0.0",
			})
		})
	}
}

type upstreamPageStore struct {
	federation.Store
	selectPage func(string, federation.UpstreamChangesQuery) ([]federation.UpstreamChange, error)
}

func (s upstreamPageStore) ListUpstreamChanges(_ context.Context, tenant string, query federation.UpstreamChangesQuery) ([]federation.UpstreamChange, error) {
	return s.selectPage(tenant, query)
}

func TestUpstreamChangesHandlerBindsExactFiltersAndPosition(t *testing.T) {
	const source = "00000000-0000-7000-8000-0000000000af"
	const path = "/api/v1/upstream-changes"
	query := federation.UpstreamChangesQuery{Check: "entry_comparison", SourceID: source, NamespaceID: projectionResource, Limit: 1}
	var calls int
	store := upstreamPageStore{selectPage: func(tenant string, q federation.UpstreamChangesQuery) ([]federation.UpstreamChange, error) {
		calls++
		if tenant != projectionTenant || q != query {
			t.Fatalf("selection = %s %+v, want %s %+v", tenant, q, projectionTenant, query)
		}
		if q.AfterID != "" {
			return []federation.UpstreamChange{}, nil
		}
		return []federation.UpstreamChange{
			{Occurrence: federation.ObservationOccurrence{ObservationID: projectionItem}},
			{Occurrence: federation.ObservationOccurrence{ObservationID: projectionNext}},
		}, nil
	}}
	s := federationProjectionServer(t, store, nil)
	if err := federation.WithObservationAdopter(projectionCatalog(t, nil, nil))(s.federation); err != nil {
		t.Fatal(err)
	}
	if err := federation.WithVersionAdoption(true)(s.federation); err != nil {
		t.Fatal(err)
	}
	ctx := identityfixture.WithActor(t.Context(), projectionActor(identity.RoleTenantAdmin))
	get := func(queryString string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		s.handleUpstreamChanges(w, httptest.NewRequestWithContext(ctx, "GET", path+"?"+queryString, nil))
		return w
	}
	base := "limit=1&check=entry_comparison&namespaceId=" + projectionResource + "&sourceId="
	w := get(base + strings.ToUpper(source))
	var first cursorPage[federation.UpstreamChange]
	if err := json.Unmarshal(w.Body.Bytes(), &first); err != nil || w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || len(first.Items) != 1 || first.Items[0].Occurrence.ObservationID != projectionItem || first.NextCursor == "" {
		t.Fatal("first page", w.Code, first, err)
	}
	query.AfterID = projectionItem
	w = get(base + source + "&cursor=" + url.QueryEscape(first.NextCursor))
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"items":[]}` {
		t.Fatal("last page", w.Code, w.Body.String())
	}
	p, err := s.parseAdminPage(httptest.NewRequestWithContext(ctx, "GET", path, nil), "upstream-changes", "", "observation-id", map[string]string{"check": "all", "sourceId": "", "namespaceId": "", "observationId": ""})
	if err != nil {
		t.Fatal(err)
	}
	for _, position := range [][]string{{"not-a-uuid"}, {projectionItem, projectionNext}} {
		token, err := s.encodeAdminCursor(p, position)
		if err != nil {
			t.Fatal(err)
		}
		requireProjectionProblem(t, get("cursor="+url.QueryEscape(token)), 400, catalog.CodeInvalidArgument)
	}
	for _, invalid := range []string{"check=", "sourceId=bad", "namespaceId=", "observationId=bad", "cursor=bad"} {
		requireProjectionProblem(t, get(invalid), 400, catalog.CodeInvalidArgument)
	}
	s.enforceOAuthScopes = true
	requireProjectionProblem(t, get(""), 403, catalog.CodeForbidden)
	if err := federation.WithVersionAdoption(false)(s.federation); err != nil {
		t.Fatal(err)
	}
	s.enforceOAuthScopes = false
	requireProjectionProblem(t, get(""), 403, catalog.CodeForbidden)
	if calls != 2 {
		t.Fatalf("rejected requests reached inventory: %d selections", calls)
	}
}
