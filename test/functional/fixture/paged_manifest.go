package main

import "net/http"

// Keep the same approved root and child URLs as the fixture changes inventory.
func (s *fixtureState) pagedManifest(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	mode := s.mode
	if r.URL.RawQuery != "" {
		s.modeRequests["unexpected-manifest-continuation"]++
	}
	s.mu.Unlock()
	if r.URL.Path == "/paging/root.json" {
		const etag = `"paging-root-v1"`
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"entries": []map[string]string{{
			"identifier": "urn:air:functional.example:catalog:paging", "displayName": "Paging inventory",
			"type": "application/ai-catalog+json", "url": fixtureOrigin + "/paging/entries.json",
		}}})
		return
	}
	alpha := agentEntry("paging-alpha", "Pagingproof Alpha")
	alpha["tags"] = []string{"oasf:1.0.0:skills:natural_language_processing/natural_language_understanding/contextual_comprehension"}
	entries := []map[string]any{alpha}
	doc := map[string]any{"specVersion": "1.0"}
	switch mode {
	case "initial":
		entries = append(entries, agentEntry("paging-beta", "Pagingproof Beta"))
	case "partial":
		doc["extensions"] = map[string]any{"org.agntcy.dir.catalog.v1.Paging": map[string]string{"nextPageToken": "fixture-only-continuation"}}
	case "replacement":
		doc["extensions"] = map[string]any{"example.org.other": map[string]string{"nextPageToken": "opaque"}}
	default:
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	doc["entries"] = entries
	writeJSON(w, http.StatusOK, doc)
}
