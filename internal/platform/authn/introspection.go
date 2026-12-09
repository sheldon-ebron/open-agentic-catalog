package authn

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
)

const (
	maxIntrospectionTokenBytes    = 16 << 10
	maxIntrospectionResponseBytes = 32 << 10
	maxIntrospectionConcurrent    = 32
	introspectionTimeout          = 3 * time.Second
)

// Introspection verifies each bearer at one startup-configured resource-bound
// endpoint before consulting current Catalog membership.
type Introspection struct {
	endpoint, authorization     string
	issuer, audience            string
	tenantID, organizationClaim string
	trustBundleDigest           string
	client                      *http.Client
	busy                        chan struct{}
	now                         func() time.Time
	resolver                    identity.Resolver
}

func newIntrospection(a config.Auth, resolver identity.Resolver, now func() time.Time) (*Introspection, error) {
	if err := a.ValidateIntrospection(); err != nil {
		return nil, err
	}
	secret, err := a.Introspection.ClientSecret()
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		DisableCompression:     true,
		MaxConnsPerHost:        maxIntrospectionConcurrent,
		MaxIdleConnsPerHost:    maxIntrospectionConcurrent,
		IdleConnTimeout:        time.Minute,
		MaxResponseHeaderBytes: 16 << 10,
	}
	var trustBundleDigest string
	if a.TrustBundleFile != "" {
		roots, digest, err := loadOIDCTrustBundle(a.TrustBundleFile)
		if err != nil {
			return nil, err
		}
		transport.TLSClientConfig.RootCAs = roots
		trustBundleDigest = digest
	}
	// RFC 6749 client_secret_basic form-encodes each component before Basic.
	credential := url.QueryEscape(a.Introspection.ClientID) + ":" + url.QueryEscape(secret)
	return &Introspection{
		endpoint: a.Introspection.Endpoint, authorization: "Basic " + base64.StdEncoding.EncodeToString([]byte(credential)),
		issuer: a.Issuer, audience: a.Audience, tenantID: a.DedicatedTenantID, organizationClaim: a.OrganizationClaim,
		trustBundleDigest: trustBundleDigest, busy: make(chan struct{}, maxIntrospectionConcurrent), now: now, resolver: resolver,
		client: &http.Client{Transport: transport, Timeout: introspectionTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

// TrustBundleDigest provides the exact startup trust identity to safe diagnostics.
func (i *Introspection) TrustBundleDigest() string { return i.trustBundleDigest }

func (i *Introspection) Authenticate(ctx context.Context, token string) (identity.Actor, error) {
	if !validIntrospectionBearer(token) {
		return identity.Actor{}, errIntrospectionRefused
	}
	principal, err := i.verify(ctx, token)
	if err != nil {
		return identity.Actor{}, err
	}
	if err := ctx.Err(); err != nil {
		return identity.Actor{}, introspectionUnavailable()
	}
	actor, err := i.resolver.ResolvePrincipal(ctx, principal)
	if err != nil {
		return identity.Actor{}, fmt.Errorf("resolve introspected Catalog membership: %w", err)
	}
	return actor, nil
}

func validIntrospectionBearer(token string) bool {
	if len(token) == 0 || len(token) > maxIntrospectionTokenBytes {
		return false
	}
	value := strings.TrimRight(token, "=")
	if value == "" {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-._~+/", r)) {
			return false
		}
	}
	return true
}

func (i *Introspection) verify(ctx context.Context, token string) (identity.Principal, error) {
	select {
	case i.busy <- struct{}{}:
		defer func() { <-i.busy }()
	default:
		return identity.Principal{}, introspectionUnavailable()
	}
	raw, err := i.introspect(ctx, token)
	if err != nil {
		return identity.Principal{}, err
	}
	return i.verifiedPrincipal(raw)
}

func (i *Introspection) introspect(ctx context.Context, token string) ([]byte, error) {
	form := url.Values{"token": {token}, "token_type_hint": {"access_token"}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, i.endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, introspectionUnavailable()
	}
	// Retain Content-Length without allowing the transport to replay this POST.
	request.GetBody = nil
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", i.authorization)
	response, err := i.client.Do(request) // #nosec G704 -- fixed, startup-validated HTTPS endpoint; no redirects or ambient proxy.
	if err != nil {
		return nil, introspectionUnavailable()
	}
	defer func() { _ = response.Body.Close() }()
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode != http.StatusOK || err != nil || mediaType != "application/json" || response.ContentLength > maxIntrospectionResponseBytes {
		return nil, introspectionUnavailable()
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxIntrospectionResponseBytes+1))
	if err != nil || len(raw) > maxIntrospectionResponseBytes {
		return nil, introspectionUnavailable()
	}
	return raw, nil
}

var errIntrospectionRefused = errors.New("OAuth token is not accepted by introspection")

func introspectionUnavailable() error {
	return identity.E(identity.CodeDependency, "OAuth token introspection is temporarily unavailable")
}
