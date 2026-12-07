package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
	fixture "github.com/open-agentic-catalog/open-agentic-catalog/test/performance/scalefixture"
)

func ownedCompetitionInput() competitionInput {
	return competitionInput{
		API: "http://127.0.0.1:8001", Worker: "http://127.0.0.1:8002", RunID: "0123456789ab0123456789ab",
		Rate: 20, InFlight: 32, PressurePopulation: 997,
		PrimaryRelease: competitionID(1), QuietRelease: competitionID(2), QuietListing: competitionID(3),
		Edit: competitionEdit{VersionRevisionID: competitionID(4), PublisherID: competitionID(5),
			DisplayName: "Competitionprobe", License: "Apache-2.0", Visibility: "tenant"},
		QuietSource:     competitionSource{competitionID(6), 1},
		PressureSources: []competitionSource{{competitionID(7), 1}, {competitionID(8), 1}, {competitionID(9), 1}},
		QuietMembers:    []string{"urn:air:primary:one", "urn:air:primary:three", "urn:air:primary:two"},
		PressureMembers: []string{"urn:air:secondary:one", "urn:air:secondary:three", "urn:air:secondary:two"},
	}
}

type scheduledJob struct {
	view   jobs.View
	serial int
}

type competitionTransportFixture struct {
	t                        *testing.T
	in                       competitionInput
	start                    time.Time
	mu                       sync.Mutex
	edits, admissions        int
	readers                  map[string]int
	jobs, snapshots, sources map[string]scheduledJob
	lastEdit                 competitionEdit
	broken                   string
}

func newCompetitionTransportFixture(t *testing.T, broken string) *competitionTransportFixture {
	t.Helper()
	return &competitionTransportFixture{t: t, in: ownedCompetitionInput(), start: time.Now(), broken: broken,
		readers: make(map[string]int), jobs: make(map[string]scheduledJob), snapshots: make(map[string]scheduledJob),
		sources: make(map[string]scheduledJob)}
}

func (f *competitionTransportFixture) client(_, _ time.Duration, _ int) *http.Client {
	return &http.Client{Transport: performanceRoundTrip(f.roundTrip)}
}

func competitionFixtureJSON(status int, v any) *http.Response {
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(v); err != nil {
		panic(err)
	}
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(&body)}
}

func (f *competitionTransportFixture) roundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer func() { _ = req.Body.Close() }()
	}
	// Give reads a measurable synthetic duration without holding other tenants.
	if req.URL.Path == "/api/v1/catalog/search" {
		delay := 7 * time.Millisecond
		// The last pressure arrivals remain in flight when issuance ends.
		if elapsed := time.Since(f.start); elapsed >= 50450*time.Millisecond && elapsed < 50550*time.Millisecond &&
			req.Header.Get("Authorization") == "Bearer local-reader" {
			delay = 100 * time.Millisecond
		}
		time.Sleep(delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	actor, _ := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	path := strings.TrimPrefix(req.URL.Path, "/api/v1")
	switch {
	case path == "/metrics":
		return f.metrics(), nil
	case path == "/catalog/search":
		return f.search(actor, req.Body), nil
	case path == "/audit-events":
		if f.broken == "audit" {
			return competitionFixtureJSON(503, map[string]string{"code": "DEPENDENCY_UNAVAILABLE"}), nil
		}
		return competitionFixtureJSON(200, map[string]any{"items": []any{}}), nil
	case strings.HasPrefix(path, "/catalog-listings/") || strings.HasPrefix(path, "/listing-revisions/"):
		return f.edit(path, actor, req), nil
	case strings.HasSuffix(path, ":sync"):
		return f.enqueue(strings.TrimSuffix(strings.TrimPrefix(path, "/federation/sources/"), ":sync"), actor, req), nil
	case strings.HasPrefix(path, "/jobs/"):
		job := f.jobs[strings.TrimPrefix(path, "/jobs/")].view
		if f.broken == "terminal" {
			job.State = jobs.StateFailed
			return competitionFixtureJSON(200, job), nil
		}
		if f.broken == "progress" {
			return competitionFixtureJSON(404, nil), nil
		}
		switch {
		case time.Now().Before(job.UpdatedAt):
			job.State, job.Result, job.UpdatedAt = jobs.StateRunning, nil, job.CreatedAt
		case f.broken == "result":
			job.Result = nil
		case f.broken == "early-completion":
			job.UpdatedAt = job.CreatedAt
		}
		return competitionFixtureJSON(200, job), nil
	case strings.HasPrefix(path, "/federation/snapshots/"), strings.HasPrefix(path, "/observations"):
		return f.snapshot(path, req), nil
	default:
		f.t.Errorf("unexpected fixture request %s %s", req.Method, req.URL.Path)
		return competitionFixtureJSON(404, nil), nil
	}
}

func (f *competitionTransportFixture) search(actor string, body io.Reader) *http.Response {
	f.readers[actor]++
	var query struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(body).Decode(&query); err != nil {
		f.t.Errorf("invalid search request: %v", err)
	}
	page := map[string]any{"profile": "core-lexical-v1", "tier": "core", "durableTotal": 1}
	item := func(tenant, release, identifier string) map[string]any {
		return map[string]any{"type": "local", "identifier": identifier, "local": map[string]any{
			"resource": map[string]string{"tenantId": tenant}, "release": map[string]string{"id": release},
			"listingRevision": map[string]string{"visibility": "tenant"},
		}}
	}
	switch {
	case query.Text == "Scale Local":
		if f.broken == "warmup" {
			return competitionFixtureJSON(503, map[string]string{"code": "DEPENDENCY_UNAVAILABLE"})
		}
		if actor != "local-reader" {
			f.t.Errorf("pressure Search used %s", actor)
		}
		items := make([]map[string]any, 0, 20)
		for i := range 20 {
			items = append(items, item(competingTenant, competitionID(500+i), fixture.Identifier(i, false)))
		}
		page["items"], page["durableTotal"], page["nextCursor"] = items, 997, "synthetic-continuation"
		if f.broken == "warmup-order" {
			items[0], items[1] = items[1], items[0]
		}
		if f.broken == "warmup-total" {
			page["durableTotal"] = 996
		}
	case actor == "second-reader" && f.broken != "identity":
		page["items"] = []any{item(quietTenant, f.in.QuietRelease, "urn:air:quiet:probe")}
	default:
		page["items"] = []any{item(competingTenant, f.in.PrimaryRelease, "urn:air:pressure:probe")}
	}
	return competitionFixtureJSON(200, page)
}

func (f *competitionTransportFixture) metrics() *http.Response {
	elapsed := time.Since(f.start).Milliseconds()
	// The timed pressure starts after a short preflight and a half-second warm-up gap.
	const pressureAt = 20500
	waited := max(0, min(elapsed-pressureAt, 30000)) / 10
	inUse := 0
	if elapsed >= pressureAt && elapsed < pressureAt+30000 {
		inUse = 2
	}
	raw := fmt.Sprintf(`open_agentic_catalog_process_start_time_seconds 123
open_agentic_catalog_postgresql_pool_acquires_total %d
open_agentic_catalog_postgresql_pool_empty_acquires_total %d
open_agentic_catalog_postgresql_pool_empty_acquire_seconds_total %d
open_agentic_catalog_postgresql_pool_acquire_canceled_total 0
open_agentic_catalog_postgresql_pool_connections{state="acquired"} %d
open_agentic_catalog_postgresql_pool_connections{state="total"} 2
open_agentic_catalog_postgresql_pool_connections{state="maximum"} 2
open_agentic_catalog_operational_snapshot_available 1
open_agentic_catalog_jobs{state="queued"} 0
open_agentic_catalog_jobs{state="running"} 0
open_agentic_catalog_jobs{state="waiting"} 0
open_agentic_catalog_outbox_events{state="pending"} 0
`, elapsed/10, waited, waited, inUse)
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(raw))}
}

func (f *competitionTransportFixture) edit(path, actor string, req *http.Request) *http.Response {
	listingPath := "/catalog-listings/" + f.in.QuietListing
	listing := func() map[string]any {
		return map[string]any{"id": f.in.QuietListing, "tenantId": quietTenant, "revision": 5 + f.edits,
			"candidateRevisionId": competitionID(20 + f.edits), "currentReleaseId": f.in.QuietRelease}
	}
	if req.Method == http.MethodPost && path == listingPath+"/revisions" {
		if actor != "second-contributor" || req.Header.Get("Idempotency-Key") == "" ||
			req.Header.Get("If-Match") != fmt.Sprintf(`"rev-%d"`, 5+f.edits) {
			f.t.Error("edit lost its tenant or command binding")
		}
		if err := json.NewDecoder(req.Body).Decode(&f.lastEdit); err != nil {
			f.t.Errorf("invalid edit: %v", err)
		}
		switch f.broken {
		case "edit-refusal":
			return competitionFixtureJSON(503, map[string]string{"code": "DEPENDENCY_UNAVAILABLE"})
		case "edit-invalid-receipt":
			return competitionFixtureJSON(201, "invalid JSON projection")
		case "edit-no-effect":
			return competitionFixtureJSON(201, map[string]any{"listing": listing(), "revision": map[string]string{"id": competitionID(20 + f.edits)}})
		}
		f.edits++
		return competitionFixtureJSON(201, map[string]any{"listing": listing(), "revision": map[string]string{"id": competitionID(20 + f.edits)}})
	}
	if path == listingPath {
		if actor == "second-contributor" && f.broken == "edit-before-read" || actor == "second-admin" && f.broken == "edit-effect-read" {
			return competitionFixtureJSON(404, nil)
		}
		response := competitionFixtureJSON(200, listing())
		response.Header.Set("ETag", fmt.Sprintf(`"rev-%d"`, 5+f.edits))
		return response
	}
	if f.broken == "edit-revision" {
		return competitionFixtureJSON(404, nil)
	}
	return competitionFixtureJSON(200, map[string]any{"id": competitionID(20 + f.edits), "tenantId": quietTenant,
		"listingId": f.in.QuietListing, "versionRevisionId": f.lastEdit.VersionRevisionID, "publisherId": f.lastEdit.PublisherID,
		"displayName": f.lastEdit.DisplayName, "description": f.lastEdit.Description, "license": f.lastEdit.License, "visibility": "tenant"})
}

func (f *competitionTransportFixture) enqueue(source, actor string, req *http.Request) *http.Response {
	tenant := competingTenant
	if source == f.in.QuietSource.ID {
		tenant = quietTenant
	}
	if (actor == "second-admin") != (tenant == quietTenant) || req.Method != http.MethodPost || req.Header.Get("If-Match") != `"rev-1"` {
		f.t.Error("sync lost its tenant or source command binding")
	}
	f.admissions++
	if f.broken == "job-invalid-receipt" {
		return competitionFixtureJSON(202, map[string]any{"existing": false})
	}
	created := time.Now()
	view := jobs.View{ID: competitionID(40 + f.admissions), TenantID: tenant, Kind: "source.sync", State: jobs.StateSucceeded, Attempt: 1,
		CreatedAt: created, NotBefore: created.Add(50 * time.Millisecond), UpdatedAt: created.Add(500 * time.Millisecond),
		Result: &jobs.ResultSummary{SourceID: source, SnapshotID: competitionID(60 + f.admissions)}}
	if source == f.in.PressureSources[0].ID {
		view.CreatedAt = created.Add(-time.Millisecond)
		view.NotBefore = view.CreatedAt
	}
	job := scheduledJob{view: view, serial: f.admissions}
	f.jobs[view.ID], f.snapshots[view.Result.SnapshotID], f.sources[source] = job, job, job
	view.State, view.Result, view.UpdatedAt = jobs.StateQueued, nil, created
	return competitionFixtureJSON(202, map[string]any{"job": view, "existing": f.broken == "job-duplicate"})
}

func (f *competitionTransportFixture) snapshot(path string, req *http.Request) *http.Response {
	if id, ok := strings.CutPrefix(path, "/federation/snapshots/"); ok {
		job := f.snapshots[id].view
		if f.broken == "snapshot" {
			return competitionFixtureJSON(200, map[string]string{"id": id, "state": "incomplete"})
		}
		return competitionFixtureJSON(200, map[string]any{"id": id, "sourceId": job.Result.SourceID, "tenantId": job.TenantID,
			"sourceRevision": 1, "state": "complete", "enumerationComplete": true, "completedAt": job.UpdatedAt, "memberCount": 3})
	}
	if path == "/observations" {
		if f.broken == "membership" {
			return competitionFixtureJSON(200, map[string]any{"items": []any{}})
		}
		source := req.URL.Query().Get("sourceId")
		job := f.sources[source]
		members := f.in.PressureMembers
		if job.view.TenantID == quietTenant {
			members = f.in.QuietMembers
		}
		items := make([]map[string]string, 0, len(members))
		tenant := job.view.TenantID
		if f.broken == "foreign-observation" {
			tenant = competingTenant
		}
		for i, identifier := range members {
			items = append(items, map[string]string{"id": competitionID(100 + job.serial*3 + i), "tenantId": tenant,
				"sourceId": source, "identifier": identifier})
		}
		return competitionFixtureJSON(200, map[string]any{"items": items})
	}
	id := strings.TrimSuffix(strings.TrimPrefix(path, "/observations/"), "/occurrences")
	if f.broken == "occurrence" {
		return competitionFixtureJSON(200, map[string]any{"items": []any{}})
	}
	for _, job := range f.sources {
		if slices.Contains([]string{competitionID(100 + job.serial*3), competitionID(101 + job.serial*3), competitionID(102 + job.serial*3)}, id) {
			return competitionFixtureJSON(200, map[string]any{"items": []any{map[string]any{"sourceId": job.view.Result.SourceID,
				"snapshotId": job.view.Result.SnapshotID, "sourceRevision": 1}}})
		}
	}
	f.t.Errorf("unexpected occurrence read %s", path)
	return competitionFixtureJSON(404, nil)
}

func TestCompetitionScheduleRetainsBoundedTenantEvidence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCompetitionTransportFixture(t, "")
		r := runCompetition(t.Context(), f.in, f.client)
		if r.Status != "passed" || r.Saturation != "observed" || len(r.Phases) != 3 || !r.IdentityProven || !r.AdmissionAuditReady {
			t.Fatalf("qualified schedule failed: %s (%s)", r.Status, r.Failure)
		}
		for i, want := range []int{20, 30, 20} {
			p := r.Phases[i]
			if p.QuietRead.Correct != want || p.Write.ListingRevision != int64(6+i) || p.Job.SourceID != f.in.QuietSource.ID {
				t.Fatalf("%s did not retain the expected quiet demand, revision and Job", p.Phase)
			}
		}
		pressure := r.Phases[1]
		if pressure.PressureRead == nil || pressure.PressureRead.Planned != 600 || pressure.PressureRead.RequestDuration.P95MS != 7 ||
			pressure.PressureRead.OutstandingAtStop == 0 || pressure.PressureRead.DrainOutcomes["correct"] == 0 ||
			pressure.WorkerOverlapMS != 400 || len(pressure.PressureJobs) != 3 || f.admissions != 6 || f.edits != 3 || f.readers["second-reader"] != 72 {
			t.Fatalf("wrong pressure evidence, overlap=%d admissions=%d edits=%d", pressure.WorkerOverlapMS, f.admissions, f.edits)
		}
		if r.RecoveryDrainMS < 69000 || r.RecoveryDrainMS >= 70000 {
			t.Fatalf("worker drain outside recovery: %dms", r.RecoveryDrainMS)
		}
	})
}

func TestCompetitionStopsBeforeTimedWorkWhenPreflightFails(t *testing.T) {
	for mode, failure := range map[string]string{"identity": "credential-oracle-failed", "audit": "competition-admission-audit-preflight",
		"warmup": "pressure-search-preflight-httpError", "warmup-order": "pressure-search-preflight-incorrectBody",
		"warmup-total": "pressure-search-preflight-incorrectBody"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newCompetitionTransportFixture(t, mode)
				r := runCompetition(t.Context(), f.in, f.client)
				if r.Failure != failure || len(r.Phases) != 0 || f.admissions != 0 || f.edits != 0 {
					t.Fatalf("%s preflight did not stop timed operations: %s", mode, r.Failure)
				}
			})
		})
	}
}

func TestCompetitionJobRequiresSuccessfulRetainedEvidence(t *testing.T) {
	for mode, failure := range map[string]string{
		"terminal": "job-terminal-refusal", "progress": "job-progress-unproven", "snapshot": "job-snapshot-unproven",
		"membership": "job-snapshot-unproven", "occurrence": "job-snapshot-unproven",
		"foreign-observation": "job-snapshot-unproven", "result": "job-result-unproven", "early-completion": "job-terminal-timestamp-invalid",
		"job-invalid-receipt": "job-admission-unresolved", "job-duplicate": "job-deduplicated",
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newCompetitionTransportFixture(t, mode)
				now := time.Now()
				r := measureCompetitionJob(t.Context(), f.client(0, 0, 0), f.in, now, now, now.Add(2*time.Second),
					"second-admin", quietTenant, f.in.QuietSource, f.in.QuietMembers, "quiet-pressure")
				if r.Failure != failure || r.VerifiedMS != 0 || f.admissions != 1 {
					t.Fatalf("%s left invalid Job evidence: %+v", mode, r)
				}
			})
		})
	}
}

func TestCompetitionEditRequiresExactRetainedRevision(t *testing.T) {
	for mode, failure := range map[string]string{
		"edit-before-read": "edit-before-read", "edit-effect-read": "edit-effect-read", "edit-refusal": "edit-command-refused",
		"edit-invalid-receipt": "edit-invalid-acknowledgement", "edit-no-effect": "edit-single-effect-unproven", "edit-revision": "edit-exact-revision-unproven",
	} {
		t.Run(mode, func(t *testing.T) {
			f := newCompetitionTransportFixture(t, mode)
			now := time.Now()
			r := measureCompetitionEdit(t.Context(), f.client(0, 0, 0), f.in, now, now, now.Add(2*time.Second), "pressure")
			if r.Failure != failure || r.VerifiedMS != 0 {
				t.Fatalf("%s left invalid edit evidence: %+v", mode, r)
			}
		})
	}
}

func TestCompetitionPoolRequiresCompleteExposition(t *testing.T) {
	f := newCompetitionTransportFixture(t, "")
	res := f.metrics()
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	if err != nil || parseCompetitionPool(raw, time.Second).Maximum != 2 || !competitionDrained(raw) {
		t.Fatalf("valid metrics did not parse: %v", err)
	}
	for name, mutate := range map[string]func(string) string{
		"missing start": func(text string) string {
			return strings.TrimPrefix(text, "open_agentic_catalog_process_start_time_seconds 123\n")
		},
		"duplicate counter": func(text string) string {
			return text + "open_agentic_catalog_postgresql_pool_acquires_total 9\n"
		},
		"negative acquisitions": func(text string) string {
			return strings.Replace(text, "pool_acquires_total ", "pool_acquires_total -", 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			if sample := parseCompetitionPool([]byte(mutate(string(raw))), time.Second); sample.StartedAt != 0 {
				t.Fatalf("invalid pool exposition supplied evidence: %+v", sample)
			}
		})
	}
	for _, replacement := range []string{"", `open_agentic_catalog_jobs{state="queued"} 1`} {
		if competitionDrained([]byte(strings.Replace(string(raw), `open_agentic_catalog_jobs{state="queued"} 0`, replacement, 1))) {
			t.Fatal("missing or pending Jobs supplied drain evidence")
		}
	}
}
