package authn

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
)

const introspectionTestNow = 1800000000

func introspectionTestClaims() map[string]any {
	return map[string]any{
		"active": true, "token_type": "Bearer", "iss": unitIssuer, "sub": "opaque-caller", "aud": "catalog",
		"exp": introspectionTestNow + 60, "iat": introspectionTestNow - 1, "nbf": introspectionTestNow,
		"scope": "catalog.read catalog.read catalog.write", "scp": "tenant.admin", "roles": []string{"tenant_admin"},
	}
}

func introspectionTestAuth(t *testing.T, endpoint string) config.Auth {
	t.Helper()
	file := filepath.Join(t.TempDir(), "client-secret")
	if err := os.WriteFile(file, []byte("fixture:client+proof!\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return config.Auth{
		Mode: "introspection", Issuer: unitIssuer, Audience: "catalog", TenancyMode: "dedicated", DedicatedTenantID: unitTenant,
		Introspection: &config.Introspection{Endpoint: endpoint, ClientID: "catalog verifier:1", ClientSecretFile: file},
	}
}

func testPrincipalVerifier() *Introspection {
	return &Introspection{issuer: unitIssuer, audience: "catalog", tenantID: unitTenant,
		now: func() time.Time { return time.Unix(introspectionTestNow, 0) }}
}

func TestAuthenticatorFactorySelectsIntrospection(t *testing.T) {
	const endpoint = "https://127.0.0.1:1/introspect"
	cfg := introspectionTestAuth(t, endpoint)
	cfg.Issuer = "https://127.0.0.1:1"
	resolver := resolverFunc(func(context.Context, identity.Principal) (identity.Actor, error) {
		t.Fatal("authenticator construction resolved a member")
		return identity.Actor{}, nil
	})
	verifier, err := New(t.Context(), cfg, resolver)
	configured, ok := verifier.(*Introspection)
	if err != nil || !ok || configured.endpoint != endpoint {
		t.Fatalf("factory did not select the configured introspection verifier: %v", err)
	}
	if configured.TrustBundleDigest() != "" {
		t.Fatal("an absent private CA produced a trust digest")
	}
	mixedContext, cancel := context.WithCancel(t.Context())
	cancel()
	for _, mode := range []string{"oidc", "development"} {
		mixed := cfg
		mixed.Mode = mode
		if verifier, err := New(mixedContext, mixed, resolver); verifier != nil || err == nil || !strings.Contains(err.Error(), "cannot configure introspection") {
			t.Fatalf("accepted mixed authentication for %s: %v", mode, err)
		}
	}
	missing := cfg
	missing.Introspection = nil
	if verifier, err := New(t.Context(), missing, resolver); verifier != nil || err == nil || !strings.Contains(err.Error(), "requires auth.introspection") {
		t.Fatalf("factory accepted an absent introspection profile: %v", err)
	}
	certificate := oidcTrustCertificate(t)
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw})
	privateTrust := cfg
	privateTrust.TrustBundleFile = writeOIDCTrustFile(t, pemBytes)
	verifier, err = New(t.Context(), privateTrust, resolver)
	configured, ok = verifier.(*Introspection)
	if err != nil || !ok || configured.TrustBundleDigest() != fmt.Sprintf("sha256:%x", sha256.Sum256(pemBytes)) {
		t.Fatalf("factory did not load the configured private trust bytes: %v", err)
	}
	transport, ok := configured.client.Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil || transport.TLSClientConfig.RootCAs == nil {
		t.Fatal("verifier transport did not install private trust roots")
	}
	options := x509.VerifyOptions{Roots: transport.TLSClientConfig.RootCAs, CurrentTime: time.Unix(introspectionTestNow, 0), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}
	if _, err := certificate.Verify(options); err != nil {
		t.Fatalf("verifier transport did not trust its configured CA: %v", err)
	}
	badTrust := cfg
	badTrust.TrustBundleFile = filepath.Join(t.TempDir(), "malformed-ca.pem")
	if err := os.WriteFile(badTrust.TrustBundleFile, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if verifier, err := New(t.Context(), badTrust, resolver); verifier != nil || err == nil || !strings.Contains(err.Error(), "only PEM certificates") {
		t.Fatalf("factory admitted malformed private trust: %v", err)
	}
	cfg.Introspection.ClientSecretFile = filepath.Join(t.TempDir(), "absent")
	if verifier, err := New(t.Context(), cfg, resolver); verifier != nil || err == nil || !strings.Contains(err.Error(), "could not be opened") {
		t.Fatalf("factory admitted an unreadable verifier credential: %v", err)
	}
}

func TestIntrospectionResponseProfile(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		value       any
		result      string
		omitIssued  bool
	}{
		{name: "active string audience", result: "principal"},
		{name: "active audience list", field: "aud", value: []string{"other", "catalog"}, result: "principal"},
		{name: "maximum audiences", field: "aud", value: strings.Fields(strings.Repeat("extra ", 15) + "catalog"), result: "principal"},
		{name: "dedicated tenant cannot be replaced", field: "tenant", value: "foreign-tenant", result: "principal"},
		{name: "inactive", field: "active", value: false, result: "refused"},
		{name: "invalid active", field: "active", value: "true", result: "unavailable"},
		{name: "null active", field: "active", result: "unavailable"},
		{name: "wrong token type", field: "token_type", value: "refresh_token", result: "refused"},
		{name: "null token type", field: "token_type", result: "unavailable"},
		{name: "wrong issuer", field: "iss", value: "https://different.example.test", result: "refused"},
		{name: "invalid subject", field: "sub", value: " leading space", result: "refused"},
		{name: "wrong subject type", field: "sub", value: []string{"opaque-caller"}, result: "unavailable"},
		{name: "wrong audience", field: "aud", value: []string{"catalog-similar", "other"}, result: "refused"},
		{name: "audience case must match", field: "aud", value: "Catalog", result: "refused"},
		{name: "null audience item", field: "aud", value: []any{"catalog", nil}, result: "unavailable"},
		{name: "excess audiences", field: "aud", value: strings.Fields(strings.Repeat("extra ", 16) + "catalog"), result: "unavailable"},
		{name: "expired exactly", field: "exp", value: introspectionTestNow, result: "refused"},
		{name: "maximum remaining life", field: "exp", value: introspectionTestNow + 3600, result: "principal", omitIssued: true},
		{name: "long remaining life", field: "exp", value: introspectionTestNow + 3601, result: "refused", omitIssued: true},
		{name: "maximum issued lifetime", field: "iat", value: introspectionTestNow - 3540, result: "principal"},
		{name: "long issued lifetime", field: "iat", value: introspectionTestNow - 3541, result: "refused"},
		{name: "future issue", field: "iat", value: introspectionTestNow + 1, result: "refused"},
		{name: "future activation", field: "nbf", value: introspectionTestNow + 1, result: "refused"},
		{name: "date wrong type", field: "iat", value: "1800000000", result: "unavailable"},
		{name: "date null", field: "nbf", result: "unavailable"},
		{name: "date fractional", field: "exp", value: 1800000000.25, result: "unavailable"},
		{name: "date zero", field: "nbf", value: 0, result: "unavailable"},
		{name: "date past profile maximum", field: "exp", value: int64(253402300800), result: "unavailable"},
		{name: "scope wrong type", field: "scope", value: []string{"catalog.read"}, result: "unavailable"},
		{name: "scope null", field: "scope", result: "unavailable"},
		{name: "scope too long", field: "scope", value: strings.Repeat("a", maxIntrospectionScope+1), result: "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := introspectionTestClaims()
			if tc.field != "" {
				claims[tc.field] = tc.value
			}
			if tc.omitIssued {
				delete(claims, "iat")
			}
			principal, err := testPrincipalVerifier().verifiedPrincipal(mustJSON(t, claims))
			switch tc.result {
			case "principal":
				want := identity.Principal{Issuer: unitIssuer, Subject: "opaque-caller", TenantID: unitTenant,
					Claims: map[string]string{"scope:catalog.read": "true", "scope:catalog.write": "true"}}
				if err != nil || !reflect.DeepEqual(principal, want) {
					t.Fatalf("principal = %#v, error %v", principal, err)
				}
			case "refused":
				if !errors.Is(err, errIntrospectionRefused) || principal.Subject != "" {
					t.Fatalf("expected caller refusal, got %v", err)
				}
			case "unavailable":
				if identity.ErrorCodeOf(err) != identity.CodeDependency || principal.Subject != "" {
					t.Fatalf("expected provider failure, got %v", err)
				}
			}
		})
	}
}

func TestIntrospectionResponseRequiredMembersAndTenancy(t *testing.T) {
	if got, err := testPrincipalVerifier().verifiedPrincipal([]byte(`{"active":false}`)); !errors.Is(err, errIntrospectionRefused) || !reflect.DeepEqual(got, identity.Principal{}) {
		t.Fatalf("normal inactive response was not a caller refusal: %v", err)
	}
	for _, name := range []string{"active", "iss", "sub", "aud", "exp", "token_type", "tenant"} {
		t.Run(name, func(t *testing.T) {
			claims := introspectionTestClaims()
			claims["tenant"] = "customer"
			delete(claims, name)
			verifier := testPrincipalVerifier()
			verifier.tenantID, verifier.organizationClaim = "", "tenant"
			if _, err := verifier.verifiedPrincipal(mustJSON(t, claims)); identity.ErrorCodeOf(err) != identity.CodeDependency {
				t.Fatalf("missing %s: %v", name, err)
			}
		})
	}
	claims := introspectionTestClaims()
	claims["tenant"] = "customer"
	delete(claims, "scope")
	delete(claims, "iat")
	delete(claims, "nbf")
	verifier := testPrincipalVerifier()
	verifier.tenantID, verifier.organizationClaim = "", "tenant"
	if got, err := verifier.verifiedPrincipal(mustJSON(t, claims)); err != nil || got.ExternalOrganization != "customer" || got.TenantID != "" || len(got.Claims) != 0 {
		t.Fatalf("shared scope-free principal: %#v %v", got, err)
	}
	claims["tenant"] = " customer"
	if got, err := verifier.verifiedPrincipal(mustJSON(t, claims)); !errors.Is(err, errIntrospectionRefused) || got.ExternalOrganization != "" {
		t.Fatalf("invalid shared organization escaped verification: %#v %v", got, err)
	}
	for _, raw := range []string{`null`, `[]`, `{`, `{"active":false,"active":true}`, `{"active":false}{}`, `{"active":false,"extension":"\ud800"}`} {
		if _, err := verifier.verifiedPrincipal([]byte(raw)); identity.ErrorCodeOf(err) != identity.CodeDependency {
			t.Fatalf("ambiguous/malformed JSON accepted: %v", err)
		}
	}
}

func TestIntrospectionResponseLengthLimitsUseDecodedBytes(t *testing.T) {
	maxIdentifier := strings.Repeat("é", 256)
	maxIssuer := "https://identity.example.test/" + strings.Repeat("a", 2048-len("https://identity.example.test/"))
	maxScope := "catalog.read" + strings.Repeat(" ", 4096-len("catalog.read"))
	verifier := testPrincipalVerifier()
	verifier.issuer = maxIssuer
	verifier.audience = maxIdentifier
	verifier.tenantID, verifier.organizationClaim = "", "company"
	claims := introspectionTestClaims()
	claims["iss"], claims["sub"], claims["aud"] = maxIssuer, maxIdentifier, maxIdentifier
	claims["scope"], claims["company"] = maxScope, maxIdentifier
	want := identity.Principal{Issuer: maxIssuer, Subject: maxIdentifier, ExternalOrganization: maxIdentifier, Claims: map[string]string{"scope:catalog.read": "true"}}
	for _, aud := range []any{maxIdentifier, []string{"another-resource", maxIdentifier}} {
		claims["aud"] = aud
		if got, err := verifier.verifiedPrincipal(mustJSON(t, claims)); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("valid maximum-length claims were refused: %v", err)
		}
	}
	for _, tc := range []struct {
		field string
		value any
	}{
		{"iss", maxIssuer + "a"}, {"sub", maxIdentifier + "a"}, {"aud", maxIdentifier + "a"},
		{"aud", []string{maxIdentifier, maxIdentifier + "a"}}, {"scope", maxScope + " "}, {"company", maxIdentifier + "a"},
	} {
		before := claims[tc.field]
		claims[tc.field] = tc.value
		if got, err := verifier.verifiedPrincipal(mustJSON(t, claims)); identity.ErrorCodeOf(err) != identity.CodeDependency || !reflect.DeepEqual(got, identity.Principal{}) {
			t.Errorf("oversized %s did not fail as malformed provider evidence: %v", tc.field, err)
		}
		claims[tc.field] = before
	}
}

func TestIntrospectionWireAndResolverBoundary(t *testing.T) {
	const endpoint = "https://provider.example.test/oauth/introspect"
	cfg := introspectionTestAuth(t, endpoint)
	requests, resolutions := 0, 0
	verifier, err := newIntrospection(cfg, resolverFunc(func(_ context.Context, principal identity.Principal) (identity.Actor, error) {
		resolutions++
		if principal.Issuer != unitIssuer || principal.TenantID != unitTenant || principal.Subject != "opaque-caller" || len(principal.Claims) != 2 {
			t.Fatalf("unexpected principal: %#v", principal)
		}
		return identity.Actor{}, identity.E(identity.CodeDependency, "owned policy unavailable")
	}), testPrincipalVerifier().now)
	if err != nil {
		t.Fatal(err)
	}
	active := true
	verifier.client.Transport = oidcRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		user, pass, basic := r.BasicAuth()
		if !basic || user != "catalog+verifier%3A1" || pass != "fixture%3Aclient%2Bproof%21" || r.GetBody != nil || r.Method != http.MethodPost || r.URL.String() != endpoint || r.Header.Get("Accept") != "application/json" {
			t.Fatal("introspection did not use the fixed authenticated POST")
		}
		defer func() { _ = r.Body.Close() }()
		if err := r.ParseForm(); err != nil || r.PostForm.Get("token") != "local+opaque/=" || r.PostForm.Get("token_type_hint") != "access_token" || len(r.PostForm) != 2 {
			t.Fatal("unexpected introspection form")
		}
		claims := introspectionTestClaims()
		claims["active"] = active
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(mustJSON(t, claims))))}, nil
	})
	for _, bad := range []string{"", "a b", "a,b", "=abc", "a=b", "==", "é", strings.Repeat("a", maxIntrospectionTokenBytes+1)} {
		if _, err := verifier.Authenticate(t.Context(), bad); !errors.Is(err, errIntrospectionRefused) {
			t.Fatal("invalid local bearer did not fail before verification")
		}
	}
	if requests != 0 || resolutions != 0 {
		t.Fatal("unadmitted token reached authority")
	}
	if _, err := verifier.Authenticate(t.Context(), "local+opaque/="); identity.ErrorCodeOf(err) != identity.CodeDependency || requests != 1 || resolutions != 1 {
		t.Fatal("verified token did not preserve the current policy outage")
	}
	active = false
	if _, err := verifier.Authenticate(t.Context(), "local+opaque/="); !errors.Is(err, errIntrospectionRefused) || requests != 2 || resolutions != 1 {
		t.Fatal("a previous verification was reused after revocation")
	}
}

func TestIntrospectionUsesCurrentMembershipForStillActiveToken(t *testing.T) {
	cfg := introspectionTestAuth(t, "https://provider.example.test/introspect")
	cfg.TenancyMode, cfg.DedicatedTenantID, cfg.OrganizationClaim = "shared", "", "company"
	claims := introspectionTestClaims()
	claims["company"], claims["tenantId"], claims["actorType"] = "external-group", "provider-tenant", "human"
	raw := mustJSON(t, claims)
	requests, resolutions := 0, 0
	var current identity.Actor
	var membershipErr error
	principal := identity.Principal{Issuer: unitIssuer, ExternalOrganization: "external-group", Subject: "opaque-caller", Claims: map[string]string{
		"scope:catalog.read": "true", "scope:catalog.write": "true",
	}}
	verifier, err := newIntrospection(cfg, resolverFunc(func(_ context.Context, got identity.Principal) (identity.Actor, error) {
		resolutions++
		if !reflect.DeepEqual(got, principal) {
			t.Fatal("issuer evidence replaced a Catalog membership field")
		}
		return current, membershipErr
	}), testPrincipalVerifier().now)
	if err != nil {
		t.Fatal(err)
	}
	verifier.client.Transport = oidcRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		defer func() { _ = r.Body.Close() }()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
	})
	member := identity.Actor{Subject: "opaque-caller", TenantID: unitTenant, ActorType: identity.ActorService, Roles: []identity.Role{identity.RoleReader}}
	restored := member
	restored.Roles = nil
	for index, tc := range []struct {
		actor identity.Actor
		err   error
	}{
		{actor: member}, {err: identity.E(identity.CodeUnauthenticated, "synthetic inactive membership")}, {actor: restored},
	} {
		current, membershipErr = tc.actor, tc.err
		got, err := verifier.Authenticate(t.Context(), "same-active-token")
		if !errors.Is(err, tc.err) || !reflect.DeepEqual(got, tc.actor) || resolutions != index+1 || requests != index+1 {
			t.Fatalf("verification %d did not use current membership: %v", index+1, err)
		}
	}
}

func TestIntrospectionTransportAdmission(t *testing.T) {
	const endpoint = "https://provider.example.test/oauth/introspect"
	const limit = 32 << 10
	valid := string(mustJSON(t, introspectionTestClaims()))
	bounded := valid + strings.Repeat(" ", limit-len(valid))
	const excess = 1024
	streamed := strings.NewReader(bounded + strings.Repeat(" ", excess))
	privateFailure := errors.New("synthetic provider details")
	for _, tc := range []struct {
		name, mediaType string
		status          int
		length          int64
		body            io.Reader
		transportErr    bool
		cancel          bool
		allowed         bool
	}{
		{name: "exact response limit", status: http.StatusOK, mediaType: "application/json; charset=utf-8", length: limit, body: strings.NewReader(bounded), allowed: true},
		{name: "transport failure", transportErr: true},
		{name: "credential refused by provider", status: http.StatusUnauthorized, mediaType: "application/json", body: strings.NewReader(valid)},
		{name: "redirect to GET", status: http.StatusFound, mediaType: "application/json", body: strings.NewReader(valid)},
		{name: "redirect preserving POST", status: http.StatusTemporaryRedirect, mediaType: "application/json", body: strings.NewReader(valid)},
		{name: "malformed media type", status: http.StatusOK, mediaType: "application/json; charset=", body: strings.NewReader(valid)},
		{name: "wrong media type", status: http.StatusOK, mediaType: "text/plain", body: strings.NewReader(valid)},
		{name: "excess declared length", status: http.StatusOK, mediaType: "application/json", length: limit + 1, body: strings.NewReader(valid)},
		{name: "excess streamed length", status: http.StatusOK, mediaType: "application/json", length: -1, body: streamed},
		{name: "body read failure", status: http.StatusOK, mediaType: "application/json", body: iotest.ErrReader(privateFailure)},
		{name: "canceled before membership lookup", status: http.StatusOK, mediaType: "application/json", body: strings.NewReader(valid), cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests, resolutions := 0, 0
			want := identity.Actor{Subject: "local-member", TenantID: unitTenant, Roles: []identity.Role{identity.RoleReader}}
			verifier, err := newIntrospection(introspectionTestAuth(t, endpoint), resolverFunc(func(_ context.Context, principal identity.Principal) (identity.Actor, error) {
				resolutions++
				if principal.Subject != "opaque-caller" || principal.TenantID != unitTenant {
					t.Fatal("verifier resolved a different principal")
				}
				return want, nil
			}), testPrincipalVerifier().now)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			body := &oidcTestBody{Reader: tc.body}
			verifier.client.Transport = oidcRoundTripFunc(func(request *http.Request) (*http.Response, error) {
				requests++
				if requests != 1 || request.URL.String() != endpoint {
					t.Fatal("verification retried or contacted another destination")
				}
				defer func() { _ = request.Body.Close() }()
				if tc.transportErr {
					return nil, privateFailure
				}
				if tc.cancel {
					cancel()
				}
				return &http.Response{StatusCode: tc.status, ContentLength: tc.length, Body: body, Header: http.Header{
					"Content-Type": {tc.mediaType}, "Location": {"https://elsewhere.example.test/receive"},
				}}, nil
			})
			actor, err := verifier.Authenticate(ctx, strings.Repeat("+", (16<<10)-1)+"=")
			if requests != 1 || !tc.transportErr && !body.closed {
				t.Fatal("verification did not make one bounded request and close its response")
			}
			if tc.body == streamed && streamed.Len() < excess-1 {
				t.Fatal("verification read beyond the response budget")
			}
			if tc.allowed {
				if err != nil || resolutions != 1 || !reflect.DeepEqual(actor, want) {
					t.Fatalf("valid bounded response did not return the resolved member: %v", err)
				}
			} else if identity.ErrorCodeOf(err) != identity.CodeDependency || err.Error() != "OAuth token introspection is temporarily unavailable" || resolutions != 0 || actor.Subject != "" {
				t.Fatalf("invalid exchange did not fail safely before membership resolution: %v", err)
			}
		})
	}
}

func TestIntrospectionConcurrencyBudgetRecoversAfterCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const capacity = 32
		arrived := make(chan struct{}, capacity+1)
		results := make(chan error, capacity)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		verifier, err := newIntrospection(introspectionTestAuth(t, "https://provider.example.test/introspect"), resolverFunc(func(context.Context, identity.Principal) (identity.Actor, error) {
			t.Error("an incomplete exchange resolved membership")
			return identity.Actor{}, nil
		}), testPrincipalVerifier().now)
		if err != nil {
			t.Fatal(err)
		}
		transportFailure := errors.New("synthetic transport failure")
		verifier.client.Transport = oidcRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			defer func() { _ = request.Body.Close() }()
			arrived <- struct{}{}
			if ctx.Err() == nil {
				<-request.Context().Done()
			}
			return nil, transportFailure
		})
		for range capacity {
			go func() {
				_, err := verifier.Authenticate(ctx, "held-token")
				results <- err
			}()
		}
		synctest.Wait()
		if len(arrived) != capacity || len(results) != 0 {
			t.Fatal("verification did not admit exactly the configured in-flight budget")
		}
		if _, err := verifier.Authenticate(t.Context(), "excess-token"); identity.ErrorCodeOf(err) != identity.CodeDependency || len(arrived) != capacity {
			t.Fatal("a saturated verifier sent an extra request")
		}
		cancel()
		synctest.Wait()
		if len(results) != capacity {
			t.Fatal("cancellation did not finish all admitted requests")
		}
		for range capacity {
			if err := <-results; identity.ErrorCodeOf(err) != identity.CodeDependency {
				t.Fatalf("canceled exchange returned %v", err)
			}
		}
		if _, err := verifier.Authenticate(t.Context(), "fresh-token"); identity.ErrorCodeOf(err) != identity.CodeDependency || len(arrived) != capacity+1 {
			t.Fatal("failed verification did not release its in-flight slot")
		}
	})
}

func TestIntrospectionUsesEarlierVerificationDeadline(t *testing.T) {
	for _, tc := range []struct {
		name         string
		caller, want time.Duration
	}{
		{"caller deadline", time.Second, time.Second}, {"verifier deadline", 8 * time.Second, 3 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				verifier, err := newIntrospection(introspectionTestAuth(t, "https://provider.example.test/introspect"), resolverFunc(func(context.Context, identity.Principal) (identity.Actor, error) {
					t.Error("an expired request resolved membership")
					return identity.Actor{}, nil
				}), testPrincipalVerifier().now)
				if err != nil {
					t.Fatal(err)
				}
				started := make(chan struct{}, 1)
				verifier.client.Transport = oidcRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					defer func() { _ = r.Body.Close() }()
					started <- struct{}{}
					<-r.Context().Done()
					return nil, r.Context().Err()
				})
				ctx, cancel := context.WithTimeout(t.Context(), tc.caller)
				defer cancel()
				result := make(chan error, 1)
				go func() {
					_, err := verifier.Authenticate(ctx, "held-token")
					result <- err
				}()
				synctest.Wait()
				if len(started) != 1 || len(result) != 0 {
					t.Fatal("verification did not start exactly one pending exchange")
				}
				time.Sleep(tc.want - time.Nanosecond)
				synctest.Wait()
				if len(result) != 0 {
					t.Fatal("verification finished before the applicable deadline")
				}
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				select {
				case err := <-result:
					if identity.ErrorCodeOf(err) != identity.CodeDependency || len(started) != 1 {
						t.Fatalf("timed-out verification retried or returned the wrong failure: %v", err)
					}
				default:
					t.Fatal("verification exceeded the applicable deadline")
				}
			})
		})
	}
}

func FuzzIntrospectionResponse(f *testing.F) {
	valid, err := json.Marshal(introspectionTestClaims())
	if err != nil {
		f.Fatal(err)
	}
	for _, seed := range [][]byte{valid, []byte(`{"active":false}`), []byte(`{"active":true,"active":false}`), []byte(`null`), []byte(`{"active":true,"exp":1e300}`)} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > maxIntrospectionResponseBytes {
			return
		}
		principal, err := testPrincipalVerifier().verifiedPrincipal(raw)
		if err == nil && (principal.Issuer != unitIssuer || principal.TenantID != unitTenant || !identity.ValidSubject(principal.Subject) || principal.ExternalOrganization != "") {
			t.Fatal("authenticated principal escaped the configured resource and tenant")
		}
		if err != nil && principal.Subject != "" {
			t.Fatal("failed verification returned a principal")
		}
	})
}
