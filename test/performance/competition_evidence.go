package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jsondoc"
	"github.com/open-agentic-catalog/open-agentic-catalog/test/performance/arrival"
)

type competitionResponse struct {
	body    []byte
	etag    string
	status  int
	outcome string
}

func competitionRequest(ctx context.Context, client *http.Client, method, url, token string, body []byte, key, etag string) competitionResponse {
	request, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return competitionResponse{outcome: arrival.Transport}
	}
	// Any command retry is explicit and retains its exact binding.
	request.GetBody = nil
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
		request.Header.Set("If-Match", etag)
	}
	response, err := client.Do(request)
	if err != nil {
		return competitionResponse{outcome: string(classifyRequest(err))}
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	result := competitionResponse{status: response.StatusCode, etag: response.Header.Get("ETag")}
	switch {
	case err != nil:
		result.outcome = string(classifyRequest(err))
	case len(raw) > 1<<20:
		result.outcome = arrival.Incorrect
	case response.StatusCode < 200 || response.StatusCode >= 300:
		result.outcome = loadHTTPCode(response.StatusCode, raw)
	default:
		result.body = raw
		result.outcome = strconv.Itoa(response.StatusCode)
	}
	return result
}

func (r competitionResponse) decode(status int, value any) bool {
	return r.outcome == strconv.Itoa(status) && jsondoc.Validate(r.body) == nil && json.Unmarshal(r.body, value) == nil
}

func competitionRead(ctx context.Context, client *http.Client, in competitionInput, path, token string, value any) bool {
	return competitionRequest(ctx, client, http.MethodGet, in.API+"/api/v1"+path, token, nil, "", "").decode(200, value)
}

func competitionUncertain(outcome string) bool {
	return outcome == arrival.Transport || outcome == arrival.Timeout || outcome == "503/REQUEST_DEADLINE_EXCEEDED"
}

func measureCompetitionEdit(ctx context.Context, client *http.Client, in competitionInput, origin, at, deadline time.Time, phase string) (out competitionWrite) {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	out.Failure = "edit-not-issued"
	if !waitCompetition(ctx, at) {
		return out
	}
	const actor = "second-contributor"
	path := in.API + "/api/v1/catalog-listings/" + in.QuietListing
	var before catalog.CatalogListing
	first := competitionRequest(ctx, client, http.MethodGet, path, actor, nil, "", "")
	if !first.decode(200, &before) || first.etag == "" || before.ID != in.QuietListing || before.TenantID != quietTenant || before.CurrentReleaseID != in.QuietRelease {
		out.Failure = "edit-before-read"
		return out
	}
	edit := in.Edit
	edit.Description = "Owned competition edit " + phase
	body, err := json.Marshal(edit)
	if err != nil {
		out.Failure = "edit-fixture-encoding"
		return out
	}
	key := "perf-" + in.RunID + "-competition-edit-" + phase
	post := func() competitionResponse {
		return competitionRequest(ctx, client, http.MethodPost, path+"/revisions", actor, body, key, first.etag)
	}
	out.SubmittedMS = time.Since(origin).Milliseconds()
	initial := post()
	out.Attempts = append(out.Attempts, initial.outcome)
	var accepted struct {
		Listing  catalog.CatalogListing
		Revision catalog.ListingRevision
	}
	acknowledged := initial.decode(201, &accepted)
	if !acknowledged && (initial.outcome == "201" || initial.outcome == arrival.Incorrect) {
		out.Attempts[0] = "201/INVALID_ACK"
		out.Failure = "edit-invalid-acknowledgement"
		return out
	}
	// A missing response does not imply a failed command. Reconcile from a
	// separate read before deciding if the original command needs replay.
	if !acknowledged && !competitionUncertain(initial.outcome) {
		out.Failure = "edit-command-refused"
		return out
	}
	written := competitionRequest(ctx, client, http.MethodGet, path, "second-admin", nil, "", "")
	var after catalog.CatalogListing
	if !written.decode(200, &after) {
		out.Failure = "edit-effect-read"
		return out
	}
	if !acknowledged && after == before && written.etag == first.etag {
		replayed := post()
		out.Attempts = append(out.Attempts, replayed.outcome)
		acknowledged = replayed.decode(201, &accepted)
		if !acknowledged && (replayed.outcome == "201" || replayed.outcome == arrival.Incorrect) {
			out.Attempts[len(out.Attempts)-1] = "201/INVALID_ACK"
			out.Failure = "edit-invalid-acknowledgement"
			return out
		}
		if !acknowledged && !competitionUncertain(replayed.outcome) {
			out.Failure = "edit-replay-refused"
			return out
		}
		written = competitionRequest(ctx, client, http.MethodGet, path, "second-admin", nil, "", "")
		if !written.decode(200, &after) {
			out.Failure = "edit-replay-effect-read"
			return out
		}
	}
	out.CompletedMS = time.Since(origin).Milliseconds()
	out.ListingRevision, out.RevisionID = after.Revision, after.CandidateRevisionID
	if after.ID != before.ID || after.TenantID != quietTenant || after.Revision != before.Revision+1 ||
		after.CurrentReleaseID != before.CurrentReleaseID || after.CandidateRevisionID == before.CandidateRevisionID ||
		!identity.ValidTenantID(after.CandidateRevisionID) || written.etag == "" || written.etag == first.etag ||
		acknowledged && (accepted.Listing.Revision != after.Revision || accepted.Revision.ID != after.CandidateRevisionID) {
		out.Failure = "edit-single-effect-unproven"
		return out
	}
	var revision catalog.ListingRevision
	if !competitionRead(ctx, client, in, "/listing-revisions/"+after.CandidateRevisionID, "second-admin", &revision) ||
		revision.TenantID != quietTenant || revision.ID != after.CandidateRevisionID || revision.ListingID != after.ID ||
		revision.Description != edit.Description || revision.DisplayName != edit.DisplayName ||
		revision.VersionRevisionID != edit.VersionRevisionID || revision.PublisherID != edit.PublisherID ||
		revision.Visibility != catalog.VisibilityTenant || revision.License != edit.License {
		out.Failure = "edit-exact-revision-unproven"
		return out
	}
	out.VerifiedMS = time.Since(origin).Milliseconds()
	out.Failure = ""
	return out
}

type competitionJobReceipt struct {
	Job      jobs.View
	Existing *bool
}

func competitionSourceAdmission(ctx context.Context, client *http.Client, in competitionInput, actor, tenant string,
	source competitionSource, issuedAt time.Time) (string, bool, string) {
	query := url.Values{
		"action": {"source.sync.requested"}, "targetType": {"federation_source"}, "targetId": {source.ID},
		"occurredFrom": {issuedAt.Add(-10 * time.Millisecond).UTC().Format(time.RFC3339Nano)}, "limit": {"2"},
	}
	var page struct {
		Items []struct {
			TenantID, Action, TargetType, TargetID string
			At                                     time.Time
			Details                                struct {
				Facts struct {
					SourceRevision int64
					JobID          string
					Trigger        string
					Deduplicated   *bool
				}
			}
		}
		NextCursor string
	}
	if !competitionRead(ctx, client, in, "/audit-events?"+query.Encode(), actor, &page) || page.Items == nil || page.NextCursor != "" || len(page.Items) > 1 {
		return "", false, "unresolved"
	}
	if len(page.Items) == 0 {
		return "", false, "absent"
	}
	row := page.Items[0]
	facts := row.Details.Facts
	if row.TenantID != tenant || row.Action != "source.sync.requested" || row.TargetType != "federation_source" ||
		row.TargetID != source.ID || row.At.Before(issuedAt.Add(-10*time.Millisecond)) || row.At.After(time.Now().Add(10*time.Millisecond)) ||
		facts.SourceRevision != source.Revision || facts.Trigger != "manual" || facts.Deduplicated == nil || !identity.ValidTenantID(facts.JobID) {
		return "", false, "unresolved"
	}
	return facts.JobID, *facts.Deduplicated, "found"
}

func competitionEnqueue(ctx context.Context, client *http.Client, in competitionInput, origin time.Time,
	actor, tenant string, source competitionSource, name string, out *competitionJob) (jobs.View, bool) {
	key := "perf-" + in.RunID + "-competition-" + name
	url := in.API + "/api/v1/federation/sources/" + source.ID + ":sync"
	etag := `"rev-` + strconv.FormatInt(source.Revision, 10) + `"`
	issuedAt := time.Now()
	out.SubmittedMS = issuedAt.Sub(origin).Milliseconds()
	readAdmission := func() (jobs.View, bool, string) {
		jobID, existing, check := competitionSourceAdmission(ctx, client, in, actor, tenant, source, issuedAt)
		if check != "found" {
			return jobs.View{}, false, check
		}
		out.JobID, out.Existing = jobID, existing
		var job jobs.View
		ok := competitionRead(ctx, client, in, "/jobs/"+jobID, actor, &job)
		return job, ok && job.ID == jobID && job.TenantID == tenant && job.Kind == "source.sync", check
	}
	response := competitionRequest(ctx, client, http.MethodPost, url, actor, []byte("{}"), key, etag)
	out.Attempts = append(out.Attempts, response.outcome)
	if competitionUncertain(response.outcome) {
		job, ok, check := readAdmission()
		out.AuditCheck = check
		if check != "absent" {
			return job, ok
		}
		response = competitionRequest(ctx, client, http.MethodPost, url, actor, []byte("{}"), key, etag)
		out.Attempts = append(out.Attempts, response.outcome)
		if competitionUncertain(response.outcome) {
			job, ok, out.ReplayAuditCheck = readAdmission()
			return job, ok
		}
	}
	var receipt competitionJobReceipt
	if !response.decode(202, &receipt) || receipt.Existing == nil || !identity.ValidTenantID(receipt.Job.ID) ||
		receipt.Job.TenantID != tenant || receipt.Job.Kind != "source.sync" {
		if response.outcome == "202" || response.outcome == arrival.Incorrect {
			out.Attempts[len(out.Attempts)-1] = "202/INVALID_ACK"
		}
		return jobs.View{}, false
	}
	out.JobID, out.Existing = receipt.Job.ID, *receipt.Existing
	return receipt.Job, true
}

func measureCompetitionJob(ctx context.Context, client *http.Client, in competitionInput, origin, at, deadline time.Time,
	actor, tenant string, source competitionSource, members []string, name string) (out competitionJob) {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	out.SourceID = source.ID
	out.Failure = "job-not-issued"
	if !waitCompetition(ctx, at) {
		return out
	}
	job, admitted := competitionEnqueue(ctx, client, in, origin, actor, tenant, source, name, &out)
	admissionObservedAt := time.Now().UTC()
	if !admitted {
		out.Failure = "job-admission-unresolved"
		return out
	}
	if out.Existing {
		out.Failure = "job-deduplicated"
		return out
	}
	for job.State != jobs.StateSucceeded {
		if job.State != jobs.StateQueued && job.State != jobs.StateRunning && job.State != jobs.StateWaiting {
			out.Failure = "job-terminal-refusal"
			return out
		}
		if !waitCompetition(ctx, time.Now().Add(150*time.Millisecond)) ||
			!competitionRead(ctx, client, in, "/jobs/"+out.JobID, actor, &job) ||
			job.ID != out.JobID || job.TenantID != tenant || job.Kind != "source.sync" {
			out.Failure = "job-progress-unproven"
			return out
		}
	}
	out.CompletedMS = time.Since(origin).Milliseconds()
	if job.Result == nil || job.Result.SourceID != source.ID || !identity.ValidTenantID(job.Result.SnapshotID) ||
		job.Attempt != 1 || job.NotBefore.IsZero() || job.CreatedAt.IsZero() || job.UpdatedAt.IsZero() {
		out.Failure = "job-result-unproven"
		return out
	}
	out.SnapshotID = job.Result.SnapshotID
	due := job.CreatedAt
	if job.NotBefore.After(due) {
		due = job.NotBefore
	}
	if !job.UpdatedAt.After(due) {
		out.Failure = "job-terminal-timestamp-invalid"
		return out
	}
	// A timestamp assigned during enqueue may precede the commit. Only the
	// portion after the fixture independently observes admission proves work
	// was eligible or running. A faster Job can have no provable overlap.
	out.EligibleAt, out.TerminalAt = due, job.UpdatedAt
	if admissionObservedAt.After(due) {
		out.EligibleAt = admissionObservedAt
	}
	if !verifyCompetitionSnapshot(ctx, client, in, actor, tenant, source, out.SnapshotID, members) {
		out.Failure = "job-snapshot-unproven"
		return out
	}
	out.VerifiedMS = time.Since(origin).Milliseconds()
	out.Failure = ""
	return out
}

func verifyCompetitionSnapshot(ctx context.Context, client *http.Client, in competitionInput, actor, tenant string,
	source competitionSource, snapshotID string, members []string) bool {
	var snapshot federation.Snapshot
	if !competitionRead(ctx, client, in, "/federation/snapshots/"+snapshotID, actor, &snapshot) ||
		snapshot.ID != snapshotID || snapshot.TenantID != tenant || snapshot.SourceID != source.ID ||
		snapshot.SourceRevision != source.Revision || snapshot.State != federation.SnapshotComplete ||
		!snapshot.EnumerationComplete || snapshot.CompletedAt == nil || snapshot.MemberCount != len(members) {
		return false
	}
	var observations struct {
		Items      []federation.Observation
		NextCursor string
	}
	if !competitionRead(ctx, client, in, "/observations?sourceId="+source.ID+"&freshness=current&limit=10", actor, &observations) ||
		observations.NextCursor != "" || len(observations.Items) != len(members) {
		return false
	}
	found := make([]string, 0, len(members))
	for _, row := range observations.Items {
		if row.TenantID != tenant || row.SourceID != source.ID || !identity.ValidTenantID(row.ID) {
			return false
		}
		var occurrences struct {
			Items []federation.ObservationOccurrence
		}
		if !competitionRead(ctx, client, in, "/observations/"+row.ID+"/occurrences?limit=10", actor, &occurrences) ||
			!slices.ContainsFunc(occurrences.Items, func(item federation.ObservationOccurrence) bool {
				return item.SnapshotID == snapshotID && item.SourceID == source.ID && item.SourceRevision == source.Revision
			}) {
			return false
		}
		found = append(found, row.Identifier)
	}
	slices.Sort(found)
	return slices.Equal(found, members)
}

func parseCompetitionPool(raw []byte, elapsed time.Duration) competitionPoolSample {
	keys := []string{"open_agentic_catalog_process_start_time_seconds", poolPrefix + "acquires_total",
		poolPrefix + "empty_acquires_total", poolPrefix + "empty_acquire_seconds_total", poolPrefix + "acquire_canceled_total",
		poolPrefix + `connections{state="acquired"}`, poolPrefix + `connections{state="total"}`, poolPrefix + `connections{state="maximum"}`}
	values := make(map[string]string, len(keys))
	for _, line := range strings.Split(string(raw), "\n") {
		key, value, ok := strings.Cut(line, " ")
		if ok && slices.Contains(keys, key) {
			if _, duplicate := values[key]; duplicate {
				return competitionPoolSample{}
			}
			values[key] = value
		}
	}
	start, e1 := strconv.ParseFloat(values[keys[0]], 64)
	wait, e2 := strconv.ParseFloat(values[keys[3]], 64)
	if e1 != nil || e2 != nil || !(start > 0 && start < 1e12 && wait >= 0 && wait < 1e8) {
		return competitionPoolSample{}
	}
	counters := [6]uint64{}
	for i, index := range [6]int{1, 2, 4, 5, 6, 7} {
		value, err := strconv.ParseUint(values[keys[index]], 10, 64)
		if err != nil {
			return competitionPoolSample{}
		}
		counters[i] = value
	}
	return competitionPoolSample{StartedAt: start, Total: counters[0], Waited: counters[1], Wait: wait, Canceled: counters[2],
		InUse: counters[3], Connected: counters[4], Maximum: counters[5], SampleMS: elapsed.Milliseconds()}
}

func poolDifference(start, end competitionPoolSample, full bool) (competitionPoolDelta, bool) {
	delta := competitionPoolDelta{Start: start, End: end, FullObserved: full}
	if start.StartedAt == 0 || start.StartedAt != end.StartedAt || start.Maximum != 2 || end.Maximum != 2 ||
		end.Total < start.Total || end.Waited < start.Waited || end.Wait < start.Wait || end.Canceled < start.Canceled ||
		start.InUse > start.Connected || end.InUse > end.Connected || start.Connected > 2 || end.Connected > 2 ||
		end.SampleMS <= start.SampleMS {
		return delta, false
	}
	delta.Total = end.Total - start.Total
	delta.Waited = end.Waited - start.Waited
	delta.Wait = end.Wait - start.Wait
	delta.Canceled = end.Canceled - start.Canceled
	if delta.Waited > delta.Total {
		return delta, false
	}
	if delta.Total != 0 {
		share := float64(delta.Waited) / float64(delta.Total)
		delta.WaitShare = &share
	}
	return delta, true
}

func measureCompetitionPools(ctx context.Context, client *http.Client, in competitionInput, origin time.Time, out *competitionReport) {
	sample := func(url string, at int64, worker bool) competitionPoolSample {
		deadline := origin.Add(time.Duration(at+poolSampleBudgetMS) * time.Millisecond)
		call, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		start := time.Now()
		response := competitionRequest(call, client, http.MethodGet, url+"/metrics", "", nil, "", "")
		now := time.Now()
		if step := competitionClockStep(origin, now); math.Abs(step) > math.Abs(out.ClockStepMS) {
			out.ClockStepMS = step
		}
		value := parseCompetitionPool(response.body, now.Sub(origin))
		value.RequestMS = start.Sub(origin).Milliseconds()
		if worker {
			drained := response.status == 200 && competitionDrained(response.body)
			value.WorkerDrained = &drained
		}
		return value
	}
	for i := range out.Phases {
		row := &out.Phases[i]
		points := competitionPoolPoints(row.FromMS, row.ToMS)
		for i, at := range points {
			if !waitCompetition(ctx, origin.Add(time.Duration(at)*time.Millisecond)) {
				return
			}
			row.APISamples = append(row.APISamples, sample(in.API, at, false))
			if i == 0 || i == len(points)-1 {
				row.WorkerSamples = append(row.WorkerSamples, sample(in.Worker, at, true))
			}
		}
	}
}

func competitionPoolPoints(start, end int64) []int64 {
	points := []int64{start + poolStartOffsetMS}
	for at := start + 1000; at < end; at += 1000 {
		points = append(points, at)
	}
	return append(points, end-poolEndOffsetMS)
}

func competitionPoolSeries(points []int64, samples []competitionPoolSample, prior competitionPoolSample, worker bool) (competitionPoolDelta, bool) {
	if len(samples) != len(points) || len(points) < 2 {
		return competitionPoolDelta{}, false
	}
	full := false
	for index, sample := range samples {
		if sample.RequestMS < points[index] || sample.SampleMS < sample.RequestMS ||
			sample.SampleMS >= points[index]+poolSampleBudgetMS || (sample.WorkerDrained != nil) != worker {
			return competitionPoolDelta{}, false
		}
		if index > 0 || prior.StartedAt != 0 {
			if _, valid := poolDifference(prior, sample, false); !valid {
				return competitionPoolDelta{}, false
			}
		}
		prior = sample
		full = full || sample.InUse == sample.Maximum
	}
	return poolDifference(samples[0], samples[len(samples)-1], full)
}

func competitionDrained(raw []byte) bool {
	const prefix = "open_agentic_catalog_"
	want := map[string]string{
		prefix + "operational_snapshot_available": "1",
		prefix + `jobs{state="queued"}`:           "0", prefix + `jobs{state="running"}`: "0", prefix + `jobs{state="waiting"}`: "0",
		prefix + `outbox_events{state="pending"}`: "0",
	}
	for _, line := range strings.Split(string(raw), "\n") {
		key, value, _ := strings.Cut(line, " ")
		if expected, ok := want[key]; ok {
			if value != expected {
				return false
			}
			want[key] = ""
		}
	}
	for _, value := range want {
		if value != "" {
			return false
		}
	}
	return true
}

func competitionReads(r arrival.Report, phase string, seconds, rate, capacity int, pressure bool) bool {
	if r.StopReason != "" || !r.CompletionsReconcile() || len(r.Windows) != seconds || r.Planned != seconds*rate ||
		r.Config.InFlight != capacity || r.Unexecuted != 0 || r.Scheduled != r.Planned || r.Started+r.Missed != r.Planned ||
		r.Config.WindowSeconds != 1 || !r.Config.ReportRequestDuration || !slices.Equal(r.Config.Phases, []arrival.Phase{{Name: phase, Seconds: seconds, Rate: rate}}) {
		return false
	}
	started, correct, wallStarts := 0, 0, 0
	for index, window := range r.Windows {
		if window.Phase != phase || window.OffsetSeconds != index || window.Seconds != 1 || window.Target != rate ||
			window.Planned != rate || window.Scheduled != rate || window.Unexecuted != 0 ||
			window.Started+window.MissedBusy+window.MissedLate != rate ||
			window.Started < 0 || window.MissedBusy < 0 || window.MissedLate < 0 {
			return false
		}
		httpCount := 0
		for key, count := range window.HTTP {
			if !pressure || key != "503/REQUEST_DEADLINE_EXCEEDED" || count <= 0 {
				return false
			}
			httpCount += count
		}
		if window.Outcomes[arrival.HTTPError] != httpCount {
			return false
		}
		outcomes := 0
		for key, count := range window.Outcomes {
			if count <= 0 || key != arrival.Correct && !(pressure && (key == arrival.HTTPError || key == arrival.Timeout)) {
				return false
			}
			outcomes += count
		}
		if outcomes != window.Started || window.PeakInFlight > capacity ||
			window.RequestDuration.Samples != window.Started || window.SchedulingLag.Samples != window.Scheduled ||
			window.WallStarts < 0 {
			return false
		}
		started += window.Started
		correct += window.Outcomes[arrival.Correct]
		wallStarts += window.WallStarts
	}
	drained, outstanding := 0, 0
	for _, count := range r.DrainOutcomes {
		drained += count
	}
	for _, count := range r.AfterIssuance {
		if count < 0 {
			return false
		}
		outstanding += count
	}
	if started != r.Started || correct != r.Correct || wallStarts != started ||
		r.RequestDuration.Samples != started || outstanding != r.OutstandingAtStop || drained > outstanding {
		return false
	}
	if pressure {
		return r.Correct > 0
	}
	return r.Started == r.Planned && r.Correct-r.DrainOutcomes[arrival.Correct] >= seconds*9/10
}

func (a competitionAction) timely(from, deadline int64) bool {
	return a.Failure == "" && a.SubmittedMS >= from &&
		a.CompletedMS >= a.SubmittedMS && a.VerifiedMS >= a.CompletedMS && a.VerifiedMS < deadline
}

func (w competitionWrite) verifiedAttempts() bool {
	return len(w.Attempts) == 1 && (w.Attempts[0] == "201" || competitionUncertain(w.Attempts[0])) ||
		len(w.Attempts) == 2 && competitionUncertain(w.Attempts[0]) &&
			(w.Attempts[1] == "201" || competitionUncertain(w.Attempts[1]))
}

func (job competitionJob) verifiedAdmission() bool {
	switch job.AuditCheck {
	case "":
		return job.ReplayAuditCheck == "" && slices.Equal(job.Attempts, []string{"202"})
	case "found":
		return job.ReplayAuditCheck == "" && len(job.Attempts) == 1 && competitionUncertain(job.Attempts[0])
	case "absent":
		return len(job.Attempts) == 2 && competitionUncertain(job.Attempts[0]) &&
			(job.Attempts[1] == "202" && job.ReplayAuditCheck == "" ||
				competitionUncertain(job.Attempts[1]) && job.ReplayAuditCheck == "found")
	default:
		return false
	}
}

func competitionOverlap(quiet, pressure competitionJob, start, end time.Time) int64 {
	// First-attempt successful Jobs have no intervening retry window. Their
	// retained due/admission and terminal timestamps bound the eligible interval.
	first := start
	for _, candidate := range []time.Time{quiet.EligibleAt, pressure.EligibleAt} {
		if candidate.After(first) {
			first = candidate
		}
	}
	last := end
	for _, candidate := range []time.Time{quiet.TerminalAt, pressure.TerminalAt} {
		if candidate.Before(last) {
			last = candidate
		}
	}
	return max(0, last.Sub(first).Milliseconds())
}

func qualifyCompetition(in competitionInput, out *competitionReport) {
	if out.Failure != "" {
		return
	}
	if !out.IdentityProven || !out.AdmissionAuditReady || len(out.Phases) != len(competitionPhases) || !(math.Abs(out.ClockStepMS) <= 10) {
		out.Failure = "competition-identity-phase-or-clock"
		return
	}
	var elapsed, revision int64
	var lastAPI, lastWorker competitionPoolSample
	seenJobs, seenSnapshots := map[string]bool{}, map[string]bool{}
	for i, expected := range competitionPhases {
		row := &out.Phases[i]
		next := elapsed + int64(expected.Seconds)*1000
		row.WorkerOverlapMS = 0
		if row.Phase != expected.Name || row.FromMS != elapsed || row.ToMS != next ||
			!competitionReads(row.QuietRead, row.Phase, expected.Seconds, 1, 3, false) {
			out.Failure = "competition-quiet-reads-incomplete"
			return
		}
		points := competitionPoolPoints(elapsed, next)
		api, apiOK := competitionPoolSeries(points, row.APISamples, lastAPI, false)
		worker, workerOK := competitionPoolSeries([]int64{points[0], points[len(points)-1]}, row.WorkerSamples, lastWorker, true)
		if !apiOK || !workerOK || api.WaitShare == nil || api.Start.Connected != api.Start.Maximum {
			out.Failure = "competition-pool-evidence-incomplete"
			return
		}
		row.API, row.Worker = api, worker
		lastAPI, lastWorker = api.End, worker.End
		if !row.Write.timely(row.FromMS+2000, row.FromMS+12000) || !row.Write.verifiedAttempts() || !identity.ValidTenantID(row.Write.RevisionID) ||
			row.Write.ListingRevision < 2 || revision != 0 && row.Write.ListingRevision != revision+1 {
			out.Failure = "competition-quiet-edit-incomplete"
			return
		}
		revision = row.Write.ListingRevision
		if !row.Job.timely(row.FromMS+3050, row.FromMS+15000) || row.Job.SourceID != in.QuietSource.ID {
			out.Failure = "competition-quiet-job-incomplete"
			return
		}
		for _, job := range append(slices.Clone(row.PressureJobs), row.Job) {
			if job.Existing || !job.verifiedAdmission() || !identity.ValidTenantID(job.JobID) || !identity.ValidTenantID(job.SnapshotID) ||
				seenJobs[job.JobID] || seenSnapshots[job.SnapshotID] || job.TerminalAt.IsZero() ||
				job.EligibleAt.Before(out.Origin.Add(time.Duration(job.SubmittedMS-10)*time.Millisecond)) ||
				job.TerminalAt.Before(out.Origin.Add(time.Duration(job.SubmittedMS-10)*time.Millisecond)) ||
				job.EligibleAt.After(out.Origin.Add(time.Duration(job.CompletedMS+11)*time.Millisecond)) ||
				job.TerminalAt.After(out.Origin.Add(time.Duration(job.CompletedMS+11)*time.Millisecond)) {
				out.Failure = "competition-job-evidence-incomplete"
				return
			}
			seenJobs[job.JobID], seenSnapshots[job.SnapshotID] = true, true
		}
		if expected.Name == "pressure" {
			if !qualifyCompetitionPressure(in, out.Origin, row, expected.Seconds) {
				out.Failure = "competition-pressure-incomplete"
				return
			}
		} else if row.PressureRead != nil || len(row.PressureJobs) != 0 {
			out.Failure = "competition-demand-outside-pressure"
			return
		}
		elapsed = next
	}
	baseline, pressure := out.Phases[0].API, out.Phases[1].API
	recovery := out.Phases[2]
	if recovery.Worker.End.WorkerDrained == nil || !*recovery.Worker.End.WorkerDrained {
		out.Failure = "competition-recovery-drain-unproven"
		return
	}
	out.RecoveryDrainMS = recovery.Worker.End.SampleMS
	if baseline.WaitShare == nil || pressure.WaitShare == nil || !pressure.FullObserved ||
		*pressure.WaitShare < 0.10 || *pressure.WaitShare-*baseline.WaitShare < 0.05 || pressure.Wait <= 0 {
		out.Failure = "competition-saturation-inconclusive"
		return
	}
	out.Saturation = "observed"
	out.Status = "passed"
}

func qualifyCompetitionPressure(in competitionInput, origin time.Time, row *competitionPhase, seconds int) bool {
	if row.PressureRead == nil || !competitionReads(*row.PressureRead, row.Phase, seconds, in.Rate, in.InFlight, true) ||
		len(row.PressureJobs) != len(in.PressureSources) {
		return false
	}
	for i, job := range row.PressureJobs {
		if job.SourceID != in.PressureSources[i].ID || !job.timely(row.FromMS+3000, row.FromMS+15000) {
			return false
		}
		row.WorkerOverlapMS = max(row.WorkerOverlapMS, competitionOverlap(row.Job, job,
			origin.Add(time.Duration(row.FromMS)*time.Millisecond), origin.Add(time.Duration(row.ToMS)*time.Millisecond)))
	}
	return row.WorkerOverlapMS > 0
}
