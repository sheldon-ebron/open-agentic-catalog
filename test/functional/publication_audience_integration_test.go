//go:build integration

package functional_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

// audienceSnapshot pairs the immutable document identities with their publication state.
type audienceSnapshot struct {
	ID         string `json:"id"`
	Generation int64  `json:"generation"`
	Audience   string `json:"audience"`
	State      string `json:"state"`
	ARDTag     string `json:"etag"`
	AITag      string `json:"aiCatalogEtag"`
	ARDDigest  string `json:"ardContentDigest"`
	AIDigest   string `json:"aiCatalogContentDigest"`
}

func qualifyPublicationAudienceChange(ctx context.Context, t *testing.T, f processFixture, owner *pgx.Conn, cfg config.Config, apiDSN string) {
	t.Helper()
	f.t = t
	const host = "publication-audience.example.test"
	const snapshots = "/api/v1/publication/snapshots"
	cfg.Discovery.Hosts = append(slices.Clone(cfg.Discovery.Hosts), config.DiscoveryHost{
		Host: host, TenantID: f.tenantID, PublisherDomain: host, Mode: "authenticated",
	})

	build := func(audience string) audienceSnapshot {
		t.Helper()
		reply := f.request(ctx, cfg.HTTP.Address, http.MethodPost, snapshots, "local-publisher", `{"host":"`+host+`"}`, 201,
			map[string]string{"Idempotency-Key": "build-" + audience})
		var candidate audienceSnapshot
		decodeProcessJSON(t, reply, &candidate)
		if candidate.ID == "" || candidate.Generation < 1 || candidate.Audience != audience || candidate.State != "candidate" || candidate.ARDTag == "" {
			t.Fatalf("unexpected %s candidate: %+v", audience, candidate)
		}
		return candidate
	}
	activate := func(candidate audienceSnapshot) audienceSnapshot {
		t.Helper()
		reply := f.request(ctx, cfg.HTTP.Address, http.MethodPost, snapshots+"/"+candidate.ID+":activate", "local-publisher",
			`{"host":"`+host+`","reason":"Activate the matching audience"}`, 200,
			map[string]string{"Idempotency-Key": "activate-" + candidate.Audience, "If-Match": candidate.ARDTag})
		var active audienceSnapshot
		decodeProcessJSON(t, reply, &active)
		candidate.State = "active"
		if active != candidate {
			t.Fatalf("activation changed snapshot identity: got %+v, want %+v", active, candidate)
		}
		return active
	}
	checkStored := func(want ...audienceSnapshot) {
		t.Helper()
		rows, err := owner.Query(ctx, `SELECT id::text, generation, document->>'audience', state,
etag, document->>'aiCatalogEtag', document->>'ardContentDigest', document->>'aiCatalogContentDigest'
FROM publication_snapshots WHERE tenant_id=$1 AND host=$2 AND document_family='catalog_bundle' ORDER BY generation`, f.tenantID, host)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[audienceSnapshot])
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("stored publications: got %+v, want %+v, err=%v", got, want, err)
		}
	}
	read := func(path, token, etag string, status int) settingsExchange {
		t.Helper()
		headers := map[string]string{}
		if etag != "" {
			headers["If-None-Match"] = etag
		}
		return processExchange(ctx, t, cfg.HTTP.Address, http.MethodGet, path, token, "", "", host, status, headers)
	}
	const ard = "/.well-known/ard.json"
	const ai = "/.well-known/ai-catalog.json"
	checkDocuments := func(s audienceSnapshot, token, cache string) {
		t.Helper()
		for _, doc := range []struct{ path, tag, digest string }{{ard, s.ARDTag, s.ARDDigest}, {ai, s.AITag, s.AIDigest}} {
			response := read(doc.path, token, "", 200)
			sum := sha256.Sum256(response.body)
			tag := `"` + hex.EncodeToString(sum[:]) + `"`
			digest := "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
			if doc.tag != tag || response.headers.Get("ETag") != tag || doc.digest != digest || response.headers.Get("Content-Digest") != digest || response.headers.Get("Cache-Control") != cache {
				t.Fatalf("%s %s document identity or cache policy disagrees with snapshot %s: %v", s.Audience, doc.path, s.ID, response.headers)
			}
			if doc.path == ard {
				var manifest publication.ARDManifest
				decodeProcessJSON(t, response.body, &manifest)
				if !slices.ContainsFunc(manifest.Entries, func(e publication.Entry) bool {
					return e.Identifier == "urn:air:"+host+":registry:open-agentic-catalog"
				}) {
					t.Fatal("served ARD document has no Registry entry for the configured host")
				}
			} else {
				var catalog publication.AICatalog
				decodeProcessJSON(t, response.body, &catalog)
				if catalog.Host.Identifier != "https://"+host {
					t.Fatal("served AI Catalog belongs to a different publisher")
				}
			}
			conditional := read(doc.path, token, doc.tag, 304)
			if len(conditional.body) != 0 || conditional.headers.Get("ETag") != doc.tag {
				t.Fatalf("%s conditional read lost its document validator", doc.path)
			}
		}
	}
	checkUnavailable := func(path, tag string) {
		t.Helper()
		reply := read(path, "", tag, 503)
		var problem struct {
			ErrorCode string          `json:"errorCode"`
			Entries   json.RawMessage `json:"entries"`
		}
		decodeProcessJSON(t, reply.body, &problem)
		if problem.ErrorCode != "PUBLICATION_NOT_READY" || problem.Entries != nil || reply.headers.Get("Cache-Control") != "no-store" || reply.headers.Get("ETag") != "" || reply.headers.Get("Content-Digest") != "" {
			t.Fatalf("anonymous %s read of the retained publication: code=%q headers=%v", path, problem.ErrorCode, reply.headers)
		}
	}

	stop := f.start(ctx, "api", apiDSN, f.configuration("authenticated-publication", cfg), cfg.HTTP.Address)
	private := activate(build("authenticated"))
	checkStored(private)
	checkDocuments(private, "local-reader", "private, no-cache, no-transform")
	read(ard, "", "", 401)
	read(ai, "", "", 401)
	stop()

	cfg.Discovery.Hosts[len(cfg.Discovery.Hosts)-1].Mode = "anonymous"
	stop = f.start(ctx, "api", apiDSN, f.configuration("anonymous-publication", cfg), cfg.HTTP.Address)
	checkUnavailable(ard, "")
	checkUnavailable(ard, private.ARDTag)
	checkUnavailable(ai, "")
	checkUnavailable(ai, private.AITag)
	checkStored(private)

	public := build("anonymous")
	if public.ID == private.ID || public.Generation <= private.Generation {
		t.Fatalf("candidate reused publication identity: %+v", public)
	}
	checkStored(private, public)
	checkUnavailable(ard, "")
	checkUnavailable(ai, "")
	public = activate(public)
	private.State = "retired"
	checkStored(private, public)
	checkDocuments(public, "", "public, no-cache, no-transform")
	stop()
}
