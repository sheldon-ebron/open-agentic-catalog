// Metadata reports retain uncertainty, exact enum counts and cancellation attribution without private inputs.
package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// TestMetadataReportHistoryAndCancellation keeps historical state separate from current verification.
func TestMetadataReportHistoryAndCancellation(t *testing.T) {
	f := metadataTestExecution(t, "response loss")
	_, _ = executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	report, err := executeMetadata(ctx, f.session, f.plan, &f.receipt, f.state)
	if err == nil || report.Disposition != "uncertain" || report.Items[0].Disposition != "uncertain" || report.Stop.ListingID != "" || report.Stop.ReasonCode != "CANCELLED" {
		t.Fatal(report, err)
	}
	raw, err := encodeMetadataExecutionReport(report)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	var stop map[string]json.RawMessage
	_ = json.Unmarshal(fields["stop"], &stop)
	if _, present := stop["listingId"]; present {
		t.Fatal("invented active item between work", string(raw))
	}
	total := 0
	for _, count := range report.Summary.Counts {
		total += count
	}
	if len(report.Summary.Counts) != 6 || total != 3 {
		t.Fatal(report.Summary)
	}
}

// TestMetadataReportBound includes the final newline and never silently drops outcomes to fit.
func TestMetadataReportBound(t *testing.T) {
	report := metadataExecutionReport{Format: 1, Items: []metadataExecutionItem{{ListingID: strings.Repeat("x", metadataMaxExecutionReportBytes), Disposition: "refused"}}}
	if _, err := encodeMetadataExecutionReport(report); err == nil {
		t.Fatal("oversized report admitted")
	}
	report.Items[0].ListingID = metadataTestID(1)
	report.Items[0].Disposition = "complete"
	report.Stop = &metadataExecutionStop{ReasonCode: "CANCELLED"}
	raw, err := encodeMetadataExecutionReport(report)
	if err != nil || !strings.Contains(string(raw), `"disposition":"stopped"`) {
		t.Fatal(string(raw), err)
	}
}
