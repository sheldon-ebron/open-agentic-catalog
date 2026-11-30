package main

import (
	_ "embed"
	"net/http"
)

//go:embed testdata/recovery-icon.png
var recoveryIcon []byte

// A distinct fixed Registry authority contributes the same exact entries as the
// original owned source. The packaged browser can edit its local artwork head
// without changing the selected source's presentation or bypassing uniqueness.
func registerArtworkSourceFixture(mux *http.ServeMux, state *fixtureState) {
	mux.HandleFunc("GET /artwork-alternate/.well-known/ard.json", state.artworkManifest)
	mux.HandleFunc("GET /artwork-alternate/ard/v1/agents", state.list)
	mux.HandleFunc("GET /artwork/recovery-icon.png", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(recoveryIcon)
	})
}

func (s *fixtureState) artworkManifest(writer http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	s.manifestRequests++
	s.mu.Unlock()
	writeJSON(writer, http.StatusOK, map[string]any{"entries": []map[string]any{{
		"identifier":            "urn:air:functional.example:registry:artwork-alternate",
		"displayName":           "Artwork alternate Registry",
		"type":                  "application/ai-registry+json",
		"url":                   fixtureOrigin + "/artwork-alternate/ard/v1/",
		"representativeQueries": []string{"Find functional agents", "Browse functional agents"},
	}}})
}
