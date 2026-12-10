package runtime

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/observability"
)

func sharedUnitEgressPolicy() config.FederationPolicy {
	policy := unitPolicy("owned-egress", 1)
	policy.Public = config.FederationPublicPolicy{Mode: fetcher.PublicAllowlist, GrantRevision: 1, Origins: []string{"https://public.example"}}
	policy.PrivateProfiles = []config.FederationPrivateProfile{{
		Name: "peer", Origins: []string{"https://peer.example"}, AddressRanges: []string{"10.12.0.0/16"},
		AssignedTenantIDs: []string{unitEgressTenant}, GrantRevisions: map[string]int64{unitEgressTenant: 1},
		TransportRef: "direct", TrustBundlePEM: []byte("fixture CA bytes"),
	}}
	return policy
}

func TestScopedFederationApprovalTracksOnlyEffectiveGrant(t *testing.T) {
	old := sharedUnitEgressPolicy()
	initial, err := scopedFederationPolicy(old, "initial")
	if err != nil {
		t.Fatal(err)
	}
	scope := federation.EgressGrant{TenantID: unitEgressTenant, Profile: "peer"}
	for _, tc := range []struct {
		name      string
		change    func(*config.FederationPolicy)
		affects   string
		successor bool
	}{
		{"unrelated tenant", func(p *config.FederationPolicy) {
			p.PrivateProfiles[0].AssignedTenantIDs = append(p.PrivateProfiles[0].AssignedTenantIDs, unitEgressOther)
			p.PrivateProfiles[0].GrantRevisions[unitEgressOther] = 2
		}, "", true},
		{"unversioned tenant restoration", func(p *config.FederationPolicy) {
			p.PrivateProfiles[0].AssignedTenantIDs = append(p.PrivateProfiles[0].AssignedTenantIDs, unitEgressOther)
			p.PrivateProfiles[0].GrantRevisions[unitEgressOther] = 1
		}, "", false},
		{"new version for existing private grant", func(p *config.FederationPolicy) {
			p.PrivateProfiles[0].GrantRevisions[unitEgressTenant] = 2
		}, "private", true},
		{"changed private CA under old grant", func(p *config.FederationPolicy) {
			p.PrivateProfiles[0].TrustBundlePEM = []byte("new fixture CA bytes")
		}, "private", false},
		{"changed private range under old grant", func(p *config.FederationPolicy) {
			p.PrivateProfiles[0].AddressRanges = []string{"10.13.0.0/16"}
		}, "private", false},
		{"changed public origins under old grant", func(p *config.FederationPolicy) {
			p.Public.Origins = []string{"https://other.example"}
		}, "public", false},
		{"fresh public grant revision", func(p *config.FederationPolicy) {
			p.Public.Origins = []string{"https://other.example"}
			p.Public.GrantRevision = 2
		}, "public", true},
		{"shared denial changes both approvals", func(p *config.FederationPolicy) {
			p.AdditionalDeniedOrigins = []string{"https://denied.example"}
			p.Public.GrantRevision = 2
			p.PrivateProfiles[0].GrantRevisions[unitEgressTenant] = 2
		}, "both", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := sharedUnitEgressPolicy()
			next.Revision = 2
			tc.change(&next)
			active, err := scopedFederationPolicy(next, "successor")
			if err != nil {
				t.Fatal(err)
			}
			if validGrantSuccessor(old, next) != tc.successor {
				t.Fatalf("grant successor validation differs from changed authority: %s", tc.name)
			}
			if (active.PrivateApproval[scope] != initial.PrivateApproval[scope]) != (tc.affects == "private" || tc.affects == "both") ||
				(active.PublicApproval != initial.PublicApproval) != (tc.affects == "public" || tc.affects == "both") ||
				active.Digest != "successor" || active.Revision != 2 {
				t.Fatalf("effective grants did not track the expected scope: %+v", active)
			}
		})
	}
}

func TestCompileFederationGenerationRejectsInvalidDependentConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, diagnostic string
		change           func(*config.Config)
	}{
		{"routing input", "normalized federation address range", func(c *config.Config) {
			c.Federation.Policy.AdditionalDeniedAddressRanges = []string{"invalid-prefix"}
		}},
		{"router identity", "identity", func(c *config.Config) {
			c.Federation.PolicyDigest = ""
		}},
		{"demo transport", "require development", func(c *config.Config) {
			c.DemoArchives.Origin = "https://127.0.0.1:9443"
		}},
		{"trust budgets", "trust", func(c *config.Config) {
			c.TrustVerification.Enabled = true
			c.TrustVerification.Timeout.Duration = -time.Second
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := localRuntimeConfig()
			cfg.Federation.Policy = unitPolicy("unit-federation", 1)
			cfg.Federation.PolicyDigest = "sha256:" + strings.Repeat("a", 64)
			tc.change(&cfg)
			generation, err := compileFederationGeneration(cfg, "test", nil)
			if err == nil || !strings.Contains(err.Error(), tc.diagnostic) || generation.router != nil {
				t.Fatalf("invalid configuration reached the active boundary: %v", err)
			}
		})
	}
}

type egressRejectingResolver struct{ calls int }

func (r *egressRejectingResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	r.calls++
	return nil, errors.New("owned fake resolver stopped the fetch")
}

func TestExchangeAdmissionChecksBoundGenerationBeforeTransport(t *testing.T) {
	cfg := config.Defaults()
	cfg.Federation.Policy = unitPolicy("unit-federation", 1)
	state := newEgressPolicy(cfg, false, "startup", nil, slog.New(slog.DiscardHandler), observability.New(time.Now), "owned-unit")
	resolver := &egressRejectingResolver{}
	transport, err := fetcher.New(fetcher.Policy{Timeout: time.Second, MaxResponseBytes: 1024}, resolver)
	if err != nil {
		t.Fatal(err)
	}
	request := fetcher.Request{URL: "https://fixture.invalid/resource"}
	ctx := state.exchange(t.Context(), state.active.Load())
	if _, err := transport.Fetch(ctx, request); err == nil || resolver.calls != 1 {
		t.Fatalf("current generation did not reach the controlled resolver: calls=%d, err=%v", resolver.calls, err)
	}
	state.active.Store(&egressGeneration[string]{value: "successor"})
	if _, err := transport.Fetch(ctx, request); !errors.Is(err, fetcher.ErrPolicyChanged) || resolver.calls != 1 {
		t.Fatalf("retired generation reached the controlled resolver: calls=%d, err=%v", resolver.calls, err)
	}
}

func TestRegistryFinalizationUsesSelectedListOriginAndActiveCredentialResolver(t *testing.T) {
	t.Parallel()
	cfg := localRuntimeConfig()
	cfg.Federation.Policy = unitPolicy("unit-federation", 1)
	cfg.Federation.PolicyDigest = "sha256:" + strings.Repeat("a", 64)
	source := federation.Source{TenantID: unitEgressTenant, Endpoint: "https://manifest.example/discovery",
		RegistryListURL: "https://registry.example/ard/agents", CredentialBinding: "fixture-binding", CredentialRevision: "approved-revision"}
	wantRequest := fetcher.CredentialRequest{TenantID: source.TenantID, Origin: "https://registry.example:443", Binding: source.CredentialBinding}
	var revisions []string
	generation := func(revision string) federationGeneration {
		t.Helper()
		value, err := compileFederationGeneration(cfg, "test", trustCredentialResolver(func(ctx context.Context, request fetcher.CredentialRequest) (fetcher.ResolvedCredential, error) {
			if request != wantRequest || ctx != t.Context() {
				t.Fatalf("credential resolution = %+v", request)
			}
			revisions = append(revisions, revision)
			return fetcher.ResolvedCredential{Origin: request.Origin, Revision: revision}, nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	initial := generation(source.CredentialRevision)
	state := newEgressPolicy(cfg, false, initial, nil, slog.New(slog.DiscardHandler), observability.New(time.Now), "owned-unit")
	outbound := reloadingFederation{policy: state}
	if err := outbound.ValidateRegistryCredential(t.Context(), source); err != nil {
		t.Fatalf("current List credential: %v", err)
	}
	state.active.Store(&egressGeneration[federationGeneration]{value: generation("rotated")})
	if err := outbound.ValidateRegistryCredential(t.Context(), source); !errors.Is(err, fetcher.ErrCredentialChanged) ||
		len(revisions) != 2 || revisions[0] != source.CredentialRevision || revisions[1] != "rotated" {
		t.Fatalf("resolver after activation = %v, revisions %v", err, revisions)
	}
}
