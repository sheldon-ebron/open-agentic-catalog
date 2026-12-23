// Observation display fields add bounded values from the normalized entry to
// list and search results, so a client can show a page of observations without
// reading each exact entry through the separately audited raw route.

package federation

import (
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
)

// ObservationField names one display field a list or search caller can select.
type ObservationField string

const (
	ObservationFieldDisplayName           ObservationField = "displayName"
	ObservationFieldDescription           ObservationField = "description"
	ObservationFieldURL                   ObservationField = "url"
	ObservationFieldEndpoint              ObservationField = "endpoint"
	ObservationFieldTransport             ObservationField = "transport"
	ObservationFieldCapabilities          ObservationField = "capabilities"
	ObservationFieldTags                  ObservationField = "tags"
	ObservationFieldRepresentativeQueries ObservationField = "representativeQueries"
	ObservationFieldUpdatedAt             ObservationField = "updatedAt"
)

// observationFieldOrder is the canonical order of selected fields. Cursors bind
// this order, so the same set in another order resumes the same pagination.
var observationFieldOrder = []ObservationField{ObservationFieldDisplayName, ObservationFieldDescription, ObservationFieldURL, ObservationFieldEndpoint, ObservationFieldTransport, ObservationFieldCapabilities, ObservationFieldTags, ObservationFieldRepresentativeQueries, ObservationFieldUpdatedAt}

const (
	maxObservationDisplayURLBytes             = 2048
	maxObservationDisplayCapabilities         = 100
	maxObservationDisplayCapabilityCharacters = 128
	maxObservationDisplayUpdatedAtBytes       = 64
	maxObservationDisplayTransportCharacters  = 64
)

// ObservationDisplay carries the selected display fields of one observation. A
// selected field is absent when the normalized entry has no usable value.
type ObservationDisplay struct {
	DisplayName           string   `json:"displayName,omitempty"`
	Description           string   `json:"description,omitempty"`
	URL                   string   `json:"url,omitempty"`
	Endpoint              string   `json:"endpoint,omitempty"`
	Transport             string   `json:"transport,omitempty"`
	Capabilities          []string `json:"capabilities,omitempty"`
	Tags                  []string `json:"tags,omitempty"`
	RepresentativeQueries []string `json:"representativeQueries,omitempty"`
	UpdatedAt             string   `json:"updatedAt,omitempty"`
}

// ParseObservationFields validates requested display field names and returns
// them in canonical order. Unknown, empty and repeated names are rejected.
func ParseObservationFields(names []string) ([]ObservationField, error) {
	fields := make([]ObservationField, len(names))
	for index, name := range names {
		fields[index] = ObservationField(name)
	}
	return canonicalObservationFields(fields)
}

func canonicalObservationFields(fields []ObservationField) ([]ObservationField, error) {
	if len(fields) == 0 {
		return nil, catalog.E(catalog.CodeInvalidArgument, "fields must name at least one display field")
	}
	selected := make(map[ObservationField]bool, len(fields))
	for _, field := range fields {
		if !slices.Contains(observationFieldOrder, field) {
			return nil, catalog.E(catalog.CodeInvalidArgument, "fields accepts only displayName, description, url, endpoint, transport, capabilities, tags, representativeQueries and updatedAt")
		}
		if selected[field] {
			return nil, catalog.E(catalog.CodeInvalidArgument, "fields must not repeat a display field")
		}
		selected[field] = true
	}
	canonical := make([]ObservationField, 0, len(selected))
	for _, field := range observationFieldOrder {
		if selected[field] {
			canonical = append(canonical, field)
		}
	}
	return canonical, nil
}

// ObservationFieldsKey is the canonical comma-separated form bound into cursors.
func ObservationFieldsKey(fields []ObservationField) string {
	names := make([]string, len(fields))
	for index, field := range fields {
		names[index] = string(field)
	}
	return strings.Join(names, ",")
}

// ObservationFieldsNeedEntry reports whether a selection reads values that only
// the normalized entry holds. displayName, description and
// representativeQueries come from the verified search projection columns
// instead.
func ObservationFieldsNeedEntry(fields []ObservationField) bool {
	return slices.ContainsFunc(fields, func(field ObservationField) bool {
		return field != ObservationFieldDisplayName && field != ObservationFieldDescription && field != ObservationFieldRepresentativeQueries
	})
}

// ObservationDisplayFromEntry builds the selected fields of one observation.
// displayName, description and representativeQueries come from the verified
// search projection. url, tags, the endpoint and transport keys of the ARD
// metadata object, and the ARD capabilities and updatedAt terms, which
// normalization keeps under unknownProperties, are decoded from normalized, the
// observation's normalized entry; only a selection of those fields needs it. An
// undecodable entry leaves them out.
func ObservationDisplayFromEntry(fields []ObservationField, observation Observation, normalized []byte) *ObservationDisplay {
	display := &ObservationDisplay{}
	if observation.NormalizedEntryDigest == "" {
		return display
	}
	type entryTerms struct {
		URL      json.RawMessage `json:"url"`
		Tags     json.RawMessage `json:"tags"`
		Metadata struct {
			Endpoint  json.RawMessage `json:"endpoint"`
			Transport json.RawMessage `json:"transport"`
		} `json:"metadata"`
		UnknownProperties struct {
			Capabilities json.RawMessage `json:"capabilities"`
			UpdatedAt    json.RawMessage `json:"updatedAt"`
		} `json:"unknownProperties"`
	}
	var entry entryTerms
	if ObservationFieldsNeedEntry(fields) && len(normalized) > 0 && json.Unmarshal(normalized, &entry) != nil {
		entry = entryTerms{}
	}
	for _, field := range fields {
		switch field {
		case ObservationFieldDisplayName:
			display.DisplayName = observation.SearchDisplayName
		case ObservationFieldDescription:
			display.Description = observation.SearchDescription
		case ObservationFieldURL:
			display.URL = observationDisplayURL(entry.URL)
		case ObservationFieldEndpoint:
			display.Endpoint = observationDisplayURL(entry.Metadata.Endpoint)
		case ObservationFieldTransport:
			display.Transport = observationDisplayTransport(entry.Metadata.Transport)
		case ObservationFieldCapabilities:
			display.Capabilities = decodedDisplayList(entry.UnknownProperties.Capabilities, maxObservationDisplayCapabilities, func(value string) bool {
				return utf8.RuneCountInString(value) <= maxObservationDisplayCapabilityCharacters
			})
		case ObservationFieldTags:
			display.Tags = decodedDisplayList(entry.Tags, maxCatalogSearchTags, func(value string) bool {
				return utf8.RuneCountInString(value) <= maxCatalogSearchTagCharacters
			})
		case ObservationFieldRepresentativeQueries:
			display.RepresentativeQueries = observationDisplayList(slices.Clone(observation.SearchQueries), maxCatalogSearchQueries, func(value string) bool {
				return len(value) <= maxCatalogSearchQueryBytes
			})
		case ObservationFieldUpdatedAt:
			display.UpdatedAt = observationDisplayUpdatedAt(entry.UnknownProperties.UpdatedAt)
		}
	}
	return display
}

// observationDisplayURL returns an absolute http or https URL within the
// response bound, or nothing.
func observationDisplayURL(raw json.RawMessage) string {
	var value string
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil || value == "" || len(value) > maxObservationDisplayURLBytes || !displayText(value) {
		return ""
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" || parsed.Scheme != "http" && parsed.Scheme != "https" {
		return ""
	}
	return value
}

// decodedDisplayList decodes a JSON string array and applies
// observationDisplayList to it.
func decodedDisplayList(raw json.RawMessage, limit int, fits func(string) bool) []string {
	var values []string
	if len(raw) == 0 || json.Unmarshal(raw, &values) != nil {
		return nil
	}
	return observationDisplayList(values, limit, fits)
}

// observationDisplayList returns values only when there are 1 to limit of them
// and every value is non-empty text that fits its bound. A partly invalid list
// is left out rather than shortened, so a client never sees a silently cut list.
func observationDisplayList(values []string, limit int, fits func(string) bool) []string {
	if len(values) == 0 || len(values) > limit {
		return nil
	}
	for _, value := range values {
		if strings.TrimSpace(value) == "" || !fits(value) || !displayText(value) {
			return nil
		}
	}
	return values
}

// observationDisplayTransport returns the metadata transport token, such as
// streamable-http or sse, exactly as the source wrote it: 1 to 64 ASCII
// letters, digits, dots, hyphens or underscores. Any other value is left out.
func observationDisplayTransport(raw json.RawMessage) string {
	var value string
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil || value == "" || len(value) > maxObservationDisplayTransportCharacters {
		return ""
	}
	for _, character := range value {
		if !(character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || character == '.' || character == '-' || character == '_') {
			return ""
		}
	}
	return value
}

// observationDisplayUpdatedAt returns the entry's ARD updatedAt exactly as the
// source wrote it when it is an RFC 3339 date-time within the response bound,
// or nothing.
func observationDisplayUpdatedAt(raw json.RawMessage) string {
	var value string
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil || len(value) > maxObservationDisplayUpdatedAtBytes || !displayText(value) {
		return ""
	}
	if _, err := time.Parse(time.RFC3339, value); err != nil {
		return ""
	}
	return value
}

// displayText rejects NUL and other control characters in projected values.
func displayText(value string) bool {
	return utf8.ValidString(value) && strings.IndexFunc(value, unicode.IsControl) < 0
}
