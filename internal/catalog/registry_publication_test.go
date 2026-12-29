package catalog

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const (
	registryTestTenant         = "00000000-0000-7000-8000-000000000001"
	registryTestDomain         = "catalog.example.com"
	registryTestRelease        = "00000000-0000-7000-8000-000000000011"
	registryTestRepresentation = "00000000-0000-7000-8000-000000000012"
	registryTestBlob           = "0000000000000000000000000000000000000000000000000000000000000012"
	registryTestContent        = `{"name":"com.example/docs","version":"1.0.0"}`
)

// registryDefinitionRepository supplies only the narrow reads used by
// RegistryDefinitionForPublication. Every other repository method comes from
// the embedded in-memory repository and is unused here.
type registryDefinitionRepository struct {
	*MemoryRepository
	record      CatalogRecord
	publisher   int64
	document    DocumentBlob
	documentErr error
	releaseErr  error
}

func (r *registryDefinitionRepository) RegistryReleaseRecord(context.Context, string, string, string) (CatalogRecord, int64, error) {
	return r.record, r.publisher, r.releaseErr
}

func (r *registryDefinitionRepository) GetDocument(context.Context, string, string) (DocumentBlob, error) {
	return r.document, r.documentErr
}

type registryProfileValidator struct{ finding bool }

func (v registryProfileValidator) Validate(context.Context, Kind, RepresentationInput) ValidationResult {
	result := ValidationResult{ProfileID: MCPRegistryDistributionProfile, NormalizedFacts: map[string]any{}, Unknown: map[string]any{}}
	if v.finding {
		result.Findings = []Finding{{Severity: SeverityError, Code: "registry.invalid", Message: "rejected"}}
	}
	return result
}

// registryDefinitionFixture returns one fully eligible artifact-backed release.
func registryDefinitionFixture(t *testing.T, validator registryProfileValidator) (*Service, *registryDefinitionRepository) {
	t.Helper()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	digest := digestBytes([]byte(registryTestContent))
	mediaType := MCPRegistryDistributionMediaType
	revision := VersionRevision{
		ID: "00000000-0000-7000-8000-000000000013", TenantID: registryTestTenant, ContentSetDigest: "sha256:subject",
		Representations: []Representation{{
			ID: registryTestRepresentation, Role: RepresentationDistribution, MediaType: mediaType, ProfileID: MCPRegistryDistributionProfile,
			ContentDigest: digest, Size: int64(len(registryTestContent)), ArtifactID: registryTestBlob, ValidationState: "valid",
		}},
	}
	repo := &registryDefinitionRepository{
		MemoryRepository: NewMemoryRepository(),
		publisher:        7,
		record: CatalogRecord{
			Resource:        Resource{CanonicalIdentifier: "urn:air:" + registryTestDomain + ":performance:registry-docs", Kind: KindMCPServer},
			Listing:         CatalogListing{ID: "00000000-0000-7000-8000-000000000014", CurrentReleaseID: registryTestRelease},
			Release:         ListingRelease{ID: registryTestRelease, ListingID: "00000000-0000-7000-8000-000000000014", State: ReleasePublished, VersionRevisionID: revision.ID, ListingRevisionID: "00000000-0000-7000-8000-000000000015"},
			ListingRevision: ListingRevision{ID: "00000000-0000-7000-8000-000000000015", VersionRevisionID: revision.ID, Visibility: VisibilityPublic},
			VersionRevision: revision,
			Evidence:        EvidenceSet{ID: "00000000-0000-7000-8000-000000000016", State: EvidenceComplete, SubjectDigest: "sha256:subject", ValidationProfile: currentValidationProfile, PolicyVersion: "registry-test"},
		},
		document: DocumentBlob{ID: registryTestBlob, TenantID: registryTestTenant, Digest: digest, MediaType: mediaType, Size: int64(len(registryTestContent)), Content: []byte(registryTestContent), CreatedAt: now},
	}
	service, err := NewService(Options{Repository: repo, Clock: &guardrailClock{now: now}, IDs: &guardrailIDs{}, Validator: validator, CursorKey: []byte("01234567890123456789012345678901"), Policy: "registry-test"})
	if err != nil {
		t.Fatal(err)
	}
	return service, repo
}

func TestRegistryDefinitionForPublicationReturnsExactSealedBytes(t *testing.T) {
	service, repo := registryDefinitionFixture(t, registryProfileValidator{})
	definition, err := service.RegistryDefinitionForPublication(t.Context(), registryTestTenant, registryTestDomain, registryTestRelease, registryTestRepresentation)
	if err != nil {
		t.Fatalf("valid control was refused: %v", err)
	}
	if string(definition.Definition) != registryTestContent || definition.Digest != digestBytes([]byte(registryTestContent)) || definition.Name != "com.example/docs" || definition.Version != "1.0.0" || definition.PublisherRevision != 7 || definition.ReleaseID != registryTestRelease || definition.RepresentationID != registryTestRepresentation {
		t.Fatalf("definition does not match the sealed release: %+v", definition)
	}

	t.Run("inline bytes use the canonical sealed encoding", func(t *testing.T) {
		repo.record.VersionRevision.Representations[0].ArtifactID = ""
		repo.record.VersionRevision.Representations[0].Data = json.RawMessage(`{ "version": "1.0.0",  "name": "com.example/docs" }`)
		canonical, err := canonicalJSON(repo.record.VersionRevision.Representations[0].Data)
		if err != nil {
			t.Fatal(err)
		}
		repo.record.VersionRevision.Representations[0].ContentDigest = digestBytes(canonical)
		repo.record.VersionRevision.Representations[0].Size = int64(len(canonical))
		got, err := service.RegistryDefinitionForPublication(t.Context(), registryTestTenant, registryTestDomain, registryTestRelease, registryTestRepresentation)
		if err != nil || string(got.Definition) != string(canonical) || got.Digest != digestBytes(canonical) {
			t.Fatalf("inline distribution did not return its canonical bytes: %+v %v", got, err)
		}
		repo.record.VersionRevision.Representations[0].Data = json.RawMessage(`{"name":"com.example/docs","version":"1.0.1"}`)
		if _, err := service.RegistryDefinitionForPublication(t.Context(), registryTestTenant, registryTestDomain, registryTestRelease, registryTestRepresentation); ErrorCodeOf(err) != CodePublicationNotReady {
			t.Fatalf("changed inline bytes were accepted: %v", err)
		}
	})
}

func TestRegistryDefinitionForPublicationRefusesEveryChangedBinding(t *testing.T) {
	const exactDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	tamper := []byte(strings.Replace(registryTestContent, "1.0.0", "9.9.9", 1))
	if len(tamper) != len(registryTestContent) {
		t.Fatal("same-length tamper control changed the size")
	}
	rep := func(r *registryDefinitionRepository) *Representation {
		return &r.record.VersionRevision.Representations[0]
	}
	cases := []struct {
		name   string
		mutate func(*registryDefinitionRepository)
	}{
		{"blob digest differs", func(r *registryDefinitionRepository) { r.document.Digest = exactDigest }},
		{"blob size differs", func(r *registryDefinitionRepository) { r.document.Size++ }},
		{"blob media type differs", func(r *registryDefinitionRepository) { r.document.MediaType = "application/json" }},
		{"blob identity differs", func(r *registryDefinitionRepository) { r.document.ID = strings.Repeat("a", 64) }},
		{"blob tenant differs", func(r *registryDefinitionRepository) { r.document.TenantID = "00000000-0000-7000-8000-000000000002" }},
		{"retained bytes differ at the same length", func(r *registryDefinitionRepository) { r.document.Content = tamper }},
		{"retained bytes are truncated", func(r *registryDefinitionRepository) {
			r.document.Content = r.document.Content[:len(r.document.Content)-1]
		}},
		{"blob is missing", func(r *registryDefinitionRepository) { r.documentErr = E(CodeNotFound, "blob not found") }},
		{"representation digest differs", func(r *registryDefinitionRepository) { rep(r).ContentDigest = exactDigest }},
		{"representation size is below the minimum", func(r *registryDefinitionRepository) { rep(r).Size = 1 }},
		{"representation size is above the maximum", func(r *registryDefinitionRepository) { rep(r).Size = MaxRegistryDefinitionBytes + 1 }},
		{"representation profile differs", func(r *registryDefinitionRepository) { rep(r).ProfileID = "mcp-registry-server-other" }},
		{"representation is not valid", func(r *registryDefinitionRepository) { rep(r).ValidationState = "invalid" }},
		{"representation role is not a distribution", func(r *registryDefinitionRepository) { rep(r).Role = RepresentationPrimary }},
		{"representation media type differs", func(r *registryDefinitionRepository) { rep(r).MediaType = "application/json" }},
		{"representation is external only", func(r *registryDefinitionRepository) {
			rep(r).ArtifactID, rep(r).URL = "", "https://definitions.example.invalid/sealed.json"
		}},
		{"representation is unretained", func(r *registryDefinitionRepository) { rep(r).ArtifactID = "" }},
		{"release is not published", func(r *registryDefinitionRepository) { r.record.Release.State = ReleaseRevoked }},
		{"release is no longer current", func(r *registryDefinitionRepository) {
			r.record.Listing.CurrentReleaseID = "00000000-0000-7000-8000-000000000099"
		}},
		{"listing revision is private", func(r *registryDefinitionRepository) { r.record.ListingRevision.Visibility = VisibilityTenant }},
		{"publisher domain differs", func(r *registryDefinitionRepository) {
			r.record.Resource.CanonicalIdentifier = "urn:air:other.example.com:performance:registry-docs"
		}},
		{"resource is not an MCP Server", func(r *registryDefinitionRepository) { r.record.Resource.Kind = KindAgent }},
		{"evidence is not complete", func(r *registryDefinitionRepository) { r.record.Evidence.State = EvidenceBlocked }},
		{"evidence names another subject", func(r *registryDefinitionRepository) { r.record.Evidence.SubjectDigest = "sha256:other" }},
		{"evidence policy is stale", func(r *registryDefinitionRepository) { r.record.Evidence.PolicyVersion = "older-policy" }},
		{"evidence has expired", func(r *registryDefinitionRepository) {
			r.record.Evidence.ExpiresAt = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
		}},
		{"release record is absent", func(r *registryDefinitionRepository) { r.releaseErr = E(CodeNotFound, "release not found") }},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			service, repo := registryDefinitionFixture(t, registryProfileValidator{})
			tt.mutate(repo)
			got, err := service.RegistryDefinitionForPublication(t.Context(), registryTestTenant, registryTestDomain, registryTestRelease, registryTestRepresentation)
			if ErrorCodeOf(err) != CodePublicationNotReady || len(got.Definition) != 0 {
				t.Fatalf("changed binding was not refused: %q %v", got.Definition, err)
			}
		})
	}

	t.Run("validator error finding", func(t *testing.T) {
		service, _ := registryDefinitionFixture(t, registryProfileValidator{finding: true})
		if _, err := service.RegistryDefinitionForPublication(t.Context(), registryTestTenant, registryTestDomain, registryTestRelease, registryTestRepresentation); ErrorCodeOf(err) != CodePublicationNotReady {
			t.Fatalf("rejected definition was accepted: %v", err)
		}
	})
	t.Run("native name and version are required", func(t *testing.T) {
		for _, content := range []string{`{"version":"1.0.0"}`, `{"name":"com.example/docs"}`, `[]`} {
			service, repo := registryDefinitionFixture(t, registryProfileValidator{})
			repo.document.Content = []byte(content)
			repo.document.Digest, repo.document.Size = digestBytes(repo.document.Content), int64(len(content))
			rep(repo).ContentDigest, rep(repo).Size = repo.document.Digest, repo.document.Size
			if _, err := service.RegistryDefinitionForPublication(t.Context(), registryTestTenant, registryTestDomain, registryTestRelease, registryTestRepresentation); ErrorCodeOf(err) != CodePublicationNotReady {
				t.Fatalf("definition %s was accepted: %v", content, err)
			}
		}
	})
}

func TestRegistryDefinitionForPublicationKeepsDependencyFailuresDistinct(t *testing.T) {
	// A storage outage is retryable. It must not look like permanent
	// ineligibility.
	service, repo := registryDefinitionFixture(t, registryProfileValidator{})
	repo.documentErr = E(CodeDependencyUnavailable, "retained blob store unavailable")
	if _, err := service.RegistryDefinitionForPublication(t.Context(), registryTestTenant, registryTestDomain, registryTestRelease, registryTestRepresentation); ErrorCodeOf(err) != CodeDependencyUnavailable {
		t.Fatalf("blob outage was reported as ineligibility: %v", err)
	}
	repo.documentErr, repo.releaseErr = nil, E(CodeDependencyUnavailable, "release store unavailable")
	if _, err := service.RegistryDefinitionForPublication(t.Context(), registryTestTenant, registryTestDomain, registryTestRelease, registryTestRepresentation); ErrorCodeOf(err) != CodeDependencyUnavailable {
		t.Fatalf("release outage was reported as ineligibility: %v", err)
	}
	for _, bad := range []struct{ tenant, domain, release, representation string }{
		{"", registryTestDomain, registryTestRelease, registryTestRepresentation},
		{registryTestTenant, "", registryTestRelease, registryTestRepresentation},
		{registryTestTenant, registryTestDomain, "release", registryTestRepresentation},
		{registryTestTenant, registryTestDomain, registryTestRelease, "../representation"},
	} {
		if _, err := service.RegistryDefinitionForPublication(t.Context(), bad.tenant, bad.domain, bad.release, bad.representation); ErrorCodeOf(err) != CodeInvalidArgument {
			t.Fatalf("malformed identifiers were not rejected: %+v %v", bad, err)
		}
	}
}
