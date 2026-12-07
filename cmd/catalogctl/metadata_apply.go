// Metadata execution sends sequential existing Listing commands and recovers only original command bindings.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/safeerr"
)

// metadataReplayWindow is the existing conservative client cutoff used by importReplayAllowed.
const metadataReplayWindow = 24*time.Hour - time.Minute

// metadataPostDispatchPersistenceTimeout bounds evidence persistence after a response, even if the invocation was cancelled.
const metadataPostDispatchPersistenceTimeout = 5 * time.Second

// metadataMutationContext rechecks age after durable intent and cannot extend the original attempt's cutoff.
func metadataMutationContext(ctx context.Context, first time.Time) (context.Context, context.CancelFunc, error) {
	fail := safeerr.New("metadata: original command is outside its conservative replay window")
	if !importReplayAllowed(first, time.Now()) {
		return nil, nil, fail
	}
	commandCtx, cancel := context.WithDeadline(ctx, first.Add(metadataReplayWindow))
	if commandCtx.Err() != nil {
		cancel()
		return nil, nil, fail
	}
	return commandCtx, cancel, nil
}

// metadataPostDispatchSave preserves acknowledged or unresolved post-dispatch evidence without extending an invocation indefinitely.
// It is intentionally not used before a POST: pre-dispatch cancellation must prevent dispatch.
func metadataPostDispatchSave(ctx context.Context, state *metadataStateFile, receipt metadataReceipt, plan metadataPlanFile) error {
	persistenceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), metadataPostDispatchPersistenceTimeout)
	defer cancel()
	return state.save(persistenceCtx, receipt, plan)
}

// metadataExecutionPreflight uses exact-Namespace grants and current OAuth ceilings, not navigation permissions.
func metadataExecutionPreflight(ctx context.Context, session *remoteSession, plan metadataPlanFile, item metadataItem, edit bool) (int64, error) {
	fail := safeerr.New("metadata: current origin, principal, Namespace authority or OAuth ceiling does not admit this command")
	if session.origin != plan.Plan.Origin {
		return 0, fail
	}
	if !edit {
		principal, err := metadataReadPrincipal(ctx, session, item.NamespaceID)
		if err != nil {
			return 0, err
		}
		if principal != plan.Plan.Principal {
			return 0, fail
		}
	}
	if edit {
		var self struct {
			remotePrincipal
			Permissions      []identity.Permission                `json:"permissions"`
			NamespaceGrants  []identity.NamespacePermissionAccess `json:"namespaceGrants"`
			ScopeEnforcement *bool                                `json:"scopeEnforcement"`
			Scopes           []string                             `json:"scopes"`
		}
		response, err := metadataGET(ctx, session, "/api/v1/me?namespaceId="+url.QueryEscape(item.NamespaceID))
		if err != nil {
			return 0, err
		}
		if decodeMetadataResponse(response.Data, &self, "tenantId", "realmId", "membershipId", "subject", "scopeEnforcement") != nil || self.remotePrincipal != plan.Plan.Principal || self.ScopeEnforcement == nil {
			return 0, fail
		}
		permissions := slices.Clone(self.Permissions)
		for _, grant := range self.NamespaceGrants {
			if grant.NamespaceID == item.NamespaceID {
				permissions = append(permissions, grant.Permissions...)
			}
		}
		for _, required := range []identity.Permission{"resource.read", "resource.read_content", "resource.edit"} {
			if !slices.Contains(permissions, required) {
				return 0, fail
			}
		}
		if *self.ScopeEnforcement && (!slices.Contains(self.Scopes, "catalog.read") || !slices.Contains(self.Scopes, "catalog.write")) {
			return 0, fail
		}
	}
	var caps struct {
		Limits struct {
			RequestBodyBytes int64 `json:"requestBodyBytes"`
		} `json:"limits"`
	}
	response, err := metadataGET(ctx, session, "/api/v1/capabilities")
	if err != nil {
		return 0, err
	}
	if decodeMetadataResponse(response.Data, &caps, "limits") != nil || caps.Limits.RequestBodyBytes < 1 {
		return 0, safeerr.New("metadata: API must advertise a positive request byte budget")
	}
	return min(int64(metadataMaxRequestBytes), caps.Limits.RequestBodyBytes), nil
}

// metadataVerifyBase rechecks exact frozen candidates and recomputes the planned change without rebasing.
func metadataVerifyBase(ctx context.Context, session *remoteSession, plan metadataPlanFile, item metadataItem) error {
	fail := safeerr.New("metadata: frozen Listing base changed; create a separate new preview rather than rebase")
	listing, etag, err := metadataReadListing(ctx, session, item.ListingID)
	if err != nil {
		return err
	}
	if listing.TenantID != plan.Plan.Principal.TenantID || listing.NamespaceID != item.NamespaceID || listing.ResourceID != item.ResourceID || listing.CandidateRevisionID != item.Base.CandidateRevisionID || etag != item.Base.ListingETag {
		return fail
	}
	response, err := metadataGET(ctx, session, "/api/v1/listing-revisions/"+item.Base.CandidateRevisionID)
	if err != nil {
		return err
	}
	revision, err := decodeMetadataCandidate(response.Data)
	if err != nil || revision.ID != item.Base.CandidateRevisionID || revision.ListingID != item.ListingID || revision.TenantID != plan.Plan.Principal.TenantID || revision.Digest != item.Base.CandidateDigest {
		return fail
	}
	prepared, err := prepareMetadataItem(listing, revision, etag, plan.Plan.Operation)
	if err != nil {
		return err
	}
	expected, err := json.Marshal(item)
	if err != nil {
		return fail
	}
	actual, err := json.Marshal(prepared)
	if err != nil {
		return fail
	}
	if string(expected) != string(actual) {
		return fail
	}
	again, nextETag, err := metadataReadListing(ctx, session, item.ListingID)
	if err != nil {
		return err
	}
	if again.ID != listing.ID || again.TenantID != listing.TenantID || again.NamespaceID != listing.NamespaceID || again.ResourceID != listing.ResourceID || again.CandidateRevisionID != listing.CandidateRevisionID || again.CurrentReleaseID != listing.CurrentReleaseID || nextETag != etag {
		return fail
	}
	return nil
}

// metadataResultMatches verifies every writable field under the service's exact-number digest semantics.
// Empty omitted arrays/maps retain the already validated result's nil/empty shape, not different values.
func metadataResultMatches(revision catalog.ListingRevision, input *catalog.CreateListingRevisionInput) bool {
	if input == nil {
		return false
	}
	expected := catalog.ListingRevision{Digest: revision.Digest, VersionRevisionID: input.VersionRevisionID, DisplayName: input.DisplayName, Description: input.Description, Tags: input.Tags, Categories: input.Categories, RepresentativeQueries: input.RepresentativeQueries, PublisherID: input.PublisherID, DocumentationURL: input.DocumentationURL, SupportURL: input.SupportURL, License: input.License, TermsURL: input.TermsURL, Visibility: input.Visibility, Relationships: input.Relationships, Extensions: input.Extensions}
	if len(expected.Tags) == 0 && len(revision.Tags) == 0 {
		expected.Tags = revision.Tags
	}
	if len(expected.Categories) == 0 && len(revision.Categories) == 0 {
		expected.Categories = revision.Categories
	}
	if len(expected.RepresentativeQueries) == 0 && len(revision.RepresentativeQueries) == 0 {
		expected.RepresentativeQueries = revision.RepresentativeQueries
	}
	if len(expected.Relationships) == 0 && len(revision.Relationships) == 0 {
		expected.Relationships = revision.Relationships
	}
	if len(expected.Extensions) == 0 && len(revision.Extensions) == 0 {
		expected.Extensions = revision.Extensions
	}
	return catalog.ValidateListingRevisionDigest(revision) == nil && catalog.ValidateListingRevisionDigest(expected) == nil
}

// metadataAcknowledge accepts only an exact immutable result and its consistent Listing/ETag projection.
func metadataAcknowledge(plan metadataPlanFile, item metadataItem, response remoteEnvelope) (*metadataAcknowledgement, error) {
	fail := safeerr.New("metadata: command result failed exact identity, digest, metadata or ETag verification")
	fields, ok := metadataObject(response.Data, "listing", "revision")
	if !ok {
		return nil, fail
	}
	var listing catalog.CatalogListing
	if decodeMetadataResponse(fields["listing"], &listing, "id", "tenantId", "namespaceId", "resourceId", "candidateRevisionId", "revision") != nil {
		return nil, fail
	}
	revision, err := decodeMetadataCandidate(fields["revision"])
	if err != nil || listing.ID != item.ListingID || listing.TenantID != plan.Plan.Principal.TenantID || listing.NamespaceID != item.NamespaceID || listing.ResourceID != item.ResourceID || !canonicalMetadataID(revision.ID) || revision.TenantID != listing.TenantID || revision.ListingID != item.ListingID || listing.CandidateRevisionID != revision.ID || !importETag(response.Meta.ETag, listing.Revision) || !metadataValidETag(response.Meta.ETag) || !metadataResultMatches(revision, item.ProposedRequest) || !metadataAckFollowsBase(item, revision.ID, response.Meta.ETag) {
		return nil, fail
	}
	return &metadataAcknowledgement{ListingRevisionID: revision.ID, ListingRevisionDigest: revision.Digest, ListingETag: response.Meta.ETag}, nil
}

// metadataVerifyAcknowledged reads the retained exact result, not the current candidate or replay window.
func metadataVerifyAcknowledged(ctx context.Context, session *remoteSession, plan metadataPlanFile, item metadataItem, command metadataCommandRecord) error {
	response, err := metadataGET(ctx, session, "/api/v1/listing-revisions/"+command.Ack.ListingRevisionID)
	if err != nil {
		return err
	}
	revision, err := decodeMetadataCandidate(response.Data)
	if err != nil || revision.ID != command.Ack.ListingRevisionID || revision.Digest != command.Ack.ListingRevisionDigest || revision.ListingID != item.ListingID || revision.TenantID != plan.Plan.Principal.TenantID || !metadataResultMatches(revision, item.ProposedRequest) {
		return safeerr.New("metadata: retained acknowledged result could not be verified")
	}
	return nil
}

// metadataStopReason maps context termination to code-owned report diagnostics without API text.
func metadataStopReason(ctx context.Context, fallback string) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "DEADLINE_EXCEEDED"
	}
	if ctx.Err() != nil {
		return "CANCELLED"
	}
	return fallback
}

// executeMetadata holds no transport retry loop: each selected item is visited once in order.
// The caller owns the session, original locked receipt and invocation-wide deadline.
func executeMetadata(ctx context.Context, session *remoteSession, plan metadataPlanFile, receipt *metadataReceipt, state *metadataStateFile) (report metadataExecutionReport, resultErr error) {
	report = newMetadataExecutionReport(plan, *receipt)
	defer report.summarize()
	stop := func(index int, reason string) error {
		report.Stop = &metadataExecutionStop{ReasonCode: metadataStopReason(ctx, reason)}
		if index >= 0 {
			report.Stop.ListingID = report.Items[index].ListingID
			if report.Items[index].Disposition != "uncertain" && report.Items[index].Disposition != "failed" {
				report.Items[index].Disposition = "refused"
			}
		}
		return safeerr.New("metadata: execution stopped; inspect the report and original receipt before recovery")
	}
	commandIndex := 0
	for i, item := range plan.Plan.Items {
		if ctx.Err() != nil {
			return report, stop(-1, "CANCELLED")
		}
		if state.checkPrevious() != nil || state.checkPlan(plan) != nil {
			return report, stop(i, "WORKFLOW_FILES_CHANGED")
		}
		var command *metadataCommandRecord
		if !item.IsNoOp {
			command = &receipt.Commands[commandIndex]
			commandIndex++
		}
		if command != nil && command.State == "failed" {
			report.Items[i].Disposition = "failed"
			return report, stop(i, "COMMAND_FAILED")
		}
		edit := command != nil && command.State != "acknowledged"
		budget, err := metadataExecutionPreflight(ctx, session, plan, item, edit)
		if err != nil {
			return report, stop(i, "PREFLIGHT_REFUSED")
		}
		if item.IsNoOp || command.State == "ready" {
			if err := metadataVerifyBase(ctx, session, plan, item); err != nil {
				return report, stop(i, "BASE_VERIFICATION_REFUSED")
			}
			if item.IsNoOp {
				report.Items[i].Disposition = "no_op"
				continue
			}
		}
		if command.State == "acknowledged" {
			if err := metadataVerifyAcknowledged(ctx, session, plan, item, *command); err != nil {
				return report, stop(i, "RESULT_VERIFICATION_REFUSED")
			}
			report.Items[i].Disposition = "complete"
			report.Items[i].ListingRevisionID = command.Ack.ListingRevisionID
			continue
		}
		body, err := json.Marshal(item.ProposedRequest)
		if err != nil || int64(len(body)) > budget {
			return report, stop(i, "REQUEST_BUDGET_REFUSED")
		}
		recovering := command.State != "ready"
		if command.State != "ready" {
			if !importReplayAllowed(command.FirstAttempt, time.Now()) || command.Path != metadataRevisionPath(item.ListingID) || command.IfMatch != item.Base.ListingETag || command.BodyDigest != importDigest(body) {
				return report, stop(i, "REPLAY_REFUSED")
			}
		} else {
			command.Path = metadataRevisionPath(item.ListingID)
			command.BodyDigest = importDigest(body)
			command.IfMatch = item.Base.ListingETag
			command.FirstAttempt = time.Now().UTC()
		}
		command.State = "inflight"
		if err := state.save(ctx, *receipt, plan); err != nil {
			report.Items[i].CommandState = ""
			return report, stop(i, "PERSISTENCE_FAILED")
		}
		report.Items[i].CommandState = "inflight"
		commandCtx, cancelCommand, err := metadataMutationContext(ctx, command.FirstAttempt)
		if err != nil {
			return report, stop(i, "REPLAY_REFUSED")
		}
		response, err := exchangeRemote(commandCtx, session.client, remoteOptions{path: command.Path, body: body, expectedStatus: http.StatusCreated, ifMatch: command.IfMatch, idempotencyKey: command.Key, maxResponseBytes: metadataMaxResponseBytes}, session.origin, session.token)
		commandContextErr := commandCtx.Err()
		cancelCommand()
		var ack *metadataAcknowledgement
		if err == nil {
			ack, err = metadataAcknowledge(plan, item, response)
		}
		if ack != nil {
			command.State = "acknowledged"
			command.Ack = ack
			if metadataCorrelationValid(response.Meta.RequestID) {
				command.RequestID = response.Meta.RequestID
			}
			if err := metadataPostDispatchSave(ctx, state, *receipt, plan); err != nil {
				report.Items[i].Disposition = "uncertain"
				report.Items[i].CommandState = ""
				return report, stop(i, "PERSISTENCE_FAILED")
			}
			report.Items[i].CommandState = "acknowledged"
			report.Items[i].Disposition = "complete"
			report.Items[i].ListingRevisionID = ack.ListingRevisionID
			if ctx.Err() != nil {
				return report, stop(-1, "CANCELLED")
			}
			continue
		}
		if err != nil || ctx.Err() != nil || commandContextErr != nil {
			command.State = "uncertain"
			report.Items[i].Disposition = "uncertain"
			reason := "COMMAND_UNACKNOWLEDGED"
			var apiError remoteAPIError
			// Current admission can change before replay lookup. Only fresh
			// command refusals establish failure.
			if ctx.Err() == nil && commandContextErr == nil && errors.As(err, &apiError) && metadataDefinitiveRefusal(apiError, recovering) {
				command.State = "failed"
				report.Items[i].Disposition = "failed"
				reason = "COMMAND_FAILED"
			}
			if metadataCorrelationValid(response.Meta.RequestID) {
				command.RequestID = response.Meta.RequestID
			}
			if err := metadataPostDispatchSave(ctx, state, *receipt, plan); err != nil {
				report.Items[i].CommandState = ""
				return report, stop(i, "PERSISTENCE_FAILED")
			}
			report.Items[i].CommandState = command.State
			if ctx.Err() == nil && errors.Is(commandContextErr, context.DeadlineExceeded) {
				reason = "REPLAY_REFUSED"
			}
			return report, stop(i, reason)
		}
	}
	if state.checkPrevious() != nil || state.checkPlan(plan) != nil {
		return report, stop(-1, "WORKFLOW_FILES_CHANGED")
	}
	if ctx.Err() != nil {
		return report, stop(-1, "CANCELLED")
	}
	return report, nil
}

// metadataDefinitiveRefusal recognizes only structured, source-owned refusal contracts.
func metadataDefinitiveRefusal(failure remoteAPIError, recovering bool) bool {
	if recovering {
		return false
	}
	return failure.Status == http.StatusPreconditionFailed && failure.Code == "PRECONDITION_FAILED" ||
		failure.Status == http.StatusBadRequest && failure.Code == "INVALID_ARGUMENT" ||
		failure.Status == http.StatusUnprocessableEntity && failure.Code == "VALIDATION_FAILED" ||
		failure.Status == http.StatusConflict && failure.Code == "CONFLICT"
}
