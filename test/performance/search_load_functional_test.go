//go:build functional

package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/test/performance/arrival"
)

func TestArrivalDriverAgainstHTTPPeer(t *testing.T) {
	body, match := loadTestReference(t)
	for _, tc := range []struct{ name, outcome, status string }{
		{"slow-correct", arrival.Correct, ""}, {"permission", arrival.HTTPError, "403/FORBIDDEN"}, {"api-deadline", arrival.HTTPError, "503/REQUEST_DEADLINE_EXCEEDED"},
		{"redirect", arrival.HTTPError, "302"}, {"unknown-code", arrival.HTTPError, "429"}, {"truncated-error", arrival.Transport, "503"}, {"timeout", arrival.Timeout, ""}, {"wrong-page", arrival.Incorrect, ""}, {"transport", arrival.Transport, ""}, {"canceled", arrival.Canceled, ""},
		{"body-at-limit", arrival.Correct, ""}, {"body-over-limit", arrival.Incorrect, ""}, {"truncated-page", arrival.Transport, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls atomic.Int32
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var query struct {
					Text  string `json:"text"`
					Limit int    `json:"limit"`
				}
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/catalog/search" || r.Header.Get("Authorization") != "Bearer synthetic" || json.NewDecoder(r.Body).Decode(&query) != nil || query.Text != "commonterm" || query.Limit != 20 {
					t.Error("wrong request")
				}
				switch tc.name {
				case "slow-correct":
					w.WriteHeader(http.StatusOK)
					if err := http.NewResponseController(w).Flush(); err != nil {
						t.Error(err)
						return
					}
					time.Sleep(1050 * time.Millisecond)
					_, _ = w.Write(body)
				case "permission":
					http.Error(w, `{"code":"FORBIDDEN","detail":"private"}`, http.StatusForbidden)
				case "api-deadline":
					http.Error(w, `{"code":"REQUEST_DEADLINE_EXCEEDED"}`, http.StatusServiceUnavailable)
				case "truncated-error":
					w.Header().Set("Content-Length", "100")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"code":`))
				case "body-at-limit", "body-over-limit":
					// Whitespace preserves the exact Search page. Only the wire size differs.
					size := 1 << 20
					if tc.name == "body-over-limit" {
						size++
					}
					_, _ = w.Write(body)
					_, _ = w.Write(bytes.Repeat([]byte(" "), size-len(body)))
				case "truncated-page":
					w.Header().Set("Content-Length", strconv.Itoa(len(body)+1))
					_, _ = w.Write(body)
				case "redirect":
					http.Redirect(w, r, "/must-not-follow", http.StatusFound)
				case "unknown-code":
					http.Error(w, `{"code":"PRIVATE_DETAIL"}`, http.StatusTooManyRequests)
				case "wrong-page":
					_, _ = w.Write([]byte(`{"items":[]}`))
				case "timeout":
					<-r.Context().Done()
				case "canceled":
					cancel()
					<-r.Context().Done()
				}
			}))
			defer peer.Close()
			deadline := 3 * time.Second
			if tc.name == "timeout" {
				deadline = 150 * time.Millisecond
			}
			wantCalls := int32(1)
			if tc.name == "transport" {
				peer.Close()
				wantCalls = 0
			}
			cfg := arrival.Config{WindowSeconds: 1, InFlight: 1, Phases: []arrival.Phase{{Name: "read", Rate: 1, Seconds: 1}}}
			trial, err := runLoadTrial(ctx, arrival.NewGroup(), cfg, deadline, time.Time{}, peer.URL+"/api/v1/catalog/search", "synthetic", match)
			if err != nil {
				t.Fatal(err)
			}
			r := trial.Report
			w := r.Windows[0]
			if r.Started != 1 || r.Missed != 0 || w.Outcomes[tc.outcome] != 1 || len(w.Outcomes) != 1 || calls.Load() != wantCalls {
				t.Fatalf("calls=%d, report=%+v", calls.Load(), r)
			}
			if tc.status != "" && w.HTTP[tc.status] != 1 {
				t.Errorf("status evidence %v", w.HTTP)
			}
			if tc.name == "slow-correct" && (!r.Complete() || w.Timely1S.Count != 0 || w.Timely2S.Count != 1 || r.DrainOutcomes[arrival.Correct] != 1 || w.ConnectionWait.Samples != 1) {
				t.Fatalf("late body counted incorrectly: %+v", r)
			}
			if tc.outcome != arrival.Correct && (r.Complete() || w.Timely2S.Count != 0) {
				t.Fatal("failed exchange got success credit")
			}
			if tc.name == "body-at-limit" && !r.Complete() || tc.name == "body-over-limit" && r.StopReason != arrival.Incorrect {
				t.Fatalf("wrong verdict at the body-size boundary: correct=%d stop=%q", r.Correct, r.StopReason)
			}
		})
	}
}

func TestCanceledCalibrationRetainsDiagnosticsWithoutServiceTraffic(t *testing.T) {
	body, _ := loadTestReference(t)
	digest, err := scaleDigest(body, &scaleProfile{Case: "common", Items: 1000})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	service := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
	}))
	defer service.Close()
	in := loadInput{Address: service.Listener.Addr().String(), Reader: "synthetic", Digest: hex.EncodeToString(digest[:])}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out bytes.Buffer
	if err := qualifySearchLoad(ctx, in, 10*time.Second, body, &out); err != nil {
		t.Fatal(err)
	}
	var q arrival.Qualification
	if err := json.Unmarshal(out.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	r := q.Calibration.Report
	if q.Passed() || r.StopReason != arrival.Canceled || r.Unexecuted != 800 || r.Scheduled != 0 || q.CalibrationPeerRequests != 0 || calls.Load() != 0 || q.Service != nil || q.Probe != nil || q.APIDeadlineMS != 10000 || q.ClientDeadlineMS != 12000 {
		t.Fatalf("invalid canceled qualification: %+v", q)
	}
}

func TestServiceSmokeSeparatesProbeAndReconcilesPeerReads(t *testing.T) {
	body, match := loadTestReference(t)
	var mu sync.Mutex
	connections := map[string]int{}
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic" || r.URL.Path != "/api/v1/catalog/search" {
			http.Error(w, "unexpected request", http.StatusForbidden)
			return
		}
		mu.Lock()
		connections[r.RemoteAddr]++
		mu.Unlock()
		_, _ = w.Write(body)
	}))
	defer peer.Close()
	service, probe, err := runServiceSmoke(t.Context(), 3*time.Second, peer.URL+"/api/v1/catalog/search", "synthetic", match)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	total := 0
	for _, n := range connections {
		total += n
	}
	if !service.Report.Complete() || !probe.Complete() || service.Report.Correct != 15 || probe.Correct != 3 || len(connections) < 2 || total != service.Report.Correct+probe.Correct {
		t.Fatalf("service %d, probe %d, reads by connection %v", service.Report.Correct, probe.Correct, connections)
	}
}

func TestIncorrectServicePageStopsWorkloadAndProbe(t *testing.T) {
	body, match := loadTestReference(t)
	var calls atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 3 {
			_, _ = w.Write([]byte(`{"items":[]}`))
			return
		}
		_, _ = w.Write(body)
	}))
	defer peer.Close()
	service, probe, err := runServiceSmoke(t.Context(), 3*time.Second, peer.URL, "synthetic", match)
	if err != nil {
		t.Fatal(err)
	}
	wrong := 0
	for _, report := range []*arrival.Report{&service.Report, probe} {
		if report.StopReason != arrival.Incorrect || report.Unexecuted == 0 || report.Complete() {
			t.Errorf("schedule %s, stop=%q, unexecuted=%d", report.Config.Phases[0].Name, report.StopReason, report.Unexecuted)
		}
		for _, window := range report.Windows {
			wrong += window.Outcomes[arrival.Incorrect]
		}
	}
	if wrong != 1 || int(calls.Load()) != service.Report.Started+probe.Started {
		t.Fatalf("wrong pages=%d, observed=%d, workload=%d, probe=%d", wrong, calls.Load(), service.Report.Started, probe.Started)
	}
}

func TestSteadySessionReconcilesAStoppedStageAndRejectsAnInvalidNextStage(t *testing.T) {
	body, match := loadTestReference(t)
	var calls atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" {
			http.Error(w, "bad token", http.StatusForbidden)
			return
		}
		if calls.Add(1) == 3 {
			_, _ = w.Write([]byte("{}"))
			return
		}
		_, _ = w.Write(body)
	}))
	defer peer.Close()
	lines := make(chan []byte, 2)
	lines <- []byte(`{"kind":"warmup","rps":10}`)
	lines <- []byte(`{"kind":"confirm","rps":161}`)
	close(lines)
	var out bytes.Buffer
	if err := serveSteadyStages(t.Context(), lines, json.NewEncoder(&out), time.Second, peer.URL, "fixture", match, 32); err == nil {
		t.Fatal("unbounded stage admitted")
	}
	var pair arrival.StageResult
	if err := json.Unmarshal(out.Bytes(), &pair); err != nil {
		t.Fatal(err)
	}
	if pair.Work.Report.StopReason != arrival.Incorrect || pair.Probe.StopReason != arrival.Incorrect || pair.Work.Report.Correct+pair.Probe.Correct+1 != int(calls.Load()) {
		t.Fatalf("incorrect stopped-stage receipt: %+v", pair)
	}
}

func TestLoadQualificationOnlyIssuesServiceRequestsAfterCalibration(t *testing.T) {
	body, _ := loadTestReference(t)
	digest, err := scaleDigest(body, &scaleProfile{Case: "common", Items: 1000})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("anonymous service request")
		}
		calls.Add(1)
		_, _ = w.Write(body)
	}))
	defer service.Close()
	in := loadInput{Address: service.Listener.Addr().String(), Reader: "fixture", Digest: hex.EncodeToString(digest[:])}
	var out bytes.Buffer
	if err := qualifySearchLoad(t.Context(), in, time.Second, body, &out); err != nil {
		t.Fatal(err)
	}
	var q arrival.Qualification
	if err := json.Unmarshal(out.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	if q.CalibrationPeerRequests != q.Calibration.Report.Started || q.Calibration.Report.Correct != q.CalibrationPeerRequests || q.CalibrationPeerRequests == 0 {
		t.Fatalf("unreconciled calibration: %d / %d / %d", q.CalibrationPeerRequests, q.Calibration.Report.Started, q.Calibration.Report.Correct)
	}
	if !q.Calibrated() {
		if calls.Load() != 0 || q.Service != nil || q.Probe != nil {
			t.Fatal("sent Service traffic after a limited calibration")
		}
		return
	}
	if q.Service == nil || q.Probe == nil || q.Service.Report.Correct+q.Probe.Correct != int(calls.Load()) || calls.Load() == 0 {
		t.Fatal("Service traffic differs from the qualification receipt")
	}
}

func TestSteadyCalibrationCountsConnectionWarmupSeparately(t *testing.T) {
	body, match := loadTestReference(t)
	q, err := calibrateReaders(t.Context(), time.Second, body, match, 32)
	if err != nil {
		t.Fatal(err)
	}
	r := q.Calibration.Report
	if q.CalibrationWarmup != 32 || r.Planned != 800 || r.Missed+r.Started != 800 || q.CalibrationPeerRequests != r.Started || q.CalibrationPeerRequests != r.Correct || r.Correct == 0 {
		t.Fatalf("warm-up polluted measured calibration: warm=%d, scheduled=%d, started=%d, correct=%d, peer=%d", q.CalibrationWarmup, r.Scheduled, r.Started, r.Correct, q.CalibrationPeerRequests)
	}
}

func TestQualificationHoldStopsOnWrongPageFromHTTPPeer(t *testing.T) {
	_, match := loadTestReference(t)
	var calls atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("wrong credential")
		}
		calls.Add(1)
		_, _ = w.Write([]byte("{}"))
	}))
	defer peer.Close()
	read, closeReaders := steadyReaders(time.Second, peer.URL, "fixture", match, 1, 1)
	defer closeReaders()
	stage := arrival.Stage{Kind: "hold", Rate: arrival.QualificationRate}
	pair, err := runSteadyPhase(t.Context(), stage, time.Second, read, read)
	if err != nil || calls.Load() == 0 || pair.Work.Report.Planned != 91800 || pair.Probe.Planned != 1800 || pair.Work.Report.StopReason != arrival.Incorrect || pair.Probe.StopReason != arrival.Incorrect || arrival.QualifyDelivered(stage, pair, nil, 2) == nil {
		t.Fatalf("hold did not report the failed read: %v, %q, %q", err, pair.Work.Report.StopReason, pair.Probe.StopReason)
	}
}
