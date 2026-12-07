// Metadata preview binds exact candidate reads and emits bounded private-plan summaries.
package main

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jsondoc"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/safeerr"
)

// The preview budget includes Unicode escapes for both sides of every term difference.
const metadataMaxPreviewBytes = 2 << 20

// metadataContextError maps the shared work context to fixed safe cancellation/deadline diagnostics.
func metadataContextError(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return safeerr.New("metadata: DEADLINE_EXCEEDED")
	}
	if ctx.Err() != nil {
		return safeerr.New("metadata: CANCELLED")
	}
	return nil
}

// metadataGET sends one bounded GET using the caller's origin-bound credential snapshot and shared context.
func metadataGET(ctx context.Context, session *remoteSession, path string) (remoteEnvelope, error) {
	if err := metadataContextError(ctx); err != nil {
		return remoteEnvelope{}, err
	}
	response, err := exchangeRemote(ctx, session.client, remoteOptions{path: path, expectedStatus: http.StatusOK, maxResponseBytes: metadataMaxResponseBytes}, session.origin, session.token)
	if canceled := metadataContextError(ctx); canceled != nil {
		return response, canceled
	}
	var problem remoteAPIError
	if errors.As(err, &problem) {
		return remoteEnvelope{}, safeerr.New("metadata: required Catalog read failed; check current access and Listing availability")
	}
	return response, err
}

// decodeMetadataResponse checks syntax and required fields, then decodes exact-case read projections while allowing unrelated API members.
func decodeMetadataResponse(raw []byte, target any, required ...string) error {
	_, ok := metadataObject(raw, required...)
	if !ok || jsondoc.Validate(raw) != nil || jsonv2.Unmarshal(raw, target, json.DefaultOptionsV1(), jsonv2.MatchCaseInsensitiveNames(false)) != nil {
		return safeerr.New("metadata: API response has invalid or missing consumed fields")
	}
	return nil
}

// metadataReadPrincipal requires full identity and exact-Namespace read/content authority plus the OAuth read ceiling, never write scope.
func metadataReadPrincipal(ctx context.Context, session *remoteSession, namespace string) (remotePrincipal, error) {
	var self struct {
		remotePrincipal
		Permissions      []identity.Permission                `json:"permissions"`
		NamespaceGrants  []identity.NamespacePermissionAccess `json:"namespaceGrants"`
		ScopeEnforcement *bool                                `json:"scopeEnforcement"`
		Scopes           []string                             `json:"scopes"`
	}
	fail := safeerr.New("metadata: preview requires a full principal, exact-Namespace read/read_content authority and catalog.read scope when enforced")
	response, err := metadataGET(ctx, session, "/api/v1/me?namespaceId="+url.QueryEscape(namespace))
	if err != nil {
		return self.remotePrincipal, err
	}
	if decodeMetadataResponse(response.Data, &self, "tenantId", "realmId", "membershipId", "subject", "scopeEnforcement") != nil {
		return self.remotePrincipal, fail
	}
	p := self.remotePrincipal
	if !canonicalMetadataID(p.TenantID) || !canonicalMetadataID(p.RealmID) || !canonicalMetadataID(p.MembershipID) || p.Subject == "" || len(p.Subject) > 512 || !utf8.ValidString(p.Subject) || strings.ContainsRune(p.Subject, 0) || self.ScopeEnforcement == nil {
		return p, fail
	}
	permissions := slices.Clone(self.Permissions)
	for _, grant := range self.NamespaceGrants {
		if grant.NamespaceID == namespace {
			permissions = append(permissions, grant.Permissions...)
		}
	}
	if !slices.Contains(permissions, "resource.read") || !slices.Contains(permissions, "resource.read_content") || *self.ScopeEnforcement && !slices.Contains(self.Scopes, "catalog.read") {
		return p, fail
	}
	return p, nil
}

// metadataReadListing checks exact Listing identity, its current candidate and revision ETag; callers bind tenant and unchanged base.
func metadataReadListing(ctx context.Context, session *remoteSession, id string) (catalog.CatalogListing, string, error) {
	var listing catalog.CatalogListing
	response, err := metadataGET(ctx, session, "/api/v1/catalog-listings/"+id)
	if err != nil {
		return listing, "", err
	}
	if decodeMetadataResponse(response.Data, &listing, "id", "tenantId", "namespaceId", "resourceId", "candidateRevisionId", "revision") != nil || listing.ID != id || !canonicalMetadataID(listing.TenantID) || !canonicalMetadataID(listing.NamespaceID) || !canonicalMetadataID(listing.ResourceID) || !canonicalMetadataID(listing.CandidateRevisionID) || !importETag(response.Meta.ETag, listing.Revision) {
		return listing, "", safeerr.New("metadata: exact Listing requires valid identity, current candidate and ETag")
	}
	return listing, response.Meta.ETag, nil
}

// decodeMetadataCandidate verifies strict controls and the unchanged domain digest.
// Only omitted empty shapes from ordinary creation/adoption are restored;
// present metadata, numeric tokens and references are never repaired.
func decodeMetadataCandidate(raw []byte) (catalog.ListingRevision, error) {
	type candidate catalog.ListingRevision
	var wire candidate
	fail := safeerr.New("metadata: current candidate has invalid metadata or digest")
	fields, present := metadataObject(raw, "id", "tenantId", "listingId", "versionRevisionId", "displayName", "description", "publisherId", "visibility", "digest")
	if !present || jsondoc.DecodeNumbers(raw, &wire) != nil {
		return catalog.ListingRevision{}, fail
	}
	revision := catalog.ListingRevision(wire)
	if catalog.ValidateListingRevisionDigest(revision) == nil {
		return revision, nil
	}
	if _, present := fields["tags"]; !present {
		revision.Tags = []string{}
	}
	if _, present := fields["categories"]; !present {
		revision.Categories = []string{}
	}
	if _, present := fields["representativeQueries"]; !present {
		revision.RepresentativeQueries = []string{}
	}
	// Adoption normalizes discovery arrays but retains nil relationships.
	if catalog.ValidateListingRevisionDigest(revision) == nil {
		return revision, nil
	}
	if _, present := fields["relationships"]; !present {
		revision.Relationships = []catalog.Relationship{}
	}
	if catalog.ValidateListingRevisionDigest(revision) == nil {
		return revision, nil
	}
	if _, present := fields["extensions"]; !present {
		revision.Extensions = map[string]any{}
		if catalog.ValidateListingRevisionDigest(revision) == nil {
			return revision, nil
		}
	}
	return catalog.ListingRevision{}, fail
}

// previewMetadata requires canonical IDs and a normalized operation.
// It verifies read authority, exact candidates and unchanged bases without mutation, keys or persistence.
// Callers must discard a partial plan on error or cancellation.
func previewMetadata(ctx context.Context, session *remoteSession, ids []string, operation metadataOperation) (metadataPlan, error) {
	plan := metadataPlan{Format: 1, Origin: session.origin, Operation: operation, Items: []metadataItem{}}
	normalized, err := normalizeMetadataSelection(ids)
	if err != nil || !slices.Equal(normalized, ids) {
		return plan, safeerr.New("metadata: preview requires a canonical finite selection")
	}
	// Validate the normalized operation before making any request.
	var op metadataOperation
	switch operation.Mode {
	case "add":
		op, err = normalizeMetadataOperation(operation.Tags, nil, operation.Categories, nil)
	case "remove":
		op, err = normalizeMetadataOperation(nil, operation.Tags, nil, operation.Categories)
	default:
		return plan, safeerr.New("metadata: invalid correction mode")
	}
	if err != nil || !slices.Equal(op.Tags, operation.Tags) || !slices.Equal(op.Categories, operation.Categories) {
		return plan, safeerr.New("metadata: preview requires normalized correction terms")
	}
	response, err := metadataGET(ctx, session, "/api/v1/capabilities")
	if err != nil {
		return plan, err
	}
	var caps struct {
		Limits struct {
			RequestBodyBytes int64 `json:"requestBodyBytes"`
		} `json:"limits"`
	}
	if decodeMetadataResponse(response.Data, &caps, "limits") != nil || caps.Limits.RequestBodyBytes < 1 {
		return plan, safeerr.New("metadata: API must advertise a positive request byte budget")
	}
	requestLimit := min(int64(metadataMaxRequestBytes), caps.Limits.RequestBodyBytes)
	for _, id := range ids {
		if err := metadataContextError(ctx); err != nil {
			return plan, err
		}
		listing, etag, err := metadataReadListing(ctx, session, id)
		if err != nil {
			return plan, err
		}
		principal, err := metadataReadPrincipal(ctx, session, listing.NamespaceID)
		if err != nil {
			return plan, err
		}
		if len(plan.Items) == 0 {
			plan.Principal = principal
		}
		if principal != plan.Principal || listing.TenantID != principal.TenantID {
			return plan, safeerr.New("metadata: selected Listing or current principal changed identity")
		}
		response, err := metadataGET(ctx, session, "/api/v1/listing-revisions/"+listing.CandidateRevisionID)
		if err != nil {
			return plan, err
		}
		revision, decodeErr := decodeMetadataCandidate(response.Data)
		if decodeErr != nil || revision.ID != listing.CandidateRevisionID || revision.TenantID != principal.TenantID || revision.ListingID != id || !canonicalMetadataID(revision.VersionRevisionID) {
			return plan, safeerr.New("metadata: exact current candidate failed identity or semantic digest validation")
		}
		again, nextETag, err := metadataReadListing(ctx, session, id)
		if err != nil {
			return plan, err
		}
		if again.ID != listing.ID || again.TenantID != listing.TenantID || again.NamespaceID != listing.NamespaceID || again.ResourceID != listing.ResourceID || again.CandidateRevisionID != listing.CandidateRevisionID || again.CurrentReleaseID != listing.CurrentReleaseID || again.Revision != listing.Revision || nextETag != etag {
			return plan, safeerr.New("metadata: Listing changed during preview; create a fresh plan")
		}
		item, err := prepareMetadataItem(listing, revision, etag, operation)
		if err != nil {
			return plan, err
		}
		if !item.IsNoOp {
			body, err := json.Marshal(item.ProposedRequest)
			if err != nil || int64(len(body)) > requestLimit {
				return plan, safeerr.New("metadata: proposed request exceeds the client or advertised server byte budget")
			}
		}
		plan.Items = append(plan.Items, item)
	}
	if _, err := encodeMetadataPlan(plan); err != nil {
		return plan, err
	}
	return plan, metadataContextError(ctx)
}

// encodeMetadataPreview includes the checked absolute destination in a bounded terminal-safe summary.
// The caller must publish the plan before emitting these bytes.
func encodeMetadataPreview(plan metadataPlan, planFile string) ([]byte, error) {
	if planFile == "" || !utf8.ValidString(planFile) || strings.ContainsRune(planFile, 0) {
		return nil, safeerr.New("metadata: preview requires a valid saved-plan location")
	}
	type item struct {
		ListingID   string       `json:"listingId"`
		NamespaceID string       `json:"namespaceId"`
		ResourceID  string       `json:"resourceId"`
		Base        metadataBase `json:"base"`
		IsNoOp      bool         `json:"isNoOp"`
		Diff        metadataDiff `json:"diff"`
	}
	report := struct {
		Format     int    `json:"format"`
		PlanDigest string `json:"planDigest"`
		PlanFile   string `json:"planFile"`
		Selected   int    `json:"selected"`
		Changed    int    `json:"changed"`
		NoOp       int    `json:"noOp"`
		Items      []item `json:"items"`
	}{Format: 1, PlanFile: planFile, Selected: len(plan.Items), Items: []item{}}
	if err := validateMetadataPlan(plan); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(plan)
	if err != nil {
		return nil, safeerr.New("metadata: cannot encode preview")
	}
	report.PlanDigest = importDigest(payload)
	for _, entry := range plan.Items {
		report.Items = append(report.Items, item{entry.ListingID, entry.NamespaceID, entry.ResourceID, entry.Base, entry.IsNoOp, entry.Diff})
		if entry.IsNoOp {
			report.NoOp++
		} else {
			report.Changed++
		}
	}
	raw, err := remoteJSON(report)
	if err != nil || len(raw)+1 > metadataMaxPreviewBytes {
		return nil, safeerr.New("metadata: preview exceeds its encoded byte budget")
	}
	return append(raw, '\n'), nil
}
