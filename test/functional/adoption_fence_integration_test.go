//go:build integration

package functional_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/demoarchive"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/httpserver"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/standards"
)

func qualifyProcessAdoptionFence(ctx context.Context, t *testing.T, f processFixture, owner *pgx.Conn, cfg config.Config, apiDSN, workerDSN string) {
	t.Helper()
	f.t = t
	const (
		profile     = "process-adoption-fence"
		manifest    = "/adoption-manifest"
		initialPath = "/adoption-first.zip"
		nextPath    = "/adoption-second.zip"
		identifier  = "urn:air:adoption-fixture.example:plugins:version-fence"
	)
	initial := processAdoptionArchive(t, "Initial archive")
	next := processAdoptionArchive(t, "Exact successor archive")
	initialDigest, nextDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(initial)), fmt.Sprintf("sha256:%x", sha256.Sum256(next))
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var nextRequests atomic.Int64
	archives := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" ||
			r.Header.Get("Accept") != catalog.PluginMediaZIP {
			t.Error("unexpected or credentialed request to the owned archive")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var body []byte
		switch r.URL.Path {
		case initialPath:
			body = initial
		case nextPath:
			body = next
			if nextRequests.Add(1) == 1 {
				close(entered)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
		default:
			t.Error("unexpected path at the owned archive")
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", catalog.PluginMediaZIP)
		_, _ = w.Write(body)
	}))
	t.Cleanup(archives.Close)
	allowlist := demoarchive.Allowlist{Format: 1, TenantID: f.tenantID, Entries: []demoarchive.Entry{
		{Path: initialPath, Digest: initialDigest, Size: len(initial)}, {Path: nextPath, Digest: nextDigest, Size: len(next)},
	}}
	raw, err := json.Marshal(allowlist)
	if err != nil {
		t.Fatal(err)
	}
	allowlistFile := filepath.Join(f.directory, "adoption-archives.json")
	if err := os.WriteFile(allowlistFile, raw, 0600); err != nil {
		t.Fatal(err)
	}
	trustFile := filepath.Join(f.directory, "adoption-archives.pem")
	if err := os.WriteFile(trustFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: archives.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}

	peer := &sourcePeer{replies: make(map[string]sourcePeerReply), requests: make(map[string][]sourcePeerRequest)}
	sourceServer := httptest.NewTLSServer(peer)
	t.Cleanup(sourceServer.Close)
	setManifest := func(version, archivePath, digest string, size int) {
		peer.set(manifest, sourcePeerReply{status: http.StatusOK, manifest: fmt.Sprintf(`{"entries":[
 {"identifier":%q,"version":%q,"displayName":"Owned Plugin","description":"An owned Plugin adoption fixture",
  "type":%q,"url":%q,"metadata":{"packageDigest":%q,"packageSize":%d}}]}`,
			identifier, version, catalog.PluginMediaZIP, archives.URL+archivePath, digest, size)})
	}
	setManifest("1.0.0", initialPath, initialDigest, len(initial))
	configureProcessFederationPolicy(t, f, &cfg, sourceServer, profile, []string{f.tenantID})
	cfg.Federation.VersionAdoptionEnabled = true
	other := cfg
	other.HTTP.Address = processAddress(ctx, t)
	other.HTTP.PublicBaseURL = "http://" + other.HTTP.Address
	configuration := f.configuration("adoption-federation", other)
	// The loopback source policy belongs to the API that manages the source and
	// to its worker. Native archive retrieval uses the exact development allowlist.
	authoring := cfg
	authoring.Environment = "development"
	authoring.Federation.PolicyFile = ""
	authoring.DemoArchives = config.DemoArchives{Origin: archives.URL, TrustBundleFile: trustFile, AllowlistFile: allowlistFile}
	stopAPI := f.start(ctx, "api", apiDSN, f.configuration("adoption-authoring", authoring), cfg.HTTP.Address)
	defer stopAPI()
	stopOther := f.start(ctx, "api", apiDSN, configuration, other.HTTP.Address)
	defer stopOther()
	stopWorker := f.start(ctx, "worker", workerDSN, configuration, cfg.Worker.OperationsAddress)
	defer stopWorker()

	fixture := processSourceFixture{processFixture: f, owner: owner, api: other.HTTP.Address, peer: sourceServer.URL, profile: profile}
	source := fixture.newSource(ctx, manifest, catalog.KindPlugin)
	selectOccurrence := func(key, label string) federation.ObservationOccurrence {
		t.Helper()
		completed := fixture.awaitSync(ctx, fixture.syncSource(ctx, source, key), jobs.StateSucceeded, "")
		var entries struct{ Items []federation.Observation }
		decodeProcessJSON(t, f.request(ctx, other.HTTP.Address, http.MethodGet, "/api/v1/observations?freshness=current&sourceId="+source.ID, "local-admin", "", http.StatusOK), &entries)
		if len(entries.Items) != 1 || entries.Items[0].Identifier != identifier || entries.Items[0].Version != label || completed.Result == nil {
			t.Fatalf("owned sync did not retain the selected Plugin version %s", label)
		}
		var page struct {
			Items []federation.ObservationOccurrence
		}
		decodeProcessJSON(t, f.request(ctx, other.HTTP.Address, http.MethodGet, "/api/v1/observations/"+entries.Items[0].ID+"/occurrences", "local-admin", "", http.StatusOK), &page)
		if len(page.Items) != 1 || page.Items[0].SnapshotID != completed.Result.SnapshotID || !page.Items[0].EvidenceComplete {
			t.Fatal("owned Plugin occurrence has incomplete provenance")
		}
		return page.Items[0]
	}
	old := selectOccurrence("adoption-first-sync", "1.0.0")
	post := func(address, path, body, key string, want int, headers ...map[string]string) settingsExchange {
		t.Helper()
		return processExchange(ctx, t, address, http.MethodPost, path, "local-admin", body, key, "", want, headers...)
	}
	var namespace catalog.Namespace
	decodeProcessJSON(t, post(cfg.HTTP.Address, "/api/v1/namespaces", `{"slug":"adoption-fence","displayName":"Owned adoption fence"}`, "adoption-namespace", http.StatusCreated).body, &namespace)
	var publisher catalog.Publisher
	decodeProcessJSON(t, post(cfg.HTTP.Address, "/api/v1/publishers", `{"displayName":"Owned adoption publisher","domains":["adoption-fixture.example"]}`, "adoption-publisher", http.StatusCreated).body, &publisher)
	initialBody := fmt.Sprintf(`{"snapshotId":%q,"retrievalDigest":%q,"entryLocation":%q,"namespaceId":%q,"publisherId":%q,"visibility":"private"}`,
		old.SnapshotID, old.RetrievalDigest, old.EntryLocation, namespace.ID, publisher.ID)
	var adopted catalog.ExternalObservationAdoption
	decodeProcessJSON(t, post(cfg.HTTP.Address, "/api/v1/observations/"+old.ObservationID+":adopt", initialBody, "adoption-first", http.StatusCreated).body, &adopted)
	if adopted.VersionRevision.Adoption == nil || adopted.VersionRevision.Adoption.ObservationID != old.ObservationID ||
		len(adopted.VersionRevision.Representations) != 1 || adopted.VersionRevision.Representations[0].ContentDigest != initialDigest {
		t.Fatal("initial adoption did not preserve the owned archive and provenance")
	}

	setManifest("2.0.0", nextPath, nextDigest, len(next))
	successor := selectOccurrence("adoption-second-sync", "2.0.0")
	input := federation.AdoptVersionInput{ObservationID: successor.ObservationID, SnapshotID: successor.SnapshotID,
		RetrievalDigest: successor.RetrievalDigest, EntryLocation: successor.EntryLocation, PriorVersionRevisionID: adopted.VersionRevision.ID}
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	readListing := func() settingsExchange {
		t.Helper()
		return processExchange(ctx, t, other.HTTP.Address, http.MethodGet, "/api/v1/catalog-listings/"+adopted.Listing.ID, "local-admin", "", "", "", http.StatusOK)
	}
	readEffects := func() [5]int {
		t.Helper()
		var result [5]int
		err := owner.QueryRow(ctx, `SELECT
(SELECT count(*) FROM resource_versions WHERE tenant_id=$1 AND resource_id=$2),
(SELECT count(*) FROM resource_version_revisions r JOIN resource_versions v ON v.tenant_id=r.tenant_id AND v.id=r.resource_version_id
 WHERE v.tenant_id=$1 AND v.resource_id=$2),
(SELECT count(*) FROM evidence_sets WHERE tenant_id=$1),
(SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND action='resource_version.created'),
(SELECT count(*) FROM outbox_events WHERE tenant_id=$1 AND event_type='com.open.agentic.catalog.resource.version.created.v1')`, f.tenantID, adopted.Resource.ID).
			Scan(&result[0], &result[1], &result[2], &result[3], &result[4])
		if err != nil {
			t.Fatal("read owned adoption effects", err)
		}
		return result
	}
	beforeEffects, beforeListing := readEffects(), readListing()

	appendPath := "/api/v1/resources/" + adopted.Resource.ID + "/versions:adopt"
	heldCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(heldCtx, http.MethodPost, cfg.HTTP.PublicBaseURL+appendPath, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer local-admin")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "adoption-held")
	client := &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	result := make(chan settingsExchange, 1)
	go func() {
		response, err := client.Do(request) // #nosec G704 -- Invocation-owned literal loopback API.
		if err != nil {
			result <- settingsExchange{err: err}
			return
		}
		defer func() { _ = response.Body.Close() }()
		body, err := io.ReadAll(io.LimitReader(response.Body, (64<<10)+1))
		result <- settingsExchange{status: response.StatusCode, body: body, headers: response.Header, err: err}
	}()
	select {
	case <-entered:
	case early := <-result:
		t.Fatalf("adoption finished before fetching the successor: HTTP %d err=%v", early.status, early.err)
	case <-heldCtx.Done():
		t.Fatal("adoption did not reach the held archive", heldCtx.Err())
	}
	sourcePath := "/api/v1/federation/sources/" + source.ID
	tag := fmt.Sprintf(`"rev-%d"`, source.Revision)
	pausedReply := post(other.HTTP.Address, sourcePath+":pause", `{"reason":"Pause while the owned archive is held"}`, "adoption-pause", http.StatusOK,
		map[string]string{"If-Match": tag})
	var paused federation.Source
	decodeProcessJSON(t, pausedReply.body, &paused)
	if paused.Status != federation.SourcePaused || paused.Revision != source.Revision+1 || paused.LastCompleteSnapshotID != successor.SnapshotID {
		t.Fatal("second API did not pause the selected source while the archive response was held")
	}
	unblock()
	var refused settingsExchange
	select {
	case refused = <-result:
	case <-heldCtx.Done():
		t.Fatal("held adoption did not finish", heldCtx.Err())
	}
	if refused.err != nil || len(refused.body) > 64<<10 || refused.status != http.StatusPreconditionFailed {
		t.Fatalf("held adoption finished as HTTP %d err=%v", refused.status, refused.err)
	}
	var problem httpserver.Problem
	decodeProcessJSON(t, refused.body, &problem)
	if problem.Code != catalog.CodePreconditionFailed || !strings.Contains(problem.Detail, "source policy changed") ||
		nextRequests.Load() != 1 || readEffects() != beforeEffects {
		t.Fatal("paused-source guard did not fence the prepared Version and its effects")
	}
	var resumed federation.Source
	decodeProcessJSON(t, post(other.HTTP.Address, sourcePath+":resume", `{"reason":"Resume the exact owned source"}`, "adoption-resume", http.StatusOK,
		map[string]string{"If-Match": pausedReply.headers.Get("ETag")}).body, &resumed)
	if resumed.ID != paused.ID || resumed.Status != federation.SourceActive || resumed.Revision != paused.Revision+1 ||
		resumed.LastCompleteSnapshotID != successor.SnapshotID {
		t.Fatal("resuming the source changed the retained complete occurrence")
	}
	recovered := post(cfg.HTTP.Address, appendPath, string(body), "adoption-recovered", http.StatusCreated)
	var appended catalog.ExternalVersionAdoption
	decodeProcessJSON(t, recovered.body, &appended)
	proof := appended.VersionRevision.Adoption
	location := "/api/v1/resource-versions/" + appended.Version.ID
	if appended.ResourceID != adopted.Resource.ID || appended.Version.ID == "" || appended.Version.Version != "2.0.0" ||
		appended.Evidence.State != catalog.EvidenceComplete || recovered.headers.Get("Location") != location ||
		proof == nil || proof.SourceID != source.ID || proof.ObservationID != successor.ObservationID || proof.SnapshotID != successor.SnapshotID ||
		proof.SourceRevision != successor.SourceRevision || proof.RetrievalDigest != successor.RetrievalDigest ||
		proof.EntryLocation != successor.EntryLocation || proof.ExactEntryDigest != successor.ExactEntryDigest ||
		proof.NormalizedEntryDigest != successor.NormalizedEntryDigest || len(appended.VersionRevision.Representations) != 1 ||
		appended.VersionRevision.Representations[0].ContentDigest != nextDigest {
		t.Fatal("retry did not create the exact Version from previously retained evidence")
	}
	replay := post(other.HTTP.Address, appendPath, string(body), "adoption-recovered", http.StatusCreated)
	finalListing := readListing()
	want := beforeEffects
	for i := range want {
		want[i]++
	}
	if replay.headers.Get("Idempotency-Replayed") != "true" || replay.headers.Get("Location") != location || !bytes.Equal(replay.body, recovered.body) ||
		nextRequests.Load() != 2 || readEffects() != want || beforeListing.headers.Get("ETag") == "" ||
		beforeListing.headers.Get("ETag") != finalListing.headers.Get("ETag") ||
		!bytes.Equal(beforeListing.body, finalListing.body) {
		t.Fatal("successful retry or replay changed the Listing, wrote duplicate effects, or retrieved another archive")
	}
}

func processAdoptionArchive(t *testing.T, description string) []byte {
	t.Helper()
	var raw bytes.Buffer
	archive := zip.NewWriter(&raw)
	manifest, err := archive.Create("plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(manifest, `{"$schema":%q,"name":"fixture.version-fence","description":%q}`, standards.PluginManifestSchema, description); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return raw.Bytes()
}
