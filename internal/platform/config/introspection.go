package config

import (
	"net/url"
	"path/filepath"
	"strings"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/safeerr"
)

// ValidateIntrospection checks every configured authority before the verifier
// loads trust or credentials. Only the API invokes it during runtime admission.
func (a Auth) ValidateIntrospection() error {
	if a.ScopeClaim != nil {
		return safeerr.New("config: auth.scopeClaim is supported only in OIDC mode")
	}
	if err := a.validateExternalIssuer(true); err != nil {
		return err
	}
	settings := a.Introspection
	if settings == nil {
		return safeerr.New("config: introspection mode requires auth.introspection")
	}
	endpoint, err := url.Parse(settings.Endpoint)
	if err != nil || len(settings.Endpoint) > 2048 || !validURLHost(endpoint) || endpoint.Scheme != "https" || endpoint.String() != settings.Endpoint ||
		endpoint.User != nil || endpoint.ForceQuery || strings.Contains(settings.Endpoint, "#") || endpoint.RawQuery != "" {
		return safeerr.New("config: auth.introspection.endpoint must be an absolute HTTPS URL without user info, query or fragment")
	}
	if !identity.ValidSubject(settings.ClientID) {
		return safeerr.New("config: auth.introspection.clientId must be a non-empty bounded string")
	}
	if path := settings.ClientSecretFile; !filepath.IsAbs(path) || !cleanAuthFile(path) {
		return safeerr.New("config: auth.introspection.clientSecretFile must be a clean absolute file path")
	}
	if a.TenancyMode == "shared" {
		switch a.OrganizationClaim {
		case "active", "aud", "client_id", "exp", "iat", "iss", "jti", "nbf", "scope", "sub", "token_type", "username":
			return safeerr.New("config: introspection organizationClaim must name a distinct provider extension")
		}
	}
	return nil
}

func (a Auth) validateExternalIssuer(requireHTTPS bool) error {
	if path := a.TrustBundleFile; path != "" && (!cleanAuthFile(path) || requireHTTPS && !filepath.IsAbs(path)) {
		return safeerr.New("config: auth.trustBundleFile must be a clean file path, absolute in production or introspection mode")
	}
	name := "OIDC"
	if a.Mode == "introspection" {
		name = "introspection"
	}
	if strings.TrimSpace(a.Issuer) == "" || strings.TrimSpace(a.Issuer) != a.Issuer || len(a.Issuer) > 2048 ||
		strings.TrimSpace(a.Audience) == "" || strings.TrimSpace(a.Audience) != a.Audience || len(a.Audience) > 512 ||
		strings.ContainsAny(a.Audience, "\x00\r\n") || len(a.DevelopmentTokens) != 0 {
		return safeerr.New("config: " + name + " issuer and audience are required and development identities are forbidden")
	}
	issuer, err := url.Parse(a.Issuer)
	if err != nil || !validURLHost(issuer) || issuer.Scheme != "http" && issuer.Scheme != "https" || issuer.User != nil || issuer.RawQuery != "" || issuer.Fragment != "" || requireHTTPS && issuer.Scheme != "https" {
		return safeerr.New("config: " + name + " issuer must be an absolute HTTP or HTTPS URL, and HTTPS in production or introspection mode")
	}
	switch a.TenancyMode {
	case "dedicated":
		if !identity.ValidTenantID(a.DedicatedTenantID) || a.OrganizationClaim != "" {
			return safeerr.New("config: dedicated " + name + " tenancy requires dedicatedTenantId and no organizationClaim")
		}
	case "shared":
		if a.DedicatedTenantID != "" || !validClaimName(a.OrganizationClaim) {
			return safeerr.New("config: shared " + name + " tenancy requires organizationClaim and no dedicatedTenantId")
		}
	default:
		return safeerr.New("config: " + name + " tenancyMode must be dedicated or shared")
	}
	return nil
}

func cleanAuthFile(path string) bool {
	return filepath.Clean(path) == path && strings.TrimSpace(path) == path && !strings.ContainsAny(path, "\x00\r\n")
}
