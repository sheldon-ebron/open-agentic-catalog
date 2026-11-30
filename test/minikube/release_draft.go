//go:build minikube

package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/adapter"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
)

// Only identities and digests enter the report. The exact native Skill content is
// created once and checked against its retained artifact before and after upgrade.
type upgradeDraft struct {
	ResourceID  string `json:"resourceId"`
	NamespaceID string `json:"namespaceId"`
	VersionID   string `json:"versionId"`
	RevisionID  string `json:"revisionId"`
	ContentSet  string `json:"contentSetDigest"`
	ArtifactID  string `json:"artifactId"`
	Content     string `json:"-"`
}

func (h *harness) createUpgradeDraft(base string, record catalog.Resource) (upgradeDraft, error) {
	draft := upgradeDraft{
		ResourceID: record.ID, NamespaceID: record.NamespaceID,
		Content: "---\nname: upgrade-draft\ndescription: Private retained upgrade fixture.\nlicense: Apache-2.0\n---\n\n# Upgrade\n\nPrivate fixture " + h.suffix + ".\n",
	}
	representation := map[string]string{"role": "primary", "mediaType": adapter.MediaSkillMarkdown, "content": draft.Content}
	result, err := h.request(http.MethodPost, base+"/api/v1/resources/"+record.ID+"/versions", h.tokens["contributor"], "upgrade-draft-version-"+h.suffix, "", map[string]any{"version": "1.0.0", "representations": []map[string]string{representation}}, nil)
	if err != nil {
		return draft, err
	}
	var created struct {
		Version  catalog.ResourceVersion `json:"version"`
		Revision catalog.VersionRevision `json:"revision"`
	}
	if result.Status != http.StatusCreated || result.Header.Get("ETag") != `"rev-1"` || json.Unmarshal(result.Body, &created) != nil || created.Version.ID == "" || created.Revision.ID == "" || len(created.Revision.Representations) != 1 {
		return draft, fmt.Errorf("create private draft Version failed (HTTP %d)", result.Status)
	}
	draft.VersionID, draft.RevisionID, draft.ContentSet = created.Version.ID, created.Revision.ID, created.Revision.ContentSetDigest
	draft.ArtifactID = fmt.Sprintf("%x", sha256.Sum256([]byte(draft.Content)))
	setHash, prefixed := strings.CutPrefix(draft.ContentSet, "sha256:")
	if created.Revision.Representations[0].ArtifactID != draft.ArtifactID || !prefixed || !backupDigestPattern.MatchString(setHash) {
		return draft, errors.New("released draft did not bind the expected artifact bytes")
	}
	return draft, h.readUpgradeDraft(base, draft)
}

func (h *harness) readUpgradeDraft(base string, draft upgradeDraft) error {
	read := func(path string) (httpResult, error) {
		response, err := h.request(http.MethodGet, base+"/api/v1/"+path, h.tokens["reader"], "", "", nil, nil)
		if err == nil && response.Status != http.StatusOK {
			err = fmt.Errorf("private draft read returned HTTP %d", response.Status)
		}
		return response, err
	}
	response, err := read("resource-versions/" + draft.VersionID)
	if err != nil {
		return err
	}
	var version catalog.ResourceVersion
	if json.Unmarshal(response.Body, &version) != nil || response.Header.Get("ETag") != `"rev-1"` || version.ID != draft.VersionID || version.ResourceID != draft.ResourceID || version.Version != "1.0.0" || version.CandidateRevisionID != draft.RevisionID || version.SealedRevisionID != "" {
		return errors.New("private draft Version identity, revision or state changed")
	}
	response, err = read("version-revisions/" + draft.RevisionID)
	if err != nil {
		return err
	}
	var data struct {
		NamespaceID string                  `json:"namespaceId"`
		Revision    catalog.VersionRevision `json:"revision"`
	}
	if json.Unmarshal(response.Body, &data) != nil || data.NamespaceID != draft.NamespaceID || data.Revision.ID != draft.RevisionID || data.Revision.ResourceVersionID != draft.VersionID || data.Revision.ContentSetDigest != draft.ContentSet || len(data.Revision.Representations) != 1 {
		return errors.New("private revision identity or content set changed")
	}
	rep := data.Revision.Representations[0]
	if rep.ArtifactID != draft.ArtifactID || rep.ContentDigest != "sha256:"+draft.ArtifactID || rep.MediaType != adapter.MediaSkillMarkdown {
		return errors.New("private revision lost its native Skill artifact")
	}
	response, err = read("artifacts/" + draft.ArtifactID + "/content")
	if err != nil {
		return err
	}
	hash := sha256.Sum256([]byte(draft.Content))
	if string(response.Body) != draft.Content || response.Header.Get("Content-Digest") != "sha-256=:"+base64.StdEncoding.EncodeToString(hash[:])+":" {
		return errors.New("private draft artifact content or digest changed")
	}
	return nil
}
