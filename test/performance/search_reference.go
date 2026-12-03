// The owned Minikube client qualifies a fixed Search page through the API
// Service. The ordinary performance driver continues to accept loopback only.
package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
)

type referenceInput struct {
	Address string `json:"address"`
	Reader  string `json:"reader"`
	Other   string `json:"other"`
}

func referenceSearch(ctx context.Context, client *http.Client, address, token string, query catalog.SearchQuery) ([]byte, error) {
	raw, err := json.Marshal(query)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+address+"/api/v1/catalog/search", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reference Search transport failure: %w", classifyRequest(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("reference Search HTTP status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil || len(body) > 1<<20 {
		return nil, errors.New("invalid reference Search body")
	}
	if !requiredSearchFields(body) {
		return nil, errors.New("reference Search response omitted required counts or partial flag")
	}
	return body, nil
}

func requiredSearchFields(body []byte) bool {
	// These required fields have valid zero values. Decoding only into the
	// domain struct would accept a missing total as evidence of isolation.
	var required struct {
		DurableTotal *int  `json:"durableTotal"`
		LiveCount    *int  `json:"liveCount"`
		Partial      *bool `json:"partial"`
	}
	return json.Unmarshal(body, &required) == nil && required.DurableTotal != nil && required.LiveCount != nil && required.Partial != nil
}

func referenceInventory(ctx context.Context, client *http.Client, in referenceInput) (int, error) {
	// All four reads exercise the same Service and policy as the measured page.
	checks := []struct {
		token string
		query catalog.SearchQuery
		total int
	}{
		{in.Reader, catalog.SearchQuery{Limit: 1, Origins: []catalog.SearchResultType{catalog.SearchResultLocal}}, 900},
		{in.Reader, catalog.SearchQuery{Limit: 1, Origins: []catalog.SearchResultType{catalog.SearchResultIndexed}}, 100},
		{in.Reader, catalog.SearchQuery{Limit: 1}, 1000},
		{in.Other, catalog.SearchQuery{Limit: 20, Text: "commonterm"}, 0},
	}
	for i, check := range checks {
		raw, err := referenceSearch(ctx, client, in.Address, check.token, check.query)
		if err != nil {
			return i, err
		}
		var page catalog.CatalogSearchResponse
		if err := decodeScale(raw, &page); err != nil || page.Items == nil || page.Generation == "" || page.Partial || page.LiveCount != 0 || page.Profile != catalog.CoreSearchProfile || page.Tier != "core" || page.DurableTotal != check.total || len(page.Items) != min(check.query.Limit, check.total) || (page.NextCursor != "") != (check.total > check.query.Limit) {
			return i, fmt.Errorf("reference Search inventory did not match expected total %d (got %d)", check.total, page.DurableTotal)
		}
		if len(check.query.Origins) > 0 && page.Items[0].Type != check.query.Origins[0] {
			return i, errors.New("reference origin filter returned the wrong population")
		}
	}
	return len(checks), nil
}

// Follow the server-issued cursor. A wider independent read detects a skipped
// row even when both smaller pages have the right length and distinct IDs.
func referenceContinuation(ctx context.Context, client *http.Client, in referenceInput, selection *scaleProfile, firstBody []byte) error {
	var first, second, wide catalog.CatalogSearchResponse
	if err := decodeScale(firstBody, &first); err != nil {
		return err
	}
	query, _, _ := selection.query()
	query.Cursor = first.NextCursor
	client.CloseIdleConnections()
	body, err := referenceSearch(ctx, client, in.Address, in.Reader, query)
	if err != nil {
		return err
	}
	if _, err = validateScale(body, selection); err != nil {
		return err
	}
	if err = decodeScale(body, &second); err != nil {
		return err
	}

	query.Cursor = ""
	query.Limit *= 2
	body, err = referenceSearch(ctx, client, in.Address, in.Reader, query)
	if err != nil {
		return err
	}
	if err = decodeScale(body, &wide); err != nil {
		return err
	}
	if second.Generation != first.Generation || wide.NextCursor == "" || len(wide.NextCursor) > catalog.MaxCatalogCursorBytes {
		return errors.New("inconsistent Search continuation")
	}
	// Strip only the opaque cursors. Compare every field in the wider
	// response to the validated reference and concatenated result pages.
	first.NextCursor, wide.NextCursor = "", ""
	first.Items = slices.Concat(first.Items, second.Items)
	if !reflect.DeepEqual(wide, first) {
		return errors.New("continued Search pages differ from the wider read")
	}
	ids := make(map[string]bool, len(wide.Items))
	for _, item := range wide.Items {
		if ids[item.ID] {
			return errors.New("repeated Search result across pages")
		}
		ids[item.ID] = true
	}
	return nil
}

// Independent keep-alive clients each validate two consecutive responses. Pod
// counter deltas collected by the supervisor establish which replicas served the batch.
func runSearchReference(input io.Reader, output io.Writer) error {
	var in referenceInput
	raw, err := io.ReadAll(io.LimitReader(input, (16<<10)+1))
	if err != nil || len(raw) > 16<<10 || decodeScale(raw, &in) != nil || in.Reader == "" || in.Other == "" || in.Reader == in.Other {
		return errors.New("invalid reference credentials")
	}
	addr, err := netip.ParseAddrPort(in.Address)
	if err != nil || !netip.MustParsePrefix("10.96.0.0/16").Contains(addr.Addr()) || addr.Port() != 8080 {
		return errors.New("invalid owned Service address")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	client := boundedHTTPClient(12*time.Second, 12*time.Second)
	defer client.CloseIdleConnections()
	requests, err := referenceInventory(ctx, client, in)
	if err != nil {
		return err
	}
	selection := scaleProfile{Case: "common", Items: 1000}
	query, _, _ := selection.query()
	readPage := func() ([]byte, error) {
		body, err := referenceSearch(ctx, client, in.Address, in.Reader, query)
		if err != nil {
			return nil, err
		}
		if _, err = validateScale(body, &selection); err != nil {
			return nil, err
		}
		requests++
		return body, nil
	}
	first, err := readPage()
	if err != nil {
		return err
	}
	want, err := scaleDigest(first, &selection)
	if err != nil {
		return err
	}
	if err = referenceContinuation(ctx, client, in, &selection, first); err != nil {
		return err
	}
	requests += 2
	// Give each pair its own connection to the Service, then reuse it for
	// the second read. Serial pairs qualify routing without creating a spike.
	for range 24 {
		client.CloseIdleConnections()
		for range 2 {
			body, err := readPage()
			if err != nil {
				return err
			}
			got, err := scaleDigest(body, &selection)
			if err != nil {
				return err
			}
			if got != want {
				return errors.New("reference first page changed")
			}
		}
	}
	return json.NewEncoder(output).Encode(map[string]any{"digest": hex.EncodeToString(want[:]), "requests": requests})
}
