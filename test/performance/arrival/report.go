package arrival

import (
	"cmp"
	"errors"
	"slices"
	"time"
)

// Durations uses nearest-rank percentiles. Samples distinguishes zero from unavailable.
type Durations struct {
	Samples int     `json:"samples"`
	P50MS   float64 `json:"p50Ms"`
	P95MS   float64 `json:"p95Ms"`
	P99MS   float64 `json:"p99Ms"`
	MaxMS   float64 `json:"maxMs"`
}

func durations(values []time.Duration) Durations {
	n := len(values)
	if n == 0 {
		return Durations{}
	}
	slices.Sort(values)
	ms := func(percent int) float64 { return float64(values[(n*percent+99)/100-1]) / float64(time.Millisecond) }
	return Durations{n, ms(50), ms(95), ms(99), ms(100)}
}

type Deadline struct {
	Count     int     `json:"count"`
	Percent   float64 `json:"percentOfScheduled"`
	PerSecond float64 `json:"perSecond"`
}

type Window struct {
	Phase                string         `json:"phase"`
	OffsetSeconds        int            `json:"offsetSeconds"`
	Seconds              int            `json:"seconds"`
	Target               int            `json:"targetRps"`
	Planned              int            `json:"planned"`
	Unexecuted           int            `json:"unexecuted"`
	Scheduled            int            `json:"scheduled"`
	MissedLate           int            `json:"missedLate"`
	MissedBusy           int            `json:"missedBusy"`
	Started              int            `json:"started"`
	Outcomes             map[string]int `json:"outcomes"`
	HTTP                 map[string]int `json:"httpStatusAndCode,omitempty"`
	Timely250MS          Deadline       `json:"correctWithin250ms"`
	Timely1S             Deadline       `json:"correctWithin1s"`
	Timely2S             Deadline       `json:"correctWithin2s"`
	CorrectPerSecond     float64        `json:"correctPerSecondByArrival"`
	CorrectLatency       Durations      `json:"correctLatency"`
	RequestDuration      Durations      `json:"requestDuration,omitzero"`
	SchedulingLag        Durations      `json:"schedulingLag"`
	ConnectionWait       Durations      `json:"connectionWait"`
	CompletedAfterWindow int            `json:"completedAfterArrivalWindow"`
	WallStarts           int            `json:"wallStarts"`
	WallOutcomes         map[string]int `json:"wallCompletions"`
	MeanInFlight         float64        `json:"meanInFlight"`
	PeakInFlight         int            `json:"peakInFlight"`
	OutstandingAtEnd     int            `json:"outstandingAtEnd"`
}

type Report struct {
	CorrectLatency    Durations      `json:"correctLatency"`
	RequestDuration   Durations      `json:"requestDuration,omitzero"`
	OutstandingAtStop int            `json:"outstandingAtIssuanceEnd"`
	AfterIssuance     map[string]int `json:"validatedDuringDrain"`
	Config            Config         `json:"schedule"`
	StopReason        string         `json:"stopReason,omitempty"`
	Planned           int            `json:"planned"`
	Scheduled         int            `json:"scheduled"`
	Started           int            `json:"started"`
	Missed            int            `json:"missed"`
	Unexecuted        int            `json:"unexecuted"`
	Correct           int            `json:"correct"`
	GeneratorLimited  bool           `json:"generatorLimited"`
	IssuanceSeconds   float64        `json:"issuanceSeconds"`
	DrainSeconds      float64        `json:"drainSeconds"`
	DrainOutcomes     map[string]int `json:"wallCompletionsAfterSchedule"`
	Windows           []Window       `json:"windows"`
}

type activity struct {
	at    time.Duration
	delta int
}

// summarize assigns results to their original arrival windows even after drain.
// Time-of-completion observations independently describe what a reader saw then.
func summarize(c Config, origin time.Time, slots []slot, issuance, finish time.Time, reason string) (Report, error) {
	r := Report{AfterIssuance: map[string]int{}, Config: c, StopReason: reason, Planned: len(slots), IssuanceSeconds: max(0, issuance.Sub(origin).Seconds()), DrainSeconds: finish.Sub(issuance).Seconds(), DrainOutcomes: map[string]int{}}
	offset := 0
	for _, p := range c.Phases {
		for range p.Seconds / c.WindowSeconds {
			r.Windows = append(r.Windows, Window{Phase: p.Name, OffsetSeconds: offset, Seconds: c.WindowSeconds, Target: p.Rate, Planned: c.WindowSeconds * p.Rate, Outcomes: map[string]int{}, HTTP: map[string]int{}, WallOutcomes: map[string]int{}})
			offset += c.WindowSeconds
		}
	}
	width := time.Duration(c.WindowSeconds) * time.Second
	var allLatency, allRequests []time.Duration
	var events []activity
	index := 0
	for i := range r.Windows {
		w := &r.Windows[i]
		var latency, requests, lag, connection []time.Duration
		end := origin.Add(time.Duration(w.OffsetSeconds+w.Seconds) * time.Second)
		for range w.Planned {
			s := slots[index]
			index++
			if s.missed != "" {
				if s.missed == "late" {
					w.MissedLate++
				} else {
					w.MissedBusy++
				}
				lag = append(lag, s.lag)
				continue
			}
			if s.start.IsZero() {
				w.Unexecuted++
				continue
			}
			o := s.response
			received := o.Received
			if received.Before(s.start) || received.After(s.checked) || s.checked.Before(s.start) {
				return Report{}, errors.New("invalid request timestamps")
			}
			if c.ReportRequestDuration {
				requests = append(requests, received.Sub(s.start))
			}
			switch o.Outcome {
			case Correct:
				d := received.Sub(s.due)
				latency = append(latency, d)
				if d <= 250*time.Millisecond {
					w.Timely250MS.Count++
				}
				if d <= time.Second {
					w.Timely1S.Count++
				}
				if d <= 2*time.Second {
					w.Timely2S.Count++
				}
			case HTTPError, Incorrect, Timeout, Transport, Canceled:
			default:
				return Report{}, errors.New("unclassified request outcome")
			}
			if o.StatusCode != "" {
				w.HTTP[o.StatusCode]++
			}
			if s.checked.After(issuance) {
				r.OutstandingAtStop++
				r.AfterIssuance[o.Outcome]++
			}
			if !received.Before(end) {
				w.CompletedAfterWindow++
			}
			w.Started++
			w.Outcomes[o.Outcome]++
			lag = append(lag, s.lag)
			if o.ConnectionWait != nil {
				connection = append(connection, *o.ConnectionWait)
			}
			r.Windows[s.start.Sub(origin)/width].WallStarts++
			wall := int(received.Sub(origin) / width)
			if wall < len(r.Windows) {
				r.Windows[wall].WallOutcomes[o.Outcome]++
			} else {
				r.DrainOutcomes[o.Outcome]++
			}
			events = append(events, activity{s.start.Sub(origin), 1}, activity{s.checked.Sub(origin), -1})
		}
		w.Scheduled = w.Planned - w.Unexecuted
		allLatency = append(allLatency, latency...)
		allRequests = append(allRequests, requests...)
		w.CorrectLatency = durations(latency)
		w.RequestDuration = durations(requests)
		w.SchedulingLag = durations(lag)
		w.ConnectionWait = durations(connection)
		w.CorrectPerSecond = float64(w.Outcomes[Correct]) / float64(w.Seconds)
		for _, d := range []*Deadline{&w.Timely250MS, &w.Timely1S, &w.Timely2S} {
			if w.Scheduled > 0 {
				d.Percent = 100 * float64(d.Count) / float64(w.Scheduled)
			}
			d.PerSecond = float64(d.Count) / float64(w.Seconds)
		}
		r.Scheduled += w.Scheduled
		r.Started += w.Started
		r.Unexecuted += w.Unexecuted
		r.Missed += w.MissedBusy + w.MissedLate
		r.Correct += w.Outcomes[Correct]
	}
	r.CorrectLatency = durations(allLatency)
	r.RequestDuration = durations(allRequests)
	r.GeneratorLimited = r.Missed > 0
	if r.Scheduled != r.Started+r.Missed || r.Planned != r.Scheduled+r.Unexecuted {
		return Report{}, errors.New("arrival accounting mismatch")
	}

	slices.SortFunc(events, func(a, b activity) int { return cmp.Compare(a.at, b.at) })
	cursor := time.Duration(0)
	active, pos := 0, 0
	for i := range r.Windows {
		w := &r.Windows[i]
		end := cursor + width
		var area float64
		for pos < len(events) && events[pos].at < end {
			at := events[pos].at
			if at > cursor {
				w.PeakInFlight = max(w.PeakInFlight, active)
				area += float64(at-cursor) * float64(active)
			}
			for pos < len(events) && events[pos].at == at {
				active += events[pos].delta
				pos++
			}
			cursor = at
		}
		w.PeakInFlight = max(w.PeakInFlight, active)
		area += float64(end-cursor) * float64(active)
		cursor = end
		w.MeanInFlight = area / float64(width)
		w.OutstandingAtEnd = active
	}
	return r, nil
}

// CompletionsReconcile checks that arrival and wall-clock accounting describe
// the same outcomes. A response may finish in a later window or during drain.
func (r Report) CompletionsReconcile() bool {
	pending := map[string]int{}
	complete := func(counts map[string]int) bool {
		for kind, count := range counts {
			if count < 0 || count > pending[kind] {
				return false
			}
			pending[kind] -= count
		}
		return true
	}
	for _, w := range r.Windows {
		for kind, count := range w.Outcomes {
			if count < 0 || count > r.Started-pending[kind] {
				return false
			}
			pending[kind] += count
		}
		if !complete(w.WallOutcomes) {
			return false
		}
	}
	if !complete(r.DrainOutcomes) {
		return false
	}
	for _, count := range pending {
		if count != 0 {
			return false
		}
	}
	return true
}

// Complete requires every offered request to have started and finished correctly.
// It qualifies the generator smoke only; capacity needs independent trials and cleanup.
func (r Report) Complete() bool {
	if r.Config.validate() != nil || r.StopReason != "" || r.GeneratorLimited || r.Unexecuted != 0 || r.Missed != 0 || r.Scheduled != r.Planned || r.Started != r.Planned || r.Correct != r.Started {
		return false
	}
	total, windows := 0, 0
	for _, p := range r.Config.Phases {
		for offset := 0; offset < p.Seconds; offset += r.Config.WindowSeconds {
			if windows >= len(r.Windows) {
				return false
			}
			w := r.Windows[windows]
			want := p.Rate * r.Config.WindowSeconds
			if w.Phase != p.Name || w.OffsetSeconds != windows*r.Config.WindowSeconds || w.Seconds != r.Config.WindowSeconds || w.Target != p.Rate || w.Planned != want || w.Scheduled != want || w.Started != want || w.MissedBusy+w.MissedLate+w.Unexecuted != 0 || w.Outcomes[Correct] != want || len(w.Outcomes) != 1 || w.CorrectLatency.Samples != want {
				return false
			}
			total += want
			windows++
		}
	}
	return len(r.Windows) == windows && total == r.Planned && r.CompletionsReconcile()
}
