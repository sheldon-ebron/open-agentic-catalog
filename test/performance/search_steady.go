package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/test/performance/arrival"
)

// The sustained client represents 32 independent keep-alive readers. Each
// obtains its connections through the ClusterIP and keeps them across stages.
func steadyReaders(deadline time.Duration, url, token string, match func([]byte) bool, readers, connections int) (func(context.Context) arrival.Response, func()) {
	clients := make([]*http.Client, readers)
	exchanges := make([]func(context.Context) arrival.Response, readers)
	for i := range clients {
		clients[i] = boundedHTTPPool(deadline, deadline, connections)
		clients[i].CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		exchanges[i] = loadExchange(clients[i], url, token, match)
	}
	var next atomic.Uint64
	read := func(ctx context.Context) arrival.Response {
		i := next.Add(1) - 1
		return exchanges[i%uint64(len(exchanges))](ctx)
	}
	closeAll := func() {
		for _, c := range clients {
			c.CloseIdleConnections()
		}
	}
	return read, closeAll
}

func runSteadyPhase(ctx context.Context, stage arrival.Stage, deadline time.Duration, workload, probe func(context.Context) arrival.Response) (arrival.StageResult, error) {
	config, err := stage.Config()
	if err != nil {
		return arrival.StageResult{}, err
	}
	group := arrival.NewGroup()
	probeConfig := arrival.Config{WindowSeconds: config.WindowSeconds, InFlight: 1, Phases: []arrival.Phase{{Name: "independent-probe", Rate: 1, Seconds: config.Phases[0].Seconds}}}
	origin := time.Now().Add(100 * time.Millisecond)
	var pair arrival.StageResult
	var workers sync.WaitGroup
	var probeErr error
	workers.Go(func() { pair.Probe, probeErr = group.Run(ctx, probeConfig, deadline, origin, probe) })
	before := readClientCPU()
	pair.Work.Report, err = group.RunSustained(ctx, stage, deadline, origin, workload)
	workers.Wait()
	pair.Work.CPU = clientCPUDelta(before, readClientCPU())
	return pair, errors.Join(err, probeErr)
}

func runSteadyClient(ctx context.Context, input io.Reader, output io.Writer) error {
	// EOF from the owning supervisor also cancels an active measurement.
	ctx, cancel := context.WithTimeout(ctx, 40*time.Minute)
	defer cancel()
	lines := make(chan []byte)
	go func() {
		defer close(lines)
		defer cancel()
		scanner := bufio.NewScanner(input)
		scanner.Buffer(make([]byte, 1024), 16<<10)
		for scanner.Scan() {
			line := bytes.Clone(scanner.Bytes())
			select {
			case lines <- line:
			case <-ctx.Done():
				return
			}
		}
	}()
	var first []byte
	select {
	case first = <-lines:
	case <-ctx.Done():
		return ctx.Err()
	}
	in, api, err := parseLoadInput(bytes.NewReader(first))
	if err != nil {
		return err
	}
	deadline := api + 2*time.Second
	client := boundedHTTPClient(deadline, deadline)
	defer client.CloseIdleConnections()
	q, _, _ := (&scaleProfile{Case: "common", Items: 1000}).query()
	body, err := referenceSearch(ctx, client, in.Address, in.Reader, q)
	if err != nil {
		return err
	}
	match, err := loadPageMatcher(body, in.Digest)
	if err != nil {
		return err
	}
	const readers = 32
	qualification, err := calibrateReaders(ctx, api, body, match, readers)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(output)
	if err = enc.Encode(qualification); err != nil || !qualification.Calibrated() {
		return err
	}
	return serveSteadyStages(ctx, lines, enc, deadline, "http://"+in.Address+"/api/v1/catalog/search", in.Reader, match, readers)
}
func serveSteadyStages(ctx context.Context, lines <-chan []byte, enc *json.Encoder, deadline time.Duration, endpoint, token string, match func([]byte) bool, readers int) error {
	workload, closeWork := steadyReaders(deadline, endpoint, token, match, readers, arrival.Connections/readers)
	defer closeWork()
	probe, closeProbe := steadyReaders(deadline, endpoint, token, match, 1, 1)
	defer closeProbe()
	var budget arrival.Budget
	for {
		select {
		case <-ctx.Done():
			return nil
		case line, ok := <-lines:
			if !ok {
				return nil
			}
			var stage arrival.Stage
			if decodeScale(line, &stage) != nil {
				return errors.New("invalid sustained stage input")
			}
			if err := budget.Reserve(stage); err != nil {
				return err
			}
			if stage.Kind == "spike" {
				// One continuous bounded trial per visit. A new visit must pass calibration.
				before := readClientCPU()
				trial, err := arrival.RunSpike(ctx, deadline, time.Now().Add(100*time.Millisecond), workload, probe)
				if err != nil {
					return err
				}
				trial.Work.CPU = clientCPUDelta(before, readClientCPU())
				return enc.Encode(trial)
			}
			pair, e := runSteadyPhase(ctx, stage, deadline, workload, probe)
			if e != nil {
				return e
			}
			if err := enc.Encode(pair); err != nil || stage.Kind == "hold" {
				return err
			}
		}
	}
}
func calibrateReaders(ctx context.Context, api time.Duration, body []byte, match func([]byte) bool, readers int) (arrival.Qualification, error) {
	deadline := api + 2*time.Second
	const path = "/api/v1/catalog/search"
	var seen atomic.Int64
	calibration := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path || r.Method != http.MethodPost || r.Header.Get("Authorization") != "" {
			http.Error(w, "invalid calibration", http.StatusBadRequest)
			return
		}
		seen.Add(1)
		_, _ = w.Write(body)
	}))
	exchange, closeCal := steadyReaders(deadline, calibration.URL+path, "", match, readers, arrival.Connections/readers)
	defer calibration.Close()
	defer closeCal()
	// Establish the independent keep-alive connections before timing the steady
	// driver. Disclose these loopback reads separately from scheduled arrivals.
	warm := 0
	if readers > 1 {
		for range readers {
			if exchange(ctx).Outcome != arrival.Correct {
				return arrival.Qualification{}, errors.New("sustained calibration warm-up failed")
			}
		}
		warm = int(seen.Swap(0))
	}
	before := readClientCPU()
	cal, err := arrival.NewGroup().Run(ctx, arrival.CalibrationSchedule(), deadline, time.Now().Add(100*time.Millisecond), exchange)
	cpu := clientCPUDelta(before, readClientCPU())
	if err != nil {
		return arrival.Qualification{}, err
	}
	return arrival.Qualification{Calibration: arrival.Trial{Report: cal, CPU: cpu}, CalibrationPeerRequests: int(seen.Load()), CalibrationWarmup: warm, Connections: arrival.Connections, APIDeadlineMS: api.Milliseconds(), ClientDeadlineMS: deadline.Milliseconds()}, nil
}
