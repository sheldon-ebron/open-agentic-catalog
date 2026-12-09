package authn

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jsondoc"
)

const (
	maxIntrospectionAudience = 16
	maxIntrospectionScope    = 4096
	maxIntrospectionLifetime = time.Hour
	maxIntrospectionUnixTime = 253402300799 // End of year 9999.
)

type introspectionClaims map[string]json.RawMessage

func (i *Introspection) verifiedPrincipal(raw []byte) (identity.Principal, error) {
	var claims introspectionClaims
	if jsondoc.Validate(raw) != nil || json.Unmarshal(raw, &claims) != nil || claims == nil {
		return identity.Principal{}, introspectionUnavailable()
	}
	switch string(claims["active"]) {
	case "false":
		return identity.Principal{}, errIntrospectionRefused
	case "true":
	default:
		return identity.Principal{}, introspectionUnavailable()
	}
	return i.activePrincipal(claims)
}

func (i *Introspection) activePrincipal(claims introspectionClaims) (identity.Principal, error) {
	issuer, issuerOK := claims.requiredString("iss", 2048)
	subject, subjectOK := claims.requiredString("sub", 512)
	tokenType, tokenTypeOK := claims.requiredString("token_type", 32)
	audiences, audienceOK := claims.audiences()
	scope, scopeOK := claims.optionalScope()
	if !issuerOK || !subjectOK || !tokenTypeOK || !audienceOK || !scopeOK {
		return identity.Principal{}, introspectionUnavailable()
	}
	principal := identity.Principal{Issuer: issuer, Subject: subject, TenantID: i.tenantID}
	if i.organizationClaim != "" {
		organization, ok := claims.requiredString(i.organizationClaim, 512)
		if !ok {
			return identity.Principal{}, introspectionUnavailable()
		}
		if !identity.ValidSubject(organization) {
			return identity.Principal{}, errIntrospectionRefused
		}
		principal.ExternalOrganization = organization
	}
	if err := claims.validateTime(i.now().Unix()); err != nil {
		return identity.Principal{}, err
	}
	if issuer != i.issuer || !identity.ValidSubject(subject) || !strings.EqualFold(tokenType, "Bearer") || !slices.Contains(audiences, i.audience) {
		return identity.Principal{}, errIntrospectionRefused
	}
	principal.Claims = scopeFacts(scope)
	return principal, nil
}

func (c introspectionClaims) requiredString(name string, maxBytes int) (string, bool) {
	var value string
	ok := json.Unmarshal(c[name], &value) == nil && value != "" && len(value) <= maxBytes
	return value, ok
}

func (c introspectionClaims) audiences() ([]string, bool) {
	if value, ok := c.requiredString("aud", 512); ok {
		return []string{value}, identity.ValidSubject(value)
	}
	var values []string
	if json.Unmarshal(c["aud"], &values) != nil || len(values) == 0 || len(values) > maxIntrospectionAudience {
		return nil, false
	}
	for _, value := range values {
		if !identity.ValidSubject(value) {
			return nil, false
		}
	}
	return values, true
}

func (c introspectionClaims) optionalScope() (string, bool) {
	raw, present := c["scope"]
	if !present {
		return "", true
	}
	var scope string
	ok := len(raw) != 0 && raw[0] == '"' && json.Unmarshal(raw, &scope) == nil && len(scope) <= maxIntrospectionScope
	return scope, ok
}

func (c introspectionClaims) validateTime(now int64) error {
	exp, expOK := introspectionTime(c["exp"])
	issued, issuedOK := c.optionalTime("iat")
	usable, usableOK := c.optionalTime("nbf")
	if !expOK || !issuedOK || !usableOK {
		return introspectionUnavailable()
	}
	lifetime := int64(maxIntrospectionLifetime / time.Second)
	if exp <= now || exp-now > lifetime || usable > now || issued > now || issued != 0 && exp-issued > lifetime {
		return errIntrospectionRefused
	}
	return nil
}

func (c introspectionClaims) optionalTime(name string) (int64, bool) {
	raw, present := c[name]
	if !present {
		return 0, true
	}
	return introspectionTime(raw)
}

func introspectionTime(raw json.RawMessage) (int64, bool) {
	value, err := strconv.ParseInt(string(raw), 10, 64)
	return value, err == nil && value > 0 && value <= maxIntrospectionUnixTime
}
