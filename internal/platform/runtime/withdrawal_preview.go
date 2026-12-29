package runtime

import (
	"context"
	"sort"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

// PreviewPublicationRelease checks configured bundle hosts and retained Registry
// membership, including Registry hosts no longer in configuration.
func (p *publicationWithdrawalCoordinator) PreviewPublicationRelease(ctx context.Context, tenantID, releaseID string) ([]catalog.ReleaseWithdrawalSnapshot, error) {
	hosts := make([]string, 0, min(len(p.managers), publication.MaxWithdrawalPreviewHosts))
	for host, binding := range p.managers {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if binding.tenantID != tenantID {
			continue
		}
		if len(hosts) == publication.MaxWithdrawalPreviewHosts {
			return nil, catalog.E(catalog.CodeWorkLimitExceeded, "withdrawal preview exceeds its configured-host limit")
		}
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	budget := &publication.WithdrawalPreviewBudget{}
	affected := []catalog.ReleaseWithdrawalSnapshot{}
	for _, host := range hosts {
		snapshot, matched, err := p.managers[host].manager.PreviewReleaseWithdrawal(ctx, tenantID, releaseID, budget)
		if err != nil {
			return nil, err
		}
		if matched {
			affected = append(affected, snapshot)
		}
	}
	if p.registryPreview != nil {
		registry, err := p.registryPreview(ctx, tenantID, releaseID)
		if err != nil {
			return nil, err
		}
		affected = append(affected, registry...)
	}
	return affected, nil
}
