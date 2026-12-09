//go:build functional

package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/artwork"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/ratings"
)

// This fixture qualifies the real media adapter, tenant-assigned private route,
// scoped TLS trust and redirect refusal without any external image host.
func TestArtworkOwnedTLSPrivateRouteAndCredentialIsolation(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	var contacts atomic.Int32
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contacts.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("X-Api-Key") != "" || r.TLS == nil || len(r.TLS.PeerCertificates) != 0 {
			t.Error("image request inherited credentials")
		}
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/image", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(encoded.Bytes())
	}))
	defer peer.Close()
	origin, err := fetcher.NormalizeOrigin(peer.URL, false)
	if err != nil {
		t.Fatal(err)
	}
	const tenant = "00000000-0000-7000-8000-000000000001"
	cfg := config.Defaults()
	cfg.Environment = "test"
	cfg.Federation.Policy.Public = config.FederationPublicPolicy{Mode: fetcher.PublicDisabled}
	cfg.Federation.Policy.PrivateProfiles = []config.FederationPrivateProfile{{Name: "fixture-media", Origins: []string{origin}, AddressRanges: []string{"127.0.0.1/32"}, AssignedTenantIDs: []string{tenant}, TransportRef: "direct", TrustBundlePEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: peer.Certificate().Raw})}}
	cfg.ListingMedia.AllowedOrigins = []config.MediaOrigin{{Origin: origin, NetworkProfile: "fixture-media"}}
	cfg.Federation.PolicyDigest = "sha256:" + strings.Repeat("1", 64)
	policy, err := federationRoutingPolicy(cfg, "owned-artwork-test")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Federation.PolicyDigest = policy.Digest
	router, err := fetcher.NewRouter(policy, nil)
	if err != nil {
		t.Fatal(err)
	}
	s, err := newArtworkService(cfg, router)
	if err != nil {
		t.Fatal(err)
	}
	input := artwork.Input{SchemaVersion: 1, Icon: &artwork.AssetInput{URL: peer.URL + "/image", Alt: "Owned test image", Rights: &artwork.Rights{Basis: "owned", Attribution: "Catalog synthetic TLS fixture"}}}
	descriptor, err := s.Seal(context.Background(), tenant, input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Deliver(context.Background(), tenant, *descriptor.Icon, true, false); err != nil {
		t.Fatal(err)
	}
	if contacts.Load() != 2 {
		t.Fatalf("expected one seal and delivery contact, got %d", contacts.Load())
	}
	if _, err = s.Deliver(context.Background(), "00000000-0000-7000-8000-000000000002", *descriptor.Icon, true, false); !errors.Is(err, artwork.ErrUnavailable) {
		t.Fatalf("unassigned tenant bypassed route: %v", err)
	}
	if contacts.Load() != 2 {
		t.Fatal("unassigned tenant contacted image host")
	}
	for _, denyOrigin := range []bool{false, true} {
		deniedPolicy := policy
		if denyOrigin {
			deniedPolicy.DeniedOrigins = []string{origin}
		} else {
			deniedPolicy.DeniedAddressPrefixes = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
		}
		deniedRouter, denyErr := fetcher.NewRouter(deniedPolicy, nil)
		if denyErr != nil {
			t.Fatal(denyErr)
		}
		deniedService, denyErr := newArtworkService(cfg, deniedRouter)
		if denyErr != nil {
			t.Fatal(denyErr)
		}
		if _, denyErr = deniedService.Deliver(t.Context(), tenant, *descriptor.Icon, true, false); !errors.Is(denyErr, artwork.ErrUnavailable) {
			t.Fatalf("test loopback bypassed global denial: %v", denyErr)
		}
		if contacts.Load() != 2 {
			t.Fatal("denied test loopback reached HTTP")
		}
	}
	mutable := artwork.Asset{AssetInput: artwork.AssetInput{URL: peer.URL + "/redirect"}}
	if _, err = s.Deliver(context.Background(), tenant, mutable, true, true); !errors.Is(err, artwork.ErrUnavailable) {
		t.Fatalf("redirect accepted: %v", err)
	}
	if contacts.Load() != 3 {
		t.Fatal("redirect followed to image")
	}
	policy.PrivateRoutes[0].TrustBundlePEM = nil
	untrusted, err := fetcher.NewRouter(policy, nil)
	if err != nil {
		t.Fatal(err)
	}
	s, err = newArtworkService(cfg, untrusted)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Deliver(context.Background(), tenant, *descriptor.Icon, true, false); !errors.Is(err, artwork.ErrUnavailable) {
		t.Fatalf("private TLS accepted without trust: %v", err)
	}
	if contacts.Load() != 3 {
		t.Fatal("untrusted TLS reached HTTP handler")
	}
}

func TestLiveArtworkAndRatingReceiptsFollowReloadedPolicy(t *testing.T) {
	var imageBytes bytes.Buffer
	if err := png.Encode(&imageBytes, image.NewNRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	imageRequested, serveImage := make(chan struct{}), make(chan struct{})
	releaseImage := sync.OnceFunc(func() { close(serveImage) })
	var holdImage atomic.Bool
	var contacts, imageContacts atomic.Int32
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contacts.Add(1)
		switch {
		case r.URL.Path == "/ard/v1/search" && r.Method == http.MethodGet:
			w.WriteHeader(http.StatusMethodNotAllowed)
		case r.URL.Path == "/ard/v1/search" && r.Method == http.MethodPost:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[{"identifier":"urn:air:peer.example:default:agent","version":"1.0.0","displayName":"Fixture agent","type":"application/a2a-agent-card+json","data":{"name":"Fixture agent"},"score":91,"source":"https://peer.example/"}]}`)
		case r.URL.Path == "/image.png" && r.Method == http.MethodGet:
			imageContacts.Add(1)
			if holdImage.Swap(false) {
				close(imageRequested)
				select {
				case <-serveImage:
				case <-r.Context().Done():
					return
				}
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(imageBytes.Bytes())
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer peer.Close()
	defer releaseImage()

	directory := t.TempDir()
	policy := reloadFixturePolicy(t, peer, directory)
	cfg := localRuntimeConfig()
	cfg.HTTP.RequestTimeout.Duration = 8 * time.Second
	cfg.HTTP.WriteTimeout.Duration = 15 * time.Second
	cfg.HTTP.ShutdownTimeout.Duration = 15 * time.Second
	cfg.Federation.RequestTimeout.Duration = 5 * time.Second
	cfg.EgressPolicyReload = true
	cfg.Federation.PolicyFile = filepath.Join(directory, "policy.json")
	cfg.ListingMedia.AllowedOrigins = []config.MediaOrigin{{Origin: peer.URL, NetworkProfile: "peer"}}
	cfg.Discovery.Hosts[0].Mode = string(federation.AudienceAuthenticated)
	cfg.Auth.DevelopmentTokens["fixture-admin"] = config.DevelopmentUser{Subject: "fixture-admin", TenantID: reloadTenantA, Roles: []identity.Role{identity.RoleTenantAdmin, identity.RoleSourceAdmin}}
	writeReloadPolicy(t, cfg.Federation.PolicyFile, policy)
	instance := buildReloadFixture(t, cfg)
	if len(instance.EgressReloaders) != 1 {
		t.Fatal("expected one file-backed federation reloader")
	}
	state, ok := instance.EgressReloaders[0].(*egressPolicy[federationGeneration])
	if !ok {
		t.Fatal("missing federation policy reloader")
	}
	ctx := reloadActor(t, reloadTenantA)
	inspection, err := instance.Federation.InspectWithAccess(ctx, federation.InspectionInput{URL: peer.URL + "/ard/v1/search", NetworkProfile: "peer"})
	if err != nil {
		t.Fatal(err)
	}
	source, err := instance.Federation.Connect(ctx, federation.ConnectInput{
		InspectionID: inspection.ID, DisplayName: "Owned registry", Scope: federation.Scope{Kinds: []catalog.Kind{catalog.KindAgent}},
		RetrievalMode: federation.RetrievalLive, UpdateMode: federation.UpdateManual, ArtworkEnabled: true,
		Live: federation.LivePolicy{Enabled: true, QueryPrivacyAcknowledged: true}, Reason: "Approve local fixture",
		DiscoveryAssignments: []federation.DiscoveryAssignment{{Host: cfg.Discovery.Hosts[0].Host, Audience: federation.AudienceAuthenticated}},
	})
	if err != nil || source.EgressApproval == "" {
		t.Fatalf("connect approved live source: %s, %v", source.ID, err)
	}
	api := httptest.NewServer(instance.HTTP.Handler())
	defer func() {
		releaseImage()
		api.Close()
	}()
	client := api.Client()
	client.Timeout = 10 * time.Second

	type response struct {
		status int
		etag   string
		body   []byte
		err    error
	}
	post := func(path, key, etag string, body []byte) response {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, api.URL+path, bytes.NewReader(body))
		if err != nil {
			return response{err: err}
		}
		request.Header.Set("Authorization", "Bearer fixture-admin")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", key)
		request.Header.Set("If-Match", etag)
		reply, err := client.Do(request)
		if err != nil {
			return response{err: err}
		}
		defer func() { _ = reply.Body.Close() }()
		raw, err := io.ReadAll(io.LimitReader(reply.Body, 1<<20))
		return response{status: reply.StatusCode, etag: reply.Header.Get("ETag"), body: raw, err: err}
	}
	requireStatus := func(reply response, status int) {
		t.Helper()
		if reply.err != nil || reply.status != status {
			t.Fatalf("expected HTTP %d, got %d: %s (%v)", status, reply.status, reply.body, reply.err)
		}
		if status == http.StatusPreconditionFailed {
			var problem struct {
				Code catalog.ErrorCode `json:"code"`
			}
			if err := json.Unmarshal(reply.body, &problem); err != nil || problem.Code != catalog.CodePreconditionFailed {
				t.Fatalf("stale policy returned %s (%v)", reply.body, err)
			}
		}
	}
	encode := func(body any) []byte {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	search := func() catalog.CatalogSearchResult {
		t.Helper()
		reply := post("/api/v1/catalog/search", "", "", []byte(`{"text":"fixture agent","origins":["live"],"limit":1}`))
		requireStatus(reply, http.StatusOK)
		var page catalog.CatalogSearchResponse
		if err := json.Unmarshal(reply.body, &page); err != nil || len(page.Items) != 1 {
			t.Fatalf("expected one live result: %s (%v)", reply.body, err)
		}
		item := page.Items[0]
		if item.Live == nil || item.Live.SourceID != source.ID || item.Artwork == nil || item.Artwork.Receipt == "" || item.Ratings == nil || item.Ratings.Receipt == "" {
			t.Fatal("live search did not return both receipts for the approved source")
		}
		return item
	}

	initial := search()
	target := federation.ArtworkTarget{SourceID: source.ID, PresentationGeneration: initial.Live.PresentationGeneration, Identifier: initial.Identifier,
		Version: initial.Version, VersionPresent: initial.VersionPresent, Kind: initial.Kind}
	ratingTarget := ratings.Target{Origin: "foreign", SourceID: target.SourceID, PresentationGeneration: target.PresentationGeneration,
		Identifier: target.Identifier, Version: target.Version, VersionPresent: target.VersionPresent, Kind: target.Kind}
	rating := func(receipt string, score int) []byte {
		return encode(map[string]any{"target": ratingTarget, "receipt": receipt, "score": score})
	}
	override := func(receipt string) []byte {
		asset := artwork.AssetInput{URL: peer.URL + "/image.png", Alt: "Owned fixture", Rights: &artwork.Rights{Basis: "owned", Attribution: "Synthetic fixture"}}
		return encode(map[string]any{"target": target, "receipt": receipt, "reason": "Use owned presentation artwork",
			"icon": map[string]any{"mode": "replace", "asset": asset}, "screenshots": map[string]string{"mode": "inherit"}})
	}
	firstRating := post("/api/v1/ratings", "rating-first", "", rating(initial.Ratings.Receipt, 3))
	requireStatus(firstRating, http.StatusCreated)
	if firstRating.etag != `"rev-1"` {
		t.Fatalf("initial rating ETag %q", firstRating.etag)
	}

	artworkPath := "/api/v1/federation/sources/" + source.ID + "/artwork"
	initialOverride := override(initial.Artwork.Receipt)
	done := make(chan response, 1)
	holdImage.Store(true)
	go func() { done <- post(artworkPath, "artwork-in-flight", "", initialOverride) }()
	select {
	case <-imageRequested:
	case reply := <-done:
		t.Fatalf("image verification did not start: %d %s (%v)", reply.status, reply.body, reply.err)
	case <-time.After(5 * time.Second):
		t.Fatal("image verification did not reach the fixture")
	}
	before := state.active.Load()
	policy.Revision++
	writeReloadPolicy(t, cfg.Federation.PolicyFile, policy)
	state.reload(ctx)
	if after := state.active.Load(); after == before || after.digest == before.digest || !after.value.approval.Approves(source) {
		t.Fatal("unrelated revision did not activate while preserving source approval")
	}
	releaseImage()
	requireStatus(<-done, http.StatusPreconditionFailed)
	if _, err := instance.Federation.GetArtworkOverride(ctx, target); catalog.ErrorCodeOf(err) != catalog.CodeNotFound {
		t.Fatalf("in-flight request retained an override: %v", err)
	}
	beforeReplay := contacts.Load()
	requireStatus(post(artworkPath, "artwork-stale-receipt", "", initialOverride), http.StatusPreconditionFailed)
	requireStatus(post("/api/v1/ratings", "rating-stale-receipt", firstRating.etag, rating(initial.Ratings.Receipt, 4)), http.StatusPreconditionFailed)
	if contacts.Load() != beforeReplay || imageContacts.Load() != 1 {
		t.Fatal("stale receipts caused outbound requests")
	}

	fresh := search()
	if fresh.Identifier != initial.Identifier || fresh.Live.SourceRevision != initial.Live.SourceRevision || fresh.Artwork.Receipt == initial.Artwork.Receipt || fresh.Ratings.Receipt == initial.Ratings.Receipt {
		t.Fatal("refresh did not issue new receipts for the same source revision")
	}
	ratingRead := encode(map[string]any{"target": ratingTarget, "receipt": fresh.Ratings.Receipt})
	requireRating := func(score int, revision int64) {
		t.Helper()
		reply := post("/api/v1/ratings/read", "", "", ratingRead)
		requireStatus(reply, http.StatusOK)
		var view ratings.View
		if err := json.Unmarshal(reply.body, &view); err != nil || view.Own == nil || view.Own.Revision != revision || view.Own.Score != score {
			t.Fatalf("expected retained score %d and revision %d: %s (%v)", score, revision, reply.body, err)
		}
	}
	requireRating(3, 1)
	secondRating := post("/api/v1/ratings", "rating-fresh-receipt", firstRating.etag, rating(fresh.Ratings.Receipt, 4))
	requireStatus(secondRating, http.StatusOK)
	if secondRating.etag != `"rev-2"` {
		t.Fatalf("successor rating ETag %q", secondRating.etag)
	}
	requireRating(4, 2)
	replaced := post(artworkPath, "artwork-fresh-receipt", "", override(fresh.Artwork.Receipt))
	requireStatus(replaced, http.StatusOK)
	saved, err := instance.Federation.GetArtworkOverride(ctx, target)
	if err != nil || saved.Revision != 1 || saved.Icon.Asset == nil || saved.Icon.Asset.URL != peer.URL+"/image.png" || imageContacts.Load() != 2 {
		t.Fatalf("fresh artwork was not retained: revision=%d, image contacts=%d, err=%v", saved.Revision, imageContacts.Load(), err)
	}
}
