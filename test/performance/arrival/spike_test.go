package arrival

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// Use the actual scheduler and monotonic clock. No wall-time sleeps, sockets,
// or external processes are required.
func TestSpikeContinuesIssuingWhilePeakResponsesDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		origin := time.Now().Add(time.Second)
		read := func(context.Context) Response {
			elapsed := time.Since(origin)
			delay := 20 * time.Millisecond
			if elapsed >= 61*time.Second && elapsed < 62*time.Second {
				delay = 3 * time.Second
			}
			time.Sleep(delay)
			return Response{Outcome: Correct, Received: time.Now()}
		}
		probe := func(context.Context) Response { return Response{Outcome: Correct, Received: time.Now()} }
		r, err := RunSpike(t.Context(), 5*time.Second, origin, read, probe)
		if err != nil {
			t.Fatal(err)
		}
		w := r.Work.Report
		if !w.Complete() || r.Protective || !r.Probe.Complete() || w.Planned != 1360 || r.Probe.Planned != 182 {
			t.Fatalf("incorrect spike totals: work=%d probe=%d", w.Correct, r.Probe.Correct)
		}
		slow := w.Windows[61]
		if slow.Timely1S.Count != 0 || w.Windows[62].Started != 5 || w.Windows[64].WallOutcomes[Correct] <= 5 || w.Windows[61].OutstandingAtEnd != 20 {
			t.Fatalf("phase boundary discarded outstanding work: %+v", slow)
		}
		if r.Phases[1].FirstMissMS == nil || *r.Phases[1].FirstMissMS != 30000 || r.Phases[1].LastTerminalMS != 64950 || r.Phases[1].Latency.Samples != 600 {
			t.Fatalf("incorrect phase metrics: %+v", r.Phases[1])
		}
		// The last on-time peak completion is at 60.970 s. The remaining
		// peak requests finish during recovery, after the 62 s rate change.
		if r.Phases[1].LongestGapMS != 1030 || r.Phases[2].LongestGapMS != 200 {
			t.Fatalf("wrong wall-clock completion gaps: peak=%v ms recovery=%v ms", r.Phases[1].LongestGapMS, r.Phases[2].LongestGapMS)
		}
		if len(r.WorkTerminal) != 182 || r.WorkTerminal[61] != 64950 || r.ProbeTerminal[61] != 61000 {
			t.Fatal("missing terminal attribution")
		}
	})
}

func TestSpikeSafetyDropsDemandAndKeepsTheSameProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		origin := time.Now().Add(time.Second)
		read := func(context.Context) Response {
			d := time.Since(origin)
			if d >= 32*time.Second && d < 54*time.Second {
				time.Sleep(3 * time.Second)
			}
			return Response{Outcome: Correct, Received: time.Now()}
		}
		r, err := RunSpike(t.Context(), 5*time.Second, origin, read, func(context.Context) Response { return Response{Outcome: Correct, Received: time.Now()} })
		if err != nil {
			t.Fatal(err)
		}
		w := r.Work.Report
		if !r.Protective || !w.Complete() || w.Config.Phases[1].Seconds != 22 || len(w.Windows) != 174 || w.Windows[54].Target != 5 || !r.Probe.Complete() || len(r.Probe.Windows) != 174 || r.Phases[1].LastTerminalMS <= 54000 {
			t.Fatalf("wrong protective transition: %+v, probe windows %d", w.Config, len(r.Probe.Windows))
		}
	})
}

func TestUnhealthyBaselineNeverOffersPeakDemand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		origin := time.Now().Add(time.Second)
		read := func(context.Context) Response {
			time.Sleep(1100 * time.Millisecond)
			return Response{Outcome: Correct, Received: time.Now()}
		}
		r, err := RunSpike(t.Context(), 2*time.Second, origin, read, read)
		if err != nil || r.Work.Report.Started != 160 || r.Work.Report.StopReason != "unqualifiedPreSpikeBaseline" || r.Work.Report.Windows[32].Started != 0 || r.Probe.StopReason != "unqualifiedPreSpikeBaseline" {
			t.Fatalf("baseline admitted spike: %d %q %v", r.Work.Report.Started, r.Work.Report.StopReason, err)
		}
	})
}
