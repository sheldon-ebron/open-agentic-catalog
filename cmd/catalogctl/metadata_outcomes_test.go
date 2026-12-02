// Metadata outcome tests preserve durable acknowledgements and conservative replay/failure classifications.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// TestMetadataAcknowledgementSurvivesCancellationAfterResponse preserves an exact acknowledgement when cancellation races a valid response.
func TestMetadataAcknowledgementSurvivesCancellationAfterResponse(t *testing.T) {
	fixture := metadataTestExecution(t, "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	original := fixture.session.client.Transport
	retained := map[string][]byte{}
	fixture.session.client.Transport = catalogctlRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodGet {
			if revision, found := retained[request.URL.Path]; found {
				return exportTestResponse(revision, http.StatusOK), nil
			}
		}
		response, err := original.RoundTrip(request)
		if err == nil && request.Method == http.MethodPost {
			raw, readErr := io.ReadAll(response.Body)
			if readErr != nil {
				t.Fatal(readErr)
			}
			_ = response.Body.Close()
			fields, found := metadataObject(raw, "revision")
			if !found {
				t.Fatal("controlled command reply has no revision")
			}
			var revision struct {
				ID string `json:"id"`
			}
			if unmarshalErr := json.Unmarshal(fields["revision"], &revision); unmarshalErr != nil || revision.ID == "" {
				t.Fatal("controlled command reply revision", unmarshalErr)
			}
			retained["/api/v1/listing-revisions/"+revision.ID] = fields["revision"]
			response.Body = &metadataCancelAfterClose{ReadCloser: io.NopCloser(bytes.NewReader(raw)), cancel: cancel}
		}
		return response, err
	})
	report, err := executeMetadata(ctx, fixture.session, fixture.plan, &fixture.receipt, fixture.state)
	if err == nil || report.Disposition != "stopped" || report.Stop.ReasonCode != "CANCELLED" || report.Stop.ListingID != "" || report.Items[0].Disposition != "complete" || report.Items[0].CommandState != "acknowledged" || len(fixture.posts) != 1 {
		t.Fatal(report, err, fixture.posts)
	}
	raw, readErr := os.ReadFile(filepath.Join(fixture.state.directory.path, fixture.state.name)) // #nosec G304 -- Invocation-owned receipt verifies post-dispatch durability.
	if readErr != nil {
		t.Fatal(readErr)
	}
	receipt, decodeErr := decodeMetadataReceipt(raw, fixture.plan)
	if decodeErr != nil || receipt.Commands[0].State != "acknowledged" || receipt.Commands[0].Ack == nil {
		t.Fatal("valid acknowledgement was not durable", decodeErr, receipt)
	}
	fixture.fault = "permission"
	report, err = executeMetadata(context.Background(), fixture.session, fixture.plan, &fixture.receipt, fixture.state)
	if err == nil || report.Items[0].Disposition != "complete" || report.Items[1].Disposition != "refused" || len(fixture.posts) != 1 {
		t.Fatal("resume repeated a durably acknowledged command", report, err, fixture.posts)
	}
}

// metadataCancelAfterClose ends the shared invocation after Exchange has accepted the complete response.
type metadataCancelAfterClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (body *metadataCancelAfterClose) Close() error {
	err := body.ReadCloser.Close()
	body.cancel()
	return err
}

// TestMetadataReplayPreconditionFailurePreservesUncertainty does not let a stale ETag prove an earlier original command failed.
func TestMetadataReplayPreconditionFailurePreservesUncertainty(t *testing.T) {
	fixture := metadataTestExecution(t, "response loss")
	if _, err := executeMetadata(context.Background(), fixture.session, fixture.plan, &fixture.receipt, fixture.state); err == nil {
		t.Fatal("response-loss control unexpectedly completed")
	}
	original := fixture.session.client.Transport
	posts := 0
	fixture.session.client.Transport = catalogctlRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodPost {
			return original.RoundTrip(request)
		}
		posts++
		return &http.Response{StatusCode: http.StatusPreconditionFailed, Header: http.Header{"Content-Type": []string{"application/problem+json"}}, Body: io.NopCloser(bytes.NewReader([]byte(`{"code":"PRECONDITION_FAILED"}`))), Request: request}, nil
	})
	report, err := executeMetadata(context.Background(), fixture.session, fixture.plan, &fixture.receipt, fixture.state)
	if err == nil || posts != 1 || report.Disposition != "uncertain" || report.Items[0].Disposition != "uncertain" || report.Items[0].CommandState != "uncertain" || fixture.receipt.Commands[0].State != "uncertain" || report.Items[1].Disposition != "not_processed" {
		t.Fatal(report, err, posts)
	}
}

// TestMetadataStoredFailureStopsBeforePreflight keeps terminal historical failure distinct from current permission loss.
func TestMetadataStoredFailureStopsBeforePreflight(t *testing.T) {
	fixture := metadataTestExecution(t, "response loss")
	if _, err := executeMetadata(context.Background(), fixture.session, fixture.plan, &fixture.receipt, fixture.state); err == nil {
		t.Fatal("response-loss control unexpectedly completed")
	}
	fixture.receipt.Commands[0].State = "failed"
	if err := fixture.state.save(context.Background(), fixture.receipt, fixture.plan); err != nil {
		t.Fatal(err)
	}
	fixture.fault = "permission"
	original := fixture.session.client.Transport
	calls := 0
	fixture.session.client.Transport = catalogctlRoundTripFunc(func(request *http.Request) (*http.Response, error) { calls++; return original.RoundTrip(request) })
	report, err := executeMetadata(context.Background(), fixture.session, fixture.plan, &fixture.receipt, fixture.state)
	if err == nil || calls != 0 || report.Disposition != "stopped" || report.Items[0].Disposition != "failed" || report.Items[0].CommandState != "failed" || report.Stop.ReasonCode != "COMMAND_FAILED" || report.Items[1].Disposition != "not_processed" {
		t.Fatal(report, err, calls)
	}
}
