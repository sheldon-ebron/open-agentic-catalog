//go:build integration

package database

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/adapter"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

func qualifySelectedRegistryPublication(ctx context.Context, t *testing.T, f *mcpToolFixture, manager *publication.RegistryManager, server *httptest.Server, host, suffix, definition string, external catalog.ExternalRepresentationFetcher) publication.RegistrySnapshotReference {
	t.Helper()
	const tenant = housekeepingTenantA
	const domain = "catalog.example.com"
	const owner = "registry-fixture-worker"
	request := registryHTTPRequests(ctx, t, server)
	const snapshots = "/api/v1/publication/registry/snapshots"
	query := "?host=" + host
	buildHeaders := map[string]string{"Content-Type": "application/json", "Idempotency-Key": "build-registry-" + suffix}
	status, headers, body := request(http.MethodPost, host, snapshots+query, "author", `{}`, buildHeaders)
	var job jobs.Job
	if status != http.StatusAccepted || json.Unmarshal([]byte(body), &job) != nil || job.ID == "" || headers.Get("Location") != "/api/v1/jobs/"+job.ID {
		t.Fatalf("enqueue Registry build: %d %v %s", status, headers, body)
	}
	claim, err := f.db.workerJobs.Claim(ctx, owner, time.Now().UTC(), time.Minute)
	if err != nil || claim.ID != job.ID || claim.Kind != "publication.generate" {
		t.Fatalf("lease Registry Job: %+v %v", claim, err)
	}
	workerRepo, err := NewPostgresRepository(f.db.worker)
	if err != nil {
		t.Fatal(err)
	}
	workerService, err := catalog.NewService(catalog.Options{Repository: workerRepo, Clock: clock.Real{}, IDs: id.Generator{}, Validator: adapter.NewRegistry(), ExternalFetcher: external, CursorKey: []byte("registry-test-cursor-key-32-bytes"), Policy: "mcp-tools-test"})
	if err != nil {
		t.Fatal(err)
	}
	workerManager, err := publication.NewRegistryManager(tenant, host, domain, workerService, workerRepo, clock.Real{}, id.Generator{})
	if err != nil {
		t.Fatal(err)
	}
	attempt := audit.WithJobExecution(ctx, audit.JobExecution{ID: claim.ID, Kind: claim.Kind, Attempt: claim.Attempt, Initiator: claim.Actor, Trigger: "manual"})
	if _, err := workerManager.BuildCandidate(attempt); catalog.ErrorCodeOf(err) != catalog.CodeForbidden {
		t.Fatalf("unbound worker could write a Registry candidate: %v", err)
	}
	bound, err := identity.WithInternalJobAuthority(attempt, claim.Kind, tenant, host, claim.ID, owner, claim.Attempt, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := workerManager.BuildCandidate(bound)
	if err != nil || candidate.ID != job.ID || candidate.State != publication.SnapshotCandidate {
		t.Fatalf("build Registry candidate: %+v %v", candidate, err)
	}
	if retry, err := workerManager.BuildCandidate(bound); err != nil || retry != candidate {
		t.Fatalf("Registry Job rebuilt an existing candidate: %+v %v", retry, err)
	}
	if _, err := f.db.workerJobs.Complete(ctx, tenant, claim.ID, owner, time.Now().UTC(), json.RawMessage(`{"state":"candidate"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := workerManager.BuildCandidate(bound); catalog.ErrorCodeOf(err) != catalog.CodeForbidden {
		t.Fatalf("completed Registry lease remained usable: %v", err)
	}
	if _, err := manager.ReadRegistry(ctx, publication.RegistryRead{Limit: 1}); catalog.ErrorCodeOf(err) != catalog.CodeNotFound {
		t.Fatalf("candidate was public before activation: %v", err)
	}
	status, headers, body = request(http.MethodGet, host, snapshots+"/"+candidate.ID+query, "author", "", nil)
	if status != http.StatusOK || headers.Get("ETag") != candidate.ETag || strings.Contains(body, "definition") || strings.Contains(body, suffix) {
		t.Fatalf("read private candidate reference: %d %v %s", status, headers, body)
	}
	transition := func(operation, expected string) publication.RegistrySnapshotReference {
		t.Helper()
		input, err := json.Marshal(map[string]string{"expectedActive": expected, "reason": "Qualify exact Registry lifecycle"})
		if err != nil {
			t.Fatal(err)
		}
		status, headers, body := request(http.MethodPost, host, snapshots+"/"+candidate.ID+"/"+operation+query, "author", string(input), map[string]string{"Content-Type": "application/json", "Idempotency-Key": operation + "-registry-" + suffix, "If-Match": candidate.ETag})
		var ref publication.RegistrySnapshotReference
		if status != http.StatusOK || json.Unmarshal([]byte(body), &ref) != nil || ref.ID != candidate.ID || headers.Get("ETag") != candidate.ETag {
			t.Fatalf("%s Registry: %d %v %s", operation, status, headers, body)
		}
		return ref
	}
	active := transition("activate", "")
	if active.State != publication.SnapshotActive {
		t.Fatalf("activate Registry: %+v", active)
	}
	page, err := manager.ReadRegistry(ctx, publication.RegistryRead{Limit: 1, Search: suffix})
	if err != nil || len(page.Members) != 1 || page.Members[0].Name != "com.example/"+suffix || string(page.Members[0].Definition) != definition {
		t.Fatalf("read selected Registry content: %+v %v", page, err)
	}
	if retired := transition("unpublish", active.ID); retired.State != publication.SnapshotRetired {
		t.Fatalf("unpublish Registry: %+v", retired)
	}
	active = transition("rollback", "")
	if active.State != publication.SnapshotActive {
		t.Fatalf("roll back Registry: %+v", active)
	}
	if _, err := manager.ReadRegistry(ctx, publication.RegistryRead{Limit: 1, SnapshotID: page.SnapshotID, ActivatedAt: page.ActivatedAt}); catalog.ErrorCodeOf(err) != catalog.CodeConflict {
		t.Fatalf("prior activation still accepted a continuation: %v", err)
	}
	return active
}
