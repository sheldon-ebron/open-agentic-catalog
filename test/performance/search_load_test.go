package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
)

func loadTestReference(t *testing.T) ([]byte, func([]byte) bool) {
	t.Helper()
	selection := scaleProfile{Case: "common", Items: 1000}
	q, total, _ := selection.query()
	page := catalog.CatalogSearchResponse{NextCursor: "opaque-1", DurableTotal: total, Profile: catalog.CoreSearchProfile, Generation: "generation", Tier: "core"}
	for i := range q.Limit {
		id := fmt.Sprintf("result-%03d", i)
		page.Items = append(page.Items, catalog.CatalogSearchResult{ID: id, Identifier: id, DisplayName: id, Description: q.Text, Type: catalog.SearchResultIndexed, Indexed: &catalog.IndexedSearchEvidence{SourceCount: 1, SourceIDs: []string{"source"}}})
	}
	raw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := scaleDigest(raw, &selection)
	if err != nil {
		t.Fatal(err)
	}
	match, err := loadPageMatcher(raw, hex.EncodeToString(digest[:]))
	if err != nil {
		t.Fatal(err)
	}
	return raw, match
}

func TestLoadCommandRefusesInvalidOrCanceledPreflight(t *testing.T) {
	valid := loadInput{Address: "10.96.0.5:8080", Reader: "synthetic", Digest: strings.Repeat("a", 64), APIDeadline: "10s"}
	for _, tc := range []struct {
		name   string
		change func(*loadInput)
		want   string
	}{
		{"missing reader", func(i *loadInput) { i.Reader = "" }, "invalid owned load inputs"},
		{"wrong address", func(i *loadInput) { i.Address = "127.0.0.1:8080" }, "invalid owned Search Service"},
		{"wrong port", func(i *loadInput) { i.Address = "10.96.0.5:443" }, "invalid owned Search Service"},
		{"wrong digest size", func(i *loadInput) { i.Digest = "aa" }, "invalid reference digest"},
		{"oversize deadline", func(i *loadInput) { i.APIDeadline = "59s" }, "invalid API deadline"},
		{"canceled preflight", func(*loadInput) {}, "reference Search transport failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := valid
			tc.change(&in)
			raw, err := json.Marshal(in)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			var out bytes.Buffer
			err = runSearchLoad(ctx, bytes.NewReader(raw), &out)
			if err == nil || !strings.Contains(err.Error(), tc.want) || out.Len() != 0 {
				t.Fatalf("unexpected report or error: %v, %q", err, out.String())
			}
		})
	}
	if runSearchLoad(t.Context(), strings.NewReader(strings.Repeat(" ", 16<<10+1)), io.Discard) == nil {
		t.Fatal("accepted oversized command input")
	}
}

func TestLoadResponseUsesTheValidatedReference(t *testing.T) {
	raw, match := loadTestReference(t)
	for _, tc := range []struct {
		name, from, to string
		want           bool
	}{
		{"new cursor", "opaque-1", "opaque-2", true}, {"different encoding", `"generation":"generation"`, `"generation": "generation"`, true},
		{"empty cursor", "opaque-1", "", false}, {"oversize cursor", "opaque-1", strings.Repeat("x", catalog.MaxCatalogCursorBytes+1), false},
		{"extra field in cursor", "opaque-1", `value","other":"extra`, false}, {"malformed escape", "opaque-1", `bad\z`, false},
		{"wrong generation", `"generation":"generation"`, `"generation":"old"`, false}, {"missing live count", `"liveCount":0,`, "", false},
		{"wrong result", "result-000", "foreign-result", false}, {"duplicate field", `"partial":false`, `"partial":false,"partial":false`, false},
	} {
		got := bytes.Replace(raw, []byte(tc.from), []byte(tc.to), 1)
		if bytes.Equal(got, raw) || match(got) != tc.want {
			t.Errorf("%s: wrong verifier result", tc.name)
		}
	}
	if _, err := loadPageMatcher(raw, strings.Repeat("0", 64)); err == nil {
		t.Fatal("accepted different reference digest")
	}
	// The preflight and the subsequent response may use different wire formatting.
	var formatted bytes.Buffer
	if err := json.Indent(&formatted, raw, "", "  "); err != nil {
		t.Fatal(err)
	}
	digest, err := scaleDigest(raw, &scaleProfile{Case: "common", Items: 1000})
	if err != nil {
		t.Fatal(err)
	}
	verify, err := loadPageMatcher(formatted.Bytes(), hex.EncodeToString(digest[:]))
	if err != nil {
		t.Fatal(err)
	}
	if !verify(raw) || verify(bytes.Replace(raw, []byte("result-000"), []byte("different"), 1)) {
		t.Fatal("formatted reference changed the expected page")
	}
}
