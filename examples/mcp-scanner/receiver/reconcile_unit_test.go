package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	sdk "github.com/open-agentic-catalog/open-agentic-catalog/sdk/go"
)

func TestReconciliationCountersRequireCompleteEvidence(t *testing.T) {
	const path = "/api/v1/webhooks/reconciliation"
	const valid = `{"pendingEvents":1000,"pendingEventLimit":1000,"capacityLossCount":3,"deliveryLossCount":7}`
	if got, err := readLoss(t.Context(), catalogJSON(t, path, valid)); err != nil || got != [2]int64{3, 7} {
		t.Fatalf("loss counters = %v, %v", got, err)
	}
	for _, tc := range []struct{ name, field, replacement, code string }{
		{"missing counter", `"capacityLossCount":3,`, "", "invalid_reconciliation_counters"},
		{"null counter", `"deliveryLossCount":7`, `"deliveryLossCount":null`, "invalid_reconciliation_counters"},
		{"negative loss", `"deliveryLossCount":7`, `"deliveryLossCount":-1`, "invalid_reconciliation_counters"},
		{"over capacity", `"pendingEvents":1000`, `"pendingEvents":1001`, "invalid_reconciliation_counters"},
		{"wrong limit", `"pendingEventLimit":1000`, `"pendingEventLimit":1001`, "invalid_reconciliation_counters"},
		{"duplicate counter", `"capacityLossCount":3`, `"capacityLossCount":0,"capacityLossCount":3`, "reconciliation_counters_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Replace(valid, tc.field, tc.replacement, 1)
			if got, err := readLoss(t.Context(), catalogJSON(t, path, raw)); errorCode(err) != tc.code || got != [2]int64{} {
				t.Fatalf("loss counters = %v, %v", got, err)
			}
		})
	}
}

func TestCatalogPageRejectsIncompleteEvidence(t *testing.T) {
	a, _, _, _, _ := fixtureApplication()
	for _, tc := range []struct{ body, code string }{
		{`{"items":[],"total":0}`, ""},
		{`{"items":[]}`, "invalid_catalog_page"},
		{`{"items":[],"total":0,"nextCursor":null}`, "invalid_catalog_page"},
		{`{"items":[],"total":1,"total":0}`, "catalog_browse_failed"},
		{`{"items":[`, "catalog_unavailable"},
	} {
		found, err := discover(t.Context(), catalogJSON(t, "/api/v1/catalog/resources", tc.body), a.mappings, tenant)
		if tc.code == "" {
			if err != nil || found == nil || len(found) != 0 {
				t.Fatalf("complete empty page = %v, %v", found, err)
			}
		} else if errorCode(err) != tc.code || found != nil {
			t.Fatalf("page %s returned %v, %v", tc.body, found, err)
		}
	}
}

func TestReconciliationPageBudgetAndSelection(t *testing.T) {
	for _, tc := range []struct {
		name        string
		pages       int
		firstMapped int
		resourceNS  string
		listingNS   string
		code        string
	}{
		{"last allowed page", 8, 8, namespace, namespace, ""},
		{"excess page", 9, 8, namespace, namespace, "catalog_page_limit"},
		{"duplicate mapped resource", 2, 1, namespace, namespace, "duplicate_catalog_resource"},
		{"foreign resource namespace", 1, 1, eventID, namespace, "invalid_catalog_page"},
		{"foreign listing namespace", 1, 1, namespace, eventID, "invalid_catalog_page"},
		{"foreign namespace", 1, 1, eventID, eventID, "invalid_catalog_page"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, s, c, _, _ := fixtureApplication()
			s.selection = map[string]string{resource: eventID}
			c.browsePage = func(p *sdk.BrowseCatalogParams, page *sdk.CatalogRecordPage) {
				if c.browse > 8 || c.browse > tc.pages {
					t.Fatal("continued past the page budget or final page")
				}
				if c.browse > 1 && (p.Cursor == nil || *p.Cursor != strconv.Itoa(c.browse-1)) {
					t.Fatal("continuation did not use the preceding cursor")
				}
				page.Total = tc.pages
				page.Items[0].Resource.NamespaceId = uuid.MustParse(tc.resourceNS)
				page.Items[0].Listing.NamespaceId = uuid.MustParse(tc.listingNS)
				if c.browse < tc.firstMapped {
					page.Items[0].Resource.Id = uuid.MustParse(fmt.Sprintf("00000000-0000-4000-8000-%012d", 20+c.browse))
				}
				if c.browse < tc.pages {
					page.Items[0].Release.Id = uuid.MustParse(fmt.Sprintf("00000000-0000-4000-8000-%012d", 40+c.browse))
					page.NextCursor = new(strconv.Itoa(c.browse))
				}
			}
			err := a.reconcile(t.Context())
			if c.browse != min(8, tc.pages) {
				t.Fatalf("fetched %d pages", c.browse)
			}
			if tc.code == "" {
				if err != nil || s.reconciled != 1 || s.failedRecon != 0 || !maps.Equal(s.selection, map[string]string{resource: release}) {
					t.Fatalf("complete selection = %v, %v", s.selection, err)
				}
			} else if errorCode(err) != tc.code || s.code != tc.code || s.failedRecon != 1 || s.reconciled != 0 || !maps.Equal(s.selection, map[string]string{resource: eventID}) {
				t.Fatalf("selection = %v, failure = %q, err = %v", s.selection, s.code, err)
			}
		})
	}
}

func TestReconciliationMatchesResourceAndNamespace(t *testing.T) {
	const otherNamespace = "00000000-0000-4000-8000-000000000011"
	const otherResource = "00000000-0000-4000-8000-000000000012"
	const otherRelease = "00000000-0000-4000-8000-000000000014"
	for _, tc := range []struct {
		name, listedIn string
		want           map[string]string
	}{
		{"both mappings match", namespace, map[string]string{resource: release, otherResource: otherRelease}},
		{"wrong mapped namespace", otherNamespace, map[string]string{otherResource: otherRelease}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, s, c, _, _ := fixtureApplication()
			other := testMapping
			other.ResourceID, other.NamespaceID = otherResource, otherNamespace
			a.mappings = append(a.mappings, other)
			c.browseNamespaces = []string{namespace, otherNamespace}
			visited := map[string]int{}
			c.browsePage = func(p *sdk.BrowseCatalogParams, page *sdk.CatalogRecordPage) {
				space := p.NamespaceId.String()
				visited[space]++
				item := page.Items[0]
				item.Resource.NamespaceId = *p.NamespaceId
				item.Listing.NamespaceId = *p.NamespaceId
				page.Items = []sdk.CatalogSummary{}
				if space == tc.listedIn {
					page.Items = append(page.Items, item)
				}
				if space == otherNamespace {
					// A mismatched row must not hide a valid neighbor on the same page.
					item.Resource.Id = uuid.MustParse(otherResource)
					item.Listing.Id = uuid.MustParse("00000000-0000-4000-8000-000000000013")
					item.Release.Id = uuid.MustParse(otherRelease)
					page.Items = append(page.Items, item)
				}
				page.Total = len(page.Items)
			}
			if err := a.reconcile(t.Context()); err != nil {
				t.Fatal(err)
			}
			if visited[namespace] != 1 || visited[otherNamespace] != 1 || s.reconciled != 1 || s.failedRecon != 0 {
				t.Fatalf("visits=%v commits=%d failures=%d", visited, s.reconciled, s.failedRecon)
			}
			if !maps.Equal(s.selection, tc.want) {
				t.Fatalf("scheduled releases = %v, want %v", s.selection, tc.want)
			}
		})
	}
}

func TestReconciliationRequiresOwnershipUntilCommit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reads  int
		cancel bool
	}{
		{"lost before reading", 0, false},
		{"lost during browse", 1, false},
		{"shutdown during browse", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, s, c, _, _ := fixtureApplication()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel {
				c.browsePage = func(*sdk.BrowseCatalogParams, *sdk.CatalogRecordPage) { cancel() }
			} else {
				a.guard = func(context.Context) error {
					if c.browse >= tc.reads {
						return errors.New("lost ownership")
					}
					return nil
				}
			}
			err := a.reconcile(ctx)
			if tc.cancel && !errors.Is(err, context.Canceled) || !tc.cancel && errorCode(err) != "processor_lock_lost" {
				t.Fatal("unexpected reconciliation error", err)
			}
			if c.loss != tc.reads || c.browse != tc.reads || s.reconciled != 0 || s.failedRecon != 0 {
				t.Fatalf("counters=%d pages=%d successes=%d failures=%d", c.loss, c.browse, s.reconciled, s.failedRecon)
			}
		})
	}
}

func TestReconciliationSaveFailureOverridesTraversalOutcome(t *testing.T) {
	for _, loss := range []int64{0, -1} {
		a, s, c, _, _ := fixtureApplication()
		c.lossValue = loss
		s.err = errors.New("store unavailable")
		err := a.reconcile(t.Context())
		var f *failure
		if !errors.As(err, &f) || f.code != "reconciliation_save_failed" || !f.transient {
			t.Fatalf("loss=%d, save returned %v", loss, err)
		}
		if loss == 0 && (c.browse != 1 || s.reconciled != 1 || s.failedRecon != 0) ||
			loss < 0 && (c.browse != 0 || s.reconciled != 0 || s.failedRecon != 1 || s.code != "invalid_reconciliation_counters") {
			t.Fatalf("loss=%d, pages=%d successes=%d failures=%d", loss, c.browse, s.reconciled, s.failedRecon)
		}
	}
}
