// Metadata execution argument tests keep recovery state-only and reject mutable selection inputs.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMetadataExecutionArguments fixes state-only resume and shared bounded credential flags.
func TestMetadataExecutionArguments(t *testing.T) {
	env := remoteTestEnvironment("https://catalog.example", "secret-token")
	for _, mode := range []string{"apply", "resume"} {
		args := []string{mode, "--state-file", "state.json"}
		if mode == "apply" {
			args = append(args, "--plan-file", "plan.json")
		}
		options, err := parseMetadataExecution(args, env)
		if err != nil || options.remote.timeout != 2*time.Minute || options.stateFile != "state.json" {
			t.Fatal(options, err)
		}
		for _, extra := range [][]string{{"--listing-id", metadataTestID(1)}, {"--add-tag", "orders"}, {"--token", "secret"}, {"--timeout", "11m"}, {"--timeout", "0"}, {"extra"}} {
			if _, err := parseMetadataExecution(append(append([]string{}, args...), extra...), env); err == nil {
				t.Fatal("accepted execution override", extra)
			}
		}
	}
	for _, args := range [][]string{{"apply", "--state-file", "state"}, {"apply", "--plan-file", "plan"}, {"resume", "--state-file", "state", "--plan-file", "other"}} {
		if _, err := parseMetadataExecution(args, env); err == nil {
			t.Fatal("accepted missing or conflicting roles", args)
		}
	}
	for _, mode := range []string{"apply", "resume"} {
		if _, err := parseMetadataExecution([]string{mode, "--help"}, env); !errors.Is(err, flag.ErrHelp) {
			t.Fatal(err)
		}
	}
	var output bytes.Buffer
	if err := runMetadata(context.Background(), []string{"--help"}, &output); err != nil || !strings.Contains(output.String(), "metadata apply") || !strings.Contains(output.String(), "metadata resume") {
		t.Fatal(output.String(), err)
	}
}

// TestMetadataExecutionLocalAdmissionReports creates original receipts before refusing an origin without any network access.
func TestMetadataExecutionLocalAdmissionReports(t *testing.T) {
	t.Setenv("CATALOG_REMOTE_TOKEN", "synthetic-metadata-token")
	t.Setenv("CATALOG_REMOTE_TOKEN_FILE", "")
	for _, test := range []string{"origin mismatch", "invalid origin", "short output", "resume origin mismatch", "lock held", "corrupt plan"} {
		t.Run(test, func(t *testing.T) {
			plan, path, statePath := metadataTestWorkflow(t)
			args := []string{"apply", "--plan-file", path, "--state-file", statePath, "--base-url", "https://different.example"}
			if test == "invalid origin" {
				args[len(args)-1] = "not-an-origin"
			}
			if test == "resume origin mismatch" || test == "lock held" {
				state, err := openMetadataState(statePath, path, false)
				if err != nil {
					t.Fatal(err)
				}
				receipt, _ := newMetadataReceipt(plan, "../plans/plan.json")
				if err = state.save(context.Background(), receipt, plan); err != nil {
					t.Fatal(err)
				}
				if test == "lock held" {
					defer state.close()
				} else {
					state.close()
				}
				args = []string{"resume", "--state-file", statePath, "--base-url", "https://different.example"}
			}
			if test == "corrupt plan" {
				if err := os.WriteFile(path, []byte(`{"format":1}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var output bytes.Buffer
			var writer io.Writer = &output
			if test == "short output" {
				writer = metadataShortWriter{}
			}
			err := runMetadataExecution(context.Background(), args, writer)
			if err == nil {
				t.Fatal("unsafe local admission accepted")
			}
			if test == "lock held" || test == "corrupt plan" || test == "short output" {
				return
			}
			var report metadataExecutionReport
			if json.Unmarshal(output.Bytes(), &report) != nil || report.Disposition != "stopped" || report.Items[0].Disposition == "complete" || report.Summary.Selected != 3 {
				t.Fatal(output.String(), err)
			}
			raw, err := os.ReadFile(statePath) // #nosec G304 -- Invocation-owned private workflow fixture.
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := decodeMetadataReceipt(raw, plan)
			if err != nil || receipt.Commands[0].State != "ready" || !receipt.Commands[0].FirstAttempt.IsZero() {
				t.Fatal(receipt, err)
			}
		})
	}
}

// TestMetadataExecutionCancellationAndHelp performs no file or transport work on cancelled/invalid invocations.
func TestMetadataExecutionCancellationAndHelp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var output bytes.Buffer
	if err := runMetadataExecution(ctx, []string{"apply", "--plan-file", "unused-plan", "--state-file", "unused-state"}, &output); err == nil || output.Len() != 0 {
		t.Fatal(output.String(), err)
	}
	for _, args := range [][]string{{"apply", "--help"}, {"resume", "--help"}, {"resume", "--plan-file", "unused"}} {
		output.Reset()
		err := runMetadataExecution(context.Background(), args, &output)
		if len(args) == 2 {
			if err != nil || !strings.Contains(output.String(), "ORIGINAL existing receipt") {
				t.Fatal(output.String(), err)
			}
		} else if err == nil {
			t.Fatal("unexpected override accepted")
		}
	}
	if err := runMetadataExecution(context.Background(), []string{"resume", "--help"}, metadataShortWriter{}); err == nil {
		t.Fatal("short help write accepted")
	}
}

// TestMetadataPreviewLocalGuardsPreserveFreshDestination exercises preview integration without a network-capable origin.
func TestMetadataPreviewLocalGuardsPreserveFreshDestination(t *testing.T) {
	t.Setenv("CATALOG_REMOTE_TOKEN", "synthetic-preview-token")
	t.Setenv("CATALOG_REMOTE_TOKEN_FILE", "")
	for _, kind := range []string{"invalid origin", "selection", "invalid selection", "selection missing", "invalid flags", "existing destination", "cancelled"} {
		t.Run(kind, func(t *testing.T) {
			directory := canonicalTempDir(t)
			destination := filepath.Join(directory, "private", "plan.json")
			args := []string{"preview", "--plan-file", destination, "--base-url", "not-an-origin", "--add-tag", "orders", "--listing-id", metadataTestID(10)}
			if kind == "selection" || kind == "invalid selection" || kind == "selection missing" {
				path := filepath.Join(directory, "selection.json")
				raw := []byte(`{"format":1,"items":[{"listingId":"` + metadataTestID(10) + `"}]}`)
				if kind == "invalid selection" {
					raw = []byte(`{"format":2,"items":[]}`)
				}
				if kind != "selection missing" {
					if err := os.WriteFile(path, raw, 0600); err != nil {
						t.Fatal(err)
					}
				}
				args = args[:len(args)-2]
				args = append(args, "--selection-file", path)
			}
			if kind == "invalid flags" {
				args = append(args, "--token", "not-supported")
			}
			if kind == "existing destination" {
				if err := os.Mkdir(filepath.Dir(destination), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(destination, []byte("keep original"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if kind == "cancelled" {
				cancel()
			}
			var output bytes.Buffer
			if err := runMetadata(ctx, args, &output); err == nil || output.Len() != 0 {
				t.Fatal("local refusal did not stop preview", output.String(), err)
			}
			if kind == "existing destination" {
				raw, err := os.ReadFile(destination) // #nosec G304 -- Invocation-owned refusal fixture must remain unchanged.
				if err != nil || string(raw) != "keep original" {
					t.Fatal("preview destination overwritten", err)
				}
			} else if _, err := os.Stat(destination); !os.IsNotExist(err) {
				t.Fatal("refused preview published a plan", err)
			}
		})
	}
}
