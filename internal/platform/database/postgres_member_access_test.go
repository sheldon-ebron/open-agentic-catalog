package database

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
)

func TestAuthorizationMemberContributionsRetainOnlyCompletePaths(t *testing.T) {
	actor := authorizationUnitActor()
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	const groupAssignmentID = "00000000-0000-7000-8000-000000000048"
	const groupRoleID = "00000000-0000-7000-8000-000000000050"
	request := identity.AuthorizationPageRequest{MembershipID: authorizationTargetMember, AfterID: authorizationAfterID,
		Limit: 2, AuthorizationRevision: authorizationAdmittedRevision}
	failure := errors.New("member access projection interrupted")
	for _, tc := range []struct {
		name             string
		inactive         string
		failAt           string
		empty            bool
		foreignRealm     bool
		directEffective  bool
		groupedEffective bool
	}{
		{name: "active direct and grouped grants", directEffective: true, groupedEffective: true},
		{name: "no grants still returns the member", empty: true},
		{name: "direct grant in another realm", foreignRealm: true, directEffective: true},
		{name: "suspended member", inactive: "member"},
		{name: "inactive realm", inactive: "realm"},
		{name: "revoked grant with an archived group role", inactive: "role", directEffective: true},
		{name: "revoked direct grant", inactive: "assignment", groupedEffective: true},
		{name: "suspended group", inactive: "group", directEffective: true},
		{name: "revoked group membership", inactive: "relation", directEffective: true},
		{name: "member lookup failure", failAt: "member"},
		{name: "realm lookup failure", failAt: "realm"},
		{name: "selection failure", failAt: "select"},
		{name: "invalid reference row", failAt: "reference"},
		{name: "incomplete selection", failAt: "iterate"},
		{name: "second assignment missing", failAt: "group assignment"},
		{name: "second role unavailable", failAt: "group role"},
		{name: "group unavailable", failAt: "group"},
		{name: "relation unavailable", failAt: "relation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			member := identity.Membership{ID: authorizationTargetMember, TenantID: actor.TenantID, RealmID: actor.RealmID, Subject: "reviewed-member",
				ActorType: identity.ActorHuman, State: identity.MembershipActive, Revision: 1, CreatedAt: at, UpdatedAt: at}
			if tc.foreignRealm {
				member.RealmID = "00000000-0000-7000-8000-000000000049"
			}
			role := identity.RoleDefinition{ID: authorizationRoleID, TenantID: actor.TenantID, Name: "Test role", Description: "Test description",
				State: identity.DefinitionActive, Revision: 1, CreatedAt: at, UpdatedAt: at, Permissions: []identity.Permission{"resource.read"}, NamespaceCapable: true}
			groupRole := identity.RoleDefinition{ID: groupRoleID, TenantID: actor.TenantID, Name: "Group reader", Description: "Read content through the group",
				State: identity.DefinitionActive, Revision: 1, CreatedAt: at, UpdatedAt: at, Permissions: []identity.Permission{"resource.read_content"}, NamespaceCapable: true}
			group := identity.AccessGroup{ID: authorizationGroupID, TenantID: actor.TenantID, RealmID: actor.RealmID, Name: "Test group", Description: "Test description",
				State: identity.GroupActive, Revision: 1, CreatedAt: at, UpdatedAt: at}
			if tc.inactive == "member" {
				member.State = identity.MembershipSuspended
			}
			if tc.inactive == "role" {
				groupRole.State, groupRole.Revision = identity.DefinitionArchived, 2
			}
			if tc.inactive == "group" {
				group.State = identity.GroupSuspended
			}
			direct := identity.AccessAssignment{ID: authorizationAssignmentID, TenantID: member.TenantID, RealmID: member.RealmID,
				RoleDefinitionID: role.ID, MembershipID: member.ID, NamespaceID: authorizationNamespaceID, Revision: 1,
				State: identity.AssignmentActive, GrantedBy: actor.Subject, GrantReason: "Direct role", GrantedAt: at}
			grouped := direct
			grouped.ID, grouped.GroupID, grouped.RoleDefinitionID, grouped.MembershipID = groupAssignmentID, group.ID, groupRole.ID, ""
			if tc.inactive == "role" {
				// Role archival requires its retained grants to be revoked first.
				grouped.State, grouped.Revision, grouped.RevokedAt = identity.AssignmentRevoked, 2, &at
				grouped.RevokedBy, grouped.RevokeReason = actor.Subject, "Role retired"
			}
			relation := identity.GroupMember{ID: authorizationGroupMemberID, TenantID: member.TenantID, RealmID: member.RealmID,
				GroupID: group.ID, MembershipID: member.ID, State: identity.AssignmentActive, Revision: 1,
				AddedBy: actor.Subject, AddReason: "Reviewed membership", AddedAt: at}
			if tc.inactive == "assignment" {
				direct.State, direct.Revision, direct.RevokedAt = identity.AssignmentRevoked, 2, &at
				direct.RevokedBy, direct.RevokeReason = actor.Subject, "Role removed"
			}
			if tc.inactive == "relation" {
				relation.State, relation.Revision, relation.RevokedAt = identity.AssignmentRevoked, 2, &at
				relation.RevokedBy, relation.RevokeReason = actor.Subject, "Membership removed"
			}
			roleRow := authorizationRoleRow(actor, "", role.State, role.Revision, at, "resource.read")
			groupRoleRow := scriptedValueRow([]any{groupRoleID, actor.TenantID, "", false, "Group reader", "Read content through the group",
				groupRole.State, groupRole.Revision, at, at, []identity.Permission{"resource.read_content"}})
			steps := []struct {
				name string
				row  pgx.Row
				args []any
			}{
				{"member", authorizationMembershipRow(member), []any{actor.TenantID, member.ID}},
				{"realm", scriptedValueRow([]any{tc.inactive != "realm"}), []any{actor.TenantID, member.RealmID}},
				{"direct assignment", authorizationAssignmentRow(direct), []any{actor.TenantID, direct.ID}},
				{"direct role", roleRow, []any{actor.TenantID, role.ID}},
				{"group assignment", authorizationAssignmentRow(grouped), []any{actor.TenantID, grouped.ID}},
				{"group role", groupRoleRow, []any{actor.TenantID, groupRoleID}},
				{"group", authorizationGroupRow(actor, group.State, group.Revision, at), []any{actor.TenantID, actor.RealmID, group.ID}},
				{"relation", scriptedValueRow(authorizationGroupMemberValues(relation)), []any{actor.TenantID, actor.RealmID, relation.ID}},
			}
			page := &identityScriptedRows{values: [][]any{{direct.ID, ""}, {grouped.ID, relation.ID}}}
			if tc.foreignRealm {
				// The SQL selection supplies only direct references for another realm.
				page.values = page.values[:1]
				steps = steps[:4]
			}
			if tc.empty {
				page.values = nil
				steps = steps[:2]
			}
			result := identityQueryResult{rows: page}
			wantCode := identity.CodeDependency
			var wantCause error = failure
			switch tc.failAt {
			case "select":
				result = identityQueryResult{err: failure}
			case "reference":
				page.values[1] = []any{grouped.ID}
				wantCause = nil
			case "iterate":
				page.err = failure
			case "group assignment":
				wantCode, wantCause = identity.CodeNotFound, nil
			}
			var reads []pgx.Row
			var wantLookups [][]any
			for i, step := range steps {
				if i == 2 && (tc.failAt == "select" || tc.failAt == "reference" || tc.failAt == "iterate") {
					break
				}
				wantLookups = append(wantLookups, step.args)
				if step.name == tc.failAt {
					rowError := failure
					if wantCode == identity.CodeNotFound {
						rowError = pgx.ErrNoRows
					}
					reads = append(reads, scannerFunc(func(...any) error { return rowError }))
					break
				}
				reads = append(reads, step.row)
			}
			store, ctx, tx := authorizationReadStore(reads, result)
			got, err := store.ListMemberContributions(ctx, actor, request)
			if len(tx.queryRowArguments) < 1 || !reflect.DeepEqual(tx.queryRowArguments[1:], wantLookups) {
				t.Fatalf("contribution hydration lost selected tenant, realm, or row identities: %v", tx.queryRowArguments)
			}
			if tc.failAt == "member" || tc.failAt == "realm" {
				if len(tx.queryArguments) != 0 {
					t.Fatalf("selected assignments without member and realm evidence: %v", tx.queryArguments)
				}
			} else if !reflect.DeepEqual(tx.queryArguments, [][]any{{actor.TenantID, member.ID, actor.RealmID, member.RealmID, request.AfterID, request.Limit}}) ||
				tc.failAt != "select" && !page.closed {
				t.Fatalf("contribution page lost scope or leaked selected rows: %v, closed=%v", tx.queryArguments, page.closed)
			}
			if tc.failAt != "" {
				if !reflect.DeepEqual(got, identity.MemberContributionSelection{}) || identity.ErrorCodeOf(err) != wantCode || wantCause != nil && !errors.Is(err, wantCause) {
					t.Fatalf("partial member evidence disclosed: %+v, %v", got, err)
				}
				return
			}
			want := identity.MemberContributionSelection{Membership: member, Items: []identity.MemberContribution{
				{Assignment: direct, Role: role, Effective: tc.directEffective},
				{Assignment: grouped, Role: groupRole, Group: &group, Relation: &relation, Effective: tc.groupedEffective},
			}}
			if tc.foreignRealm {
				want.Items = want.Items[:1]
			}
			if tc.empty {
				want.Items = want.Items[:0]
			}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("member contribution page got=%+v want=%+v err=%v", got, want, err)
			}
		})
	}
}
