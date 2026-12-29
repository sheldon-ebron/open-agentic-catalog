package catalog

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
)

const (
	MCPRegistryDistributionProfile   = "mcp-registry-server-1.8.1-f52dc85"
	MCPRegistryDistributionMediaType = "application/vnd.mcp.server+json"
	MaxRegistryDefinitionBytes       = 256 << 10
)

type registryReleaseReader interface {
	RegistryReleaseRecord(context.Context, string, string, string) (CatalogRecord, int64, error)
}

// RegistryDefinition contains the exact release and sealed definition used by
// the Registry publication workflow.
type RegistryDefinition struct {
	ListingID         string          `json:"listingId"`
	Identifier        string          `json:"identifier"`
	ReleaseID         string          `json:"releaseId"`
	ListingRevisionID string          `json:"listingRevisionId"`
	VersionRevisionID string          `json:"versionRevisionId"`
	RepresentationID  string          `json:"representationId"`
	Digest            string          `json:"digest"`
	Name              string          `json:"name"`
	Version           string          `json:"version"`
	Definition        json.RawMessage `json:"definition"`
	EvidenceID        string          `json:"-"`
	EvidenceExpiresAt time.Time       `json:"-"`
	PublisherRevision int64           `json:"-"`
}

// RegistryDefinitionForPublication is the internal, exact eligibility lookup
// for a configured publication tenant and publisher domain. The caller owns
// publication authority and transaction admission. This path never fetches a
// representation URL or resolves a credential binding.
func (s *Service) RegistryDefinitionForPublication(ctx context.Context, tenant, domain, releaseID, representationID string) (RegistryDefinition, error) {
	refused := func() (RegistryDefinition, error) {
		return RegistryDefinition{}, E(CodePublicationNotReady, "selected distribution is not eligible for Registry publication")
	}
	if !identity.ValidTenantID(tenant) || !identity.ValidTenantID(releaseID) || !identity.ValidTenantID(representationID) || domain == "" {
		return RegistryDefinition{}, E(CodeInvalidArgument, "Registry publication requires exact release and representation identifiers")
	}
	reader, ok := s.repo.(registryReleaseReader)
	if !ok {
		return RegistryDefinition{}, E(CodeDependencyUnavailable, "sealed Registry publication records are unavailable")
	}
	record, publisherRevision, err := reader.RegistryReleaseRecord(ctx, tenant, domain, releaseID)
	if ErrorCodeOf(err) == CodeNotFound {
		return refused()
	}
	if err != nil {
		return RegistryDefinition{}, err
	}
	identifier, err := ParseAIRIdentifier(record.Resource.CanonicalIdentifier)
	if err != nil || identifier.Publisher != domain || record.Resource.Kind != KindMCPServer || record.Release.State != ReleasePublished ||
		record.Release.ID != releaseID || record.Listing.CurrentReleaseID != releaseID || record.Release.ListingID != record.Listing.ID ||
		record.ListingRevision.Visibility != VisibilityPublic || record.Release.ListingRevisionID != record.ListingRevision.ID ||
		record.Release.VersionRevisionID != record.VersionRevision.ID || record.ListingRevision.VersionRevisionID != record.VersionRevision.ID ||
		!s.validationEvidenceCurrentForRevision(record.VersionRevision, record.Evidence, s.clock.Now()) {
		return refused()
	}
	for _, rep := range record.VersionRevision.Representations {
		if rep.ID != representationID {
			continue
		}
		media, err := representationBaseMediaType(rep.MediaType)
		if err != nil || rep.Role != RepresentationDistribution || media != MCPRegistryDistributionMediaType || rep.ProfileID != MCPRegistryDistributionProfile || rep.ValidationState != "valid" || rep.Size < 2 || rep.Size > MaxRegistryDefinitionBytes {
			return refused()
		}
		var raw []byte
		if rep.ArtifactID != "" {
			document, err := s.repo.GetDocument(ctx, tenant, rep.ArtifactID)
			if ErrorCodeOf(err) == CodeNotFound {
				return refused()
			}
			if err != nil {
				return RegistryDefinition{}, err
			}
			if document.ID != rep.ArtifactID || document.TenantID != tenant || document.MediaType != rep.MediaType || document.Size != rep.Size || document.Digest != rep.ContentDigest {
				return refused()
			}
			raw = document.Content
		} else if rep.URL == "" && len(rep.Data) > 0 {
			// PostgreSQL JSONB does not preserve the canonical encoding used to
			// seal inline representations. Reconstruct it and verify the digest.
			raw, err = canonicalJSON(rep.Data)
			if err != nil {
				return refused()
			}
		}
		if int64(len(raw)) != rep.Size || digestBytes(raw) != rep.ContentDigest {
			return refused()
		}
		var native struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		}
		if json.Unmarshal(raw, &native) != nil || native.Name == "" || native.Version == "" {
			return refused()
		}
		check := s.validateRepresentation(ctx, KindMCPServer, RepresentationInput{MediaType: media, Role: RepresentationDistribution, Data: raw})
		if check.ProfileID != MCPRegistryDistributionProfile || slices.ContainsFunc(check.Findings, func(finding Finding) bool { return finding.Severity == SeverityError }) {
			return refused()
		}
		return RegistryDefinition{ListingID: record.Listing.ID, Identifier: record.Resource.CanonicalIdentifier, ReleaseID: record.Release.ID, ListingRevisionID: record.ListingRevision.ID, VersionRevisionID: record.VersionRevision.ID, RepresentationID: rep.ID, Digest: rep.ContentDigest, Name: native.Name, Version: native.Version, Definition: raw, EvidenceID: record.Evidence.ID, EvidenceExpiresAt: record.Evidence.ExpiresAt, PublisherRevision: publisherRevision}, nil
	}
	return refused()
}
