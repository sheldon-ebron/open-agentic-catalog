package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
)

func TestReferenceInventoryRequiresActualSizeAndIsolatedSecondReader(t *testing.T) {
	for _, bad := range []string{"", "wrong local", "wrong indexed", "wrong total", "wrong origin", "other tenant can see matches", "other tenant refused", "missing total", "null live count", "missing partial", "wrongly cased total", "conflicting totals"} {
		t.Run("inventory "+bad, func(t *testing.T) {
			calls := 0
			c := &http.Client{Transport: performanceRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				var q catalog.SearchQuery
				if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
					t.Fatal(err)
				}
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/catalog/search" {
					t.Fatalf("incorrect request %s %s", r.Method, r.URL.Path)
				}
				other := r.Header.Get("Authorization") == "Bearer other"
				want := 1000
				switch {
				case other:
					if q.Text != "commonterm" || q.Limit != 20 {
						t.Fatal("missing isolation query")
					}
					want = 0
					if bad == "other tenant can see matches" {
						want = 1
					}
				case r.Header.Get("Authorization") != "Bearer reader":
					t.Fatal("wrong reader")
				case len(q.Origins) == 0:
					if bad == "wrong total" {
						want--
					}
				case q.Origins[0] == catalog.SearchResultLocal:
					want = 900
					if bad == "wrong local" {
						want--
					}
				case q.Origins[0] == catalog.SearchResultIndexed:
					want = 100
					if bad == "wrong indexed" {
						want--
					}
				}
				page := catalog.CatalogSearchResponse{Items: make([]catalog.CatalogSearchResult, min(q.Limit, want)), DurableTotal: want, Tier: "core", Profile: catalog.CoreSearchProfile, Generation: "generation"}
				if len(q.Origins) > 0 {
					page.Items[0].Type = q.Origins[0]
					if bad == "wrong origin" {
						page.Items[0].Type = catalog.SearchResultType("wrong-origin")
					}
				}
				if want > q.Limit {
					page.NextCursor = "cursor"
				}
				raw, err := json.Marshal(page)
				if err != nil {
					t.Fatal(err)
				}
				if other {
					var envelope map[string]json.RawMessage
					if err := json.Unmarshal(raw, &envelope); err != nil {
						t.Fatal(err)
					}
					switch bad {
					case "missing total":
						delete(envelope, "durableTotal")
					case "null live count":
						envelope["liveCount"] = json.RawMessage("null")
					case "missing partial":
						delete(envelope, "partial")
					case "wrongly cased total":
						envelope["DurableTotal"] = envelope["durableTotal"]
						delete(envelope, "durableTotal")
					case "conflicting totals":
						envelope["DurableTotal"] = json.RawMessage("1")
					}
					raw, err = json.Marshal(envelope)
					if err != nil {
						t.Fatal(err)
					}
				}
				status := http.StatusOK
				if other && bad == "other tenant refused" {
					status = http.StatusForbidden
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(raw))}, nil
			})}
			completed, err := referenceInventory(t.Context(), c, referenceInput{Address: "10.96.0.5:8080", Reader: "reader", Other: "other"})
			if (err == nil) != (bad == "") || err == nil && (calls != 4 || completed != calls) {
				t.Fatalf("requests=%d err=%v", calls, err)
			}
		})
	}
}

func TestReferenceInputsRefuseWrongServiceAndCredentialReuse(t *testing.T) {
	for _, raw := range []string{`{"address":"127.0.0.1:8080","reader":"a","other":"b"}`, `{"address":"10.96.0.3:9090","reader":"a","other":"b"}`, `{"address":"10.96.0.3:8080","reader":"a","other":"a"}`, strings.Repeat(" ", 1<<15)} {
		if runSearchReference(strings.NewReader(raw), io.Discard) == nil {
			t.Fatal("accepted invalid probe inputs")
		}
	}
}

func TestReferenceContinuationUsesCursorAndMatchesWiderRead(t *testing.T) {
	selection := scaleProfile{Case: "common", Items: 1000}
	q, total, _ := selection.query()
	page := func(offset, limit int, cursor string) catalog.CatalogSearchResponse {
		result := catalog.CatalogSearchResponse{NextCursor: cursor, DurableTotal: total, Profile: catalog.CoreSearchProfile, Generation: "fixture", Tier: "core"}
		for i := offset; i < offset+limit; i++ {
			id := fmt.Sprintf("result-%03d", i)
			result.Items = append(result.Items, catalog.CatalogSearchResult{ID: id, Identifier: id, DisplayName: id, Description: q.Text, Type: catalog.SearchResultIndexed, Indexed: &catalog.IndexedSearchEvidence{SourceCount: 1, SourceIDs: []string{"fixture"}}})
		}
		return result
	}
	encode := func(p catalog.CatalogSearchResponse) []byte {
		t.Helper()
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	first := encode(page(0, 20, "issued-cursor"))
	for _, tc := range []string{"valid", "refused cursor", "skipped result", "overlap across pages", "changed generation", "missing continuation"} {
		t.Run(tc, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: performanceRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				var query catalog.SearchQuery
				if err := json.NewDecoder(r.Body).Decode(&query); err != nil {
					t.Fatal(err)
				}
				if query.Text != q.Text || r.Header.Get("Authorization") != "Bearer reader" {
					t.Fatal("query or identity changed")
				}
				status := http.StatusOK
				var result catalog.CatalogSearchResponse
				switch calls {
				case 1:
					if query.Cursor != "issued-cursor" || query.Limit != 20 {
						t.Fatal("cursor was not followed")
					}
					offset := 20
					switch tc {
					case "refused cursor":
						status = http.StatusBadRequest
					case "skipped result":
						offset++
					case "overlap across pages":
						offset--
					}
					result = page(offset, 20, "next-cursor")
					if tc == "changed generation" {
						result.Generation = "changed"
					}
				case 2:
					if query.Cursor != "" || query.Limit != 40 {
						t.Fatal("missing independent 40-result read")
					}
					result = page(0, 40, "wide-cursor")
					if tc == "missing continuation" {
						result.NextCursor = ""
					}
					if tc == "overlap across pages" {
						copy(result.Items[20:], page(19, 20, "next-cursor").Items)
					}
				default:
					t.Fatal("unexpected Search")
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(encode(result)))}, nil
			})}
			err := referenceContinuation(t.Context(), client, referenceInput{Address: "10.96.0.5:8080", Reader: "reader"}, &selection, first)
			if (err == nil) != (tc == "valid") || (err == nil && calls != 2) {
				t.Fatalf("calls=%d, error=%v", calls, err)
			}
		})
	}
}
