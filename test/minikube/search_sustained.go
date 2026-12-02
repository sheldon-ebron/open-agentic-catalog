//go:build minikube

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/test/performance/arrival"
)

type steadyCampaign struct {
	AfterHold             *referenceReceipt    `json:"postHoldReadback,omitempty"`
	Finished              bool                 `json:"campaignCompleted"`
	Verified              bool                 `json:"verifiedAfterCleanup"`
	Visits                []*steadyVisit       `json:"visits"`
	QualificationReplicas int                  `json:"qualificationReplicas,omitempty"`
	Results               map[int]*steadyRates `json:"resultsByReplicaCount,omitempty"`
}
type steadyRates struct {
	MaxRPS    int      `json:"maxOfferedRps"`
	One       int      `json:"confirmedOneSecondRps"`
	Combined  int      `json:"confirmedCombinedRps"`
	FirstMiss [2]int   `json:"firstObservedMissRpsOneAndCombined"`
	Limits    []string `json:"measurementLimits,omitempty"`
}
type steadyVisit struct {
	Spike        *spikeTrial             `json:"spike,omitempty"`
	Replicas     int                     `json:"apiReplicas"`
	Name         string                  `json:"purpose"`
	Calibrations []arrival.Qualification `json:"calibrations"`
	Stages       []*steadyStage          `json:"stages"`
}
type steadyStage struct {
	Stage                arrival.Stage               `json:"stage"`
	Pair                 arrival.StageResult         `json:"client"`
	ByPod                map[string]int              `json:"successfulServiceReadsByPod"`
	Resources            []searchResourceSample      `json:"resourceSamples"`
	Counters             map[string]podSearchMetrics `json:"counterDeltasByPod"`
	PostgresWorkingSet   []uint64                    `json:"postgresWorkingSetBytes"`
	Samples              int                         `json:"healthSamples"`
	QualificationFailure string                      `json:"qualificationFailure,omitempty"`
	Assessment           arrival.Assessment          `json:"assessment"`
}

// A missing Pod in a sample indicates unavailable kubelet counters.
type searchResourceSample struct {
	Observed time.Time               `json:"observedUTC"`
	Pods     []replicaResourceReport `json:"pods"`
}

type steadySession struct {
	h      *harness
	visit  *steadyVisit
	apis   []podIdentity
	bases  map[string]string
	system map[string]string
	proc   *exec.Cmd
	input  io.WriteCloser
	lines  *bufio.Scanner
	stderr *boundedBuffer
}

func (s *steadySession) start(ctx context.Context, address, digest string, timeout int64) (err error) {
	h := s.h
	s.proc = exec.CommandContext(ctx, h.options.kubectl, "--kubeconfig", h.kubeconfig, "--context", h.profile, "-n", namespace, "exec", "-i", referenceClient, "--", "/tools/search-reference", "minikube-steady") // #nosec G204 -- private preflight-validated kubectl and owned profile.
	// Keep the duplex supervisor stream open across minutes of quiet stdin.
	// kubectl's WebSocket heartbeat timed out during a fully received trial.
	// This selects kubectl's SPDY exec transport only for the supervisor.
	s.proc.Env = append(h.environment(), "KUBECTL_REMOTE_COMMAND_WEBSOCKETS=false")
	s.stderr = &boundedBuffer{limit: 4096}
	s.proc.Stderr = s.stderr
	s.input, err = s.proc.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := s.proc.StdoutPipe()
	if err != nil {
		return err
	}
	s.lines = bufio.NewScanner(stdout)
	s.lines.Buffer(make([]byte, 4096), 2<<20)
	if err = s.proc.Start(); err != nil {
		return err
	}
	in := map[string]string{"address": address, "reader": h.tokens["reader"], "digest": digest, "apiDeadline": (time.Duration(timeout) * time.Millisecond).String()}
	if err = json.NewEncoder(s.input).Encode(in); err != nil {
		return err
	}
	var cal arrival.Qualification
	if err = s.read(&cal); err != nil {
		return err
	}
	s.visit.Calibrations = append(s.visit.Calibrations, cal)
	if cal.CalibrationWarmup != 32 || cal.APIDeadlineMS != timeout || cal.ClientDeadlineMS != timeout+2000 || cal.Connections != arrival.Connections {
		return errors.New("invalid sustained client limits")
	}
	return nil
}
func (s *steadySession) read(value any) error {
	if !s.lines.Scan() {
		err := s.lines.Err()
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return fmt.Errorf("missing sustained client receipt: %w", err)
	}
	return json.Unmarshal(s.lines.Bytes(), value)
}

// Keep missing drain evidence distinguishable from a measured zero on the fixed-rate path.
func (s *steadySession) readStage(pair *arrival.StageResult) error {
	if s.h.options.searchSettings.QualifyReplicas != 0 {
		for _, r := range []*arrival.Report{&pair.Work.Report, &pair.Probe} {
			r.DrainSeconds = -1
			r.OutstandingAtStop = -1
		}
	}
	return s.read(pair)
}

func (s *steadySession) close() error {
	if s.proc == nil || s.proc.Process == nil {
		return nil
	}
	_ = s.input.Close()
	err := s.proc.Wait()
	s.proc = nil
	if err != nil {
		return fmt.Errorf("sustained client exit: %w: %s", err, s.h.redactDiagnostic(s.stderr.String()))
	}
	return nil
}

// Check the same Pod UIDs and restart counts throughout each visit, including
// the database and the client. A ready Service cannot mask a replaced writer.
func (s *steadySession) health() error {
	ready, err := s.readyCount()
	if err == nil && ready != len(s.apis) {
		return errors.New("incomplete serving replica set")
	}
	return err
}

func (s *steadySession) readyCount() (int, error) {
	h := s.h
	raw, err := h.kubectl("sample sustained Pod health", "-n", namespace, "get", "pods", "-o", "json")
	if err != nil {
		return 0, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
				UID  string `json:"uid"`
			} `json:"metadata"`
			Status struct {
				Phase             string `json:"phase"`
				ContainerStatuses []struct {
					Ready        bool `json:"ready"`
					RestartCount int  `json:"restartCount"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	if err = json.Unmarshal(raw, &list); err != nil {
		return 0, err
	}
	apis := slices.Clone(s.apis)
	seen := 0
	for _, p := range list.Items {
		uid, ok := s.system[p.Metadata.Name]
		if !ok {
			continue
		}
		cs := p.Status.ContainerStatuses
		apiIndex := slices.IndexFunc(apis, func(api podIdentity) bool { return api.UID == p.Metadata.UID })
		if p.Metadata.UID == "" || uid != "" && uid != p.Metadata.UID || p.Status.Phase != "Running" || len(cs) != 1 || (!cs[0].Ready && apiIndex < 0) || cs[0].RestartCount != 0 {
			return 0, fmt.Errorf("unstable sustained fixture Pod %s", p.Metadata.Name)
		}
		if apiIndex >= 0 {
			apis[apiIndex].Ready = cs[0].Ready
		}
		s.system[p.Metadata.Name] = p.Metadata.UID
		seen++
	}
	if seen != len(s.system) {
		return 0, errors.New("missing sustained fixture Pod")
	}
	raw, err = h.kubectl("sample sustained Service endpoints", "-n", namespace, "get", "endpointslices", "-l", "kubernetes.io/service-name=catalog", "-o", "json")
	if err != nil {
		return 0, err
	}
	ready := readyReferenceEndpoints(raw, apis)
	if ready < 1 {
		return 0, errors.New("sustained ready endpoints changed")
	}
	raw, err = h.kubectl("sample node pressure", "get", "node/"+h.profile, "-o", "json")
	if err != nil {
		return 0, err
	}
	var node struct {
		Status struct {
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		} `json:"status"`
	}
	if err = json.Unmarshal(raw, &node); err != nil {
		return 0, err
	}
	flags := map[string]string{}
	for _, c := range node.Status.Conditions {
		flags[c.Type] = c.Status
	}
	if flags["Ready"] != "True" || flags["MemoryPressure"] != "False" || flags["DiskPressure"] != "False" || flags["PIDPressure"] != "False" {
		return 0, errors.New("unavailable node or exhausted fixture resources")
	}
	return ready, nil
}

// The same kubelet snapshot supplies cumulative CPU and working set for all
// serving Pods. Preserve the PostgreSQL-only series for previous report readers.
func (s *steadySession) sampleResources(detail *steadyStage) {
	roles := map[string]string{"postgres-0": "postgres"}
	for _, api := range s.apis {
		roles[api.Name] = "api"
	}
	raw, err := s.h.kubectl("sample Search container resources", "get", "--raw", "/api/v1/nodes/"+s.h.profile+"/proxy/stats/summary")
	sample := searchResourceSample{Observed: time.Now().UTC()}
	if err == nil {
		sample.Pods, _ = replicaResourceSamples(raw, roles, detail.Stage.Kind)
	}
	detail.Resources = append(detail.Resources, sample)
	var memory uint64
	for _, pod := range sample.Pods {
		if pod.Role == "postgres" {
			memory = pod.WorkingSet
		}
	}
	detail.PostgresWorkingSet = append(detail.PostgresWorkingSet, memory)
}

func (s *steadySession) stage(plan arrival.Stage) (arrival.Assessment, error) {
	detail := &steadyStage{Stage: plan, ByPod: map[string]int{}, Counters: map[string]podSearchMetrics{}}
	s.visit.Stages = append(s.visit.Stages, detail)
	fmt.Fprintf(os.Stderr, "[search-sustained] %s: %d replicas, %s at %d/s\n", s.visit.Name, s.visit.Replicas, plan.Kind, plan.Rate)
	if err := s.health(); err != nil {
		return arrival.Assessment{}, err
	}
	s.sampleResources(detail)
	before := map[string]podSearchMetrics{}
	for name, base := range s.bases {
		count, err := s.h.searchPodMetrics(base)
		if err != nil {
			return arrival.Assessment{}, err
		}
		before[name] = count
	}
	if err := json.NewEncoder(s.input).Encode(plan); err != nil {
		return arrival.Assessment{}, err
	}
	done := make(chan error, 1)
	go func() { done <- s.readStage(&detail.Pair) }()
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	var healthErr error
	for running := true; running; {
		select {
		case err := <-done:
			if err != nil {
				return arrival.Assessment{}, errors.Join(err, healthErr)
			}
			running = false
		case <-ticker.C:
			if healthErr == nil {
				healthErr = s.health()
				if healthErr != nil {
					_ = s.input.Close()
				} else {
					detail.Samples++
					s.sampleResources(detail)
				}
			}
		}
	}
	if healthErr != nil {
		return arrival.Assessment{}, healthErr
	}
	if err := s.health(); err != nil {
		return arrival.Assessment{}, err
	}
	s.sampleResources(detail)
	detail.Samples += 2
	for name, base := range s.bases {
		count, err := s.h.searchPodMetrics(base)
		if err != nil {
			return arrival.Assessment{}, err
		}
		previous := before[name]
		if count.Success < previous.Success || count.Wait < previous.Wait || count.Canceled < previous.Canceled {
			return arrival.Assessment{}, errors.New("sustained Search counter reset")
		}
		detail.ByPod[name] = count.Success - previous.Success
		detail.Counters[name] = podSearchMetrics{Success: detail.ByPod[name], Wait: count.Wait - previous.Wait, Canceled: count.Canceled - previous.Canceled}
	}
	for _, r := range []arrival.Report{detail.Pair.Work.Report, detail.Pair.Probe} {
		if r.StopReason == arrival.Incorrect {
			return arrival.Assessment{}, errors.New("incorrect Search result during sustained load")
		}
		for _, w := range r.Windows {
			if w.Outcomes[arrival.Incorrect] != 0 {
				return arrival.Assessment{}, errors.New("incorrect Search result during drain")
			}
			for status := range w.HTTP {
				if len(status) >= 3 && (status[:3] == "401" || status[:3] == "403") {
					return arrival.Assessment{}, errors.New("sustained reader lost access")
				}
			}
		}
	}
	a := arrival.Assess(plan, detail.Pair, detail.ByPod, s.visit.Replicas)
	detail.Assessment = a
	fmt.Fprintf(os.Stderr, "[search-sustained] %d replicas %s %d/s: scheduled %d, within 1s %d, missed %d, one=%t combined=%t protective=%t limit=%q\n", s.visit.Replicas, plan.Kind, plan.Rate, a.Scheduled, a.Within1, detail.Pair.Work.Report.Missed, a.OneSecond, a.Combined, a.Protective, a.Limit)
	return a, nil
}

type stageFn func(arrival.Stage) (arrival.Assessment, error)
type visitFn func(int, string, func(stageFn) error) error

func (h *harness) verifySustained(ref *searchReferenceReport, workers []podIdentity) error {
	campaign := &steadyCampaign{Results: map[int]*steadyRates{2: {MaxRPS: h.options.searchMaxRPS[0]}, 3: {MaxRPS: h.options.searchMaxRPS[1]}}}
	ref.Sustained = campaign
	visit := h.searchVisits(ref, workers, &campaign.Visits)
	if n := ref.Settings.QualifyReplicas; n != 0 {
		campaign.QualificationReplicas = n
		campaign.Results = nil
		for i, kind := range []string{"confirm", "confirm", "hold"} {
			err := visit(n, fmt.Sprintf("qualification-%s-%d", kind, i+1), func(s *steadySession) error {
				warm, err := s.stage(arrival.Stage{Kind: "warmup", Rate: 10})
				if err != nil {
					return err
				}
				if !warm.OneSecond || !warm.Combined {
					return errors.New("qualification warm-up failed")
				}
				stage := arrival.Stage{Kind: kind, Rate: ref.Settings.QualifyRPS + 1}
				if _, err := s.stage(stage); err != nil {
					return err
				}
				obs := s.visit.Stages[len(s.visit.Stages)-1]
				err = arrival.QualifyDelivered(stage, obs.Pair, obs.ByPod, n)
				if err != nil {
					obs.QualificationFailure = err.Error()
				}
				return err
			})
			if err != nil {
				return err
			}
		}
		// The hold checks only the first page. Follow its cursor again after drain
		// and verify tenant exclusion against the original seed on this install.
		if err := h.issueTokens(); err != nil {
			return err
		}
		receipt, err := h.readReferencePages(ref.Service)
		if err != nil {
			return err
		}
		if receipt.Digest != ref.Stages[0].Digest {
			return errors.New("reference search page changed after the qualification hold")
		}
		campaign.AfterHold = &receipt
		campaign.Finished = true
		return nil
	}
	err := scheduleSteady(campaign.Results, func(n int, name string, run func(stageFn) error) error {
		return visit(n, name, func(s *steadySession) error { return run(s.stage) })
	})
	campaign.Finished = err == nil
	return err
}

type searchVisitFn func(int, string, func(*steadySession) error) error

// Both timed campaigns use the same artifact, calibrated reader pools, readiness
// and per-Pod preflights. Keep failed visits in the report, including calibration.
func (h *harness) searchVisits(ref *searchReferenceReport, workers []podIdentity, visits *[]*steadyVisit) searchVisitFn {
	system := map[string]string{referenceClient: "", "postgres-0": ""}
	for _, w := range workers {
		system[w.Name] = w.UID
	}
	return func(n int, name string, run func(*steadySession) error) (result error) {
		if err := h.stopPortForwards(); err != nil {
			return err
		}
		defer func() { result = errors.Join(result, h.stopPortForwards()) }()
		if ref.Settings.QualifyReplicas == 0 {
			if err := h.scaleReferenceRole("api", n); err != nil {
				return err
			}
		}
		var apis []podIdentity
		check, cancel := context.WithTimeout(h.ctx, time.Minute)
		defer cancel()
		if err := waitTopology(check, func() (bool, error) {
			var err error
			apis, err = h.pods("api")
			if err != nil || len(apis) != n {
				return false, err
			}
			raw, err := h.kubectl("wait for sustained Service membership", "-n", namespace, "get", "endpointslices", "-l", "kubernetes.io/service-name=catalog", "-o", "json")
			return referenceEndpoints(raw, apis), err
		}); err != nil {
			return err
		}
		v := &steadyVisit{Replicas: n, Name: name}
		*visits = append(*visits, v)
		s := &steadySession{h: h, visit: v, apis: apis, bases: map[string]string{}, system: map[string]string{}}
		for k, id := range system {
			s.system[k] = id
		}
		if err := h.issueTokens(); err != nil {
			return err
		}
		for _, pod := range apis {
			if pod.ImageID != h.report.Images["application"] || !pod.Ready || pod.Restarts != 0 {
				return errors.New("unexpected sustained API image or state")
			}
			s.system[pod.Name] = pod.UID
			f, err := h.startPortForward("pod/"+pod.Name, 8080)
			if err != nil {
				return err
			}
			s.bases[pod.Name] = "http://" + f
			// A newly scaled Pod has no success series until its first allowed read.
			r, err := h.request("POST", s.bases[pod.Name]+"/api/v1/catalog/search", h.tokens["reader"], "", "", map[string]int{"limit": 1}, nil)
			if err != nil || r.Status != 200 {
				return errors.New("sustained counter preflight failed")
			}
		}
		if err := s.health(); err != nil {
			return err
		}
		for k := range system {
			system[k] = s.system[k]
		}
		for attempt := 0; attempt < 2; attempt++ {
			if err := h.issueTokens(); err != nil {
				return err
			}
			if err := s.start(h.ctx, ref.Service, ref.Stages[0].Digest, ref.Stages[0].Load.APIDeadlineMS); err != nil {
				return errors.Join(err, s.close())
			}
			if v.Calibrations[len(v.Calibrations)-1].Calibrated() {
				break
			}
			if err := s.close(); err != nil {
				return err
			}
		}
		defer func() { result = errors.Join(result, s.close()) }()
		if !v.Calibrations[len(v.Calibrations)-1].Calibrated() {
			return errors.New("sustained generator could not calibrate")
		}
		return run(s)
	}
}
