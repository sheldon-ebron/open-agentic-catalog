// Metadata command units check scalar flags, safe help and output failures without API access.
package main

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/safeerr"
)

// TestMetadataArguments fixes scalar parsing, exclusive selection/mode rules and deadline/credential refusals.
func TestMetadataArguments(t *testing.T) {
	env := remoteTestEnvironment("https://catalog.example", "synthetic")
	valid := []string{"preview", "--listing-id", metadataTestID(1), "--add-tag", " Orders ", "--add-tag", "orders,tooling", "--add-category", "operations", "--plan-file", "private/plan.json"}
	options, err := parseMetadata(valid, env)
	if err != nil || options.remote.timeout != 2*time.Minute || len(options.operation.Tags) != 2 || options.operation.Tags[1] != "orders,tooling" {
		t.Fatal("valid scalar arguments refused", options, err)
	}
	for _, args := range [][]string{
		{}, {"apply"}, {"resume"}, {"preview"},
		{"preview", "--listing-id", metadataTestID(1), "--add-tag", "x"},
		{"preview", "--add-tag", "x", "--plan-file", "private/plan.json"},
		append(append([]string{}, valid...), "--selection-file", "selection.json"),
		append(append([]string{}, valid...), "--selection-file", ""),
		append(append([]string{}, valid...), "--listing-id", metadataTestID(1)),
		append(append([]string{}, valid...), "--remove-category", "x"),
		append(append([]string{}, valid...), "--timeout", "10m1s"),
		append(append([]string{}, valid...), "--timeout", "0"),
		append(append([]string{}, valid...), "extra"),
		append(append([]string{}, valid...), "--max-response-bytes", "67108864"),
		append(append([]string{}, valid...), "--unknown", "PRIVATE_SENTINEL"),
	} {
		_, err := parseMetadata(args, env)
		if err == nil || strings.Contains(safeerr.Message(err), "PRIVATE_SENTINEL") {
			t.Fatal("bad arguments accepted or disclosed", args, err)
		}
	}
	for _, args := range [][]string{{"--help"}, {"preview", "--help"}} {
		if _, err := parseMetadata(args, env); !errors.Is(err, flag.ErrHelp) {
			t.Fatal("help unavailable", err)
		}
	}
	if _, err := parseMetadata(append(append([]string{}, valid...), "--timeout", "10m"), env); err != nil {
		t.Fatal("maximum invocation timeout refused", err)
	}
	// Login-file credential selection must retain the existing inherited-bearer conflict.
	if _, err := parseMetadata(append(append([]string{}, valid...), "--login-file", "login.json"), env); err == nil {
		t.Fatal("inherited bearer/login conflict accepted")
	}
}

// TestMetadataHelpAndOutput requires offline help and safe short-write failure.
func TestMetadataHelpAndOutput(t *testing.T) {
	var output bytes.Buffer
	if err := runMetadata(t.Context(), []string{"--help"}, &output); err != nil || !strings.Contains(output.String(), "no API changes") {
		t.Fatal("safe help unavailable", err)
	}
	if err := writeMetadataOutput(io.Discard, []byte("ok")); err != nil {
		t.Fatal(err)
	}
	if err := writeMetadataOutput(metadataShortWriter{}, []byte("short")); err == nil {
		t.Fatal("short output accepted")
	}
}

type metadataShortWriter struct{}

// Write simulates a short stdout write without retaining private report bytes.
func (metadataShortWriter) Write(raw []byte) (int, error) { return len(raw) - 1, nil }
