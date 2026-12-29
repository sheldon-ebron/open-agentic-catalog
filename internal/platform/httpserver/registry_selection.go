package httpserver

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

func (s *Server) registrySelectionManager(r *http.Request) (*publication.RegistryManager, error) {
	if err := requirePublicationPermission(r, "publication.generate"); err != nil {
		return nil, err
	}
	return s.registryHostManager(r)
}

func (s *Server) registryHostManager(r *http.Request) (*publication.RegistryManager, error) {
	host := r.URL.Query().Get("host")
	binding := s.discovery[host]
	if host == "" || binding.Mode != DiscoveryAnonymous || binding.TenantID != actorTenant(r) || binding.Registry == nil {
		return nil, catalog.E(catalog.CodeNotFound, "Registry publication host was not found")
	}
	return binding.Registry, nil
}

func (s *Server) handleRegistrySelectionPreview(w http.ResponseWriter, r *http.Request) {
	manager, err := s.registrySelectionManager(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	query := r.URL.Query()
	preview, err := manager.PreviewSelection(r.Context(), r.PathValue("listingId"), query.Get("releaseId"), query.Get("representationId"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	setETag(w, preview.Selection.Revision)
	w.Header().Set("Cache-Control", "no-store")
	s.respondJSON(w, r, http.StatusOK, preview)
}

func (s *Server) handleRegistrySelectionSave(w http.ResponseWriter, r *http.Request) {
	manager, err := s.registrySelectionManager(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	tag := r.Header.Get("If-Match")
	value, ok := strings.CutPrefix(tag, `"rev-`)
	value, quoted := strings.CutSuffix(value, `"`)
	revision, err := strconv.ParseInt(value, 10, 64)
	if !ok || !quoted || err != nil || revision < 0 || strconv.FormatInt(revision, 10) != value {
		s.fail(w, r, catalog.E(catalog.CodePreconditionFailed, "If-Match must contain the Registry selection revision"))
		return
	}
	var input struct {
		ReleaseID        string `json:"releaseId"`
		RepresentationID string `json:"representationId"`
		Digest           string `json:"digest"`
		Selected         *bool  `json:"selected"`
	}
	if err := decodeJSON(w, r, s.maxBodyBytes, &input); err != nil {
		s.fail(w, r, err)
		return
	}
	if input.Selected == nil {
		s.fail(w, r, catalog.E(catalog.CodeInvalidArgument, "selected is required"))
		return
	}
	selection, err := manager.SaveSelection(r.Context(), publication.RegistrySelection{ListingID: r.PathValue("listingId"), ReleaseID: input.ReleaseID, RepresentationID: input.RepresentationID, Digest: input.Digest, Selected: *input.Selected, Revision: revision})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	setETag(w, selection.Revision)
	w.Header().Set("Cache-Control", "no-store")
	s.respondJSON(w, r, http.StatusOK, selection)
}
