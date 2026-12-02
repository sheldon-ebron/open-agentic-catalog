package arrival

import (
	"errors"
	"fmt"
	"math"
)

// ValidDeliveryTarget selects the maintained completed-read objectives.
func ValidDeliveryTarget(rps int) bool { return rps == 50 || rps == 100 }

// QualifyDelivered applies the selected completed-read objective to one stage.
// Arrival windows own latency; wall-clock windows own delivered throughput.
func QualifyDelivered(s Stage, pair StageResult, pods map[string]int, replicas int) error {
	target := s.Rate - 1 // One additional arrival/s allows for responses crossing a minute boundary.
	if !ValidDeliveryTarget(target) || (s.Kind != "confirm" && s.Kind != "hold") {
		return errors.New("qualification requires the exact confirmation or hold schedule")
	}
	a := Assess(s, pair, pods, replicas)
	if a.Limit != "" {
		return fmt.Errorf("%s (workload starts %d/%d, probe starts %d/%d)", a.Limit,
			pair.Work.Report.Started, pair.Work.Report.Planned, pair.Probe.Started, pair.Probe.Planned)
	}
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
		if w.WallOutcomes[Correct] < target*60 {
			return fmt.Errorf("fewer than %d correct workload reads received in a full minute", target*60)
		}
	}
	if float64(r.Correct) < float64(target)*(r.IssuanceSeconds+r.DrainSeconds) {
		return fmt.Errorf("fewer than %d correct workload reads per elapsed second including drain", target)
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
