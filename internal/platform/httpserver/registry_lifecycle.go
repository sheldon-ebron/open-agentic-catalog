package httpserver

import (
	"encoding/json"
	"net/http"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

func (s *Server) handleRegistryBuild(w http.ResponseWriter, r *http.Request) {
	if _, err := s.registrySelectionManager(r); err != nil {
		s.fail(w, r, err)
		return
	}
	var empty struct{}
	if err := decodeJSON(w, r, s.maxBodyBytes, &empty); err != nil {
		s.fail(w, r, err)
		return
	}
	host := r.URL.Query().Get("host")
	payload, err := json.Marshal(map[string]string{"host": host, "family": publication.RegistrySnapshotFamily})
	if err != nil {
		s.fail(w, r, catalog.Wrap(catalog.CodeInternal, "encode Registry Job binding", err))
		return
	}
	job, _, err := s.jobs.Enqueue(r.Context(), jobs.EnqueueInput{Kind: "publication.generate", Payload: payload, DeduplicationKey: publication.RegistrySnapshotFamily + ":" + audit.DigestBytes([]byte(host))})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Location", "/api/v1/jobs/"+job.ID)
	s.respondJSON(w, r, http.StatusAccepted, jobs.PublicView(job))
}

func (s *Server) handleRegistrySnapshot(w http.ResponseWriter, r *http.Request) {
	if err := requirePublicationPermission(r, "publication.read"); err != nil {
		s.fail(w, r, err)
		return
	}
	manager, err := s.registryHostManager(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	id := r.PathValue("snapshotId")
	if id == "" {
		id = "active"
	}
	ref, err := manager.SnapshotReference(r.Context(), id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("ETag", ref.ETag)
	s.respondJSON(w, r, http.StatusOK, ref)
}

func (s *Server) registryTransition(command string, permission identity.Permission) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := requirePublicationPermission(r, permission); err != nil {
			s.fail(w, r, err)
			return
		}
		manager, err := s.registryHostManager(r)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		var input struct {
			ExpectedActive *string `json:"expectedActive"`
			Reason         string  `json:"reason"`
		}
		if err = decodeJSON(w, r, s.maxBodyBytes, &input); err != nil {
			s.fail(w, r, err)
			return
		}
		if input.ExpectedActive == nil {
			s.fail(w, r, catalog.E(catalog.CodeInvalidArgument, "expectedActive is required"))
			return
		}
		ref, err := manager.Transition(r.Context(), r.PathValue("snapshotId"), *input.ExpectedActive, r.Header.Get("If-Match"), command, input.Reason)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		w.Header().Set("ETag", ref.ETag)
		s.respondJSON(w, r, http.StatusOK, ref)
	}
}
