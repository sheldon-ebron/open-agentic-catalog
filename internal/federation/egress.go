package federation

import (
	"context"
	"slices"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
)

// EgressGrant identifies one tenant's assignment to a private network profile.
type EgressGrant struct{ TenantID, Profile string }

// EgressPolicy separates the active retrieval generation from the scope of
// persisted source approvals. Its grant map is immutable after publication.
type EgressPolicy struct {
	ID              string
	Revision        int64
	Digest          string
	PublicApproval  string
	PrivateApproval map[EgressGrant]string
}

func (p EgressPolicy) approval(tenant, profile string) string {
	if profile == "" {
		return p.PublicApproval
	}
	return p.PrivateApproval[EgressGrant{tenant, profile}]
}

// Approves accepts older retained approvals only against their full digest.
func (p EgressPolicy) Approves(source Source) bool {
	if source.EgressApproval == "" {
		return source.PolicyDigest == p.Digest
	}
	return source.EgressApproval == p.approval(source.TenantID, source.NetworkProfile)
}

type egressPolicyContextKey struct{}

// SelectionContext binds one active policy to bounded source selection.
func (p EgressPolicy) SelectionContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, egressPolicyContextKey{}, p)
}

// EgressApprovalDigests supplies bounded effective-grant identities to stores
// that order or admit eligible sources before applying their row limits.
func EgressApprovalDigests(ctx context.Context, digest, tenantID string) []string {
	policy := selectionPolicy(ctx, digest)
	var grants []string
	for grant, approval := range policy.PrivateApproval {
		if tenantID == "" || grant.TenantID == tenantID {
			grants = append(grants, approval)
		}
	}
	if policy.PublicApproval != "" {
		grants = append(grants, policy.PublicApproval)
	}
	slices.Sort(grants)
	return grants
}

func selectionPolicy(ctx context.Context, digest string) EgressPolicy {
	if policy, ok := ctx.Value(egressPolicyContextKey{}).(EgressPolicy); ok && policy.Digest == digest {
		return policy
	}
	return EgressPolicy{Digest: digest}
}

type activeEgressPolicy interface {
	EgressPolicy() EgressPolicy
	FinalizeEgress(context.Context, string, func() error) error
}

func (m *Manager) currentEgress() EgressPolicy {
	if active, ok := m.fetcher.(activeEgressPolicy); ok {
		return active.EgressPolicy()
	}
	return EgressPolicy{Digest: m.fetcher.PolicyDigest()}
}

// MatchesRetrievalPolicy verifies a receipt against the active retrieval
// generation as well as the source's retained approval.
func (m *Manager) MatchesRetrievalPolicy(source Source, digest string) bool {
	policy := m.currentEgress()
	return policy.Approves(source) && digest == policy.Digest
}

func (m *Manager) operationEgress(ctx context.Context) EgressPolicy {
	if policy, ok := ctx.Value(egressPolicyContextKey{}).(EgressPolicy); ok {
		return policy
	}
	return m.currentEgress()
}

func (m *Manager) approvedAccess(ctx context.Context, source Source) sourceAccess {
	policy := m.operationEgress(ctx)
	access := accessForSource(source, true)
	if policy.Approves(source) {
		access.expectedPolicyDigest = policy.Digest
	} else {
		access.expectedPolicyDigest = "unapproved-source-policy"
	}
	return access
}

func (m *Manager) recordEgressApproval(source *Source) error {
	policy := m.currentEgress()
	if policy.Digest != source.PolicyDigest {
		return catalog.E(catalog.CodePreconditionFailed, "federation policy changed before approval")
	}
	source.EgressApproval = policy.approval(source.TenantID, source.NetworkProfile)
	return nil
}

// FinalizeEgress keeps policy-dependent local writes ordered with activation.
func (m *Manager) FinalizeEgress(ctx context.Context, digest string, complete func(context.Context) error) error {
	return m.finalizeEgress(ctx, digest, func() error { return complete(ctx) })
}

func (m *Manager) finalizeEgress(ctx context.Context, digest string, complete func() error) error {
	if active, ok := m.fetcher.(activeEgressPolicy); ok {
		return active.FinalizeEgress(ctx, digest, complete)
	}
	return complete()
}
