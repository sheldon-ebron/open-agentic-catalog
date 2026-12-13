package catalog

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/test/identityfixture"
	"pgregory.net/rapid"
)

func propertySearchName(value string) string {
	return strings.ToLower(strings.Join(strings.Fields(value), " "))
}

// This comparator is the literal contract: reversing the primary column never
// reverses the normalized-name and result-ID tie breakers.
func propertySearchLess(a, b CatalogSearchResult, order SearchOrder) bool {
	var left, right string
	switch order {
	case "":
		if a.Score != b.Score {
			return a.Score > b.Score
		}
	case SearchOrderNameAsc, SearchOrderNameDesc:
		left, right = propertySearchName(a.DisplayName), propertySearchName(b.DisplayName)
	case SearchOrderKindAsc, SearchOrderKindDesc:
		left, right = string(a.Kind), string(b.Kind)
	case SearchOrderPublisherAsc, SearchOrderPublisherDesc:
		left, right = propertySearchName(a.Publisher), propertySearchName(b.Publisher)
	}
	if left != right {
		if strings.HasSuffix(string(order), "_desc") {
			return left > right
		}
		return left < right
	}
	if propertySearchName(a.DisplayName) != propertySearchName(b.DisplayName) {
		return propertySearchName(a.DisplayName) < propertySearchName(b.DisplayName)
	}
	return a.ID < b.ID
}

func TestPropertySearchCompleteLexicalTraversal(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		order := rapid.SampledFrom([]SearchOrder{"", SearchOrderNameAsc, SearchOrderNameDesc, SearchOrderKindAsc, SearchOrderKindDesc, SearchOrderPublisherAsc, SearchOrderPublisherDesc}).Draw(rt, "order")
		limit := rapid.IntRange(1, 3).Draw(rt, "page size")
		count := rapid.IntRange(6, 12).Draw(rt, "identity groups")
		publishers := [...]string{"Zulu Tools", "Alpha Labs", "", "ZULU TOOLS"}
		publisherCount := rapid.IntRange(1, len(publishers)).Draw(rt, "publisher count")
		all, locals, indexed := []CatalogSearchResult{}, []CatalogSummary{}, []CatalogSearchResult{}
		expected := make([]CatalogSearchResult, 0, count)
		for i := range count {
			identifier := fmt.Sprintf("urn:air:property.example:demo:item-%d", i/3)
			version, present := "", i%3 != 0
			if i%3 == 2 {
				version = "1"
			}
			name := rapid.SampledFrom([]string{" Alpha ", "ALPHA", "Éclair", "界", "beta"}).Draw(rt, "name")
			score := rapid.IntRange(1, 3).Draw(rt, "score")
			// Indexed publishers may be missing or tie after case normalization.
			publisherIndex := i % publisherCount
			item := CatalogSearchResult{ID: IndexedSearchResultID(identifier, version, present), Type: SearchResultIndexed,
				Identifier: identifier, Version: version, VersionPresent: present, DisplayName: name,
				Kind: []Kind{KindAgent, KindMCPServer, KindSkill, KindPlugin}[i%4], Score: score,
				Publisher: publishers[publisherIndex], Tags: []string{"keep"}, Indexed: &IndexedSearchEvidence{}}
			all = append(all, item)
			// Every group has a lower-precedence live copy, with a deliberately
			// greater score. Identity includes omitted versus present-empty version.
			live := item
			live.ID, live.Type, live.Score = LiveSearchResultID("https://source.example", identifier, version, present, "sha256:"+strings.Repeat("a", 64)), SearchResultLive, 100
			live.Indexed, live.Live = nil, &LiveSearchEvidence{}
			all = append(all, live)
			winner := item
			if present && version != "" && i%2 == 0 {
				local := unifiedLocalRecord(fmt.Sprintf("release-%d", i), identifier, name, score)
				local.Resource.Kind = item.Kind
				local.ListingRevision.PublisherID = fmt.Sprintf("publisher-%d", publisherIndex)
				if rapid.Bool().Draw(rt, "local publisher display available") {
					local.Display = &CatalogPresentation{PublisherName: item.Publisher}
				}
				local.ListingRevision.Tags = []string{"keep"}
				locals = append(locals, local)
				winner.ID, winner.Type, winner.Indexed = "local:"+local.Release.ID, SearchResultLocal, nil
				winner.Local = new(local.SearchLocal())
				winner.Publisher = local.ListingRevision.PublisherID
				all = append(all, winner)
				// The local result carries the ID, but sorts by the label when available.
				if local.Display != nil && item.Publisher != "" {
					winner.Publisher = item.Publisher
				}
			} else {
				indexed = append(indexed, item)
			}
			expected = append(expected, winner)
		}
		// Independently selected winners verify precedence before exercising the
		// paged service ports, whose durable rows already exclude shadowed copies.
		dedup := deduplicateCatalogResults(rapid.Permutation(all).Draw(rt, "source order"))
		wantIDs, gotIDs := make([]string, 0, len(expected)), make([]string, 0, len(dedup))
		for _, item := range expected {
			wantIDs = append(wantIDs, item.ID)
		}
		for _, item := range dedup {
			gotIDs = append(gotIDs, item.ID)
		}
		slices.Sort(wantIDs)
		slices.Sort(gotIDs)
		if !reflect.DeepEqual(wantIDs, gotIDs) {
			rt.Fatalf("typed identity precedence: got %v want %v", gotIDs, wantIDs)
		}
		sort.Slice(expected, func(i, j int) bool { return propertySearchLess(expected[i], expected[j], order) })
		// Compare the opaque decoded position to an independently materialized
		// tuple; do not reuse production position/sorting helpers in the ports.
		after := func(item CatalogSearchResult, p *CatalogSearchPosition) bool {
			if p == nil {
				return true
			}
			// The repositories compare stored keys to the cursor as supplied.
			// Normalizing a malformed cursor in the comparator would hide it.
			if p.DisplayName != propertySearchName(p.DisplayName) || p.SortValue != propertySearchName(p.SortValue) {
				rt.Fatalf("unnormalized continuation keys: name=%q sort=%q", p.DisplayName, p.SortValue)
			}
			previous := CatalogSearchResult{ID: p.ResultID, DisplayName: p.DisplayName, Score: p.Score, Publisher: p.SortValue, Kind: Kind(p.SortValue)}
			return propertySearchLess(previous, item, order)
		}
		const initialLocal, initialIndexed = "local-1", "indexed-1"
		localGeneration, indexedGeneration := initialLocal, initialIndexed
		repo := &unifiedSearchRepository{search: func(_ context.Context, tenant string, request CatalogSearchRepositoryRequest) (CatalogSearchRepositoryPage, error) {
			if tenant != "tenant-1" || !slices.Equal(request.Query.Tags, []string{"keep"}) || request.Query.Order != order {
				rt.Fatal("local query lost its tenant/filter/order context")
			}
			projection := func(row CatalogSummary) CatalogSearchResult {
				publisher := row.ListingRevision.PublisherID
				if row.Display != nil && row.Display.PublisherName != "" {
					publisher = row.Display.PublisherName
				}
				return CatalogSearchResult{ID: "local:" + row.Release.ID, DisplayName: row.ListingRevision.DisplayName, Score: row.RelevanceScore, Kind: row.Resource.Kind, Publisher: publisher}
			}
			items := []CatalogSummary{}
			for _, row := range locals {
				if after(projection(row), request.After) {
					items = append(items, row)
				}
			}
			sort.Slice(items, func(i, j int) bool { return propertySearchLess(projection(items[i]), projection(items[j]), order) })
			more := len(items) > request.Limit
			return CatalogSearchRepositoryPage{Items: items[:min(request.Limit, len(items))], HasMore: more, Total: len(locals), Generation: localGeneration}, nil
		}}
		external := unifiedFederatedSearcher{search: func(_ context.Context, request FederatedCatalogSearchRequest) (FederatedCatalogSearchPage, error) {
			if !slices.Equal(request.Query.Tags, []string{"keep"}) || request.Query.Order != order {
				rt.Fatal("indexed query lost its filter/order context")
			}
			items := []CatalogSearchResult{}
			for _, row := range indexed {
				if after(row, request.After) {
					items = append(items, row)
				}
			}
			sort.Slice(items, func(i, j int) bool { return propertySearchLess(items[i], items[j], order) })
			more := len(items) > request.Limit
			return FederatedCatalogSearchPage{Indexed: items[:min(request.Limit, len(items))], HasMore: more, IndexedTotal: len(indexed), Generation: indexedGeneration}, nil
		}}
		service := newUnifiedSearchTestService(t, repo, external)
		query := SearchQuery{Limit: limit, Order: order, Tags: []string{"keep"}}
		visited, cursors := []string{}, map[string]bool{}
		firstCursor := ""
		pages := (count + limit - 1) / limit
		for number := range pages {
			page, err := service.Search(unifiedReaderContext(), query)
			if err != nil || page.Tier != "core" || page.Partial || page.DurableTotal != count {
				rt.Fatalf("complete page=%+v error=%v", page, err)
			}
			if len(page.Items) != min(limit, count-number*limit) || (page.NextCursor != "") != (number < pages-1) {
				rt.Fatalf("page %d has incorrect size or terminal continuation: items=%d cursor=%t", number+1, len(page.Items), page.NextCursor != "")
			}
			for _, item := range page.Items {
				if !slices.Contains(item.Tags, "keep") {
					rt.Fatal("explicit filter was lost")
				}
				visited = append(visited, item.ID)
			}
			if page.NextCursor == "" {
				break
			}
			if cursors[page.NextCursor] {
				rt.Fatal("continuation repeated")
			}
			cursors[page.NextCursor] = true
			if firstCursor == "" {
				firstCursor = page.NextCursor
			}
			query.Cursor = page.NextCursor
		}
		wantIDs = wantIDs[:0]
		for _, item := range expected {
			wantIDs = append(wantIDs, item.ID)
		}
		if !reflect.DeepEqual(visited, wantIDs) {
			rt.Fatalf("traversal got=%v want=%v order=%q", visited, wantIDs, order)
		}
		query.Cursor = firstCursor
		changed := query
		changed.Tags = []string{"other"}
		if _, err := service.Search(unifiedReaderContext(), changed); ErrorCodeOf(err) != CodeInvalidArgument {
			rt.Fatalf("changed binding did not refuse: %v", err)
		}
		for _, generations := range []struct{ local, indexed string }{{"local-2", initialIndexed}, {initialLocal, "indexed-2"}} {
			localGeneration, indexedGeneration = generations.local, generations.indexed
			page, err := service.Search(unifiedReaderContext(), query)
			if ErrorCodeOf(err) != CodeInvalidArgument || len(page.Items) != 0 || page.NextCursor != "" {
				rt.Fatalf("stale cursor with local=%q indexed=%q returned %d items, cursor=%t, error=%v", localGeneration, indexedGeneration, len(page.Items), page.NextCursor != "", err)
			}
		}
	})
}

func TestPropertySearchCompleteHybridLiveTraversal(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		s, f, actor := newSemanticSearchTest(t)
		actor.Roles = []identity.Role{identity.RoleTenantAdmin}
		ctx := identityfixture.WithActor(rt.Context(), actor)

		// Lexical/semantic ranks (1,3) and (2,2) tie on display score.
		// Sorting by that score and name would reverse the precise RRF60 order.
		durable := hybridDurablePage().Items
		durable[0].Local.ListingRevision.Description = "Find"
		durable[0].Local.ListingRevision.Tags = []string{"find"}
		durable[1].Result.Description = "Find"
		durable[0].Position.Rank = int64(math.Round((1.0/61 + 1.0/63) * 1e12))
		durable[1].Position.Rank = int64(math.Round(2.0 / 62 * 1e12))
		durable[0].Local.RelevanceScore, durable[1].Result.Score = 98, 98
		// Semantic rank 1 alone, then lexical ranks 3 onward alone.
		singleRanks := []int{1, 3, 4, 5, 6, 7}
		extra := rapid.IntRange(1, len(singleRanks)).Draw(rt, "additional durable rows")
		for i, rank := range singleRanks[:extra] {
			item := durable[1]
			item.Result.Identifier = fmt.Sprintf("urn:air:remote.example:agent:item-%d", i)
			item.Result.DisplayName = fmt.Sprintf("Item %d", i)
			item.Result.Description = ""
			if i > 0 {
				item.Result.Tags = []string{"find"}
			}
			item.Result.Version, item.Result.VersionPresent = "", false
			item.Result.ID = IndexedSearchResultID(item.Result.Identifier, "", false)
			score := 1 / float64(60+rank)
			item.Result.Score = int(math.Round(score * 61 * 50))
			item.Position.ID = item.Result.ID
			item.Position.SortName = propertySearchName(item.Result.DisplayName)
			item.Position.Rank = int64(math.Round(score * 1e12))
			durable = append(durable, item)
		}
		// Identity probes see the whole population, even beyond the current page.
		count := len(durable)
		population := semanticSearchFixture{page: SemanticSearchPage{Items: durable}}
		f.searchHook = func(r SemanticSearchRequest) (SemanticSearchPage, error) {
			if r.IdentityProbes != nil {
				return population.Search(ctx, r)
			}
			start := 0
			if r.After != nil {
				start = 1 + slices.IndexFunc(durable, func(item SemanticSearchItem) bool { return item.Position == *r.After })
				if start == 0 {
					rt.Fatalf("unknown durable continuation: %+v", *r.After)
				}
			}
			end := min(start+r.Query.Limit, count)
			return SemanticSearchPage{Items: durable[start:end], Total: count, HasMore: end < count}, nil
		}

		// Live results match "find" in the name, sometimes also in the
		// description. Both scores exceed the single-rank durable scores.
		live := func(identifier, version string, present bool) CatalogSearchResult {
			item := hybridLiveResult(identifier, version, present, 60)
			item.DisplayName = "Find"
			if rapid.Bool().Draw(rt, "description match") {
				item.Description = "Find"
				item.Score = 70
			}
			return item
		}
		last := durable[count-1].Result
		groups := rapid.IntRange(1, 6).Draw(rt, "live groups")
		tail := make([]CatalogSearchResult, 0, 2+2*groups)
		tail = append(tail, live(last.Identifier, "1", true))
		// Also exercise the Catalog port's absent/empty distinction. Real
		// Registry peers must omit the version or send a nonempty value.
		if rapid.Bool().Draw(rt, "explicit empty version") {
			tail = append(tail, live(last.Identifier, "", true))
		}
		for i := range groups {
			id := fmt.Sprintf("urn:air:peer.example:agent:pair-%d", i)
			tail = append(tail, live(id, "", false), live(id, "1", true))
		}
		window := append(slices.Clone(tail),
			live(durable[1].Result.Identifier, "1", true),
			live(last.Identifier, "", false))
		window = rapid.Permutation(window).Draw(rt, "peer order")
		service := &SearchService{local: s, federated: snapshotLiveSearcher{live: func(context.Context, FederatedCatalogSearchRequest) (FederatedCatalogSearchPage, error) {
			return FederatedCatalogSearchPage{Live: window, ReplayFingerprint: strings.Repeat("a", 64)}, nil
		}}}

		local := durable[0].Local
		want := []CatalogSearchResult{{ID: "local:" + local.Release.ID, Type: SearchResultLocal,
			Identifier: local.Resource.CanonicalIdentifier, Version: local.Version.Version, VersionPresent: true, Score: 98}}
		for _, item := range durable[1:] {
			want = append(want, item.Result)
		}
		sort.Slice(tail, func(i, j int) bool { return propertySearchLess(tail[i], tail[j], "") })
		want = append(want, tail...)
		// Traverse the same population twice. The first page either hides the
		// duplicated durable row or reaches the boundary with the live tail.
		for _, limit := range []int{
			rapid.IntRange(1, count-1).Draw(rt, "small page"),
			rapid.IntRange(count, len(want)).Draw(rt, "large page"),
		} {
			checkHybridTraversal(rt, ctx, service, want, count, limit)
		}
	})
}

func checkHybridTraversal(t *rapid.T, ctx context.Context, service *SearchService, want []CatalogSearchResult, durable, limit int) {
	query := SearchQuery{Text: "find", Limit: limit}
	seen := make(map[string]bool, len(want))
	for start := 0; start < len(want); start += limit {
		end := min(start+limit, len(want))
		page, err := service.Search(ctx, query)
		if err != nil || page.Tier != "hybrid" || page.Partial || page.DurableTotal != durable {
			t.Fatalf("offset %d limit %d: page=%+v error=%v", start, limit, page, err)
		}
		if len(page.Items) != end-start || (page.NextCursor != "") != (end < len(want)) {
			t.Fatalf("offset %d limit %d: items=%d continuation=%t", start, limit, len(page.Items), page.NextCursor != "")
		}
		liveCount := 0
		for i, got := range page.Items {
			expected := want[start+i]
			if seen[got.ID] {
				t.Fatalf("repeated result at position %d: %s", start+i, got.ID)
			}
			seen[got.ID] = true
			if got.ID != expected.ID || got.Type != expected.Type || got.Score != expected.Score || got.Identifier != expected.Identifier ||
				got.Version != expected.Version || got.VersionPresent != expected.VersionPresent {
				t.Fatalf("position %d limit %d: got %+v want %+v", start+i, limit, got, expected)
			}
			if expected.Type == SearchResultLive {
				liveCount++
			}
		}
		if page.LiveCount != liveCount {
			t.Fatalf("offset %d limit %d: liveCount=%d want %d", start, limit, page.LiveCount, liveCount)
		}
		query.Cursor = page.NextCursor
	}
}
