package federation

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
)

type scriptedEgressPolicy struct {
	*controlledFetcher
	policy          EgressPolicy
	beforeFinalize  func()
	afterDigestRead func()
}

func (f *scriptedEgressPolicy) EgressPolicy() EgressPolicy { return f.policy }

func (f *scriptedEgressPolicy) PolicyDigest() string {
	digest := f.controlledFetcher.PolicyDigest()
	if f.afterDigestRead != nil {
		f.afterDigestRead()
	}
	return digest
}

func (f *scriptedEgressPolicy) FinalizeEgress(_ context.Context, digest string, complete func() error) error {
	if f.beforeFinalize != nil {
		f.beforeFinalize()
	}
	if digest != f.policy.Digest {
		return catalog.E(catalog.CodePreconditionFailed, "fixture policy changed")
	}
	return complete()
}

func TestScopedSourceApprovalPreservesProvenanceAcrossRetrievalGenerations(t *testing.T) {
	const endpoint = "https://owned-peer.invalid/ard.json"
	const profile = "peer"
	const manifest = `{"entries":[{"identifier":"urn:air:owned-peer.invalid:agents:example","type":"application/a2a-agent-card+json","data":{"name":"Fixture"}}]}`
	grant := "sha256:" + strings.Repeat("c", 64)
	policy := EgressPolicy{
		ID: "test-policy", Revision: 1, Digest: federationTestPolicyDigest,
		PrivateApproval: map[EgressGrant]string{{TenantID: auditEvidenceTenantID, Profile: profile}: grant},
	}
	outbound := &scriptedEgressPolicy{
		controlledFetcher: &controlledFetcher{digest: policy.Digest, results: map[string]fetcher.Result{
			http.MethodGet + " " + endpoint: {
				Status: 200, FinalURL: endpoint, MediaType: "application/ard+json", Body: []byte(manifest), BodyDigest: digestText(manifest),
			},
		}},
		policy: policy,
	}
	manager, err := NewManager(NewMemoryStore(), outbound, clock.NewFake(time.Date(2026, 9, 2, 10, 0, 0, 0, time.UTC)), id.Generator{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := auditEvidenceContext()
	inspection, err := manager.InspectWithAccess(ctx, InspectionInput{URL: endpoint, NetworkProfile: profile})
	if err != nil || len(outbound.requests) == 0 || outbound.requests[0].ExpectedPolicyDigest != policy.Digest {
		t.Fatalf("inspection did not bind the active generation: %+v, %v", inspection, err)
	}
	connection := ConnectInput{
		InspectionID: inspection.ID, DisplayName: "Owned peer", Reason: "Approve fixture",
		Scope: Scope{Kinds: []catalog.Kind{catalog.KindAgent}},
	}
	source, err := manager.Connect(ctx, connection)
	if err != nil || source.EgressApproval != grant || source.PolicyDigest != policy.Digest {
		t.Fatalf("connection did not retain scoped approval: %+v, %v", source, err)
	}

	current := "sha256:" + strings.Repeat("b", 64)
	outbound.policy.Digest, outbound.policy.Revision, outbound.digest = current, 2, current
	outbound.results[http.MethodGet+" "+endpoint] = fetcher.Result{
		Status: 200, FinalURL: endpoint, MediaType: "application/ard+json", Body: []byte(manifest), BodyDigest: digestText(manifest),
		PolicyRevision: 2,
	}
	snapshot, err := manager.SyncAtRevision(ctx, source.ID, source.Revision)
	if err != nil || snapshot.PolicyDigest != current || snapshot.PolicyRevision != 2 || snapshot.State != SnapshotComplete || snapshot.MemberCount != 1 {
		t.Fatalf("approved source failed under the successor generation: %+v %v", snapshot, err)
	}
	retained, err := manager.GetSource(ctx, source.ID)
	if err != nil || retained.PolicyDigest != policy.Digest || retained.Revision != source.Revision || retained.EgressApproval != grant {
		t.Fatalf("retrieval overwrote retained approval: %+v %v", retained, err)
	}
	if err := manager.recordEgressApproval(&retained); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed || retained.EgressApproval != grant {
		t.Fatalf("old evidence refreshed an approval: %+v %v", retained, err)
	}
	tested, err := manager.TestSourceAtRevision(ctx, source.ID, source.Revision)
	if err != nil || tested.Status != "succeeded" || tested.PolicyDigest != current {
		t.Fatalf("authorized retest did not renew approval: %+v %v", tested, err)
	}

	renewed, err := manager.GetSource(ctx, source.ID)
	if err != nil || renewed.PolicyDigest != current {
		t.Fatalf("authorized retest did not retain the current generation: %+v %v", renewed, err)
	}
	inspection, err = manager.InspectWithAccess(ctx, InspectionInput{URL: endpoint, NetworkProfile: profile})
	if err != nil {
		t.Fatal(err)
	}
	connection.InspectionID = inspection.ID
	for _, step := range []struct {
		name string
		run  func() error
	}{
		{"connect", func() error { _, err := manager.Connect(ctx, connection); return err }},
		{"change connectivity", func() error {
			_, err := manager.applyConnectivityInspection(ctx, source.TenantID, renewed, renewed, PatchInput{InspectionID: inspection.ID})
			return err
		}},
		{"test", func() error { _, err := manager.TestSourceAtRevision(ctx, source.ID, renewed.Revision); return err }},
	} {
		t.Run(step.name, func(t *testing.T) {
			// Advance after the last outbound evidence read just as an operator
			// submits approval. The scoped approval check must still refuse it.
			outbound.afterDigestRead = func() {
				next := "sha256:" + strings.Repeat("d", 64)
				outbound.policy.Digest, outbound.digest = next, next
				outbound.afterDigestRead = nil
			}
			defer func() {
				outbound.afterDigestRead = nil
				outbound.policy.Digest, outbound.digest = current, current
			}()
			if err := step.run(); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed || !strings.Contains(err.Error(), "federation policy changed before approval") {
				t.Fatalf("cutover approved stale evidence or failed before the approval check: %v", err)
			}
		})
	}

	delete(outbound.policy.PrivateApproval, EgressGrant{TenantID: source.TenantID, Profile: profile})
	if access := manager.approvedAccess(t.Context(), source); access.expectedPolicyDigest == current {
		t.Fatal("revoked grant supplied a valid outbound binding")
	}
	contacts := len(outbound.requests)
	if _, err := manager.Sync(ctx, source.ID); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed || len(outbound.requests) != contacts {
		t.Fatalf("revoked grant reached outbound work: contacts=%d, err=%v", len(outbound.requests)-contacts, err)
	}
}

func TestSourceMaintainerRechecksPolicyAtAdmission(t *testing.T) {
	const sourceID = "00000000-0000-7000-8000-000000000033"
	candidate := MaintenanceCandidate{TenantID: auditEvidenceTenantID, SourceID: sourceID, SourceRevision: 2}
	for _, advance := range []bool{false, true} {
		t.Run(fmt.Sprint("cutover=", advance), func(t *testing.T) {
			store := &maintenanceStoreStub{candidates: []MaintenanceCandidate{candidate}}
			policy := &scriptedEgressPolicy{policy: EgressPolicy{Digest: federationTestPolicyDigest}}
			if advance {
				policy.beforeFinalize = func() { policy.policy.Digest = "sha256:" + strings.Repeat("b", 64) }
			}
			maintainer, err := NewMaintainer(store, clock.NewFake(time.Now()), id.Generator{}, time.Minute, federationTestPolicyDigest, 2, policy)
			if err != nil {
				t.Fatal(err)
			}
			if err := maintainer.Scan(t.Context()); err != nil {
				t.Fatal(err)
			}
			if advance {
				if len(store.admitted) != 0 {
					t.Fatal("superseded selection enqueued automatic synchronization")
				}
			} else if len(store.admitted) != 1 || store.admitted[0].TenantID != candidate.TenantID || store.admitted[0].Kind != "source.sync" {
				t.Fatalf("current selection did not queue the exact source: %+v", store.admitted)
			}
		})
	}
}
