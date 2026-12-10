package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/database"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/standards/anstrust"
)

type federationGeneration struct {
	router          *fetcher.Router
	representations externalRepresentationOutbound
	trust           *trustVerifier
	configuration   config.Config
	approval        federation.EgressPolicy
}

type federationEgressBoundary interface {
	federation.Fetcher
	EgressPolicy() federation.EgressPolicy
	FinalizeEgress(context.Context, string, func() error) error
}

func (g federationGeneration) Fetch(ctx context.Context, request fetcher.Request) (fetcher.Result, error) {
	return g.router.Fetch(ctx, request)
}

func (g federationGeneration) ValidateRegistryCredential(ctx context.Context, source federation.Source) error {
	return g.router.ValidateCredentialRevision(ctx, fetcher.CredentialRequest{
		TenantID: source.TenantID, Binding: source.CredentialBinding, Origin: source.RegistryListURL,
	}, source.CredentialRevision)
}

func (g federationGeneration) PolicyDigest() string                  { return g.approval.Digest }
func (g federationGeneration) EgressPolicy() federation.EgressPolicy { return g.approval }

func (g federationGeneration) FinalizeEgress(_ context.Context, digest string, complete func() error) error {
	if digest != g.PolicyDigest() {
		return catalog.E(catalog.CodePreconditionFailed, "federation egress policy changed before finalization")
	}
	return complete()
}

func compileFederationGeneration(c config.Config, version string, resolver fetcher.CredentialResolver) (federationGeneration, error) {
	routing, err := federationRoutingPolicy(c, version)
	if err != nil {
		return federationGeneration{}, err
	}
	router, err := fetcher.NewRouter(routing, resolver)
	if err != nil {
		return federationGeneration{}, err
	}
	representations, err := newDemoArchiveOutbound(c, router)
	if err != nil {
		return federationGeneration{}, err
	}
	trust, err := newTrustVerifier(c, router, resolver)
	if err != nil {
		return federationGeneration{}, err
	}
	approval, err := scopedFederationPolicy(c.Federation.Policy, c.Federation.PolicyDigest)
	if err != nil {
		return federationGeneration{}, err
	}
	return federationGeneration{router: router, representations: representations, trust: trust, configuration: c, approval: approval}, nil
}

type reloadingFederation struct {
	policy *egressPolicy[federationGeneration]
}

func (r reloadingFederation) Fetch(ctx context.Context, request fetcher.Request) (fetcher.Result, error) {
	generation := r.policy.active.Load()
	return generation.value.router.Fetch(r.policy.exchange(ctx, generation), request)
}

func (r reloadingFederation) ValidateRegistryCredential(ctx context.Context, source federation.Source) error {
	return r.policy.active.Load().value.ValidateRegistryCredential(ctx, source)
}

func (r reloadingFederation) PolicyDigest() string { return r.policy.active.Load().digest }

func (r reloadingFederation) EgressPolicy() federation.EgressPolicy {
	return r.policy.active.Load().value.approval
}

func (r reloadingFederation) FinalizeEgress(ctx context.Context, digest string, complete func() error) error {
	commandOwnsFence := database.CommandHoldsFinalization(ctx, r.policy)
	if !commandOwnsFence {
		r.policy.fence.RLock()
	}
	defer func() {
		if !commandOwnsFence {
			r.policy.fence.RUnlock()
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.PolicyDigest() != digest {
		return catalog.E(catalog.CodePreconditionFailed, "federation egress policy changed before finalization")
	}
	if err := complete(); err != nil {
		return err
	}
	if !commandOwnsFence {
		commandOwnsFence = database.HoldCommandFinalization(ctx, r.policy, r.policy.fence.RUnlock)
	}
	return nil
}

type reloadingRepresentations struct {
	policy *egressPolicy[federationGeneration]
}

func (r reloadingRepresentations) PolicyDigest() string {
	return r.policy.active.Load().value.representations.PolicyDigest()
}

func (r reloadingRepresentations) Fetch(ctx context.Context, request fetcher.Request) (fetcher.Result, error) {
	generation := r.policy.active.Load()
	return generation.value.representations.Fetch(r.policy.exchange(ctx, generation), request)
}

type reloadingTrust struct {
	policy *egressPolicy[federationGeneration]
}

func (r reloadingTrust) Enabled() bool { return r.policy.active.Load().value.trust.Enabled() }

func (r reloadingTrust) Policy(name string) (string, string, bool) {
	return r.policy.active.Load().value.trust.Policy(name)
}

func (r reloadingTrust) ValidateSource(ctx context.Context, source federation.Source) error {
	return r.policy.active.Load().value.trust.ValidateSource(ctx, source)
}

func (r reloadingTrust) Assess(ctx context.Context, p jobs.TrustPayload, guard func(context.Context) error, now func() time.Time) (anstrust.Bundle, anstrust.Result, error) {
	generation := r.policy.active.Load()
	return generation.value.trust.Assess(r.policy.exchange(ctx, generation), p, guard, now)
}

// scopedFederationPolicy fingerprints only the routing and trust inputs that
// can affect one approved grant. The full digest remains the exchange fence.
func scopedFederationPolicy(policy config.FederationPolicy, digest string) (federation.EgressPolicy, error) {
	result := federation.EgressPolicy{ID: policy.PolicyID, Revision: policy.Revision, Digest: digest}
	shared, err := approvalDigest(struct {
		ID              string
		Origins, Ranges []string
	}{policy.PolicyID, policy.AdditionalDeniedOrigins, policy.AdditionalDeniedAddressRanges})
	if err != nil {
		return result, err
	}
	if policy.Public.HasGrant() && policy.Public.GrantRevision > 0 {
		result.PublicApproval, err = approvalDigest(struct {
			Shared string
			Public config.FederationPublicPolicy
		}{shared, policy.Public})
		if err != nil {
			return result, err
		}
	}
	result.PrivateApproval = make(map[federation.EgressGrant]string)
	for _, profile := range policy.PrivateProfiles {
		route, err := approvalDigest(struct {
			Shared, Name, Transport string
			Origins, Ranges         []string
			CA                      [sha256.Size]byte
		}{shared, profile.Name, profile.TransportRef, profile.Origins, profile.AddressRanges, sha256.Sum256(profile.TrustBundlePEM)})
		if err != nil {
			return result, err
		}
		for tenant, revision := range profile.GrantRevisions {
			grant, err := approvalDigest(struct {
				Tenant, Route string
				Revision      int64
			}{tenant, route, revision})
			if err != nil {
				return result, err
			}
			result.PrivateApproval[federation.EgressGrant{TenantID: tenant, Profile: profile.Name}] = grant
		}
	}
	return result, nil
}

func approvalDigest(value any) (string, error) {
	canonical, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(canonical)), nil
}

// An assignment that is new to this generation must carry a revision issued
// after the previous generation. Operators assign a fresh revision on regrant
// so that replicas that skip the removal also invalidate the old approval.
func validGrantSuccessor(previous, candidate config.FederationPolicy) bool {
	previousApproval, err := scopedFederationPolicy(previous, "")
	if err != nil {
		return false
	}
	candidateApproval, err := scopedFederationPolicy(candidate, "")
	if err != nil {
		return false
	}
	oldPublic := int64(0)
	if previous.Public.HasGrant() {
		oldPublic = previous.Public.GrantRevision
	}
	if candidate.Public.HasGrant() && (candidate.Public.GrantRevision != oldPublic || candidateApproval.PublicApproval != previousApproval.PublicApproval) && candidate.Public.GrantRevision <= previous.Revision {
		return false
	}
	profiles := make(map[string]map[string]int64, len(previous.PrivateProfiles))
	for _, profile := range previous.PrivateProfiles {
		profiles[profile.Name] = profile.GrantRevisions
	}
	for _, profile := range candidate.PrivateProfiles {
		for tenant, revision := range profile.GrantRevisions {
			key := federation.EgressGrant{TenantID: tenant, Profile: profile.Name}
			if (revision != profiles[profile.Name][tenant] || candidateApproval.PrivateApproval[key] != previousApproval.PrivateApproval[key]) && revision <= previous.Revision {
				return false
			}
		}
	}
	return true
}
