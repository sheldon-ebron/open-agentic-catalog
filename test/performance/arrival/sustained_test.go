package arrival

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestOverloadStopsArrivalsAfterTwoVerifiedWindows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, err := NewGroup().RunSustained(t.Context(), Stage{"confirm", 10}, 12*time.Second, time.Time{}, func(context.Context) Response {
			time.Sleep(2500 * time.Millisecond)
			return Response{Outcome: Correct, Received: time.Now()}
		})
		if err != nil || r.StopReason != ProtectiveStop || r.Planned != 3000 || r.Started != 220 || r.Correct != 220 || r.Unexecuted != 2780 || r.Missed != 0 || r.CorrectLatency.P95MS != 2500 {
			t.Fatalf("protective stop failed: %+v %v", r, err)
		}
	})
	g := loadGuard{windows: make([]guardWindow, 4), rate: 10}
	for i, starts := range []int64{100, 99, 100, 100} {
		g.windows[i].starts.Store(starts)
		g.windows[i].delivered.Store(1)
	}
	if g.check(32*time.Second) || !g.check(42*time.Second) {
		t.Fatal("unissued window counted as observed overload")
	}
}

func TestSteadyBudget(t *testing.T) {
	var b Budget
	for _, stage := range []Stage{{"sweep", 161}, {"warmup", 5}, {"other", 1}} {
		if b.Reserve(stage) == nil {
			t.Fatalf("accepted %+v", stage)
		}
	}
	for range 4 {
		if b.Reserve(Stage{"confirm", 160}) != nil {
			t.Fatal("refused bounded trial")
		}
	}
	before := b
	if b.Reserve(Stage{"confirm", 160}) == nil || b != before {
		t.Fatal("excess arrivals admitted")
	}
	b = Budget{Seconds: 2580}
	if b.Reserve(Stage{"midpoint", 5}) != nil || b.Reserve(Stage{"repeat", 5}) == nil {
		t.Fatal("duration budget lost")
	}
}

func TestSpikeVisitReservesBothRateChangesAndAFullRecovery(t *testing.T) {
	var b Budget
	if b.Reserve(Stage{"spike", SpikePeakRPS - 1}) == nil || b != (Budget{}) {
		t.Fatal("unexpected peak admitted")
	}
	if err := b.Reserve(Stage{"spike", SpikePeakRPS}); err != nil || b != (Budget{Requests: 1360, Seconds: 182}) {
		t.Fatalf("invalid spike reservation: %+v %v", b, err)
	}
	b = Budget{Requests: 198900, Seconds: 2000}
	before := b
	if b.Reserve(Stage{"spike", SpikePeakRPS}) == nil || b != before {
		t.Fatal("spike appended to an existing visit")
	}
}

func TestSustainedObjectivesUseEveryWindowAndExcludeProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stage := Stage{"confirm", 20}
		cfg, _ := stage.Config()
		run := func(c Config) Report {
			r, err := NewGroup().Run(t.Context(), c, time.Second, time.Time{}, func(context.Context) Response {
				var wait time.Duration
				return Response{Outcome: Correct, Received: time.Now(), ConnectionWait: &wait}
			})
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		pair := StageResult{Work: Trial{Report: run(cfg)}, Probe: run(Config{Phases: []Phase{{"independent-probe", 1, 300}}, WindowSeconds: 60, InFlight: 1})}
		pods := map[string]int{"a": 3000, "b": 3300}
		w := &pair.Work.Report.Windows[2]
		w.Timely250MS.Count = 1140
		w.Timely1S.Count = 1188
		w.Timely2S.Count = 1199
		a := Assess(stage, pair, pods, 2)
		if !a.OneSecond || !a.Combined || a.Scheduled != 6000 || a.Within1 != 5988 {
			t.Fatalf("boundary: %+v", a)
		}
		w.Timely1S.Count--
		if a = Assess(stage, pair, pods, 2); a.OneSecond || !a.Combined {
			t.Fatalf("one-second window masked: %+v", a)
		}
		w.Timely2S.Count--
		if Assess(stage, pair, pods, 2).Combined {
			t.Fatal("tail miss masked")
		}
		w.Timely1S.Count++
		w.Timely2S.Count++
		w.Timely250MS.Count--
		if a = Assess(stage, pair, pods, 2); !a.OneSecond || a.Combined {
			t.Fatalf("fast target masked: %+v", a)
		}
		if a = Assess(stage, pair, map[string]int{"a": 300, "b": 6000}, 2); a.Limit == "" || a.OneSecond {
			t.Fatal("probe-only traffic qualified a Pod")
		}
		if Assess(stage, pair, map[string]int{"a": 3000, "b": 3301}, 2).Limit == "" {
			t.Fatal("counter disagreement accepted")
		}
		pair.Probe.Windows = nil
		a = Assess(stage, pair, pods, 2)
		if a.Limit == "" || a.OneSecond || a.Combined || a.OneSecondMiss || !a.CombinedMiss {
			t.Fatalf("missing probe erased a measured miss or qualified a pass: %+v", a)
		}
		// If the workload itself was never fully issued, neither deadline miss
		// can be attributed to the requested rate.
		pair.Work.Report.GeneratorLimited = true
		a = Assess(stage, pair, pods, 2)
		if a.Limit == "" || a.OneSecondMiss || a.CombinedMiss {
			t.Fatalf("incomplete workload counted as a measured miss: %+v", a)
		}
	})
}

func TestSustainedReportKeepsServiceRefusalsAndRejectsBrokenEvidence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stage := Stage{"sweep", 10}
		cfg, _ := stage.Config()
		run := func(c Config, refusal bool) Report {
			attempts := 0
			r, err := NewGroup().Run(t.Context(), c, time.Second, time.Time{}, func(context.Context) Response {
				attempts++
				outcome := Correct
				if refusal && attempts%10 == 0 {
					outcome = HTTPError
				}
				var wait time.Duration
				return Response{Outcome: outcome, Received: time.Now(), ConnectionWait: &wait}
			})
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		pair := StageResult{Work: Trial{Report: run(cfg, true)}, Probe: run(Config{Phases: []Phase{{"independent-probe", 1, 120}}, InFlight: 1, WindowSeconds: 10}, false)}
		pods := map[string]int{"a": 600, "b": 600}
		a := Assess(stage, pair, pods, 2)
		if a.Limit != "" || a.Scheduled != 1200 || a.Within1 != 1080 || a.OneSecond || a.Combined {
			t.Fatalf("misclassified fully issued refusals: %+v", a)
		}
		for _, tc := range []struct {
			name   string
			change func(*Window)
		}{
			{"missing arrival window", func(w *Window) { w.OffsetSeconds++ }},
			{"missing connection timestamps", func(w *Window) { w.ConnectionWait.Samples = 0 }},
			{"contradictory deadline counts", func(w *Window) { w.Timely250MS.Count = 100 }},
			{"lost terminal responses", func(w *Window) { w.Outcomes = map[string]int{Correct: 90} }},
			{"invalid negative counts", func(w *Window) { w.Outcomes = map[string]int{Correct: 101, HTTPError: -1} }},
			{"unrecognized outcome", func(w *Window) { w.Outcomes = map[string]int{Correct: 90, "unknown": 10} }},
			{"refusals reported as successful completions", func(w *Window) { w.WallOutcomes = map[string]int{Correct: 100} }},
		} {
			r := pair
			r.Work.Report.Windows = slices.Clone(pair.Work.Report.Windows)
			tc.change(&r.Work.Report.Windows[0])
			got := Assess(stage, r, pods, 2)
			if got.Limit == "" || got.OneSecond || got.Combined || got.OneSecondMiss || got.CombinedMiss {
				t.Errorf("%s produced capacity evidence: %+v", tc.name, got)
			}
		}
		// Each arrival window has 90 correct reads and ten refusals. Moving
		// completions later is valid, including across a window boundary.
		for _, tc := range []struct {
			name        string
			first, next map[string]int
			valid       bool
		}{
			{"delayed refusals", map[string]int{Correct: 90}, map[string]int{Correct: 90, HTTPError: 20}, true},
			{"negative count", map[string]int{Correct: 90, HTTPError: -1}, map[string]int{Correct: 90, HTTPError: 21}, false},
			{"premature refusal", map[string]int{Correct: 89, HTTPError: 11}, map[string]int{Correct: 91, HTTPError: 9}, false},
		} {
			r := pair
			r.Work.Report.Windows = slices.Clone(pair.Work.Report.Windows)
			r.Work.Report.Windows[0].WallOutcomes = tc.first
			r.Work.Report.Windows[1].WallOutcomes = tc.next
			got := Assess(stage, r, pods, 2)
			if tc.valid {
				if got != a {
					t.Errorf("%s changed the assessment: %+v", tc.name, got)
				}
			} else if got.Limit == "" || got.OneSecond || got.Combined || got.OneSecondMiss || got.CombinedMiss {
				t.Errorf("%s produced capacity evidence: %+v", tc.name, got)
			}
		}
		if Assess(stage, pair, map[string]int{"only-one": 1200}, 2).Limit == "" {
			t.Fatal("lost replica inventory qualified")
		}
		pair.Work.Report.StopReason = ProtectiveStop
		if a = Assess(stage, pair, pods, 2); !a.Protective || a.OneSecond || a.Combined {
			t.Fatal("protective stop qualified a rate")
		}
	})
}

func TestQualificationNeedsCleanResponsesEveryMinuteAndThroughDrain(t *testing.T) {
	stage := Stage{"confirm", 51}
	var budget Budget
	if budget.Reserve(Stage{"hold", 51}) == nil || budget.Reserve(Stage{"warmup", 10}) != nil || budget.Reserve(Stage{"hold", 50}) == nil || budget.Reserve(Stage{"hold", 51}) != nil || budget != (Budget{92100, 1830}) {
		t.Fatal("invalid hold reservation")
	}
	synctest.Test(t, func(t *testing.T) {
		run := func(cfg Config, refuse bool) Report {
			calls := 0
			got, err := NewGroup().Run(t.Context(), cfg, time.Second, time.Time{}, func(context.Context) Response {
				calls++
				if calls == cfg.Phases[0].Seconds*cfg.Phases[0].Rate {
					// The last workload response crosses the end of the schedule.
					time.Sleep(50 * time.Millisecond)
				}
				var wait time.Duration
				out := Response{Outcome: Correct, Received: time.Now(), ConnectionWait: &wait}
				if refuse && calls == 10 {
					out.Outcome = HTTPError
					out.StatusCode = "503"
				}
				return out
			})
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		cfg, _ := stage.Config()
		probe := Config{Phases: []Phase{{"independent-probe", 1, 300}}, WindowSeconds: 60, InFlight: 1}
		pair := StageResult{Work: Trial{Report: run(cfg, false)}, Probe: run(probe, false)}
		pods := map[string]int{"a": 7800, "b": 7800}
		if err := QualifyDelivered(stage, pair, pods, 2); err != nil {
			t.Fatal(err)
		}
		incomplete := pair
		incomplete.Work.Report.Started--
		incomplete.Work.Report.Missed++
		if err := QualifyDelivered(stage, incomplete, pods, 2); err == nil || err.Error() != "incomplete workload arrivals or observations (workload starts 15299/15300, probe starts 300/300)" {
			t.Fatalf("missed workload start diagnostic: %v", err)
		}
		if QualifyDelivered(Stage{"confirm", 50}, pair, pods, 2) == nil || QualifyDelivered(stage, pair, pods, 3) == nil {
			t.Fatal("qualified different rate or topology")
		}
		for _, failedProbe := range []bool{false, true} {
			bad := pair
			if failedProbe {
				bad.Probe = run(probe, true)
			} else {
				bad.Work.Report = run(cfg, true)
			}
			byPod := map[string]int{"a": 7799, "b": 7800}
			if !Assess(stage, bad, byPod, 2).Combined || QualifyDelivered(stage, bad, byPod, 2) == nil {
				t.Fatalf("503 on probe=%t was misclassified", failedProbe)
			}
		}
		r := &pair.Work.Report
		actualDrain := r.DrainSeconds
		if actualDrain <= 0 || r.OutstandingAtStop != 1 || r.AfterIssuance[Correct] != 1 || r.DrainOutcomes[Correct] != 1 {
			t.Fatal("the last workload read must be received and validated during drain")
		}
		for _, tc := range []struct {
			name    string
			probe   bool
			pending int
			drain   map[string]int
			seconds float64
		}{
			{"workload timeout during a clean drain", false, 1, map[string]int{Correct: 1, Timeout: 1}, actualDrain},
			{"probe timeout during a clean drain", true, 0, map[string]int{Timeout: 1}, actualDrain},
			{"more pending than in-flight limit", false, Connections + 1, map[string]int{Correct: Connections + 1}, actualDrain},
			{"completion after a zero-duration drain", false, 1, map[string]int{Correct: 1}, 0},
			{"missing pending count", false, -1, map[string]int{}, actualDrain},
		} {
			bad := pair
			stream := &bad.Work.Report
			if tc.probe {
				stream = &bad.Probe
			}
			stream.OutstandingAtStop, stream.AfterIssuance, stream.DrainSeconds = tc.pending, tc.drain, tc.seconds
			if QualifyDelivered(stage, bad, pods, 2) == nil {
				t.Errorf("%s qualified", tc.name)
			}
		}
		r.DrainSeconds = 6
		if err := QualifyDelivered(stage, pair, pods, 2); err != nil {
			t.Fatal(err)
		}
		r.DrainSeconds += 0.000001
		if QualifyDelivered(stage, pair, pods, 2) == nil {
			t.Fatal("rounded up throughput")
		}
		r.DrainSeconds = actualDrain
		r.Windows[0].WallOutcomes[Correct] -= 61
		r.Windows[1].WallOutcomes[Correct] += 61
		if !r.CompletionsReconcile() || QualifyDelivered(stage, pair, pods, 2) == nil {
			t.Fatal("averaged away a slow minute")
		}
		r.Windows[0].WallOutcomes[Correct] += 61
		r.Windows[1].WallOutcomes[Correct] -= 61
		r.DrainOutcomes = nil
		if QualifyDelivered(stage, pair, pods, 2) == nil {
			t.Fatal("missing drain evidence")
		}
	})
}
