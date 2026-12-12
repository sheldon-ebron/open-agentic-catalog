// Metadata state tests qualify private roles, stable locks and guarded durable saves.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// metadataTestWorkflow creates a private plan beside a separate receipt directory.
func metadataTestWorkflow(t *testing.T) (metadataPlanFile, string, string) {
	t.Helper()
	dir := canonicalTempDir(t)
	plans := filepath.Join(dir, "plans")
	states := filepath.Join(dir, "receipts")
	for _, p := range []string{plans, states} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	frozen := metadataTestFrozen(t)
	raw, _ := encodeMetadataPlan(frozen.Plan)
	path := filepath.Join(plans, "plan.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return frozen, path, filepath.Join(states, "state.json")
}

// TestMetadataStateLifecycle verifies exclusive stable locks, fresh refusal and original-receipt recovery.
func TestMetadataStateLifecycle(t *testing.T) {
	plan, path, statePath := metadataTestWorkflow(t)
	state, err := openMetadataState(statePath, path, false)
	if err != nil {
		t.Fatal(err)
	}
	receipt, _ := newMetadataReceipt(plan, "../plans/plan.json")
	if err := state.save(context.Background(), receipt, plan); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(statePath) // #nosec G304 -- Invocation-owned private workflow fixture.
	if other, err := openMetadataState(statePath, path, true); err == nil {
		other.close()
		t.Fatal("concurrent receipt writer")
	}
	state.close()
	if other, err := openMetadataState(statePath, path, false); err == nil {
		other.close()
		t.Fatal("fresh apply overwrote receipt")
	}
	resumed, err := openMetadataState(statePath, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.close()
	got, loaded, err := resumed.load()
	if err != nil || loaded.Digest != plan.Digest || got.Commands[0].Key != receipt.Commands[0].Key {
		t.Fatal(got, loaded, err)
	}
	if err := resumed.save(context.Background(), got, loaded); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(statePath) // #nosec G304 -- Invocation-owned private workflow fixture.
	if !bytes.Equal(before, after) {
		t.Fatal("unchanged receipt encoding drift")
	}
	edited := append(bytes.Clone(after), byte(' '))
	// #nosec G703 -- Modify only the invocation-owned receipt to simulate an external edit.
	if err := os.WriteFile(statePath, edited, 0600); err != nil {
		t.Fatal(err)
	}
	if err := resumed.save(context.Background(), got, loaded); err == nil {
		t.Fatal("overwrote external edit")
	}
	preserved, _ := os.ReadFile(statePath) // #nosec G304 -- Invocation-owned private workflow fixture.
	if !bytes.Equal(edited, preserved) {
		t.Fatal("external edit lost")
	}
}

// Set permissions after creation so a restrictive umask cannot make this fixture private.
func writePublicMetadataFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- Only this synthetic file in a private test directory is deliberately public.
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0644 {
			t.Fatal("refusal changed the public fixture or its permissions", err)
		}
		data, err := os.ReadFile(path) // #nosec G304 -- Recheck the file created in this test's private directory.
		if err != nil || string(data) != content {
			t.Fatal("refusal changed the public fixture contents", err)
		}
	})
}

// TestMetadataStateUnsafeRoles rejects aliases and unsafe permissions without touching their content.
func TestMetadataStateUnsafeRoles(t *testing.T) {
	for _, kind := range []string{"same name", "hardlink", "symlink", "lock alias", "public plan", "public state"} {
		t.Run(kind, func(t *testing.T) {
			_, plan, path := metadataTestWorkflow(t)
			resume := false
			switch kind {
			case "same name":
				path = plan
			case "hardlink":
				if err := os.Link(plan, path); err != nil {
					t.Fatal(err)
				}
				resume = true
			case "symlink":
				if err := os.Symlink(plan, path); err != nil {
					t.Fatal(err)
				}
				resume = true
			case "lock alias":
				if err := os.Link(plan, path+".lock"); err != nil {
					t.Fatal(err)
				}
			case "public plan":
				// #nosec G302 -- Deliberately unsafe mode is the rejection fixture.
				if err := os.Chmod(plan, 0644); err != nil {
					t.Fatal(err)
				}
			case "public state":
				writePublicMetadataFixture(t, path, "unchanged")
				resume = true
			}
			if state, err := openMetadataState(path, plan, resume); err == nil {
				state.close()
				t.Fatal("unsafe role accepted")
			}
		})
	}
}

// TestMetadataStateFreshRaceAndCancellation cannot replace a late destination or publish after cancellation.
func TestMetadataStateFreshRaceAndCancellation(t *testing.T) {
	for _, race := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancelled", true: "destination appeared"}[race], func(t *testing.T) {
			plan, path, statePath := metadataTestWorkflow(t)
			state, err := openMetadataState(statePath, path, false)
			if err != nil {
				t.Fatal(err)
			}
			defer state.close()
			receipt, _ := newMetadataReceipt(plan, "../plans/plan.json")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if race {
				if err := os.WriteFile(statePath, []byte("do not replace"), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				cancel()
			}
			if err := state.save(ctx, receipt, plan); err == nil {
				t.Fatal("save accepted")
			}
			raw, err := os.ReadFile(statePath) // #nosec G304 -- Invocation-owned private workflow fixture.
			if race {
				if err != nil || string(raw) != "do not replace" {
					t.Fatal(string(raw), err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatal("cancelled save published", err)
			}
		})
	}
}

// TestMetadataStatePlanAndLockChanges refuses changed recovery evidence without deleting it.
func TestMetadataStatePlanAndLockChanges(t *testing.T) {
	for _, change := range []string{"plan removed", "plan replaced", "lock replaced", "receipt replaced"} {
		t.Run(change, func(t *testing.T) {
			plan, path, statePath := metadataTestWorkflow(t)
			state, err := openMetadataState(statePath, path, false)
			if err != nil {
				t.Fatal(err)
			}
			defer state.close()
			receipt, _ := newMetadataReceipt(plan, "../plans/plan.json")
			if err := state.save(context.Background(), receipt, plan); err != nil {
				t.Fatal(err)
			}
			switch change {
			case "plan removed":
				if err := os.Rename(path, path+".moved"); err != nil {
					t.Fatal(err)
				}
			case "plan replaced":
				changed := plan.Plan
				changed.Principal.Subject = "other"
				raw, err := encodeMetadataPlan(changed)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
			case "lock replaced":
				if err := os.Rename(statePath+".lock", statePath+".old-lock"); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(statePath+".lock", nil, 0600); err != nil {
					t.Fatal(err)
				}
			case "receipt replaced":
				raw, err := os.ReadFile(statePath) // #nosec G304 -- Invocation-owned private workflow fixture.
				if err != nil {
					t.Fatal(err)
				}
				if err = os.Rename(statePath, statePath+".old"); err != nil {
					t.Fatal(err)
				}
				// #nosec G703 -- Replace only the invocation-owned fixture to test identity refusal.
				if err = os.WriteFile(statePath, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := state.save(context.Background(), receipt, plan); err == nil {
				t.Fatal("changed evidence accepted")
			}
		})
	}
}

// TestMetadataReceiptInactiveRelocation keeps the relative tree and original attempt time without CWD lookup.
func TestMetadataReceiptInactiveRelocation(t *testing.T) {
	plan, path, statePath := metadataTestWorkflow(t)
	state, err := openMetadataState(statePath, path, false)
	if err != nil {
		t.Fatal(err)
	}
	receipt, _ := newMetadataReceipt(plan, "../plans/plan.json")
	if err = state.save(context.Background(), receipt, plan); err != nil {
		t.Fatal(err)
	}
	state.close()
	originalRoot := filepath.Dir(filepath.Dir(statePath))
	moved := originalRoot + "-moved"
	if err = os.Rename(originalRoot, moved); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Rename(moved, originalRoot); err != nil {
			t.Error("restore owned temporary layout for cleanup", err)
		}
	})
	resumed, err := openMetadataState(filepath.Join(moved, "receipts", "state.json"), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.close()
	got, frozen, err := resumed.load()
	if err != nil || frozen.Digest != plan.Digest || got.PlanPath != "../plans/plan.json" || got.Commands[0].Key != receipt.Commands[0].Key {
		t.Fatal(got, err)
	}
	if err = resumed.save(context.Background(), got, frozen); err != nil {
		t.Fatal(err)
	}
}

// TestMetadataReceiptLoadRefusesUnmatchedEvidence validates self-checksum before using the referenced plan.
func TestMetadataReceiptLoadRefusesUnmatchedEvidence(t *testing.T) {
	for _, change := range []string{"corrupt receipt", "plan missing", "plan self alias", "plan lock alias", "digest mismatch"} {
		t.Run(change, func(t *testing.T) {
			plan, path, statePath := metadataTestWorkflow(t)
			state, err := openMetadataState(statePath, path, false)
			if err != nil {
				t.Fatal(err)
			}
			receipt, _ := newMetadataReceipt(plan, "../plans/plan.json")
			if err = state.save(context.Background(), receipt, plan); err != nil {
				t.Fatal(err)
			}
			state.close()
			switch change {
			case "corrupt receipt":
				if err = os.WriteFile(statePath, []byte(`{}`), 0600); err != nil {
					t.Fatal(err)
				}
			case "plan missing":
				if err = os.Rename(path, path+".moved"); err != nil {
					t.Fatal(err)
				}
			default:
				if change == "plan self alias" {
					receipt.PlanPath = "state.json"
				}
				if change == "plan lock alias" {
					receipt.PlanPath = "state.json.lock"
				}
				if change == "digest mismatch" {
					receipt.PlanDigest = importDigest([]byte("wrong plan"))
				}
				payload, err := json.Marshal(receipt)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := json.Marshal(metadataReceiptFile{Receipt: receipt, Digest: importDigest(payload)})
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(statePath, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			resumed, err := openMetadataState(statePath, "", true)
			if err != nil {
				t.Fatal(err)
			}
			defer resumed.close()
			if _, _, err = resumed.load(); err == nil {
				t.Fatal("unmatched receipt evidence accepted")
			}
		})
	}
}
