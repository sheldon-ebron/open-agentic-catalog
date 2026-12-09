package runtime

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/observability"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/webhook"
)

const egressReloadInterval = 30 * time.Second

type egressGeneration[T any] struct {
	policy config.FederationPolicy
	digest string
	value  T
}

// egressPolicy owns one immutable policy family. The fence orders activation
// with final state admission. Exchange admission only reads the atomic pointer.
type egressPolicy[T any] struct {
	active    atomic.Pointer[egressGeneration[T]]
	fence     sync.RWMutex
	settings  config.Config
	webhooks  bool
	compile   func(config.FederationPolicy, string) (T, error)
	logger    *slog.Logger
	metrics   *observability.Registry
	lastError string
}

func newEgressPolicy[T any](c config.Config, webhooks bool, initial T, compile func(config.FederationPolicy, string) (T, error), logger *slog.Logger, metrics *observability.Registry, instanceID string) *egressPolicy[T] {
	policy, digest, family := c.Federation.Policy, c.Federation.PolicyDigest, "federation"
	if webhooks {
		policy, digest, family = c.Webhooks.Policy, c.Webhooks.PolicyDigest, "webhook"
	}
	state := &egressPolicy[T]{settings: c, webhooks: webhooks, compile: compile, logger: logger.With("policy_family", family, "instance_id", instanceID), metrics: metrics}
	initialGeneration := &egressGeneration[T]{policy: policy, digest: digest, value: initial}
	state.active.Store(initialGeneration)
	state.report("egress_policy.started", initialGeneration)
	return state
}

func (p *egressPolicy[T]) report(event string, generation *egressGeneration[T]) {
	p.logger.Info("egress policy active", "event", event, "policy_id", generation.policy.PolicyID, "revision", generation.policy.Revision, "digest", generation.digest)
}

func (p *egressPolicy[T]) reject(active *egressGeneration[T], reason string) {
	p.metrics.ObserveEgressReload(p.webhooks, false)
	if p.lastError != reason {
		p.logger.Warn("egress policy candidate rejected", "event", "egress_policy.rejected", "reason", reason, "policy_id", active.policy.PolicyID, "revision", active.policy.Revision, "digest", active.digest)
		p.lastError = reason
	}
}

func (p *egressPolicy[T]) reload(ctx context.Context) {
	active := p.active.Load()
	policy, digest, err := p.settings.ReloadEgressPolicy(p.webhooks)
	if err != nil {
		p.reject(active, "invalid_input")
		return
	}
	if digest == active.digest {
		p.lastError = ""
		return
	}
	if policy.PolicyID != active.policy.PolicyID || policy.Revision <= active.policy.Revision {
		p.reject(active, "invalid_revision")
		return
	}
	if !p.webhooks && !validGrantSuccessor(active.policy, policy) {
		p.reject(active, "invalid_grant_revision")
		return
	}
	value, err := p.compile(policy, digest)
	if err != nil {
		p.reject(active, "invalid_topology")
		return
	}
	// A waiting writer prevents new finalizations from overtaking activation.
	// Readers hold this fence only for local state finalization and commit.
	p.fence.Lock()
	if ctx.Err() != nil {
		p.fence.Unlock()
		return
	}
	generation := &egressGeneration[T]{policy: policy, digest: digest, value: value}
	p.active.Store(generation)
	p.fence.Unlock()
	p.lastError = ""
	p.metrics.ObserveEgressReload(p.webhooks, true)
	p.report("egress_policy.activated", generation)
}

func (p *egressPolicy[T]) Run(ctx context.Context) error {
	ticker := time.NewTicker(egressReloadInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			p.reload(ctx)
		}
	}
}

func (p *egressPolicy[T]) exchange(ctx context.Context, generation *egressGeneration[T]) context.Context {
	return fetcher.WithExchangeAdmission(ctx, func() error {
		if p.active.Load() != generation {
			return fetcher.ErrPolicyChanged
		}
		return nil
	})
}

type reloadingWebhookSender struct{ policy *egressPolicy[webhook.Sender] }

func (s reloadingWebhookSender) Send(ctx context.Context, request webhook.SendRequest) (webhook.SendResult, error) {
	generation := s.policy.active.Load()
	return generation.value.Send(s.policy.exchange(ctx, generation), request)
}
