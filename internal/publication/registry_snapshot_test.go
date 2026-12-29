package publication

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestDecodeRegistrySnapshotPreservesSealedDefinition(t *testing.T) {
	const id = "00000000-0000-7000-8000-000000001901"
	definition := []byte("{\n  \"version\": \"2.4.0+build.7\", \"name\": \"test.example/docs\", \"example\": 1e2\n}")
	seal := func(member *RegistryMember, raw []byte) {
		digest := sha256.Sum256(raw)
		member.Definition = raw
		member.Digest = "sha256:" + hex.EncodeToString(digest[:])
	}
	member := RegistryMember{Name: "test.example/docs", Version: "2.4.0+build.7", ReleaseID: id, ListingRevisionID: id, VersionRevisionID: id, RepresentationID: id}
	seal(&member, definition)
	valid := RegistrySnapshot{
		ID: id, TenantID: id, Host: "example.test", Audience: AudienceAnonymous, RegistryProfile: RegistryPublicationProfile,
		Generation: 1, State: SnapshotCandidate, ETag: `"candidate"`, CreatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Members: []RegistryMember{member},
	}
	for _, tc := range []struct {
		label  string
		change func(*RegistrySnapshot)
		want   string
	}{
		{label: "exact original bytes"},
		{label: "authenticated audience", change: func(s *RegistrySnapshot) { s.Audience = AudienceAuthenticated }, want: "metadata"},
		{label: "duplicate native name", change: func(s *RegistrySnapshot) { s.Members = append(s.Members, s.Members[0]) }, want: "member order"},
		{label: "reserved label", change: func(s *RegistrySnapshot) { s.Members[0].Version = "latest" }, want: "member identity"},
		{label: "digest mismatch", change: func(s *RegistrySnapshot) { s.Members[0].Definition = []byte(`{}`) }, want: "bytes or digest"},
		{label: "duplicate definition key with matching digest", change: func(s *RegistrySnapshot) {
			seal(&s.Members[0], []byte(`{"name":"untrusted.example/docs","name":"test.example/docs","version":"2.4.0+build.7"}`))
		}, want: "bytes or digest"},
		{label: "definition has a different native name", change: func(s *RegistrySnapshot) {
			seal(&s.Members[0], []byte(`{"name":"test.example/other","version":"2.4.0+build.7"}`))
		}, want: "member identity differ"},
		{label: "active without activation time", change: func(s *RegistrySnapshot) { s.State = SnapshotActive }, want: "activation time"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			input := valid
			input.Members = []RegistryMember{member}
			if tc.change != nil {
				tc.change(&input)
			}
			raw, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			got, err := DecodeRegistrySnapshot(raw)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) || got.ID != "" {
					t.Fatalf("wanted %q and no admitted snapshot, got %q, %v", tc.want, got.ID, err)
				}
				return
			}
			if err != nil || len(got.Members) != 1 || string(got.Members[0].Definition) != string(definition) {
				t.Fatalf("Registry definition did not retain exact bytes: %v", err)
			}
		})
	}
}
