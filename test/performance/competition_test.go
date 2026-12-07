package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/test/performance/arrival"
)

func competitionID(index int) string {
	return fmt.Sprintf("00000000-0000-7000-8000-%012d", index+1000)
}

func competitionReadsFixture(phase string, seconds, rate, capacity int) arrival.Report {
	result := arrival.Report{
		Config:  arrival.Config{Phases: []arrival.Phase{{Name: phase, Seconds: seconds, Rate: rate}}, InFlight: capacity, WindowSeconds: 1, ReportRequestDuration: true},
		Planned: seconds * rate, Scheduled: seconds * rate, Started: seconds * rate, Correct: seconds * rate,
		RequestDuration: arrival.Durations{Samples: seconds * rate},
	}
	for i := range seconds {
		result.Windows = append(result.Windows, arrival.Window{
			Phase: phase, OffsetSeconds: i, Seconds: 1, Target: rate, Planned: rate, Scheduled: rate, Started: rate,
			Outcomes: map[string]int{arrival.Correct: rate}, WallOutcomes: map[string]int{arrival.Correct: rate}, WallStarts: rate,
			RequestDuration: arrival.Durations{Samples: rate}, SchedulingLag: arrival.Durations{Samples: rate},
		})
	}
	return result
}

func TestCompetitionReadAccountingAndRefusalContract(t *testing.T) {
	quiet := competitionReadsFixture("baseline", 20, 1, 3)
	if !competitionReads(quiet, "baseline", 20, 1, 3, false) {
		t.Fatal("complete quiet schedule refused")
	}
	quiet.Started--
	quiet.RequestDuration.Samples--
	quiet.Correct--
	quiet.Missed++
	window := &quiet.Windows[0]
	window.Started, window.MissedBusy = 0, 1
	window.RequestDuration.Samples, window.WallStarts = 0, 0
	window.Outcomes, window.WallOutcomes = nil, nil
	if competitionReads(quiet, "baseline", 20, 1, 3, false) {
		t.Fatal("missing quiet read was hidden by the other successes")
	}

	pressure := competitionReadsFixture("pressure", 2, 4, 3)
	window = &pressure.Windows[0]
	pressure.Correct -= 3
	pressure.Started--
	pressure.RequestDuration.Samples--
	pressure.Missed++
	window.Started, window.MissedBusy = 3, 1
	window.RequestDuration.Samples, window.WallStarts = 3, 3
	window.Outcomes = map[string]int{arrival.Correct: 1, arrival.Timeout: 1, arrival.HTTPError: 1}
	window.WallOutcomes = window.Outcomes
	window.HTTP = map[string]int{"503/REQUEST_DEADLINE_EXCEEDED": 1}
	if !competitionReads(pressure, "pressure", 2, 4, 3, true) {
		t.Fatal("explicit pressure refusals and a client miss should reconcile")
	}
	window.HTTP = map[string]int{"503/DEPENDENCY_UNAVAILABLE": 1}
	if competitionReads(pressure, "pressure", 2, 4, 3, true) {
		t.Fatal("an unrelated failure was accepted on status alone")
	}
}

func TestCompetitionRefusesIncoherentArrivalReports(t *testing.T) {
	for name, mutate := range map[string]func(*arrival.Report){
		"stopped early":  func(r *arrival.Report) { r.StopReason = arrival.Incorrect },
		"shifted window": func(r *arrival.Report) { r.Windows[0].OffsetSeconds = 1 },
		"refusal without outcome": func(r *arrival.Report) {
			r.Windows[0].HTTP = map[string]int{"503/REQUEST_DEADLINE_EXCEEDED": 1}
		},
		"unlisted transport failure": func(r *arrival.Report) {
			r.Windows[0].Outcomes = map[string]int{arrival.Correct: 3, arrival.Transport: 1}
			r.Windows[0].WallOutcomes = r.Windows[0].Outcomes
		},
		"missing durations": func(r *arrival.Report) { r.Windows[0].RequestDuration.Samples = 0 },
		"negative late count": func(r *arrival.Report) {
			r.AfterIssuance = map[string]int{arrival.Correct: -1}
		},
		"unsupported outstanding count": func(r *arrival.Report) { r.OutstandingAtStop++ },
	} {
		t.Run(name, func(t *testing.T) {
			r := competitionReadsFixture("pressure", 2, 4, 4)
			mutate(&r)
			if competitionReads(r, "pressure", 2, 4, 4, true) {
				t.Fatal("incoherent report qualified")
			}
		})
	}
}

func TestCompetitionPoolRequiresWarmSameProcessDeltas(t *testing.T) {
	start := competitionPoolSample{StartedAt: 123, Total: 100, Waited: 40, Wait: 2, Connected: 2, Maximum: 2}
	end := start
	end.Total, end.Waited, end.Wait, end.SampleMS = 120, 45, 3, 1000
	delta, ok := poolDifference(start, end, true)
	if !ok || delta.Total != 20 || delta.Waited != 5 || delta.Wait != 1 || delta.WaitShare == nil || *delta.WaitShare != .25 {
		t.Fatalf("unexpected phase delta: %+v", delta)
	}
	end = start
	end.SampleMS = 1000
	if zero, valid := poolDifference(start, end, false); !valid || zero.WaitShare != nil {
		t.Fatal("no acquisitions must not appear as a successful ratio")
	}
	end.Total--
	if _, valid := poolDifference(start, end, false); valid {
		t.Fatal("counter reset admitted")
	}
	end.Total, end.StartedAt = 120, 124
	if _, valid := poolDifference(start, end, true); valid {
		t.Fatal("replacement process admitted")
	}
	end.StartedAt, end.Waited = start.StartedAt, start.Waited+21
	if _, valid := poolDifference(start, end, true); valid {
		t.Fatal("more waiting acquires than acquires admitted")
	}
}

func TestCompetitionCredentialSwapChecksRetainedTenantAndRelease(t *testing.T) {
	private := catalog.CatalogSearchResponse{Profile: "core-lexical-v1", Tier: "core", DurableTotal: 1, Items: []catalog.CatalogSearchResult{{
		Type: "local", Local: &catalog.CatalogSearchLocal{
			Resource:        catalog.CatalogResourceSummary{TenantID: quietTenant},
			Release:         catalog.CatalogReleaseSummary{ID: competitionID(1)},
			ListingRevision: catalog.CatalogListingStatus{Visibility: catalog.VisibilityTenant},
			Evidence: catalog.CatalogEvidenceSummary{
				State: catalog.EvidenceComplete, LegalRights: catalog.LegalRightsSummary{State: catalog.LegalRightsNotAssessed},
				Trust: catalog.CatalogTrustSummary{State: catalog.TrustNotAssessed},
			},
		},
	}}}
	raw, err := json.Marshal(private)
	if err != nil || !probeMatches(raw, quietTenant, competitionID(1)) ||
		probeMatches(raw, competingTenant, competitionID(1)) || probeMatches(raw, quietTenant, competitionID(2)) {
		var decoded catalog.CatalogSearchResponse
		t.Fatalf("private release oracle disagreed with its fixture: %v, decode: %v", err, json.Unmarshal(raw, &decoded))
	}
	private.Items[0].Local.ListingRevision.Visibility = catalog.VisibilityPublic
	raw, err = json.Marshal(private)
	if err != nil || probeMatches(raw, quietTenant, competitionID(1)) {
		t.Fatal("a public release supplied the private oracle")
	}
}

func completeCompetitionEvidence() (competitionInput, competitionReport) {
	now := time.Unix(1000, 0).UTC()
	drained := true
	in := ownedCompetitionInput()
	result := competitionReport{Origin: now, IdentityProven: true, AdmissionAuditReady: true, Version: competitionReportVersion, Rate: in.Rate, RunID: in.RunID}
	var from int64
	var acquired, waited uint64
	for i, phase := range competitionPhases {
		to := from + 1000*int64(phase.Seconds)
		row := competitionPhase{Phase: phase.Name, FromMS: from, ToMS: to,
			QuietRead: competitionReadsFixture(phase.Name, phase.Seconds, 1, 3)}
		points := competitionPoolPoints(from, to)
		for index, at := range points {
			acquired += 10
			sample := competitionPoolSample{StartedAt: 123, Total: acquired, Connected: 2, Maximum: 2,
				RequestMS: at + 1, SampleMS: at + 2}
			if phase.Name == "pressure" {
				waited += 9
				sample.InUse = 2
			}
			sample.Waited, sample.Wait = waited, float64(waited)/10
			row.APISamples = append(row.APISamples, sample)
			if index == 0 || index == len(points)-1 {
				sample.WorkerDrained = &drained
				row.WorkerSamples = append(row.WorkerSamples, sample)
			}
		}
		row.Write = competitionWrite{competitionAction: competitionAction{SubmittedMS: from + 2000, CompletedMS: from + 2001,
			VerifiedMS: from + 2002, Attempts: []string{"201"}}, ListingRevision: int64(5 + i), RevisionID: competitionID(10 + i)}
		row.Job = competitionJob{competitionAction: competitionAction{SubmittedMS: from + 3050, CompletedMS: from + 3700,
			VerifiedMS: from + 4000, Attempts: []string{"202"}}, SourceID: in.QuietSource.ID,
			JobID: competitionID(20 + i), SnapshotID: competitionID(30 + i),
			EligibleAt: now.Add(time.Duration(from+3050) * time.Millisecond),
			TerminalAt: now.Add(time.Duration(from+3690) * time.Millisecond)}
		if phase.Name == "pressure" {
			arrivals := competitionReadsFixture(phase.Name, phase.Seconds, in.Rate, in.InFlight)
			row.PressureRead = &arrivals
			for index, source := range in.PressureSources {
				job := row.Job
				job.SubmittedMS = from + 3000
				job.SourceID, job.JobID, job.SnapshotID = source.ID, competitionID(40+index), competitionID(50+index)
				row.PressureJobs = append(row.PressureJobs, job)
			}
		}
		result.Phases = append(result.Phases, row)
		from = to
	}
	return in, result
}

func TestCompetitionQualificationRejectsLateAndIncompleteEvidence(t *testing.T) {
	in, report := completeCompetitionEvidence()
	qualifyCompetition(in, &report)
	if report.Status != "passed" {
		t.Fatalf("valid evidence failed: %s", report.Failure)
	}
	for _, control := range []struct {
		name   string
		change func(*competitionReport)
		want   string
	}{
		{"absent quiet probes", func(v *competitionReport) { v.Phases[0].QuietRead = arrival.Report{} }, "competition-quiet-reads-incomplete"},
		{"demand in baseline", func(v *competitionReport) { v.Phases[0].PressureRead = v.Phases[1].PressureRead }, "competition-demand-outside-pressure"},
		{"missing demand evidence", func(v *competitionReport) { v.Phases[1].PressureRead = nil }, "competition-pressure-incomplete"},
		{"wrong pressure source", func(v *competitionReport) { v.Phases[1].PressureJobs[0].SourceID = competitionID(901) }, "competition-pressure-incomplete"},
		{"late quiet Job", func(v *competitionReport) { v.Phases[1].Job.CompletedMS = 51000 }, "competition-quiet-job-incomplete"},
		{"unresolved edit", func(v *competitionReport) { v.Phases[1].Write.Failure = "unresolved" }, "competition-quiet-edit-incomplete"},
		{"unexpected edit replay refusal", func(v *competitionReport) {
			v.Phases[1].Write.Attempts = []string{"transport", "500"}
		}, "competition-quiet-edit-incomplete"},
		{"deduplicated Job", func(v *competitionReport) { v.Phases[1].PressureJobs[0].Existing = true }, "competition-job-evidence-incomplete"},
		{"missing Job replay readback", func(v *competitionReport) {
			job := &v.Phases[1].Job
			job.AuditCheck, job.Attempts = "absent", []string{"transport", "timeout"}
		}, "competition-job-evidence-incomplete"},
		{"workers never compete", func(v *competitionReport) {
			for i := range v.Phases[1].PressureJobs {
				job := &v.Phases[1].PressureJobs[i]
				job.EligibleAt = v.Origin.Add(24 * time.Second)
				job.TerminalAt = v.Origin.Add(24100 * time.Millisecond)
				job.CompletedMS, job.VerifiedMS = 24200, 24300
			}
		}, "competition-pressure-incomplete"},
		{"no drain", func(v *competitionReport) {
			undrained := false
			v.Phases[2].WorkerSamples[1].WorkerDrained = &undrained
		}, "competition-recovery-drain-unproven"},
		{"unmeasured contention", func(v *competitionReport) {
			for index := range v.Phases[1].APISamples {
				v.Phases[1].APISamples[index].InUse = 0
			}
		}, "competition-saturation-inconclusive"},
		{"missing phase sample", func(v *competitionReport) { v.Phases[1].APISamples = v.Phases[1].APISamples[1:] }, "competition-pool-evidence-incomplete"},
		{"end sample crosses phase", func(v *competitionReport) {
			samples := v.Phases[1].APISamples
			samples[len(samples)-1].SampleMS = v.Phases[1].ToMS + 1
		}, "competition-pool-evidence-incomplete"},
		{"clock step", func(v *competitionReport) { v.ClockStepMS = -30 }, "competition-identity-phase-or-clock"},
	} {
		t.Run(control.name, func(t *testing.T) {
			in, report := completeCompetitionEvidence()
			control.change(&report)
			qualifyCompetition(in, &report)
			if report.Status == "passed" || report.Failure != control.want {
				t.Fatalf("status=%s failure=%s want=%s", report.Status, report.Failure, control.want)
			}
		})
	}
}

func TestCompetitionArtifactMustReproduceVerdict(t *testing.T) {
	in, report := completeCompetitionEvidence()
	qualifyCompetition(in, &report)
	var native bytes.Buffer
	if err := json.NewEncoder(&native).Encode(report); err != nil || !verifiedCompetitionReport(in, native.Bytes()) {
		t.Fatalf("complete native evidence failed validation: %v, %s", err, report.Failure)
	}
	report.Phases[1].WorkerOverlapMS += 4200
	native.Reset()
	if err := json.NewEncoder(&native).Encode(report); err != nil || verifiedCompetitionReport(in, native.Bytes()) {
		t.Fatal("edited overlap escaped native verification")
	}
	report.Phases = report.Phases[:1]
	native.Reset()
	if err := json.NewEncoder(&native).Encode(report); err != nil || verifiedCompetitionReport(in, native.Bytes()) {
		t.Fatal("missing phases escaped native verification")
	}
}

func TestCompetitionInputAcceptsOnlyOwnedFixture(t *testing.T) {
	if !ownedCompetitionInput().valid() {
		t.Fatal("owned loopback fixture rejected")
	}
	for name, mutate := range map[string]func(*competitionInput){
		"foreign destination": func(in *competitionInput) { in.API = "http://192.0.2.1:8001" },
		"same listener":       func(in *competitionInput) { in.Worker = in.API },
		"unbounded demand":    func(in *competitionInput) { in.Rate = 161 },
		"reused source":       func(in *competitionInput) { in.QuietSource = in.PressureSources[2] },
		"wrong revision":      func(in *competitionInput) { in.QuietSource.Revision++ },
		"invalid identifier":  func(in *competitionInput) { in.PrimaryRelease = "not-a-uuid" },
		"duplicate member":    func(in *competitionInput) { in.QuietMembers[0] = in.QuietMembers[1] },
		"unbounded member":    func(in *competitionInput) { in.QuietMembers[2] += strings.Repeat("a", 512) },
	} {
		t.Run(name, func(t *testing.T) {
			in := ownedCompetitionInput()
			mutate(&in)
			if in.valid() {
				t.Fatal("invalid fixture admitted")
			}
		})
	}
}

func TestCompetitionExecutableRequiresCompleteOwnedFiles(t *testing.T) {
	dir := t.TempDir()
	input, output := filepath.Join(dir, "profile.json"), filepath.Join(dir, "evidence.json")
	args := []string{input, output}
	var diagnostic bytes.Buffer
	if executeCompetition(nil, true, &diagnostic) != 2 || executeCompetition(args, true, &diagnostic) != 2 {
		t.Fatal("verifier accepted missing inputs")
	}
	if err := os.WriteFile(input, bytes.Repeat([]byte(" "), 8193), 0o600); err != nil {
		t.Fatal(err)
	}
	if executeCompetition(args, true, &diagnostic) != 2 {
		t.Fatal("verifier accepted an oversized profile")
	}
	in, report := completeCompetitionEvidence()
	profile, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input, profile, 0o600); err != nil {
		t.Fatal(err)
	}
	if executeCompetition(args, true, &diagnostic) != 1 {
		t.Fatal("verifier accepted missing native evidence")
	}
	qualifyCompetition(in, &report)
	var native bytes.Buffer
	if err := json.NewEncoder(&native).Encode(report); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(output, native.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if executeCompetition(args, false, &diagnostic) != 2 {
		t.Fatal("workload overwrote evidence from a previous invocation")
	}
	if executeCompetition(args, true, &diagnostic) != 0 {
		t.Fatalf("complete native evidence failed verification: %s", diagnostic.String())
	}
}
