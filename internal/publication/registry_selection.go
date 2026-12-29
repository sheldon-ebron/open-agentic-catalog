package publication

import (
	"context"
	"errors"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
)

// RegistrySelection binds one Listing on an exact Registry host. A removed
// selection keeps its revision and prior binding to reject stale writes.
type RegistrySelection struct {
	ListingID        string `json:"listingId"`
	ReleaseID        string `json:"releaseId,omitempty"`
	RepresentationID string `json:"representationId,omitempty"`
	Digest           string `json:"digest,omitempty"`
	Revision         int64  `json:"revision"`
	Selected         bool   `json:"selected"`
}

type RegistrySelectionPreview struct {
	Definition catalog.RegistryDefinition `json:"distribution"`
	Selection  RegistrySelection          `json:"selection"`
}

type RegistryDefinitionReader interface {
	RegistryDefinitionForPublication(ctx context.Context, tenant, domain, releaseID, representationID string) (catalog.RegistryDefinition, error)
}

// RegistrySelectionStore keeps selection revision and evidence in one write.
// Guards recheck the short-lived eligibility proof before save or disclosure.
type RegistrySelectionStore interface {
	PreviewRegistrySelection(context.Context, string, string, catalog.RegistryDefinition, audit.Record) (RegistrySelection, error)
	SaveRegistrySelection(context.Context, string, string, RegistrySelection, catalog.RegistryDefinition, audit.Record) (RegistrySelection, error)
}

// RegistryManager binds Registry publication operations to one configured
// tenant, anonymous host and approved publisher domain.
type RegistryManager struct {
	tenant, host, domain string
	definitions          RegistryDefinitionReader
	selections           RegistryLifecycleStore
	limiter              *ConstructionLimiter
	clock                interface{ Now() time.Time }
	ids                  interface {
		New(time.Time) (string, error)
	}
}

func NewRegistryManager(tenant, host, domain string, definitions RegistryDefinitionReader, selections RegistryLifecycleStore, clock interface{ Now() time.Time }, ids interface {
	New(time.Time) (string, error)
}) (*RegistryManager, error) {
	if !identity.ValidTenantID(tenant) || host == "" || domain == "" || definitions == nil || selections == nil || clock == nil || ids == nil {
		return nil, errors.New("registry publication requires an exact host, tenant, domain and durable selection store")
	}
	return &RegistryManager{tenant: tenant, host: host, domain: domain, definitions: definitions, selections: selections, limiter: NewConstructionLimiter(), clock: clock, ids: ids}, nil
}

func (m *RegistryManager) PreviewSelection(ctx context.Context, listing, release, representation string) (RegistrySelectionPreview, error) {
	ctx, actor, err := m.requireSelectionAuthority(ctx)
	if err != nil {
		return RegistrySelectionPreview{}, err
	}
	definition, err := m.readDefinition(ctx, listing, release, representation)
	if err != nil {
		return RegistrySelectionPreview{}, err
	}
	record, err := m.selectionAudit(ctx, actor, audit.ActionRegistrySelectionPreviewed, "version_revision", definition.VersionRevisionID, "", map[string]any{"host": m.host, "releaseId": definition.ReleaseID, "representationId": definition.RepresentationID, "digest": definition.Digest})
	if err != nil {
		return RegistrySelectionPreview{}, err
	}
	selection, err := m.selections.PreviewRegistrySelection(ctx, m.host, m.domain, definition, record)
	if err != nil {
		return RegistrySelectionPreview{}, err
	}
	return RegistrySelectionPreview{Definition: definition, Selection: selection}, nil
}

func (m *RegistryManager) SaveSelection(ctx context.Context, input RegistrySelection) (RegistrySelection, error) {
	ctx, actor, err := m.requireSelectionAuthority(ctx)
	if err != nil {
		return RegistrySelection{}, err
	}
	if !identity.ValidTenantID(input.ListingID) || !identity.ValidTenantID(input.ReleaseID) || !identity.ValidTenantID(input.RepresentationID) || input.Revision < 0 {
		return RegistrySelection{}, catalog.E(catalog.CodeInvalidArgument, "Registry selection requires an exact binding and revision")
	}
	var definition catalog.RegistryDefinition
	if input.Selected {
		definition, err = m.readDefinition(ctx, input.ListingID, input.ReleaseID, input.RepresentationID)
		if err != nil {
			return RegistrySelection{}, err
		}
		if input.Digest != definition.Digest {
			return RegistrySelection{}, catalog.E(catalog.CodePreconditionFailed, "Registry selection digest does not match the sealed distribution")
		}
	}
	facts, err := audit.Facts(struct {
		Host             string `json:"host"`
		ReleaseID        string `json:"releaseId"`
		RepresentationID string `json:"representationId"`
		Digest           string `json:"digest"`
		Selected         bool   `json:"selected"`
		Revision         int64  `json:"revision"`
	}{m.host, input.ReleaseID, input.RepresentationID, input.Digest, input.Selected, input.Revision + 1})
	if err != nil {
		return RegistrySelection{}, catalog.Wrap(catalog.CodeInternal, "encode Registry selection facts", err)
	}
	record, err := m.selectionAudit(ctx, actor, audit.ActionRegistrySelectionChanged, "catalog_listing", input.ListingID, "", facts)
	if err != nil {
		return RegistrySelection{}, err
	}
	return m.selections.SaveRegistrySelection(ctx, m.host, m.domain, input, definition, record)
}

func (m *RegistryManager) requireSelectionAuthority(ctx context.Context) (context.Context, identity.Actor, error) {
	ctx = identity.WithPermissionContext(ctx)
	actor, err := identity.RequirePermission(ctx, "publication.generate", "")
	if err != nil {
		return ctx, identity.Actor{}, catalog.PermissionError("current tenant publication generation permission is required", err)
	}
	if actor.TenantID != m.tenant {
		return ctx, identity.Actor{}, catalog.E(catalog.CodeNotFound, "Registry publication host was not found")
	}
	return ctx, actor, nil
}

func (m *RegistryManager) readDefinition(ctx context.Context, listing, release, representation string) (catalog.RegistryDefinition, error) {
	definition, err := m.definitions.RegistryDefinitionForPublication(ctx, m.tenant, m.domain, release, representation)
	if err != nil {
		return catalog.RegistryDefinition{}, err
	}
	if definition.ListingID != listing || validateRegistryMember(registryMember(definition)) != nil {
		return catalog.RegistryDefinition{}, catalog.E(catalog.CodePublicationNotReady, "sealed distribution cannot be published through this Registry")
	}
	return definition, nil
}

func registryMember(d catalog.RegistryDefinition) RegistryMember {
	return RegistryMember{Name: d.Name, Version: d.Version, ReleaseID: d.ReleaseID, ListingRevisionID: d.ListingRevisionID, VersionRevisionID: d.VersionRevisionID, RepresentationID: d.RepresentationID, Digest: d.Digest, Definition: d.Definition}
}

func (m *RegistryManager) selectionAudit(ctx context.Context, actor identity.Actor, action, targetType, targetID, reason string, facts map[string]any) (audit.Record, error) {
	at := m.clock.Now()
	id, err := m.ids.New(at)
	if err != nil {
		return audit.Record{}, catalog.Wrap(catalog.CodeInternal, "create Registry publication audit identity", err)
	}
	execution := audit.ExecutionFrom(ctx)
	if execution.AuthorizationDigest == "" {
		execution.AuthorizationDigest = actor.AuthorizationDigest()
	}
	principal := audit.Principal{ID: actor.MembershipID, Type: audit.PrincipalCatalogMembership, ActorType: string(actor.ActorType), RealmID: actor.RealmID}
	record, err := audit.NewRecord(id, m.tenant, principal, action, targetType, targetID, reason, execution, facts, at)
	if err != nil {
		return audit.Record{}, catalog.Wrap(catalog.CodeInternal, "construct Registry publication audit record", err)
	}
	return record, nil
}
