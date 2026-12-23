// Observation display units keep unselected and search-column pages on the
// existing statement, and read the normalized entry only for entry fields.
package database

import (
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
)

func TestObservationPagesProjectOnlySelectedDisplayValues(t *testing.T) {
	entry := []byte(`{"displayName":"Agent","url":"https://source.example.com/agent.json","data":{"note":"a\u0000b"},"tags":["agent"],"metadata":{"endpoint":"https://source.example.com/mcp","transport":"sse"},"unknownProperties":{"capabilities":["AgentTool"],"updatedAt":"2025-03-04T05:06:07Z"}}`)
	full := federation.ObservationDisplay{DisplayName: "Agent", Description: "Searchable agent", URL: "https://source.example.com/agent.json", Endpoint: "https://source.example.com/mcp", Transport: "sse", Capabilities: []string{"AgentTool"}, Tags: []string{"agent"}, RepresentativeQueries: []string{"find agent"}, UpdatedAt: "2025-03-04T05:06:07Z"}
	for _, mode := range []string{"page", "search"} {
		run := func(t *testing.T, fields []federation.ObservationField, extra ...any) (string, []any, *federation.ObservationDisplay) {
			t.Helper()
			store, tx, ctx, source := federationAdapterFixture(t)
			values := postgresObservationMetadataValues(source.CreatedAt, source.ID, "snapshot")
			if mode == "search" {
				values = append(values, 80)
			}
			values = append(values, extra...)
			tx.queryResults = []identityQueryResult{{rows: &identityScriptedRows{values: [][]any{values}}}}
			tx.queryRows = []pgx.Row{scriptedValueRow([]any{int64(7), false})}
			var display *federation.ObservationDisplay
			if mode == "page" {
				items, err := store.ListObservationPage(ctx, source.TenantID, federation.ObservationListRequest{SourceID: source.ID, CurrentOnly: true, Limit: 2, Fields: fields})
				if err != nil || len(items) != 1 {
					t.Fatalf("page = %#v, %v", items, err)
				}
				display = items[0].Display
			} else {
				items, err := store.SearchObservationPage(ctx, source.TenantID, federation.ObservationSearchRequest{Query: federation.SearchQuery{Kinds: []catalog.Kind{catalog.KindAgent}}, Limit: 2, Fields: fields})
				if err != nil || len(items) != 1 {
					t.Fatalf("search = %#v, %v", items, err)
				}
				display = items[0].Observation.Display
			}
			return tx.queryStatements[0], tx.queryArguments[0], display
		}
		t.Run(mode, func(t *testing.T) {
			baseQuery, baseArgs, display := run(t, nil)
			if display != nil {
				t.Fatalf("unselected display = %#v", display)
			}
			// Search-column fields reuse the unselected statement and bindings.
			query, args, display := run(t, []federation.ObservationField{federation.ObservationFieldDisplayName, federation.ObservationFieldDescription, federation.ObservationFieldRepresentativeQueries})
			if query != baseQuery || !reflect.DeepEqual(args, baseArgs) || display == nil || !reflect.DeepEqual(*display, federation.ObservationDisplay{DisplayName: "Agent", Description: "Searchable agent", RepresentativeQueries: []string{"find agent"}}) {
				t.Fatalf("search-column display = %#v; statement changed=%t", display, query != baseQuery)
			}
			// Entry fields add the normalized entry column and no binding.
			query, args, display = run(t, []federation.ObservationField{federation.ObservationFieldDisplayName, federation.ObservationFieldDescription, federation.ObservationFieldURL, federation.ObservationFieldEndpoint, federation.ObservationFieldTransport, federation.ObservationFieldCapabilities, federation.ObservationFieldTags, federation.ObservationFieldRepresentativeQueries, federation.ObservationFieldUpdatedAt}, entry)
			if !reflect.DeepEqual(args, baseArgs) || display == nil || !reflect.DeepEqual(*display, full) {
				t.Fatalf("entry display = %#v args=%v", display, args)
			}
			if !strings.Contains(query, ",normalized_entry_bytes") || strings.Contains(query, "raw_entry_bytes,") || strings.Contains(query, "->") {
				t.Fatalf("entry statement = %s", query)
			}
			// An observation without a normalized entry scans NULL.
			_, _, display = run(t, []federation.ObservationField{federation.ObservationFieldURL}, []byte(nil))
			if display == nil || !reflect.DeepEqual(*display, federation.ObservationDisplay{}) {
				t.Fatalf("missing projection display = %#v", display)
			}
		})
	}
}
