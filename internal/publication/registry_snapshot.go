package publication

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jsondoc"
)

const (
	RegistrySnapshotFamily     = "mcp_registry"
	RegistryPublicationProfile = "mcp-registry-http-v0.1-f52dc85"
	MaxRegistryDefinitionBytes = 256 * 1024
)

var (
	registryNamePattern    = regexp.MustCompile(`^[a-zA-Z0-9.-]+/[a-zA-Z0-9._-]+$`)
	registryVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,254}$`)
)

// RegistrySnapshot stores exact definition bytes separately from their wrapper.
// The definition is encoded as base64 in JSON so JSONB cannot rewrite it.
type RegistrySnapshot struct {
	ID              string           `json:"id"`
	TenantID        string           `json:"tenantId"`
	Host            string           `json:"host"`
	Audience        Audience         `json:"audience"`
	RegistryProfile string           `json:"registryProfile"`
	Generation      int64            `json:"generation"`
	State           SnapshotState    `json:"state"`
	ETag            string           `json:"etag"`
	Members         []RegistryMember `json:"members"`
	CreatedAt       time.Time        `json:"createdAt"`
	ActivatedAt     *time.Time       `json:"activatedAt,omitempty"`
}

// RegistryMember binds a name and version to one sealed release definition.
type RegistryMember struct {
	Name              string `json:"name"`
	Version           string `json:"version"`
	ReleaseID         string `json:"releaseId"`
	ListingRevisionID string `json:"listingRevisionId"`
	VersionRevisionID string `json:"versionRevisionId"`
	RepresentationID  string `json:"representationId"`
	Digest            string `json:"digest"`
	Definition        []byte `json:"definition"`
}

// DecodeRegistrySnapshot verifies retained content, not current release eligibility.
func DecodeRegistrySnapshot(raw []byte) (RegistrySnapshot, error) {
	var snapshot RegistrySnapshot
	if err := ValidateEncodedSnapshotBounds(raw); err != nil {
		return snapshot, err
	}
	if err := jsondoc.Validate(raw); err != nil {
		return snapshot, errors.New("invalid Registry snapshot JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&snapshot); err != nil {
		return RegistrySnapshot{}, errors.New("invalid Registry snapshot envelope")
	}
	if !identity.ValidTenantID(snapshot.ID) || !identity.ValidTenantID(snapshot.TenantID) || snapshot.Host == "" || snapshot.ETag == "" || snapshot.Generation < 1 ||
		snapshot.Audience != AudienceAnonymous || snapshot.RegistryProfile != RegistryPublicationProfile || snapshot.CreatedAt.IsZero() || snapshot.Members == nil || len(snapshot.Members) > catalog.MaxPublicationRecords {
		return RegistrySnapshot{}, errors.New("invalid Registry snapshot metadata")
	}
	switch snapshot.State {
	case SnapshotCandidate:
		if snapshot.ActivatedAt != nil {
			return RegistrySnapshot{}, errors.New("candidate already has a Registry activation time")
		}
	case SnapshotActive, SnapshotRetired:
		if snapshot.ActivatedAt == nil || snapshot.ActivatedAt.Before(snapshot.CreatedAt) {
			return RegistrySnapshot{}, errors.New("invalid Registry activation time")
		}
	default:
		return RegistrySnapshot{}, errors.New("invalid Registry snapshot state")
	}
	var prior string
	var total int
	for _, member := range snapshot.Members {
		total += len(member.Definition)
		if total > MaxPublicationDocumentBytes || member.Name <= prior {
			return RegistrySnapshot{}, errors.New("invalid Registry snapshot byte total or member order")
		}
		if err := validateRegistryMember(member); err != nil {
			return RegistrySnapshot{}, err
		}
		prior = member.Name
	}
	return snapshot, nil
}

func validateRegistryMember(member RegistryMember) error {
	if len(member.Name) > 200 || !registryNamePattern.MatchString(member.Name) || member.Version == "latest" || !registryVersionPattern.MatchString(member.Version) ||
		!identity.ValidTenantID(member.ReleaseID) || !identity.ValidTenantID(member.ListingRevisionID) || !identity.ValidTenantID(member.VersionRevisionID) || !identity.ValidTenantID(member.RepresentationID) ||
		len(member.Definition) < 2 || len(member.Definition) > MaxRegistryDefinitionBytes {
		return errors.New("invalid Registry member identity or size")
	}
	digest := sha256.Sum256(member.Definition)
	if member.Digest != "sha256:"+hex.EncodeToString(digest[:]) || jsondoc.Validate(member.Definition) != nil {
		return errors.New("invalid Registry definition bytes or digest")
	}
	var definition map[string]json.RawMessage
	var name, version string
	if err := json.Unmarshal(member.Definition, &definition); err != nil ||
		json.Unmarshal(definition["name"], &name) != nil || json.Unmarshal(definition["version"], &version) != nil ||
		name != member.Name || version != member.Version {
		return errors.New("retained Registry definition and member identity differ")
	}
	return nil
}
