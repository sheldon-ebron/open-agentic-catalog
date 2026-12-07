// Metadata execution reports separate current verification outcomes from historical command evidence.
package main

import (
	"encoding/json"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/safeerr"
)

const metadataMaxExecutionReportBytes = 1 << 20

type metadataExecutionItem struct {
	ListingID         string `json:"listingId"`
	Disposition       string `json:"disposition"`
	CommandState      string `json:"commandState,omitempty"`
	ListingRevisionID string `json:"listingRevisionId,omitempty"`
}

type metadataExecutionStop struct {
	ReasonCode string `json:"reasonCode"`
	ListingID  string `json:"listingId,omitempty"`
}

type metadataExecutionReport struct {
	Format      int    `json:"format"`
	Disposition string `json:"disposition"`
	Summary     struct {
		Selected int            `json:"selected"`
		Counts   map[string]int `json:"counts"`
	} `json:"summary"`
	Items []metadataExecutionItem `json:"items"`
	Stop  *metadataExecutionStop  `json:"stop,omitempty"`
}

// newMetadataExecutionReport exposes only validated history; unvisited no-ops are not verified.
func newMetadataExecutionReport(plan metadataPlanFile, receipt metadataReceipt) metadataExecutionReport {
	report := metadataExecutionReport{Format: 1, Items: []metadataExecutionItem{}}
	commands := map[string]metadataCommandRecord{}
	for _, command := range receipt.Commands {
		commands[command.ListingID] = command
	}
	for _, item := range plan.Plan.Items {
		result := metadataExecutionItem{ListingID: item.ListingID, Disposition: "not_processed"}
		if command, ok := commands[item.ListingID]; ok {
			result.CommandState = command.State
			if command.State == "inflight" || command.State == "uncertain" {
				result.Disposition = "uncertain"
			}
		}
		report.Items = append(report.Items, result)
	}
	return report
}

// summarize derives all enum counts and uncertainty precedence from the final ordered outcomes.
func (report *metadataExecutionReport) summarize() {
	counts := map[string]int{"complete": 0, "no_op": 0, "uncertain": 0, "failed": 0, "refused": 0, "not_processed": 0}
	for _, item := range report.Items {
		counts[item.Disposition]++
	}
	report.Summary.Selected = len(report.Items)
	report.Summary.Counts = counts
	report.Disposition = "stopped"
	if counts["uncertain"] > 0 {
		report.Disposition = "uncertain"
	} else if counts["complete"]+counts["no_op"] == len(report.Items) && report.Stop == nil {
		report.Disposition = "complete"
	}
}

// encodeMetadataExecutionReport checks the complete newline-terminated report without truncation.
func encodeMetadataExecutionReport(report metadataExecutionReport) ([]byte, error) {
	report.summarize()
	raw, err := json.Marshal(report)
	if err != nil || len(raw)+1 > metadataMaxExecutionReportBytes {
		return nil, safeerr.New("metadata: cannot encode bounded execution report")
	}
	return append(raw, '\n'), nil
}
