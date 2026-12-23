package federation

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/test/identityfixture"
)

const displayTestDocument = `{"entries":[
 {"identifier":"urn:air:remote.example:agents:invoice","displayName":"Invoice   agent","description":"Reconciles disputed invoices","type":"application/a2a-agent-card+json","url":"https://remote.example/agents/invoice.json","capabilities":["InvoiceTool","DisputeTool"],"tags":["finance"," ledger ","finance"],"representativeQueries":["Reconcile an invoice","Dispute a charge"],"updatedAt":"2025-03-04T05:06:07Z","metadata":{"endpoint":"https://remote.example/mcp/invoice","transport":"streamable-http","docs":"https://remote.example/docs"}},
 {"identifier":"urn:air:remote.example:agents:inline","displayName":"Inline agent","type":"application/a2a-agent-card+json","data":{"name":"Inline agent"},"capabilities":["InlineTool",""],"representativeQueries":["Find inline help","Use the inline agent"]},
 {"identifier":"urn:air:remote.example:agents:script","displayName":"Script agent","type":"application/a2a-agent-card+json","url":"javascript:alert(1)","representativeQueries":["Run a script","Find script help"],"metadata":{"endpoint":"javascript:alert(2)","transport":"two words"}}
]}`

// displayFixture ingests one ARD document through the real parser and
// observation builder, so capabilities reach the normalized entry exactly as
// synchronization stores them.
func displayFixture(t *testing.T) (*Manager, *recordingFederationEvidence, Source, map[string]Observation) {
	t.Helper()
	manager, store, fakeClock, evidence, source, _ := newChangePreviewTest(t)
	document, err := parseDocumentWithContextInputs([]byte(displayTestDocument), "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	now := fakeClock.Now()
	snapshot := Snapshot{ID: "00000000-0000-7000-8000-000000000041", TenantID: source.TenantID, SourceID: source.ID, SourceRevision: source.Revision, State: SnapshotComplete, EnumerationComplete: true, WithdrawalAuthority: true, MemberCount: len(document.entries), PolicyID: source.PolicyID, PolicyRevision: source.PolicyRevision, PolicyDigest: source.PolicyDigest, StartedAt: now, CompletedAt: &now}
	observations := make([]Observation, 0, len(document.entries))
	for index, entry := range document.entries {
		entry.ProfileID = source.ProfileID
		entry.RetrievalDigest = observationDigest([]byte(displayTestDocument))
		entry.EntryLocation = "/entries/" + string(rune('0'+index))
		observation, err := manager.observation(source.TenantID, source, snapshot.ID, entry, index, now)
		if err != nil {
			t.Fatal(err)
		}
		if observation.NormalizedEntryDigest == "" {
			t.Fatalf("fixture entry %d was not normalized: %#v", index, observation.Compatibility)
		}
		observations = append(observations, observation)
	}
	if _, _, err := store.CommitSync(t.Context(), snapshot, observations, source, source.Revision); err != nil {
		t.Fatal(err)
	}
	byIdentifier := make(map[string]Observation, len(observations))
	for _, observation := range store.observations {
		byIdentifier[observation.Identifier] = observation
	}
	return manager, evidence, source, byIdentifier
}

func TestParseObservationFieldsCanonicalizesAndRejects(t *testing.T) {
	fields, err := ParseObservationFields([]string{"capabilities", "displayName", "url"})
	if err != nil || ObservationFieldsKey(fields) != "displayName,url,capabilities" {
		t.Fatalf("canonical fields = %v, %v", fields, err)
	}
	if ObservationFieldsNeedEntry([]ObservationField{ObservationFieldDisplayName, ObservationFieldDescription, ObservationFieldRepresentativeQueries}) || !ObservationFieldsNeedEntry(fields) {
		t.Fatal("entry need does not follow url and capabilities")
	}
	added, err := ParseObservationFields([]string{"updatedAt", "representativeQueries", "tags", "displayName"})
	if err != nil || ObservationFieldsKey(added) != "displayName,tags,representativeQueries,updatedAt" {
		t.Fatalf("canonical added fields = %v, %v", added, err)
	}
	for _, field := range []ObservationField{ObservationFieldEndpoint, ObservationFieldTransport, ObservationFieldTags, ObservationFieldUpdatedAt} {
		if !ObservationFieldsNeedEntry([]ObservationField{field}) {
			t.Fatalf("%s does not read the normalized entry", field)
		}
	}
	for name, names := range map[string][]string{
		"none":     {},
		"empty":    {""},
		"unknown":  {"displayName", "trustManifest"},
		"case":     {"DisplayName"},
		"repeated": {"url", "url"},
		"padded":   {" url"},
	} {
		if _, err := ParseObservationFields(names); catalog.ErrorCodeOf(err) != catalog.CodeInvalidArgument {
			t.Fatalf("%s fields returned %v", name, err)
		}
	}
}

func TestObservationPagesAddSelectedDisplayFieldsWithOnePageAudit(t *testing.T) {
	manager, evidence, source, observations := displayFixture(t)
	ctx := auditEvidenceContext()
	auditsBefore := len(evidence.audit)
	all := []ObservationField{ObservationFieldUpdatedAt, ObservationFieldRepresentativeQueries, ObservationFieldTags, ObservationFieldCapabilities, ObservationFieldTransport, ObservationFieldEndpoint, ObservationFieldURL, ObservationFieldDescription, ObservationFieldDisplayName}
	want := map[string]ObservationDisplay{
		"urn:air:remote.example:agents:invoice": {DisplayName: "Invoice agent", Description: "Reconciles disputed invoices", URL: "https://remote.example/agents/invoice.json", Endpoint: "https://remote.example/mcp/invoice", Transport: "streamable-http", Capabilities: []string{"InvoiceTool", "DisputeTool"}, Tags: []string{"finance", "ledger"}, RepresentativeQueries: []string{"Dispute a charge", "Reconcile an invoice"}, UpdatedAt: "2025-03-04T05:06:07Z"},
		"urn:air:remote.example:agents:inline":  {DisplayName: "Inline agent", RepresentativeQueries: []string{"Find inline help", "Use the inline agent"}},
		"urn:air:remote.example:agents:script":  {DisplayName: "Script agent", RepresentativeQueries: []string{"Find script help", "Run a script"}},
	}

	page, err := manager.ObservationPage(ctx, ObservationListRequest{SourceID: source.ID, CurrentOnly: true, Limit: 100, Fields: all})
	if err != nil || len(page) != len(want) {
		t.Fatalf("selected page = %#v, %v", page, err)
	}
	for _, item := range page {
		if item.Display == nil || !reflect.DeepEqual(*item.Display, want[item.Identifier]) || item.NormalizedEntry != nil || item.RawEntry != nil {
			t.Fatalf("%s display = %#v", item.Identifier, item.Display)
		}
	}
	results, err := manager.SearchObservationPage(ctx, ObservationSearchRequest{Limit: 100, Fields: []ObservationField{ObservationFieldURL}})
	if err != nil || len(results) != len(want) {
		t.Fatalf("selected search = %#v, %v", results, err)
	}
	searched := make([]Observation, len(results))
	for index, result := range results {
		if result.Observation.Display == nil || result.Observation.Display.URL != want[result.Observation.Identifier].URL || result.Observation.Display.DisplayName != "" || result.Observation.NormalizedEntry != nil {
			t.Fatalf("%s search display = %#v", result.Observation.Identifier, result.Observation.Display)
		}
		searched[index] = result.Observation
	}
	// The extra item that detects a next page is not counted as returned.
	limited, err := manager.ObservationPage(ctx, ObservationListRequest{SourceID: source.ID, CurrentOnly: true, Limit: 2, Fields: []ObservationField{ObservationFieldDisplayName}})
	if err != nil || len(limited) != 3 {
		t.Fatalf("limited page = %d, %v", len(limited), err)
	}

	// Each page that selects fields appends one record before it is returned.
	// The record binds the returned observations without copying their values.
	pageDigest := func(items []Observation) string {
		returned := make([]map[string]string, len(items))
		for index, item := range items {
			returned[index] = map[string]string{"id": item.ID, "normalizedEntryDigest": item.NormalizedEntryDigest}
		}
		raw, err := json.Marshal(returned)
		if err != nil {
			t.Fatal(err)
		}
		return audit.DigestBytes(raw)
	}
	if len(evidence.audit) != auditsBefore+3 {
		t.Fatalf("selected pages appended %d audit records, want 3", len(evidence.audit)-auditsBefore)
	}
	for index, expected := range []struct {
		fields       []any
		observations []Observation
	}{
		{[]any{"displayName", "description", "url", "endpoint", "transport", "capabilities", "tags", "representativeQueries", "updatedAt"}, page},
		{[]any{"url"}, searched},
		{[]any{"displayName"}, limited[:2]},
	} {
		record := evidence.audit[auditsBefore+index]
		facts, _ := record.Details["facts"].(map[string]any)
		if record.Action != audit.ActionObservationDisplayRead || record.TargetType != "observation_page" || record.TargetID != source.TenantID || record.RequestID != "audit-evidence-request" || len(facts) != 3 || !reflect.DeepEqual(facts["fields"], expected.fields) || facts["observationCount"] != json.Number(strconv.Itoa(len(expected.observations))) || facts["observationsDigest"] != pageDigest(expected.observations) {
			t.Fatalf("display page %d audit = %#v", index, record)
		}
		encoded, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		for _, value := range []string{"Invoice agent", "Reconciles", "agents/invoice.json", "InvoiceTool", "ledger", "Reconcile an invoice", "2025-03-04T05:06:07Z", "mcp/invoice", "streamable-http"} {
			if strings.Contains(string(encoded), value) {
				t.Fatalf("display page %d audit copies %q: %s", index, value, encoded)
			}
		}
	}
	auditsBefore = len(evidence.audit)

	// Without fields, both pages serialize exactly as before and stay unaudited.
	plain, err := manager.ObservationPage(ctx, ObservationListRequest{SourceID: source.ID, CurrentOnly: true, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	plainSearch, err := manager.SearchObservationPage(ctx, ObservationSearchRequest{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(map[string]any{"page": plain, "search": plainSearch})
	if err != nil || strings.Contains(string(encoded), `"display"`) {
		t.Fatalf("unselected pages carry display: %s, %v", encoded, err)
	}

	// Selecting fields keeps each page's own permission: source.read for the
	// list, federation.discover for search. A reader's development bundle holds
	// federation.discover but not source.read; a reviewer holds neither.
	reader := identityfixture.WithActor(context.Background(), identity.Actor{TenantID: source.TenantID, Subject: "reader", Roles: []identity.Role{identity.RoleReader}})
	if _, err := manager.ObservationPage(reader, ObservationListRequest{SourceID: source.ID, CurrentOnly: true, Limit: 100, Fields: all}); catalog.ErrorCodeOf(err) != catalog.CodeForbidden {
		t.Fatalf("reader list with fields returned %v", err)
	}
	reviewer := identityfixture.WithActor(context.Background(), identity.Actor{TenantID: source.TenantID, Subject: "reviewer", Roles: []identity.Role{identity.RoleReviewer}})
	if _, err := manager.SearchObservationPage(reviewer, ObservationSearchRequest{Limit: 100, Fields: all}); catalog.ErrorCodeOf(err) != catalog.CodeForbidden {
		t.Fatalf("reviewer search with fields returned %v", err)
	}
	for name, fields := range map[string][]ObservationField{"empty": {}, "unknown": {"metadata"}, "repeated": {ObservationFieldURL, ObservationFieldURL}} {
		if _, err := manager.ObservationPage(ctx, ObservationListRequest{SourceID: source.ID, CurrentOnly: true, Limit: 100, Fields: fields}); catalog.ErrorCodeOf(err) != catalog.CodeInvalidArgument {
			t.Fatalf("%s list fields returned %v", name, err)
		}
		if _, err := manager.SearchObservationPage(ctx, ObservationSearchRequest{Limit: 100, Fields: fields}); catalog.ErrorCodeOf(err) != catalog.CodeInvalidArgument {
			t.Fatalf("%s search fields returned %v", name, err)
		}
	}
	if len(evidence.audit) != auditsBefore {
		t.Fatalf("unselected, denied or invalid pages appended %d audit records", len(evidence.audit)-auditsBefore)
	}

	// The Postgres store decodes the same bytes as each row is scanned.
	for identifier, observation := range observations {
		if got := ObservationDisplayFromEntry(all, observation, observation.NormalizedEntry); !reflect.DeepEqual(*got, want[identifier]) {
			t.Fatalf("%s entry display = %#v", identifier, got)
		}
	}

	// Like the raw read, a selected page is withheld when its record cannot be
	// retained, while pages without fields need no audit.
	evidence.err = errors.New("audit unavailable")
	for name, sink := range map[string]EvidenceSink{"failed append": evidence, "missing sink": nil} {
		manager.evidence = sink
		if items, err := manager.ObservationPage(ctx, ObservationListRequest{SourceID: source.ID, CurrentOnly: true, Limit: 100, Fields: all}); catalog.ErrorCodeOf(err) != catalog.CodeDependencyUnavailable || items != nil {
			t.Fatalf("%s list returned %d items, %v", name, len(items), err)
		}
		if items, err := manager.SearchObservationPage(ctx, ObservationSearchRequest{Limit: 100, Fields: all}); catalog.ErrorCodeOf(err) != catalog.CodeDependencyUnavailable || items != nil {
			t.Fatalf("%s search returned %d items, %v", name, len(items), err)
		}
		if _, err := manager.ObservationPage(ctx, ObservationListRequest{SourceID: source.ID, CurrentOnly: true, Limit: 100}); err != nil {
			t.Fatalf("%s plain list returned %v", name, err)
		}
	}
	if len(evidence.audit) != auditsBefore {
		t.Fatalf("withheld pages retained %d audit records", len(evidence.audit)-auditsBefore)
	}
}

func TestObservationDisplayValuesStayWithinTheirBounds(t *testing.T) {
	normalized := Observation{NormalizedEntryDigest: "sha256:" + strings.Repeat("a", 64), SearchDisplayName: "Agent", SearchDescription: "Description"}
	tokens := func(count int, token string) string {
		values := make([]string, count)
		for index := range values {
			values[index] = token
		}
		encoded, err := json.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	for _, test := range []struct {
		name, url, capabilities string
		wantURL                 string
		wantCapabilities        []string
	}{
		{name: "valid", url: `"https://remote.example/a"`, capabilities: `["A","B"]`, wantURL: "https://remote.example/a", wantCapabilities: []string{"A", "B"}},
		{name: "http and longest", url: `"http://remote.example/` + strings.Repeat("a", maxObservationDisplayURLBytes-len("http://remote.example/")) + `"`, capabilities: tokens(maxObservationDisplayCapabilities, strings.Repeat("é", maxObservationDisplayCapabilityCharacters)), wantURL: "http://remote.example/" + strings.Repeat("a", maxObservationDisplayURLBytes-len("http://remote.example/")), wantCapabilities: strings.Split(strings.Repeat(strings.Repeat("é", maxObservationDisplayCapabilityCharacters)+",", maxObservationDisplayCapabilities-1)+strings.Repeat("é", maxObservationDisplayCapabilityCharacters), ",")},
		{name: "relative url", url: `"/agents/a"`},
		{name: "other scheme", url: `"ftp://remote.example/a"`},
		{name: "script url", url: `"javascript:alert(1)"`},
		{name: "url without host", url: `"https:///a"`},
		{name: "url too long", url: `"https://remote.example/` + strings.Repeat("a", maxObservationDisplayURLBytes) + `"`},
		{name: "url control", url: `"https://remote.example/a\nb"`},
		{name: "url NUL", url: `"https://remote.example/\u0000"`},
		{name: "url not text", url: `42`, capabilities: `"A"`},
		{name: "null values", url: `null`, capabilities: `null`},
		{name: "too many capabilities", capabilities: tokens(maxObservationDisplayCapabilities+1, "A")},
		{name: "capability too long", capabilities: tokens(1, strings.Repeat("a", maxObservationDisplayCapabilityCharacters+1))},
		{name: "empty capability", capabilities: `["A",""]`},
		{name: "blank capability", capabilities: `["A","  "]`},
		{name: "capability not text", capabilities: `["A",{"@value":"B"}]`},
		{name: "capability control", capabilities: `["A\tB"]`},
		{name: "empty capabilities", capabilities: `[]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			entry := map[string]json.RawMessage{}
			if test.url != "" {
				entry["url"] = json.RawMessage(test.url)
			}
			if test.capabilities != "" {
				entry["unknownProperties"] = json.RawMessage(`{"capabilities":` + test.capabilities + `}`)
			}
			encoded, err := json.Marshal(entry)
			if err != nil {
				t.Fatal(err)
			}
			got := ObservationDisplayFromEntry([]ObservationField{ObservationFieldDisplayName, ObservationFieldURL, ObservationFieldCapabilities}, normalized, encoded)
			if got.DisplayName != "Agent" || got.Description != "" || got.URL != test.wantURL || !reflect.DeepEqual(got.Capabilities, test.wantCapabilities) {
				t.Fatalf("display = %#v", got)
			}
		})
	}
	unnormalized := normalized
	unnormalized.NormalizedEntryDigest = ""
	if got := ObservationDisplayFromEntry([]ObservationField{ObservationFieldDisplayName, ObservationFieldURL}, unnormalized, []byte(`{"url":"https://remote.example/a"}`)); !reflect.DeepEqual(*got, ObservationDisplay{}) {
		t.Fatalf("unnormalized display = %#v", got)
	}
	if got := ObservationDisplayFromEntry([]ObservationField{ObservationFieldURL}, normalized, []byte(`not json`)); !reflect.DeepEqual(*got, ObservationDisplay{}) {
		t.Fatalf("undecodable entry display = %#v", got)
	}
	// A NUL escape elsewhere in the entry does not hide valid values.
	if got := ObservationDisplayFromEntry([]ObservationField{ObservationFieldURL, ObservationFieldCapabilities}, normalized, []byte(`{"data":{"note":"a\u0000b"},"url":"https://remote.example/a","unknownProperties":{"capabilities":["A"]}}`)); !reflect.DeepEqual(*got, ObservationDisplay{URL: "https://remote.example/a", Capabilities: []string{"A"}}) {
		t.Fatalf("NUL-bearing entry display = %#v", got)
	}
}

func TestObservationDisplayListsAndUpdatedAtStayWithinTheirBounds(t *testing.T) {
	normalized := Observation{NormalizedEntryDigest: "sha256:" + strings.Repeat("a", 64)}
	repeat := func(count int, value string) []string {
		values := make([]string, count)
		for index := range values {
			values[index] = value
		}
		return values
	}
	encode := func(value any) json.RawMessage {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	longestTag := strings.Repeat("é", maxCatalogSearchTagCharacters)
	for _, test := range []struct {
		name          string
		tags          json.RawMessage
		updatedAt     json.RawMessage
		wantTags      []string
		wantUpdatedAt string
	}{
		{name: "valid", tags: encode([]string{"finance", "ledger"}), updatedAt: encode("2025-03-04T05:06:07Z"), wantTags: []string{"finance", "ledger"}, wantUpdatedAt: "2025-03-04T05:06:07Z"},
		{name: "longest and offset", tags: encode(repeat(maxCatalogSearchTags, longestTag)), updatedAt: encode("2025-03-04T05:06:07.123456789+05:30"), wantTags: repeat(maxCatalogSearchTags, longestTag), wantUpdatedAt: "2025-03-04T05:06:07.123456789+05:30"},
		{name: "too many tags", tags: encode(repeat(maxCatalogSearchTags+1, "a"))},
		{name: "tag too long", tags: encode([]string{strings.Repeat("a", maxCatalogSearchTagCharacters+1)})},
		{name: "blank tag", tags: encode([]string{"a", " "})},
		{name: "tag control", tags: encode([]string{"a\tb"})},
		{name: "tag not text", tags: json.RawMessage(`["a",1]`)},
		{name: "empty and null", tags: json.RawMessage(`[]`), updatedAt: json.RawMessage(`null`)},
		{name: "date only", updatedAt: encode("2025-03-04")},
		{name: "not a time", updatedAt: encode("yesterday")},
		{name: "time not text", updatedAt: json.RawMessage(`1741064767`)},
		{name: "time too long", updatedAt: encode("2025-03-04T05:06:07." + strings.Repeat("1", maxObservationDisplayUpdatedAtBytes) + "Z")},
		{name: "time control", updatedAt: encode("2025-03-04T05:06:07Z\n")},
	} {
		t.Run(test.name, func(t *testing.T) {
			unknown := map[string]json.RawMessage{}
			if test.updatedAt != nil {
				unknown["updatedAt"] = test.updatedAt
			}
			entry := map[string]any{"unknownProperties": unknown}
			if test.tags != nil {
				entry["tags"] = test.tags
			}
			got := ObservationDisplayFromEntry([]ObservationField{ObservationFieldTags, ObservationFieldUpdatedAt}, normalized, encode(entry))
			if !reflect.DeepEqual(got.Tags, test.wantTags) || got.UpdatedAt != test.wantUpdatedAt {
				t.Fatalf("display = %#v", got)
			}
		})
	}

	// representativeQueries come from the verified search projection, so they
	// need no entry; the response bounds still apply to the whole list.
	longestQuery := strings.Repeat("q", maxCatalogSearchQueryBytes)
	for _, test := range []struct {
		name    string
		queries []string
		want    []string
	}{
		{name: "valid", queries: []string{"Dispute a charge", "Reconcile an invoice"}, want: []string{"Dispute a charge", "Reconcile an invoice"}},
		{name: "longest", queries: repeat(maxCatalogSearchQueries, longestQuery), want: repeat(maxCatalogSearchQueries, longestQuery)},
		{name: "too many", queries: repeat(maxCatalogSearchQueries+1, "q")},
		{name: "too long", queries: []string{strings.Repeat("q", maxCatalogSearchQueryBytes+1)}},
		{name: "control", queries: []string{"a\nb"}},
		{name: "blank", queries: []string{"a", " "}},
		{name: "none", queries: nil},
	} {
		t.Run("queries "+test.name, func(t *testing.T) {
			observation := normalized
			observation.SearchQueries = test.queries
			got := ObservationDisplayFromEntry([]ObservationField{ObservationFieldRepresentativeQueries}, observation, nil)
			if !reflect.DeepEqual(got.RepresentativeQueries, test.want) {
				t.Fatalf("queries display = %#v", got)
			}
		})
	}
}

func TestObservationDisplayEndpointAndTransportComeFromTheMetadataObject(t *testing.T) {
	normalized := Observation{NormalizedEntryDigest: "sha256:" + strings.Repeat("a", 64)}
	for _, test := range []struct {
		name, metadata          string
		wantEndpoint, wantTrans string
	}{
		{name: "streamable http", metadata: `{"endpoint":"https://remote.example/mcp","transport":"streamable-http"}`, wantEndpoint: "https://remote.example/mcp", wantTrans: "streamable-http"},
		{name: "sse and longest token", metadata: `{"endpoint":"http://remote.example/sse","transport":"` + strings.Repeat("s", maxObservationDisplayTransportCharacters) + `"}`, wantEndpoint: "http://remote.example/sse", wantTrans: strings.Repeat("s", maxObservationDisplayTransportCharacters)},
		{name: "relative endpoint", metadata: `{"endpoint":"/mcp","transport":"sse"}`, wantTrans: "sse"},
		{name: "script endpoint", metadata: `{"endpoint":"javascript:alert(1)"}`},
		{name: "endpoint not text", metadata: `{"endpoint":{"url":"https://remote.example/mcp"}}`},
		{name: "token too long", metadata: `{"transport":"` + strings.Repeat("s", maxObservationDisplayTransportCharacters+1) + `"}`},
		{name: "token with space", metadata: `{"transport":"two words"}`},
		{name: "token not text", metadata: `{"transport":["sse"]}`},
		{name: "empty token", metadata: `{"transport":""}`},
		{name: "no metadata", metadata: `null`},
		{name: "metadata not an object", metadata: `"https://remote.example/mcp"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := ObservationDisplayFromEntry([]ObservationField{ObservationFieldEndpoint, ObservationFieldTransport}, normalized, []byte(`{"url":"https://remote.example/server.json","metadata":`+test.metadata+`}`))
			if got.Endpoint != test.wantEndpoint || got.Transport != test.wantTrans {
				t.Fatalf("display = %#v", got)
			}
		})
	}
}
