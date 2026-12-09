package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/observability"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/webhook"
)

const unitEgressTenant = "00000000-0000-7000-8000-000000000001"
const unitEgressOther = "00000000-0000-7000-8000-000000000002"

func unitPolicy(id string, revision int64) config.FederationPolicy {
	return config.FederationPolicy{SchemaVersion: 1, PolicyID: id, Revision: revision, Public: config.FederationPublicPolicy{Mode: fetcher.PublicDisabled}}
}

func putUnitPolicy(t *testing.T, path string, policy config.FederationPolicy) {
	t.Helper()
	data, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestEgressCandidateValidationRetainsAuthorityAndRedactsFailures(t *testing.T) {
	cfg := config.Defaults()
	cfg.EgressPolicyReload = true
	cfg.Federation.PolicyFile = filepath.Join(t.TempDir(), "egress.json")
	policy := unitPolicy("unit-federation", 1)
	policy.Public = config.FederationPublicPolicy{Mode: fetcher.PublicAllowlist, GrantRevision: 1, Origins: []string{"https://first.example"}}
	putUnitPolicy(t, cfg.Federation.PolicyFile, policy)
	var err error
	cfg.Federation.Policy, cfg.Federation.PolicyDigest, err = cfg.ReloadEgressPolicy(false)
	if err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	metrics := observability.New(time.Now)
	compiles := 0
	var compileErr error
	state := newEgressPolicy(cfg, false, "startup", func(_ config.FederationPolicy, digest string) (string, error) {
		compiles++
		return digest, compileErr
	}, slog.New(slog.NewJSONHandler(&logs, nil)).With("role", "worker"), metrics, "owned-unit")
	initial := state.active.Load()
	state.reload(t.Context())
	if state.active.Load() != initial || compiles != 0 {
		t.Fatal("unchanged generation was recompiled or replaced")
	}

	if err := os.WriteFile(cfg.Federation.PolicyFile, []byte(`{"private-fixture-sentinel":`), 0600); err != nil {
		t.Fatal(err)
	}
	state.reload(t.Context())
	state.reload(t.Context())
	if state.active.Load() != initial || compiles != 0 {
		t.Fatal("malformed input reached compilation or activation")
	}
	candidate := policy
	candidate.PolicyID, candidate.Revision = "other-policy", 2
	putUnitPolicy(t, cfg.Federation.PolicyFile, candidate)
	state.reload(t.Context())
	if state.active.Load() != initial || compiles != 0 {
		t.Fatal("changed policy identity reached compilation")
	}
	candidate = policy
	candidate.Public.Origins = []string{"https://other.example"}
	putUnitPolicy(t, cfg.Federation.PolicyFile, candidate)
	state.reload(t.Context())
	if state.active.Load() != initial || compiles != 0 {
		t.Fatal("same-revision change reached compilation")
	}

	candidate.Revision = 2
	putUnitPolicy(t, cfg.Federation.PolicyFile, candidate)
	state.reload(t.Context())
	if state.active.Load() != initial || compiles != 0 {
		t.Fatal("changed grant retained its original approval revision")
	}
	candidate.Public.GrantRevision = 2
	putUnitPolicy(t, cfg.Federation.PolicyFile, candidate)
	compileErr = errors.New("private-fixture-sentinel")
	state.reload(t.Context())
	if state.active.Load() != initial || compiles != 1 {
		t.Fatal("failed compilation changed the active generation")
	}

	compileErr = nil
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	state.reload(cancelled)
	if state.active.Load() != initial || compiles != 2 {
		t.Fatal("shutdown published a compiled successor")
	}
	state.reload(t.Context())
	active := state.active.Load()
	if active == initial || active.digest == initial.digest || active.policy.Revision != 2 || active.value != active.digest || compiles != 3 {
		t.Fatalf("repaired policy was not published as a complete generation: %+v", active)
	}

	if strings.Contains(logs.String(), "private-fixture-sentinel") ||
		strings.Count(logs.String(), `"reason":"invalid_input"`) != 1 ||
		!strings.Contains(logs.String(), `"role":"worker"`) ||
		!strings.Contains(logs.String(), `"instance_id":"owned-unit"`) ||
		!strings.Contains(logs.String(), `"event":"egress_policy.activated"`) {
		t.Fatal("reload diagnostics lost safe identity or exposed rejected input")
	}
	metricsText := string(metrics.Render(t.Context()))
	if !strings.Contains(metricsText, `open_agentic_catalog_egress_policy_reloads_total{family="federation",outcome="accepted"} 1`) ||
		!strings.Contains(metricsText, `open_agentic_catalog_egress_policy_reloads_total{family="federation",outcome="rejected"} 6`) {
		t.Fatal("reload counters did not distinguish attempts from log suppression")
	}
}

func TestEgressPollActivatesOnlyAtCadenceAndStopsOnCancellation(t *testing.T) {
	cfg := config.Defaults()
	cfg.Webhooks.Enabled = true
	cfg.Webhooks.PolicyFile = filepath.Join(t.TempDir(), "webhooks.json")
	putUnitPolicy(t, cfg.Webhooks.PolicyFile, unitPolicy("unit-webhook", 1))
	var err error
	cfg.Webhooks.Policy, cfg.Webhooks.PolicyDigest, err = cfg.ReloadEgressPolicy(true)
	if err != nil {
		t.Fatal(err)
	}
	putUnitPolicy(t, cfg.Webhooks.PolicyFile, unitPolicy("unit-webhook", 2))

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		metrics := observability.New(time.Now)
		state := newEgressPolicy(cfg, true, int64(1), func(policy config.FederationPolicy, _ string) (int64, error) {
			return policy.Revision, nil
		}, slog.New(slog.DiscardHandler), metrics, "owned-unit")
		result := make(chan error, 1)
		go func() { result <- state.Run(ctx) }()
		synctest.Wait()
		time.Sleep(30*time.Second - time.Nanosecond)
		if got := state.active.Load().value; got != 1 {
			t.Fatalf("updated before the 30-second poll: %d", got)
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if got := state.active.Load().value; got != 2 {
			t.Fatalf("successor revision did not activate at the first poll: %d", got)
		}
		cancel()
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	})
}

func TestRuntimeComposesIndependentFileBackedEgress(t *testing.T) {
	cfg := localRuntimeConfig()
	cfg.EgressPolicyReload = true
	cfg.Webhooks = config.Defaults().Webhooks
	cfg.Webhooks.Enabled = true
	cfg.Federation.PolicyFile = filepath.Join(t.TempDir(), "federation.json")
	cfg.Webhooks.PolicyFile = filepath.Join(t.TempDir(), "webhooks.json")
	federationPolicy := unitPolicy("unit-federation", 1)
	federationPolicy.Public = config.FederationPublicPolicy{Mode: fetcher.PublicAllowlist, GrantRevision: 1, Origins: []string{"https://artwork.example"}}
	cfg.ListingMedia.AllowedOrigins = []config.MediaOrigin{{Origin: "https://artwork.example"}}
	putUnitPolicy(t, cfg.Federation.PolicyFile, federationPolicy)
	putUnitPolicy(t, cfg.Webhooks.PolicyFile, unitPolicy("unit-webhook", 1))

	// Construct in-memory adapters only. Neither role starts listeners or workers here.
	runtime, err := Build(t.Context(), BuildOptions{ConfigPath: writeRuntimeConfig(t, cfg), Role: config.RoleAll, Version: "test", Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	if len(runtime.EgressReloaders) != 2 || runtime.WebhookDispatcher == nil || runtime.Webhooks == nil {
		t.Fatal("role composition did not wire both file-backed policies")
	}
	fed, ok := runtime.EgressReloaders[0].(*egressPolicy[federationGeneration])
	if !ok {
		t.Fatal("missing federation policy loader")
	}
	hooks, ok := runtime.EgressReloaders[1].(*egressPolicy[webhook.Sender])
	if !ok {
		t.Fatal("missing webhook policy loader")
	}
	initialFed, initialHooks := fed.active.Load(), hooks.active.Load()

	putUnitPolicy(t, cfg.Federation.PolicyFile, unitPolicy("unit-federation", 2))
	fed.reload(t.Context())
	if fed.active.Load() != initialFed {
		t.Fatal("candidate removed the required media binding")
	}
	putUnitPolicy(t, cfg.Webhooks.PolicyFile, unitPolicy("unit-webhook", 2))
	hooks.reload(t.Context())
	if hooks.active.Load() == initialHooks || hooks.active.Load().policy.Revision != 2 || fed.active.Load() != initialFed {
		t.Fatal("rejected federation file interfered with webhook activation")
	}

	federationPolicy.Revision = 3
	putUnitPolicy(t, cfg.Federation.PolicyFile, federationPolicy)
	fed.reload(t.Context())
	if fed.active.Load() == initialFed || fed.active.Load().policy.Revision != 3 || hooks.active.Load().policy.Revision != 2 {
		t.Fatal("independent corrected federation generation did not activate")
	}
}

func TestRuntimeWiresReloadersOnlyForOptedInPolicyFiles(t *testing.T) {
	dir := t.TempDir()
	federationFile := filepath.Join(dir, "federation.json")
	webhookFile := filepath.Join(dir, "webhook.json")
	putUnitPolicy(t, federationFile, unitPolicy("unit-federation", 1))
	putUnitPolicy(t, webhookFile, unitPolicy("unit-webhook", 1))
	for _, tc := range []struct {
		name                string
		role                config.Role
		reload, useWebhooks bool
		federation, webhook string
		wantFederation      int
		wantWebhook         int
	}{
		{name: "startup files without opt-in", role: config.RoleAPI, useWebhooks: true, federation: federationFile, webhook: webhookFile},
		{name: "opt-in without files", role: config.RoleWorker, reload: true, useWebhooks: true},
		{name: "federation file only", role: config.RoleAPI, reload: true, useWebhooks: true, federation: federationFile, wantFederation: 1},
		{name: "webhook file only", role: config.RoleWorker, reload: true, useWebhooks: true, webhook: webhookFile, wantWebhook: 1},
		{name: "disabled webhook with missing policy file", role: config.RoleWorker, reload: true, webhook: filepath.Join(dir, "absent.json")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := localRuntimeConfig()
			cfg.EgressPolicyReload = tc.reload
			cfg.Federation.PolicyFile = tc.federation
			cfg.Webhooks = config.Defaults().Webhooks
			cfg.Webhooks.Enabled, cfg.Webhooks.PolicyFile = tc.useWebhooks, tc.webhook
			instance, err := Build(t.Context(), BuildOptions{ConfigPath: writeRuntimeConfig(t, cfg), Role: tc.role, Version: "test", Logger: slog.New(slog.DiscardHandler)})
			if err != nil {
				t.Fatal(err)
			}
			defer instance.Close()
			var federationCount, webhookCount int
			for _, reloader := range instance.EgressReloaders {
				switch reloader.(type) {
				case *egressPolicy[federationGeneration]:
					federationCount++
				case *egressPolicy[webhook.Sender]:
					webhookCount++
				default:
					t.Fatalf("unexpected reloader %T", reloader)
				}
			}
			if federationCount != tc.wantFederation || webhookCount != tc.wantWebhook {
				t.Fatalf("reloaders: federation=%d, webhook=%d", federationCount, webhookCount)
			}
			if tc.federation != "" && instance.Config.Federation.Policy.PolicyID != "unit-federation" {
				t.Fatal("configured federation policy file was skipped at startup")
			}
			if tc.useWebhooks && tc.webhook != "" && instance.Config.Webhooks.Policy.PolicyID != "unit-webhook" {
				t.Fatal("configured webhook policy file was skipped at startup")
			}
		})
	}
}

func TestEgressFinalizersRefuseRetiredAndAbortedLocalWrites(t *testing.T) {
	cfg := localRuntimeConfig()
	cfg.Federation.Policy = unitPolicy("unit-federation", 1)
	cfg.Federation.PolicyDigest = "sha256:" + strings.Repeat("a", 64)
	generation, err := compileFederationGeneration(cfg, "unit", nil)
	if err != nil {
		t.Fatal(err)
	}
	state := newEgressPolicy(cfg, false, generation, nil, slog.New(slog.DiscardHandler), observability.New(time.Now), "owned-unit")
	federated := reloadingFederation{state}
	representations := externalRepresentationFetcher{outbound: reloadingRepresentations{state}}
	deny := func() error { t.Error("retired generation authorized a write"); return nil }
	for _, finalize := range []func(context.Context, string, func() error) error{
		generation.FinalizeEgress, federated.FinalizeEgress, representations.FinalizeExternalPolicy,
	} {
		if err := finalize(t.Context(), "retired", deny); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
			t.Fatalf("retired policy finalization returned %v", err)
		}
		sentinel := errors.New("transaction failure")
		if err := finalize(t.Context(), cfg.Federation.PolicyDigest, func() error { return sentinel }); !errors.Is(err, sentinel) {
			t.Fatalf("local commit failure was replaced: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := federated.FinalizeEgress(ctx, cfg.Federation.PolicyDigest, deny); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled finalization returned %v", err)
	}
	if err := federated.FinalizeEgress(t.Context(), cfg.Federation.PolicyDigest, func() error {
		if state.fence.TryLock() {
			state.fence.Unlock()
			t.Error("policy activation could acquire the fence during an admitted write")
		}
		return nil
	}); err != nil {
		t.Fatalf("could not finalize after a cancelled attempt: %v", err)
	}
	if !state.fence.TryLock() {
		t.Fatal("completed standalone write retained the activation fence")
	}
	state.fence.Unlock()
	if representations.PolicyDigest() != cfg.Federation.PolicyDigest {
		t.Fatal("representation adapter did not expose the active policy")
	}
	staticRepresentations := externalRepresentationFetcher{outbound: generation.representations}
	failure := errors.New("static representation commit failed")
	if err := staticRepresentations.FinalizeExternalPolicy(t.Context(), cfg.Federation.PolicyDigest, func() error { return failure }); !errors.Is(err, failure) {
		t.Fatalf("static representation did not return commit outcome: %v", err)
	}

	request := fetcher.Request{URL: "https://denied.invalid", ExpectedPolicyDigest: cfg.Federation.PolicyDigest}
	for _, boundary := range []federation.Fetcher{generation, federated, reloadingRepresentations{state}} {
		if _, err := boundary.Fetch(t.Context(), request); !errors.Is(err, fetcher.ErrPolicyDenied) {
			t.Fatalf("disabled route returned %v", err)
		}
	}
	if federated.EgressPolicy().Digest != cfg.Federation.PolicyDigest || generation.EgressPolicy().Digest != cfg.Federation.PolicyDigest {
		t.Fatal("routing and approval identity disagree")
	}
}

type webhookSenderFunc func(context.Context, webhook.SendRequest) (webhook.SendResult, error)

func (f webhookSenderFunc) Send(ctx context.Context, request webhook.SendRequest) (webhook.SendResult, error) {
	return f(ctx, request)
}

func TestReloadingWebhookUsesSuccessorSender(t *testing.T) {
	cfg := config.Defaults()
	cfg.Webhooks.Enabled = true
	cfg.Webhooks.PolicyFile = filepath.Join(t.TempDir(), "policy.json")
	putUnitPolicy(t, cfg.Webhooks.PolicyFile, unitPolicy("unit-webhook", 1))
	var err error
	cfg.Webhooks.Policy, cfg.Webhooks.PolicyDigest, err = cfg.ReloadEgressPolicy(true)
	if err != nil {
		t.Fatal(err)
	}
	oldCalls, newCalls := 0, 0
	first := webhookSenderFunc(func(context.Context, webhook.SendRequest) (webhook.SendResult, error) {
		oldCalls++
		return webhook.SendResult{Status: 200}, nil
	})
	next := webhookSenderFunc(func(_ context.Context, request webhook.SendRequest) (webhook.SendResult, error) {
		newCalls++
		if request.TenantID != unitEgressTenant || string(request.Body) != "owned fixture" {
			t.Fatal("sender replacement changed the already prepared envelope")
		}
		return webhook.SendResult{Status: 204}, nil
	})
	state := newEgressPolicy(cfg, true, webhook.Sender(first), func(config.FederationPolicy, string) (webhook.Sender, error) {
		return next, nil
	}, slog.New(slog.DiscardHandler), observability.New(time.Now), "owned-unit")
	sender := reloadingWebhookSender{state}
	req := webhook.SendRequest{TenantID: unitEgressTenant, Body: []byte("owned fixture")}
	if result, err := sender.Send(t.Context(), req); err != nil || result.Status != 200 {
		t.Fatalf("startup sender returned %+v, %v", result, err)
	}
	putUnitPolicy(t, cfg.Webhooks.PolicyFile, unitPolicy("unit-webhook", 2))
	state.reload(t.Context())
	if result, err := sender.Send(t.Context(), req); err != nil || result.Status != 204 || oldCalls != 1 || newCalls != 1 {
		t.Fatalf("successor sender returned %+v, %v, calls=%d/%d", result, err, oldCalls, newCalls)
	}
}

func TestReloadingTrustDelegatesToSelectedAuthority(t *testing.T) {
	cfg, bundle, now := trustRuntimeFixture(t)
	transport := &trustScript{bundle: bundle, digest: cfg.Federation.PolicyDigest}
	verifier, err := newTrustVerifier(cfg, transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	state := newEgressPolicy(cfg, false, federationGeneration{trust: verifier}, nil, slog.New(slog.DiscardHandler), observability.New(time.Now), "owned-unit")
	live := reloadingTrust{state}
	if !live.Enabled() {
		t.Fatal("selected authority was not enabled")
	}
	digest, authority, exists := live.Policy("owned")
	if !exists || authority != "ans-ra-local" || digest != cfg.TrustVerification.PolicyDigest(cfg.Federation.PolicyDigest) {
		t.Fatalf("selected authority = %q, policy = %q, present = %t", authority, digest, exists)
	}
	source := federation.Source{CredentialBinding: "fixture-without-resolver"}
	if err := live.ValidateSource(t.Context(), source); !errors.Is(err, fetcher.ErrCredentialChanged) {
		t.Fatalf("credential admission used the wrong verifier: %v", err)
	}
	_, result, err := live.Assess(t.Context(), jobs.TrustPayload{PolicyName: "absent", Entry: bundle.Entry}, func(context.Context) error { return nil }, func() time.Time { return now })
	var classified *jobs.HandlerError
	if !errors.As(err, &classified) || classified.Class != jobs.FailurePolicyDenied || result.CurrentRegistration || transport.calls != 0 {
		t.Fatalf("unknown authority reached evidence transport or returned %v", err)
	}
}
