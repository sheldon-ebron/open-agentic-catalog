// Metadata replay tests enforce original-attempt deadlines and parent-context bounds.
package main

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// TestMetadataRecoveryRequestCannotOutliveOriginalWindow bounds each replay by the saved attempt, not a fresh invocation budget.
func TestMetadataRecoveryRequestCannotOutliveOriginalWindow(t *testing.T) {
	fixture := metadataTestExecution(t, "response loss")
	if _, err := executeMetadata(context.Background(), fixture.session, fixture.plan, &fixture.receipt, fixture.state); err == nil {
		t.Fatal("valid response-loss control was not uncertain")
	}
	first := time.Now().UTC().Add(-(23*time.Hour + 58*time.Minute))
	fixture.receipt.Commands[0].FirstAttempt = first
	if err := fixture.state.save(context.Background(), fixture.receipt, fixture.plan); err != nil {
		t.Fatal(err)
	}
	fixture.fault = ""
	original := fixture.session.client.Transport
	replayed := false
	fixture.session.client.Transport = catalogctlRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodPost && request.Header.Get("Idempotency-Key") == fixture.receipt.Commands[0].Key {
			replayed = true
			deadline, present := request.Context().Deadline()
			cutoff := first.Add(23*time.Hour + 59*time.Minute)
			if !present || !deadline.Equal(cutoff) {
				t.Fatalf("original replay cutoff was not enforced: deadline=%v present=%v want=%v", deadline, present, cutoff)
			}
		}
		return original.RoundTrip(request)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	report, err := executeMetadata(ctx, fixture.session, fixture.plan, &fixture.receipt, fixture.state)
	if err != nil || report.Disposition != "complete" || !replayed || !fixture.receipt.Commands[0].FirstAttempt.Equal(first) {
		t.Fatal(report, err, replayed)
	}
}

// TestMetadataMutationContextRefusesUnsafeAgeAndHonorsParent retains the shared replay boundary and a shorter invocation deadline.
func TestMetadataMutationContextRefusesUnsafeAgeAndHonorsParent(t *testing.T) {
	now := time.Now().UTC()
	if importReplayAllowed(now, now.Add(metadataReplayWindow)) || !importReplayAllowed(now, now.Add(metadataReplayWindow-time.Nanosecond)) {
		t.Fatal("metadata cutoff drifted from the existing strict replay rule")
	}
	for _, first := range []time.Time{{}, now.Add(time.Hour), now.Add(-metadataReplayWindow), now.Add(-24 * time.Hour)} {
		commandCtx, cancel, err := metadataMutationContext(context.Background(), first)
		if cancel != nil {
			cancel()
		}
		if err == nil || commandCtx != nil {
			t.Fatal("unsafe original attempt admitted", first)
		}
	}
	first := now.Add(-metadataReplayWindow + time.Minute)
	parentDeadline := now.Add(30 * time.Second)
	parent, cancelParent := context.WithDeadline(t.Context(), parentDeadline)
	defer cancelParent()
	commandCtx, cancel, err := metadataMutationContext(parent, first)
	if err != nil {
		t.Fatal("valid control", err)
	}
	defer cancel()
	deadline, ok := commandCtx.Deadline()
	if !ok || !deadline.Equal(parentDeadline) {
		t.Fatal("original cutoff extended the shorter invocation deadline", deadline, ok)
	}
	cancelled, cancelParent := context.WithCancel(t.Context())
	cancelParent()
	commandCtx, cancel, err = metadataMutationContext(cancelled, first)
	if cancel != nil {
		cancel()
	}
	if err == nil || commandCtx != nil {
		t.Fatal("cancelled invocation acquired a live mutation context")
	}
}
