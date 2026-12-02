// Metadata plan codecs preserve JSON numbers and enforce pure correction invariants.
package main

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/artwork"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jsondoc"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/controlclient"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/safeerr"
)

const (
	metadataMaxItems          = 16
	metadataMaxSelectionBytes = 32 << 10
	metadataMaxPlanBytes      = 32 << 20
	metadataMaxRequestBytes   = 2 << 20
	metadataMaxResponseBytes  = 8 << 20
	metadataMaxPreviewBytes   = 1 << 20
)

type metadataOperation struct {
	Mode       string   `json:"mode"`
	Tags       []string `json:"tags"`
	Categories []string `json:"categories"`
}

type metadataTermsDiff struct {
	Before []string `json:"before"`
	After  []string `json:"after"`
}

type metadataDiff struct {
	Tags       *metadataTermsDiff `json:"tags,omitempty"`
	Categories *metadataTermsDiff `json:"categories,omitempty"`
}

type metadataBase struct {
	CandidateRevisionID string `json:"candidateRevisionId"`
	CandidateDigest     string `json:"candidateDigest"`
	ListingETag         string `json:"listingETag"`
}

type metadataItem struct {
	ListingID       string                              `json:"listingId"`
	NamespaceID     string                              `json:"namespaceId"`
	ResourceID      string                              `json:"resourceId"`
	Base            metadataBase                        `json:"base"`
	IsNoOp          bool                                `json:"isNoOp"`
	Diff            metadataDiff                        `json:"diff"`
	ProposedRequest *catalog.CreateListingRevisionInput `json:"proposedRequest,omitempty"`
}

type metadataPlan struct {
	Format    int               `json:"format"`
	Origin    string            `json:"origin"`
	Principal remotePrincipal   `json:"principal"`
	Operation metadataOperation `json:"operation"`
	Items     []metadataItem    `json:"items"`
}

// metadataPlanFile wraps a payload checksum, not a signature or current authority.
type metadataPlanFile struct {
	Plan   metadataPlan `json:"plan"`
	Digest string       `json:"digest"`
}

// normalizeMetadataTerms rejects invalid or over-budget text, then trims, lowercases and sorts unique terms without Unicode folding.
func normalizeMetadataTerms(values []string) ([]string, error) {
	result := make([]string, 0, len(values))
	bytes := 0
	for _, value := range values {
		bytes += len(value)
		if bytes > metadataMaxPlanBytes || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
			return nil, safeerr.New("metadata: invalid or over-budget correction terms")
		}
		value = strings.TrimSpace(value)
		if utf8.RuneCountInString(value) > 80 {
			return nil, safeerr.New("metadata: correction terms must fit 80 Unicode code points")
		}
		value = strings.ToLower(value)
		if value != "" {
			result = append(result, value)
		}
	}
	slices.Sort(result)
	return slices.Compact(result), nil
}

// normalizeMetadataOperation requires nonempty effective terms in exactly one add/remove mode.
func normalizeMetadataOperation(addTags, removeTags, addCategories, removeCategories []string) (metadataOperation, error) {
	lists := [][]string{addTags, removeTags, addCategories, removeCategories}
	for i := range lists {
		var err error
		lists[i], err = normalizeMetadataTerms(lists[i])
		if err != nil {
			return metadataOperation{}, err
		}
	}
	add, remove := len(lists[0])+len(lists[2]) > 0, len(lists[1])+len(lists[3]) > 0
	if add == remove {
		return metadataOperation{}, safeerr.New("metadata: require a nonempty add-only or remove-only correction")
	}
	if add {
		return metadataOperation{Mode: "add", Tags: lists[0], Categories: lists[2]}, nil
	}
	return metadataOperation{Mode: "remove", Tags: lists[1], Categories: lists[3]}, nil
}

// normalizeMetadataSelection preserves explicit order, canonicalizes UUID case and rejects duplicate identities or excess items.
func normalizeMetadataSelection(ids []string) ([]string, error) {
	if len(ids) < 1 || len(ids) > metadataMaxItems {
		return nil, safeerr.New("metadata: select one to sixteen distinct Listing UUIDs")
	}
	result := make([]string, len(ids))
	seen := make(map[string]bool, len(ids))
	for i, value := range ids {
		if !validImportID(value) {
			return nil, safeerr.New("metadata: invalid Listing UUID")
		}
		value = strings.ToLower(value)
		if seen[value] {
			return nil, safeerr.New("metadata: duplicate Listing identity")
		}
		seen[value], result[i] = true, value
	}
	return result, nil
}

// decodeMetadataSelection admits only bounded format-1 controls and returns a canonical finite selection.
func decodeMetadataSelection(raw []byte) ([]string, error) {
	var selection struct {
		Format int `json:"format"`
		Items  []struct {
			ListingID string `json:"listingId"`
		} `json:"items"`
	}
	if len(raw) > metadataMaxSelectionBytes || jsondoc.Decode(raw, &selection) != nil || selection.Format != 1 {
		return nil, safeerr.New("metadata: invalid or oversized format-1 selection")
	}
	ids := make([]string, len(selection.Items))
	for i, item := range selection.Items {
		ids[i] = item.ListingID
	}
	return normalizeMetadataSelection(ids)
}

// correctMetadataTerms applies normalized terms and refuses a final count overflow rather than truncating it.
func correctMetadataTerms(current, terms []string, mode string, limit int) ([]string, error) {
	result, err := normalizeMetadataTerms(current)
	if err != nil {
		return nil, err
	}
	switch mode {
	case "add":
		result = append(result, terms...)
		slices.Sort(result)
		result = slices.Compact(result)
	case "remove":
		result = slices.DeleteFunc(result, func(value string) bool { return slices.Contains(terms, value) })
	default:
		return nil, safeerr.New("metadata: invalid correction mode")
	}
	if len(result) > limit {
		return nil, safeerr.New("metadata: corrected terms exceed the Listing limit; nothing was truncated")
	}
	return result, nil
}

// prepareMetadataItem requires a verified base and normalized operation.
// It rejects artwork, copies writable JSON without aliases and omits no-op requests.
func prepareMetadataItem(listing catalog.CatalogListing, revision catalog.ListingRevision, etag string, op metadataOperation) (metadataItem, error) {
	item := metadataItem{ListingID: listing.ID, NamespaceID: listing.NamespaceID, ResourceID: listing.ResourceID,
		Base: metadataBase{CandidateRevisionID: revision.ID, CandidateDigest: revision.Digest, ListingETag: etag}}
	if _, present := revision.Extensions[artwork.IRI]; present {
		return item, safeerr.New("metadata: selected candidate contains unsupported reserved artwork")
	}
	tags, err := correctMetadataTerms(revision.Tags, op.Tags, op.Mode, 32)
	if err != nil {
		return item, err
	}
	categories, err := correctMetadataTerms(revision.Categories, op.Categories, op.Mode, 16)
	if err != nil {
		return item, err
	}
	if !slices.Equal(tags, revision.Tags) {
		item.Diff.Tags = &metadataTermsDiff{Before: append([]string{}, revision.Tags...), After: tags}
	}
	if !slices.Equal(categories, revision.Categories) {
		item.Diff.Categories = &metadataTermsDiff{Before: append([]string{}, revision.Categories...), After: categories}
	}
	item.IsNoOp = item.Diff.Tags == nil && item.Diff.Categories == nil
	if item.IsNoOp {
		return item, nil
	}
	request := catalog.CreateListingRevisionInput{
		VersionRevisionID: revision.VersionRevisionID, DisplayName: revision.DisplayName, Description: revision.Description,
		Tags: tags, Categories: categories, RepresentativeQueries: revision.RepresentativeQueries, PublisherID: revision.PublisherID,
		DocumentationURL: revision.DocumentationURL, SupportURL: revision.SupportURL, License: revision.License, TermsURL: revision.TermsURL,
		Visibility: revision.Visibility, Relationships: revision.Relationships, Extensions: revision.Extensions,
	}
	// Copy arbitrary extension trees without converting JSON numbers through float64.
	raw, err := json.Marshal(request)
	if err != nil || jsondoc.DecodeNumbers(raw, &item.ProposedRequest) != nil {
		return item, safeerr.New("metadata: cannot preserve writable candidate metadata")
	}
	return item, nil
}

// encodeMetadataPlan validates and deterministically checksums a bounded payload without changing numeric tokens.
func encodeMetadataPlan(plan metadataPlan) ([]byte, error) {
	if err := validateMetadataPlan(plan); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(plan)
	if err != nil {
		return nil, safeerr.New("metadata: cannot encode plan")
	}
	raw, err := json.Marshal(metadataPlanFile{Plan: plan, Digest: importDigest(payload)})
	if err != nil || len(raw) > metadataMaxPlanBytes {
		return nil, safeerr.New("metadata: encoded plan exceeds its byte budget")
	}
	return raw, nil
}

// decodeMetadataPlan verifies bounds, closed controls, required presence and the payload checksum without converting JSON numbers.
// Callers must discard its result on error; a checksum grants no current authority.
func decodeMetadataPlan(raw []byte) (metadataPlanFile, error) {
	var file metadataPlanFile
	fail := safeerr.New("metadata: invalid, inconsistent or oversized plan")
	if len(raw) > metadataMaxPlanBytes || jsondoc.DecodeNumbers(raw, &file) != nil {
		return file, fail
	}
	// Strict typed decoding rejects unknown/null controls; presence is independent.
	if !metadataPlanPresence(raw) {
		return file, fail
	}
	if err := validateMetadataPlan(file.Plan); err != nil {
		return file, err
	}
	payload, err := json.Marshal(file.Plan)
	if err != nil || !importDigestValid(file.Digest) || importDigest(payload) != file.Digest {
		return file, fail
	}
	return file, nil
}

// metadataObject checks required non-null object members, not schema or member uniqueness.
func metadataObject(raw []byte, fields ...string) (map[string]json.RawMessage, bool) {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return nil, false
	}
	for _, field := range fields {
		value, present := object[field]
		if !present || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return nil, false
		}
	}
	return object, true
}

// metadataPlanPresence checks required controls that typed zero values cannot distinguish from omission.
func metadataPlanPresence(raw []byte) bool {
	outer, ok := metadataObject(raw, "plan", "digest")
	if !ok {
		return false
	}
	plan, ok := metadataObject(outer["plan"], "format", "origin", "principal", "operation", "items")
	if !ok {
		return false
	}
	if _, ok := metadataObject(plan["principal"], "tenantId", "realmId", "membershipId", "subject"); !ok {
		return false
	}
	if _, ok := metadataObject(plan["operation"], "mode", "tags", "categories"); !ok {
		return false
	}
	var items []json.RawMessage
	if json.Unmarshal(plan["items"], &items) != nil {
		return false
	}
	for _, raw := range items {
		item, ok := metadataObject(raw, "listingId", "namespaceId", "resourceId", "base", "isNoOp", "diff")
		if !ok {
			return false
		}
		if _, ok := metadataObject(item["base"], "candidateRevisionId", "candidateDigest", "listingETag"); !ok {
			return false
		}
		diff, ok := metadataObject(item["diff"])
		if !ok {
			return false
		}
		for _, value := range diff {
			if _, ok := metadataObject(value, "before", "after"); !ok {
				return false
			}
		}
		if request, present := item["proposedRequest"]; present {
			if _, ok := metadataObject(request, "versionRevisionId", "displayName", "description", "publisherId", "visibility"); !ok {
				return false
			}
		}
	}
	return true
}

// canonicalMetadataID accepts only valid UUIDs already in the frozen lowercase form.
func canonicalMetadataID(value string) bool {
	return validImportID(value) && strings.ToLower(value) == value
}

// metadataTermsCanonical checks normalized values and count limits without altering the input.
func metadataTermsCanonical(values []string, limit int) bool {
	normalized, err := normalizeMetadataTerms(values)
	return err == nil && len(values) <= limit && slices.Equal(normalized, values)
}

// validateMetadataPlan checks payload and diff/request invariants, not current authorization or referenced Catalog records.
func validateMetadataPlan(plan metadataPlan) error {
	fail := safeerr.New("metadata: invalid or inconsistent format-1 plan")
	origin, err := controlclient.Origin(plan.Origin)
	p := plan.Principal
	if err != nil || origin != plan.Origin || plan.Format != 1 || !canonicalMetadataID(p.TenantID) || !canonicalMetadataID(p.RealmID) || !canonicalMetadataID(p.MembershipID) || p.Subject == "" || len(p.Subject) > 512 || !utf8.ValidString(p.Subject) || strings.ContainsRune(p.Subject, 0) {
		return fail
	}
	var normalized metadataOperation
	switch plan.Operation.Mode {
	case "add":
		normalized, err = normalizeMetadataOperation(plan.Operation.Tags, nil, plan.Operation.Categories, nil)
	case "remove":
		normalized, err = normalizeMetadataOperation(nil, plan.Operation.Tags, nil, plan.Operation.Categories)
	default:
		return fail
	}
	if err != nil || !reflect.DeepEqual(normalized, plan.Operation) {
		return fail
	}
	ids := make([]string, len(plan.Items))
	for i, item := range plan.Items {
		ids[i] = item.ListingID
		rev, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(item.Base.ListingETag, `"rev-`), `"`), 10, 64)
		if !canonicalMetadataID(item.ListingID) || !canonicalMetadataID(item.NamespaceID) || !canonicalMetadataID(item.ResourceID) || !canonicalMetadataID(item.Base.CandidateRevisionID) || !importDigestValid(item.Base.CandidateDigest) || err != nil || !importETag(item.Base.ListingETag, rev) || rev < 1 {
			return fail
		}
		empty := item.Diff.Tags == nil && item.Diff.Categories == nil
		if item.IsNoOp != empty || item.IsNoOp != (item.ProposedRequest == nil) {
			return fail
		}
		if item.IsNoOp {
			continue
		}
		r := item.ProposedRequest
		if !canonicalMetadataID(r.VersionRevisionID) || !canonicalMetadataID(r.PublisherID) || r.DisplayName == "" || r.Description == "" || (r.Visibility != catalog.VisibilityPrivate && r.Visibility != catalog.VisibilityTenant && r.Visibility != catalog.VisibilityPublic) {
			return fail
		}
		if _, present := r.Extensions[artwork.IRI]; present {
			return fail
		}
		for _, field := range []struct {
			diff            *metadataTermsDiff
			terms, proposed []string
			limit           int
		}{
			{item.Diff.Tags, plan.Operation.Tags, r.Tags, 32}, {item.Diff.Categories, plan.Operation.Categories, r.Categories, 16},
		} {
			if !metadataTermsCanonical(field.proposed, field.limit) {
				return fail
			}
			final, err := correctMetadataTerms(field.proposed, field.terms, plan.Operation.Mode, field.limit)
			if err != nil || !slices.Equal(final, field.proposed) {
				return fail
			}
			if d := field.diff; d != nil {
				if !metadataTermsCanonical(d.Before, field.limit) || !metadataTermsCanonical(d.After, field.limit) || slices.Equal(d.Before, d.After) || !slices.Equal(d.After, field.proposed) {
					return fail
				}
				final, err := correctMetadataTerms(d.Before, field.terms, plan.Operation.Mode, field.limit)
				if err != nil || !slices.Equal(final, d.After) {
					return fail
				}
			}
		}
		raw, err := json.Marshal(r)
		if err != nil || len(raw) > metadataMaxRequestBytes || !metadataRequestValid(raw) {
			return fail
		}
	}
	_, err = normalizeMetadataSelection(ids)
	if err != nil {
		return fail
	}
	return nil
}

// metadataRequestValid checks the existing request schema without resolving Catalog references or imposing publication policy.
func metadataRequestValid(raw []byte) bool {
	contract, err := importRequestContract()
	if err != nil {
		return false
	}
	// This temporary view is only for schema admission, not storage or hashing.
	value, err := importJSONObject(raw)
	return err == nil && contract.Components.Schemas["CreateListingRevision"].Value.VisitJSON(value, openapi3.EnableJSONSchema2020()) == nil
}
