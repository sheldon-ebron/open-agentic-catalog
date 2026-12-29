package httpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
	"github.com/open-agentic-catalog/open-agentic-catalog/test/identityfixture"
)

type withdrawalPreviewReader struct {
	calls     int
	snapshots []catalog.ReleaseWithdrawalSnapshot
	err       error
}

func (*withdrawalPreviewReader) WithdrawPublicationDomain(context.Context, string, string, string, string, string) ([]string, error) {
	panic("preview attempted to withdraw a domain")
}

func (*withdrawalPreviewReader) WithdrawPublicationRelease(context.Context, string, string, string, string, string) ([]string, error) {
	panic("preview attempted to withdraw a release")
}

func (p *withdrawalPreviewReader) PreviewPublicationRelease(_ context.Context, tenant, release string) ([]catalog.ReleaseWithdrawalSnapshot, error) {
	p.calls++
	if tenant != projectionTenant || release != projectionItem {
		panic("preview selected another tenant or release")
	}
	return p.snapshots, p.err
}

func TestReleaseWithdrawalPreviewHandler(t *testing.T) {
	const path = "/api/v1/listing-releases/" + projectionItem + "/withdrawal-preview"
	get := func(t *testing.T, s *Server, query string) *httptest.ResponseRecorder {
		t.Helper()
		ctx := identityfixture.WithActor(t.Context(), projectionActor(identity.RoleTenantAdmin))
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, path+query, nil)
		r.SetPathValue("releaseId", projectionItem)
		w := httptest.NewRecorder()
		s.handleReleaseWithdrawalPreview(w, r)
		if headers := w.Result().Header; headers.Get("Cache-Control") != "no-store" {
			t.Fatalf("preview was cacheable: %v", headers)
		}
		return w
	}
	for _, tc := range []struct{ name, query string }{
		{"missing transition", ""},
		{"empty transition", "?transition="},
		{"duplicate transition", "?transition=retired&transition=retired"},
		{"deprecation", "?transition=deprecated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := controlReadRepository{read: func(_ context.Context, _, _, operation string) error {
				t.Fatalf("invalid transition reached %s lookup", operation)
				return nil
			}}
			w := get(t, projectionServer(projectionCatalog(t, repo, nil)), tc.query)
			requireProjectionProblem(t, w, http.StatusBadRequest, catalog.CodeInvalidArgument)
		})
	}
	snapshots := []catalog.ReleaseWithdrawalSnapshot{{
		SnapshotID: projectionNext, DocumentFamily: "catalog_bundle", Host: "discover.example", Audience: "anonymous", Generation: 7, ETag: `"generation-7"`,
	}}
	unavailable := catalog.E(catalog.CodeDependencyUnavailable, "private-fixture incomplete publication evidence")
	for _, tc := range []struct {
		name, transition string
		snapshots        []catalog.ReleaseWithdrawalSnapshot
		err              error
	}{
		{"affected snapshot", "retired", snapshots, nil},
		{"no affected snapshots", "superseded", nil, nil},
		{"incomplete evidence", "revoked", snapshots, unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := controlReadFixture(t)
			repo.read = func(_ context.Context, tenant, key, operation string) error {
				if tenant != projectionTenant || key != projectionItem || (operation != "Release" && operation != "Listing") {
					t.Fatalf("unexpected %s lookup %q %q", operation, tenant, key)
				}
				return nil
			}
			reader := &withdrawalPreviewReader{snapshots: tc.snapshots, err: tc.err}
			service, err := catalog.NewService(catalog.Options{
				Repository: repo, Clock: clock.NewFake(projectionTime), IDs: id.Generator{},
				Validator: projectionValidator{}, CursorKey: make([]byte, 32), PublicationWithdrawer: reader,
			})
			if err != nil {
				t.Fatal(err)
			}
			w := get(t, projectionServer(service), "?transition="+tc.transition)
			if reader.calls != 1 {
				t.Fatalf("preview calls=%d want 1", reader.calls)
			}
			if tc.err != nil {
				requireProjectionProblem(t, w, http.StatusServiceUnavailable, catalog.CodeDependencyUnavailable)
				if strings.Contains(w.Body.String(), projectionNext) || strings.Contains(w.Body.String(), "discover.example") {
					t.Fatal("refusal exposed partial snapshot evidence")
				}
				return
			}
			want := []map[string]any{}
			if len(tc.snapshots) != 0 {
				want = append(want, map[string]any{
					"snapshotId": projectionNext, "documentFamily": "catalog_bundle", "host": "discover.example", "audience": "anonymous", "generation": 7, "etag": `"generation-7"`,
				})
			}
			requireControlJSON(t, w, http.StatusOK, map[string]any{
				"releaseId": projectionItem, "releaseRevision": 3, "transition": tc.transition,
				"observedAt": projectionTime, "snapshots": want,
			})
		})
	}
}
