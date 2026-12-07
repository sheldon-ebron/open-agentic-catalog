package database

import (
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
)

func TestOrderedCatalogSearchBindsColumnCursorAndPageLimit(t *testing.T) {
	const tenant = restoreTestTenant
	for _, backend := range []struct {
		name, alias             string
		sortArg, nameArg, idArg string
		limitArg                string
		argCount, tenantArg     int
	}{
		{name: "local", alias: "page.", sortArg: "$12::text", nameArg: "$13", idArg: "$14", limitArg: "$15", argCount: 16, tenantArg: 1},
		{name: "indexed", alias: "selected.", sortArg: "$10::text", nameArg: "$11", idArg: "$12", limitArg: "$13", argCount: 13, tenantArg: 0},
	} {
		for _, order := range []struct {
			value                            catalog.SearchOrder
			sortValue, column, op, direction string
		}{
			{value: catalog.SearchOrderNameAsc, column: "sort_name", op: ">", direction: "ASC"},
			{value: catalog.SearchOrderPublisherDesc, sortValue: "example publisher", column: "sort_value", op: "<", direction: "DESC"},
		} {
			t.Run(backend.name+"/"+string(order.value), func(t *testing.T) {
				const limit = 2
				position := catalog.CatalogSearchPosition{
					SortValue: order.sortValue, Score: 20, DisplayName: "last name", ResultID: backend.name + ":last",
				}
				query := catalog.SearchQuery{Order: order.value}
				rows := &identityScriptedRows{}
				tx := &identityScriptedTx{
					fakeCommandTx: &fakeCommandTx{},
					queryRows:     []pgx.Row{scriptedValueRow([]any{int64(7), false})},
					queryResults:  []identityQueryResult{{rows: rows}},
				}
				// Return a terminal page after the sole matching result.
				// The driver records the bounded selection without SQL or hydration.
				if backend.name == "local" {
					rows.values = [][]any{{1, (*string)(nil), (*int)(nil)}}
					page, err := searchCatalogTx(t.Context(), tx, tenant, catalog.CatalogSearchRepositoryRequest{
						Query: query, After: &position, ExpectedGeneration: "7", Limit: limit,
					})
					if err != nil || page.Generation != "7" || page.Total != 1 || page.Items == nil || len(page.Items) != 0 || page.HasMore {
						t.Fatalf("local terminal page = %+v, %v", page, err)
					}
				} else {
					tx.queryRows = append(tx.queryRows, scriptedValueRow([]any{1}))
					page, err := searchIndexedCatalogTx(t.Context(), tx, tenant, catalog.FederatedCatalogSearchRequest{
						Query: query, After: &position, ExpectedGeneration: "7", Limit: limit,
					})
					if err != nil || page.Generation != "7" || page.IndexedTotal != 1 || page.Indexed == nil || len(page.Indexed) != 0 || page.HasMore {
						t.Fatalf("indexed terminal page = %+v, %v", page, err)
					}
				}
				if !rows.closed || len(tx.queryArguments) != 1 {
					t.Fatalf("expected one closed selection, got %d queries and closed=%t", len(tx.queryArguments), rows.closed)
				}
				args := tx.queryArguments[0]
				wantTail := []any{true, order.sortValue, "last name", backend.name + ":last", limit + 1}
				if len(args) != backend.argCount || args[backend.tenantArg] != tenant ||
					!reflect.DeepEqual(args[len(args)-len(wantTail):], wantTail) {
					t.Fatalf("ordered page lost the text cursor or bound: args=%v want suffix=%v", args, wantTail)
				}
				primaryArg := backend.sortArg
				orderBy := "ORDER BY " + order.column + ` COLLATE "C" ` + order.direction
				outputOrder := "ORDER BY " + backend.alias + order.column + ` COLLATE "C" ` + order.direction
				if order.column == "sort_name" {
					primaryArg = backend.nameArg
				} else {
					orderBy += `,sort_name COLLATE "C",result_id`
					outputOrder += "," + backend.alias + `sort_name COLLATE "C",` + backend.alias + "result_id"
				}
				sql := tx.queryStatements[0]
				for _, fragment := range []string{
					order.column + order.op + primaryArg + ` COLLATE "C"`,
					order.column + "=" + primaryArg + ` COLLATE "C" AND (sort_name>` + backend.nameArg +
						` COLLATE "C" OR (sort_name=` + backend.nameArg + ` COLLATE "C" AND result_id>` + backend.idArg,
					orderBy,
					outputOrder,
					"LIMIT " + backend.limitArg,
				} {
					if !strings.Contains(sql, fragment) {
						t.Fatalf("ordered page query is missing %q", fragment)
					}
				}
			})
		}
	}
}
