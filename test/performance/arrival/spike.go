package arrival

import (
	"context"
	"slices"
	"sync/atomic"
	"time"
)

// The two extra baseline seconds let all first-30-second arrivals reach their
// one-second deadline before the decision to admit the peak. Readers keep issuing.
const (
	SpikeBaseSeconds = 32
	SpikePeakSeconds = 30
	RecoverySeconds  = 120
	SpikeBaseRPS     = 5
	SpikePeakRPS     = 20
)

func spikeConfig(peak int) Config {
	return Config{Phases: []Phase{{"baseline", SpikeBaseRPS, SpikeBaseSeconds}, {"spike", SpikePeakRPS, peak}, {"recovery", SpikeBaseRPS, RecoverySeconds}}, WindowSeconds: 1, InFlight: Connections}
}

type SpikePhase struct {
	Name           string    `json:"phase"`
	Latency        Durations `json:"correctLatency"`
	FirstMissMS    *float64  `json:"firstOneSecondFailureMs,omitempty"`
	LongestGapMS   float64   `json:"longestGapBetweenCorrectCompletionsMs"`
	LastTerminalMS float64   `json:"lastTerminalMsFromTrialStart"`
}

// Work and independent probe share an epoch. Times are relative to that epoch
// except the UTC anchor used to correlate samples from the local Kubernetes node.
type SpikeResult struct {
	Origin     time.Time    `json:"originUTC"`
	Protective bool         `json:"peakShortened"`
	Phases     []SpikePhase `json:"phaseMeasurements"`
	Work       Trial        `json:"workload"`
	Probe      Report       `json:"probe"`
	// The last validation time per arrival second prevents a late completion
	// from retrospectively qualifying an earlier recovery observation.
	WorkTerminal  []float64 `json:"lastWorkTerminalMsBySecond"`
	ProbeTerminal []float64 `json:"lastProbeTerminalMsBySecond"`
}

type spikeSchedule struct {
	probe    bool
	drop     *atomic.Int64
	baseline [3]atomic.Int64
	peak     loadGuard
	result   *SpikeResult
}

func (s *spikeSchedule) observe(slot *slot, origin time.Time) {
	if s.probe {
		return
	}
	second := int(slot.offset / time.Second)
	received := slot.response.Received.Sub(origin)
	if second < 30 && slot.response.Outcome == Correct && received-slot.offset <= time.Second {
		s.baseline[second/10].Add(1)
	}
	if second >= SpikeBaseSeconds && second < int(s.drop.Load()) && slot.response.Outcome == Correct {
		base := time.Second * SpikeBaseSeconds
		s.peak.correct(slot.offset-base, received-base)
	}
}

// adjust runs on the issuing goroutine at whole-second boundaries. Only future
// unused slots are rewritten. Exchanges already in flight keep their original
// slot, deadline, transport, and arrival phase through the rate change.
func (s *spikeSchedule) adjust(g *Group, i int, c *Config, slots *[]slot, end *time.Time, origin time.Time) bool {
	offset := (*slots)[i].offset
	second := int(offset / time.Second)
	if s.probe {
		if second == int(s.drop.Load())+RecoverySeconds {
			c.Phases[0].Seconds = second
			*slots = (*slots)[:i]
			*end = origin.Add(offset)
			return true
		}
		return false
	}
	if second == SpikeBaseSeconds {
		for j := range s.baseline {
			if s.baseline[j].Load()*100 < 99*10*SpikeBaseRPS {
				g.stop("unqualifiedPreSpikeBaseline")
				return true
			}
		}
	}
	if second < SpikeBaseSeconds || second >= int(s.drop.Load()) || !s.peak.check(offset-time.Second*SpikeBaseSeconds) {
		return false
	}
	s.drop.Store(int64(second))
	s.result.Protective = true
	*c = spikeConfig(second - SpikeBaseSeconds)
	*end = origin.Add(offset + RecoverySeconds*time.Second)
	tail := (*slots)[i : i+SpikeBaseRPS*RecoverySeconds]
	for j := range tail {
		tail[j] = slot{offset: offset + time.Duration(j)*time.Second/SpikeBaseRPS}
	}
	*slots = (*slots)[:i+len(tail)]
	return false
}

func (s *spikeSchedule) finish(c Config, origin time.Time, slots []slot) {
	var terminal []float64
	var completions []time.Duration
	for i := range slots {
		if slots[i].response.Outcome == Correct {
			completions = append(completions, slots[i].response.Received.Sub(origin))
		}
	}
	slices.Sort(completions)
	index, second := 0, 0
	for _, p := range c.Phases {
		start := time.Duration(second) * time.Second
		end := start + time.Duration(p.Seconds)*time.Second
		m := SpikePhase{Name: p.Name}
		var latencies []time.Duration
		firstMiss := end + time.Minute
		for range p.Seconds {
			last := time.Duration(0)
			for range p.Rate {
				v := &slots[index]
				index++
				if v.start.IsZero() {
					if v.missed != "" {
						firstMiss = min(firstMiss, v.offset+v.lag)
					}
					continue
				}
				last = max(last, v.checked.Sub(origin))
				d := v.response.Received.Sub(origin)
				if v.response.Outcome == Correct {
					latencies = append(latencies, d-v.offset)
					if d-v.offset <= time.Second {
						continue
					}
				}
				firstMiss = min(firstMiss, min(d, v.offset+time.Second))
			}
			ms := float64(last) / float64(time.Millisecond)
			m.LastTerminalMS = max(m.LastTerminalMS, ms)
			terminal = append(terminal, ms)
			second++
		}
		if !s.probe {
			m.Latency = durations(latencies)
			if firstMiss < end+time.Minute {
				ms := float64(firstMiss-start) / float64(time.Millisecond)
				m.FirstMissMS = &ms
			}
			last, gap := start, time.Duration(0)
			for _, at := range completions {
				if at < start || at >= end {
					continue
				}
				gap = max(gap, at-last)
				last = at
			}
			m.LongestGapMS = float64(max(gap, end-last)) / float64(time.Millisecond)
			s.result.Phases = append(s.result.Phases, m)
		}
	}
	if s.probe {
		s.result.ProbeTerminal = terminal
	} else {
		s.result.WorkTerminal = terminal
	}
}

// RunSpike uses separate reader and probe pools but a common cancellation and
// safety boundary. A protective cut reduces demand and keeps the probe running.
func RunSpike(ctx context.Context, deadline time.Duration, origin time.Time, read, probe func(context.Context) Response) (SpikeResult, error) {
	g := NewGroup()
	var drop atomic.Int64
	drop.Store(SpikeBaseSeconds + SpikePeakSeconds)
	var r SpikeResult
	r.Origin = origin.UTC()
	work := spikeSchedule{drop: &drop, result: &r, peak: loadGuard{windows: make([]guardWindow, SpikePeakSeconds/10), rate: SpikePeakRPS}}
	independent := spikeSchedule{probe: true, drop: &drop, result: &r}
	cfg := Config{Phases: []Phase{{"independent-probe", 1, int(drop.Load()) + RecoverySeconds}}, WindowSeconds: 1, InFlight: 1}
	done := make(chan error, 1)
	go func() {
		var err error
		r.Probe, err = g.run(ctx, cfg, deadline, origin, probe, nil, &independent)
		done <- err
	}()
	var err error
	r.Work.Report, err = g.run(ctx, spikeConfig(SpikePeakSeconds), deadline, origin, read, nil, &work)
	probeErr := <-done
	if err != nil {
		return r, err
	}
	return r, probeErr
}
