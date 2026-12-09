package authn

import (
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"testing"

	"pgregory.net/rapid"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
)

func TestPropertyIntrospectionPrincipalFences(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		verifier := testPrincipalVerifier()
		subject := rapid.SampledFrom([]string{"service-a", "a human subject", "propriétaire", "部署主体"}).Draw(t, "subject")
		age := rapid.IntRange(0, 3599).Draw(t, "token age")
		remaining := rapid.IntRange(1, 3600-age).Draw(t, "token lifetime remaining")
		claims := map[string]any{
			"active": true, "iss": unitIssuer, "sub": subject, "aud": "catalog",
			"token_type": rapid.SampledFrom([]string{"Bearer", "bearer", "bEaReR"}).Draw(t, "bearer spelling"),
			"iat":        introspectionTestNow - age, "exp": introspectionTestNow + remaining,
			"roles": []string{"tenant_admin"}, "scp": "catalog.write", "tenantId": "provider-tenant",
		}
		want := identity.Principal{Issuer: unitIssuer, Subject: subject, TenantID: unitTenant}
		if rapid.Bool().Draw(t, "audience list") {
			claims["aud"] = rapid.Permutation([]string{"not-catalog", "catalog", "catalog-test"}).Draw(t, "audience order")
		}
		if rapid.Bool().Draw(t, "issuer scopes") {
			claims["scope"] = "  Catalog.Read  catalog.read catalog.read "
			want.Claims = map[string]string{"scope:Catalog.Read": "true", "scope:catalog.read": "true"}
		}
		if rapid.Bool().Draw(t, "shared tenant") {
			verifier.tenantID, verifier.organizationClaim = "", "company.id"
			company := rapid.SampledFrom([]string{"group-a", "group-b", "经营组织"}).Draw(t, "external organization")
			claims["company.id"] = company
			want.TenantID, want.ExternalOrganization = "", company
		}
		verify := func(claims map[string]any) (identity.Principal, error) {
			t.Helper()
			raw, err := json.Marshal(claims)
			if err != nil {
				t.Fatal(err)
			}
			return verifier.verifiedPrincipal(raw)
		}
		if got, err := verify(claims); err != nil || got.Issuer != want.Issuer || got.Subject != want.Subject || got.TenantID != want.TenantID ||
			got.ExternalOrganization != want.ExternalOrganization || !maps.Equal(got.Claims, want.Claims) {
			t.Fatalf("valid issued evidence projected %+v, error %v; want %+v", got, err, want)
		}
		for _, bad := range []struct {
			name  string
			value any
		}{
			{"active", false}, {"iss", unitIssuer + "/another-realm"}, {"aud", []string{"not-catalog", "catalog-test"}},
			{"sub", subject + "\x7f"}, {"token_type", "refresh_token"}, {"exp", introspectionTestNow},
			{"nbf", introspectionTestNow + 1},
		} {
			before, present := claims[bad.name]
			claims[bad.name] = bad.value
			if got, err := verify(claims); !errors.Is(err, errIntrospectionRefused) || !reflect.DeepEqual(got, identity.Principal{}) {
				t.Fatalf("incorrect %s produced a principal or the wrong failure: %+v, %v", bad.name, got, err)
			}
			if present {
				claims[bad.name] = before
			} else {
				delete(claims, bad.name)
			}
		}
	})
}
