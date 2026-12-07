package database

import (
	"errors"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"
)

type semanticPolicyScanFailureRows struct {
	*identityScriptedRows
	failure error
}

func (rows semanticPolicyScanFailureRows) Scan(destinations ...any) error {
	if rows.index == 2 {
		return rows.failure
	}
	return rows.identityScriptedRows.Scan(destinations...)
}

func TestRestoreSemanticSchemaStopsOnIncompletePolicyRead(t *testing.T) {
	const schema = "restored_catalog"
	const tenantPredicate = "(tenant_id = (NULLIF(current_setting('app.tenant_id'::text, true), ''::text))::uuid)"
	_, checksum, err := semanticSchemaInput()
	if err != nil {
		t.Fatal(err)
	}
	scanFailure := errors.New("fixture policy row scan failed")
	iterationFailure := errors.New("fixture policy stream ended with an error")
	constraintQuery := errors.New("fixture stopped at constraint verification")
	for _, tc := range []struct {
		name         string
		scanErr      error
		iterationErr error
		wantErr      error
		wantQueries  int
		wantRows     int
	}{
		{name: "complete inventory reaches constraints", wantErr: constraintQuery, wantQueries: 2, wantRows: 4},
		{name: "second row scan fails", scanErr: scanFailure, wantErr: scanFailure, wantQueries: 1, wantRows: 2},
		{name: "iteration fails after complete row set", iterationErr: iterationFailure, wantErr: iterationFailure, wantQueries: 1, wantRows: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := &identityScriptedRows{values: [][]any{
				{"catalog_semantic_schema", true, false, false, "", "", false, "", ""},
				{"semantic_generations", true, true, true, "tenant_isolation", "*", true, tenantPredicate, tenantPredicate},
				{"semantic_members", true, true, true, "tenant_isolation", "*", true, tenantPredicate, tenantPredicate},
				{"semantic_vectors", true, true, true, "tenant_isolation", "*", true, tenantPredicate, tenantPredicate},
			}, err: tc.iterationErr}
			var policyRows pgx.Rows = rows
			if tc.scanErr != nil {
				policyRows = semanticPolicyScanFailureRows{identityScriptedRows: rows, failure: tc.scanErr}
			}
			tx := &identityScriptedTx{
				queryRows: []pgx.Row{
					scriptedValueRow([]any{schema}),
					scriptedValueRow([]any{true}),
					scriptedValueRow([]any{semanticSchemaVersion, checksum}),
					scriptedValueRow([]any{true}),
					scriptedValueRow([]any{true}),
				},
				queryResults: []identityQueryResult{{rows: policyRows}, {err: constraintQuery}},
			}

			err := verifyRestoredSemanticSchema(t.Context(), tx, schema)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("restore verification error = %v, want %v", err, tc.wantErr)
			}
			if !rows.closed || rows.index != tc.wantRows || len(tx.queryStatements) != tc.wantQueries || len(tx.queryRows) != 0 {
				t.Fatalf("rows closed=%t rows visited=%d queries=%d unread preflight rows=%d", rows.closed, rows.index, len(tx.queryStatements), len(tx.queryRows))
			}
			want := []any{schema, []string{"catalog_semantic_schema", "semantic_generations", "semantic_members", "semantic_vectors"}}
			if !reflect.DeepEqual(tx.queryArguments[0], want) {
				t.Fatalf("policy inventory arguments = %v, want %v", tx.queryArguments[0], want)
			}
		})
	}
}
