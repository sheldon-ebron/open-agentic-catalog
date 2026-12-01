//go:build minikube

package main

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/test/performance/arrival"
)

func TestSpikeRecoveryUsesTheNewestCompletedProbe(t *testing.T) {
	for _, tc := range []struct {
		name         string
		failedSecond int
		want         time.Duration
	}{
		{"new failure supersedes prior success", 94, 37501 * time.Millisecond},
		{"new success supersedes prior failure", 93, 32501 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				origin := time.Now().Add(time.Second)
				read := func(context.Context) arrival.Response {
					return arrival.Response{Outcome: arrival.Correct, Received: time.Now()}
				}
				probe := func(ctx context.Context) arrival.Response {
					second := int(time.Since(origin) / time.Second)
					time.Sleep(35 * time.Millisecond)
					res := read(ctx)
					if second == tc.failedSecond {
						res.Outcome = arrival.HTTPError
						res.StatusCode = "503"
					}
					return res
				}
				r, err := arrival.RunSpike(t.Context(), 2*time.Second, origin, read, probe)
				if err != nil {
					t.Fatal(err)
				}
				trial := spikeTrial{Client: r}
				for _, second := range []int{94, 99} {
					from := origin.Add(time.Duration(second)*time.Second + 500*time.Millisecond)
					trial.Samples = append(trial.Samples, spikeSample{From: from, At: from.Add(time.Millisecond), Ready: 2, Pods: map[string]podSearchMetrics{"a": {}, "b": {}}})
				}
				if got := trial.recovery(62, false); got == nil || got.Confirmed != tc.want.Seconds() {
					t.Fatalf("expected confirmation at %v after drop, got %+v", tc.want, got)
				}
			})
		})
	}
}

func TestSpikeRecoverySampleCrossingAFailedWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		origin := time.Now().Add(time.Second)
		probe := func(context.Context) arrival.Response {
			return arrival.Response{Outcome: arrival.Correct, Received: time.Now()}
		}
		read := func(ctx context.Context) arrival.Response {
			if time.Since(origin) == 92*time.Second {
				time.Sleep(1500 * time.Millisecond)
			}
			return probe(ctx)
		}
		r, err := arrival.RunSpike(t.Context(), 2*time.Second, origin, read, probe)
		if err != nil {
			t.Fatal(err)
		}
		from := origin.Add(101800 * time.Millisecond)
		trial := spikeTrial{Client: r, Samples: []spikeSample{
			{From: from, At: from.Add(600 * time.Millisecond), Ready: 2, Pods: map[string]podSearchMetrics{"a": {}, "b": {}}},
			{From: origin.Add(133 * time.Second), At: origin.Add(133*time.Second + time.Millisecond), Ready: 2, Pods: map[string]podSearchMetrics{"a": {}, "b": {}}},
		}}
		for _, combined := range []bool{false, true} {
			got := trial.recovery(62, combined)
			if combined {
				// One of fifty took 1.5 s. 49/50 met 250 ms and all met 2 s.
				if got == nil || got.Confirmed != (40400*time.Millisecond).Seconds() {
					t.Fatalf("lost passing combined objective at boundary: %+v", got)
				}
			} else if got == nil || got.First != 40 || got.Confirmed != (71001*time.Millisecond).Seconds() {
				t.Fatalf("credited sampled readiness over a failed primary window: %+v", got)
			}
		}
	})
}
