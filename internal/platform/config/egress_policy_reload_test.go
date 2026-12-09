package config

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeEgressPolicyUnit(t *testing.T, path string, policy FederationPolicy) {
	t.Helper()
	data, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestReloadEgressPolicyReadsFullReplacementPerFamily(t *testing.T) {
	dir := t.TempDir()
	cfg := Defaults()
	cfg.EgressPolicyReload = true
	cfg.Federation.PolicyFile = filepath.Join(dir, "federation.json")
	cfg.Webhooks.Enabled = true
	cfg.Webhooks.PolicyFile = filepath.Join(dir, "webhooks.json")
	federation := FederationPolicy{SchemaVersion: 1, PolicyID: "federation-unit", Revision: 1,
		Public: FederationPublicPolicy{Mode: "allowlist", Origins: []string{"https://owned.example"}, GrantRevision: 1}}
	webhooks := FederationPolicy{SchemaVersion: 1, PolicyID: "webhook-unit", Revision: 1,
		Public: FederationPublicPolicy{Mode: "allowlist", Origins: []string{"https://receiver.example"}}}
	writeEgressPolicyUnit(t, cfg.Federation.PolicyFile, federation)
	writeEgressPolicyUnit(t, cfg.Webhooks.PolicyFile, webhooks)
	var err error
	cfg.Federation.Policy, cfg.Federation.PolicyDigest, err = cfg.ReloadEgressPolicy(false)
	if err != nil || cfg.Federation.Policy.PolicyID != "federation-unit" {
		t.Fatalf("initial federation policy = %+v, %v", cfg.Federation.Policy, err)
	}
	cfg.Webhooks.Policy, cfg.Webhooks.PolicyDigest, err = cfg.ReloadEgressPolicy(true)
	if err != nil || cfg.Webhooks.Policy.PolicyID != "webhook-unit" || cfg.Webhooks.PolicyDigest == cfg.Federation.PolicyDigest {
		t.Fatalf("initial webhook policy = %+v, %v", cfg.Webhooks.Policy, err)
	}

	federation.Revision, federation.Public = 2, FederationPublicPolicy{Mode: "disabled"}
	writeEgressPolicyUnit(t, cfg.Federation.PolicyFile, federation)
	policy, digest, err := cfg.ReloadEgressPolicy(false)
	if err != nil || policy.Revision != 2 || policy.Public.HasGrant() || policy.Public.GrantRevision != 0 || len(policy.Public.Origins) > 0 || digest == cfg.Federation.PolicyDigest {
		t.Fatalf("the replacement retained old authority: %+v %q %v", policy, digest, err)
	}
	if _, got, err := cfg.ReloadEgressPolicy(true); err != nil || got != cfg.Webhooks.PolicyDigest {
		t.Fatalf("federation replacement changed webhook authority: %q, %v", got, err)
	}

	if err := os.Remove(cfg.Federation.PolicyFile); err != nil {
		t.Fatal(err)
	}
	if _, got, err := cfg.ReloadEgressPolicy(false); !errors.Is(err, fs.ErrNotExist) || got != "" {
		t.Fatalf("missing file returned a candidate: digest=%q, %v", got, err)
	}
}

func TestLiveFederationPolicyRequiresExactGrantRevisions(t *testing.T) {
	const tenant = "00000000-0000-7000-8000-000000000001"
	cfg := Defaults()
	cfg.Federation.PolicyFile = filepath.Join(t.TempDir(), "federation.json")
	cfg.EgressPolicyReload = true
	for _, tc := range []struct {
		name, diagnostic string
		public           int64
		private          map[string]int64
	}{
		{"missing public epoch", "requires a public grant revision", 0, map[string]int64{tenant: 1}},
		{"unassigned private epoch", "private egress grant revision is invalid", 1, map[string]int64{"00000000-0000-7000-8000-000000000002": 1}},
		{"missing assigned private epoch", "requires a grant revision for every assigned tenant", 1, nil},
		{"zero private epoch", "private egress grant revision is invalid", 1, map[string]int64{tenant: 0}},
		{"future private epoch", "private egress grant revision is invalid", 1, map[string]int64{tenant: 3}},
		{"negative public epoch", "public egress grant revision is invalid", -1, map[string]int64{tenant: 1}},
		{"future public epoch", "public egress grant revision is invalid", 3, map[string]int64{tenant: 1}},
		{"exact current grants", "", 1, map[string]int64{tenant: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := FederationPolicy{SchemaVersion: 1, PolicyID: "federation-unit", Revision: 2,
				Public: FederationPublicPolicy{Mode: "allowlist", Origins: []string{"https://owned.example"}, GrantRevision: tc.public},
				PrivateProfiles: []FederationPrivateProfile{{
					Name: "peer", Origins: []string{"https://peer.example"}, AddressRanges: []string{"10.12.0.0/16"},
					AssignedTenantIDs: []string{tenant}, GrantRevisions: tc.private, TransportRef: "direct",
				}}}
			writeEgressPolicyUnit(t, cfg.Federation.PolicyFile, policy)
			policy, digest, err := cfg.ReloadEgressPolicy(false)
			if tc.diagnostic != "" {
				if err == nil || !strings.Contains(err.Error(), tc.diagnostic) || digest != "" {
					t.Fatalf("invalid grant returned digest %q, err=%v", digest, err)
				}
			} else if err != nil || !policy.Public.HasGrant() || policy.PrivateProfiles[0].GrantRevisions[tenant] != 2 || digest == "" {
				t.Fatalf("valid exact assignment was not retained: %+v %q %v", policy, digest, err)
			}
		})
	}
}

func TestLiveFederationPublicGrantDependsOnPolicyMode(t *testing.T) {
	for _, tc := range []struct {
		name          string
		public        FederationPublicPolicy
		requiresGrant bool
	}{
		{name: "disabled", public: FederationPublicPolicy{Mode: "disabled"}},
		{name: "empty allowlist", public: FederationPublicPolicy{Mode: "allowlist"}},
		{name: "allowlisted origin", public: FederationPublicPolicy{Mode: "allowlist", Origins: []string{"https://owned.example"}}, requiresGrant: true},
		{name: "any public HTTPS", public: FederationPublicPolicy{Mode: "any_public_https"}, requiresGrant: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Defaults()
			cfg.EgressPolicyReload = true
			cfg.Federation.PolicyFile = filepath.Join(t.TempDir(), "federation.json")
			policy := FederationPolicy{SchemaVersion: 1, PolicyID: "federation-unit", Revision: 2, Public: tc.public}
			writeEgressPolicyUnit(t, cfg.Federation.PolicyFile, policy)
			candidate, digest, err := cfg.ReloadEgressPolicy(false)
			if tc.requiresGrant {
				if err == nil || !strings.Contains(err.Error(), "requires a public grant revision") || digest != "" {
					t.Fatalf("unversioned public authority admitted: %+v %q %v", candidate, digest, err)
				}
			} else if err != nil || candidate.Public.HasGrant() || digest == "" {
				t.Fatalf("policy granting no public authority failed to load: %+v %q %v", candidate, digest, err)
			}
		})
	}
}

func TestEgressCandidateRequiresTwoMatchingReads(t *testing.T) {
	interrupted := errors.New("fixture projection disappeared")
	for _, tc := range []struct {
		name, first, second string
		secondErr           error
	}{
		{"confirmed generation", "first", "first", nil},
		{"generation changed", "first", "second", nil},
		{"file became unreadable", "first", "", interrupted},
		{"unloaded family", "", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			policy, digest, err := readConsistentEgressPolicy(func() (FederationPolicy, string, error) {
				reads++
				if reads == 1 {
					return FederationPolicy{Revision: 7}, tc.first, nil
				}
				return FederationPolicy{Revision: 7}, tc.second, tc.secondErr
			})
			if reads != 2 {
				t.Fatalf("validation took %d candidate reads", reads)
			}
			if tc.first != "" && tc.first == tc.second {
				if err != nil || policy.Revision != 7 || digest != tc.first {
					t.Fatalf("confirmed candidate was discarded: %+v %q %v", policy, digest, err)
				}
			} else if err == nil || digest != "" || policy.Revision != 0 {
				t.Fatalf("unconfirmed candidate was returned: %+v %q %v", policy, digest, err)
			}
		})
	}
}

func TestMountedEgressFileRejectsReplacedOrMissingFileAfterSelection(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(path, []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	selected, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if contents, err := readSelectedFederationFile(path, selected, 32); err != nil || string(contents) != "first" {
		t.Fatalf("selected stable file returned %q, %v", contents, err)
	}
	if err := os.Rename(path, path+".previous"); err != nil {
		t.Fatal(err)
	}
	if contents, err := readSelectedFederationFile(path, selected, 32); !errors.Is(err, fs.ErrNotExist) || len(contents) != 0 {
		t.Fatalf("missing selected file returned %q, %v", contents, err)
	}
	if err := os.WriteFile(path, []byte("successor"), 0600); err != nil {
		t.Fatal(err)
	}
	if contents, err := readSelectedFederationFile(path, selected, 32); err == nil || len(contents) != 0 {
		t.Fatalf("replaced selected file returned %q, %v", contents, err)
	}
	if contents, err := readBoundedFederationFile(path, 32); err != nil || string(contents) != "successor" {
		t.Fatalf("successor was not readable on the next selection: %q %v", contents, err)
	}
}
