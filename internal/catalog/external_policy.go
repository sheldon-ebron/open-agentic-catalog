package catalog

import "context"

type externalPolicyContextKey struct{}

// bindExternalPolicy keeps follow-up representations on one policy generation.
func (s *Service) bindExternalPolicy(ctx context.Context) context.Context {
	if s.externalFetcher == nil {
		return ctx
	}
	return context.WithValue(ctx, externalPolicyContextKey{}, s.externalFetcher.PolicyDigest())
}

func (s *Service) externalPolicyDigest(ctx context.Context) string {
	if digest, ok := ctx.Value(externalPolicyContextKey{}).(string); ok {
		return digest
	}
	return s.externalFetcher.PolicyDigest()
}

func (s *Service) finalizeExternalPolicy(ctx context.Context, dependsOnEgress bool, complete func() error) error {
	if dependsOnEgress {
		if active, ok := s.externalFetcher.(interface {
			FinalizeExternalPolicy(context.Context, string, func() error) error
		}); ok {
			return active.FinalizeExternalPolicy(ctx, s.externalPolicyDigest(ctx), complete)
		}
	}
	return complete()
}
