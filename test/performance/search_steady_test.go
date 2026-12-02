package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/test/performance/arrival"
)

func TestSteadyPhaseKeepsIndependentWallWindowsAndDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		read := func(ctx context.Context) arrival.Response {
			wait := time.Millisecond
			time.Sleep(wait)
			return arrival.Response{Outcome: arrival.Correct, Received: time.Now(), ConnectionWait: &wait}
		}
		pair, err := runSteadyPhase(t.Context(), arrival.Stage{Kind: "sweep", Rate: 20}, 12*time.Second, read, read)
		a := arrival.Assess(arrival.Stage{Kind: "sweep", Rate: 20}, pair, map[string]int{"a": 1200, "b": 1320}, 2)
		if err != nil || !a.OneSecond || !a.Combined || a.Scheduled != 2400 || pair.Probe.Correct != 120 || pair.Work.Report.CorrectLatency.P99MS != 1 {
			t.Fatalf("invalid result %v %+v", err, a)
		}
	})
}

func TestSteadyClientCannotEmitAReceiptWithoutOwnedInputs(t *testing.T) {
	for _, raw := range []string{"", strings.Repeat("x", 17<<10), `{"reader":"fixture","address":"127.0.0.1:8080"}` + "\n"} {
		var out bytes.Buffer
		if err := runSteadyClient(t.Context(), strings.NewReader(raw), &out); err == nil || out.Len() != 0 {
			t.Fatalf("invalid supervisor input emitted a receipt: %v %q", err, out.String())
		}
	}
	// The host can disappear while the client is still waiting for its credential.
	input, writer := io.Pipe()
	t.Cleanup(func() { _ = writer.Close() })
	t.Cleanup(func() { _ = input.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out bytes.Buffer
	if err := runSteadyClient(ctx, input, &out); !errors.Is(err, context.Canceled) || out.Len() != 0 {
		t.Fatalf("lost supervisor: %v, %q", err, out.String())
	}
}

func TestQualificationHoldCompletesUnderClientReceiptLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stage := arrival.Stage{Kind: "hold", Rate: arrival.QualificationRate}
		read := func(context.Context) arrival.Response {
			var wait time.Duration
			time.Sleep(time.Millisecond)
			return arrival.Response{Outcome: arrival.Correct, Received: time.Now(), ConnectionWait: &wait}
		}
		pair, err := runSteadyPhase(t.Context(), stage, 12*time.Second, read, read)
		if err != nil {
			t.Fatal(err)
		}
		if pair.Work.Report.Correct != 91800 || pair.Probe.Correct != 1800 || len(pair.Work.Report.Windows) != 30 {
			t.Fatal("incomplete hold")
		}
		if err := arrival.QualifyDelivered(stage, pair, map[string]int{"a": 46800, "b": 46800}, 2); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(pair)
		if err != nil || len(raw)+1 >= 2<<20 {
			t.Fatalf("supervisor receipt %d bytes: %v", len(raw), err)
		}
		t.Logf("full 30-minute simulated schedule receipt: %d bytes", len(raw)+1)
	})
}
