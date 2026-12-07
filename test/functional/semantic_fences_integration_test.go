//go:build integration

package functional_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
)

type semanticInputBarrier struct {
	name    string
	entered chan string
	release chan struct{}
}

func qualifyProcessSemanticFences(ctx context.Context, t *testing.T, f processFixture, owner *pgx.Conn, cfg config.Config, apiDSN, workerDSN string) {
	t.Helper()
	f.t = t
	const (
		domain      = "semantic-fences.example.test"
		docPrefix   = "owned document: "
		firstName   = "semantic-obsolete-anchor"
		currentName = "semantic-current-anchor"
		cancelName  = "semantic-cancel-anchor"
		model       = "owned-fences"
	)
	var armed atomic.Pointer[semanticInputBarrier]
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/embeddings" ||
			json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&input) != nil || input.Model != model || len(input.Input) == 0 {
			t.Error("unexpected request to the owned embedding provider")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if hold := armed.Load(); hold != nil {
			match := slices.IndexFunc(input.Input, func(text string) bool {
				return strings.HasPrefix(text, docPrefix+"Name: "+hold.name+"\n")
			})
			if match >= 0 && armed.CompareAndSwap(hold, nil) {
				projected := strings.TrimPrefix(input.Input[match], docPrefix)
				hold.entered <- fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(projected)))
				select {
				case <-hold.release:
				case <-r.Context().Done():
					return
				}
			}
		}
		type embedding struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		result := struct {
			Model string      `json:"model"`
			Data  []embedding `json:"data"`
		}{Model: model, Data: make([]embedding, len(input.Input))}
		for i := range result.Data {
			result.Data[i] = embedding{Index: i, Embedding: []float32{1, 0, 0}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	}))
	t.Cleanup(provider.Close)
	arm := func(name string) (<-chan string, func()) {
		t.Helper()
		hold := &semanticInputBarrier{name: name, entered: make(chan string, 1), release: make(chan struct{})}
		if !armed.CompareAndSwap(nil, hold) {
			t.Fatal("an embedding barrier is already armed")
		}
		release := sync.OnceFunc(func() { close(hold.release) })
		t.Cleanup(release)
		return hold.entered, release
	}
	cfg.SemanticSearch.Enabled = true
	cfg.SemanticSearch.Endpoint = provider.URL + "/v1/embeddings"
	cfg.SemanticSearch.AllowedAddressPrefixes = []string{"127.0.0.1/32"}
	cfg.SemanticSearch.AllowHTTP = true
	cfg.SemanticSearch.Model = model
	cfg.SemanticSearch.ProfileRevision = "process-fences"
	cfg.SemanticSearch.Dimensions = 3
	cfg.SemanticSearch.DocumentPrefix = docPrefix
	cfg.Jobs.MaxAttempts = 1

	profile := cfg.SemanticSearch.EmbeddingProfile()
	configuration := f.configuration("semantic-fences", cfg)
	stopAPI := f.start(ctx, "api", apiDSN, configuration, cfg.HTTP.Address)
	defer stopAPI()
	startWorker := func() func() {
		return f.start(ctx, "worker", workerDSN, configuration, cfg.Worker.OperationsAddress)
	}
	post := func(path, body, key string, status int, headers ...map[string]string) settingsExchange {
		t.Helper()
		return processExchange(ctx, t, cfg.HTTP.Address, http.MethodPost, path, "local-admin", body, key, "", status, headers...)
	}
	var namespace catalog.Namespace
	decodeProcessJSON(t, post("/api/v1/namespaces", `{"slug":"semantic-fences","displayName":"Owned semantic fences"}`, "semantic-namespace", http.StatusCreated).body, &namespace)
	var publisher catalog.Publisher
	created := post("/api/v1/publishers", fmt.Sprintf(`{"displayName":"Owned semantic publisher","domains":[%q]}`, domain), "semantic-publisher", http.StatusCreated)
	decodeProcessJSON(t, created.body, &publisher)
	post("/api/v1/publishers/"+publisher.ID+"/publication-domains/"+domain+":approve", `{"reason":"Approve the owned semantic fixture"}`,
		"semantic-domain", http.StatusOK, map[string]string{"If-Match": created.headers.Get("ETag")})
	publish := func(name string) catalog.ListingRelease {
		t.Helper()
		return publishProcessAgent(ctx, t, cfg.HTTP.Address, namespace.ID, publisher.ID, domain, name)
	}
	enqueue := func(key string) jobs.View {
		t.Helper()
		var job jobs.View
		decodeProcessJSON(t, post("/api/v1/catalog:reindex", `{"reason":"Qualify the owned semantic build"}`, key, http.StatusAccepted).body, &job)
		if job.ID == "" || job.Kind != "semantic.reindex" || job.TenantID != f.tenantID {
			t.Fatalf("unexpected owned reindex receipt: %+v", job)
		}
		return job
	}
	path := func(id string) string { return "/api/v1/jobs/" + id }
	readJob := func(wait context.Context, id string) jobs.View {
		t.Helper()
		var job jobs.View
		decodeProcessJSON(t, f.request(wait, cfg.HTTP.Address, http.MethodGet, path(id), "local-admin", "", http.StatusOK), &job)
		return job
	}
	await := func(id string, want jobs.State) jobs.View {
		t.Helper()
		wait, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		var job jobs.View
		awaitProcessCondition(wait, t, "owned semantic Job terminal state", func() bool {
			job = readJob(wait, id)
			switch job.State {
			case jobs.StateQueued, jobs.StateRunning, jobs.StateWaiting:
				return false
			case jobs.StateSucceeded, jobs.StateFailed, jobs.StateCancelled, jobs.StateDeadLetter:
				return true
			}
			t.Fatalf("unexpected semantic Job state %q", job.State)
			return false
		})
		if job.ID != id || job.State != want || job.Attempt != 1 {
			t.Fatalf("semantic Job finished as %+v, want %s on one attempt", job, want)
		}
		return job
	}
	waitAtProvider := func(entered <-chan string, id string) string {
		t.Helper()
		var digest string
		select {
		case digest = <-entered:
		case <-time.After(8 * time.Second):
			t.Fatal("semantic Job did not reach the held provider response")
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if running := readJob(ctx, id); running.State != jobs.StateRunning || running.Attempt != 1 || running.CancellationRequested {
			t.Fatal("provider barrier did not hold the selected running Job")
		}
		return digest
	}
	type buildState struct {
		source          string
		building, ready bool
		selectedMember  bool
	}
	readBuild := func(jobID, releaseID string) buildState {
		t.Helper()
		var result buildState
		err := owner.QueryRow(ctx, `SELECT j.payload->>'sourceGeneration',
 EXISTS(SELECT 1 FROM semantic_generations g WHERE g.tenant_id=j.tenant_id AND g.id=j.id AND g.profile=$3 AND g.state='building'),
 EXISTS(SELECT 1 FROM semantic_generations g WHERE g.tenant_id=j.tenant_id AND g.id=j.id AND g.profile=$3 AND g.state='ready'),
 EXISTS(SELECT 1 FROM semantic_members m WHERE m.tenant_id=j.tenant_id AND m.generation_id=j.id AND m.item_key=$4)
 FROM jobs j WHERE j.tenant_id=$1 AND j.id=$2`, f.tenantID, jobID, profile, "local:"+releaseID).Scan(
			&result.source, &result.building, &result.ready, &result.selectedMember)
		if err != nil {
			t.Fatal("read owned semantic build state", err)
		}
		return result
	}
	vectorExists := func(digest string) bool {
		t.Helper()
		var exists bool
		err := owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM semantic_vectors
 WHERE tenant_id=$1 AND profile=$2 AND disclosure='control' AND input_digest=$3 AND dimensions=$4)`,
			f.tenantID, profile, digest, cfg.SemanticSearch.Dimensions).Scan(&exists)
		if err != nil {
			t.Fatal("read vector for the held provider input", err)
		}
		return exists
	}
	search := func(tier, fallback, releaseID string) {
		t.Helper()
		var result catalog.CatalogSearchResponse
		decodeProcessJSON(t, f.request(ctx, cfg.HTTP.Address, http.MethodPost, "/api/v1/catalog/search", "local-reader",
			fmt.Sprintf(`{"text":%q,"origins":["local"],"limit":25}`, currentName), http.StatusOK), &result)
		if result.Tier != tier || result.FallbackReason != fallback || !slices.ContainsFunc(result.Items, func(item catalog.CatalogSearchResult) bool {
			return item.ID == "local:"+releaseID && item.Identifier == "urn:air:"+domain+":agents:"+currentName
		}) {
			t.Fatalf("expected %s to return the current release via %s, got tier %s, fallback %s", currentName, tier, result.Tier, result.FallbackReason)
		}
	}

	first := publish(firstName)
	old := enqueue("semantic-obsolete")
	enteredOld, releaseOld := arm(firstName)
	stopWorker := startWorker()
	defer func() { stopWorker() }()
	waitAtProvider(enteredOld, old.ID)
	originalBuild := readBuild(old.ID, first.ID)
	if !originalBuild.building || originalBuild.selectedMember {
		t.Fatal("old build wrote through its held embedding batch")
	}
	enteredCurrent, releaseCurrent := arm(currentName)
	current := publish(currentName)
	releaseOld()
	obsolete := await(old.ID, jobs.StateDeadLetter)
	if obsolete.FailureClass != jobs.FailureInvalidInput || obsolete.Result != nil || readBuild(old.ID, first.ID).ready {
		t.Fatal("superseded build became usable or finished for an unrelated reason")
	}
	replacement := enqueue("semantic-current")
	if replacement.ID == old.ID {
		t.Fatal("current reindex reused the obsolete Job")
	}
	currentDigest := waitAtProvider(enteredCurrent, replacement.ID)
	search("core", "indexing", current.ID)
	releaseCurrent()
	ready := await(replacement.ID, jobs.StateSucceeded)
	finalBuild := readBuild(replacement.ID, current.ID)
	if ready.Result == nil || ready.Result.GenerationID != replacement.ID || finalBuild.source == originalBuild.source ||
		!finalBuild.ready || !finalBuild.selectedMember || !vectorExists(currentDigest) || readBuild(old.ID, first.ID).ready {
		t.Fatal("current generation did not become the usable build for the new release")
	}
	search("hybrid", "", current.ID)

	// Stop automatic admission while preparing the cancellation fixture.
	stopWorker()
	stopWorker = func() {}
	cancelledRelease := publish(cancelName)
	cancelledJob := enqueue("semantic-cancellable")
	cancelEntered, cancelRelease := arm(cancelName)
	stopWorker = startWorker()
	cancelledDigest := waitAtProvider(cancelEntered, cancelledJob.ID)
	if got := readBuild(cancelledJob.ID, cancelledRelease.ID); !got.building || got.selectedMember || vectorExists(cancelledDigest) {
		t.Fatal("cancel fixture did not hold its new member before a batch commit")
	}
	var accepted jobs.View
	decodeProcessJSON(t, post(path(cancelledJob.ID)+":cancel", `{"reason":"Cancel the held owned embedding batch"}`,
		"semantic-cancel", http.StatusOK).body, &accepted)
	if accepted.ID != cancelledJob.ID || accepted.State != jobs.StateRunning || !accepted.CancellationRequested {
		t.Fatal("cancellation did not target a running reindex")
	}
	cancelRelease()
	cancelled := await(cancelledJob.ID, jobs.StateCancelled)
	afterCancel := readBuild(cancelledJob.ID, cancelledRelease.ID)
	if cancelled.Result != nil || !cancelled.CancellationRequested || afterCancel.ready || afterCancel.selectedMember || vectorExists(cancelledDigest) {
		t.Fatal("cancelled reindex retained a result, member, or vector from the held batch")
	}
	var audits int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND target_id=$2 AND action='job.cancellation_requested'`,
		f.tenantID, cancelledJob.ID).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("cancelled reindex did not retain one cancellation audit: count=%d err=%v", audits, err)
	}
}
