package database

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
)

const (
	authorizationGroupMemberID = "00000000-0000-7000-8000-000000000047"
	authorizationAfterID       = "00000000-0000-7000-8000-000000000040"
)

func authorizationGroupMemberValues(m identity.GroupMember) []any {
	return []any{m.ID, m.TenantID, m.RealmID, m.GroupID, m.MembershipID, m.State, m.Revision,
		m.AddedBy, m.AddReason, m.AddedAt, m.RevokedBy, m.RevokeReason, m.RevokedAt}
}

func authorizationMembershipRow(m identity.Membership) pgx.Row {
	return scriptedValueRow([]any{m.ID, m.TenantID, m.RealmID, m.Subject, m.ActorType, m.State, m.Revision, m.CreatedAt, m.UpdatedAt})
}

func authorizationReadStore(rows []pgx.Row, result identityQueryResult) (*PostgresIdentityStore, context.Context, *identityScriptedTx) {
	pool := &pgxpool.Pool{}
	tx := &identityScriptedTx{
		fakeCommandTx: &fakeCommandTx{},
		queryRows:     append([]pgx.Row{scriptedValueRow([]any{authorizationAdmittedRevision, []bool{true}})}, rows...),
		queryResults:  []identityQueryResult{result},
	}
	ctx := identityRepositoryContext(pool, tx)
	commandTransactionFrom(ctx).authorizationShared = true
	return &PostgresIdentityStore{repository: &PostgresRepository{pool: pool}}, ctx, tx
}

func TestAuthorizationChangeGroupMemberBindsMutationAndAudit(t *testing.T) {
	actor := authorizationUnitActor()
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	failure := errors.New("group membership persistence interrupted")
	for _, tc := range []struct {
		name, action string
		revoke       bool
		failWrite    bool
		failAudit    bool
	}{
		{name: "add", action: "authorization.group_member.added"},
		{name: "revoke from suspended group at the addition timestamp", action: "authorization.group_member.revoked", revoke: true},
		{name: "write unavailable", action: "authorization.group_member.added", failWrite: true},
		{name: "audit unavailable", action: "authorization.group_member.revoked", revoke: true, failAudit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			change := authorizationMutationChange(t, authorizationGroupMemberID, tc.action, "group_member", 0, at)
			params := identity.ChangeGroupMemberParams{AdministrationChange: change, GroupID: authorizationGroupID, MembershipID: authorizationTargetMember, Revoke: tc.revoke}
			want := identity.GroupMember{ID: authorizationGroupMemberID, TenantID: actor.TenantID, RealmID: actor.RealmID,
				GroupID: authorizationGroupID, MembershipID: authorizationTargetMember, State: identity.AssignmentActive,
				Revision: 1, AddedAt: at, AddedBy: actor.Subject, AddReason: change.Evidence.Reason}
			groupState := identity.GroupActive
			member := identity.Membership{ID: authorizationTargetMember, TenantID: actor.TenantID, RealmID: actor.RealmID,
				Subject: "group-recipient", ActorType: identity.ActorHuman, State: identity.MembershipActive, Revision: 1, CreatedAt: at, UpdatedAt: at}
			priorRow := authorizationMembershipRow(member)
			lookup := []any{actor.TenantID, actor.RealmID, authorizationGroupID, authorizationGroupMemberID}
			wantPriorLookup := []any{actor.TenantID, actor.RealmID, authorizationTargetMember}
			statement := "INSERT INTO access_group_members"
			wantArgs := []any{authorizationGroupMemberID, actor.TenantID, actor.RealmID, authorizationGroupID, authorizationTargetMember, actor.Subject, change.Evidence.Reason, at}
			var before identity.GroupMember
			if tc.revoke {
				groupState = identity.GroupSuspended
				params.ExpectedRevision = 1
				before = want
				priorRow = scriptedValueRow(authorizationGroupMemberValues(want))
				wantPriorLookup = lookup
				statement = "UPDATE access_group_members SET state='revoked'"
				wantArgs = append(append([]any(nil), lookup...), actor.Subject, change.Evidence.Reason, at)
				want.State, want.Revision, want.RevokedAt = identity.AssignmentRevoked, 2, &at
				want.RevokedBy, want.RevokeReason = actor.Subject, change.Evidence.Reason
			}
			rows := []pgx.Row{authorizationGroupRow(actor, groupState, 2, at), priorRow}
			if !tc.failWrite {
				rows = append(rows, scriptedValueRow(authorizationGroupMemberValues(want)))
			}
			store, ctx, tx := authorizationMutationStore(actor, rows...)
			if tc.failWrite {
				tx.execErrors = []error{nil, failure}
			}
			if tc.failAudit {
				tx.execErrors = []error{nil, nil, failure}
			}
			got, err := store.ChangeGroupMember(ctx, params)
			wantLookups := [][]any{{actor.TenantID, actor.RealmID, authorizationGroupID}, wantPriorLookup}
			if !tc.failWrite {
				wantLookups = append(wantLookups, lookup)
			}
			if len(tx.statements) < 2 || !strings.Contains(tx.statements[1], statement) || !reflect.DeepEqual(tx.arguments[1], wantArgs) ||
				len(tx.queryRowArguments) < 2 || !reflect.DeepEqual(tx.queryRowArguments[2:], wantLookups) {
				t.Fatalf("group member mutation lost tenant, realm, or target binding: writes=%v reads=%v err=%v", tx.arguments, tx.queryRowArguments, err)
			}
			if tc.failWrite || tc.failAudit {
				wantStatements := 2
				if tc.failAudit {
					wantStatements = 3
				}
				if got != (identity.GroupMember{}) || identity.ErrorCodeOf(err) != identity.CodeDependency || !errors.Is(err, failure) || tx.commits != 0 || tx.rollbacks != 1 || len(tx.statements) != wantStatements {
					t.Fatalf("persistence failure returned success or continued: got=%+v err=%v writes=%v", got, err, tx.statements)
				}
				if tc.failAudit && !strings.Contains(tx.statements[2], "INSERT INTO audit_events") {
					t.Fatal("failure did not reach audit persistence")
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, want) || tx.rollbacks != 0 || len(tx.statements) != 3 {
				t.Fatalf("group member transition got=%+v want=%+v err=%v writes=%v", got, want, err, tx.statements)
			}
			requireAuthorizationMutationAudit(t, tx, change, tc.action, "group_member", before, want)
		})
	}
}

func TestAuthorizationChangeGroupMemberRejectsIneligibleChanges(t *testing.T) {
	actor := authorizationUnitActor()
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name          string
		group         identity.GroupState
		member        identity.MembershipState
		revoke        bool
		relation      identity.AssignmentState
		revision      int64
		addedAtOffset time.Duration
		code          identity.ErrorCode
	}{
		{name: "archived group", group: identity.GroupArchived, code: identity.CodeConflict},
		{name: "suspended group", group: identity.GroupSuspended, member: identity.MembershipActive, code: identity.CodeConflict},
		{name: "inactive member", group: identity.GroupActive, member: identity.MembershipSuspended, code: identity.CodeConflict},
		{name: "stale revision", group: identity.GroupActive, revoke: true, relation: identity.AssignmentActive, revision: 1, code: identity.CodePreconditionFailed},
		{name: "already revoked", group: identity.GroupActive, revoke: true, relation: identity.AssignmentRevoked, revision: 2, code: identity.CodeConflict},
		{name: "revoke before addition", group: identity.GroupActive, revoke: true, relation: identity.AssignmentActive, revision: 2, addedAtOffset: time.Microsecond, code: identity.CodeConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action := "authorization.group_member.added"
			rows := []pgx.Row{authorizationGroupRow(actor, tc.group, 2, at)}
			if tc.revoke {
				action = "authorization.group_member.revoked"
				before := identity.GroupMember{ID: authorizationGroupMemberID, TenantID: actor.TenantID, RealmID: actor.RealmID,
					GroupID: authorizationGroupID, MembershipID: authorizationTargetMember, Revision: 2, State: tc.relation,
					AddedAt: at.Add(tc.addedAtOffset), AddedBy: actor.Subject, AddReason: "Previously added"}
				if tc.relation == identity.AssignmentRevoked {
					before.RevokedBy, before.RevokeReason, before.RevokedAt = actor.Subject, "Already revoked", &at
				}
				rows = append(rows, scriptedValueRow(authorizationGroupMemberValues(before)))
			} else if tc.member != "" {
				rows = append(rows, authorizationMembershipRow(identity.Membership{ID: authorizationTargetMember, TenantID: actor.TenantID,
					RealmID: actor.RealmID, Subject: "group-recipient", ActorType: identity.ActorHuman, State: tc.member,
					Revision: 1, CreatedAt: at, UpdatedAt: at}))
			}
			change := authorizationMutationChange(t, authorizationGroupMemberID, action, "group_member", tc.revision, at)
			store, ctx, tx := authorizationMutationStore(actor, rows...)
			got, err := store.ChangeGroupMember(ctx, identity.ChangeGroupMemberParams{
				AdministrationChange: change, GroupID: authorizationGroupID, MembershipID: authorizationTargetMember, Revoke: tc.revoke,
			})
			if got != (identity.GroupMember{}) {
				t.Fatalf("refused group membership was disclosed: %+v", got)
			}
			requireAuthorizationMutationRefusal(t, tx, err, tc.code)
		})
	}
}

func TestAuthorizationListGroupMembersScopesPage(t *testing.T) {
	actor := authorizationUnitActor()
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	request := identity.AuthorizationPageRequest{GroupID: authorizationGroupID, AfterID: authorizationAfterID, AuthorizationRevision: authorizationAdmittedRevision, Limit: 2}
	want := identity.GroupMember{ID: authorizationGroupMemberID, TenantID: actor.TenantID, RealmID: actor.RealmID,
		GroupID: authorizationGroupID, MembershipID: authorizationTargetMember, State: identity.AssignmentActive, Revision: 1,
		AddedAt: at, AddedBy: actor.Subject, AddReason: "Reviewed membership"}
	failure := errors.New("group member query interrupted")
	for _, mode := range []string{"bounded page", "group missing", "query failure"} {
		t.Run(mode, func(t *testing.T) {
			group := authorizationGroupRow(actor, identity.GroupActive, 1, at)
			rows := &identityScriptedRows{values: [][]any{authorizationGroupMemberValues(want)}}
			result := identityQueryResult{rows: rows}
			switch mode {
			case "group missing":
				group = scannerFunc(func(...any) error { return pgx.ErrNoRows })
			case "query failure":
				result = identityQueryResult{err: failure}
			}
			store, ctx, tx := authorizationReadStore([]pgx.Row{group}, result)
			got, err := store.ListGroupMembers(ctx, actor, request)
			if len(tx.queryRowArguments) != 2 || !reflect.DeepEqual(tx.queryRowArguments[1], []any{actor.TenantID, actor.RealmID, request.GroupID}) {
				t.Fatalf("group lookup used the wrong tenant or realm: %v", tx.queryRowArguments)
			}
			if mode == "group missing" {
				if got != nil || identity.ErrorCodeOf(err) != identity.CodeNotFound || len(tx.queryStatements) != 0 {
					t.Fatalf("missing scoped group reached the member page: got=%v err=%v", got, err)
				}
				return
			}
			if !reflect.DeepEqual(tx.queryArguments, [][]any{{actor.TenantID, actor.RealmID, request.GroupID, request.AfterID, request.Limit}}) {
				t.Fatalf("group member page lost its scope, cursor, or limit: %v", tx.queryArguments)
			}
			if mode == "query failure" {
				if got != nil || identity.ErrorCodeOf(err) != identity.CodeDependency || !errors.Is(err, failure) {
					t.Fatalf("failed group member page was disclosed: got=%v err=%v", got, err)
				}
			} else if err != nil || !reflect.DeepEqual(got, []identity.GroupMember{want}) || !rows.closed {
				t.Fatalf("group member page got=%+v err=%v closed=%v", got, err, rows.closed)
			}
		})
	}
}

func TestAuthorizationListAccessAssignmentsScopesFilters(t *testing.T) {
	actor := authorizationUnitActor()
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	want := identity.AccessAssignment{ID: authorizationAssignmentID, TenantID: actor.TenantID, RealmID: actor.RealmID,
		RoleDefinitionID: authorizationRoleID, GroupID: authorizationGroupID, NamespaceID: authorizationNamespaceID,
		State: identity.AssignmentActive, Revision: 1, GrantedBy: actor.Subject, GrantReason: "Scoped role", GrantedAt: at}
	failure := errors.New("assignment query interrupted")
	for _, mode := range []string{"role and group", "member", "role missing", "group missing", "query failure"} {
		t.Run(mode, func(t *testing.T) {
			request := identity.AuthorizationPageRequest{RoleDefinitionID: authorizationRoleID, GroupID: authorizationGroupID,
				AfterID: authorizationAfterID, AuthorizationRevision: authorizationAdmittedRevision, Limit: 2}
			assignment := want
			role := authorizationRoleRow(actor, "", identity.DefinitionActive, 1, at, "resource.read")
			group := authorizationGroupRow(actor, identity.GroupActive, 1, at)
			missing := scannerFunc(func(...any) error { return pgx.ErrNoRows })
			reads := []pgx.Row{role, group}
			wantLookups := [][]any{{actor.TenantID, authorizationRoleID}, {actor.TenantID, actor.RealmID, authorizationGroupID}}
			switch mode {
			case "member":
				request.RoleDefinitionID, request.GroupID, request.MembershipID = "", "", authorizationTargetMember
				assignment.GroupID, assignment.MembershipID = "", authorizationTargetMember
				reads, wantLookups = nil, nil
			case "role missing":
				reads, wantLookups = []pgx.Row{missing}, wantLookups[:1]
			case "group missing":
				reads[1] = missing
			}
			page := &identityScriptedRows{values: [][]any{authorizationAssignmentValues(assignment)}}
			result := identityQueryResult{rows: page}
			if mode == "query failure" {
				result = identityQueryResult{err: failure}
			}
			store, ctx, tx := authorizationReadStore(reads, result)
			got, err := store.ListAccessAssignments(ctx, actor, request)
			if len(tx.queryRowArguments) != len(wantLookups)+1 || len(wantLookups) > 0 && !reflect.DeepEqual(tx.queryRowArguments[1:], wantLookups) {
				t.Fatalf("assignment filters lost tenant or realm scope: %v", tx.queryRowArguments)
			}
			if mode == "role missing" || mode == "group missing" {
				if got != nil || identity.ErrorCodeOf(err) != identity.CodeNotFound || len(tx.queryStatements) != 0 {
					t.Fatalf("unavailable filter reached assignment page: got=%v err=%v", got, err)
				}
				return
			}
			if !reflect.DeepEqual(tx.queryArguments, [][]any{{actor.TenantID, request.AfterID, request.RoleDefinitionID, request.MembershipID, request.GroupID, request.Limit}}) {
				t.Fatalf("assignment page lost tenant, cursor, filters, or limit: %v", tx.queryArguments)
			}
			if mode == "query failure" {
				if got != nil || identity.ErrorCodeOf(err) != identity.CodeDependency || !errors.Is(err, failure) {
					t.Fatalf("failed assignment page was disclosed: got=%v err=%v", got, err)
				}
			} else if err != nil || !reflect.DeepEqual(got, []identity.AccessAssignment{assignment}) || !page.closed {
				t.Fatalf("assignment page got=%+v err=%v closed=%v", got, err, page.closed)
			}
		})
	}
}
