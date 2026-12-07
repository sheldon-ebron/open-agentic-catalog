package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/test/identityfixture"
)

func TestDocumentReferenceRequiresLiveSameTenantScopedContentAuthority(t *testing.T) {
	const tenant = "00000000-0000-7000-8000-000000000001"
	const ns = "00000000-0000-7000-8000-000000000010"
	const hidden = "00000000-0000-7000-8000-000000000011"
	repo := NewMemoryRepository()
	repo.resources["visible"] = Resource{ID: "visible", TenantID: tenant, NamespaceID: ns}
	repo.resources["hidden"] = Resource{ID: "hidden", TenantID: tenant, NamespaceID: hidden}
	repo.versions["visible-version"] = ResourceVersion{ID: "visible-version", TenantID: tenant, ResourceID: "visible"}
	repo.versions["hidden-version"] = ResourceVersion{ID: "hidden-version", TenantID: tenant, ResourceID: "hidden"}
	repo.versionRevisions["visible-revision"] = VersionRevision{TenantID: tenant, ResourceVersionID: "visible-version", Representations: []Representation{{ArtifactID: "shared"}}}
	repo.versionRevisions["hidden-revision"] = VersionRevision{TenantID: tenant, ResourceVersionID: "hidden-version", Representations: []Representation{{ArtifactID: "shared"}, {ArtifactID: "private"}}}
	a := identity.Actor{TenantID: tenant, Subject: "reader", ActorType: identity.ActorHuman, Namespaces: map[string][]identity.Role{ns: {identity.RoleReader}}}
	ctx := identityfixture.WithActor(t.Context(), a)
	if scope, err := repo.DocumentAccessNamespace(ctx, tenant, "shared"); err != nil || scope != ns {
		t.Fatalf("shared authorized reference lost: %s %v", scope, err)
	}
	for _, document := range []string{"private", "missing"} {
		if _, err := repo.DocumentAccessNamespace(ctx, tenant, document); ErrorCodeOf(err) != CodeNotFound {
			t.Fatalf("private reference disclosed: %v", err)
		}
	}
	resource := repo.resources["visible"]
	now := time.Now()
	resource.DeletedAt = &now
	repo.resources["visible"] = resource
	if _, err := repo.DocumentAccessNamespace(ctx, tenant, "shared"); ErrorCodeOf(err) != CodeNotFound {
		t.Fatal("deleted reference authorized", err)
	}
	if _, err := repo.DocumentAccessNamespace(ctx, "00000000-0000-7000-8000-000000000002", "shared"); ErrorCodeOf(err) != CodeNotFound {
		t.Fatal("cross-tenant reference authorized", err)
	}
}

type scopedDocumentRepository struct {
	*retainedDocumentReader
	namespace string
	lookupErr error
	lookups   [][2]string
}

func (r *scopedDocumentRepository) DocumentAccessNamespace(_ context.Context, tenant, id string) (string, error) {
	r.lookups = append(r.lookups, [2]string{tenant, id})
	return r.namespace, r.lookupErr
}

func TestGetArtifactRequiresCurrentNamespaceContentAuthority(t *testing.T) {
	t.Parallel()
	const namespace = "00000000-0000-7000-8000-000000000057"
	const otherNamespace = "00000000-0000-7000-8000-000000000058"
	const body = "A retained private document"
	digest := digestBytes([]byte(body))
	id := strings.TrimPrefix(digest, "sha256:")
	failure := errors.New("document reference lookup interrupted")
	policyFailure := identity.Wrap(identity.CodeDependency, "read content policy", failure)
	for _, tc := range []struct {
		name, scope  string
		withoutScope bool
		policyErr    error
		lookupErr    error
		wantCode     ErrorCode
	}{
		{name: "exact namespace grant", scope: namespace},
		{name: "grant for another namespace", scope: otherNamespace, wantCode: CodeForbidden},
		{name: "scope lookup unavailable", lookupErr: Wrap(CodeDependencyUnavailable, "read document reference", failure), wantCode: CodeDependencyUnavailable},
		{name: "repository has no scope lookup", withoutScope: true, wantCode: CodeForbidden},
		{name: "policy unavailable before scope lookup", policyErr: policyFailure, wantCode: CodeDependencyUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newGuardrailFixture(t)
			actor := fixture.reader
			actor.Roles = nil
			actor.Namespaces = map[string][]identity.Role{namespace: {identity.RoleReader}}
			ctx := identityfixture.WithActor(t.Context(), actor)
			if tc.policyErr != nil {
				ctx = identity.WithActor(t.Context(), identity.BindPermissionStore(actor, personalWorkAdmissionAuthority{err: tc.policyErr}))
			}
			reader := &retainedDocumentReader{Repository: fixture.repo, document: DocumentBlob{
				TenantID: actor.TenantID, ID: id, Digest: digest, MediaType: "text/plain",
				Content: []byte(body), Size: int64(len(body)), CreatedAt: fixture.clock.now,
			}}
			scoped := &scopedDocumentRepository{retainedDocumentReader: reader, namespace: tc.scope, lookupErr: tc.lookupErr}
			fixture.service.repo = scoped
			if tc.withoutScope {
				fixture.service.repo = reader
			}
			artifact, data, err := fixture.service.GetArtifact(ctx, id)
			wantRequest := [][2]string{{actor.TenantID, id}}
			var wantLookups [][2]string
			if !tc.withoutScope && tc.policyErr == nil {
				wantLookups = wantRequest
			}
			if !reflect.DeepEqual(scoped.lookups, wantLookups) {
				t.Fatalf("document scope lookups=%v, want %v", scoped.lookups, wantLookups)
			}
			if tc.wantCode != "" {
				if ErrorCodeOf(err) != tc.wantCode || (tc.lookupErr != nil || tc.policyErr != nil) && !errors.Is(err, failure) ||
					artifact != (Artifact{}) || data != nil || len(reader.requests) != 0 || len(fixture.repo.audit) != 0 {
					t.Fatalf("unauthorized document was read or audited: artifact=%+v err=%v reads=%v audit=%d", artifact, err, reader.requests, len(fixture.repo.audit))
				}
				return
			}
			if err != nil || artifact.ID != id || artifact.TenantID != actor.TenantID || artifact.Digest != digest || string(data) != body || !reflect.DeepEqual(reader.requests, wantRequest) {
				t.Fatalf("scoped document read got=%+v bytes=%q err=%v reads=%v", artifact, data, err, reader.requests)
			}
			if len(fixture.repo.audit) != 1 {
				t.Fatalf("successful scoped read retained %d audit records", len(fixture.repo.audit))
			}
			record := fixture.repo.audit[0]
			wantFacts := map[string]any{"contentDigest": digest, "sizeBytes": json.Number(strconv.Itoa(len(body)))}
			if record.Action != audit.ActionCatalogDocumentRead || record.TenantID != actor.TenantID || record.Actor != actor.MembershipID ||
				record.Details["realmId"] != actor.RealmID || record.TargetID != id || record.TargetType != "catalog_document" ||
				record.AfterDigest != digest || !reflect.DeepEqual(record.Details["facts"], wantFacts) {
				t.Fatalf("document read audit lost actor or content binding: %+v", record)
			}
		})
	}
}
