// Metadata recovery guards test malformed evidence and lost local authority without listeners or subprocesses.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// metadataResealControls intentionally permits omitted controls so a checksum mismatch cannot mask a presence rejection.
func metadataResealControls(t *testing.T, fields map[string]json.RawMessage) []byte {
	t.Helper()
	payload, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	var receipt metadataReceipt
	if err = json.Unmarshal(payload, &receipt); err != nil {
		t.Fatal(err)
	}
	canonical, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := json.Marshal(fmt.Sprintf("sha256:%x", sha256.Sum256(canonical)))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]json.RawMessage{"receipt": payload, "digest": digest})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestMetadataReceiptPresenceWithValidChecksum requires explicit controls even when their omitted values would decode to defaults.
func TestMetadataReceiptPresenceWithValidChecksum(t *testing.T) {
	plan := metadataTestFrozen(t)
	for _, fault := range []string{"control", "outer digest", "format", "principal subject", "command method", "ready empty path", "ready empty correlation", "unexpected ack", "incomplete ack", "absolute plan reference"} {
		t.Run(fault, func(t *testing.T) {
			receipt, err := newMetadataReceipt(plan, "../plans/plan.json")
			if err != nil {
				t.Fatal(err)
			}
			if fault == "incomplete ack" {
				command := &receipt.Commands[0]
				body, err := json.Marshal(plan.Plan.Items[0].ProposedRequest)
				if err != nil {
					t.Fatal(err)
				}
				command.State = "acknowledged"
				command.Path = metadataRevisionPath(command.ListingID)
				command.BodyDigest = fmt.Sprintf("sha256:%x", sha256.Sum256(body))
				command.IfMatch = plan.Plan.Items[0].Base.ListingETag
				command.FirstAttempt = time.Date(2026, 11, 22, 1, 0, 0, 0, time.UTC)
				command.Ack = &metadataAcknowledgement{ListingRevisionID: metadataTestID(800), ListingRevisionDigest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("result"))), ListingETag: `"rev-8"`}
			}
			valid, err := encodeMetadataReceipt(receipt, plan)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = decodeMetadataReceiptEnvelope(valid); err != nil {
				t.Fatal("valid control", err)
			}
			payload, err := json.Marshal(receipt)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err = json.Unmarshal(payload, &fields); err != nil {
				t.Fatal(err)
			}
			var commands []map[string]json.RawMessage
			if err = json.Unmarshal(fields["commands"], &commands); err != nil {
				t.Fatal(err)
			}
			switch fault {
			case "format":
				delete(fields, "format")
			case "principal subject":
				var principal map[string]json.RawMessage
				if err = json.Unmarshal(fields["principal"], &principal); err != nil {
					t.Fatal(err)
				}
				delete(principal, "subject")
				fields["principal"], err = json.Marshal(principal)
			case "command method":
				delete(commands[0], "method")
			case "ready empty path":
				commands[0]["path"] = json.RawMessage(`""`)
			case "ready empty correlation":
				commands[0]["requestId"] = json.RawMessage(`""`)
			case "unexpected ack":
				commands[0]["ack"] = json.RawMessage(`{}`)
			case "incomplete ack":
				var ack map[string]json.RawMessage
				if err = json.Unmarshal(commands[0]["ack"], &ack); err != nil {
					t.Fatal(err)
				}
				delete(ack, "listingETag")
				commands[0]["ack"], err = json.Marshal(ack)
			case "absolute plan reference":
				fields["planPath"] = json.RawMessage(`"/private/plan.json"`)
			}
			if err != nil {
				t.Fatal(err)
			}
			fields["commands"], err = json.Marshal(commands)
			if err != nil {
				t.Fatal(err)
			}
			raw := metadataResealControls(t, fields)
			if fault == "outer digest" {
				var outer map[string]json.RawMessage
				if err = json.Unmarshal(raw, &outer); err != nil {
					t.Fatal(err)
				}
				delete(outer, "digest")
				raw, err = json.Marshal(outer)
				if err != nil {
					t.Fatal(err)
				}
			}
			_, err = decodeMetadataReceiptEnvelope(raw)
			if fault == "control" {
				if err != nil {
					t.Fatal("resealed valid control", err)
				}
			} else if err == nil {
				t.Fatal("accepted incomplete or contradictory controls", fault)
			}
		})
	}
}

// TestMetadataRecoveryRequiresExistingPrivateEvidence never reconstructs a missing receipt or silently fixes an unsafe lock.
func TestMetadataRecoveryRequiresExistingPrivateEvidence(t *testing.T) {
	for _, fault := range []string{"missing receipt", "public lock", "directory lock", "missing plan directory", "public plan directory", "missing state directory"} {
		t.Run(fault, func(t *testing.T) {
			_, plan, statePath := metadataTestWorkflow(t)
			resume := true
			planArgument := ""
			fresh := fault == "missing plan directory" || fault == "public plan directory"
			if fault != "missing receipt" && fault != "missing state directory" && !fresh {
				if err := os.WriteFile(statePath, []byte("keep existing receipt"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			switch fault {
			case "public lock":
				// #nosec G306 -- Deliberately public invocation-owned lock must be refused unchanged.
				if err := os.WriteFile(statePath+".lock", []byte("keep lock"), 0644); err != nil {
					t.Fatal(err)
				}
			case "directory lock":
				if err := os.Mkdir(statePath+".lock", 0700); err != nil {
					t.Fatal(err)
				}
			case "missing plan directory":
				planArgument = filepath.Join(filepath.Dir(plan), "absent", "plan.json")
				resume = false
			case "public plan directory":
				// #nosec G302 -- The unsafe parent is an intentional rejection fixture.
				if err := os.Chmod(filepath.Dir(plan), 0755); err != nil {
					t.Fatal(err)
				}
				planArgument = plan
				resume = false
			case "missing state directory":
				statePath = filepath.Join(filepath.Dir(statePath), "absent", "state.json")
			}
			if state, err := openMetadataState(statePath, planArgument, resume); err == nil {
				state.close()
				t.Fatal("unsafe recovery admitted", fault)
			}
			if fault == "missing receipt" || fault == "missing state directory" || fresh {
				if _, err := os.Stat(statePath); !os.IsNotExist(err) {
					t.Fatal("missing evidence reconstructed", err)
				}
			} else {
				raw, err := os.ReadFile(statePath) // #nosec G304 -- Invocation-owned original evidence must remain unchanged.
				if err != nil || string(raw) != "keep existing receipt" {
					t.Fatal("original evidence changed", string(raw), err)
				}
			}
		})
	}
}

// TestMetadataExecutionLostLocalEvidence stops before mutation if an admitted workflow later loses its pinned parent or lock.
func TestMetadataExecutionLostLocalEvidence(t *testing.T) {
	for _, fault := range []string{"missing plan parent", "closed handles", "invalid next receipt"} {
		t.Run(fault, func(t *testing.T) {
			f := metadataTestExecution(t, "")
			statePath := filepath.Join(f.state.directory.path, f.state.name)
			original, err := os.ReadFile(statePath) // #nosec G304 -- Snapshot only invocation-owned recovery evidence.
			if err != nil {
				t.Fatal(err)
			}
			switch fault {
			case "missing plan parent":
				directory := filepath.Dir(f.state.planPath)
				if err = os.Rename(directory, directory+".moved"); err != nil {
					t.Fatal(err)
				}
			case "closed handles":
				f.state.close()
			case "invalid next receipt":
				f.receipt.Commands[0].Key = "invalid"
				if err = f.state.save(context.Background(), f.receipt, f.plan); err == nil {
					t.Fatal("invalid receipt persisted")
				}
			}
			if fault != "invalid next receipt" {
				report, err := executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
				if err == nil || len(f.posts) != 0 || report.Stop.ReasonCode != "WORKFLOW_FILES_CHANGED" || report.Items[0].Disposition != "refused" {
					t.Fatal(report, err, f.posts)
				}
			}
			after, err := os.ReadFile(statePath) // #nosec G304 -- Compare only invocation-owned recovery evidence.
			if err != nil || !bytes.Equal(original, after) {
				t.Fatal("original receipt replaced", err)
			}
		})
	}
}

// TestMetadataReadOnlyRecoveryAdmission keeps current read failures and identity drift separate from recorded acknowledgement history.
func TestMetadataReadOnlyRecoveryAdmission(t *testing.T) {
	for _, fault := range []string{"read unavailable", "principal changed"} {
		t.Run(fault, func(t *testing.T) {
			f := metadataTestExecution(t, "")
			item := f.plan.Plan.Items[2]
			original := f.session.client.Transport
			if _, err := metadataExecutionPreflight(context.Background(), f.session, f.plan, item, false); err != nil {
				t.Fatal("valid read-only control", err)
			}
			f.session.client.Transport = catalogctlRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/api/v1/me" && fault == "read unavailable" {
					return nil, errors.New("controlled unavailable read")
				}
				return original.RoundTrip(r)
			})
			if fault == "principal changed" {
				f.fault = "identity"
			}
			if _, err := metadataExecutionPreflight(context.Background(), f.session, f.plan, item, false); err == nil {
				t.Fatal("unsafe read admission accepted")
			}
			if len(f.posts) != 0 {
				t.Fatal("read-only admission dispatched a mutation")
			}
		})
	}
}

// TestMetadataCommandRejectsInvalidRecoveryWithoutDispatch exercises the real dispatcher without credentials or a transport-capable origin.
func TestMetadataCommandRejectsInvalidRecoveryWithoutDispatch(t *testing.T) {
	_, _, statePath := metadataTestWorkflow(t)
	if err := os.WriteFile(statePath, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := metadataCommand([]string{"resume", "--state-file", statePath, "--base-url", "not-an-origin"}); err == nil {
		t.Fatal("invalid original receipt accepted")
	}
	raw, err := os.ReadFile(statePath) // #nosec G304 -- Invocation-owned corrupt receipt must be retained, not reconstructed.
	if err != nil || string(raw) != `{}` {
		t.Fatal("corrupt original was rewritten", err)
	}
	for _, arguments := range [][]string{nil, {"preview"}} {
		if _, err := parseMetadataExecution(arguments, func(string) string { return "" }); err == nil {
			t.Fatal("unknown execution mode accepted")
		}
	}
	arguments := []string{"resume", "--state-file", statePath, "--login-file", "human.json", "--token-file", "bearer.txt"}
	if _, err := parseMetadataExecution(arguments, func(string) string { return "" }); err == nil {
		t.Fatal("ambiguous credentials accepted")
	}
}

// TestMetadataReadyRequestMustPreserveCandidate compares the full frozen input, not only its selected tag/category terms.
func TestMetadataReadyRequestMustPreserveCandidate(t *testing.T) {
	f := metadataTestExecution(t, "")
	if err := metadataVerifyBase(context.Background(), f.session, f.plan, f.plan.Plan.Items[0]); err != nil {
		t.Fatal("valid frozen-base control", err)
	}
	item := f.plan.Plan.Items[0]
	request := *item.ProposedRequest
	request.Description = "Changed outside the selected terms"
	item.ProposedRequest = &request
	if err := metadataVerifyBase(context.Background(), f.session, f.plan, item); err == nil {
		t.Fatal("unselected metadata change accepted")
	}
	if len(f.posts) != 0 {
		t.Fatal("base verification mutated the API")
	}
}

// TestMetadataAcknowledgedReadFailureNeverReexecutes cannot treat a lost read as permission to resend an acknowledged command.
func TestMetadataAcknowledgedReadFailureNeverReexecutes(t *testing.T) {
	f := metadataTestExecution(t, "")
	report, err := executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
	if err != nil || report.Disposition != "complete" {
		t.Fatal("valid acknowledgement control", report, err)
	}
	original := f.session.client.Transport
	retained := f.receipt.Commands[0].Ack.ListingRevisionID
	f.session.client.Transport = catalogctlRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, retained) {
			return nil, io.ErrUnexpectedEOF
		}
		if r.Method == http.MethodPost {
			t.Fatal("acknowledged command was resent")
		}
		return original.RoundTrip(r)
	})
	report, err = executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
	if err == nil || report.Items[0].Disposition != "refused" || report.Items[0].CommandState != "acknowledged" || len(f.posts) != 2 || f.receipt.Commands[0].Ack.ListingRevisionID != retained {
		t.Fatal(report, err)
	}
}

// TestMetadataEditAuthorityReadFailureLeavesCommandsReady stops before intent when current edit authority cannot be resolved.
func TestMetadataEditAuthorityReadFailureLeavesCommandsReady(t *testing.T) {
	f := metadataTestExecution(t, "")
	original := f.session.client.Transport
	f.session.client.Transport = catalogctlRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/v1/me" {
			return nil, io.ErrUnexpectedEOF
		}
		return original.RoundTrip(r)
	})
	report, err := executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
	if err == nil || report.Stop.ReasonCode != "PREFLIGHT_REFUSED" || len(f.posts) != 0 || f.receipt.Commands[0].State != "ready" || !f.receipt.Commands[0].FirstAttempt.IsZero() {
		t.Fatal(report, err)
	}
}

// TestMetadataBaseConsistencyReadFailureCannotAuthorizeMutation requires the final fresh-base read to succeed.
func TestMetadataBaseConsistencyReadFailureCannotAuthorizeMutation(t *testing.T) {
	f := metadataTestExecution(t, "")
	original := f.session.client.Transport
	reads := 0
	f.session.client.Transport = catalogctlRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/v1/catalog-listings/"+f.plan.Plan.Items[0].ListingID {
			reads++
			if reads == 2 {
				return nil, io.ErrUnexpectedEOF
			}
		}
		return original.RoundTrip(r)
	})
	report, err := executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
	if err == nil || reads != 2 || report.Stop.ReasonCode != "BASE_VERIFICATION_REFUSED" || report.Items[0].Disposition != "refused" || len(f.posts) != 0 || f.receipt.Commands[0].State != "ready" {
		t.Fatal(report, err, reads)
	}
}

// TestMetadataFinalEvidenceGuardRejectsCompletion preserves a late external receipt edit instead of reporting a trustworthy workflow completion.
func TestMetadataFinalEvidenceGuardRejectsCompletion(t *testing.T) {
	f := metadataTestExecution(t, "")
	original := f.session.client.Transport
	reads := 0
	statePath := filepath.Join(f.state.directory.path, f.state.name)
	var changed []byte
	f.session.client.Transport = catalogctlRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		response, err := original.RoundTrip(r)
		if err != nil {
			return response, err
		}
		if r.URL.Path == "/api/v1/catalog-listings/"+f.plan.Plan.Items[2].ListingID {
			reads++
			if reads == 2 {
				raw, err := os.ReadFile(statePath) // #nosec G304 -- Invocation-owned receipt, changed only after the final no-op read.
				if err != nil {
					t.Fatal(err)
				}
				changed = append(bytes.Clone(raw), ' ')
				// #nosec G703 -- Simulate an external edit only to this invocation-owned receipt.
				if err = os.WriteFile(statePath, changed, 0600); err != nil {
					t.Fatal(err)
				}
			}
		}
		return response, nil
	})
	report, err := executeMetadata(context.Background(), f.session, f.plan, &f.receipt, f.state)
	if err == nil || report.Disposition != "stopped" || report.Stop.ReasonCode != "WORKFLOW_FILES_CHANGED" || report.Stop.ListingID != "" || len(f.posts) != 2 || report.Items[2].Disposition != "no_op" {
		t.Fatal(report, err)
	}
	after, err := os.ReadFile(statePath) // #nosec G304 -- Ensure the owned externally edited evidence was not overwritten.
	if err != nil || len(changed) == 0 || !bytes.Equal(after, changed) {
		t.Fatal("external evidence was replaced", err)
	}
	if _, err := decodeMetadataReceipt(after, f.plan); err != nil {
		t.Fatal("fixture must remain a valid receipt so corruption cannot mask the external-edit guard", err)
	}
}
