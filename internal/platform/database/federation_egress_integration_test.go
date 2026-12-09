//go:build integration

package database

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
)

type approvalFixtureOutbound struct {
	policy federation.EgressPolicy
}

func (o *approvalFixtureOutbound) EgressPolicy() federation.EgressPolicy { return o.policy }
func (o *approvalFixtureOutbound) FinalizeEgress(_ context.Context, _ string, complete func() error) error {
	return complete()
}

func TestPostgresScopedEgressApprovalBeforeLiveAndMaintenanceBounds(t *testing.T) {
	db := newHousekeepingDatabase(t)
	ctx := t.Context()
	const (
		profile = "approved-profile"
		host    = "search.catalog.example"
	)
	current := "sha256:" + strings.Repeat("b", 64)
	grant := "sha256:" + strings.Repeat("c", 64)
	now := time.Now().UTC().Add(-time.Hour)
	legacy := housekeepingSource("00000000-0000-7000-8000-000000005801", housekeepingTenantA, now)
	legacy.NetworkProfile = profile
	legacy.RetrievalMode, legacy.Live.Enabled = federation.RetrievalHybrid, true
	legacy.Referrals = federation.ReferralPolicy{Enabled: true, MaxHops: 1}
	legacy.DiscoveryAssignments = []federation.DiscoveryAssignment{{Host: host, Audience: federation.AudienceAuthenticated}}
	legacy.RegistrySearchURL = legacy.Endpoint + "/search"
	approved := legacy
	approved.ID, approved.Endpoint = "00000000-0000-7000-8000-000000005802", "https://approved.source.example/ard.json"
	approved.RegistrySearchURL, approved.EgressApproval = approved.Endpoint+"/search", grant
	retired := legacy
	retired.ID, retired.Endpoint = "00000000-0000-7000-8000-000000005800", "https://retired.source.example/ard.json"
	retired.RegistrySearchURL, retired.PolicyDigest, retired.EgressApproval = retired.Endpoint+"/search", current, "sha256:"+strings.Repeat("d", 64)
	for _, source := range []federation.Source{legacy, approved, retired} {
		if _, err := db.federation.CreateSource(ctx, source); err != nil {
			t.Fatal(err)
		}
		stored, err := db.federation.GetSource(ctx, source.TenantID, source.ID)
		if err != nil || stored.EgressApproval != source.EgressApproval || stored.PolicyDigest != source.PolicyDigest {
			t.Fatalf("retained policy evidence did not round trip: %+v %v", stored, err)
		}
	}
	policy := &approvalFixtureOutbound{policy: federation.EgressPolicy{ID: "housekeeping-policy", Revision: 2, Digest: current, PrivateApproval: map[federation.EgressGrant]string{{TenantID: housekeepingTenantA, Profile: profile}: grant}}}
	if selected, more, err := db.federation.ListCatalogLiveSources(policy.policy.SelectionContext(ctx), housekeepingTenantA, current, 1); err != nil || len(selected) != 1 || selected[0].ID != approved.ID || !more {
		t.Fatalf("bounded selection picked the wrong source: %+v, more %t, err %v", selected, more, err)
	}
	for _, selection := range []struct {
		name string
		list func(context.Context, string, string, federation.DiscoveryAudience, string, int) ([]federation.Source, bool, error)
	}{
		{"live", db.federation.ListDiscoveryLiveSources},
		{"referral", db.federation.ListDiscoveryReferralSources},
	} {
		t.Run(selection.name, func(t *testing.T) {
			bound := policy.policy.SelectionContext(t.Context())
			selected, more, err := selection.list(bound, housekeepingTenantA, host, federation.AudienceAuthenticated, current, 1)
			if err != nil || len(selected) != 1 || selected[0].ID != approved.ID || !more {
				t.Fatalf("scoped grant did not qualify before the limit: %+v, more %t, err %v", selected, more, err)
			}
			for _, wrong := range []struct {
				tenant, host string
				audience     federation.DiscoveryAudience
			}{
				{housekeepingTenantB, host, federation.AudienceAuthenticated},
				{housekeepingTenantA, "other.catalog.example", federation.AudienceAuthenticated},
				{housekeepingTenantA, host, federation.AudienceAnonymous},
			} {
				if selected, more, err := selection.list(bound, wrong.tenant, wrong.host, wrong.audience, current, 1); err != nil || len(selected) != 0 || more {
					t.Fatalf("private approval crossed tenant, host or audience: %+v, more %t, err %v", selected, more, err)
				}
			}
		})
	}
	store, err := NewPostgresSourceMaintenanceStore(&PostgresRepository{pool: db.worker})
	if err != nil {
		t.Fatal(err)
	}
	maintainer, err := federation.NewMaintainer(store, clock.Real{}, id.Generator{}, time.Minute, current, 1, policy)
	if err != nil {
		t.Fatal(err)
	}
	if err := maintainer.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	var count int
	var selected string
	if err := db.operator.QueryRow(ctx, `SELECT count(*), coalesce(min(payload->>'sourceId'),'') FROM jobs WHERE tenant_id=$1 AND kind='source.sync'`, housekeepingTenantA).Scan(&count, &selected); err != nil || count != 1 || selected != approved.ID {
		t.Fatalf("automatic admission: count %d source %s err %v", count, selected, err)
	}
}
