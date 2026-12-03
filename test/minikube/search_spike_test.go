//go:build minikube

package main

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/test/performance/arrival"
)

func TestSpikeRecoveryRequiresObservedWorkAndReadyEndpoints(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		origin := time.Now().Add(time.Second)
		read := func(context.Context) arrival.Response {
			time.Sleep(35 * time.Millisecond)
			return arrival.Response{Outcome: arrival.Correct, Received: time.Now()}
		}
		r, err := arrival.RunSpike(t.Context(), 2*time.Second, origin, read, read)
		if err != nil {
			t.Fatal(err)
		}
		trial := spikeTrial{Client: r}
		for second := -1; second <= 184; second += 5 {
			at := origin.Add(time.Duration(second) * time.Second)
			count := 0
			if second >= 182 {
				count = (r.Work.Report.Correct + r.Probe.Correct) / 2
			}
			m := podSearchMetrics{Success: count, Wait: float64(second+1) * 0.001}
			trial.Samples = append(trial.Samples, spikeSample{From: at, At: at.Add(time.Millisecond), Ready: 2, Pods: map[string]podSearchMetrics{"api-a": m, "api-b": m}})
		}
		if err := trial.assess(2); err != nil {
			t.Fatal(err)
		}
		if trial.Primary == nil || trial.Primary.First != 0 || trial.Primary.End != 30 || trial.Primary.Confirmed != 32.001 || trial.Combined == nil || trial.Pool["recovery"].Wait <= 0 {
			t.Fatalf("incorrect healthy verdict: %+v", trial.Primary)
		}

		// Keep the total completions unchanged while contradicting the arrivals.
		wall := trial.Client.Work.Report.Windows[arrival.SpikeBaseSeconds].WallOutcomes
		wall[arrival.Correct]--
		wall[arrival.Timeout] = 1
		if err := trial.assess(2); err == nil || err.Error() != "spike totals differ from windows" {
			t.Fatalf("expected rejection for contradictory peak completions, got %v", err)
		}
		wall[arrival.Correct]++
		delete(wall, arrival.Timeout)

		// Both Pods remain ready and their success and wait counters agree.
		// A single Pod's pool acquisition counter resetting still invalidates the run.
		pod := trial.Samples[1].Pods["api-b"]
		pod.Canceled = 1
		trial.Samples[1].Pods["api-b"] = pod
		if err := trial.assess(2); err == nil || err.Error() != "spike replica changed or its counter reset" {
			t.Fatalf("expected rejection for a Pod counter reset, got %v", err)
		}
		pod.Canceled = 0
		trial.Samples[1].Pods["api-b"] = pod

		trial.Client.Phases[1].LastTerminalMS = 103000
		if point := trial.recovery(62, false); point == nil || point.Confirmed != 42.001 {
			t.Fatalf("ignored outstanding peak work: %+v", point)
		}
		trial.Client.Probe.Windows[103].Outcomes[arrival.Correct] = 0
		if point := trial.recovery(62, false); point == nil || point.Confirmed != 47.001 {
			t.Fatalf("ignored unsuccessful independent read: %+v", point)
		}
		trial.Client.Work.Report.Windows[62].Timely1S.Count = 4
		if point := trial.recovery(62, false); point == nil || point.First != 10 {
			t.Fatalf("qualified first failed window: %+v", point)
		}
		trial.Client.Probe.Windows[103].Outcomes[arrival.Correct] = 1
		trial.Client.Work.Report.Windows[62].Timely1S.Count = 5
		trial.Client.Phases[1].LastTerminalMS = slices.Max(trial.Client.WorkTerminal[32:62])
		for i := range trial.Samples {
			second := int(trial.Samples[i].From.Sub(origin) / time.Second)
			if second >= 62 && second < 104 {
				trial.Samples[i].Ready = 1
			}
		}
		if err := trial.assess(2); err != nil || trial.Primary == nil || trial.Primary.Confirmed != 42.001 {
			t.Fatalf("temporary loss of readiness did not delay recovery: %+v %v", trial.Primary, err)
		}
		for i := range trial.Samples {
			trial.Samples[i].Ready = 1
		}
		if err := trial.assess(2); err == nil {
			t.Fatal("qualified missing endpoint")
		}
	})
}

func TestSpikePoolWaitUsesOnlyScrapesInsideThePhase(t *testing.T) {
	origin := time.Unix(1000, 0)
	sample := func(from, at int, waitA, waitB float64) spikeSample {
		return spikeSample{
			From: origin.Add(time.Duration(from) * time.Second), At: origin.Add(time.Duration(at) * time.Second),
			Pods: map[string]podSearchMetrics{"api-a": {Wait: waitA}, "api-b": {Wait: waitB}},
		}
	}
	trial := spikeTrial{Client: arrival.SpikeResult{Origin: origin}, Samples: []spikeSample{
		sample(31, 33, 1, 2), sample(36, 37, 10, 20),
		sample(41, 43, 10.25, 21.5), sample(61, 63, 18, 30),
	}}
	got, err := trial.poolInterval(32, 62)
	if err != nil || got != (poolInterval{Seconds: 6, Wait: 1.75}) {
		t.Fatalf("expected 1.75 seconds of pool wait over 6 observed seconds, got %+v, %v", got, err)
	}
	if _, err := trial.poolInterval(32, 42); err == nil {
		t.Fatal("a single complete scrape supplied a wait delta")
	}
}
