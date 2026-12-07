package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jsondoc"
	"github.com/open-agentic-catalog/open-agentic-catalog/test/performance/arrival"
	fixture "github.com/open-agentic-catalog/open-agentic-catalog/test/performance/scalefixture"
)

const (
	competingTenant          = "00000000-0000-7000-8000-000000000001"
	quietTenant              = "00000000-0000-7000-8000-000000000002"
	probeSearch              = `{"text":"competitionprobe","limit":20,"origins":["local"]}`
	pressureSearch           = `{"text":"Scale Local","order":"publisher_asc","limit":20,"origins":["local"]}`
	poolPrefix               = "open_agentic_catalog_postgresql_pool_"
	competitionReportVersion = 2
	competitionReportLimit   = 512 << 10
	poolStartOffsetMS        = 100
	poolEndOffsetMS          = 500
	poolSampleBudgetMS       = 350
)

var competitionRunID = regexp.MustCompile(`^[a-f0-9]{24}$`)

var competitionPhases = [...]arrival.Phase{
	{Name: "baseline", Seconds: 20, Rate: 1},
	{Name: "pressure", Seconds: 30, Rate: 1},
	{Name: "recovery", Seconds: 20, Rate: 1},
}

type competitionSource struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
}

type competitionEdit struct {
	VersionRevisionID string `json:"versionRevisionId"`
	PublisherID       string `json:"publisherId"`
	DisplayName       string `json:"displayName"`
	Description       string `json:"description"`
	License           string `json:"license"`
	Visibility        string `json:"visibility"`
}

type competitionInput struct {
	API                string              `json:"api"`
	Worker             string              `json:"worker"`
	RunID              string              `json:"runId"`
	Rate               int                 `json:"rate"`
	InFlight           int                 `json:"inFlight"`
	PressurePopulation int                 `json:"pressurePopulation"`
	PrimaryRelease     string              `json:"primaryRelease"`
	QuietRelease       string              `json:"quietRelease"`
	QuietListing       string              `json:"quietListing"`
	Edit               competitionEdit     `json:"edit"`
	QuietSource        competitionSource   `json:"quietSource"`
	PressureSources    []competitionSource `json:"pressureSources"`
	QuietMembers       []string            `json:"quietMembers"`
	PressureMembers    []string            `json:"pressureMembers"`
}

func competitionLoopback(raw string) bool {
	host, found := strings.CutPrefix(raw, "http://")
	address, err := netip.ParseAddrPort(host)
	return found && err == nil && address.Addr() == netip.MustParseAddr("127.0.0.1") && address.Port() != 0
}

func (in competitionInput) valid() bool {
	if !competitionLoopback(in.API) || !competitionLoopback(in.Worker) || in.API == in.Worker ||
		!competitionRunID.MatchString(in.RunID) || in.Rate < 20 || in.Rate > 160 || in.InFlight != 32 ||
		in.PressurePopulation != 997 || in.PrimaryRelease == in.QuietRelease || len(in.PressureSources) != 3 {
		return false
	}
	ids := []string{in.PrimaryRelease, in.QuietRelease, in.QuietListing, in.Edit.PublisherID, in.Edit.VersionRevisionID}
	for _, source := range append(slices.Clone(in.PressureSources), in.QuietSource) {
		if source.Revision != 1 || slices.Contains(ids, source.ID) {
			return false
		}
		ids = append(ids, source.ID)
	}
	for _, id := range ids {
		if !identity.ValidTenantID(id) {
			return false
		}
	}
	for _, members := range [][]string{in.QuietMembers, in.PressureMembers} {
		if len(members) != 3 || !slices.IsSorted(members) || len(slices.Compact(slices.Clone(members))) != 3 {
			return false
		}
		for _, member := range members {
			if !strings.HasPrefix(member, "urn:air:") || len(member) > 512 {
				return false
			}
		}
	}
	return true
}

type competitionPoolSample struct {
	StartedAt     float64 `json:"processStartSeconds"`
	Total         uint64  `json:"acquires"`
	Waited        uint64  `json:"emptyAcquires"`
	Wait          float64 `json:"emptyAcquireSeconds"`
	Canceled      uint64  `json:"canceledAcquires"`
	InUse         uint64  `json:"acquired"`
	Connected     uint64  `json:"connected"`
	Maximum       uint64  `json:"maximum"`
	RequestMS     int64   `json:"requestMs"`
	SampleMS      int64   `json:"sampleMs"`
	WorkerDrained *bool   `json:"workerDrained,omitempty"`
}

type competitionPoolDelta struct {
	Start        competitionPoolSample `json:"start"`
	End          competitionPoolSample `json:"end"`
	Total        uint64                `json:"acquires"`
	Waited       uint64                `json:"emptyAcquires"`
	Wait         float64               `json:"emptyAcquireSeconds"`
	Canceled     uint64                `json:"canceledAcquires"`
	WaitShare    *float64              `json:"waitShare"`
	FullObserved bool                  `json:"fullObserved"`
}

type competitionAction struct {
	SubmittedMS int64    `json:"submittedMs"`
	CompletedMS int64    `json:"completedMs"`
	VerifiedMS  int64    `json:"verifiedMs"`
	Attempts    []string `json:"attempts"`
	Failure     string   `json:"failure,omitempty"`
}

type competitionWrite struct {
	competitionAction
	ListingRevision int64  `json:"listingRevision"`
	RevisionID      string `json:"revisionId,omitempty"`
}

type competitionJob struct {
	competitionAction
	JobID            string    `json:"jobId,omitempty"`
	SourceID         string    `json:"sourceId"`
	SnapshotID       string    `json:"snapshotId,omitempty"`
	Existing         bool      `json:"existing"`
	AuditCheck       string    `json:"admissionAuditCheck,omitempty"`
	ReplayAuditCheck string    `json:"replayAdmissionAuditCheck,omitempty"`
	EligibleAt       time.Time `json:"eligibleAt"`
	TerminalAt       time.Time `json:"terminalAt"`
}

type competitionPhase struct {
	Phase           string                  `json:"phase"`
	FromMS          int64                   `json:"fromMs"`
	ToMS            int64                   `json:"toMs"`
	QuietRead       arrival.Report          `json:"quietRead"`
	PressureRead    *arrival.Report         `json:"pressureRead,omitempty"`
	Write           competitionWrite        `json:"write"`
	Job             competitionJob          `json:"job"`
	PressureJobs    []competitionJob        `json:"pressureJobs,omitempty"`
	API             competitionPoolDelta    `json:"apiPool"`
	Worker          competitionPoolDelta    `json:"workerPool"`
	APISamples      []competitionPoolSample `json:"apiPoolSamples"`
	WorkerSamples   []competitionPoolSample `json:"workerPoolSamples"`
	WorkerOverlapMS int64                   `json:"workerOverlapMs"`
}

type competitionReport struct {
	Version             int                `json:"version"`
	RunID               string             `json:"runId"`
	Status              string             `json:"status"`
	Failure             string             `json:"failure,omitempty"`
	Saturation          string             `json:"saturation"`
	Origin              time.Time          `json:"origin"`
	ClockStepMS         float64            `json:"clockStepMs"`
	IdentityProven      bool               `json:"swappedCredentialsDetected"`
	AdmissionAuditReady bool               `json:"admissionAuditReady"`
	RecoveryDrainMS     int64              `json:"recoveryDrainVerifiedMs"`
	Rate                int                `json:"rate"`
	Phases              []competitionPhase `json:"phases"`
}

func probeMatches(raw []byte, tenant, release string) bool {
	var page catalog.CatalogSearchResponse
	return jsondoc.Validate(raw) == nil && json.Unmarshal(raw, &page) == nil &&
		page.Profile == "core-lexical-v1" && page.Tier == "core" && !page.Partial && page.LiveCount == 0 &&
		page.DurableTotal == 1 && page.NextCursor == "" && len(page.Items) == 1 &&
		page.Items[0].Type == "local" && page.Items[0].Local != nil &&
		page.Items[0].Local.Resource.TenantID == tenant && page.Items[0].Local.Release.ID == release &&
		page.Items[0].Local.ListingRevision.Visibility == catalog.VisibilityTenant
}

func pressureMatches(raw []byte, population int) bool {
	var page catalog.CatalogSearchResponse
	if jsondoc.Validate(raw) != nil || json.Unmarshal(raw, &page) != nil ||
		page.Profile != "core-lexical-v1" || page.Tier != "core" || page.Partial || page.LiveCount != 0 ||
		page.DurableTotal != population || page.NextCursor == "" || len(page.Items) != 20 {
		return false
	}
	for i, item := range page.Items {
		if item.Type != "local" || item.Local == nil || item.Local.Resource.TenantID != competingTenant ||
			item.Identifier != fixture.Identifier(i, false) || !identity.ValidTenantID(item.Local.Release.ID) ||
			item.Local.ListingRevision.Visibility != catalog.VisibilityTenant {
			return false
		}
	}
	return true
}

func waitCompetition(ctx context.Context, at time.Time) bool {
	timer := time.NewTimer(max(0, time.Until(at)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

func competitionClockStep(origin, observed time.Time) float64 {
	return float64(observed.UnixNano()-origin.UnixNano()-int64(observed.Sub(origin))) / float64(time.Millisecond)
}

func runCompetition(ctx context.Context, in competitionInput, newClient func(time.Duration, time.Duration, int) *http.Client) competitionReport {
	out := competitionReport{Version: competitionReportVersion, RunID: in.RunID, Rate: in.Rate, Status: "incomplete", Saturation: "inconclusive"}
	base := in.API + "/api/v1/catalog/search"
	client := newClient(3*time.Second, 3*time.Second, in.InFlight)
	defer client.CloseIdleConnections()
	quietCommands := newClient(3*time.Second, 3*time.Second, 2)
	defer quietCommands.CloseIdleConnections()
	pressureCommands := newClient(3*time.Second, 3*time.Second, 3)
	defer pressureCommands.CloseIdleConnections()
	observer := newClient(time.Second, time.Second, 1)
	defer observer.CloseIdleConnections()
	matchQuiet := func(raw []byte) bool { return probeMatches(raw, quietTenant, in.QuietRelease) }
	matchPrimary := func(raw []byte) bool { return probeMatches(raw, competingTenant, in.PrimaryRelease) }
	matchPressure := func(raw []byte) bool { return pressureMatches(raw, in.PressurePopulation) }
	for _, probe := range []struct {
		token string
		match func([]byte) bool
	}{
		{"local-reader", matchPrimary}, {"second-reader", matchQuiet},
		{"local-reader", func(raw []byte) bool { return matchPrimary(raw) && !matchQuiet(raw) }},
		{"second-reader", func(raw []byte) bool { return matchQuiet(raw) && !matchPrimary(raw) }},
	} {
		if searchExchange(client, base, probe.token, probeSearch, probe.match)(ctx).Outcome != arrival.Correct {
			out.Failure = "credential-oracle-failed"
			return out
		}
	}
	out.IdentityProven = true
	issuedAt := time.Now()
	for _, source := range in.PressureSources {
		if _, _, check := competitionSourceAdmission(ctx, pressureCommands, in, "local-admin", competingTenant, source, issuedAt); check != "absent" {
			out.Failure = "competition-admission-audit-preflight"
			return out
		}
	}
	if _, _, check := competitionSourceAdmission(ctx, quietCommands, in, "second-admin", quietTenant, in.QuietSource, issuedAt); check != "absent" {
		out.Failure = "competition-admission-audit-preflight"
		return out
	}
	out.AdmissionAuditReady = true
	if err := warmCompetition(ctx, client, base, matchPressure); err != nil {
		out.Failure = err.Error()
		return out
	}
	origin := time.Now().Add(500 * time.Millisecond)
	out.Origin = origin.UTC()
	out.Phases = make([]competitionPhase, len(competitionPhases))
	var readers, actions sync.WaitGroup
	group := arrival.NewGroup()
	offset := time.Duration(0)
	for i, phase := range competitionPhases {
		start := origin.Add(offset)
		offset += time.Duration(phase.Seconds) * time.Second
		end := origin.Add(offset)
		row := &out.Phases[i]
		row.Phase, row.FromMS, row.ToMS = phase.Name, start.Sub(origin).Milliseconds(), end.Sub(origin).Milliseconds()
		readers.Go(func() {
			quiet := newClient(3*time.Second, 3*time.Second, 3)
			defer quiet.CloseIdleConnections()
			row.QuietRead, _ = group.Run(ctx, arrival.Config{Phases: []arrival.Phase{phase}, InFlight: 3, WindowSeconds: 1, ReportRequestDuration: true},
				3*time.Second, start, searchExchange(quiet, base, "second-reader", probeSearch, matchQuiet))
		})
		if phase.Name == "pressure" {
			readers.Go(func() {
				load := arrival.Phase{Name: phase.Name, Seconds: phase.Seconds, Rate: in.Rate}
				result, _ := group.Run(ctx, arrival.Config{Phases: []arrival.Phase{load}, InFlight: in.InFlight, WindowSeconds: 1, ReportRequestDuration: true},
					3*time.Second, start, searchExchange(client, base, "local-reader", pressureSearch, matchPressure))
				row.PressureRead = &result
			})
			actions.Go(func() {
				row.PressureJobs = make([]competitionJob, len(in.PressureSources))
				var work sync.WaitGroup
				for index, source := range in.PressureSources {
					work.Go(func() {
						row.PressureJobs[index] = measureCompetitionJob(ctx, pressureCommands, in, origin, start.Add(3*time.Second), start.Add(15*time.Second),
							"local-admin", competingTenant, source, in.PressureMembers, "pressure-"+strconv.Itoa(index))
					})
				}
				work.Wait()
			})
		}
		actions.Go(func() {
			row.Write = measureCompetitionEdit(ctx, quietCommands, in, origin, start.Add(2*time.Second), start.Add(12*time.Second), phase.Name)
		})
		actions.Go(func() {
			row.Job = measureCompetitionJob(ctx, quietCommands, in, origin, start.Add(3*time.Second+50*time.Millisecond), start.Add(15*time.Second),
				"second-admin", quietTenant, in.QuietSource, in.QuietMembers, "quiet-"+phase.Name)
		})
	}
	measureCompetitionPools(ctx, observer, in, origin, &out)
	readers.Wait()
	actions.Wait()
	if step := competitionClockStep(origin, time.Now()); math.Abs(step) > math.Abs(out.ClockStepMS) {
		out.ClockStepMS = step
	}
	qualifyCompetition(in, &out)
	return out
}

func warmCompetition(ctx context.Context, client *http.Client, url string, match func([]byte) bool) error {
	var workers sync.WaitGroup
	var outcomes [8]string
	for index := range outcomes {
		workers.Go(func() {
			outcomes[index] = searchExchange(client, url, "local-reader", pressureSearch, match)(ctx).Outcome
		})
	}
	workers.Wait()
	for _, outcome := range outcomes {
		if outcome != arrival.Correct {
			return errors.New("pressure-search-preflight-" + outcome)
		}
	}
	return nil
}

func readCompetitionFile(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path) // #nosec G304 G703 -- path supplied by the local harness invocation, with bounded reads.
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, errors.New("unreadable competition evidence")
	}
	return raw, nil
}

func verifiedCompetitionReport(in competitionInput, raw []byte) bool {
	var report competitionReport
	if decodeScale(raw, &report) != nil || report.Version != competitionReportVersion ||
		report.RunID != in.RunID || report.Rate != in.Rate || report.Status != "passed" ||
		report.Failure != "" || report.Origin.IsZero() {
		return false
	}
	// Recompute the verdict and every derived field before accepting the exact
	// native report. Missing fields cannot become a trusted successful result.
	report.Status, report.Saturation, report.RecoveryDrainMS = "incomplete", "inconclusive", 0
	qualifyCompetition(in, &report)
	var canonical bytes.Buffer
	return report.Status == "passed" && json.NewEncoder(&canonical).Encode(report) == nil &&
		bytes.Equal(canonical.Bytes(), raw)
}

func executeCompetition(args []string, verify bool, stderr io.Writer) int {
	if len(args) != 2 {
		return 2
	}
	raw, err := readCompetitionFile(args[0], 8192)
	var in competitionInput
	if err != nil || decodeScale(raw, &in) != nil || !in.valid() {
		_, _ = fmt.Fprintln(stderr, "invalid competition profile")
		return 2
	}
	if verify {
		artifact, err := readCompetitionFile(args[1], competitionReportLimit)
		if err != nil || !verifiedCompetitionReport(in, artifact) {
			_, _ = fmt.Fprintln(stderr, "competition evidence did not reproduce its verdict")
			return 1
		}
		return 0
	}
	output, err := os.OpenFile(args[1], os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G703 -- exclusive, invocation-owned report.
	if err != nil {
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 85*time.Second)
	defer cancel()
	report := runCompetition(ctx, in, boundedHTTPPool)
	err = json.NewEncoder(output).Encode(report)
	closeErr := output.Close()
	if err != nil || closeErr != nil || report.Status != "passed" {
		return 1
	}
	return 0
}
