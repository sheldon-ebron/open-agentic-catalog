// Metadata persistence tests inject storage errors at publication and acknowledgement boundaries.
package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// TestMetadataPersistenceStageFailuresRetainOriginalEvidence exercises replacement and post-publication sync failures, not just earlier path guards.
func TestMetadataPersistenceStageFailuresRetainOriginalEvidence(t *testing.T) {
	for _, stage := range []string{"intent replace", "intent directory sync", "ack replace", "ack directory sync"} {
		t.Run(stage, func(t *testing.T) {
			fixture := metadataTestExecution(t, "")
			originalKey := fixture.receipt.Commands[0].Key
			failAt := 1
			if strings.HasPrefix(stage, "ack ") {
				failAt = 2
			}
			calls := 0
			if strings.HasSuffix(stage, "replace") {
				replace := fixture.state.replace
				fixture.state.replace = func(oldName, newName string) error {
					calls++
					if calls == failAt {
						return syscall.EIO
					}
					return replace(oldName, newName)
				}
			} else {
				syncDirectory := fixture.state.directory.syncDirectory
				fixture.state.directory.syncDirectory = func() error {
					calls++
					if calls == failAt {
						return syscall.EIO
					}
					return syncDirectory()
				}
			}
			report, err := executeMetadata(context.Background(), fixture.session, fixture.plan, &fixture.receipt, fixture.state)
			wantPosts := 0
			wantDisposition := "stopped"
			if failAt == 2 {
				wantPosts = 1
				wantDisposition = "uncertain"
			}
			if err == nil || calls != failAt || len(fixture.posts) != wantPosts || report.Disposition != wantDisposition || report.Stop.ReasonCode != "PERSISTENCE_FAILED" || report.Items[0].CommandState != "" || report.Items[1].Disposition != "not_processed" {
				t.Fatal(report, err, calls, fixture.posts)
			}
			// A new invocation must inspect the actual complete file left after an ambiguous save.
			statePath := filepath.Join(fixture.state.directory.path, fixture.state.name)
			fixture.state.close()
			state, err := openMetadataState(statePath, "", true)
			if err != nil {
				t.Fatal(err)
			}
			defer state.close()
			receipt, plan, err := state.load()
			if err != nil || plan.Digest != fixture.plan.Digest {
				t.Fatal("available original evidence was not a valid complete receipt", err)
			}
			expected := "inflight"
			if stage == "intent replace" {
				expected = "ready"
			}
			if stage == "ack directory sync" {
				expected = "acknowledged"
			}
			if receipt.Commands[0].State != expected || receipt.Commands[0].Key != originalKey || receipt.Commands[1].State != "ready" {
				t.Fatal(receipt)
			}
			if expected != "ready" {
				original := fixture.receipt.Commands[0]
				saved := receipt.Commands[0]
				if saved.Path != original.Path || saved.BodyDigest != original.BodyDigest || saved.IfMatch != original.IfMatch || !saved.FirstAttempt.Equal(original.FirstAttempt) {
					t.Fatal("attempt binding changed after failed persistence")
				}
			}
			entries, err := os.ReadDir(state.directory.path)
			if err != nil || len(entries) != 2 {
				t.Fatal("owned temporary file leaked or stable lock disappeared", entries, err)
			}
		})
	}
}

// TestMetadataInitialDirectorySyncFailureDoesNotResetReceipt preserves a complete freshly published receipt when durability was not confirmed.
func TestMetadataInitialDirectorySyncFailureDoesNotResetReceipt(t *testing.T) {
	plan, planPath, statePath := metadataTestWorkflow(t)
	state, err := openMetadataState(statePath, planPath, false)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := newMetadataReceipt(plan, "../plans/plan.json")
	if err != nil {
		t.Fatal(err)
	}
	state.directory.syncDirectory = func() error { return syscall.EIO }
	if err = state.save(context.Background(), receipt, plan); err == nil {
		t.Fatal("unconfirmed initial publication was accepted")
	}
	state.close()
	resumed, err := openMetadataState(statePath, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.close()
	saved, _, err := resumed.load()
	if err != nil {
		t.Fatal("complete published evidence was erased", err)
	}
	if saved.Commands[0].Key != receipt.Commands[0].Key || saved.Commands[0].State != "ready" || !saved.Commands[0].FirstAttempt.IsZero() {
		t.Fatal("initial failure reset keys or invented an attempt", saved)
	}
}

// TestMetadataCancellationAfterIntentSaveDoesNotDispatch catches cancellation after file publication but before the HTTP attempt.
func TestMetadataCancellationAfterIntentSaveDoesNotDispatch(t *testing.T) {
	fixture := metadataTestExecution(t, "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	syncDirectory := fixture.state.directory.syncDirectory
	fixture.state.directory.syncDirectory = func() error {
		if err := syncDirectory(); err != nil {
			return err
		}
		cancel()
		return nil
	}
	report, err := executeMetadata(ctx, fixture.session, fixture.plan, &fixture.receipt, fixture.state)
	if err == nil || len(fixture.posts) != 0 || report.Disposition != "stopped" || report.Stop.ReasonCode != "CANCELLED" || report.Items[0].CommandState != "inflight" || report.Items[1].Disposition != "not_processed" {
		t.Fatal(report, err, fixture.posts)
	}
	receipt, _, err := fixture.state.load()
	if err != nil || receipt.Commands[0].State != "inflight" || receipt.Commands[0].FirstAttempt.IsZero() {
		t.Fatal("confirmed intent was lost or rewritten after cancellation", err)
	}
}
