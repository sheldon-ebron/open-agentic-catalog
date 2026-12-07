// Metadata execution tests use controlled transport and real private persistence without listeners.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
)

type metadataExecutionFixture struct {
	plan    metadataPlanFile
	receipt metadataReceipt
	state   *metadataStateFile
	session *remoteSession
	posts   []string
	bodies  [][]byte
	fault   string
	cancel  context.CancelFunc
}

// metadataTestExecution previews synthetic exact candidates, then owns a private receipt and scripted command replies.
func metadataTestExecution(t *testing.T, fault string) *metadataExecutionFixture {
	t.Helper()
	preview, _, ids := metadataTestSession(t, "")
	plan, err := previewMetadata(context.Background(), preview, ids, metadataTestPlan(t).Operation)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := encodeMetadataPlan(plan)
	frozen, err := decodeMetadataPlan(raw)
	if err != nil {
		t.Fatal(err)
	}
	_, path, statePath := metadataTestWorkflow(t)
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	state, err := openMetadataState(statePath, path, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(state.close)
	receipt, err := newMetadataReceipt(frozen, "../plans/plan.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = state.save(context.Background(), receipt, frozen); err != nil {
		t.Fatal(err)
	}
	f := &metadataExecutionFixture{plan: frozen, receipt: receipt, state: state, fault: fault}
	listings, revisions := metadataTestCandidates(t)
	f.session = &remoteSession{origin: plan.Origin, token: "snapshot-token", client: &http.Client{Transport: catalogctlRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer snapshot-token" || r.URL.Host != "catalog.example" {
			t.Fatal("authority/origin drift")
		}
		var value any
		etag := ""
		status := 200
		switch {
		case r.URL.Path == "/api/v1/me":
			p := plan.Principal
			permissions := []string{"resource.read", "resource.read_content", "resource.edit"}
			scopes := []string{"catalog.read", "catalog.write"}
			ns := listings[0].NamespaceID
			if f.fault == "permission" {
				permissions = permissions[:2]
			}
			if f.fault == "scope" {
				scopes = scopes[:1]
			}
			if f.fault == "identity" {
				p.Subject = "different"
			}
			if f.fault == "namespace" {
				ns = metadataTestID(999)
			}
			value = map[string]any{"tenantId": p.TenantID, "realmId": p.RealmID, "membershipId": p.MembershipID, "subject": p.Subject, "scopeEnforcement": true, "scopes": scopes, "permissions": []string{}, "namespaceGrants": []any{map[string]any{"namespaceId": ns, "permissions": permissions}}}
		case r.URL.Path == "/api/v1/capabilities":
			budget := metadataMaxRequestBytes
			if f.fault == "budget" {
				budget = 1
			}
			value = map[string]any{"limits": map[string]any{"requestBodyBytes": budget}}
			if f.fault == "inflight save" {
				_ = os.WriteFile(statePath, []byte("external edit"), 0600)
			}
		default:
			found := false
			for i, l := range listings {
				item := f.plan.Plan.Items[i]
				if r.Method == http.MethodPost && r.URL.Path == metadataRevisionPath(l.ID) {
					found = true
					status = 201
					body, _ := io.ReadAll(r.Body)
					f.posts = append(f.posts, r.Header.Get("Idempotency-Key"))
					f.bodies = append(f.bodies, body)
					if r.Header.Get("If-Match") != `"rev-7"` || r.Header.Get("Idempotency-Key") != f.receipt.Commands[i].Key {
						t.Fatal("lost original binding")
					}
					disk, err := os.ReadFile(statePath) // #nosec G304 -- Invocation-owned private receipt path.
					if err != nil {
						t.Fatal(err)
					}
					saved, err := decodeMetadataReceipt(disk, f.plan)
					if err != nil || saved.Commands[i].State != "inflight" || saved.Commands[i].BodyDigest != importDigest(body) {
						t.Fatal("POST before durable intent", err)
					}
					if f.fault == "response loss" {
						return nil, errors.New("synthetic lost response")
					}
					request := item.ProposedRequest
					rev := catalog.ListingRevision{ID: metadataTestID(800 + i), TenantID: l.TenantID, ListingID: l.ID, VersionRevisionID: request.VersionRevisionID, DisplayName: request.DisplayName, Description: request.Description, Tags: request.Tags, Categories: request.Categories, RepresentativeQueries: request.RepresentativeQueries, PublisherID: request.PublisherID, DocumentationURL: request.DocumentationURL, SupportURL: request.SupportURL, License: request.License, TermsURL: request.TermsURL, Visibility: request.Visibility, Relationships: request.Relationships, Extensions: request.Extensions}
					if f.fault == "wrong metadata" {
						rev.Description = "wrong"
					}
					metadataTestBindDigest(t, &rev)
					if f.fault == "wrong candidate" {
						rev.ID = item.Base.CandidateRevisionID
					}
					l.CandidateRevisionID = rev.ID
					l.Revision = 8
					etag = `"rev-8"`
					if f.fault == "wrong revision" {
						l.Revision = 7
						etag = `"rev-7"`
					}
					if f.fault == "wrong parent" {
						l.ResourceID = metadataTestID(999)
					}
					if f.fault == "wrong etag" {
						etag = `"rev-9"`
					}
					value = map[string]any{"listing": l, "revision": rev}
					if f.fault == "ack save" {
						_ = os.WriteFile(statePath, []byte("external edit"), 0600)
					}
					if f.fault == "cancel after POST" && f.cancel != nil {
						f.cancel()
					}
				}
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/catalog-listings/"+l.ID {
					found = true
					if f.fault == "stale" {
						l.Revision = 8
					}
					etag = fmt.Sprintf(`"rev-%d"`, l.Revision)
					value = l
				}
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/listing-revisions/"+revisions[i].ID {
					found = true
					value = revisions[i]
				}
			}
			if !found {
				t.Fatal("unexpected request", r.Method, r.URL)
			}
		}
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		header := http.Header{"Content-Type": []string{"application/json"}}
		if etag != "" {
			header.Set("ETag", etag)
		}
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(bytes.NewReader(raw)), Request: r}, nil
	})}}
	return f
}

// TestMetadataExecuteABC requires two independent POSTs and a freshly verified no-op, with exact persisted results.
func TestMetadataExecuteABC(t *testing.T) {
	f := metadataTestExecution(t, "")
	report, err := executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
	if err != nil || report.Disposition != "complete" || len(f.posts) != 2 || f.posts[0] == f.posts[1] {
		t.Fatal(report, err, f.posts)
	}
	if report.Items[2].Disposition != "no_op" || report.Items[2].CommandState != "" || report.Summary.Counts["complete"] != 2 || report.Summary.Counts["no_op"] != 1 {
		t.Fatal(report)
	}
	for i, body := range f.bodies {
		expected, err := json.Marshal(f.plan.Plan.Items[i].ProposedRequest)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(body, expected) || !bytes.Contains(body, []byte("9007199254740993")) {
			t.Fatal("frozen input changed", string(body))
		}
	}
	raw, _ := os.ReadFile(f.state.directory.path + "/" + f.state.name)
	saved, err := decodeMetadataReceipt(raw, f.plan)
	if err != nil || saved.Commands[1].Ack == nil {
		t.Fatal(saved, err)
	}
	encoded, err := encodeMetadataExecutionReport(report)
	if err != nil || bytes.Contains(encoded, []byte("Private name")) || bytes.Contains(encoded, []byte(f.posts[0])) {
		t.Fatal("report leak", string(encoded), err)
	}
}

// TestMetadataExecutionStopBarrier refuses before dispatch or stops on unresolved effects without touching later items.
func TestMetadataExecutionStopBarrier(t *testing.T) {
	for _, fault := range []string{"permission", "scope", "identity", "namespace", "budget", "stale", "inflight save", "response loss", "wrong parent", "wrong metadata", "wrong etag", "wrong revision", "wrong candidate", "ack save", "cancel after POST"} {
		t.Run(fault, func(t *testing.T) {
			f := metadataTestExecution(t, fault)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.cancel = cancel
			report, err := executeMetadata(ctx, f.session, f.plan, &f.receipt, f.state)
			dispatched := fault == "response loss" || strings.HasPrefix(fault, "wrong ") || fault == "ack save" || fault == "cancel after POST"
			want := "stopped"
			if dispatched {
				want = "uncertain"
			}
			if err == nil || report.Disposition != want || len(f.posts) != map[bool]int{false: 0, true: 1}[dispatched] || report.Items[1].Disposition != "not_processed" || report.Items[2].Disposition != "not_processed" {
				t.Fatal(report, err, f.posts)
			}
			if fault == "cancel after POST" && report.Stop.ReasonCode != "CANCELLED" {
				t.Fatal(report.Stop)
			}
		})
	}
}

// TestMetadataAcknowledgementRequiresSuccessor refuses a stale Listing transition and a reused base candidate ID.
func TestMetadataAcknowledgementRequiresSuccessor(t *testing.T) {
	for _, fault := range []string{"wrong revision", "wrong candidate"} {
		t.Run(fault, func(t *testing.T) {
			f := metadataTestExecution(t, fault)
			key := f.receipt.Commands[0].Key
			report, err := executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
			raw, readErr := os.ReadFile(f.state.directory.path + "/" + f.state.name)
			if readErr != nil {
				t.Fatal(readErr)
			}
			saved, decodeErr := decodeMetadataReceipt(raw, f.plan)
			if err == nil || decodeErr != nil || report.Disposition != "uncertain" || len(f.posts) != 1 || f.posts[0] != key {
				t.Fatal(report, err, decodeErr, f.posts)
			}
			if saved.Commands[0].State != "uncertain" || saved.Commands[0].Key != key || saved.Commands[0].Ack != nil || report.Items[1].Disposition != "not_processed" {
				t.Fatal(saved.Commands[0], report)
			}
		})
	}
}

// TestMetadataOriginalRecovery preserves key/body/ETag/time and does not infer success from current metadata.
func TestMetadataOriginalRecovery(t *testing.T) {
	f := metadataTestExecution(t, "response loss")
	_, err := executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
	if err == nil {
		t.Fatal("loss accepted")
	}
	original := f.receipt.Commands[0]
	f.fault = ""
	report, err := executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
	if err != nil || report.Disposition != "complete" || len(f.posts) != 3 || f.posts[0] != f.posts[1] || !bytes.Equal(f.bodies[0], f.bodies[1]) || f.receipt.Commands[0].FirstAttempt != original.FirstAttempt {
		t.Fatal(report, err, f.posts)
	}
}

// TestMetadataReplayRefusal retains unresolved evidence even when current admission prevents recovery.
func TestMetadataReplayRefusal(t *testing.T) {
	for _, fault := range []string{"permission", "expired", "future", "failed"} {
		t.Run(fault, func(t *testing.T) {
			f := metadataTestExecution(t, "response loss")
			_, _ = executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
			f.fault = fault
			command := &f.receipt.Commands[0]
			if fault == "expired" {
				command.FirstAttempt = time.Now().Add(-24 * time.Hour)
			}
			if fault == "future" {
				command.FirstAttempt = time.Now().Add(time.Hour)
			}
			if fault == "failed" {
				command.State = "failed"
			}
			if err := f.state.save(context.Background(), f.receipt, f.plan); err != nil {
				t.Fatal(err)
			}
			report, err := executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
			expected := "uncertain"
			if fault == "failed" {
				expected = "stopped"
			}
			if err == nil || report.Disposition != expected || len(f.posts) != 1 {
				t.Fatal(report, err, f.posts)
			}
		})
	}
}

// TestMetadataPartialReportKeepsAcknowledgedPrefix separates a completed command from the next unresolved mutation.
func TestMetadataPartialReportKeepsAcknowledgedPrefix(t *testing.T) {
	f := metadataTestExecution(t, "")
	original := f.session.client.Transport
	posts := 0
	f.session.client.Transport = catalogctlRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			posts++
			if posts == 2 {
				return nil, errors.New("second command response unavailable")
			}
		}
		return original.RoundTrip(r)
	})
	report, err := executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
	if err == nil || report.Disposition != "uncertain" || report.Items[0].Disposition != "complete" || report.Items[0].CommandState != "acknowledged" || report.Items[1].Disposition != "uncertain" || report.Items[2].Disposition != "not_processed" || report.Summary.Counts["complete"] != 1 || report.Summary.Counts["uncertain"] != 1 || report.Summary.Counts["not_processed"] != 1 {
		t.Fatal(report, err)
	}
	if f.receipt.Commands[0].Ack == nil || f.receipt.Commands[1].State != "uncertain" {
		t.Fatal(f.receipt)
	}
}

// TestMetadataStructuredRefusalDoesNotTrustStatus keeps pending and malformed errors unresolved.
func TestMetadataStructuredRefusalDoesNotTrustStatus(t *testing.T) {
	for _, test := range []struct {
		name              string
		status            int
		code, media, want string
	}{
		{"definitive precondition", 412, "PRECONDITION_FAILED", "application/problem+json", "failed"},
		{"invalid preserved reference", 400, "INVALID_ARGUMENT", "application/problem+json", "failed"},
		{"listing validation refusal", 422, "VALIDATION_FAILED", "application/problem+json", "failed"},
		{"definitive Listing conflict", 409, "CONFLICT", "application/problem+json", "failed"},
		{"idempotency key conflict", 409, "IDEMPOTENCY_KEY_REUSED", "application/problem+json", "uncertain"},
		{"untrusted precondition", 412, "PRECONDITION_FAILED", "text/html", "uncertain"},
		{"unsupported code", 412, "UNSUPPORTED_FAILURE", "application/problem+json", "uncertain"},
		{"pending or repair", 503, "DEPENDENCY_UNAVAILABLE", "application/problem+json", "uncertain"},
		{"permission denied", 403, "FORBIDDEN", "application/problem+json", "uncertain"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := metadataTestExecution(t, "")
			original := f.session.client.Transport
			posts := 0
			f.session.client.Transport = catalogctlRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost {
					return original.RoundTrip(r)
				}
				posts++
				return &http.Response{StatusCode: test.status, Header: http.Header{"Content-Type": []string{test.media}, "Retry-After": []string{"1"}}, Body: io.NopCloser(strings.NewReader(`{"code":"` + test.code + `","detail":"PRIVATE_ERROR_SENTINEL"}`)), Request: r}, nil
			})
			report, err := executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
			if err == nil || posts != 1 || report.Items[0].Disposition != test.want || f.receipt.Commands[0].State != test.want || report.Items[1].Disposition != "not_processed" {
				t.Fatal(report, err, posts)
			}
			wantReason := "COMMAND_UNACKNOWLEDGED"
			if test.want == "failed" {
				wantReason = "COMMAND_FAILED"
			}
			if report.Stop == nil || report.Stop.ReasonCode != wantReason {
				t.Fatal("unexpected command outcome reason", report.Stop)
			}
			raw, _ := encodeMetadataExecutionReport(report)
			if bytes.Contains(raw, []byte("PRIVATE_ERROR_SENTINEL")) {
				t.Fatal("API diagnostics leaked")
			}
		})
	}
}

// TestMetadataChangedReplayAdmissionCannotEraseUncertainty retains evidence after a current replay refusal.
func TestMetadataChangedReplayAdmissionCannotEraseUncertainty(t *testing.T) {
	for _, refusal := range []struct {
		status int
		code   string
	}{
		{http.StatusBadRequest, "INVALID_ARGUMENT"},
		{http.StatusConflict, "CONFLICT"},
	} {
		t.Run(refusal.code, func(t *testing.T) {
			f := metadataTestExecution(t, "response loss")
			first, err := executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
			if err == nil || first.Disposition != "uncertain" {
				t.Fatal(first, err)
			}
			original := f.session.client.Transport
			posts := 0
			f.session.client.Transport = catalogctlRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost {
					return original.RoundTrip(r)
				}
				posts++
				return &http.Response{StatusCode: refusal.status, Header: http.Header{"Content-Type": []string{"application/problem+json"}}, Body: io.NopCloser(strings.NewReader(`{"code":"` + refusal.code + `"}`)), Request: r}, nil
			})
			report, err := executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
			if err == nil || posts != 1 || report.Disposition != "uncertain" || f.receipt.Commands[0].State != "uncertain" {
				t.Fatal(report, err, posts)
			}
		})
	}
}

// TestMetadataAcknowledgedExactReadAndRefusal never resends or requires acknowledged results to remain current candidates.
func TestMetadataAcknowledgedExactReadAndRefusal(t *testing.T) {
	f := metadataTestExecution(t, "")
	original := f.session.client.Transport
	retained := map[string][]byte{}
	f.session.client.Transport = catalogctlRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		response, err := original.RoundTrip(r)
		if err != nil || r.Method != http.MethodPost {
			return response, err
		}
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		fields, ok := metadataObject(body, "revision")
		if !ok {
			t.Fatal("fixture response missing revision")
		}
		var revision catalog.ListingRevision
		if err = json.Unmarshal(fields["revision"], &revision); err != nil {
			t.Fatal(err)
		}
		retained[revision.ID] = fields["revision"]
		response.Body = io.NopCloser(bytes.NewReader(body))
		return response, nil
	})
	if _, err := executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state); err != nil {
		t.Fatal(err)
	}
	// Acknowledgements older than replay expiry still need reads only, not edit authority.
	for i := range f.receipt.Commands {
		f.receipt.Commands[i].FirstAttempt = time.Now().Add(-48 * time.Hour)
	}
	if err := f.state.save(context.Background(), f.receipt, f.plan); err != nil {
		t.Fatal(err)
	}
	f.fault = "permission"
	corrupt := false
	f.session.client.Transport = catalogctlRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			t.Fatal("acknowledgement replayed")
		}
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/listing-revisions/")
		if raw, ok := retained[id]; ok {
			if corrupt {
				raw = bytes.Replace(raw, []byte("Preserved description"), []byte("Different description"), 1)
			}
			return exportTestResponse(raw, http.StatusOK), nil
		}
		return original.RoundTrip(r)
	})
	report, err := executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
	if err != nil || report.Disposition != "complete" || len(f.posts) != 2 {
		t.Fatal(report, err)
	}
	corrupt = true
	report, err = executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
	if err == nil || report.Disposition != "stopped" || report.Items[0].Disposition != "refused" || report.Items[0].CommandState != "acknowledged" || f.receipt.Commands[0].State != "acknowledged" || len(f.posts) != 2 {
		t.Fatal(report, err)
	}
}

// TestMetadataNoOpBaseAndDeadline preserve a successful prefix and attribute cancellation only to active work.
func TestMetadataNoOpBaseAndDeadline(t *testing.T) {
	f := metadataTestExecution(t, "")
	original := f.session.client.Transport
	f.session.client.Transport = catalogctlRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		response, err := original.RoundTrip(r)
		if err != nil {
			return response, err
		}
		if r.URL.Path == "/api/v1/catalog-listings/"+f.plan.Plan.Items[2].ListingID {
			raw, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			_ = response.Body.Close()
			raw = bytes.Replace(raw, []byte(`"revision":7`), []byte(`"revision":8`), 1)
			response.Body = io.NopCloser(bytes.NewReader(raw))
			response.Header.Set("ETag", `"rev-8"`)
		}
		return response, nil
	})
	report, err := executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
	if err == nil || len(f.posts) != 2 || report.Disposition != "stopped" || report.Items[0].Disposition != "complete" || report.Items[1].Disposition != "complete" || report.Items[2].Disposition != "refused" || report.Summary.Counts["no_op"] != 0 {
		t.Fatal(report, err)
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	report, err = executeMetadata(ctx, f.session, f.plan, &f.receipt, f.state)
	if err == nil || report.Stop.ReasonCode != "DEADLINE_EXCEEDED" || report.Stop.ListingID != "" || len(f.posts) != 2 {
		t.Fatal(report, err)
	}
}

// TestMetadataResultExactNumbersAndEmptyShapes validates domain-equivalent number spellings without losing values or types.
func TestMetadataResultExactNumbersAndEmptyShapes(t *testing.T) {
	input := &catalog.CreateListingRevisionInput{VersionRevisionID: metadataTestID(1), DisplayName: "Name", Description: "Description", PublisherID: metadataTestID(2), Visibility: catalog.VisibilityTenant, Extensions: map[string]any{"integer": json.Number("9007199254740993")}}
	result := catalog.ListingRevision{VersionRevisionID: input.VersionRevisionID, DisplayName: input.DisplayName, Description: input.Description, PublisherID: input.PublisherID, Visibility: input.Visibility, Tags: []string{}, Categories: []string{}, RepresentativeQueries: []string{}, Relationships: []catalog.Relationship{}, Extensions: input.Extensions}
	metadataTestBindDigest(t, &result)
	if !metadataResultMatches(result, input) || metadataResultMatches(result, nil) {
		t.Fatal("valid control or nil request check failed")
	}
	changed := *input
	changed.Extensions = map[string]any{"integer": json.Number("9007199254740992")}
	if metadataResultMatches(result, &changed) {
		t.Fatal("large number rounded")
	}
	changed.Extensions = map[string]any{"integer": "9007199254740993"}
	if metadataResultMatches(result, &changed) {
		t.Fatal("number became a string")
	}
	result.Extensions = map[string]any{}
	input.Extensions = nil
	metadataTestBindDigest(t, &result)
	if !metadataResultMatches(result, input) {
		t.Fatal("omitted empty map shape changed metadata")
	}
}

// TestMetadataReadAndAcknowledgementRefusals stops before dispatch on bad reads, or preserves uncertainty for untrusted successful replies.
func TestMetadataReadAndAcknowledgementRefusals(t *testing.T) {
	for _, fault := range []string{"invalid principal", "capability unavailable", "invalid budget", "listing unavailable", "candidate unavailable", "candidate identity", "changed reread", "missing result", "invalid returned listing"} {
		t.Run(fault, func(t *testing.T) {
			f := metadataTestExecution(t, "")
			original := f.session.client.Transport
			listingReads := 0
			posts := 0
			f.session.client.Transport = catalogctlRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					posts++
				}
				if fault == "capability unavailable" && r.URL.Path == "/api/v1/capabilities" || fault == "listing unavailable" && r.URL.Path == "/api/v1/catalog-listings/"+f.plan.Plan.Items[0].ListingID || fault == "candidate unavailable" && r.URL.Path == "/api/v1/listing-revisions/"+f.plan.Plan.Items[0].Base.CandidateRevisionID {
					return nil, errors.New("controlled read unavailable")
				}
				response, err := original.RoundTrip(r)
				if err != nil {
					return response, err
				}
				raw, err := io.ReadAll(response.Body)
				if err != nil {
					t.Fatal(err)
				}
				_ = response.Body.Close()
				if fault == "invalid principal" && r.URL.Path == "/api/v1/me" {
					raw = []byte(`{"scopeEnforcement":true}`)
				}
				if fault == "invalid budget" && r.URL.Path == "/api/v1/capabilities" {
					raw = []byte(`{"limits":{"requestBodyBytes":0}}`)
				}
				if fault == "candidate identity" && r.URL.Path == "/api/v1/listing-revisions/"+f.plan.Plan.Items[0].Base.CandidateRevisionID {
					raw = bytes.Replace(raw, []byte(f.plan.Plan.Items[0].ListingID), []byte(metadataTestID(999)), 1)
				}
				if fault == "changed reread" && r.URL.Path == "/api/v1/catalog-listings/"+f.plan.Plan.Items[0].ListingID {
					listingReads++
					if listingReads == 2 {
						raw = bytes.Replace(raw, []byte(`"revision":7`), []byte(`"revision":8`), 1)
						response.Header.Set("ETag", `"rev-8"`)
					}
				}
				if fault == "missing result" && r.Method == http.MethodPost {
					raw = []byte(`{}`)
				}
				if fault == "invalid returned listing" && r.Method == http.MethodPost {
					raw = []byte(`{"listing":{},"revision":{}}`)
				}
				response.Body = io.NopCloser(bytes.NewReader(raw))
				return response, nil
			})
			report, err := executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
			attempted := fault == "missing result" || fault == "invalid returned listing"
			want := "refused"
			if attempted {
				want = "uncertain"
			}
			if err == nil || report.Items[0].Disposition != want || posts != map[bool]int{false: 0, true: 1}[attempted] || report.Items[1].Disposition != "not_processed" {
				t.Fatal(report, err, posts)
			}
		})
	}
}
