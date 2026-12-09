package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestGeneratedFederationPolicyIncludesGrantRevisionsOnlyForReload(t *testing.T) {
	for _, test := range []struct {
		name   string
		reload bool
	}{
		{name: "released startup compatibility"},
		{name: "live reload", reload: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			args := []string{"--directory", dir, "--subnet", "172.31.255.240/28"}
			if test.reload {
				args = append(args, "--egress-reload")
			}
			if err := generate(args); err != nil {
				t.Fatal(err)
			}
			policy, err := os.ReadFile(filepath.Join(dir, "policy.json")) // #nosec G304 -- read the generated policy from this test's temporary directory.
			if err != nil {
				t.Fatal(err)
			}
			var document struct {
				PrivateProfiles []struct {
					GrantRevisions json.RawMessage `json:"grantRevisions"`
				} `json:"privateProfiles"`
			}
			if err := json.Unmarshal(policy, &document); err != nil || len(document.PrivateProfiles) != 1 {
				t.Fatalf("generated policy did not have one private profile: %v", err)
			}
			revisions := document.PrivateProfiles[0].GrantRevisions
			if test.reload {
				var grants map[string]int
				if err := json.Unmarshal(revisions, &grants); err != nil || len(grants) != 1 || grants[fixtureTenant] != 1 {
					t.Fatalf("grant revisions = %s, error %v", revisions, err)
				}
			} else if len(revisions) != 0 {
				t.Fatalf("startup fixture included a live reload field: %s", revisions)
			}
		})
	}
}
