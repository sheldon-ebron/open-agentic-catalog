package arrival

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestArrivalAccountsByScheduledSlotAndWallCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := Config{WindowSeconds: 1, InFlight: 1, Phases: []Phase{{"before", 2, 1}, {"recovery", 1, 2}}}
		calls := 0
		r, err := NewGroup().Run(t.Context(), c, 3*time.Second, time.Time{}, func(context.Context) Response {
			calls++
			if calls == 1 {
				time.Sleep(time.Second + time.Nanosecond)
			} else {
				time.Sleep(250 * time.Millisecond)
			}
			return Response{Outcome: Correct, Received: time.Now()}
		})
		if err != nil {
			t.Fatal(err)
		}
		if r.Complete() || !r.GeneratorLimited || r.Planned != 4 || r.Scheduled != 4 || r.Missed != 2 || r.Started != 2 || r.Correct != 2 || r.Unexecuted != 0 {
			t.Fatalf("incorrect totals: %+v", r)
		}
		a, b, last := r.Windows[0], r.Windows[1], r.Windows[2]
		if a.MissedBusy != 1 || a.CorrectLatency.Samples != 1 || a.Timely1S.Count != 0 || a.Timely2S.Count != 1 || a.Timely2S.Percent != 50 || a.Timely2S.PerSecond != 1 || a.CompletedAfterWindow != 1 || a.WallOutcomes[Correct] != 0 || a.PeakInFlight != 1 || a.MeanInFlight != 1 || a.OutstandingAtEnd != 1 {
			t.Fatalf("incorrect original arrival window: %+v", a)
		}
		if b.WallOutcomes[Correct] != 1 || b.Started != 0 || b.Timely1S.Count != 0 || b.MissedBusy != 1 || b.PeakInFlight != 1 {
			t.Fatalf("incorrect completion window: %+v", b)
		}
		if last.Started != 1 || last.WallOutcomes[Correct] != 1 || last.Timely250MS.Count != 1 || last.MeanInFlight != 0.25 || last.PeakInFlight != 1 {
			t.Fatalf("incorrect recovery window: %+v", last)
		}
	})
}

func TestArrivalUsesInclusiveBodyDeadlineAndWaitsForValidation(t *testing.T) {
	for _, d := range []time.Duration{250 * time.Millisecond, time.Second, time.Second + 1, 2 * time.Second, 2*time.Second + 1} {
		synctest.Test(t, func(t *testing.T) {
			r, err := NewGroup().Run(t.Context(), Config{WindowSeconds: 1, InFlight: 1, Phases: []Phase{{"read", 1, 1}}}, 4*time.Second, time.Time{}, func(ctx context.Context) Response {
				time.Sleep(d)
				received := time.Now()
				time.Sleep(10 * time.Millisecond)
				return Response{Outcome: Correct, Received: received}
			})
			if err != nil || !r.Complete() {
				t.Fatalf("%v: %v %+v", d, err, r)
			}
			w := r.Windows[0]
			if (w.Timely250MS.Count == 1) != (d <= 250*time.Millisecond) || (w.Timely1S.Count == 1) != (d <= time.Second) || (w.Timely2S.Count == 1) != (d <= 2*time.Second) || w.CorrectLatency.P99MS != float64(d)/float64(time.Millisecond) {
				t.Fatalf("%v: %+v", d, w)
			}
			if (r.DrainOutcomes[Correct] == 1) != (d >= time.Second) {
				t.Fatalf("wrong wall-clock drain: %+v", r)
			}
			r.DrainOutcomes = nil
			if r.Complete() != (d < time.Second) {
				t.Fatalf("wrong qualification with the drain record omitted for %v", d)
			}
		})
	}
}

func TestArrivalRequestTimeExcludesSchedulingDelay(t *testing.T) {
	origin := time.Unix(1000, 0)
	start := origin.Add(75 * time.Millisecond)
	received := start.Add(100 * time.Millisecond)
	c := Config{WindowSeconds: 1, InFlight: 1, Phases: []Phase{{"read", 1, 1}}, ReportRequestDuration: true}
	slots := []slot{{due: origin, start: start, lag: start.Sub(origin),
		response: Response{Outcome: Correct, Received: received}, checked: received}}
	r, err := summarize(c, origin, slots, origin.Add(time.Second), origin.Add(time.Second), "")
	if err != nil {
		t.Fatal(err)
	}
	window := r.Windows[0]
	if window.SchedulingLag.MaxMS != 75 || window.RequestDuration.MaxMS != 100 ||
		window.CorrectLatency.MaxMS != 175 || r.RequestDuration.Samples != 1 || r.RequestDuration.MaxMS != 100 {
		t.Fatalf("timing dimensions were conflated: %+v", window)
	}
}

func TestInvalidBodyAndCancellationPreserveUnissuedSlots(t *testing.T) {
	for _, cancelRun := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			want := Incorrect
			if cancelRun {
				time.AfterFunc(100*time.Millisecond, cancel)
				want = Canceled
			}
			r, err := NewGroup().Run(ctx, Config{WindowSeconds: 1, InFlight: 2, Phases: []Phase{{"fixed", 2, 2}}}, time.Second, time.Time{}, func(req context.Context) Response {
				if cancelRun {
					<-req.Done()
				}
				return Response{Outcome: want, Received: time.Now()}
			})
			if err != nil || r.Complete() || r.StopReason != want || r.Scheduled != 1 || r.Unexecuted != 3 || r.Missed != 0 || r.Windows[0].Outcomes[want] != 1 || r.Windows[0].Timely1S.Count != 0 {
				t.Fatalf("%v: %+v %v", want, r, err)
			}
		})
	}
}

func TestIncorrectPeerStopsBothSchedulesAndDrainsActiveRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		group := NewGroup()
		c := Config{WindowSeconds: 1, InFlight: 1, Phases: []Phase{{"search", 2, 1}}}
		origin := time.Now().Add(time.Second)
		type result struct {
			report Report
			err    error
		}
		delayed := make(chan result, 1)
		go func() {
			report, err := group.Run(t.Context(), c, time.Second, origin, func(ctx context.Context) Response {
				select {
				case <-ctx.Done():
					return Response{Outcome: Canceled, Received: time.Now()}
				case <-time.After(300 * time.Millisecond):
					return Response{Outcome: Correct, Received: time.Now()}
				}
			})
			delayed <- result{report, err}
		}()
		report, err := group.Run(t.Context(), c, time.Second, origin, func(context.Context) Response {
			time.Sleep(50 * time.Millisecond)
			return Response{Outcome: Incorrect, Received: time.Now()}
		})
		other := <-delayed
		if err != nil || other.err != nil {
			t.Fatalf("run errors: %v, %v", err, other.err)
		}
		for _, r := range []Report{report, other.report} {
			if r.StopReason != Incorrect || r.Unexecuted != 1 || r.Scheduled != 1 || r.Started != 1 {
				t.Fatalf("incorrect stop accounting: %+v", r)
			}
		}
		if report.Windows[0].Outcomes[Incorrect] != 1 || other.report.OutstandingAtStop != 1 || other.report.AfterIssuance[Correct] != 1 || other.report.Windows[0].Timely1S.Count != 1 {
			t.Fatalf("incorrect drain: bad=%+v, outstanding=%+v", report, other.report)
		}
	})
}

func TestScheduleBoundsAndIncompleteReceipts(t *testing.T) {
	for _, c := range []Config{
		{WindowSeconds: 1, InFlight: 1, Phases: []Phase{{"over-rate", 161, 1}}},
		{WindowSeconds: 1, InFlight: 129, Phases: []Phase{{"over-clients", 1, 1}}},
		{WindowSeconds: 10, InFlight: 1, Phases: []Phase{{"partial window", 1, 11}}},
		{WindowSeconds: 1, InFlight: 1, Phases: []Phase{{"over-slots", 160, 1251}}},
		{WindowSeconds: 1, InFlight: 1, Phases: []Phase{{"a", 1, 2700}, {"b", 1, 1}}},
	} {
		if c.validate() == nil {
			t.Errorf("accepted %+v", c)
		}
	}
	r := Report{Config: CalibrationSchedule(), Planned: 800, Scheduled: 800, Started: 800, Correct: 800}
	if r.Complete() || (Qualification{Calibration: Trial{Report: r}}).Calibrated() {
		t.Fatal("totals without windows passed")
	}
}

func TestLateSchedulerDiscardsExpiredSlots(t *testing.T) {
	origin := time.Unix(0, 0)
	now := origin.Add(750 * time.Millisecond)
	slots := make([]slot, 4)
	for i := range slots {
		s := &slots[i]
		s.due = origin.Add(time.Duration(i) * 250 * time.Millisecond)
		ok := s.onTime(now, s.due.Add(250*time.Millisecond))
		if ok != (i == 3) {
			t.Fatalf("slot %d incorrectly admitted or missed", i)
		}
		if ok {
			s.start = now
			s.checked = now
			s.response = Response{Received: now, Outcome: Correct}
		}
	}
	end := origin.Add(time.Second)
	report, err := summarize(Config{WindowSeconds: 1, InFlight: 1, Phases: []Phase{{"late", 4, 1}}}, origin, slots, end, end, "")
	if err != nil || report.Complete() || report.Missed != 3 || report.Windows[0].MissedLate != 3 || report.Windows[0].Timely1S.Percent != 25 || report.Windows[0].SchedulingLag.MaxMS != 750 {
		t.Fatalf("late report %+v, %v", report, err)
	}
}

func TestCalibrationRequiresTimelyResponsesAndConnectionEvidenceInEveryWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := func(c Config) Trial {
			t.Helper()
			report, err := NewGroup().Run(t.Context(), c, time.Second, time.Time{}, func(context.Context) Response {
				wait := time.Millisecond
				time.Sleep(wait)
				return Response{Outcome: Correct, Received: time.Now(), ConnectionWait: &wait}
			})
			if err != nil {
				t.Fatal(err)
			}
			return Trial{Report: report}
		}
		calibration := run(CalibrationSchedule())
		service := run(ServiceSmokeSchedule())
		probe := run(ProbeSmokeSchedule())
		q := Qualification{Calibration: calibration, CalibrationPeerRequests: 800, Connections: Connections, APIDeadlineMS: 10000, ClientDeadlineMS: 12000, Service: &service, Probe: &probe.Report}
		w := &q.Calibration.Report.Windows[2]
		w.Timely250MS.Count--
		if !q.Passed() {
			t.Fatal("159/160 timely responses meets the per-window budget")
		}
		w.Timely250MS.Count--
		if q.Passed() {
			t.Fatal("accepted a failing second hidden by the five-second average")
		}
		w.Timely250MS.Count++
		w.ConnectionWait.Samples--
		if q.Passed() {
			t.Fatal("missing connection evidence counted as a qualified calibration")
		}
		w.ConnectionWait.Samples++
		// Calibration completed every request. An extra reported error during
		// drain contradicts both the peer count and the arrival outcomes.
		q.Calibration.Report.DrainOutcomes[HTTPError] = 1
		if q.Passed() {
			t.Fatal("extra terminal error during drain qualified the generator")
		}
		delete(q.Calibration.Report.DrainOutcomes, HTTPError)
		q.Probe = &service.Report
		if q.Passed() {
			t.Fatal("accepted a duplicate workload report as the independent probe")
		}
	})
}
