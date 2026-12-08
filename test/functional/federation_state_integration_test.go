//go:build integration

package functional_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/personal"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
)

const processSourceProfile = "process-federation-state"

type sourcePeerReply struct {
	manifest, etag, cache string
	mediaType             string
	status                int
	entered               chan<- struct{}
	release               <-chan struct{}
}

type sourcePeerRequest struct {
	etag, modifiedSince string
}

type sourcePeer struct {
	mu       sync.Mutex
	replies  map[string]sourcePeerReply
	requests map[string][]sourcePeerRequest
}

func (p *sourcePeer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	reply, known := p.replies[r.URL.Path]
	if known && r.Method == http.MethodGet {
		p.requests[r.URL.Path] = append(p.requests[r.URL.Path], sourcePeerRequest{r.Header.Get("If-None-Match"), r.Header.Get("If-Modified-Since")})
	}
	p.mu.Unlock()
	if !known || r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	if reply.entered != nil {
		select {
		case reply.entered <- struct{}{}:
		case <-r.Context().Done():
			return
		}
		select {
		case <-reply.release:
		case <-r.Context().Done():
			return
		}
	}
	mediaType := reply.mediaType
	if mediaType == "" {
		mediaType = "application/ard+json"
	}
	w.Header().Set("Content-Type", mediaType)
	if reply.etag != "" {
		w.Header().Set("ETag", reply.etag)
	}
	if reply.cache != "" {
		w.Header().Set("Cache-Control", reply.cache)
	}
	w.WriteHeader(reply.status)
	_, _ = io.WriteString(w, reply.manifest)
}

func (p *sourcePeer) set(path string, reply sourcePeerReply) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.replies[path] = reply
}

func (p *sourcePeer) observed(path string) []sourcePeerRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]sourcePeerRequest(nil), p.requests[path]...)
}

func sourcePeerManifest(name string) sourcePeerReply {
	return sourcePeerReply{status: http.StatusOK, manifest: fmt.Sprintf(
		`{"entries":[{"identifier":%q,"version":"1.0","displayName":%q,"tags":[%q],"type":"application/a2a-agent-card+json","data":{"name":%q,"version":"1.0"}}]}`,
		"urn:air:fixture.example:private:"+name, name, name, name,
	)}
}

type processSourceFixture struct {
	processFixture
	owner              *pgx.Conn
	api, peer, profile string
}

func (f processSourceFixture) newSource(ctx context.Context, path string, kind catalog.Kind) federation.Source {
	f.t.Helper()
	var inspection federation.Inspection
	decodeProcessJSON(f.t, f.request(ctx, f.api, http.MethodPost, "/api/v1/federation/source-inspections", "local-admin",
		fmt.Sprintf(`{"url":%q,"networkProfile":%q}`, f.peer+path, f.profile), http.StatusCreated,
		map[string]string{"Idempotency-Key": "inspect-" + path[1:]}), &inspection)
	var source federation.Source
	decodeProcessJSON(f.t, f.request(ctx, f.api, http.MethodPost, "/api/v1/federation/sources", "local-admin",
		fmt.Sprintf(`{"inspectionId":%q,"displayName":%q,"retrievalMode":"indexed","updateMode":%q,"scope":{"kinds":[%q]},"networkProfile":%q,"reason":"Own the source qualification fixture"}`,
			inspection.ID, "Process "+path[1:], federation.UpdateManual, kind, f.profile), http.StatusCreated,
		map[string]string{"Idempotency-Key": "connect-" + path[1:]}), &source)
	if source.ID == "" || source.TenantID != f.tenantID || source.UpdateMode != federation.UpdateManual {
		f.t.Fatalf("unexpected owned source: id=%q mode=%s", source.ID, source.UpdateMode)
	}
	return source
}

func (f processSourceFixture) readSource(ctx context.Context, id string) federation.Source {
	f.t.Helper()
	var source federation.Source
	decodeProcessJSON(f.t, f.request(ctx, f.api, http.MethodGet, "/api/v1/federation/sources/"+id, "local-admin", "", http.StatusOK), &source)
	return source
}

func (f processSourceFixture) syncSource(ctx context.Context, source federation.Source, key string) string {
	f.t.Helper()
	var accepted struct {
		Job      jobs.View
		Existing bool
	}
	decodeProcessJSON(f.t, f.request(ctx, f.api, http.MethodPost, "/api/v1/federation/sources/"+source.ID+":sync", "local-admin", "{}", http.StatusAccepted,
		map[string]string{"If-Match": fmt.Sprintf(`"rev-%d"`, source.Revision), "Idempotency-Key": key}), &accepted)
	if accepted.Job.ID == "" || accepted.Job.Kind != "source.sync" || accepted.Existing {
		f.t.Fatalf("sync did not admit a fresh Job: %+v", accepted)
	}
	return accepted.Job.ID
}

func (f processSourceFixture) awaitSync(ctx context.Context, id string, want jobs.State, class jobs.FailureClass) jobs.View {
	f.t.Helper()
	wait, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	var result jobs.View
	awaitProcessCondition(wait, f.t, "sync Job to finish", func() bool {
		decodeProcessJSON(f.t, f.request(wait, f.api, http.MethodGet, "/api/v1/jobs/"+id, "local-admin", "", http.StatusOK), &result)
		switch result.State {
		case jobs.StateQueued, jobs.StateRunning, jobs.StateWaiting:
			return false
		case jobs.StateSucceeded, jobs.StateFailed, jobs.StateCancelled, jobs.StateDeadLetter:
			return true
		}
		f.t.Fatalf("unexpected sync Job state %q", result.State)
		return false
	})
	if result.ID != id || result.State != want || result.FailureClass != class || result.Attempt != 1 {
		f.t.Fatalf("sync Job %s finished as %s/%s on attempt %d, want %s/%s on attempt 1", id, result.State, result.FailureClass, result.Attempt, want, class)
	}
	return result
}

func (f processSourceFixture) index(ctx context.Context, name string, want int) catalog.CatalogSearchResponse {
	f.t.Helper()
	identifier := "urn:air:fixture.example:private:" + name
	var result catalog.CatalogSearchResponse
	decodeProcessJSON(f.t, f.request(ctx, f.api, http.MethodPost, "/api/v1/catalog/search", "local-reader",
		fmt.Sprintf(`{"text":%q,"origins":["indexed"],"tags":[%q],"limit":5}`, identifier, name), http.StatusOK), &result)
	if len(result.Items) != want || result.DurableTotal != want || result.Partial {
		f.t.Fatalf("indexed query for %s returned %d results and total %d, want %d", name, len(result.Items), result.DurableTotal, want)
	}
	for _, item := range result.Items {
		if item.Identifier != identifier || item.Indexed == nil {
			f.t.Fatalf("indexed query did not retain the exact identity %s", identifier)
		}
	}
	return result
}

func awaitProcessCondition(ctx context.Context, t *testing.T, label string, ready func() bool) {
	t.Helper()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil {
		satisfied := ready()
		if satisfied && ctx.Err() == nil {
			return
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
		}
	}
	t.Fatalf("deadline waiting for %s: %v", label, ctx.Err())
}

func qualifyProcessFederationState(ctx context.Context, t *testing.T, f processFixture, owner *pgx.Conn, cfg config.Config, apiDSN, workerDSN string) {
	t.Helper()
	f.t = t
	peer := &sourcePeer{replies: make(map[string]sourcePeerReply), requests: make(map[string][]sourcePeerRequest)}
	server := httptest.NewTLSServer(peer)
	t.Cleanup(server.Close)
	configureProcessFederationPolicy(t, f, &cfg, server, processSourceProfile, []string{f.tenantID})
	cfg.Jobs.MaxAttempts = 1 // Observe one failed attempt without scheduling a second wire exchange.
	configuration := f.configuration("federation-state", cfg)
	stopAPI := f.start(ctx, "api", apiDSN, configuration, cfg.HTTP.Address)
	defer stopAPI()
	stopWorker := f.start(ctx, "worker", workerDSN, configuration, cfg.Worker.OperationsAddress)
	defer func() { stopWorker() }()
	fixture := processSourceFixture{processFixture: f, owner: owner, api: cfg.HTTP.Address, peer: server.URL, profile: processSourceProfile}

	if !t.Run("source edit fences in-flight synchronization", func(t *testing.T) {
		caseFixture := fixture
		caseFixture.t = t
		qualifySourceRevisionFence(ctx, caseFixture, peer)
	}) {
		t.FailNow()
	}
	if !t.Run("validator invalidation survives worker restart", func(t *testing.T) {
		caseFixture := fixture
		caseFixture.t = t
		qualifySourceValidatorInvalidation(ctx, caseFixture, peer, func() {
			stopWorker()
			stopWorker = f.start(ctx, "worker", workerDSN, configuration, cfg.Worker.OperationsAddress)
		})
	}) {
		t.FailNow()
	}
	t.Run("saved indexed reference refuses a different presentation source", func(t *testing.T) {
		caseFixture := fixture
		caseFixture.t = t
		qualifySavedIndexedSourceBinding(ctx, caseFixture, peer)
	})
	t.Run("AIR refresh distinguishes withdrawn observations from indexed results", func(t *testing.T) {
		caseFixture := fixture
		caseFixture.t = t
		qualifyAIRRefresh(ctx, caseFixture, peer)
	})
	t.Run("unsupported AI Catalog refresh preserves complete membership", func(t *testing.T) {
		caseFixture := fixture
		caseFixture.t = t
		qualifyAICatalogProfileRefresh(ctx, caseFixture, peer)
	})
}

func qualifySourceRevisionFence(ctx context.Context, f processSourceFixture, peer *sourcePeer) {
	t := f.t
	t.Helper()
	const path = "/revision-fence"
	peer.set(path, sourcePeerManifest("revision-original"))
	source := f.newSource(ctx, path, catalog.KindAgent)
	baseline := f.awaitSync(ctx, f.syncSource(ctx, source, "source-baseline-fence"), jobs.StateSucceeded, "")
	previous := f.readSource(ctx, source.ID)
	if previous.LastCompleteSnapshotID == "" || previous.LastSyncAt == nil {
		t.Fatal("baseline synchronization retained no completed inventory")
	}
	f.index(ctx, "revision-original", 1)
	readOutcomes := func(jobID string) (int, int) {
		t.Helper()
		var audits, events int
		err := f.owner.QueryRow(ctx, `SELECT
(SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND target_type='source_snapshot' AND details->'facts'->>'jobId'=$2),
(SELECT count(*) FROM outbox_events WHERE tenant_id=$1 AND event_type IN ('com.open.agentic.catalog.source.sync.completed.v1','com.open.agentic.catalog.source.sync.failed.v1'))`,
			f.tenantID, jobID).Scan(&audits, &events)
		if err != nil {
			t.Fatal("read retained source sync outcomes", err)
		}
		return audits, events
	}
	beforeAudits, beforeEvents := readOutcomes(baseline.ID)
	if beforeAudits != 1 || beforeEvents == 0 {
		t.Fatalf("baseline synchronization did not record its outcome: audits=%d events=%d", beforeAudits, beforeEvents)
	}

	entered, release := make(chan struct{}, 1), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	late := sourcePeerManifest("revision-replacement")
	late.entered, late.release = entered, release
	peer.set(path, late)
	job := f.syncSource(ctx, previous, "source-blocked-fence")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached the held source response")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	sourcePath := "/api/v1/federation/sources/" + source.ID
	var preview federation.ChangePreview
	decodeProcessJSON(t, f.request(ctx, f.api, http.MethodPost, sourcePath+"/change-previews", "local-admin",
		`{"intent":"update","displayName":"Revised in-flight source"}`, http.StatusOK), &preview)
	var changed federation.Source
	decodeProcessJSON(t, f.request(ctx, f.api, http.MethodPatch, sourcePath, "local-admin",
		fmt.Sprintf(`{"displayName":"Revised in-flight source","reason":"Change configuration while enumeration is in flight","changePreviewDigest":%q}`, preview.Digest), http.StatusOK,
		map[string]string{"If-Match": fmt.Sprintf(`"rev-%d"`, previous.Revision), "Idempotency-Key": "edit-during-source-sync"}), &changed)
	if changed.Revision != previous.Revision+1 || changed.LastCompleteSnapshotID != previous.LastCompleteSnapshotID {
		t.Fatal("source edit did not retain the previous complete view")
	}
	peer.set(path, sourcePeerManifest("revision-replacement"))
	unblock()
	f.awaitSync(ctx, job, jobs.StateDeadLetter, jobs.FailureInvalidInput)
	current := f.readSource(ctx, source.ID)
	if current.Revision != changed.Revision || current.DisplayName != changed.DisplayName || current.Status != previous.Status ||
		current.LastCompleteSnapshotID != previous.LastCompleteSnapshotID || current.LastSyncAt == nil || !current.LastSyncAt.Equal(*previous.LastSyncAt) {
		t.Fatal("stale worker changed retained source configuration or synchronization state")
	}
	var snapshots, occurrences int
	err := f.owner.QueryRow(ctx, `SELECT
(SELECT count(*) FROM source_snapshots WHERE tenant_id=$1 AND source_id=$2),
(SELECT count(*) FROM observation_occurrences WHERE tenant_id=$1 AND source_id=$2)`,
		f.tenantID, source.ID).Scan(&snapshots, &occurrences)
	syncAudits, syncEvents := readOutcomes(job)
	if err != nil || snapshots != 1 || occurrences != 1 || syncAudits != 0 || syncEvents != beforeEvents {
		t.Fatalf("stale enumeration changed durable evidence: snapshots=%d occurrences=%d audits=%d events=%d err=%v",
			snapshots, occurrences, syncAudits, syncEvents, err)
	}
	f.index(ctx, "revision-original", 1)
	f.index(ctx, "revision-replacement", 0)

	recovered := f.awaitSync(ctx, f.syncSource(ctx, current, "source-recovered-fence"), jobs.StateSucceeded, "")
	final := f.readSource(ctx, source.ID)
	if recovered.Result == nil || final.Revision != changed.Revision || final.LastCompleteSnapshotID != recovered.Result.SnapshotID ||
		final.LastCompleteSnapshotID == previous.LastCompleteSnapshotID {
		t.Fatal("fresh Job did not commit a new complete view at the current revision")
	}
	if audits, events := readOutcomes(recovered.ID); audits != 1 || events != beforeEvents+1 {
		t.Fatalf("fresh Job did not record exactly one outcome: audits=%d events=%d", audits, events)
	}
	f.index(ctx, "revision-original", 0)
	f.index(ctx, "revision-replacement", 1)
}

func qualifySourceValidatorInvalidation(ctx context.Context, f processSourceFixture, peer *sourcePeer, restart func()) {
	t := f.t
	t.Helper()
	const path = "/validator-state"
	baseline := sourcePeerManifest("validator-original")
	baseline.etag = `"original-validator"`
	peer.set(path, baseline)
	source := f.newSource(ctx, path, catalog.KindAgent)
	f.awaitSync(ctx, f.syncSource(ctx, source, "validator-baseline"), jobs.StateSucceeded, "")
	checkValidator := func(count int, tag string) {
		t.Helper()
		var actualCount int
		var actualTag string
		err := f.owner.QueryRow(ctx, `SELECT count(*),coalesce(max(etag),'') FROM source_retrieval_states
WHERE tenant_id=$1 AND source_id=$2 AND source_revision=$3`, f.tenantID, source.ID, source.Revision).Scan(&actualCount, &actualTag)
		if err != nil || actualCount != count || actualTag != tag {
			t.Fatalf("owned validator state: count=%d tag=%q, want count=%d tag=%q, err=%v", actualCount, actualTag, count, tag, err)
		}
	}
	checkValidator(1, baseline.etag)

	private := sourcePeerManifest("validator-private")
	private.etag, private.cache = `"private-validator"`, "no-store"
	start := len(peer.observed(path))
	peer.set(path, private)
	f.awaitSync(ctx, f.syncSource(ctx, source, "validator-no-store"), jobs.StateSucceeded, "")
	if requests := peer.observed(path)[start:]; len(requests) != 1 || requests[0].etag != baseline.etag {
		t.Fatalf("no-store response did not replace conditional state: %+v", requests)
	}
	checkValidator(0, "")
	preserved := f.readSource(ctx, source.ID).LastCompleteSnapshotID
	f.index(ctx, "validator-private", 1)
	f.index(ctx, "validator-original", 0)

	restart()
	start = len(peer.observed(path))
	peer.set(path, sourcePeerReply{status: http.StatusNotModified})
	f.awaitSync(ctx, f.syncSource(ctx, source, "validator-unsolicited-304"), jobs.StateDeadLetter, jobs.FailureDependency)
	if requests := peer.observed(path)[start:]; len(requests) != 2 || requests[0] != (sourcePeerRequest{}) || requests[1] != (sourcePeerRequest{}) {
		t.Fatalf("worker reused a discarded validator or repeated an unbounded request: %+v", requests)
	}
	current := f.readSource(ctx, source.ID)
	var failed, attempts, usable int
	err := f.owner.QueryRow(ctx, `SELECT
(SELECT count(*) FROM source_snapshots WHERE tenant_id=$1 AND source_id=$2 AND state='failed' AND NOT withdrawal_authority),
(SELECT count(*) FROM source_retrieval_attempts WHERE tenant_id=$1 AND source_id=$2 AND status=304),
(SELECT count(*) FROM source_retrieval_attempts WHERE tenant_id=$1 AND source_id=$2 AND status=304 AND (reused OR received_body))`, f.tenantID, source.ID).Scan(&failed, &attempts, &usable)
	if err != nil || failed != 1 || attempts != 2 || usable != 0 || current.LastCompleteSnapshotID != preserved {
		t.Fatalf("unsolicited 304 changed durable membership or validator state: failed=%d attempts=%d usable=%d err=%v", failed, attempts, usable, err)
	}
	checkValidator(0, "")
	f.index(ctx, "validator-private", 1)

	fresh := sourcePeerManifest("validator-recovered")
	fresh.etag = `"fresh-validator"`
	start = len(peer.observed(path))
	peer.set(path, fresh)
	f.awaitSync(ctx, f.syncSource(ctx, current, "validator-recovered"), jobs.StateSucceeded, "")
	if requests := peer.observed(path)[start:]; len(requests) != 1 || requests[0] != (sourcePeerRequest{}) ||
		f.readSource(ctx, source.ID).LastCompleteSnapshotID == preserved {
		t.Fatalf("unconditional recovery did not retain the fresh validator: %+v", requests)
	}
	checkValidator(1, fresh.etag)
	f.index(ctx, "validator-private", 0)
	f.index(ctx, "validator-recovered", 1)
}

func qualifySavedIndexedSourceBinding(ctx context.Context, f processSourceFixture, peer *sourcePeer) {
	t := f.t
	t.Helper()
	const firstPath, secondPath, name = "/bookmark-first", "/bookmark-second", "bookmark-target"
	reply := sourcePeerManifest(name)
	peer.set(firstPath, reply)
	peer.set(secondPath, reply)
	first, second := f.newSource(ctx, firstPath, catalog.KindAgent), f.newSource(ctx, secondPath, catalog.KindAgent)
	// PostgreSQL chooses the lowest eligible source ID for an identical digest.
	original, added := first, second
	if original.ID < added.ID {
		original, added = added, original
	}
	f.awaitSync(ctx, f.syncSource(ctx, original, "bookmark-original"), jobs.StateSucceeded, "")
	item := f.index(ctx, name, 1).Items[0]
	selected := item.Indexed
	if selected.PresentationSourceID != original.ID || selected.SourceCount != 1 {
		t.Fatal("original indexed selection did not identify its source")
	}
	ref := personal.Reference{Origin: "foreign", Identifier: item.Identifier, Kind: item.Kind, Version: item.Version,
		VersionPresent: &item.VersionPresent, SourceID: original.ID, PresentationGeneration: selected.PresentationGeneration}
	input, err := json.Marshal(personal.Input{Type: "resource", Label: "Owned exact bookmark", Reference: &ref})
	if err != nil {
		t.Fatal(err)
	}
	var created struct{ ID string }
	decodeProcessJSON(t, f.request(ctx, f.api, http.MethodPost, "/api/v1/personal/items", "local-reader", string(input), http.StatusCreated,
		map[string]string{"Idempotency-Key": "save-process-bookmark"}), &created)
	path := "/api/v1/personal/items/" + created.ID
	read := func() settingsExchange {
		return processExchange(ctx, t, f.api, http.MethodGet, path, "local-reader", "", "", "", http.StatusOK)
	}
	before := read()
	var resolved struct {
		Status    string
		Reference personal.Reference
		Indexed   *catalog.CatalogSearchResult
	}
	resolve := func() settingsExchange {
		return processExchange(ctx, t, f.api, http.MethodPost, path+"/resolve", "local-reader", "{}", "", "", http.StatusOK)
	}
	decodeProcessJSON(t, resolve().body, &resolved)
	if resolved.Status != "available" || resolved.Indexed == nil || resolved.Indexed.Indexed == nil ||
		resolved.Indexed.Indexed.PresentationSourceID != original.ID || resolved.Reference.PresentationGeneration != ref.PresentationGeneration {
		t.Fatal("positive control did not resolve the saved exact contribution")
	}

	f.awaitSync(ctx, f.syncSource(ctx, added, "bookmark-duplicate"), jobs.StateSucceeded, "")
	winner := f.index(ctx, name, 1).Items[0]
	stillEligible := f.readSource(ctx, original.ID)
	if winner.ID != item.ID || winner.Indexed.PresentationSourceID != added.ID || winner.Indexed.SourceCount != 2 ||
		stillEligible.Status != federation.SourceActive || stillEligible.PresentationGeneration != ref.PresentationGeneration {
		t.Fatal("the duplicate did not change presentation while keeping the original source active")
	}
	calls := len(peer.observed(firstPath)) + len(peer.observed(secondPath))
	unavailable := resolve()
	var body map[string]any
	decodeProcessJSON(t, unavailable.body, &body)
	after := read()
	if len(body) != 1 || body["status"] != "unavailable" || unavailable.headers.Get("Cache-Control") != "no-store" ||
		before.headers.Get("ETag") == "" || before.headers.Get("ETag") != after.headers.Get("ETag") || !bytes.Equal(before.body, after.body) ||
		len(peer.observed(firstPath))+len(peer.observed(secondPath)) != calls {
		t.Fatal("saved item silently changed its contribution, leaked metadata, or contacted a peer")
	}
}
