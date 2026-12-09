//go:build functional

package runtime

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/webhook"
	"github.com/open-agentic-catalog/open-agentic-catalog/test/identityfixture"
)

const (
	reloadTenantA = "00000000-0000-7000-8000-000000000001"
	reloadTenantB = "00000000-0000-7000-8000-000000000002"
	reloadTenantC = "00000000-0000-7000-8000-000000000003"
)

func reloadActor(t *testing.T, tenant string) context.Context {
	t.Helper()
	return identityfixture.WithActor(t.Context(), identity.Actor{Subject: "fixture-admin", TenantID: tenant, MembershipID: "00000000-0000-7000-8000-000000000093", RealmID: "00000000-0000-7000-8000-000000000094", ActorType: identity.ActorHuman, Roles: []identity.Role{identity.RoleTenantAdmin, identity.RoleSourceAdmin}})
}

func writeReloadPolicy(t *testing.T, path string, policy config.FederationPolicy) {
	t.Helper()
	data, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".next", data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".next", path); err != nil {
		t.Fatal(err)
	}
}

func reloadFixturePolicy(t *testing.T, peer *httptest.Server, directory string) config.FederationPolicy {
	t.Helper()
	trust := filepath.Join(directory, "peer.pem")
	if err := os.WriteFile(trust, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: peer.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	return config.FederationPolicy{SchemaVersion: 1, PolicyID: "test-egress", Revision: 1,
		Public: config.FederationPublicPolicy{Mode: "disabled"},
		PrivateProfiles: []config.FederationPrivateProfile{{Name: "peer", Origins: []string{peer.URL}, AddressRanges: []string{"127.0.0.1/32"},
			AssignedTenantIDs: []string{reloadTenantA, reloadTenantB}, GrantRevisions: map[string]int64{reloadTenantA: 1, reloadTenantB: 1}, TrustBundleFile: trust, TransportRef: "direct"}}}
}

func buildReloadFixture(t *testing.T, cfg config.Config) *Runtime {
	t.Helper()
	instance, err := Build(t.Context(), BuildOptions{ConfigPath: writeRuntimeConfig(t, cfg), Role: config.RoleAll, Version: "test", Commit: "test", Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(instance.Close)
	return instance
}

func TestWebhookReloadChangesBothTestAndDispatch(t *testing.T) {
	var contacts atomic.Int64
	var holdNext atomic.Bool
	admitted, finish := make(chan struct{}), make(chan struct{})
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contacts.Add(1)
		if r.Method != http.MethodPost || r.Header.Get("X-Catalog-Signature") == "" {
			t.Error("unsigned or unexpected webhook exchange")
		}
		if holdNext.Swap(false) {
			close(admitted)
			select {
			case <-finish:
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(peer.Close)
	directory := t.TempDir()
	policy := reloadFixturePolicy(t, peer, directory)
	policy.PrivateProfiles = nil
	cfg := localRuntimeConfig()
	cfg.EgressPolicyReload = true
	cfg.Webhooks = config.Defaults().Webhooks
	cfg.Webhooks.Enabled = true
	cfg.Webhooks.PolicyFile = filepath.Join(directory, "policy.json")
	writeReloadPolicy(t, cfg.Webhooks.PolicyFile, policy)
	instance := buildReloadFixture(t, cfg)
	cfg.EgressPolicyReload = false
	startupOnly := buildReloadFixture(t, cfg)
	if len(startupOnly.EgressReloaders) != 0 {
		t.Fatal("startup-only configuration started a reloader")
	}
	state, ok := instance.EgressReloaders[0].(*egressPolicy[webhook.Sender])
	if !ok {
		t.Fatal("missing webhook reloader")
	}
	ctx := reloadActor(t, reloadTenantA)
	created, err := instance.Webhooks.Create(ctx, webhook.CreateInput{Name: "test receiver", URL: peer.URL, EventTypes: []string{"namespace.created"}})
	if err != nil {
		t.Fatal(err)
	}
	static, err := startupOnly.Webhooks.Create(ctx, webhook.CreateInput{Name: "startup receiver", URL: peer.URL, EventTypes: []string{"namespace.created"}})
	if err != nil {
		t.Fatal(err)
	}
	send := func(expectSuccess bool) {
		t.Helper()
		before := contacts.Load()
		delivery, err := instance.Webhooks.Test(ctx, created.Endpoint.ID, created.Endpoint.Revision)
		if err != nil || (delivery.State == webhook.DeliverySucceeded) != expectSuccess || (contacts.Load() > before) != expectSuccess {
			t.Fatalf("test delivery = %s, contacts = %d, err = %v", delivery.State, contacts.Load()-before, err)
		}
	}
	send(false)
	policy = reloadFixturePolicy(t, peer, directory)
	policy.Revision = 2
	writeReloadPolicy(t, cfg.Webhooks.PolicyFile, policy)
	state.reload(ctx)
	send(true)
	if delivery, err := startupOnly.Webhooks.Test(ctx, static.Endpoint.ID, static.Endpoint.Revision); err != nil || delivery.State == webhook.DeliverySucceeded || contacts.Load() != 1 {
		t.Fatalf("startup-only process used the updated policy: %+v %v", delivery, err)
	}
	other := reloadActor(t, reloadTenantC)
	unassigned, err := instance.Webhooks.Create(other, webhook.CreateInput{Name: "unassigned receiver", URL: peer.URL, EventTypes: []string{"namespace.created"}})
	if err != nil {
		t.Fatal(err)
	}
	if delivery, err := instance.Webhooks.Test(other, unassigned.Endpoint.ID, unassigned.Endpoint.Revision); err != nil || delivery.State == webhook.DeliverySucceeded || contacts.Load() != 1 {
		t.Fatalf("unassigned tenant used another tenant's private route: %+v %v", delivery, err)
	}
	if _, err := instance.Catalog.CreateNamespace(ctx, catalog.CreateNamespaceInput{Slug: "reload-test", DisplayName: "Reload test"}); err != nil {
		t.Fatal(err)
	}
	if count, err := instance.WebhookDispatcher.DispatchOnce(ctx); err != nil || count != 1 || contacts.Load() != 2 {
		t.Fatalf("worker dispatch: completed %d, contacts %d, err %v", count, contacts.Load(), err)
	}
	if err := os.WriteFile(cfg.Webhooks.PolicyFile, []byte(`{`), 0600); err != nil {
		t.Fatal(err)
	}
	state.reload(ctx)
	send(true)
	if _, err := instance.Catalog.CreateNamespace(ctx, catalog.CreateNamespaceInput{Slug: "sent-before-revocation", DisplayName: "Sent before revocation"}); err != nil {
		t.Fatal(err)
	}
	holdNext.Store(true)
	dispatchResult := make(chan error, 1)
	go func() {
		count, err := instance.WebhookDispatcher.DispatchOnce(ctx)
		if err == nil && count != 1 {
			t.Errorf("in-flight worker dispatch completed %d deliveries", count)
		}
		dispatchResult <- err
	}()
	select {
	case <-admitted:
	case err := <-dispatchResult:
		t.Fatalf("worker stopped before reaching the receiver: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached the private receiver")
	}
	if _, err := instance.Catalog.CreateNamespace(ctx, catalog.CreateNamespaceInput{Slug: "queued-before-revocation", DisplayName: "Queued before revocation"}); err != nil {
		t.Fatal(err)
	}
	policy.Revision, policy.PrivateProfiles = 3, nil
	writeReloadPolicy(t, cfg.Webhooks.PolicyFile, policy)
	state.reload(ctx)
	close(finish)
	select {
	case err := <-dispatchResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not retain the admitted exchange outcome")
	}
	send(false)
	if _, err := instance.WebhookDispatcher.DispatchOnce(ctx); err != nil || contacts.Load() != 4 {
		t.Fatalf("revoked worker send contacted receiver: contacts %d, err %v", contacts.Load(), err)
	}
	deliveries, err := instance.Webhooks.ListDeliveries(ctx, webhook.DeliveryListRequest{EndpointID: created.Endpoint.ID, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	var accepted, denied int
	for _, delivery := range deliveries {
		if delivery.EventType != "com.open.agentic.catalog.namespace.created.v1" {
			continue
		}
		switch {
		case delivery.State == webhook.DeliverySucceeded && delivery.ResponseStatus == http.StatusNoContent:
			accepted++
		case delivery.State == webhook.DeliveryWaiting && delivery.Attempt == 1 && delivery.ResponseStatus == 0 && delivery.NextAttemptAt != nil:
			denied++
		}
	}
	if accepted != 2 || denied != 1 {
		t.Fatalf("unexpected retained delivery outcomes: accepted=%d, denied=%d", accepted, denied)
	}
	metrics := string(instance.Observability.Render(ctx))
	if !strings.Contains(metrics, `open_agentic_catalog_egress_policy_reloads_total{family="webhook",outcome="accepted"} 2`) || !strings.Contains(metrics, `open_agentic_catalog_egress_policy_reloads_total{family="webhook",outcome="rejected"} 1`) {
		t.Fatal("webhook activation and rejection did not report fixed-label metrics")
	}
}

func TestFederationReloadPreservesUnchangedApprovalsAndRetrievalEvidence(t *testing.T) {
	var contacts atomic.Int64
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contacts.Add(1)
		if r.URL.Path == "/ard/v1/search" {
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[]}`)
			return
		}
		w.Header().Set("Content-Type", "application/ai-catalog+json")
		_, _ = io.WriteString(w, `{"specVersion":"1.0","entries":[{"identifier":"urn:air:peer.example:default:agent","type":"application/a2a-agent-card+json","data":{"name":"Fixture"}}]}`)
	}))
	t.Cleanup(peer.Close)
	directory := t.TempDir()
	policy := reloadFixturePolicy(t, peer, directory)
	cfg := localRuntimeConfig()
	cfg.EgressPolicyReload = true
	cfg.Federation.PolicyFile = filepath.Join(directory, "policy.json")
	cfg.Discovery.Hosts = append(cfg.Discovery.Hosts, config.DiscoveryHost{Host: "secondary.example.com", TenantID: reloadTenantB, Mode: string(federation.AudienceAuthenticated), PublisherDomain: "peer.example"})
	writeReloadPolicy(t, cfg.Federation.PolicyFile, policy)
	instance := buildReloadFixture(t, cfg)
	state, ok := instance.EgressReloaders[0].(*egressPolicy[federationGeneration])
	if !ok {
		t.Fatal("missing federation reloader")
	}
	ctxA, ctxB, ctxC := reloadActor(t, reloadTenantA), reloadActor(t, reloadTenantB), reloadActor(t, reloadTenantC)
	connect := func(ctx context.Context, endpoint string, mode federation.RetrievalMode) federation.Source {
		t.Helper()
		inspection, err := instance.Federation.InspectWithAccess(ctx, federation.InspectionInput{URL: endpoint, NetworkProfile: "peer"})
		if err != nil {
			t.Fatal(err)
		}
		input := federation.ConnectInput{InspectionID: inspection.ID, DisplayName: "fixture", Scope: federation.Scope{Publishers: []string{"peer.example"}}, RetrievalMode: mode, UpdateMode: federation.UpdateManual, Live: federation.LivePolicy{Enabled: mode == federation.RetrievalLive, QueryPrivacyAcknowledged: true}, Reason: "Approve the local fixture source"}
		if mode == federation.RetrievalLive {
			input.DiscoveryAssignments = []federation.DiscoveryAssignment{{Host: "secondary.example.com", Audience: federation.AudienceAuthenticated}}
		}
		source, err := instance.Federation.Connect(ctx, input)
		if err != nil || source.EgressApproval == "" {
			t.Fatalf("connect: %s %v", source.ID, err)
		}
		return source
	}
	source := connect(ctxA, peer.URL+"/.well-known/ard.json", federation.RetrievalIndexed)
	live := connect(ctxB, peer.URL+"/ard/v1/search", federation.RetrievalLive)
	sync := func() (federation.Snapshot, error) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"sourceId": source.ID, "sourceRevision": source.Revision, "trigger": "manual"})
		if err != nil {
			t.Fatal(err)
		}
		job, _, err := instance.Jobs.Enqueue(ctxA, jobs.EnqueueInput{Kind: "source.sync", PayloadVersion: 2, Payload: payload, DeduplicationKey: "source.sync:" + source.ID + ":" + strconv.FormatInt(source.Revision, 10), SourceSyncAudit: &jobs.SourceSyncRequestAudit{SourceID: source.ID, SourceRevision: source.Revision, Trigger: "manual"}})
		if err != nil {
			t.Fatal(err)
		}
		if err = instance.JobWorker.RunOnce(ctxA); err != nil {
			t.Fatal(err)
		}
		completed, err := instance.Jobs.Get(ctxA, job.ID)
		if err != nil || completed.State != jobs.StateSucceeded {
			t.Fatalf("worker source sync: status %s, error %s, err %v", completed.State, completed.SafeError, err)
		}
		current, err := instance.Federation.GetSource(ctxA, source.ID)
		if err != nil {
			t.Fatal(err)
		}
		return instance.Federation.GetSnapshot(ctxA, current.LastCompleteSnapshotID)
	}
	first, err := sync()
	if err != nil || first.State != federation.SnapshotComplete || first.MemberCount != 1 {
		t.Fatalf("first sync: %+v %v", first, err)
	}
	policy.Revision = 2
	profile := &policy.PrivateProfiles[0]
	profile.AssignedTenantIDs = append(profile.AssignedTenantIDs, reloadTenantC)
	profile.GrantRevisions[reloadTenantC] = 2
	writeReloadPolicy(t, cfg.Federation.PolicyFile, policy)
	state.reload(ctxA)
	second, err := sync()
	if err != nil || second.State != federation.SnapshotComplete || first.PolicyDigest == second.PolicyDigest || second.PolicyDigest != state.active.Load().digest || second.SourceRevision != first.SourceRevision {
		t.Fatalf("unchanged approval sync: %+v %v", second, err)
	}
	startupOnlyConfig := cfg
	startupOnlyConfig.EgressPolicyReload = false
	startupOnly := buildReloadFixture(t, startupOnlyConfig)
	if len(startupOnly.EgressReloaders) != 0 || !startupOnly.Federation.MatchesRetrievalPolicy(source, second.PolicyDigest) {
		t.Fatal("turning reload off lost a valid scoped approval")
	}
	response, err := instance.Federation.LiveSearch(ctxB, federation.LiveSearchRequest{Text: "fixture", PageSize: 1, SourceIDs: []string{live.ID}, Administrative: true, Reason: "Verify approved fixture routing"})
	if err != nil || len(response.Diagnostics) != 1 || response.Diagnostics[0].PolicyDigest != second.PolicyDigest {
		t.Fatalf("unchanged approval live search: %+v %v", response, err)
	}
	connect(ctxC, peer.URL+"/.well-known/ard.json", federation.RetrievalIndexed)
	beforeRevocation := state.active.Load()
	policy.Revision = 3
	profile.AssignedTenantIDs = []string{reloadTenantB, reloadTenantC}
	delete(profile.GrantRevisions, reloadTenantA)
	writeReloadPolicy(t, cfg.Federation.PolicyFile, policy)
	state.reload(ctxA)
	assertStale := func() {
		t.Helper()
		before := contacts.Load()
		health, err := instance.Federation.CheckSourceHealth(ctxA, source.ID)
		if err != nil || health.ReasonCode != "policy_changed" || contacts.Load() != before {
			t.Fatalf("stale source made a request: %+v %v", health, err)
		}
		current, err := instance.Federation.GetSource(ctxA, source.ID)
		if err != nil || current.LastCompleteSnapshotID != second.ID {
			t.Fatalf("last complete snapshot changed: %+v %v", current, err)
		}
	}
	assertStale()
	policy.Revision = 4
	profile.AssignedTenantIDs = append(profile.AssignedTenantIDs, reloadTenantA)
	profile.GrantRevisions[reloadTenantA] = 4
	writeReloadPolicy(t, cfg.Federation.PolicyFile, policy)
	state.reload(ctxA)
	assertStale()
	restored := state.active.Load()
	if !validGrantSuccessor(beforeRevocation.policy, restored.policy) || restored.value.approval.Approves(source) {
		t.Fatal("an instance that skipped the removal could reuse the retired approval")
	}
	if retest, err := instance.Federation.TestSourceAtRevision(ctxA, source.ID, source.Revision); err != nil || retest.Status != "succeeded" || retest.PolicyDigest != restored.digest {
		t.Fatalf("restored grant retest: %+v %v", retest, err)
	}
	policy.Revision = 5
	profile.Origins = append(profile.Origins, "https://another-fixture.invalid")
	writeReloadPolicy(t, cfg.Federation.PolicyFile, policy)
	state.reload(ctxA)
	if state.active.Load() != restored {
		t.Fatal("accepted changed shared routing under the existing grant revisions")
	}
	for tenant := range profile.GrantRevisions {
		profile.GrantRevisions[tenant] = 5
	}
	writeReloadPolicy(t, cfg.Federation.PolicyFile, policy)
	state.reload(ctxA)
	if state.active.Load().policy.Revision != 5 {
		t.Fatal("did not activate the changed shared profile")
	}
	assertStale()
	before := contacts.Load()
	health, err := instance.Federation.CheckSourceHealth(ctxB, live.ID)
	if err != nil || health.ReasonCode != "policy_changed" || contacts.Load() != before {
		t.Fatalf("a second tenant retained approval under changed shared routing: %+v %v", health, err)
	}
}

func TestFederationReloadFencesRedirectAndFinalization(t *testing.T) {
	admitted := make(chan struct{})
	release := make(chan struct{})
	var redirects atomic.Int64
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/initial" {
			redirects.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		close(admitted)
		select {
		case <-release:
			http.Redirect(w, r, "/followup", http.StatusFound)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(peer.Close)
	directory := t.TempDir()
	policy := reloadFixturePolicy(t, peer, directory)
	cfg := localRuntimeConfig()
	cfg.Federation.RequestTimeout = config.Duration{Duration: 5 * time.Second}
	cfg.EgressPolicyReload = true
	cfg.Federation.PolicyFile = filepath.Join(directory, "policy.json")
	writeReloadPolicy(t, cfg.Federation.PolicyFile, policy)
	instance := buildReloadFixture(t, cfg)
	state, ok := instance.EgressReloaders[0].(*egressPolicy[federationGeneration])
	if !ok {
		t.Fatal("missing federation reloader")
	}
	outbound := reloadingFederation{state}
	previous := outbound.PolicyDigest()
	representations := externalRepresentationFetcher{outbound: reloadingRepresentations{state}}
	previousRepresentationPolicy := representations.PolicyDigest()
	result := make(chan error, 1)
	go func() {
		_, err := outbound.Fetch(t.Context(), fetcher.Request{URL: peer.URL + "/initial", TenantID: reloadTenantA, NetworkProfile: "peer", ExpectedPolicyDigest: previous})
		result <- err
	}()
	select {
	case <-admitted:
	case err := <-result:
		t.Fatalf("initial request was not admitted: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("initial exchange did not reach the TLS peer")
	}
	policy.Revision = 2
	writeReloadPolicy(t, cfg.Federation.PolicyFile, policy)
	compiled := make(chan struct{})
	compile := state.compile
	state.compile = func(policy config.FederationPolicy, digest string) (federationGeneration, error) {
		value, err := compile(policy, digest)
		close(compiled)
		return value, err
	}
	reloaded := make(chan struct{})
	if err := outbound.FinalizeEgress(t.Context(), previous, func() error {
		go func() {
			state.reload(t.Context())
			close(reloaded)
		}()
		select {
		case <-compiled:
		case <-time.After(5 * time.Second):
			t.Error("successor policy did not compile")
		}
		if outbound.PolicyDigest() != previous {
			t.Error("activation raced an admitted finalization")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reloaded:
	case <-time.After(5 * time.Second):
		t.Fatal("activation did not complete after finalization")
	}
	close(release)
	if err := <-result; err == nil || redirects.Load() != 0 {
		t.Fatalf("retired generation followed a redirect: contacts %d, err %v", redirects.Load(), err)
	}
	if err := outbound.FinalizeEgress(t.Context(), previous, func() error {
		t.Error("retired generation admitted finalization")
		return nil
	}); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
		t.Fatalf("stale finalization returned %v", err)
	}
	if err := representations.FinalizeExternalPolicy(t.Context(), previousRepresentationPolicy, func() error {
		t.Error("retired generation authorized representation evidence")
		return nil
	}); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
		t.Fatalf("stale representation finalization returned %v", err)
	}
}

func newReloadTLSIdentity(t *testing.T, path string, serial int64) *tls.Certificate {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "Catalog reload TLS fixture"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), BasicConstraintsValid: true, IsCA: true,
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}), 0600); err != nil {
		t.Fatal(err)
	}
	return &tls.Certificate{Certificate: [][]byte{cert}, PrivateKey: private}
}

func TestWebhookReloadRotatesPrivateTrustAndAllowsVersionedRollback(t *testing.T) {
	directory := t.TempDir()
	firstPath, nextPath := filepath.Join(directory, "peer-v1.pem"), filepath.Join(directory, "peer-v2.pem")
	firstCert := newReloadTLSIdentity(t, firstPath, 1)
	var certificate atomic.Pointer[tls.Certificate]
	certificate.Store(firstCert)
	var contacts atomic.Int64
	peer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		contacts.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	peer.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		return &tls.Config{Certificates: []tls.Certificate{*certificate.Load()}}, nil
	}}
	peer.Config.SetKeepAlivesEnabled(false)
	peer.StartTLS()
	t.Cleanup(peer.Close)

	cfg := localRuntimeConfig()
	cfg.EgressPolicyReload = true
	cfg.Webhooks = config.Defaults().Webhooks
	cfg.Webhooks.Enabled = true
	cfg.Webhooks.PolicyFile = filepath.Join(directory, "policy.json")
	policy := config.FederationPolicy{SchemaVersion: 1, PolicyID: "test-egress", Revision: 1,
		Public: config.FederationPublicPolicy{Mode: "disabled"},
		PrivateProfiles: []config.FederationPrivateProfile{{Name: "peer", Origins: []string{peer.URL}, AddressRanges: []string{"127.0.0.1/32"},
			AssignedTenantIDs: []string{reloadTenantA}, TrustBundleFile: firstPath, TransportRef: "direct"}}}
	writeReloadPolicy(t, cfg.Webhooks.PolicyFile, policy)

	instance := buildReloadFixture(t, cfg)
	state, ok := instance.EgressReloaders[0].(*egressPolicy[webhook.Sender])
	if !ok {
		t.Fatal("missing webhook reloader")
	}
	ctx := reloadActor(t, reloadTenantA)
	endpoint, err := instance.Webhooks.Create(ctx, webhook.CreateInput{Name: "rotating receiver", URL: peer.URL, EventTypes: []string{"namespace.created"}})
	if err != nil {
		t.Fatal(err)
	}
	send := func(wantDelivery bool) {
		t.Helper()
		before := contacts.Load()
		delivery, err := instance.Webhooks.Test(ctx, endpoint.Endpoint.ID, endpoint.Endpoint.Revision)
		if err != nil || (delivery.State == webhook.DeliverySucceeded) != wantDelivery || (contacts.Load() > before) != wantDelivery {
			t.Fatalf("delivery with policy revision %d = %s, contacts = %d, err = %v", state.active.Load().policy.Revision, delivery.State, contacts.Load()-before, err)
		}
	}
	initial := state.active.Load()
	laggingConfig := cfg
	laggingConfig.Webhooks.PolicyFile = filepath.Join(directory, "lagging.json")
	writeReloadPolicy(t, laggingConfig.Webhooks.PolicyFile, policy)
	lagging := buildReloadFixture(t, laggingConfig)
	replica, ok := lagging.EgressReloaders[0].(*egressPolicy[webhook.Sender])
	if !ok {
		t.Fatal("missing lagging webhook reloader")
	}
	send(true)
	policy.Revision = 2
	policy.PrivateProfiles[0].TrustBundleFile = nextPath
	writeReloadPolicy(t, cfg.Webhooks.PolicyFile, policy)
	state.reload(ctx)
	if state.active.Load() != initial {
		t.Fatal("activated a generation with a missing trust bundle")
	}
	send(true)

	nextCert := newReloadTLSIdentity(t, nextPath, 2)
	policy.Revision = 1
	writeReloadPolicy(t, cfg.Webhooks.PolicyFile, policy)
	state.reload(ctx)
	if state.active.Load() != initial {
		t.Fatal("accepted changed trust bytes without a higher revision")
	}
	policy.Revision = 2
	writeReloadPolicy(t, cfg.Webhooks.PolicyFile, policy)
	state.reload(ctx)
	if state.active.Load().policy.Revision != 2 || state.active.Load().digest == initial.digest {
		t.Fatal("did not activate the repaired generation with successor trust")
	}
	replica.reload(ctx)
	if replica.active.Load().digest != initial.digest {
		t.Fatal("lagging replica changed before its policy projection")
	}
	writeReloadPolicy(t, laggingConfig.Webhooks.PolicyFile, policy)
	replica.reload(ctx)
	if replica.active.Load().digest != state.active.Load().digest {
		t.Fatal("lagging replica did not converge after its policy projection")
	}
	send(false)
	certificate.Store(nextCert)
	send(true)

	policy.Revision = 3
	policy.PrivateProfiles[0].TrustBundleFile = firstPath
	writeReloadPolicy(t, cfg.Webhooks.PolicyFile, policy)
	state.reload(ctx)
	if state.active.Load().policy.Revision != 3 {
		t.Fatal("did not activate rollback published as a higher revision")
	}
	send(false)
	certificate.Store(firstCert)
	send(true)
}
