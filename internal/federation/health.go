package federation

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
)

const (
	sourceHealthTimeout   = 2 * time.Second
	maxSourceHealthChecks = 8
)

// ErrSourceHealthBusy is a retryable admission failure before a peer request.
var ErrSourceHealthBusy = catalog.E(catalog.CodeDependencyUnavailable, "source health checks are busy")

// SourceHealth observes the saved source and one transient HTTP outcome.
type SourceHealth struct {
	SourceID       string       `json:"sourceId"`
	SourceRevision int64        `json:"sourceRevision"`
	SourceStatus   SourceStatus `json:"sourceStatus"`
	State          string       `json:"state"`
	ReasonCode     string       `json:"reasonCode,omitempty"`
	Reachable      bool         `json:"reachable"`
	HTTPStatus     int          `json:"httpStatus,omitempty"`
	CheckedAt      time.Time    `json:"checkedAt"`
	LatencyMS      int64        `json:"latencyMs"`
}

// CheckSourceHealth loads one authorized source before any egress. The store
// closes its read transaction before the check uses the observed configuration.
func (m *Manager) CheckSourceHealth(ctx context.Context, sourceID string) (SourceHealth, error) {
	actor, err := permissionActor(ctx, "source.inspect")
	if err != nil {
		return SourceHealth{}, err
	}
	source, err := m.store.GetSource(ctx, actor.TenantID, sourceID)
	if err != nil {
		if catalog.ErrorCodeOf(err) == catalog.CodeNotFound {
			// Use one public problem for missing, foreign, and removed sources.
			return SourceHealth{}, catalog.E(catalog.CodeNotFound, "federation source was not found")
		}
		return SourceHealth{}, err
	}
	if err := ctx.Err(); err != nil {
		return SourceHealth{}, err
	}
	select {
	case m.healthSlots <- struct{}{}:
		defer func() { <-m.healthSlots }()
	default:
		return SourceHealth{}, ErrSourceHealthBusy
	}
	started := time.Now()
	probe, cancel := context.WithDeadline(ctx, started.Add(sourceHealthTimeout))
	defer cancel()
	access := m.approvedAccess(ctx, source)
	outbound := access.request(source.Endpoint, fetcher.Request{StatusOnly: true})
	result, err := m.fetcher.Fetch(probe, outbound)
	if ctx.Err() != nil {
		return SourceHealth{}, ctx.Err()
	}
	concluded := time.Now()
	if err == nil && !result.FetchedAt.IsZero() {
		concluded = result.FetchedAt
	}
	health := SourceHealth{SourceID: source.ID, SourceRevision: source.Revision, SourceStatus: source.Status,
		CheckedAt: m.clock.Now().UTC(), LatencyMS: max(0, concluded.Sub(started).Milliseconds())}
	if err != nil {
		health.State = "failed"
		switch {
		case errors.Is(err, context.DeadlineExceeded), errors.Is(probe.Err(), context.DeadlineExceeded):
			health.ReasonCode = "timeout"
		case errors.Is(err, fetcher.ErrPolicyChanged):
			health.ReasonCode = "policy_changed"
		case errors.Is(err, fetcher.ErrPolicyDenied), errors.Is(err, fetcher.ErrInvalidTarget):
			health.ReasonCode = "policy_denied"
		case errors.Is(err, fetcher.ErrCredentialUnavailable):
			health.ReasonCode = "credential_unavailable"
		case errors.Is(err, fetcher.ErrTransport):
			health.ReasonCode = "transport_error"
		default:
			return SourceHealth{}, catalog.Wrap(catalog.CodeInternal, "check source health", err)
		}
		return health, nil
	}
	if result.Status < 100 || result.Status > 599 {
		return SourceHealth{}, catalog.E(catalog.CodeInternal, "source health exchange returned an invalid status")
	}
	health.Reachable = true
	health.HTTPStatus = result.Status
	switch {
	case result.Status >= 200 && result.Status < 300:
		health.State = "healthy"
	case result.Status == http.StatusUnauthorized || result.Status == http.StatusForbidden:
		health.State, health.ReasonCode = "degraded", "auth_failed"
	default:
		health.State, health.ReasonCode = "degraded", "http_error"
	}
	return health, nil
}
