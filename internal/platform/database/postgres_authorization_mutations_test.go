package database

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
)

const (
	authorizationRoleID                 = "00000000-0000-7000-8000-000000000041"
	authorizationGroupID                = "00000000-0000-7000-8000-000000000042"
	authorizationAssignmentID           = "00000000-0000-7000-8000-000000000043"
	authorizationTargetMember           = "00000000-0000-7000-8000-000000000044"
	authorizationNamespaceID            = "00000000-0000-7000-8000-000000000045"
	authorizationAdmittedRevision int64 = 9
)

func authorizationMutationChange(t *testing.T, id, action, target string, revision int64, at time.Time) identity.AdministrationChange {
	t.Helper()
	actor := authorizationUnitActor()
	record, err := audit.NewRecord("00000000-0000-7000-8000-000000000046", actor.TenantID,
		audit.Principal{ID: actor.MembershipID, Type: audit.PrincipalCatalogMembership, RealmID: actor.RealmID, ActorType: string(actor.ActorType)},
		action, target, id, "Reviewed unit-test change", audit.Execution{RequestID: "authorization-unit"}, nil, at)
	if err != nil {
		t.Fatal(err)
	}
	return identity.AdministrationChange{Actor: actor, ID: id, ExpectedRevision: revision, At: at,
		Evidence: identity.ChangeEvidence{FormatVersion: record.FormatVersion, AuditID: record.ID, Actor: record.Actor,
			Action: record.Action, TargetType: record.TargetType, TargetID: record.TargetID, Reason: record.Reason,
			RequestID: record.RequestID, Details: record.Details, At: record.At}}
}

func authorizationMutationStore(actor identity.Actor, rows ...pgx.Row) (*PostgresIdentityStore, context.Context, *identityScriptedTx) {
	pool := &pgxpool.Pool{}
	// Admission reads current permission and the locked tenant before the mutation reads its targets.
	admission := make([]pgx.Row, 0, len(rows)+2)
	admission = append(admission, scriptedValueRow([]any{authorizationAdmittedRevision, []bool{true}}), scriptedValueRow([]any{actor.TenantID}))
	tx := &identityScriptedTx{fakeCommandTx: &fakeCommandTx{}, queryRows: append(admission, rows...)}
	ctx := identity.WithPermissionContext(identity.WithActor(identityRepositoryContext(pool, tx), actor))
	return &PostgresIdentityStore{repository: &PostgresRepository{pool: pool}}, ctx, tx
}

func authorizationRoleRow(actor identity.Actor, key string, state identity.DefinitionState, revision int64, at time.Time, permissions ...identity.Permission) pgx.Row {
	return scriptedValueRow([]any{authorizationRoleID, actor.TenantID, key, key != "", "Test role", "Test description", state, revision, at, at, permissions})
}

func authorizationGroupRow(actor identity.Actor, state identity.GroupState, revision int64, at time.Time) pgx.Row {
	return scriptedValueRow([]any{authorizationGroupID, actor.TenantID, actor.RealmID, "Test group", "Test description", state, revision, at, at})
}

func authorizationAssignmentRow(a identity.AccessAssignment) pgx.Row {
	return scriptedValueRow(authorizationAssignmentValues(a))
}

func authorizationAssignmentValues(a identity.AccessAssignment) []any {
	return []any{a.ID, a.TenantID, a.RealmID, a.RoleDefinitionID, a.MembershipID, a.GroupID, a.NamespaceID, a.State,
		a.Revision, a.GrantedBy, a.GrantReason, a.GrantedAt, a.RevokedBy, a.RevokeReason, a.RevokedAt}
}

func requireAuthorizationMutationRefusal(t *testing.T, tx *identityScriptedTx, err error, code identity.ErrorCode) {
	t.Helper()
	if identity.ErrorCodeOf(err) != code || tx.rollbacks != 1 || tx.commits != 0 {
		t.Fatalf("expected %s and a rollback without commit: err=%v rollback=%d commit=%d", code, err, tx.rollbacks, tx.commits)
	}
	if len(tx.statements) != 1 || !strings.Contains(tx.statements[0], "pg_advisory_xact_lock") {
		t.Fatalf("refusal issued a write or an audit: %v", tx.statements)
	}
	if len(tx.queryRows) != 0 {
		t.Fatalf("refusal did not reach the intended check: %d unused rows", len(tx.queryRows))
	}
}

func requireAuthorizationMutationAudit(t *testing.T, tx *identityScriptedTx, change identity.AdministrationChange, action, target string, before, after any) {
	t.Helper()
	if len(tx.queryRows) != 0 || tx.commits != 0 || len(tx.authorizationLocks) != 1 ||
		!reflect.DeepEqual(tx.authorizationLockArgs[0], []any{change.Actor.TenantID}) ||
		!reflect.DeepEqual(tx.queryRowArguments[0], []any{change.Actor.TenantID, change.Actor.MembershipID,
			change.Actor.RealmID, change.Actor.Subject, change.Actor.ActorType, []string{"access.manage"}, []string{""}}) {
		t.Fatalf("mutation did not use the enclosing transaction and the current tenant-scoped admission: %v", tx.queryRowArguments)
	}
	details := map[string]json.RawMessage{}
	var facts struct {
		Before json.RawMessage `json:"before"`
		After  json.RawMessage `json:"after"`
	}
	arg := tx.arguments[len(tx.arguments)-1]
	if len(arg) != 13 || !strings.Contains(tx.statements[len(tx.statements)-1], "INSERT INTO audit_events") ||
		!reflect.DeepEqual(arg[1:9], []any{change.Evidence.AuditID, change.Actor.TenantID, change.Actor.MembershipID,
			action, target, change.ID, change.Evidence.Reason, change.Evidence.RequestID}) || arg[12] != change.At {
		t.Fatalf("wrong audit binding: %v", arg)
	}
	detailsJSON, ok := arg[11].([]byte)
	if !ok {
		t.Fatalf("expected encoded audit details, got %T", arg[11])
	}
	if err := json.Unmarshal(detailsJSON, &details); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(details["facts"], &facts); err != nil {
		t.Fatal(err)
	}
	expected, err := json.Marshal(after)
	if err != nil {
		t.Fatal(err)
	}
	decision := identity.WithPermissionContext(identity.WithActor(t.Context(), change.Actor))
	identity.SetPermissionRevision(decision, authorizationAdmittedRevision)
	if string(facts.After) != string(expected) || string(details["authorizationDigest"]) != `"`+identity.DecisionDigest(decision)+`"` {
		t.Fatalf("audit did not retain the resulting state and policy decision: %s", detailsJSON)
	}
	if before == nil {
		if len(facts.Before) != 0 {
			t.Fatalf("creation audit unexpectedly retained prior state: %s", facts.Before)
		}
		return
	}
	expected, err = json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	if string(facts.Before) != string(expected) {
		t.Fatalf("audit prior state = %s, want %s", facts.Before, expected)
	}
}

func TestAuthorizationGrantRefusesInvalidTargets(t *testing.T) {
	actor := authorizationUnitActor()
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	active := authorizationRoleRow(actor, "", identity.DefinitionActive, 1, at, "resource.read")
	for _, tc := range []struct {
		name  string
		input identity.AccessAssignmentInput
		rows  []pgx.Row
		code  identity.ErrorCode
	}{
		{name: "archived role", rows: []pgx.Row{authorizationRoleRow(actor, "", identity.DefinitionArchived, 2, at)}, code: identity.CodeConflict},
		{name: "no target", rows: []pgx.Row{active}, code: identity.CodeInvalidArgument},
		{name: "two targets", input: identity.AccessAssignmentInput{MembershipID: authorizationTargetMember, GroupID: authorizationGroupID},
			rows: []pgx.Row{active}, code: identity.CodeInvalidArgument},
		{name: "tenant-only role at namespace", input: identity.AccessAssignmentInput{MembershipID: authorizationTargetMember, NamespaceID: authorizationNamespaceID},
			rows: []pgx.Row{authorizationRoleRow(actor, "", identity.DefinitionActive, 1, at, "access.manage")}, code: identity.CodeInvalidArgument},
		{name: "unknown namespace", input: identity.AccessAssignmentInput{MembershipID: authorizationTargetMember, NamespaceID: authorizationNamespaceID},
			rows: []pgx.Row{active, scriptedValueRow([]any{false})}, code: identity.CodeNotFound},
		{name: "suspended group", input: identity.AccessAssignmentInput{GroupID: authorizationGroupID},
			rows: []pgx.Row{active, authorizationGroupRow(actor, identity.GroupSuspended, 2, at)}, code: identity.CodeConflict},
		{name: "protected administrator group grant", input: identity.AccessAssignmentInput{GroupID: authorizationGroupID},
			rows: []pgx.Row{authorizationRoleRow(actor, "tenant_admin", identity.DefinitionActive, 1, at), authorizationGroupRow(actor, identity.GroupActive, 1, at)}, code: identity.CodeConflict},
		{name: "suspended member", input: identity.AccessAssignmentInput{MembershipID: authorizationTargetMember},
			rows: []pgx.Row{active, scriptedValueRow([]any{authorizationTargetMember, actor.TenantID, actor.RealmID, "other member", identity.ActorHuman, identity.MembershipSuspended, int64(2), at, at})}, code: identity.CodeConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			change := authorizationMutationChange(t, authorizationAssignmentID, "authorization.assignment.granted", "role_assignment", 0, at)
			input := tc.input
			input.RoleDefinitionID = authorizationRoleID
			store, ctx, tx := authorizationMutationStore(actor, tc.rows...)
			got, err := store.GrantAccessAssignment(ctx, identity.GrantAccessAssignmentParams{AdministrationChange: change, Input: input})
			if got != (identity.AccessAssignment{}) {
				t.Fatalf("refused grant returned a retained assignment: %+v", got)
			}
			requireAuthorizationMutationRefusal(t, tx, err, tc.code)
		})
	}
}

func TestAuthorizationGrantBindsMutationAndAudit(t *testing.T) {
	actor := authorizationUnitActor()
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	writeFailure := errors.New("synthetic audit write failure")
	for _, tc := range []struct {
		name, member, group, namespace string
		failAudit                      bool
	}{
		{name: "namespace grant to member", member: authorizationTargetMember, namespace: authorizationNamespaceID},
		{name: "tenant grant to group", group: authorizationGroupID},
		{name: "late audit failure", group: authorizationGroupID, failAudit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			change := authorizationMutationChange(t, authorizationAssignmentID, "authorization.assignment.granted", "role_assignment", 0, at)
			expected := identity.AccessAssignment{ID: change.ID, TenantID: actor.TenantID, RealmID: actor.RealmID,
				RoleDefinitionID: authorizationRoleID, MembershipID: tc.member, GroupID: tc.group, NamespaceID: tc.namespace,
				State: identity.AssignmentActive, Revision: 1, GrantedBy: actor.Subject, GrantReason: change.Evidence.Reason, GrantedAt: at}
			rows := []pgx.Row{authorizationRoleRow(actor, "", identity.DefinitionActive, 1, at, "resource.read")}
			wantReads := [][]any{{actor.TenantID, authorizationRoleID}}
			if tc.namespace != "" {
				rows = append(rows, scriptedValueRow([]any{true}))
				wantReads = append(wantReads, []any{actor.TenantID, tc.namespace})
			}
			if tc.group != "" {
				rows = append(rows, authorizationGroupRow(actor, identity.GroupActive, 1, at))
				wantReads = append(wantReads, []any{actor.TenantID, actor.RealmID, tc.group})
			} else {
				rows = append(rows, scriptedValueRow([]any{tc.member, actor.TenantID, actor.RealmID, "other member", identity.ActorHuman, identity.MembershipActive, int64(1), at, at}))
				wantReads = append(wantReads, []any{actor.TenantID, actor.RealmID, tc.member})
			}
			wantReads = append(wantReads, []any{actor.TenantID, change.ID})
			store, ctx, tx := authorizationMutationStore(actor, append(rows, authorizationAssignmentRow(expected))...)
			if tc.failAudit {
				tx.execErrors = []error{nil, nil, writeFailure}
			}
			input := identity.AccessAssignmentInput{RoleDefinitionID: authorizationRoleID, MembershipID: tc.member, GroupID: tc.group, NamespaceID: tc.namespace}
			got, err := store.GrantAccessAssignment(ctx, identity.GrantAccessAssignmentParams{AdministrationChange: change, Input: input})
			if tc.failAudit {
				if got != (identity.AccessAssignment{}) || identity.ErrorCodeOf(err) != identity.CodeDependency || !errors.Is(err, writeFailure) || tx.rollbacks != 1 {
					t.Fatalf("audit failure admitted grant: %+v, %v, rollbacks=%d", got, err, tx.rollbacks)
				}
			} else if err != nil || got != expected || tx.rollbacks != 0 {
				t.Fatalf("valid grant failed: %+v, %v, rollbacks=%d", got, err, tx.rollbacks)
			}
			args := []any{change.ID, actor.TenantID, actor.RealmID, authorizationRoleID, tc.member, tc.group, tc.namespace, actor.Subject, change.Evidence.Reason, at}
			if len(tx.statements) != 3 || !strings.Contains(tx.statements[1], "INSERT INTO role_assignments") || !reflect.DeepEqual(tx.arguments[1], args) {
				t.Fatalf("grant lost its exact target or scope: %v", tx.arguments)
			}
			if len(tx.queryRowArguments) < 2 || !reflect.DeepEqual(tx.queryRowArguments[2:], wantReads) {
				t.Fatalf("grant target lookups lost their tenant, realm or object bindings: %v", tx.queryRowArguments)
			}
			requireAuthorizationMutationAudit(t, tx, change, "authorization.assignment.granted", "role_assignment", nil, expected)
		})
	}
}

func TestAuthorizationRevokeChecksRevisionAndAdministratorContinuity(t *testing.T) {
	actor := authorizationUnitActor()
	beforeAt := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	at := beforeAt.Add(time.Minute)
	before := identity.AccessAssignment{ID: authorizationAssignmentID, TenantID: actor.TenantID, RealmID: actor.RealmID,
		RoleDefinitionID: authorizationRoleID, MembershipID: authorizationTargetMember, State: identity.AssignmentActive,
		Revision: 3, GrantedBy: actor.Subject, GrantReason: "Prior administrator grant", GrantedAt: beforeAt}
	for _, tc := range []struct {
		name           string
		state          identity.AssignmentState
		revision       int64
		at             time.Time
		administrators int
		code           identity.ErrorCode
	}{
		{"stale revision", identity.AssignmentActive, 2, at, 0, identity.CodePreconditionFailed},
		{"already revoked", identity.AssignmentRevoked, 3, at, 0, identity.CodeConflict},
		{"backwards timestamp", identity.AssignmentActive, 3, beforeAt.Add(-time.Second), 0, identity.CodeConflict},
		{"last administrator", identity.AssignmentActive, 3, at, 1, identity.CodeSeparationOfDuties},
		{name: "another administrator remains", state: identity.AssignmentActive, revision: 3, at: at, administrators: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			change := authorizationMutationChange(t, authorizationAssignmentID, "authorization.assignment.revoked", "role_assignment", tc.revision, tc.at)
			initial := before
			initial.State = tc.state
			rows := []pgx.Row{authorizationAssignmentRow(initial)}
			wantReads := [][]any{{actor.TenantID, actor.RealmID, change.ID}}
			if tc.administrators > 0 {
				rows = append(rows, authorizationRoleRow(actor, "tenant_admin", identity.DefinitionActive, 1, at), scriptedValueRow([]any{tc.administrators}))
				wantReads = append(wantReads, []any{actor.TenantID, authorizationRoleID}, []any{actor.TenantID})
			}
			expected := before
			expected.State, expected.Revision, expected.RevokedAt = identity.AssignmentRevoked, 4, &at
			expected.RevokedBy, expected.RevokeReason = actor.Subject, change.Evidence.Reason
			if tc.code == "" {
				rows = append(rows, authorizationAssignmentRow(expected))
				wantReads = append(wantReads, []any{actor.TenantID, change.ID})
			}
			store, ctx, tx := authorizationMutationStore(actor, rows...)
			got, err := store.RevokeAccessAssignment(ctx, change)
			if len(tx.queryRowArguments) < 2 || !reflect.DeepEqual(tx.queryRowArguments[2:], wantReads) {
				t.Fatalf("revocation lookups lost their tenant, realm or assignment bindings: %v", tx.queryRowArguments)
			}
			if tc.code != "" {
				requireAuthorizationMutationRefusal(t, tx, err, tc.code)
				return
			}
			args := []any{actor.TenantID, change.ID, actor.Subject, change.Evidence.Reason, at}
			if err != nil || !reflect.DeepEqual(got, expected) || tx.rollbacks != 0 || len(tx.statements) != 3 ||
				!strings.Contains(tx.statements[1], "UPDATE role_assignments") || !reflect.DeepEqual(tx.arguments[1], args) {
				t.Fatalf("revocation lost retained state or scope: %+v, %v, args=%v", got, err, tx.arguments)
			}
			requireAuthorizationMutationAudit(t, tx, change, "authorization.assignment.revoked", "role_assignment", before, expected)
		})
	}
}

func TestAuthorizationRoleDefinitionTransitions(t *testing.T) {
	actor := authorizationUnitActor()
	beforeAt := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	at := beforeAt.Add(time.Minute)
	for _, tc := range []struct {
		name, action, builtin      string
		archive, activeAssignments bool
		code                       identity.ErrorCode
	}{
		{name: "replace permissions", action: "authorization.role.updated"},
		{name: "archive unassigned role", action: "authorization.role.archived", archive: true},
		{name: "archive with active assignments", action: "authorization.role.archived", archive: true, activeAssignments: true, code: identity.CodeConflict},
		{name: "built-in role", action: "authorization.role.updated", builtin: "reader", code: identity.CodeConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			change := authorizationMutationChange(t, authorizationRoleID, tc.action, "role_definition", 2, at)
			before := identity.RoleDefinition{ID: change.ID, TenantID: actor.TenantID, Key: tc.builtin, Builtin: tc.builtin != "",
				Name: "Test role", Description: "Test description", State: identity.DefinitionActive, Revision: 2,
				CreatedAt: beforeAt, UpdatedAt: beforeAt, Permissions: []identity.Permission{"namespace.read"}, NamespaceCapable: true}
			rows := []pgx.Row{authorizationRoleRow(actor, before.Key, before.State, before.Revision, beforeAt, before.Permissions...)}
			input := identity.RoleDefinitionInput{Name: "Renamed role", Description: "Updated test description", Permissions: []identity.Permission{"resource.read"}}
			expected := before
			expected.Revision, expected.UpdatedAt = 3, at
			if tc.archive {
				rows = append(rows, scriptedValueRow([]any{tc.activeAssignments}))
				expected.State = identity.DefinitionArchived
			} else {
				expected.Name, expected.Description = input.Name, input.Description
				expected.Permissions = input.Permissions
			}
			if tc.code == "" {
				rows = append(rows, scriptedValueRow([]any{expected.ID, expected.TenantID, expected.Key, expected.Builtin, expected.Name,
					expected.Description, expected.State, expected.Revision, expected.CreatedAt, expected.UpdatedAt, expected.Permissions}))
			}
			store, ctx, tx := authorizationMutationStore(actor, rows...)
			got, err := store.SaveDefinition(ctx, identity.SaveDefinitionParams{AdministrationChange: change, Input: input, Archive: tc.archive})
			if tc.code != "" {
				requireAuthorizationMutationRefusal(t, tx, err, tc.code)
				return
			}
			if err != nil || !reflect.DeepEqual(got, expected) || tx.rollbacks != 0 {
				t.Fatalf("role transition = %+v, %v, rollbacks=%d", got, err, tx.rollbacks)
			}
			if tc.archive {
				if len(tx.statements) != 3 || !strings.Contains(tx.statements[1], "UPDATE role_definitions SET state='archived'") ||
					!reflect.DeepEqual(tx.arguments[1], []any{actor.TenantID, change.ID, at}) {
					t.Fatalf("role archival changed unexpected state: %v", tx.statements)
				}
			} else if len(tx.statements) != 5 || !strings.Contains(tx.statements[1], "UPDATE role_definitions SET name=") ||
				!reflect.DeepEqual(tx.arguments[1], []any{actor.TenantID, change.ID, input.Name, input.Description, at}) ||
				!strings.Contains(tx.statements[2], "DELETE FROM role_permissions") ||
				!strings.Contains(tx.statements[3], "INSERT INTO role_permissions") ||
				!reflect.DeepEqual(tx.arguments[2], []any{actor.TenantID, change.ID}) ||
				!reflect.DeepEqual(tx.arguments[3], []any{actor.TenantID, change.ID, identity.Permission("resource.read")}) {
				t.Fatalf("role did not replace permissions inside its own tenant and transaction: %v", tx.arguments)
			}
			requireAuthorizationMutationAudit(t, tx, change, tc.action, "role_definition", before, expected)
		})
	}
}

func TestAuthorizationGroupStateTransitions(t *testing.T) {
	actor := authorizationUnitActor()
	beforeAt := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	at := beforeAt.Add(time.Minute)
	for _, tc := range []struct {
		name, action    string
		from, to        identity.GroupState
		activeRelations bool
		code            identity.ErrorCode
	}{
		{name: "suspend", action: "authorization.group.suspended", from: identity.GroupActive, to: identity.GroupSuspended},
		{name: "reactivate", action: "authorization.group.reactivated", from: identity.GroupSuspended, to: identity.GroupActive},
		{name: "archive empty group", action: "authorization.group.archived", from: identity.GroupSuspended, to: identity.GroupArchived},
		{name: "archive with active relations", action: "authorization.group.archived", from: identity.GroupSuspended, to: identity.GroupArchived, activeRelations: true, code: identity.CodeConflict},
		{name: "reactivate active group", action: "authorization.group.reactivated", from: identity.GroupActive, to: identity.GroupActive, code: identity.CodeConflict},
		{name: "change archived group", action: "authorization.group.reactivated", from: identity.GroupArchived, to: identity.GroupActive, code: identity.CodeConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			change := authorizationMutationChange(t, authorizationGroupID, tc.action, "access_group", 2, at)
			before := identity.AccessGroup{ID: change.ID, TenantID: actor.TenantID, RealmID: actor.RealmID, Name: "Test group", Description: "Test description",
				State: tc.from, Revision: 2, CreatedAt: beforeAt, UpdatedAt: beforeAt}
			expected := before
			expected.State, expected.Revision, expected.UpdatedAt = tc.to, 3, at
			rows := []pgx.Row{authorizationGroupRow(actor, tc.from, 2, beforeAt)}
			if tc.to == identity.GroupArchived {
				rows = append(rows, scriptedValueRow([]any{tc.activeRelations}))
			}
			if tc.code == "" {
				rows = append(rows, scriptedValueRow([]any{expected.ID, expected.TenantID, expected.RealmID, expected.Name, expected.Description,
					expected.State, expected.Revision, expected.CreatedAt, expected.UpdatedAt}))
			}
			store, ctx, tx := authorizationMutationStore(actor, rows...)
			got, err := store.SaveGroup(ctx, identity.SaveGroupParams{AdministrationChange: change, Transition: tc.to})
			if tc.code != "" {
				requireAuthorizationMutationRefusal(t, tx, err, tc.code)
				return
			}
			if err != nil || got != expected || tx.rollbacks != 0 || len(tx.statements) != 3 ||
				!strings.Contains(tx.statements[1], "UPDATE access_groups SET state=") ||
				!reflect.DeepEqual(tx.arguments[1], []any{actor.TenantID, actor.RealmID, change.ID, tc.to, at}) {
				t.Fatalf("group transition lost state or realm scope: %+v, %v, args=%v", got, err, tx.arguments)
			}
			requireAuthorizationMutationAudit(t, tx, change, tc.action, "access_group", before, expected)
		})
	}
}
