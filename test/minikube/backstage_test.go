//go:build minikube

package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestBackstageEvidenceRequiresCompleteOwnedQualification(t *testing.T) {
	const origin = "https://peer-b.open-agentic-catalog-e2e.svc.cluster.local:8443"
	imageID := "sha256:" + strings.Repeat("1", 64)
	zero := 0
	view := backstageBrowserEvidence{3, &zero, []string{"Agent", "MCP Server", "Skill"}}
	valid := backstageEvidence{
		Source: origin, ImageID: imageID, Assertions: backstageAssertions,
		Browser: view, BrowserReplacement: view,
		BrowserPlugin:        backstageBrowserEvidence{1, &zero, []string{"Plugin"}},
		PluginManifestSHA256: strings.Repeat("a", 64),
	}
	valid.PluginManifestRequests.Reads = 1
	valid.PluginManifestRequests.Rejected = &zero
	valid.StalledConnectionMS.ExplicitCancellation = 5000
	valid.StalledConnectionMS.Deadline = 15000

	decode := func(t *testing.T, input backstageEvidence) error {
		t.Helper()
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		_, err = decodeBackstageEvidence(raw, origin, imageID)
		return err
	}
	if err := decode(t, valid); err != nil {
		t.Fatalf("complete native evidence refused: %v", err)
	}
	for _, raw := range []string{"null", "{}", `{"assertions":[],"assertions":[]}`, `{"source":`} {
		if _, err := decodeBackstageEvidence([]byte(raw), origin, imageID); err == nil {
			t.Fatalf("incomplete or malformed evidence accepted: %s", raw)
		}
	}
	for _, test := range []struct {
		name   string
		change func(*backstageEvidence)
	}{
		{"missing assertion", func(e *backstageEvidence) { e.Assertions = e.Assertions[:len(e.Assertions)-1] }},
		{"duplicate assertion", func(e *backstageEvidence) { e.Assertions[1] = e.Assertions[0] }},
		{"foreign source", func(e *backstageEvidence) { e.Source = "https://unrelated.invalid" }},
		{"wrong image", func(e *backstageEvidence) { e.ImageID = "sha256:" + strings.Repeat("2", 64) }},
		{"missing browser evidence", func(e *backstageEvidence) { e.Browser = backstageBrowserEvidence{} }},
		{"missing external request count", func(e *backstageEvidence) { e.BrowserPlugin.ExternalRequests = nil }},
		{"external browser request", func(e *backstageEvidence) { count := 1; e.BrowserReplacement.ExternalRequests = &count }},
		{"missing browser titles", func(e *backstageEvidence) { e.BrowserPlugin.Titles = nil }},
		{"malformed Plugin digest", func(e *backstageEvidence) { e.PluginManifestSHA256 = "invalid" }},
		{"short Plugin digest", func(e *backstageEvidence) { e.PluginManifestSHA256 = "ab" }},
		{"no Plugin read", func(e *backstageEvidence) { e.PluginManifestRequests.Reads = 0 }},
		{"missing rejected read count", func(e *backstageEvidence) { e.PluginManifestRequests.Rejected = nil }},
		{"unexpected Plugin request", func(e *backstageEvidence) { count := 1; e.PluginManifestRequests.Rejected = &count }},
		{"missing cancellation timing", func(e *backstageEvidence) { e.StalledConnectionMS.ExplicitCancellation = 0 }},
		{"deadline earlier than cancellation", func(e *backstageEvidence) { e.StalledConnectionMS.Deadline = 2500 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := valid
			input.Assertions = slices.Clone(valid.Assertions)
			test.change(&input)
			if err := decode(t, input); err == nil {
				t.Fatal("incomplete or contradictory evidence accepted")
			}
		})
	}
}
