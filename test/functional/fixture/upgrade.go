package main

import (
	"net/http"
	"strings"
)

// upgradeManifest changes the declared tags for exactly one version at a fixed
// child URL. Each revision has a distinct HTTP validator and retained body.
func (s *fixtureState) upgradeManifest(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/upgrade/root.json" {
		writeJSON(w, http.StatusOK, map[string]any{"entries": []map[string]string{{
			"identifier": "urn:air:functional.example:catalog:upgrade", "displayName": "Upgrade inventory",
			"type": "application/ai-catalog+json", "url": fixtureOrigin + "/upgrade/entries.json",
		}}})
		return
	}
	s.mu.Lock()
	mode := s.mode
	s.mu.Unlock()
	tags := []string{"before-upgrade"}
	switch mode {
	case "initial":
	case "replacement":
		tags = []string{"after-upgrade", strings.Repeat("é", 81)}
	default:
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	etag := `"upgrade-` + mode + `"`
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	entry := agentEntry("upgrade", "Upgrade inventory member")
	entry["tags"] = tags
	entry["version"] = "1.0.0"
	writeJSON(w, http.StatusOK, map[string]any{"specVersion": "1.0", "entries": []any{entry}})
}
