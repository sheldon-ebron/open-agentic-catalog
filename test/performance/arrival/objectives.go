package arrival

import "slices"

type Assessment struct {
	Limit         string `json:"measurementLimit,omitempty"`
	Protective    bool   `json:"protectiveStop,omitempty"`
	OneSecond     bool   `json:"oneSecondPass"`
	Combined      bool   `json:"combinedPass"`
	OneSecondMiss bool   `json:"observedOneSecondMiss,omitempty"`
	CombinedMiss  bool   `json:"observedCombinedMiss,omitempty"`
	Scheduled     int    `json:"scheduled"`
	Within250     int    `json:"correctWithin250ms"`
	Within1       int    `json:"correctWithin1s"`
	Within2       int    `json:"correctWithin2s"`
}

// measured accepts a fully observed error as a terminal outcome. Missing or
// incorrectly classified evidence cannot be used to judge either objective.
func measured(r Report, c Config) bool {
	if len(c.Phases) != 1 || r.Config.InFlight != c.InFlight || r.Config.WindowSeconds != c.WindowSeconds || !slices.Equal(r.Config.Phases, c.Phases) {
		return false
	}
	p := c.Phases[0]
	n := c.WindowSeconds * p.Rate
	if len(r.Windows) != p.Seconds/c.WindowSeconds || r.Planned != p.Seconds*p.Rate || r.Scheduled != r.Planned || r.Started != r.Scheduled || r.Missed != 0 || r.Unexecuted != 0 || r.StopReason != "" || r.GeneratorLimited {
		return false
	}
	correct := 0
	for i, w := range r.Windows {
		if w.Target != p.Rate || w.Phase != p.Name || w.OffsetSeconds != i*c.WindowSeconds || w.Seconds != c.WindowSeconds || w.Planned != n || w.Scheduled != n || w.Started != n || w.Unexecuted != 0 || w.MissedBusy+w.MissedLate != 0 || w.SchedulingLag.Samples != n {
			return false
		}
		sum := 0
		for outcome, count := range w.Outcomes {
			switch outcome {
			case Correct, HTTPError, Timeout, Transport:
			default:
				return false
			}
			if count < 0 {
				return false
			}
			sum += count
		}
		count := w.Outcomes[Correct]
		correct += count
		if sum != n || w.CorrectLatency.Samples != count || w.ConnectionWait.Samples < count || w.ConnectionWait.Samples > n || w.Timely250MS.Count < 0 || w.Timely250MS.Count > w.Timely1S.Count || w.Timely1S.Count > w.Timely2S.Count || w.Timely2S.Count > count {
			return false
		}
	}
	return correct == r.Correct && r.CorrectLatency.Samples == correct && r.CompletionsReconcile()
}

func Assess(s Stage, pair StageResult, byPod map[string]int, replicas int) Assessment {
	c, err := s.Config()
	if err != nil {
		return Assessment{Limit: "invalid stage"}
	}
	r, p := pair.Work.Report, pair.Probe
	a := Assessment{Scheduled: r.Scheduled, OneSecond: true, Combined: true}
	for _, w := range r.Windows {
		a.Within250 += w.Timely250MS.Count
		a.Within1 += w.Timely1S.Count
		a.Within2 += w.Timely2S.Count
		a.OneSecond = a.OneSecond && w.Timely1S.Count*100 >= w.Scheduled*99
		a.Combined = a.Combined && w.Timely250MS.Count*100 >= w.Scheduled*95 && w.Timely2S.Count*1000 >= w.Scheduled*999
	}
	probeCfg := Config{WindowSeconds: c.WindowSeconds, InFlight: 1, Phases: []Phase{{Name: "independent-probe", Rate: 1, Seconds: c.Phases[0].Seconds}}}
	// Only a fully issued, reconciled workload can establish a deadline miss.
	// An independent probe or Pod-counter limit can prevent a positive
	// qualification but cannot undo those observed workload latencies.
	workMeasured := measured(r, c)
	a.OneSecondMiss = workMeasured && !a.OneSecond
	a.CombinedMiss = workMeasured && !a.Combined
	switch {
	case r.StopReason == ProtectiveStop:
		a.Protective = true
	case !workMeasured:
		a.Limit = "incomplete workload arrivals or observations"
	case !measured(p, probeCfg):
		a.Limit = "incomplete independent probe arrivals or observations"
	case len(byPod) != replicas || replicas < 2 || replicas > 3:
		a.Limit = "incomplete replica inventory"
	default:
		total := 0
		for _, v := range byPod {
			// In the worst case every successful probe reached this Pod.
			if v <= p.Correct {
				a.Limit = "workload participation unproven on a serving Pod"
			}
			total += v
		}
		if total != r.Correct+p.Correct {
			a.Limit = "Service successes differ from Pod counters"
		}
	}
	if a.Limit != "" || a.Protective {
		a.OneSecond = false
		a.Combined = false
	}
	return a
}
