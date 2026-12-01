package arrival

import "slices"

// CPU is the observed cgroup-v2 delta across a run in the dedicated client Pod.
type CPU struct {
	UsageUsec        uint64 `json:"usageUsec"`
	ThrottledUsec    uint64 `json:"throttledUsec"`
	ThrottledPeriods uint64 `json:"throttledPeriods"`
}

type Trial struct {
	Report Report `json:"report"`
	CPU    *CPU   `json:"clientCgroupCpu"`
}

// Qualification contains calibration and a short Service smoke. Only an external
// supervisor can attest to the subsequent fixture cleanup.
type Qualification struct {
	Probe                   *Report `json:"independentProbe,omitempty"`
	CalibrationWarmup       int     `json:"calibrationWarmupReads,omitempty"`
	CalibrationPeerRequests int     `json:"calibrationPeerRequests"`
	APIDeadlineMS           int64   `json:"apiDeadlineMs"`
	ClientDeadlineMS        int64   `json:"clientDeadlineMs"`
	Connections             int     `json:"maxConnections"`
	Calibration             Trial   `json:"calibration"`
	Service                 *Trial  `json:"serviceSmoke,omitempty"`
}

const Connections = 128

func CalibrationSchedule() Config {
	return Config{WindowSeconds: 1, InFlight: Connections, Phases: []Phase{{Name: "calibration", Rate: 160, Seconds: 5}}}
}
func ServiceSmokeSchedule() Config {
	return Config{WindowSeconds: 1, InFlight: Connections, Phases: []Phase{{Name: "service-smoke", Rate: 5, Seconds: 3}}}
}

func ProbeSmokeSchedule() Config {
	return Config{WindowSeconds: 1, InFlight: 1, Phases: []Phase{{Name: "independent-probe", Rate: 1, Seconds: 3}}}
}

func matchesRun(r Report, cfg Config) bool {
	c := r.Config
	return c.WindowSeconds == cfg.WindowSeconds && c.InFlight == cfg.InFlight && slices.Equal(c.Phases, cfg.Phases) && r.Complete()
}

func (q Qualification) Calibrated() bool {
	if q.CalibrationPeerRequests != q.Calibration.Report.Started || !matchesRun(q.Calibration.Report, CalibrationSchedule()) {
		return false
	}
	for _, w := range q.Calibration.Report.Windows {
		if w.Timely250MS.Count*100 < w.Scheduled*99 || w.ConnectionWait.Samples != w.Started {
			return false
		}
	}
	return true
}
func (q Qualification) Passed() bool {
	return q.Connections == Connections && q.APIDeadlineMS > 0 && q.ClientDeadlineMS == q.APIDeadlineMS+2000 && q.Calibrated() && q.Service != nil && matchesRun(q.Service.Report, ServiceSmokeSchedule()) && q.Probe != nil && matchesRun(*q.Probe, ProbeSmokeSchedule())
}
