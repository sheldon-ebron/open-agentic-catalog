//go:build integration

package database

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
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

const registryAcceptanceDomain = "catalog.example.com"

// registryRelease is one published, public MCP Server release that carries one
// inline Registry distribution per requested native name.
type registryRelease struct {
	listing         catalog.CatalogListing
	release         catalog.ListingRelease
	representations map[string]string
}

func registryAcceptanceDefinition(name, version string) string {
	return fmt.Sprintf(`{"name":%q,"description":"Registry acceptance fixture","version":%q,"remotes":[{"type":"streamable-http","url":"https://remote.example.invalid/mcp"}]}`, name, version)
}

func publishRegistryRelease(ctx context.Context, t *testing.T, f *mcpToolFixture, suffix, version string, names ...string) registryRelease {
	t.Helper()
	resource, err := f.service.CreateResource(ctx, catalog.CreateResourceInput{NamespaceID: f.namespace, Kind: catalog.KindMCPServer, CanonicalIdentifier: "urn:air:" + registryAcceptanceDomain + ":performance:registry-" + suffix})
	if err != nil {
		t.Fatal(err)
	}
	inputs := f.representations(t, version, "", false)
	for _, name := range names {
		inputs = append(inputs, catalog.RepresentationInput{Role: catalog.RepresentationDistribution, MediaType: catalog.MCPRegistryDistributionMediaType, Data: json.RawMessage(registryAcceptanceDefinition(name, version))})
	}
	_, revision, evidence, err := f.service.CreateVersion(ctx, resource.ID, catalog.CreateVersionInput{Version: version, Representations: inputs})
	if err != nil || evidence.State != catalog.EvidenceComplete {
		t.Fatalf("validate Registry distributions: %+v %v", evidence, err)
	}
	result := registryRelease{representations: map[string]string{}}
	for _, representation := range revision.Representations {
		if representation.Role != catalog.RepresentationDistribution {
			continue
		}
		var native struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(representation.Data, &native); err != nil {
			t.Fatal(err)
		}
		result.representations[native.Name] = representation.ID
	}
	if len(result.representations) != len(names) {
		t.Fatalf("retained %d distributions for %d names", len(result.representations), len(names))
	}
	listing, err := f.service.CreateListing(ctx, catalog.CreateListingInput{NamespaceID: f.namespace, ResourceID: resource.ID})
	if err != nil {
		t.Fatal(err)
	}
	listing, _, err = f.service.CreateListingRevision(ctx, listing.ID, catalog.CreateListingRevisionInput{VersionRevisionID: revision.ID, PublisherID: f.publisher, DisplayName: "Acceptance " + suffix, Description: "Registry acceptance fixture", Visibility: catalog.VisibilityPublic, RepresentativeQueries: []string{"Find the registry fixture", "Show the test server"}}, listing.Revision)
	if err != nil {
		t.Fatal(err)
	}
	submission, err := f.service.Submit(ctx, listing.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.service.DecideSubmission(identity.WithActor(ctx, f.reviewerActor), submission.ID, "approve", "Review the Registry acceptance fixture", submission.Revision); err != nil {
		t.Fatal(err)
	}
	_, result.release, _, err = f.service.Publish(ctx, listing.ID, catalog.PublishInput{SubmissionID: submission.ID}, listing.Revision)
	if err != nil {
		t.Fatal(err)
	}
	result.listing = listing
	return result
}

func newRegistryHostManager(t *testing.T, service publication.RegistryDefinitionReader, store publication.RegistryLifecycleStore, host string) *publication.RegistryManager {
	t.Helper()
	manager, err := publication.NewRegistryManager(housekeepingTenantA, host, registryAcceptanceDomain, service, store, clock.Real{}, id.Generator{})
	if err != nil {
		t.Fatal(err)
	}
	return manager
}

// selectRegistryDistribution previews and saves the exact distribution. The
// manager's host owns the binding, so each host needs its own selection.
func selectRegistryDistribution(ctx context.Context, t *testing.T, m *publication.RegistryManager, r registryRelease, name string) (publication.RegistrySelection, catalog.RegistryDefinition) {
	t.Helper()
	preview, err := m.PreviewSelection(ctx, r.listing.ID, r.release.ID, r.representations[name])
	if err != nil {
		t.Fatalf("preview %s: %v", name, err)
	}
	saved, err := m.SaveSelection(ctx, publication.RegistrySelection{ListingID: r.listing.ID, ReleaseID: r.release.ID, RepresentationID: r.representations[name], Digest: preview.Definition.Digest, Revision: preview.Selection.Revision, Selected: true})
	if err != nil {
		t.Fatalf("select %s: %v", name, err)
	}
	return saved, preview.Definition
}

// insertRegistryCandidateRow stores a candidate with the worker role, like the
// leased build does, without the Job. Activation still runs the real path.
func insertRegistryCandidateRow(ctx context.Context, t *testing.T, f *mcpToolFixture, host string, generation int64, definitions ...catalog.RegistryDefinition) publication.RegistrySnapshot {
	t.Helper()
	members := make([]publication.RegistryMember, 0, len(definitions))
	for _, d := range definitions {
		members = append(members, publication.RegistryMember{Name: d.Name, Version: d.Version, ReleaseID: d.ReleaseID, ListingRevisionID: d.ListingRevisionID, VersionRevisionID: d.VersionRevisionID, RepresentationID: d.RepresentationID, Digest: d.Digest, Definition: d.Definition})
	}
	slices.SortFunc(members, func(a, b publication.RegistryMember) int { return strings.Compare(a.Name, b.Name) })
	rawMembers, err := json.Marshal(members)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Microsecond)
	snapshotID, err := (id.Generator{}).New(at)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := publication.RegistrySnapshot{ID: snapshotID, TenantID: housekeepingTenantA, Host: host, Audience: publication.AudienceAnonymous, RegistryProfile: publication.RegistryPublicationProfile, Generation: generation, State: publication.SnapshotCandidate, ETag: fmt.Sprintf(`"%x"`, sha256.Sum256(rawMembers)), Members: members, CreatedAt: at}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := execMCPRegistrySQL(ctx, f.db.worker, housekeepingTenantA, `INSERT INTO publication_snapshots(id,tenant_id,host,document_family,profile_id,generation,state,etag,document,created_at) VALUES ($1,$2,$3,'mcp_registry',$4,$5,'candidate',$6,$7,$8)`,
		snapshot.ID, snapshot.TenantID, host, snapshot.RegistryProfile, generation, snapshot.ETag, raw, at); err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func registryCount(ctx context.Context, t *testing.T, f *mcpToolFixture, query string, args ...any) int {
	t.Helper()
	var count int
	if err := f.db.operator.QueryRow(ctx, query, args...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func registrySnapshotState(ctx context.Context, t *testing.T, f *mcpToolFixture, snapshotID string) publication.SnapshotState {
	t.Helper()
	var state publication.SnapshotState
	if err := f.db.operator.QueryRow(ctx, `SELECT state FROM publication_snapshots WHERE tenant_id=$1 AND id=$2 AND document_family='mcp_registry'`, housekeepingTenantA, snapshotID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

// registryJobs drives the real enqueue and worker-lease path for one host.
type registryJobs struct {
	t       *testing.T
	f       *mcpToolFixture
	server  *httptest.Server
	host    string
	manager *publication.RegistryManager
}

func newRegistryJobs(t *testing.T, f *mcpToolFixture, manager *publication.RegistryManager, host string) *registryJobs {
	t.Helper()
	workerRepo, err := NewPostgresRepository(f.db.worker)
	if err != nil {
		t.Fatal(err)
	}
	workerService, err := catalog.NewService(catalog.Options{Repository: workerRepo, Clock: clock.Real{}, IDs: id.Generator{}, Validator: adapter.NewRegistry(), CursorKey: []byte("registry-test-cursor-key-32-bytes"), Policy: "mcp-tools-test"})
	if err != nil {
		t.Fatal(err)
	}
	return &registryJobs{t: t, f: f, server: newRegistryHTTPFixture(t, f, manager, host), host: host, manager: newRegistryHostManager(t, workerService, workerRepo, host)}
}

func (r *registryJobs) enqueue(ctx context.Context, key string) jobs.Job {
	r.t.Helper()
	status, headers, body := registryHTTPRequests(ctx, r.t, r.server)(http.MethodPost, r.host, "/api/v1/publication/registry/snapshots?host="+r.host, "author", `{}`, map[string]string{"Content-Type": "application/json", "Idempotency-Key": key})
	var job jobs.Job
	if status != http.StatusAccepted || json.Unmarshal([]byte(body), &job) != nil || job.ID == "" || headers.Get("Location") != "/api/v1/jobs/"+job.ID {
		r.t.Fatalf("enqueue Registry build: %d %v %s", status, headers, body)
	}
	return job
}

func (r *registryJobs) claim(ctx context.Context, owner string, lease time.Duration) jobs.Job {
	r.t.Helper()
	claim, err := r.f.db.workerJobs.Claim(ctx, owner, time.Now().UTC(), lease)
	if err != nil || claim.Kind != "publication.generate" {
		r.t.Fatalf("claim Registry Job: %+v %v", claim, err)
	}
	return claim
}

func (r *registryJobs) bind(ctx context.Context, claim jobs.Job, owner string) context.Context {
	r.t.Helper()
	attempt := audit.WithJobExecution(ctx, audit.JobExecution{ID: claim.ID, Kind: claim.Kind, Attempt: claim.Attempt, Initiator: claim.Actor, Trigger: "manual"})
	bound, err := identity.WithInternalJobAuthority(attempt, claim.Kind, housekeepingTenantA, r.host, claim.ID, owner, claim.Attempt, func(context.Context) error { return nil })
	if err != nil {
		r.t.Fatal(err)
	}
	return bound
}

func (r *registryJobs) candidateEvidence(ctx context.Context, snapshotID string) (rows, audits int) {
	r.t.Helper()
	return registryCount(ctx, r.t, r.f, `SELECT count(*) FROM publication_snapshots WHERE tenant_id=$1 AND id=$2`, housekeepingTenantA, snapshotID),
		registryCount(ctx, r.t, r.f, `SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND action=$2 AND target_id=$3`, housekeepingTenantA, audit.ActionRegistryCandidateCreated, snapshotID)
}

func TestPostgresRegistryBuildRequiresCurrentLease(t *testing.T) {
	f := newMCPToolFixture(t)
	ctx := f.author(t)
	const host = "lease.example.test"
	const name = "com.example/lease"
	manager := newRegistryHostManager(t, f.service, f.repo, host)
	r := publishRegistryRelease(ctx, t, f, "lease", "1.0.0", name)
	selectRegistryDistribution(ctx, t, manager, r, name)
	harness := newRegistryJobs(t, f, manager, host)

	t.Run("expired lease", func(t *testing.T) {
		job := harness.enqueue(ctx, "build-registry-expired")
		// The worker clock chooses the lease. Use the database clock to prove the
		// lease has expired so Podman clock skew cannot change the result.
		first := harness.claim(ctx, "worker-expired", time.Millisecond)
		if first.ID != job.ID {
			t.Fatalf("claimed %s instead of %s", first.ID, job.ID)
		}
		deadline := time.Now().Add(10 * time.Second)
		for registryCount(ctx, t, f, `SELECT count(*) FROM jobs WHERE tenant_id=$1 AND id=$2 AND lease_expires_at<=clock_timestamp()`, housekeepingTenantA, job.ID) == 0 {
			if time.Now().After(deadline) {
				t.Fatal("database never expired the one-millisecond lease")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := harness.manager.BuildCandidate(harness.bind(ctx, first, "worker-expired")); catalog.ErrorCodeOf(err) != catalog.CodeForbidden {
			t.Fatalf("expired lease wrote a Registry candidate: %v", err)
		}
		if rows, audits := harness.candidateEvidence(ctx, job.ID); rows != 0 || audits != 0 {
			t.Fatalf("expired lease left %d candidate rows and %d audit rows", rows, audits)
		}

		second := harness.claim(ctx, "worker-recovery", time.Minute)
		if second.ID != job.ID || second.Attempt != first.Attempt+1 {
			t.Fatalf("recovery claimed %s attempt %d, want %s attempt %d", second.ID, second.Attempt, job.ID, first.Attempt+1)
		}
		if _, err := harness.manager.BuildCandidate(harness.bind(ctx, first, "worker-expired")); catalog.ErrorCodeOf(err) != catalog.CodeForbidden {
			t.Fatalf("superseded attempt wrote a Registry candidate: %v", err)
		}
		candidate, err := harness.manager.BuildCandidate(harness.bind(ctx, second, "worker-recovery"))
		if err != nil || candidate.ID != job.ID || candidate.State != publication.SnapshotCandidate {
			t.Fatalf("current attempt could not recover the Job: %+v %v", candidate, err)
		}
		if rows, audits := harness.candidateEvidence(ctx, job.ID); rows != 1 || audits != 1 {
			t.Fatalf("recovered Job has %d candidate rows and %d audit rows", rows, audits)
		}
		if registryCount(ctx, t, f, `SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND action=$2 AND target_id=$3 AND (details->'facts'->>'jobAttempt')::int=$4`, housekeepingTenantA, audit.ActionRegistryCandidateCreated, job.ID, second.Attempt) != 1 {
			t.Fatal("candidate audit does not name the recovering attempt")
		}
		if _, err := f.db.workerJobs.Complete(ctx, housekeepingTenantA, job.ID, "worker-recovery", time.Now().UTC(), json.RawMessage(`{"state":"candidate"}`)); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("cancelled lease", func(t *testing.T) {
		job := harness.enqueue(ctx, "build-registry-cancelled")
		claim := harness.claim(ctx, "worker-cancelled", time.Minute)
		if claim.ID != job.ID {
			t.Fatalf("claimed %s instead of %s", claim.ID, job.ID)
		}
		cancelled, err := f.db.apiJobs.RequestCancellation(ctx, housekeepingTenantA, job.ID, time.Now().UTC())
		if err != nil || !cancelled.CancellationRequested || cancelled.State != jobs.StateRunning {
			t.Fatalf("request cancellation: %+v %v", cancelled, err)
		}
		if _, err := harness.manager.BuildCandidate(harness.bind(ctx, claim, "worker-cancelled")); catalog.ErrorCodeOf(err) != catalog.CodeForbidden {
			t.Fatalf("cancelled lease wrote a Registry candidate: %v", err)
		}
		if rows, audits := harness.candidateEvidence(ctx, job.ID); rows != 0 || audits != 0 {
			t.Fatalf("cancelled lease left %d candidate rows and %d audit rows", rows, audits)
		}
		if got := registryCount(ctx, t, f, `SELECT count(*) FROM publication_snapshots WHERE tenant_id=$1 AND host=$2 AND document_family='mcp_registry'`, housekeepingTenantA, host); got != 1 {
			t.Fatalf("host holds %d Registry snapshots, want only the recovered candidate", got)
		}
	})
}

func TestPostgresRegistryDuplicateNameKeepsActiveGeneration(t *testing.T) {
	f := newMCPToolFixture(t)
	ctx := f.author(t)
	const host = "collision.example.test"
	const name = "com.example/collision"
	manager := newRegistryHostManager(t, f.service, f.repo, host)
	first := publishRegistryRelease(ctx, t, f, "collision-first", "1.0.0", name)
	_, firstDefinition := selectRegistryDistribution(ctx, t, manager, first, name)
	activeSnapshot := insertRegistryCandidateRow(ctx, t, f, host, 1, firstDefinition)
	if _, err := manager.Transition(ctx, activeSnapshot.ID, "", activeSnapshot.ETag, "activate", "Publish the first generation"); err != nil {
		t.Fatal(err)
	}
	readNames := func() []string {
		t.Helper()
		page, err := manager.ReadRegistry(ctx, publication.RegistryRead{Limit: publication.RegistryMaxPageSize})
		if err != nil {
			t.Fatal(err)
		}
		result := make([]string, 0, len(page.Members))
		for _, member := range page.Members {
			var native struct {
				Version string `json:"version"`
			}
			if err := json.Unmarshal(member.Definition, &native); err != nil {
				t.Fatal(err)
			}
			result = append(result, member.Name+"@"+native.Version)
		}
		return result
	}
	if got := readNames(); !slices.Equal(got, []string{name + "@1.0.0"}) {
		t.Fatalf("first generation serves %v", got)
	}

	// A different resource with a different version claims the same native name.
	second := publishRegistryRelease(ctx, t, f, "collision-second", "2.0.0", name)
	secondSelection, _ := selectRegistryDistribution(ctx, t, manager, second, name)
	// Saving the second selection does not retire the first, because they are different Listings.
	if registrySnapshotState(ctx, t, f, activeSnapshot.ID) != publication.SnapshotActive {
		t.Fatal("selecting another Listing withdrew the active generation")
	}
	harness := newRegistryJobs(t, f, manager, host)
	job := harness.enqueue(ctx, "build-registry-collision")
	claim := harness.claim(ctx, "worker-collision", time.Minute)
	if _, err := harness.manager.BuildCandidate(harness.bind(ctx, claim, "worker-collision")); catalog.ErrorCodeOf(err) != catalog.CodePublicationNotReady {
		t.Fatalf("duplicate native name was not refused: %v", err)
	}
	if _, err := f.db.workerJobs.Fail(ctx, housekeepingTenantA, job.ID, "worker-collision", time.Now().UTC(), jobs.FailureInvalidInput, "Registry selection is not publishable", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if rows, audits := harness.candidateEvidence(ctx, job.ID); rows != 0 || audits != 0 {
		t.Fatalf("refused build left %d candidate rows and %d audit rows", rows, audits)
	}
	if got := registryCount(ctx, t, f, `SELECT count(*) FROM publication_snapshots WHERE tenant_id=$1 AND host=$2 AND document_family='mcp_registry'`, housekeepingTenantA, host); got != 1 {
		t.Fatalf("host holds %d Registry snapshots after the refusal, want 1", got)
	}
	if registrySnapshotState(ctx, t, f, activeSnapshot.ID) != publication.SnapshotActive {
		t.Fatal("refused build changed the active generation")
	}
	if got := registryCount(ctx, t, f, `SELECT count(*) FROM mcp_registry_versions WHERE tenant_id=$1 AND host=$2`, housekeepingTenantA, host); got != 1 {
		t.Fatalf("refused build reserved %d exact version URLs, want only the active one", got)
	}
	if got := readNames(); !slices.Equal(got, []string{name + "@1.0.0"}) {
		t.Fatalf("refused build changed anonymous membership to %v", got)
	}

	// Removing the colliding selection lets the same host build again.
	secondSelection.Selected = false
	if _, err := manager.SaveSelection(ctx, secondSelection); err != nil {
		t.Fatal(err)
	}
	retry := harness.enqueue(ctx, "build-registry-collision-removed")
	retryClaim := harness.claim(ctx, "worker-collision-removed", time.Minute)
	candidate, err := harness.manager.BuildCandidate(harness.bind(ctx, retryClaim, "worker-collision-removed"))
	if err != nil || candidate.ID != retry.ID || candidate.Generation != 2 {
		t.Fatalf("host stayed blocked after the collision was removed: %+v %v", candidate, err)
	}
	if registrySnapshotState(ctx, t, f, activeSnapshot.ID) != publication.SnapshotActive {
		t.Fatal("building the replacement candidate changed the active generation")
	}
}

func TestPostgresRegistryActivationRacesSafetyWithdrawal(t *testing.T) {
	f := newMCPToolFixture(t)
	ctx := f.author(t)
	// Sweep the safety withdrawal's start so both commit orders can occur. The
	// Go side of activation reads several records before its transaction, so a
	// zero delay mostly lets the withdrawal win.
	delays := []time.Duration{0, 3 * time.Millisecond, 8 * time.Millisecond, 15 * time.Millisecond, 25 * time.Millisecond, 40 * time.Millisecond, 60 * time.Millisecond, 90 * time.Millisecond}
	var activatedThenWithdrawn, refused int
	for round, delay := range delays {
		host := fmt.Sprintf("race%d.example.test", round)
		name := fmt.Sprintf("com.example/race%d", round)
		manager := newRegistryHostManager(t, f.service, f.repo, host)
		r := publishRegistryRelease(ctx, t, f, fmt.Sprintf("race-%d", round), "1.0.0", name)
		_, definition := selectRegistryDistribution(ctx, t, manager, r, name)
		candidate := insertRegistryCandidateRow(ctx, t, f, host, 1, definition)

		var wg sync.WaitGroup
		start := make(chan struct{})
		var activateErr, revokeErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, activateErr = manager.Transition(ctx, candidate.ID, "", candidate.ETag, "activate", "Race safety withdrawal")
		}()
		go func() {
			defer wg.Done()
			<-start
			time.Sleep(delay)
			// A serializable conflict is retryable by contract. Bound the retries so a
			// real failure cannot hang the test.
			for range 5 {
				if _, revokeErr = f.service.TransitionRelease(ctx, r.release.ID, catalog.ReleaseRevoked, "Revoke during activation", "", nil, r.release.Revision); revokeErr == nil || catalog.ErrorCodeOf(revokeErr) != catalog.CodeConflict {
					return
				}
			}
		}()
		close(start)
		wg.Wait()

		if revokeErr != nil {
			t.Fatalf("round %d (delay %s): safety withdrawal failed: %v", round, delay, revokeErr)
		}
		var stale int
		if err := f.db.operator.QueryRow(ctx, `SELECT count(*) FROM publication_snapshots s
			WHERE s.tenant_id=$1 AND s.host=$2 AND s.document_family='mcp_registry' AND s.state='active'
			AND EXISTS (SELECT 1 FROM jsonb_array_elements(s.document->'members') m
			            JOIN listing_releases r ON r.tenant_id=s.tenant_id AND r.id=(m->>'releaseId')::uuid WHERE r.state<>'published')`, housekeepingTenantA, host).Scan(&stale); err != nil || stale != 0 {
			t.Fatalf("round %d (delay %s): %d active Registry snapshots contain a withdrawn release: %v", round, delay, stale, err)
		}
		if _, err := manager.ReadRegistry(ctx, publication.RegistryRead{Limit: 1}); catalog.ErrorCodeOf(err) != catalog.CodeNotFound {
			t.Fatalf("round %d (delay %s): withdrawn release stayed public: %v", round, delay, err)
		}
		state := registrySnapshotState(ctx, t, f, candidate.ID)
		withdrawals := registryCount(ctx, t, f, `SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND action=$2 AND target_id=$3`, housekeepingTenantA, audit.ActionPublicationUnpublished, candidate.ID)
		switch {
		case activateErr == nil && state == publication.SnapshotRetired && withdrawals == 1:
			activatedThenWithdrawn++
		case activateErr != nil && state == publication.SnapshotCandidate && withdrawals == 0:
			// The activation lost. Either it saw the withdrawn release or the
			// database aborted it as a serialization conflict. The client retry must
			// then be refused for the withdrawn release.
			if code := catalog.ErrorCodeOf(activateErr); code != catalog.CodePublicationNotReady && code != catalog.CodeConflict {
				t.Fatalf("round %d (delay %s): activation lost with %v", round, delay, activateErr)
			}
			if _, err := manager.Transition(ctx, candidate.ID, "", candidate.ETag, "activate", "Retry after withdrawal"); catalog.ErrorCodeOf(err) != catalog.CodePublicationNotReady {
				t.Fatalf("round %d (delay %s): retry could activate a withdrawn release: %v", round, delay, err)
			}
			if registryCount(ctx, t, f, `SELECT count(*) FROM mcp_registry_versions WHERE tenant_id=$1 AND host=$2`, housekeepingTenantA, host) != 0 {
				t.Fatalf("round %d (delay %s): refused activation reserved an exact version URL", round, delay)
			}
			refused++
		default:
			t.Fatalf("round %d (delay %s): inconsistent outcome: activate=%v state=%s withdrawalAudits=%d", round, delay, activateErr, state, withdrawals)
		}
	}
	t.Logf("activation committed then withdrawn: %d rounds; activation refused: %d rounds", activatedThenWithdrawn, refused)
}

func TestPostgresRegistryActiveGenerationLimit(t *testing.T) {
	f := newMCPToolFixture(t)
	ctx := f.author(t)
	const limit = maxActiveRegistryPublications
	const tenant = housekeepingTenantA
	created := time.Now().UTC().Truncate(time.Microsecond)
	// Fill the tenant with valid, independent active Registry publications. The
	// database owns member validity and host binding for these rows.
	for index := range limit {
		name := fmt.Sprintf("test.example/limit%02d", index)
		definition := []byte(fmt.Sprintf(`{"name":%q,"version":"1.0.0"}`, name))
		digest := sha256.Sum256(definition)
		snapshot := publication.RegistrySnapshot{
			ID: fmt.Sprintf("00000000-0000-7000-8000-%012d", 2100+index), TenantID: tenant, Host: fmt.Sprintf("limit%02d.example.test", index), Audience: publication.AudienceAnonymous,
			RegistryProfile: publication.RegistryPublicationProfile, Generation: 1, State: publication.SnapshotCandidate, ETag: `"candidate"`, CreatedAt: created,
			Members: []publication.RegistryMember{{Name: name, Version: "1.0.0", Digest: fmt.Sprintf("sha256:%x", digest), Definition: definition,
				ReleaseID: fmt.Sprintf("00000000-0000-7000-8000-%012d", 2300+index), ListingRevisionID: fmt.Sprintf("00000000-0000-7000-8000-%012d", 2400+index),
				VersionRevisionID: fmt.Sprintf("00000000-0000-7000-8000-%012d", 2500+index), RepresentationID: fmt.Sprintf("00000000-0000-7000-8000-%012d", 2600+index)}},
		}
		raw, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if err := execMCPRegistrySQL(ctx, f.db.worker, tenant, `INSERT INTO publication_snapshots(id,tenant_id,host,document_family,profile_id,generation,state,etag,document,created_at) VALUES ($1,$2,$3,'mcp_registry',$4,1,'candidate',$5,$6,$7)`,
			snapshot.ID, tenant, snapshot.Host, snapshot.RegistryProfile, snapshot.ETag, raw, created); err != nil {
			t.Fatal(err)
		}
		if err := execMCPRegistrySQL(ctx, f.db.api, tenant, `UPDATE publication_snapshots SET state='active', activated_at=$3,
			document=jsonb_set(jsonb_set(document,'{state}','"active"'),'{activatedAt}',to_jsonb($3::timestamptz)) WHERE tenant_id=$1 AND id=$2`, tenant, snapshot.ID, created.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	active := func() int {
		return registryCount(ctx, t, f, `SELECT count(*) FROM publication_snapshots WHERE tenant_id=$1 AND document_family='mcp_registry' AND state='active'`, tenant)
	}
	if active() != limit {
		t.Fatalf("fixture has %d active publications, want %d", active(), limit)
	}

	const host = "limit-over.example.test"
	const name = "com.example/limit-over"
	manager := newRegistryHostManager(t, f.service, f.repo, host)
	r := publishRegistryRelease(ctx, t, f, "limit-over", "1.0.0", name)
	_, definition := selectRegistryDistribution(ctx, t, manager, r, name)
	candidate := insertRegistryCandidateRow(ctx, t, f, host, 1, definition)
	if _, err := manager.Transition(ctx, candidate.ID, "", candidate.ETag, "activate", "Exceed the active publication limit"); catalog.ErrorCodeOf(err) != catalog.CodeWorkLimitExceeded {
		t.Fatalf("activation beyond the limit: %v", err)
	}
	if active() != limit || registrySnapshotState(ctx, t, f, candidate.ID) != publication.SnapshotCandidate {
		t.Fatalf("refused activation changed state: %d active, candidate is %s", active(), registrySnapshotState(ctx, t, f, candidate.ID))
	}
	if registryCount(ctx, t, f, `SELECT count(*) FROM mcp_registry_hosts WHERE tenant_id=$1 AND host=$2`, tenant, host)+
		registryCount(ctx, t, f, `SELECT count(*) FROM mcp_registry_versions WHERE tenant_id=$1 AND host=$2`, tenant, host) != 0 {
		t.Fatal("refused activation bound its host or exact version URLs")
	}
	if _, err := manager.ReadRegistry(ctx, publication.RegistryRead{Limit: 1}); catalog.ErrorCodeOf(err) != catalog.CodeNotFound {
		t.Fatalf("refused activation was public: %v", err)
	}

	// Retiring any one publication frees exactly one slot.
	if err := execMCPRegistrySQL(ctx, f.db.api, tenant, `UPDATE publication_snapshots SET state='retired',document=jsonb_set(document,'{state}','"retired"') WHERE tenant_id=$1 AND host='limit00.example.test' AND document_family='mcp_registry'`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Transition(ctx, candidate.ID, "", candidate.ETag, "activate", "Use the freed slot"); err != nil {
		t.Fatalf("activation after freeing a slot: %v", err)
	}
	if active() != limit {
		t.Fatalf("%d active publications after the replacement, want %d", active(), limit)
	}

	// Replacing a host's own active generation does not need another slot.
	replacement := insertRegistryCandidateRow(ctx, t, f, host, 2, definition)
	if _, err := manager.Transition(ctx, replacement.ID, candidate.ID, replacement.ETag, "activate", "Replace in place at the limit"); err != nil {
		t.Fatalf("in-place replacement at the limit: %v", err)
	}
	if active() != limit || registrySnapshotState(ctx, t, f, candidate.ID) != publication.SnapshotRetired || registrySnapshotState(ctx, t, f, replacement.ID) != publication.SnapshotActive {
		t.Fatalf("in-place replacement changed %d active publications", active())
	}
}

func TestPostgresRegistrySelectionReplacementWithdrawsOnlyItsHost(t *testing.T) {
	f := newMCPToolFixture(t)
	ctx := f.author(t)
	const hostA, hostB = "replace-a.example.test", "replace-b.example.test"
	const original, alternate = "com.example/replace", "com.example/replace-alt"
	managerA := newRegistryHostManager(t, f.service, f.repo, hostA)
	managerB := newRegistryHostManager(t, f.service, f.repo, hostB)
	r := publishRegistryRelease(ctx, t, f, "replace", "1.0.0", original, alternate)

	// Both hosts publish the same release and distribution.
	selectionA, definitionA := selectRegistryDistribution(ctx, t, managerA, r, original)
	_, definitionB := selectRegistryDistribution(ctx, t, managerB, r, original)
	snapshotA := insertRegistryCandidateRow(ctx, t, f, hostA, 1, definitionA)
	snapshotB := insertRegistryCandidateRow(ctx, t, f, hostB, 1, definitionB)
	for _, activation := range []struct {
		manager  *publication.RegistryManager
		snapshot publication.RegistrySnapshot
	}{{managerA, snapshotA}, {managerB, snapshotB}} {
		if _, err := activation.manager.Transition(ctx, activation.snapshot.ID, "", activation.snapshot.ETag, "activate", "Publish the shared release"); err != nil {
			t.Fatal(err)
		}
	}

	// Changing only host A's distribution is an in-place update of the same
	// Listing selection.
	preview, err := managerA.PreviewSelection(ctx, r.listing.ID, r.release.ID, r.representations[alternate])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := managerA.SaveSelection(ctx, publication.RegistrySelection{ListingID: r.listing.ID, ReleaseID: r.release.ID, RepresentationID: r.representations[alternate], Digest: preview.Definition.Digest, Revision: selectionA.Revision - 1, Selected: true}); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
		t.Fatalf("stale in-place replacement was accepted: %v", err)
	}
	if registrySnapshotState(ctx, t, f, snapshotA.ID) != publication.SnapshotActive {
		t.Fatal("a refused replacement withdrew the active generation")
	}
	replaced, err := managerA.SaveSelection(ctx, publication.RegistrySelection{ListingID: r.listing.ID, ReleaseID: r.release.ID, RepresentationID: r.representations[alternate], Digest: preview.Definition.Digest, Revision: selectionA.Revision, Selected: true})
	if err != nil || replaced.Revision != selectionA.Revision+1 || replaced.RepresentationID != r.representations[alternate] || replaced.Digest != preview.Definition.Digest {
		t.Fatalf("replace selection in place: %+v %v", replaced, err)
	}

	if registrySnapshotState(ctx, t, f, snapshotA.ID) != publication.SnapshotRetired {
		t.Fatal("replacing the selection left the old definition public on its host")
	}
	if registrySnapshotState(ctx, t, f, snapshotB.ID) != publication.SnapshotActive {
		t.Fatal("replacing one host's selection withdrew another host's publication")
	}
	if _, err := managerA.ReadRegistry(ctx, publication.RegistryRead{Limit: 1}); catalog.ErrorCodeOf(err) != catalog.CodeNotFound {
		t.Fatalf("host A kept serving the replaced definition: %v", err)
	}
	if page, err := managerB.ReadRegistry(ctx, publication.RegistryRead{Limit: 1}); err != nil || len(page.Members) != 1 || page.Members[0].Name != original {
		t.Fatalf("host B stopped serving its own definition: %+v %v", page, err)
	}
	if got := registryCount(ctx, t, f, `SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND action=$2 AND target_id=$3 AND details->'facts'->>'cause'='registry_selection_changed'`, housekeepingTenantA, audit.ActionPublicationUnpublished, snapshotA.ID); got != 1 {
		t.Fatalf("host A has %d selection-change withdrawal audits, want 1", got)
	}
	if got := registryCount(ctx, t, f, `SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND action=$2 AND target_id=$3`, housekeepingTenantA, audit.ActionPublicationUnpublished, snapshotB.ID); got != 0 {
		t.Fatalf("host B has %d withdrawal audits, want 0", got)
	}
	if _, err := managerA.Transition(ctx, snapshotA.ID, "", snapshotA.ETag, "rollback", "Restore the replaced definition"); catalog.ErrorCodeOf(err) != catalog.CodePublicationNotReady {
		t.Fatalf("rollback restored a replaced definition: %v", err)
	}

	// The next generation carries only the replacement bytes.
	next := insertRegistryCandidateRow(ctx, t, f, hostA, 2, preview.Definition)
	if _, err := managerA.Transition(ctx, next.ID, "", next.ETag, "activate", "Publish the replacement definition"); err != nil {
		t.Fatal(err)
	}
	page, err := managerA.ReadRegistry(ctx, publication.RegistryRead{Limit: 1})
	if err != nil || len(page.Members) != 1 || page.Members[0].Name != alternate || string(page.Members[0].Definition) != string(preview.Definition.Definition) {
		t.Fatalf("host A does not serve the replacement bytes: %+v %v", page, err)
	}
}
