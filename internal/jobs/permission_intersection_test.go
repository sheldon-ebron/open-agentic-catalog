package jobs

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
)

type jobPermissionDecisions struct {
	identity.PermissionStore
	grants []identity.Permission
}

func (s jobPermissionDecisions) CheckPermissions(_ context.Context, _ identity.Actor, checks []identity.PermissionCheck) (identity.PermissionDecision, error) {
	allowed := make([]bool, len(checks))
	for i, check := range checks {
		allowed[i] = check.NamespaceID == "" && slices.Contains(s.grants, check.Permission)
	}
	return identity.PermissionDecision{Revision: 1, Allowed: allowed}, nil
}

func (s jobPermissionDecisions) WithPermissionAdmission(ctx context.Context, actor identity.Actor, checks []identity.PermissionCheck, work func(context.Context) error) error {
	decision, err := s.CheckPermissions(ctx, actor, checks)
	if err != nil {
		return err
	}
	if slices.Contains(decision.Allowed, false) {
		return identity.E(identity.CodeForbidden, "permission not granted by the fixture")
	}
	return work(ctx)
}

func TestCancelRequiresJobControlAndSourceFamilyPermissions(t *testing.T) {
	for _, trial := range []struct {
		name    string
		kind    string
		grants  []identity.Permission
		missing identity.Permission
	}{
		{"control", "source.sync", []identity.Permission{"source.manage", "source.inspect", "source.read", "job.read"}, "job.cancel"},
		{"family", "source.sync", []identity.Permission{"source.inspect", "source.read", "job.read", "job.cancel"}, "source.manage"},
		{"trust discovery", TrustKind, []identity.Permission{"source.manage", "source.inspect", "source.read", "source.read_evidence", "job.read", "job.cancel"}, "federation.discover"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			now := time.Date(2026, 8, 29, 10, 0, 0, 0, time.UTC)
			actor := identity.Actor{
				TenantID:     "00000000-0000-7000-8000-000000000001",
				MembershipID: "00000000-0000-7000-8000-000000000002",
				RealmID:      "00000000-0000-7000-8000-000000000003",
				Subject:      "operator",
				ActorType:    identity.ActorHuman,
			}
			evidence := &recordingJobEvidence{}
			store := NewMemoryStore(evidence)
			job := Job{
				ID: "00000000-0000-7000-8000-000000000004", TenantID: actor.TenantID, Actor: actor.MembershipID,
				Kind: trial.kind, State: StateQueued, PayloadVersion: 2, AttemptLimit: 3, NotBefore: now, CreatedAt: now, UpdatedAt: now,
				Payload: json.RawMessage(`{"sourceId":"00000000-0000-7000-8000-000000000005","sourceRevision":1,"trigger":"manual"}`),
			}
			if trial.kind == TrustKind {
				trust, _, _, _ := trustJobFixture(t)
				job.Payload, job.PayloadVersion = trust.Payload, trust.PayloadVersion
			}
			if err := ValidateActionablePayload(job); err != nil {
				t.Fatal("invalid Job control fixture", err)
			}
			if _, _, err := store.Enqueue(t.Context(), job); err != nil {
				t.Fatal(err)
			}
			validations := 0
			service, err := NewService(store, clock.NewFake(now), id.Generator{}, WithAuditEvidence(), WithTargetValidation(func(_ context.Context, got Job) error {
				if got.ID != job.ID || got.TenantID != job.TenantID || got.Kind != job.Kind {
					t.Fatalf("wrong Job reached target validation: %+v", got)
				}
				validations++
				return nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			contextFor := func(grants []identity.Permission) context.Context {
				t.Helper()
				valid, err := identity.ValidateCustomPermissions(grants)
				if err != nil {
					t.Fatal("invalid permission fixture", err)
				}
				return identity.WithActor(t.Context(), identity.BindPermissionStore(actor, jobPermissionDecisions{grants: valid}))
			}
			denied, err := service.Cancel(contextFor(trial.grants), job.ID, "Cancel selected work")
			if catalog.ErrorCodeOf(err) != catalog.CodeForbidden || denied.ID != "" || validations != 0 || len(evidence.records) != 0 {
				t.Fatalf("missing %s progressed cancellation: %+v, %v, validations=%d, audit=%d", trial.missing, denied, err, validations, len(evidence.records))
			}
			current, err := store.Get(t.Context(), actor.TenantID, job.ID)
			if err != nil || current.State != StateQueued || current.CancellationRequested {
				t.Fatalf("denied cancellation changed the Job: %+v, %v", current, err)
			}
			control := append(slices.Clone(trial.grants), trial.missing)
			cancelled, err := service.Cancel(contextFor(control), job.ID, "Cancel selected work")
			if err != nil || cancelled.State != StateCancelled || validations != 1 || len(evidence.records) != 1 {
				t.Fatalf("authorized control did not cancel: %+v, %v, validations=%d, audit=%d", cancelled, err, validations, len(evidence.records))
			}
			record := evidence.records[0]
			if record.Action != audit.ActionJobCancellationRequested || record.TargetID != job.ID || record.TenantID != actor.TenantID || record.Actor != actor.MembershipID {
				t.Fatalf("authorized cancellation emitted unbound evidence: %+v", record)
			}
		})
	}
}
