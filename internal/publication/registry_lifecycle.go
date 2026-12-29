package publication

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
)

// RegistrySnapshotReference identifies one generation without disclosing its definitions.
type RegistrySnapshotReference struct {
	ID         string        `json:"id"`
	Host       string        `json:"host"`
	Generation int64         `json:"generation"`
	State      SnapshotState `json:"state"`
	ETag       string        `json:"etag"`
}

func registrySnapshotRef(s RegistrySnapshot) RegistrySnapshotReference {
	return RegistrySnapshotReference{s.ID, s.Host, s.Generation, s.State, s.ETag}
}

type RegistryBuildInputs struct {
	Generation int64
	Selections []RegistrySelection
}

type RegistryLifecycleStore interface {
	RegistrySelectionStore
	ReadRegistryBuildInputs(context.Context, string, string) (RegistryBuildInputs, error)
	InsertRegistryCandidate(context.Context, RegistrySnapshot, string, []RegistrySelection, []catalog.RegistryDefinition, audit.Record) error
	ReadRegistrySnapshot(context.Context, string, string, string) (RegistrySnapshot, error)
	ReadRegistryPage(context.Context, string, string, RegistryRead) (RegistryPage, error)
	TransitionRegistrySnapshot(context.Context, RegistrySnapshot, string, string, []catalog.RegistryDefinition, audit.Record) error
}

// UseConstructionLimiter shares the existing capacity bound with bundle builds.
// The composition root calls it before making the manager available.
func (m *RegistryManager) UseConstructionLimiter(limiter *ConstructionLimiter) { m.limiter = limiter }

func (m *RegistryManager) BuildCandidate(ctx context.Context) (RegistrySnapshotReference, error) {
	job, ok := audit.JobExecutionFrom(ctx)
	lease, bound := identity.InternalLeaseFrom(ctx)
	if !ok || !bound || lease.JobID != job.ID || lease.Attempt != job.Attempt || lease.Kind != job.Kind || lease.TenantID != m.tenant || lease.Target != m.host || job.Kind != "publication.generate" || job.Attempt < 1 || !identity.ValidTenantID(job.ID) || !identity.ValidTenantID(job.Initiator) {
		return RegistrySnapshotReference{}, catalog.E(catalog.CodeForbidden, "Registry generation requires a claimed publication Job")
	}
	release, err := m.limiter.acquire(ctx)
	if err != nil {
		return RegistrySnapshotReference{}, err
	}
	defer release()
	if existing, err := m.selections.ReadRegistrySnapshot(ctx, m.tenant, m.host, job.ID); err == nil {
		return registrySnapshotRef(existing), nil
	} else if catalog.ErrorCodeOf(err) != catalog.CodeNotFound {
		return RegistrySnapshotReference{}, err
	}
	input, err := m.selections.ReadRegistryBuildInputs(ctx, m.tenant, m.host)
	if err != nil {
		return RegistrySnapshotReference{}, err
	}
	members := make([]RegistryMember, 0, len(input.Selections))
	proofs := make([]catalog.RegistryDefinition, 0, len(input.Selections))
	var total int
	for _, selection := range input.Selections {
		definition, err := m.readDefinition(ctx, selection.ListingID, selection.ReleaseID, selection.RepresentationID)
		if err != nil {
			return RegistrySnapshotReference{}, err
		}
		if definition.Digest != selection.Digest {
			return RegistrySnapshotReference{}, catalog.E(catalog.CodePublicationNotReady, "Registry selection no longer matches its sealed definition")
		}
		total += len(definition.Definition)
		if total > MaxPublicationDocumentBytes {
			return RegistrySnapshotReference{}, catalog.E(catalog.CodeWorkLimitExceeded, "selected Registry definitions exceed the publication byte limit")
		}
		members = append(members, registryMember(definition))
		proofs = append(proofs, definition)
	}
	slices.SortFunc(members, func(a, b RegistryMember) int { return strings.Compare(a.Name, b.Name) })
	for index := 1; index < len(members); index++ {
		if members[index-1].Name == members[index].Name {
			return RegistrySnapshotReference{}, catalog.E(catalog.CodePublicationNotReady, "more than one selected release uses the same Registry name")
		}
	}
	at := m.clock.Now().UTC().Truncate(time.Microsecond)
	// Use the Job ID as candidate identity so an uncertain retry cannot
	// create a different generation for the same admitted Job.
	snapshot := RegistrySnapshot{ID: job.ID, TenantID: m.tenant, Host: m.host, Audience: AudienceAnonymous, RegistryProfile: RegistryPublicationProfile, Generation: input.Generation, State: SnapshotCandidate, Members: members, CreatedAt: at}
	raw, err := json.Marshal(snapshot.Members)
	if err != nil {
		return RegistrySnapshotReference{}, catalog.Wrap(catalog.CodeInternal, "encode Registry membership", err)
	}
	snapshot.ETag = fmt.Sprintf(`"%x"`, sha256.Sum256(raw))
	facts := map[string]any{"host": m.host, "generation": snapshot.Generation, "registryProfile": RegistryPublicationProfile, "entryCount": len(members), "jobId": job.ID, "jobAttempt": job.Attempt, "initiator": job.Initiator}
	id, err := m.ids.New(at)
	if err != nil {
		return RegistrySnapshotReference{}, catalog.Wrap(catalog.CodeInternal, "create Registry candidate audit identifier", err)
	}
	execution := audit.ExecutionFrom(ctx)
	execution.AuthorizationDigest = ""
	record, err := audit.NewRecord(id, m.tenant, audit.Principal{ID: audit.PrincipalIDCatalogWorker, Type: audit.PrincipalServiceExecutor}, audit.ActionRegistryCandidateCreated, "publication_snapshot", snapshot.ID, "", execution, facts, at)
	if err != nil {
		return RegistrySnapshotReference{}, catalog.Wrap(catalog.CodeInternal, "construct Registry candidate evidence", err)
	}
	if err = m.selections.InsertRegistryCandidate(ctx, snapshot, m.domain, input.Selections, proofs, record); err != nil {
		return RegistrySnapshotReference{}, err
	}
	return registrySnapshotRef(snapshot), nil
}

func (m *RegistryManager) SnapshotReference(ctx context.Context, id string) (RegistrySnapshotReference, error) {
	ctx = identity.WithPermissionContext(ctx)
	actor, err := identity.RequirePermission(ctx, "publication.read", "")
	if err != nil {
		return RegistrySnapshotReference{}, catalog.PermissionError("current publication read permission is required", err)
	}
	if actor.TenantID != m.tenant {
		return RegistrySnapshotReference{}, catalog.E(catalog.CodeNotFound, "Registry host was not found")
	}
	if id != "active" && !identity.ValidTenantID(id) {
		return RegistrySnapshotReference{}, catalog.E(catalog.CodeInvalidArgument, "Registry snapshot identity is invalid")
	}
	snapshot, err := m.selections.ReadRegistrySnapshot(ctx, m.tenant, m.host, id)
	if err != nil {
		return RegistrySnapshotReference{}, err
	}
	return registrySnapshotRef(snapshot), nil
}

// Transition rechecks every retained definition and delegates one atomic
// expected-pointer transition. Activation may not replace another generation
// unnoticed; the caller supplies the observed active identity, or empty.
func (m *RegistryManager) Transition(ctx context.Context, id, expectedActive, etag, command, reason string) (RegistrySnapshotReference, error) {
	ctx = identity.WithPermissionContext(ctx)
	permission, action := identity.Permission("publication.activate"), audit.ActionRegistryActivated
	var state SnapshotState
	switch command {
	case "activate":
		state = SnapshotCandidate
	case "rollback":
		permission, action, state = "publication.rollback", audit.ActionRegistryRolledBack, SnapshotRetired
	case "unpublish":
		permission, action, state = "publication.unpublish", audit.ActionRegistryUnpublished, SnapshotActive
	default:
		return RegistrySnapshotReference{}, catalog.E(catalog.CodeInvalidArgument, "Registry transition is invalid")
	}
	actor, err := identity.RequirePermission(ctx, permission, "")
	if err != nil {
		return RegistrySnapshotReference{}, catalog.PermissionError("current Registry publication permission is required", err)
	}
	if actor.TenantID != m.tenant {
		return RegistrySnapshotReference{}, catalog.E(catalog.CodeNotFound, "Registry host was not found")
	}
	if !identity.ValidTenantID(id) || expectedActive != "" && !identity.ValidTenantID(expectedActive) || strings.TrimSpace(reason) == "" {
		return RegistrySnapshotReference{}, catalog.E(catalog.CodeInvalidArgument, "Registry transition requires exact identities and a reason")
	}
	snapshot, err := m.selections.ReadRegistrySnapshot(ctx, m.tenant, m.host, id)
	if err != nil {
		return RegistrySnapshotReference{}, err
	}
	if snapshot.State != state {
		return RegistrySnapshotReference{}, catalog.E(catalog.CodeInvalidTransition, "Registry snapshot state does not permit this transition")
	}
	if etag != snapshot.ETag || command == "unpublish" && expectedActive != snapshot.ID {
		return RegistrySnapshotReference{}, catalog.E(catalog.CodePreconditionFailed, "Registry publication precondition does not match")
	}
	var proofs []catalog.RegistryDefinition
	if command != "unpublish" {
		input, err := m.selections.ReadRegistryBuildInputs(ctx, m.tenant, m.host)
		if err != nil {
			return RegistrySnapshotReference{}, err
		}
		if len(input.Selections) != len(snapshot.Members) {
			return RegistrySnapshotReference{}, catalog.E(catalog.CodePublicationNotReady, "Registry selections changed after construction")
		}
		byRelease := map[string]RegistrySelection{}
		for _, selection := range input.Selections {
			byRelease[selection.ReleaseID] = selection
		}
		for _, member := range snapshot.Members {
			selection, ok := byRelease[member.ReleaseID]
			if !ok || selection.RepresentationID != member.RepresentationID || selection.Digest != member.Digest {
				return RegistrySnapshotReference{}, catalog.E(catalog.CodePublicationNotReady, "Registry selections changed after construction")
			}
			definition, err := m.readDefinition(ctx, selection.ListingID, member.ReleaseID, member.RepresentationID)
			if err != nil {
				return RegistrySnapshotReference{}, err
			}
			if definition.Digest != member.Digest || definition.ListingRevisionID != member.ListingRevisionID || definition.VersionRevisionID != member.VersionRevisionID || !bytes.Equal(definition.Definition, member.Definition) {
				return RegistrySnapshotReference{}, catalog.E(catalog.CodePublicationNotReady, "Registry member differs from the current eligible definition")
			}
			proofs = append(proofs, definition)
		}
	}
	facts := map[string]any{"host": m.host, "generation": snapshot.Generation, "registryProfile": RegistryPublicationProfile}
	record, err := m.selectionAudit(ctx, actor, action, "publication_snapshot", snapshot.ID, reason, facts)
	if err != nil {
		return RegistrySnapshotReference{}, err
	}
	if err = m.selections.TransitionRegistrySnapshot(ctx, snapshot, m.domain, expectedActive, proofs, record); err != nil {
		return RegistrySnapshotReference{}, err
	}
	if command == "unpublish" {
		snapshot.State = SnapshotRetired
	} else {
		snapshot.State = SnapshotActive
	}
	return registrySnapshotRef(snapshot), nil
}
