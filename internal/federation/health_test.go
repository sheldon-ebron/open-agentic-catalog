package federation

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
)

// Keep tenant grants independent so removing one permission does not remove
// the other grants bundled in the source administrator role.
type sourceTestPermissions struct {
	identity.PermissionStore
	grants []identity.Permission
}

func (p sourceTestPermissions) CheckPermissions(_ context.Context, _ identity.Actor, checks []identity.PermissionCheck) (identity.PermissionDecision, error) {
	decision := identity.PermissionDecision{Revision: 1}
	for _, check := range checks {
		decision.Allowed = append(decision.Allowed, check.NamespaceID == "" && slices.Contains(p.grants, check.Permission))
	}
	return decision, nil
}

func sourcePermissionContext(t *testing.T, tenant string, grants ...identity.Permission) context.Context {
	t.Helper()
	actor := identity.Actor{TenantID: tenant, RealmID: auditEvidenceRealmID, MembershipID: auditEvidenceMembershipID, ActorType: identity.ActorHuman, Subject: "source-operator"}
	return identity.WithActor(t.Context(), identity.BindPermissionStore(actor, sourceTestPermissions{grants: grants}))
}

func TestSourceHealthRefusalBeforeProbe(t *testing.T) {
	for _, tc := range []struct {
		name    string
		inspect bool
		readErr error
		want    catalog.ErrorCode
	}{
		{name: "read without inspect", want: catalog.CodeForbidden},
		{name: "lookup unavailable", inspect: true, readErr: catalog.E(catalog.CodeDependencyUnavailable, "source read unavailable"), want: catalog.CodeDependencyUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, store, _, evidence, source, _ := newChangePreviewTest(t)
			spy := &decisionSourceStore{Store: store, err: tc.readErr}
			manager.store = spy
			ctx := sourcePermissionContext(t, source.TenantID, identity.PermissionSourceRead)
			if tc.inspect {
				ctx = sourcePermissionContext(t, source.TenantID, identity.PermissionSourceRead, "source.inspect")
			}
			got, err := manager.CheckSourceHealth(ctx, source.ID)
			if catalog.ErrorCodeOf(err) != tc.want || got != (SourceHealth{}) || spy.writes != 0 {
				t.Fatalf("health=%+v error=%v writes=%d", got, err, spy.writes)
			}
			if tc.inspect {
				if len(spy.reads) != 1 || spy.reads[0] != [2]string{source.TenantID, source.ID} || !errors.Is(err, tc.readErr) {
					t.Fatalf("lookup failure lost its tenant or cause: reads=%v error=%v", spy.reads, err)
				}
			} else if len(spy.reads) != 0 {
				t.Fatal("unauthorized check read the saved source")
			}
			assertUnchangedPreviewSource(t, store, source, evidence, 0)
		})
	}
}

func TestSourceHealthCancellationDuringLookupPreventsProbe(t *testing.T) {
	// The fixture rejects any fetch, even one made with a canceled context.
	manager, store, _, evidence, source, _ := newChangePreviewTest(t)
	ctx, cancel := context.WithCancel(sourcePermissionContext(t, source.TenantID, identity.PermissionSourceRead, "source.inspect"))
	defer cancel()
	manager.store = livePagingReadStore{Store: store, read: func(ctx context.Context, tenant, key string) (Source, error) {
		saved, err := store.GetSource(ctx, tenant, key)
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		return saved, nil
	}}
	got, err := manager.CheckSourceHealth(ctx, source.ID)
	if !errors.Is(err, context.Canceled) || got != (SourceHealth{}) {
		t.Fatalf("health=%+v error=%v", got, err)
	}
	assertUnchangedPreviewSource(t, store, source, evidence, 0)
}

func TestSourceHealthClassifiesOneReadOnlyProbe(t *testing.T) {
	for _, tc := range []struct {
		name          string
		status        int
		fetchErr      error
		state, reason string
		internal      bool
	}{
		{name: "success", status: http.StatusNoContent, state: "healthy"},
		{name: "unauthorized", status: http.StatusUnauthorized, state: "degraded", reason: "auth_failed"},
		{name: "forbidden", status: http.StatusForbidden, state: "degraded", reason: "auth_failed"},
		{name: "upstream unavailable", status: http.StatusServiceUnavailable, state: "degraded", reason: "http_error"},
		{name: "policy changed", fetchErr: fetcher.ErrPolicyChanged, state: "failed", reason: "policy_changed"},
		{name: "policy denied", fetchErr: fetcher.ErrPolicyDenied, state: "failed", reason: "policy_denied"},
		{name: "invalid target", fetchErr: fetcher.ErrInvalidTarget, state: "failed", reason: "policy_denied"},
		{name: "credential unavailable", fetchErr: fetcher.ErrCredentialUnavailable, state: "failed", reason: "credential_unavailable"},
		{name: "unclassified failure", fetchErr: errors.New("unknown failure"), internal: true},
		{name: "below status range", status: 99, internal: true},
		{name: "above status range", status: 600, internal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, store, clock, evidence, source, _ := newChangePreviewTest(t)
			source.Status, source.Revision = SourcePaused, 4
			source.NetworkProfile, source.CredentialBinding = "reviewed-route", "reader-binding"
			source.LastCompleteSnapshotID = "00000000-0000-7000-8000-000000000033"
			store.sources[source.ID] = source
			spy := &decisionSourceStore{Store: store}
			manager.store = spy
			outbound := &livePagingFetcher{respond: func(context.Context, fetcher.Request) (fetcher.Result, error) {
				if tc.fetchErr != nil {
					return fetcher.Result{}, fmt.Errorf("private-probe-detail: %w", tc.fetchErr)
				}
				return fetcher.Result{Status: tc.status}, nil
			}}
			manager.fetcher = outbound
			ctx := sourcePermissionContext(t, source.TenantID, identity.PermissionSourceRead, "source.inspect")
			got, err := manager.CheckSourceHealth(ctx, source.ID)
			if len(spy.reads) != 1 || spy.reads[0] != [2]string{source.TenantID, source.ID} || spy.writes != 0 || len(outbound.requests) != 1 {
				t.Fatalf("reads=%v writes=%d probes=%d", spy.reads, spy.writes, len(outbound.requests))
			}
			request := outbound.requests[0]
			if !request.StatusOnly || request.URL != source.Endpoint || request.TenantID != source.TenantID || request.ExpectedPolicyDigest != source.PolicyDigest ||
				request.NetworkProfile != source.NetworkProfile || request.CredentialBinding != source.CredentialBinding {
				t.Fatal("probe lost the status-only restriction or saved source binding")
			}
			assertUnchangedPreviewSource(t, store, source, evidence, 0)
			if tc.internal {
				var problem *catalog.DomainError
				if !errors.As(err, &problem) || problem.Code != catalog.CodeInternal || strings.Contains(problem.Message, "private-probe-detail") || got != (SourceHealth{}) {
					t.Fatalf("unexpected probe result: health=%+v error=%v", got, err)
				}
				return
			}
			if err != nil || got.State != tc.state || got.ReasonCode != tc.reason || got.Reachable != (tc.status != 0) || got.HTTPStatus != tc.status ||
				got.SourceID != source.ID || got.SourceRevision != source.Revision || got.SourceStatus != source.Status || got.CheckedAt != clock.Now() || got.LatencyMS < 0 {
				t.Fatalf("health=%+v error=%v", got, err)
			}
		})
	}
}
