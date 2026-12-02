package arrival

import (
	"errors"
	"math"
)

const QualificationRate = 51

// QualifyDelivered applies the fixed 50 completed/s objective to one stage.
// Arrival windows own latency; wall-clock windows own delivered throughput.
func QualifyDelivered(s Stage, pair StageResult, pods map[string]int, replicas int) error {
	if s.Rate != QualificationRate || (s.Kind != "confirm" && s.Kind != "hold") {
		return errors.New("qualification requires the exact confirmation or hold schedule")
	}
	a := Assess(s, pair, pods, replicas)
	if !a.OneSecond || !a.Combined {
		return errors.New("qualification lost latency, probe or serving-replica evidence")
	}
	cfg, _ := s.Config()
	seconds := float64(cfg.Phases[0].Seconds)
	for _, r := range []Report{pair.Work.Report, pair.Probe} {
		if r.Correct != r.Planned || !cleanQualificationDrain(r) {
			return errors.New("qualification requires a correct receipt for every arrival and complete drain evidence")
		}
		elapsed := r.IssuanceSeconds + r.DrainSeconds
		if r.IssuanceSeconds < seconds || r.DrainSeconds < 0 || math.IsNaN(elapsed) || math.IsInf(elapsed, 0) {
			return errors.New("invalid qualification duration")
		}
		for _, w := range r.Windows {
			if len(w.HTTP) != 0 {
				return errors.New("unexpected HTTP error in qualification")
			}
		}
	}
	r := pair.Work.Report
	for _, w := range r.Windows {
		if w.WallOutcomes[Correct] < 3000 {
			return errors.New("fewer than 3000 correct workload reads received in a full minute")
		}
	}
	if float64(r.Correct) < 50*(r.IssuanceSeconds+r.DrainSeconds) {
		return errors.New("fewer than 50 correct workload reads per elapsed second including drain")
	}
	return nil
}

// Wall completions use the nominal schedule end. AfterIssuance counts responses
// checked after the scheduler actually stopped, which can be later.
func cleanQualificationDrain(r Report) bool {
	if r.AfterIssuance == nil || r.DrainOutcomes == nil {
		return false
	}
	for outcome := range r.AfterIssuance {
		if outcome != Correct {
			return false
		}
	}
	pending := r.OutstandingAtStop
	return pending >= 0 && pending <= min(r.Config.InFlight, r.Correct) &&
		r.AfterIssuance[Correct] == pending && (pending == 0 || r.DrainSeconds > 0)
}
