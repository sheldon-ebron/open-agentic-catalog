//go:build minikube

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/test/performance/arrival"
)

type spikeCampaign struct {
	Finished bool           `json:"campaignCompleted"`
	Verified bool           `json:"verifiedAfterCleanup"`
	Visits   []*steadyVisit `json:"visits"`
}

type podSearchMetrics struct {
	Success  int     `json:"successfulSearches"`
	Wait     float64 `json:"emptyPoolWaitSeconds"`
	Canceled int     `json:"canceledPoolAcquires"`
}

// The interval bounds the successive health, endpoint and per-Pod metric reads.
type spikeSample struct {
	From  time.Time                   `json:"sampleStartUTC"`
	At    time.Time                   `json:"sampleEndUTC"`
	Ready int                         `json:"readyEndpoints"`
	Pods  map[string]podSearchMetrics `json:"apiPods"`
}

type recoveryPoint struct {
	First     int     `json:"firstQualifyingWindowStartSecondsAfterDrop"`
	End       int     `json:"thirdWindowEndSecondsAfterDrop"`
	Confirmed float64 `json:"confirmedSecondsAfterDrop"`
}

type poolInterval struct {
	Seconds float64 `json:"observedSeconds"`
	Wait    float64 `json:"emptyPoolWaitSecondsAllAPIs"`
}

type spikeTrial struct {
	Pool           map[string]poolInterval `json:"sampledPoolWaitByPhase,omitempty"`
	Client         arrival.SpikeResult     `json:"client"`
	Samples        []spikeSample           `json:"samples"`
	Primary        *recoveryPoint          `json:"interactiveRecovery,omitempty"`
	Combined       *recoveryPoint          `json:"combinedRecovery,omitempty"`
	CombinedBefore bool                    `json:"combinedMetBeforeSpike"`
}

func (h *harness) searchPodMetrics(base string) (podSearchMetrics, error) {
	r, err := h.request(http.MethodGet, base+"/metrics", "", "", "", nil, nil)
	if err != nil || h.referencePool(r) != nil {
		return podSearchMetrics{}, errors.New("search API pool metrics unavailable")
	}
	return readPodSearchMetrics(r.Body)
}

func readPodSearchMetrics(body []byte) (podSearchMetrics, error) {
	count, err := searchMetricCount(body, searchCounter)
	if err != nil {
		return podSearchMetrics{}, err
	}
	wait, err := fixedMetric(body, "open_agentic_catalog_postgresql_pool_empty_acquire_seconds_total")
	if err != nil {
		return podSearchMetrics{}, err
	}
	canceled, err := searchMetricCount(body, "open_agentic_catalog_postgresql_pool_acquire_canceled_total")
	if err != nil {
		return podSearchMetrics{}, err
	}
	return podSearchMetrics{Success: count, Wait: wait, Canceled: canceled}, nil
}

func (s *steadySession) spikeSample() (spikeSample, error) {
	v := spikeSample{From: time.Now().UTC(), Pods: map[string]podSearchMetrics{}}
	ready, err := s.readyCount()
	if err != nil {
		return v, err
	}
	v.Ready = ready
	for pod, base := range s.bases {
		metrics, err := s.h.searchPodMetrics(base)
		if err != nil {
			return v, err
		}
		v.Pods[pod] = metrics
	}
	v.At = time.Now().UTC()
	return v, nil
}

func (s *steadySession) spike() error {
	t := new(spikeTrial)
	s.visit.Spike = t
	sample := func() error {
		v, err := s.spikeSample()
		if err == nil {
			t.Samples = append(t.Samples, v)
		}
		return err
	}
	if err := sample(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "[search-spike] %s: %d replicas, %d to %d to %d searches/s\n", s.visit.Name, s.visit.Replicas, arrival.SpikeBaseRPS, arrival.SpikePeakRPS, arrival.SpikeBaseRPS)
	if err := json.NewEncoder(s.input).Encode(arrival.Stage{Kind: "spike", Rate: arrival.SpikePeakRPS}); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- s.read(&t.Client) }()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			if err != nil {
				return err
			}
			if err = sample(); err != nil {
				return err
			}
			return t.assess(s.visit.Replicas)
		case <-ticker.C:
			if err := sample(); err != nil {
				_ = s.input.Close()
				return errors.Join(err, <-done)
			}
		}
	}
}

func (h *harness) verifySpike(ref *searchReferenceReport, workers []podIdentity) error {
	c := new(spikeCampaign)
	ref.Spike = c
	visit := h.searchVisits(ref, workers, &c.Visits)
	for round, order := range [][]int{{2, 3}, {3, 2}} {
		for _, replicas := range order {
			if err := visit(replicas, fmt.Sprintf("spike-%d", round+1), (*steadySession).spike); err != nil {
				return err
			}
		}
	}
	c.Finished = true
	return nil
}

func verifySpikeReport(r arrival.Report, phases []arrival.Phase, inFlight int) error {
	if r.StopReason != "" || r.Config.WindowSeconds != 1 || !slices.Equal(r.Config.Phases, phases) || r.Config.InFlight != inFlight {
		return errors.New("incomplete or unexpected spike schedule: " + r.StopReason)
	}
	i, correct, started, missed := 0, 0, 0, 0
	for _, p := range phases {
		for range p.Seconds {
			if i >= len(r.Windows) {
				return errors.New("missing spike window")
			}
			w := r.Windows[i]
			if w.Phase != p.Name || w.OffsetSeconds != i || w.Target != p.Rate || w.Seconds != 1 || w.Planned != p.Rate || w.Scheduled != p.Rate || w.Unexecuted != 0 || w.MissedBusy+w.MissedLate+w.Started != p.Rate {
				return errors.New("incomplete spike window")
			}
			total := 0
			for kind, n := range w.Outcomes {
				if n < 0 || !slices.Contains([]string{arrival.Correct, arrival.Timeout, arrival.Transport, arrival.HTTPError}, kind) {
					return errors.New("unexpected or incorrect Search outcome")
				}
				total += n
			}
			for status := range w.HTTP {
				if len(status) >= 3 && (status[:3] == "401" || status[:3] == "403") {
					return errors.New("spike reader lost access")
				}
			}
			n := w.Outcomes[arrival.Correct]
			if total != w.Started || w.CorrectLatency.Samples != n || w.Timely250MS.Count < 0 || w.Timely250MS.Count > w.Timely1S.Count || w.Timely1S.Count > w.Timely2S.Count || w.Timely2S.Count > n {
				return errors.New("unreconciled spike outcomes")
			}
			correct += n
			started += total
			missed += w.MissedLate + w.MissedBusy
			i++
		}
	}
	if i != len(r.Windows) || correct != r.Correct || started != r.Started || missed != r.Missed || r.Unexecuted != 0 || r.Planned != r.Scheduled || r.Scheduled != started+missed || !r.CompletionsReconcile() {
		return errors.New("spike totals differ from windows")
	}
	return nil
}

func objectiveWindow(windows []arrival.Window, combined bool) bool {
	var offered, fast, one, two int
	for _, w := range windows {
		if w.Started != w.Planned {
			return false
		}
		offered += w.Planned
		fast += w.Timely250MS.Count
		one += w.Timely1S.Count
		two += w.Timely2S.Count
	}
	if combined {
		return fast*100 >= offered*95 && two*1000 >= offered*999
	}
	return one*100 >= offered*99
}

func (t *spikeTrial) recovery(drop int, combined bool) *recoveryPoint {
	c := &t.Client
	streak := 0
	for start := drop; start+10 <= len(c.Work.Report.Windows); start += 10 {
		if !objectiveWindow(c.Work.Report.Windows[start:start+10], combined) {
			streak = 0
			continue
		}
		streak++
		if streak < 3 {
			continue
		}
		end := start + 10
		// All peak exchanges must be terminal; the qualifying recovery reads
		// must also have been observed before crediting a readiness sample.
		afterMS := max(float64(end*1000), c.Phases[1].LastTerminalMS, slices.Max(c.WorkTerminal[end-30:end]))
		for _, s := range t.Samples {
			from := s.From.Sub(c.Origin)
			at := s.At.Sub(c.Origin)
			if s.Ready != len(s.Pods) || float64(from)/float64(time.Millisecond) < afterMS || at > time.Duration(drop+arrival.RecoverySeconds)*time.Second {
				continue
			}
			// A sample can straddle the end of another ten-second window.
			// A later failed or still-unreconciled window cannot certify an older streak.
			nextEnd := end + 10
			if from >= time.Duration(nextEnd)*time.Second {
				break
			}
			if at >= time.Duration(nextEnd)*time.Second &&
				(!objectiveWindow(c.Work.Report.Windows[end:nextEnd], combined) ||
					slices.Max(c.WorkTerminal[end:nextEnd]) > float64(at)/float64(time.Millisecond)) {
				continue
			}
			if !t.recentProbeSucceeded(drop, at) {
				continue
			}
			return &recoveryPoint{First: end - 30 - drop, End: end - drop, Confirmed: (at - time.Duration(drop)*time.Second).Seconds()}
		}
	}
	return nil
}

// The probe has one outstanding slot. Among starts in the current or preceding
// second, use the newest response already validated when the sample closed.
func (t *spikeTrial) recentProbeSucceeded(drop int, at time.Duration) bool {
	second := int(at / time.Second)
	probe := t.Client.Probe.Windows
	for i := min(second, len(probe)-1); i >= max(drop, second-1); i-- {
		terminal := t.Client.ProbeTerminal[i]
		if terminal > 0 && terminal <= float64(at)/float64(time.Millisecond) {
			return probe[i].Outcomes[arrival.Correct] == 1
		}
	}
	return false
}

// Use only complete samples inside each phase. Record the actual elapsed
// interval as the first and last scrapes do not coincide with phase boundaries.
func (t *spikeTrial) poolInterval(start, end int) (poolInterval, error) {
	var first, last *spikeSample
	for i := range t.Samples {
		s := &t.Samples[i]
		if s.From.Before(t.Client.Origin.Add(time.Duration(start)*time.Second)) || s.At.After(t.Client.Origin.Add(time.Duration(end)*time.Second)) {
			continue
		}
		if first == nil {
			first = s
		}
		last = s
	}
	if first == nil || first == last {
		return poolInterval{}, errors.New("insufficient phase pool samples")
	}
	v := poolInterval{Seconds: last.At.Sub(first.At).Seconds()}
	for pod, stat := range last.Pods {
		v.Wait += stat.Wait - first.Pods[pod].Wait
	}
	return v, nil
}

func (t *spikeTrial) assess(n int) error {
	c := &t.Client
	w, p := c.Work.Report, c.Probe
	if len(w.Config.Phases) != 3 || len(c.Phases) != 3 {
		return errors.New("missing spike phase evidence")
	}
	peak := w.Config.Phases[1].Seconds
	if peak != arrival.SpikePeakSeconds && (!c.Protective || peak < 22 || peak > arrival.SpikePeakSeconds) || c.Protective && peak == arrival.SpikePeakSeconds {
		return errors.New("unsupported spike duration")
	}
	drop := arrival.SpikeBaseSeconds + peak
	phases := []arrival.Phase{{Name: "baseline", Rate: arrival.SpikeBaseRPS, Seconds: arrival.SpikeBaseSeconds}, {Name: "spike", Rate: arrival.SpikePeakRPS, Seconds: peak}, {Name: "recovery", Rate: arrival.SpikeBaseRPS, Seconds: arrival.RecoverySeconds}}
	if err := verifySpikeReport(w, phases, arrival.Connections); err != nil {
		return err
	}
	if err := verifySpikeReport(p, []arrival.Phase{{Name: "independent-probe", Rate: 1, Seconds: drop + arrival.RecoverySeconds}}, 1); err != nil {
		return err
	}
	if len(c.WorkTerminal) != len(w.Windows) || len(c.ProbeTerminal) != len(p.Windows) || c.Origin.IsZero() {
		return errors.New("incomplete spike timing evidence")
	}
	second := 0
	for i, phase := range phases {
		end := second + phase.Seconds
		correct := 0
		for _, v := range w.Windows[second:end] {
			correct += v.Outcomes[arrival.Correct]
		}
		if c.Phases[i].Name != phase.Name || c.Phases[i].Latency.Samples != correct || c.Phases[i].LastTerminalMS != slices.Max(c.WorkTerminal[second:end]) {
			return errors.New("invalid spike phase measurements")
		}
		second = end
	}
	for i, w := range w.Windows {
		ms := float64(i * 1000)
		if (w.Started > 0 && c.WorkTerminal[i] < ms) || (p.Windows[i].Started > 0 && c.ProbeTerminal[i] < ms) {
			return errors.New("invalid request terminal time")
		}
	}
	if len(t.Samples) < 2 || t.Samples[0].At.After(c.Origin) || t.Samples[len(t.Samples)-1].From.Before(c.Origin.Add(time.Duration(len(w.Windows))*time.Second)) {
		return errors.New("sampled health does not span the spike trial")
	}
	sum := 0
	first := t.Samples[0]
	for i, v := range t.Samples {
		if v.Ready < 1 || v.Ready > n || (v.From.Before(c.Origin.Add(arrival.SpikeBaseSeconds*time.Second)) && v.Ready != n) || len(v.Pods) != n || v.At.Before(v.From) {
			return errors.New("incomplete spike replica evidence")
		}
		for pod, b := range first.Pods {
			stat, ok := v.Pods[pod]
			if !ok || i > 0 && (stat.Success < t.Samples[i-1].Pods[pod].Success || stat.Wait < t.Samples[i-1].Pods[pod].Wait || stat.Canceled < t.Samples[i-1].Pods[pod].Canceled) {
				return errors.New("spike replica changed or its counter reset")
			}
			if i == len(t.Samples)-1 {
				delta := stat.Success - b.Success
				if delta <= p.Correct {
					return errors.New("could not attribute workload traffic to each replica")
				}
				sum += delta
			}
		}
		if i > 0 && (v.From.Before(t.Samples[i-1].At) || v.At.Sub(t.Samples[i-1].At) > 10*time.Second) {
			return errors.New("overlapping or missing spike health observations")
		}
	}
	if sum != w.Correct+p.Correct {
		return errors.New("spike client and per-Pod successful reads differ")
	}
	t.Pool = map[string]poolInterval{}
	start := 0
	for _, phase := range phases {
		interval, err := t.poolInterval(start, start+phase.Seconds)
		if err != nil {
			return err
		}
		t.Pool[phase.Name] = interval
		start += phase.Seconds
	}
	t.CombinedBefore = true
	for i := 0; i < 30; i += 10 {
		if !objectiveWindow(w.Windows[i:i+10], false) {
			return errors.New("unqualified pre-spike workload")
		}
		t.CombinedBefore = t.CombinedBefore && objectiveWindow(w.Windows[i:i+10], true)
	}
	for _, v := range w.Windows[arrival.SpikeBaseSeconds:drop] {
		if v.Started != v.Planned {
			return errors.New("generator could not issue peak demand")
		}
	}
	t.Primary = t.recovery(drop, false)
	if t.CombinedBefore {
		t.Combined = t.recovery(drop, true)
	}
	if t.Primary == nil {
		return errors.New("interactive recovery unconfirmed within two minutes")
	}
	return nil
}
