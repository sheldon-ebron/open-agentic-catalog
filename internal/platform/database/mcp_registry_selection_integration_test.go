//go:build integration

package database

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/adapter"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

type registryFixtureRepresentation struct {
	body  []byte
	calls int
}

func (*registryFixtureRepresentation) PolicyDigest() string {
	return audit.DigestBytes([]byte("registry-fixture-policy"))
}
func (f *registryFixtureRepresentation) FetchExternalRepresentation(_ context.Context, req catalog.ExternalRepresentationFetchRequest) (catalog.ExternalRepresentationFetchResult, error) {
	f.calls++
	if req.URL != "https://definitions.example.invalid/sealed.json" || req.ExpectedPolicyDigest != f.PolicyDigest() {
		return catalog.ExternalRepresentationFetchResult{}, catalog.E(catalog.CodeInternal, "unexpected fixture representation request")
	}
	return catalog.ExternalRepresentationFetchResult{RequestedURL: req.URL, FinalURL: req.URL, Status: 200, MediaType: req.MediaType, Body: f.body, ContentDigest: audit.DigestBytes(f.body), PolicyID: "fixture", PolicyRevision: 1, PolicyDigest: f.PolicyDigest(), RetrievedAt: time.Now().UTC()}, nil
}

func qualifyRegistryNamespacePublisher(ctx context.Context, t *testing.T, f *mcpToolFixture, m *publication.RegistryManager, input publication.RegistrySelection) {
	t.Helper()
	store, err := NewPostgresIdentityStore(f.repo)
	if err != nil {
		t.Fatal(err)
	}
	service, err := identity.NewService(identity.ServiceOptions{Store: store, Clock: clock.Real{}, IDs: id.Generator{}, CursorKey: []byte("registry-test-cursor-key-32-bytes"), AcknowledgeOutboxAtCreation: true})
	if err != nil {
		t.Fatal(err)
	}
	definitions, err := service.ListRoleDefinitions(ctx, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(definitions.Items, func(d identity.RoleDefinition) bool { return d.Key == "publisher" })
	if index < 0 {
		t.Fatal("built-in Publisher definition missing")
	}
	_, err = service.GrantAuthorizationAssignment(ctx, identity.AccessAssignmentInput{RoleDefinitionID: definitions.Items[index].ID, MembershipID: f.reviewerActor.MembershipID, NamespaceID: f.namespace, Reason: "Qualify namespace Publisher separation"}, "registry-namespace-publisher")
	if err != nil {
		t.Fatal(err)
	}
	actor := f.reviewerActor
	decision, err := store.CheckPermissions(ctx, actor, []identity.PermissionCheck{{Permission: "release.publish", NamespaceID: f.namespace}, {Permission: "publication.generate"}})
	if err != nil || !slices.Equal(decision.Allowed, []bool{true, false}) {
		t.Fatalf("unexpected Publisher authority: %+v %v", decision, err)
	}
	publisher := identity.WithActor(ctx, actor)
	if _, err := m.PreviewSelection(publisher, input.ListingID, input.ReleaseID, input.RepresentationID); catalog.ErrorCodeOf(err) != catalog.CodeForbidden {
		t.Fatalf("namespace Publisher preview: %v", err)
	}
	if _, err := m.SaveSelection(publisher, input); catalog.ErrorCodeOf(err) != catalog.CodeForbidden {
		t.Fatalf("namespace Publisher save: %v", err)
	}
}

func TestPostgresRegistrySelectionRequiresExactApprovedDistribution(t *testing.T) {
	f := newMCPToolFixture(t)
	external := &registryFixtureRepresentation{}
	var err error
	f.service, err = catalog.NewService(catalog.Options{Repository: f.repo, Clock: clock.Real{}, IDs: id.Generator{}, Validator: adapter.NewRegistry(), ExternalFetcher: external, CursorKey: []byte("registry-test-cursor-key-32-bytes"), Policy: "mcp-tools-test"})
	if err != nil {
		t.Fatal(err)
	}
	const tenant = housekeepingTenantA
	const host = "registry.example.test"
	const domain = "catalog.example.com"
	m, err := publication.NewRegistryManager(tenant, host, domain, f.service, f.repo, clock.Real{}, id.Generator{})
	if err != nil {
		t.Fatal(err)
	}
	server := newRegistryHTTPFixture(t, f, m, host)
	for _, mode := range []struct {
		name       string
		visibility catalog.Visibility
	}{
		{"inline", catalog.VisibilityPublic}, {"artifact", catalog.VisibilityPublic}, {"external", catalog.VisibilityPublic}, {"tenant-only", catalog.VisibilityTenant},
	} {
		t.Run(mode.name, func(t *testing.T) {
			ctx := f.author(t)
			resource, err := f.service.CreateResource(ctx, catalog.CreateResourceInput{NamespaceID: f.namespace, Kind: catalog.KindMCPServer, CanonicalIdentifier: "urn:air:catalog.example.com:performance:registry-" + mode.name})
			if err != nil {
				t.Fatal(err)
			}
			definition := fmt.Sprintf(`{"name":"com.example/%s","description":"Registry test fixture","version":"1.0.0","remotes":[{"type":"streamable-http","url":"https://remote.example.invalid/mcp"}]}`, mode.name)
			nativeName, nativeVersion := mode.name, "1.0.0"
			if mode.name == "artifact" {
				raw, err := os.ReadFile("../../../test/interoperability/mcp-registry-gallery/definitions.json")
				if err != nil {
					t.Fatal(err)
				}
				var definitions map[string]json.RawMessage
				if err = json.Unmarshal(raw, &definitions); err != nil {
					t.Fatal(err)
				}
				if len(definitions["eligible"]) == 0 {
					t.Fatal("Phase 1 eligible Registry definition is missing")
				}
				definition = string(definitions["eligible"])
				nativeName, nativeVersion = "docs-index", "2.4.0+build.7"
			}
			inputs := f.representations(t, nativeVersion, "", false)
			rep := catalog.RepresentationInput{Role: catalog.RepresentationDistribution, MediaType: catalog.MCPRegistryDistributionMediaType}
			switch mode.name {
			case "artifact":
				rep.Content = definition
			case "external":
				rep.URL = "https://definitions.example.invalid/sealed.json"
				external.body = []byte(definition)
			default:
				rep.Data = json.RawMessage(definition)
			}
			inputs = append(inputs, rep)
			_, revision, evidence, err := f.service.CreateVersion(ctx, resource.ID, catalog.CreateVersionInput{Version: nativeVersion, Representations: inputs})
			if err != nil || evidence.State != catalog.EvidenceComplete {
				t.Fatalf("validate distribution: %+v %v", evidence, err)
			}
			var representation string
			for _, value := range revision.Representations {
				if value.Role == catalog.RepresentationDistribution {
					representation = value.ID
				}
			}
			listing, err := f.service.CreateListing(ctx, catalog.CreateListingInput{NamespaceID: f.namespace, ResourceID: resource.ID})
			if err != nil {
				t.Fatal(err)
			}
			listing, _, err = f.service.CreateListingRevision(ctx, listing.ID, catalog.CreateListingRevisionInput{VersionRevisionID: revision.ID, PublisherID: f.publisher, DisplayName: "Selected distribution", Description: "Registry test fixture", Visibility: mode.visibility, RepresentativeQueries: []string{"Find the registry fixture", "Show the test server"}}, listing.Revision)
			if err != nil {
				t.Fatal(err)
			}
			submission, err := f.service.Submit(ctx, listing.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = f.service.DecideSubmission(identity.WithActor(ctx, f.reviewerActor), submission.ID, "approve", "Review the Registry fixture", submission.Revision); err != nil {
				t.Fatal(err)
			}
			_, release, _, err := f.service.Publish(ctx, listing.ID, catalog.PublishInput{SubmissionID: submission.ID}, listing.Revision)
			if err != nil {
				t.Fatal(err)
			}
			fetches := external.calls
			preview, err := m.PreviewSelection(ctx, listing.ID, release.ID, representation)
			if mode.visibility != catalog.VisibilityPublic {
				if catalog.ErrorCodeOf(err) != catalog.CodePublicationNotReady {
					t.Fatalf("private distribution preview: %v", err)
				}
				return
			}
			if err != nil || preview.Selection.Revision != 0 || preview.Definition.Name != "com.example/"+nativeName || preview.Definition.VersionRevisionID != revision.ID {
				t.Fatalf("exact Registry preview: %+v %v", preview, err)
			}
			if mode.name != "inline" && string(preview.Definition.Definition) != definition {
				t.Fatal("retained artifact bytes were changed")
			}
			if _, err := m.PreviewSelection(identity.WithActor(ctx, f.reviewerActor), listing.ID, release.ID, representation); catalog.ErrorCodeOf(err) != catalog.CodeForbidden {
				t.Fatalf("reviewer had Registry authority: %v", err)
			}
			input := publication.RegistrySelection{ListingID: listing.ID, ReleaseID: release.ID, RepresentationID: representation, Digest: preview.Definition.Digest, Selected: true}
			if mode.name == "artifact" {
				qualifyRegistryNamespacePublisher(ctx, t, f, m, input)
			}
			if mode.name == "external" {
				expired := preview.Definition
				if expired.EvidenceExpiresAt.IsZero() {
					t.Fatal("external evidence had no expiry")
				}
				expired.EvidenceExpiresAt = time.Unix(1, 0)
				_, err := withTenantTx(ctx, f.repo.pool, tenant, pgx.TxOptions{}, func(tx pgx.Tx) (bool, error) {
					return false, recheckRegistryEligibility(ctx, tx, tenant, domain, expired)
				})
				if catalog.ErrorCodeOf(err) != catalog.CodePublicationNotReady {
					t.Fatalf("transaction accepted expired evidence: %v", err)
				}
			}
			wrong := input
			wrong.Digest = "sha256:other"
			if _, err = m.SaveSelection(ctx, wrong); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
				t.Fatalf("wrong digest was not rejected: %v", err)
			}
			saved, err := m.SaveSelection(ctx, input)
			if err != nil || saved.Revision != 1 || !saved.Selected {
				t.Fatalf("select Registry distribution: %+v %v", saved, err)
			}
			if _, err = m.SaveSelection(ctx, input); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
				t.Fatalf("stale revision was not rejected: %v", err)
			}
			var active publication.RegistrySnapshotReference
			if mode.name == "artifact" || mode.name == "external" {
				active = qualifySelectedRegistryPublication(ctx, t, f, m, server, host, nativeName, definition, external)
				preview, err := f.repo.PreviewRegistryReleaseWithdrawal(ctx, tenant, release.ID)
				if err != nil || len(preview) != 1 || preview[0].DocumentFamily != publication.RegistrySnapshotFamily || preview[0].SnapshotID != active.ID || preview[0].Host != host {
					t.Fatalf("Registry-only release preview: %+v %v", preview, err)
				}
			}
			if mode.name == "external" {
				if external.calls != fetches {
					t.Fatalf("Registry publication fetched an external representation: %d fetches", external.calls)
				}
				external.body = []byte(`{"name":"com.example/external","description":"Upstream bytes changed","version":"1.0.0","remotes":[{"type":"streamable-http","url":"https://remote.example.invalid/mcp"}]}`)
				_, blocked, _, err := f.service.RevalidateVersionRevision(ctx, revision.ID)
				if err != nil || blocked.State != catalog.EvidenceBlocked || external.calls != fetches+1 {
					t.Fatalf("blocked Registry revalidation: state=%s calls=%d error=%v", blocked.State, external.calls, err)
				}
				if _, err := m.ReadRegistry(ctx, publication.RegistryRead{Limit: 1}); catalog.ErrorCodeOf(err) != catalog.CodeNotFound {
					t.Fatalf("blocked Registry release remained public: %v", err)
				}
				return
			}
			qualifyRegistryHTTPRemoval(ctx, t, server, host, saved, active.ID != "", definition)
			if active.ID != "" {
				if _, err := m.ReadRegistry(ctx, publication.RegistryRead{Limit: 1}); catalog.ErrorCodeOf(err) != catalog.CodeNotFound {
					t.Fatalf("selection removal did not withdraw Registry: %v", err)
				}
				if _, err := m.Transition(ctx, active.ID, "", active.ETag, "rollback", "Restore a removed definition"); catalog.ErrorCodeOf(err) != catalog.CodePublicationNotReady {
					t.Fatalf("rollback recovered removed Registry content: %v", err)
				}
			}
		})
	}
}
