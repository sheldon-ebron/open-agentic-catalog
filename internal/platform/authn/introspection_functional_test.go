//go:build functional

package authn

import (
	"context"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
)

func introspectionTLSRoots(t *testing.T, server *httptest.Server) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "issuer.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestIntrospectionRealHTTPSFailuresAreSafe(t *testing.T) {
	var redirected, calls atomic.Int32
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirected.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(other.Close)
	valid := mustJSON(t, introspectionTestClaims())
	issuer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, password, ok := r.BasicAuth()
		if !ok || password != "fixture%3Aclient%2Bproof%21" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/valid":
			_, _ = w.Write(valid)
		case "/redirect":
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		case "/too-large":
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error("could not start a streamed response with no length hint")
				return
			}
			_, _ = w.Write([]byte(strings.Repeat("a", maxIntrospectionResponseBytes+1)))
		case "/oversized-headers":
			w.Header().Set("X-Fixture-Large", strings.Repeat("a", 16<<10))
			_, _ = w.Write(valid)
		case "/non-json":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write(valid)
		case "/malformed":
			_, _ = w.Write([]byte(`{"active":true,"active":false}`))
		case "/outage":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(issuer.Close)
	roots := introspectionTLSRoots(t, issuer)
	for _, tc := range []struct {
		name, path  string
		untrusted   bool
		wrongSecret bool
		admitted    bool
	}{
		{name: "valid", path: "/valid", admitted: true},
		{name: "redirect", path: "/redirect"},
		{name: "wrong media", path: "/non-json"},
		{name: "streamed limit", path: "/too-large"},
		{name: "header limit", path: "/oversized-headers"},
		{name: "ambiguous response", path: "/malformed"},
		{name: "issuer outage", path: "/outage"},
		{name: "wrong secret", path: "/valid", wrongSecret: true},
		{name: "untrusted TLS", path: "/valid", untrusted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := introspectionTestAuth(t, issuer.URL+tc.path)
			if !tc.untrusted {
				cfg.TrustBundleFile = roots
			}
			if tc.wrongSecret {
				if err := os.WriteFile(cfg.Introspection.ClientSecretFile, []byte("owned-wrong-credential"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			resolutions := 0
			before := calls.Load()
			verifier, err := newIntrospection(cfg, resolverFunc(func(_ context.Context, principal identity.Principal) (identity.Actor, error) {
				resolutions++
				return identity.Actor{Subject: principal.Subject, TenantID: principal.TenantID}, nil
			}), testPrincipalVerifier().now)
			if err != nil || calls.Load() != before {
				t.Fatalf("startup status: %v", err)
			}
			t.Cleanup(verifier.client.CloseIdleConnections)
			if tc.untrusted == (verifier.TrustBundleDigest() != "") {
				t.Fatal("trust diagnostics do not identify installed private roots")
			}
			actor, err := verifier.Authenticate(t.Context(), "opaque-bearer-fixture")
			if tc.admitted {
				if err != nil || actor.Subject != "opaque-caller" || resolutions != 1 {
					t.Fatalf("valid HTTPS introspection: %#v %v", actor, err)
				}
			} else if identity.ErrorCodeOf(err) != identity.CodeDependency || resolutions != 0 || err.Error() != "OAuth token introspection is temporarily unavailable" {
				t.Fatalf("HTTPS verifier failure was not classified safely: %v", err)
			}
			if redirected.Load() != 0 || !tc.untrusted && calls.Load() != before+1 || tc.untrusted && calls.Load() != before {
				t.Fatal("introspection did not make exactly one attempt at the bound endpoint")
			}
		})
	}
}

func TestIntrospectionInFlightLimitAndCancellation(t *testing.T) {
	arrived := make(chan struct{}, maxIntrospectionConcurrent+1)
	release := make(chan struct{})
	defer close(release)
	issuer := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		arrived <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(issuer.Close)
	cfg := introspectionTestAuth(t, issuer.URL)
	cfg.TrustBundleFile = introspectionTLSRoots(t, issuer)
	verifier, err := newIntrospection(cfg, resolverFunc(func(context.Context, identity.Principal) (identity.Actor, error) {
		t.Error("an incomplete exchange resolved membership")
		return identity.Actor{}, nil
	}), testPrincipalVerifier().now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(verifier.client.CloseIdleConnections)
	// Give slot saturation its own synchronization budget. The second phase
	// uses the real production timeout and verifies slot recovery.
	verifier.client.Timeout = 10 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, maxIntrospectionConcurrent)
	for range maxIntrospectionConcurrent {
		go func() {
			_, err := verifier.Authenticate(ctx, "owned-opaque")
			result <- err
		}()
	}
	ready := time.NewTimer(5 * time.Second)
	defer ready.Stop()
	for range maxIntrospectionConcurrent {
		select {
		case <-arrived:
		case <-ready.C:
			t.Fatal("the in-flight requests did not reach the TLS fixture")
		}
	}
	if _, err := verifier.Authenticate(t.Context(), "excess-request"); identity.ErrorCodeOf(err) != identity.CodeDependency || len(arrived) != 0 {
		t.Fatal("saturated verifier admitted an extra outbound request")
	}
	cancel()
	for range maxIntrospectionConcurrent {
		select {
		case err := <-result:
			if identity.ErrorCodeOf(err) != identity.CodeDependency {
				t.Fatalf("failed to classify cancellation: %v", err)
			}
		case <-ready.C:
			t.Fatal("caller cancellation did not release in-flight requests")
		}
	}
	verifier.client.Timeout = introspectionTimeout
	caller, stopCaller := context.WithTimeout(t.Context(), time.Second)
	defer stopCaller()
	started := time.Now()
	if _, err := verifier.Authenticate(caller, "owned-opaque"); identity.ErrorCodeOf(err) != identity.CodeDependency ||
		caller.Err() != context.DeadlineExceeded || time.Since(started) >= introspectionTimeout {
		t.Fatal("shorter caller deadline did not bound the exchange")
	}
	select {
	case <-arrived:
	default:
		t.Fatal("the caller deadline test did not reach the TLS issuer")
	}
	started = time.Now()
	if _, err := verifier.Authenticate(t.Context(), "owned-opaque"); identity.ErrorCodeOf(err) != identity.CodeDependency || len(arrived) != 1 || time.Since(started) < introspectionTimeout {
		t.Fatal("issuer deadline did not bound a fresh exchange after cancellation")
	}
}
