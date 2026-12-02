//go:build minikube

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/test/performance/arrival"
)

func TestReferenceEndpointsRequireEveryReadyPodExactlyOnce(t *testing.T) {
	endpoint := func(uid string) string {
		return fmt.Sprintf(`{"conditions":{"ready":true,"terminating":false},"targetRef":{"kind":"Pod","uid":%q}}`, uid)
	}
	a, b, c := endpoint("a"), endpoint("b"), endpoint("c")
	pods := []podIdentity{{UID: "a", Ready: true}, {UID: "b", Ready: true}, {UID: "c", Ready: true}}
	for _, tc := range []struct {
		name    string
		members []string
		want    bool
	}{
		{"all", []string{b, c, a}, true}, {"missing", []string{a, b}, false}, {"stale UID", []string{a, b, endpoint("old")}, false},
		{"terminating", []string{a, b, strings.Replace(c, `"terminating":false`, `"terminating":true`, 1)}, false},
		{"duplicate", []string{a, b, b, c}, false}, {"unready", []string{a, b, strings.Replace(c, `"ready":true`, `"ready":false`, 1)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"items":[{"endpoints":[` + strings.Join(tc.members, ",") + `]}]}`)
			if referenceEndpoints(raw, pods) != tc.want {
				t.Fatal("incorrect endpoint membership verdict")
			}
		})
	}
}

func TestReferenceScaleUpPreservesOriginalPods(t *testing.T) {
	original := []podIdentity{{Name: "api-a", UID: "a"}, {Name: "api-b", UID: "b"}}
	scaled := []podIdentity{{Name: "api-c", UID: "c"}, original[1], original[0]}
	if !referencePodsRetained(original, scaled) {
		t.Fatal("third Pod should be admitted")
	}
	scaled[1].UID = "replacement"
	if referencePodsRetained(original, scaled) {
		t.Fatal("a replacement was counted as the original Pod")
	}
}

func TestReferenceCapacityEvidenceRejectsMissingFields(t *testing.T) {
	for _, raw := range []string{"", "/", "/128Mi", "32/", "standard//2Gi"} {
		if referencePairPresent(raw) {
			t.Errorf("accepted incomplete fields %q", raw)
		}
	}
	if !referencePairPresent("standard/2Gi") || !referencePairPresent("32/49141856Ki") {
		t.Fatal("complete capacity evidence rejected")
	}
}

func TestSearchGeneratorQualificationRequiresBothRunsAndCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := func(c arrival.Config) arrival.Trial {
			t.Helper()
			r, err := arrival.NewGroup().Run(t.Context(), c, time.Second, time.Time{}, func(context.Context) arrival.Response {
				d := time.Millisecond
				time.Sleep(d)
				return arrival.Response{Outcome: arrival.Correct, Received: time.Now(), ConnectionWait: &d}
			})
			if err != nil {
				t.Fatal(err)
			}
			return arrival.Trial{Report: r}
		}
		cal := run(arrival.CalibrationSchedule())
		service := run(arrival.ServiceSmokeSchedule())
		probe := run(arrival.ProbeSmokeSchedule())
		q := arrival.Qualification{Probe: &probe.Report, Calibration: cal, Service: &service, CalibrationPeerRequests: cal.Report.Started, Connections: arrival.Connections, APIDeadlineMS: 10000, ClientDeadlineMS: 12000}
		r := searchReferenceReport{Stages: []referenceStage{{APIReplicas: 2, Load: &q}, {APIReplicas: 3, Load: &q}}}
		r.finishGenerator(nil, nil)
		if !r.GeneratorVerified {
			t.Fatal("healthy qualified runs rejected")
		}
		r.finishGenerator(nil, errors.New("owned cleanup failed"))
		if r.GeneratorVerified || r.CleanupPassed {
			t.Fatal("cleanup failure reported success")
		}
		q.CalibrationPeerRequests--
		r.finishGenerator(nil, nil)
		if r.GeneratorVerified {
			t.Fatal("calibration count mismatch reported success")
		}
		q.CalibrationPeerRequests++
		q.Calibration.Report.GeneratorLimited = true
		r.finishGenerator(nil, nil)
		if r.GeneratorVerified {
			t.Fatal("limited generator reported success")
		}
	})
}

func TestSearchPodMetricsKeepCanceledAcquisitionsDistinctFromWaitTime(t *testing.T) {
	const wait = "open_agentic_catalog_postgresql_pool_empty_acquire_seconds_total 0.125"
	const canceled = "open_agentic_catalog_postgresql_pool_acquire_canceled_total "
	prefix := searchCounter + " 42\n" + wait + "\n"
	got, err := readPodSearchMetrics([]byte(prefix + canceled + "3\n"))
	if err != nil || got != (podSearchMetrics{Success: 42, Wait: 0.125, Canceled: 3}) {
		t.Fatalf("unexpected pool counters %+v, error %v", got, err)
	}
	for _, tail := range []string{"", canceled + "0.5", canceled + "0\n" + canceled + "1"} {
		if _, err := readPodSearchMetrics([]byte(prefix + tail)); err == nil {
			t.Fatalf("accepted incomplete or invalid cancellation evidence %q", tail)
		}
	}
}

func TestFixedRateReceiptDistinguishesZeroFromMissingDrain(t *testing.T) {
	const zero = `{"outstandingAtIssuanceEnd":0,"drainSeconds":0}`
	const missing = `{"drainSeconds":null}`
	for _, tc := range []struct {
		work, probe         string
		wantWork, wantProbe int
	}{
		{zero, zero, 0, 0},
		{missing, zero, -1, 0},
		{zero, missing, 0, -1},
	} {
		line := fmt.Sprintf(`{"workload":{"report":%s},"probe":%s}`, tc.work, tc.probe)
		s := steadySession{
			h:     &harness{options: options{searchSettings: searchSettings{QualifyReplicas: 2}}},
			lines: bufio.NewScanner(strings.NewReader(line)),
		}
		var pair arrival.StageResult
		if err := s.readStage(&pair); err != nil {
			t.Fatal(err)
		}
		if pair.Work.Report.OutstandingAtStop != tc.wantWork || pair.Work.Report.DrainSeconds != float64(tc.wantWork) ||
			pair.Probe.OutstandingAtStop != tc.wantProbe || pair.Probe.DrainSeconds != float64(tc.wantProbe) {
			t.Fatalf("drain evidence lost decoding %s", line)
		}
	}
}
