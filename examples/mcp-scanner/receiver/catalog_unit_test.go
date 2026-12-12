package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	sdk "github.com/open-agentic-catalog/open-agentic-catalog/sdk/go"
)

// Keep the raw JSON and the SDK's decoded view of it together. In particular,
// absent and null counters can both decode to an ordinary zero.
func catalogJSON(t *testing.T, path, body string) catalogReader {
	t.Helper()
	transport := mcpTransportFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != path {
			t.Errorf("got %s %s, want GET %s", r.Method, r.URL.Path, path)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})
	c, err := sdk.NewClientWithResponses("https://catalog.invalid", sdk.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCatalogReleaseReadRejectsAmbiguousEvidence(t *testing.T) {
	a, _, c, _, _ := fixtureApplication()
	if _, _, err := readRecord(t.Context(), c, "bad-id", tenant, a.mappings, fixed); errorCode(err) != "invalid_release" || c.calls != 0 {
		t.Fatal("invalid release reached the Catalog", err)
	}
	valid := string(fixtureJSON(recordFixture()))
	for _, tc := range []struct{ body, code string }{
		{valid, ""},
		{`{"source":"indexed",` + strings.TrimPrefix(valid, "{"), "invalid_catalog_record"},
		{valid[:len(valid)-1], "catalog_unavailable"},
	} {
		client := catalogJSON(t, "/api/v1/catalog/resources/"+release, tc.body)
		ref, m, err := readRecord(t.Context(), client, release, tenant, a.mappings, fixed)
		if tc.code == "" {
			if err != nil || m == nil || *m != testMapping || ref.ReleaseID != release {
				t.Fatal("valid Catalog record lost its binding", err)
			}
		} else if errorCode(err) != tc.code || ref != (reference{}) || m != nil {
			t.Fatalf("malformed response returned reference=%v mapping=%v err=%v", ref, m, err)
		}
	}
}

func TestCatalogDeprecatedReleaseSunset(t *testing.T) {
	sunset := fixed.Add(2 * time.Microsecond)
	for _, tc := range []struct {
		name       string
		start, end time.Time
		state      string
	}{
		{"before", fixed, sunset.Add(-time.Microsecond), "eligible_at_check"},
		{"at", sunset, sunset, ""},
		{"after", sunset.Add(time.Microsecond), sunset.Add(time.Microsecond), ""},
		{"during collection", fixed, sunset, "historical"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, s, catalog, collector, scanner := fixtureApplication()
			a.store = &processorStore{memoryStore: s}
			catalog.record.Release.State = "deprecated"
			catalog.record.Release.SunsetAt = &sunset
			now := tc.start
			a.now = func() time.Time { return now }
			collector.after = func() { now = tc.end }
			if err := a.process(t.Context()); err != nil {
				t.Fatal(err)
			}
			if s.pending != nil || s.finished != 1 || s.retried != 0 {
				t.Fatal("expected one terminal receipt")
			}
			if tc.state == "" {
				if s.code != "ineligible_catalog_record" || s.last != nil || len(s.lastRaw) != 0 ||
					catalog.calls != 1 || scanner.identities != 0 || collector.calls != 0 || scanner.scans != 0 {
					t.Fatal("sunset must stop assessment before collection")
				}
				return
			}
			o := s.last
			if catalog.calls != 2 || collector.calls != 1 || scanner.scans != 1 || len(s.lastRaw) == 0 ||
				o == nil || o.State != tc.state || !o.CheckedAt.Equal(tc.end) {
				t.Fatalf("expected a retained %s scan at %v, got %+v", tc.state, tc.end, o)
			}
			if tc.state == "historical" {
				if o.EligibleAt != nil || o.Failure != "release_or_access_changed" {
					t.Fatal("sunset during collection left an eligible observation")
				}
			} else if o.EligibleAt == nil || !o.EligibleAt.Equal(tc.end) {
				t.Fatal("deprecated release before sunset lost its eligibility check")
			}
		})
	}
}

func TestCatalogRequiresOneMappedPrimaryRemote(t *testing.T) {
	valid := recordFixture()
	primary := valid.VersionRevision.Representations[0]
	primary.MediaType = "application/vnd.mcp.server+json"
	secondary := primary
	secondary.Id, secondary.Role = uuid.MustParse(eventID), "metadata"
	secondary.ContentDigest = "sha256:" + strings.Repeat("a", 64)
	valid.VersionRevision.Representations = []sdk.Representation{secondary, primary}
	ref, _, err := validateRecord(valid, release, tenant, []mapping{testMapping}, fixed)
	want := reference{
		TenantID: tenant, NamespaceID: namespace, ResourceID: resource, ReleaseID: release,
		ListingRevisionID: valid.ListingRevision.Id.String(), ListingDigest: valid.ListingRevision.Digest,
		VersionRevisionID: valid.VersionRevision.Id.String(), ContentSetDigest: valid.VersionRevision.ContentSetDigest,
		RepresentationID: primary.Id.String(), RepresentationDigest: primary.ContentDigest, Endpoint: testMapping.Endpoint,
	}
	if err != nil || ref != want {
		t.Fatalf("mapped primary reference = %+v, %v, want %+v", ref, err, want)
	}

	for _, tc := range []struct {
		name   string
		change func(*sdk.CatalogRecord)
	}{
		{"missing linked ID", func(r *sdk.CatalogRecord) {
			r.Version.Id, r.VersionRevision.ResourceVersionId = uuid.Nil, uuid.Nil
		}},
		{"no remotes", func(r *sdk.CatalogRecord) {
			delete(*r.VersionRevision.Representations[0].Data, "remotes")
		}},
		{"non-object remote", func(r *sdk.CatalogRecord) {
			(*r.VersionRevision.Representations[0].Data)["remotes"] = []any{testMapping.Endpoint}
		}},
		{"repeated endpoint", func(r *sdk.CatalogRecord) {
			entry := map[string]any{"type": "streamable-http", "url": testMapping.Endpoint}
			(*r.VersionRevision.Representations[0].Data)["remotes"] = []any{entry, entry}
		}},
		{"two matching primary representations", func(r *sdk.CatalogRecord) {
			r.VersionRevision.Representations = []sdk.Representation{secondary, primary}
			r.VersionRevision.Representations[0].Role = "primary"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := recordFixture()
			tc.change(&r)
			ref, m, err := validateRecord(r, release, tenant, []mapping{testMapping}, fixed)
			if err == nil || m != nil || ref != (reference{}) {
				t.Fatal("invalid binding selected a destination", err)
			}
		})
	}
}
