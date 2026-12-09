// Unit tests exercise isolated validation and controlled dependencies.
package authn

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
)

func writeOIDCTrustFile(t *testing.T, raw []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func oidcTrustCertificate(t *testing.T) *x509.Certificate {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Unix(0, 0), NotAfter: time.Unix(1<<31, 0), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, publicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return certificate
}

func TestOIDCTrustBundleRejectsInvalidFiles(t *testing.T) {
	certificate := oidcTrustCertificate(t)
	valid := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw})
	for name, raw := range map[string][]byte{
		"empty":                  nil,
		"whitespace":             []byte(" \n\t"),
		"text":                   []byte("not a certificate"),
		"private key":            pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("not a certificate")}),
		"invalid DER":            pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("invalid DER")}),
		"trailing text":          append(bytes.Clone(valid), []byte("unparsed")...),
		"malformed before valid": append([]byte("-----BEGIN CERTIFICATE-----\ninvalid\n"), valid...),
		"malformed PEM":          []byte("-----BEGIN CERTIFICATE-----\n%%%\n-----END CERTIFICATE-----"),
		"PEM headers":            pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Headers: map[string]string{"Unexpected": "header"}, Bytes: certificate.Raw}),
		"oversized":              bytes.Repeat([]byte(" "), maxOIDCTrustBundleBytes+1),
	} {
		t.Run(name, func(t *testing.T) {
			path := writeOIDCTrustFile(t, raw)
			if _, _, err := loadOIDCTrustBundle(path); err == nil || strings.Contains(err.Error(), path) {
				t.Fatalf("invalid trust bundle result = %v; must reject without exposing its path", err)
			}
		})
	}
	for _, path := range []string{t.TempDir(), filepath.Join(t.TempDir(), "missing")} {
		if _, _, err := loadOIDCTrustBundle(path); err == nil || strings.Contains(err.Error(), path) {
			t.Fatalf("non-file trust bundle result = %v", err)
		}
	}
	for name, raw := range map[string][]byte{
		"single":      valid,
		"multiple":    append(bytes.Clone(valid), valid...),
		"exact limit": append(bytes.Clone(valid), bytes.Repeat([]byte(" "), maxOIDCTrustBundleBytes-len(valid))...),
	} {
		t.Run(name, func(t *testing.T) {
			roots, digest, err := loadOIDCTrustBundle(writeOIDCTrustFile(t, raw))
			if err != nil {
				t.Fatal(err)
			}
			public, err := x509.SystemCertPool()
			if err != nil {
				t.Fatal(err)
			}
			public.AddCert(certificate)
			if !roots.Equal(public) {
				t.Fatal("private bundle did not preserve the complete public root set")
			}
			wantDigest := sha256.Sum256(raw)
			authenticator := &OIDC{trustBundleDigest: digest}
			if digest != "sha256:"+hex.EncodeToString(wantDigest[:]) || authenticator.TrustBundleDigest() != digest {
				t.Fatal("trust digest does not identify the exact loaded bytes")
			}
		})
	}
	path := writeOIDCTrustFile(t, valid)
	link := filepath.Join(t.TempDir(), "projected-ca.pem")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadOIDCTrustBundle(link); err != nil {
		t.Fatalf("projected trust file: %v", err)
	}
	t.Run("unreadable regular file", func(t *testing.T) {
		path := writeOIDCTrustFile(t, valid)
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		file, err := os.Open(path) // #nosec G304 -- writeOIDCTrustFile owns this path within t.TempDir.
		if err == nil {
			_ = file.Close()
			t.Skip("test process can open files without read permissions")
		}
		if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("unreadable file fixture: %v", err)
		}
		if roots, digest, err := loadOIDCTrustBundle(path); roots != nil || digest != "" || err == nil || err.Error() != "OIDC trust bundle could not be opened" {
			t.Fatalf("unreadable trust bundle: %v", err)
		}
	})
}

func TestOIDCPrivateTrustInitializesIsolatedTransport(t *testing.T) {
	certificate := oidcTrustCertificate(t)
	path := writeOIDCTrustFile(t, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw}))
	cfg := config.Auth{Mode: "oidc", Issuer: unitIssuer, Audience: "catalog", TenancyMode: "dedicated", DedicatedTenantID: unitTenant, ScopeClaim: new("scp"), TrustBundleFile: path}
	resolver := resolverFunc(func(context.Context, identity.Principal) (identity.Actor, error) {
		t.Fatal("OIDC startup attempted membership resolution")
		return identity.Actor{}, nil
	})
	for _, tc := range []struct {
		name string
		tls  *tls.Config
	}{
		{name: "create TLS configuration"},
		{name: "copy existing TLS configuration", tls: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: x509.NewCertPool()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalTransport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = originalTransport })
			refused := errors.New("test stopped issuer discovery before dialing")
			var requested string
			denyDial := func(context.Context, string, string) (net.Conn, error) {
				t.Error("OIDC trust setup attempted a network dial")
				return nil, refused
			}
			transport := &http.Transport{
				TLSClientConfig: tc.tls,
				DialContext:     denyDial,
				DialTLSContext:  denyDial,
				Proxy: func(r *http.Request) (*url.URL, error) {
					requested = r.Method + " " + r.URL.String()
					return nil, refused
				},
			}
			http.DefaultTransport = transport
			var originalRoots *x509.CertPool
			if tc.tls != nil {
				originalRoots = tc.tls.RootCAs.Clone()
			}
			authenticator, err := New(t.Context(), cfg, resolver)
			if authenticator != nil || !errors.Is(err, refused) || requested != "GET "+unitIssuer+"/.well-known/openid-configuration" {
				t.Fatalf("expected controlled discovery after trust initialization, got %q and %v", requested, err)
			}
			if transport.TLSClientConfig != tc.tls || tc.tls != nil &&
				(tc.tls.MinVersion != tls.VersionTLS13 || tc.tls.RootCAs == nil || !tc.tls.RootCAs.Equal(originalRoots)) {
				t.Fatal("OIDC private trust changed the default transport's TLS configuration")
			}
		})
	}
	t.Run("unsupported transport", func(t *testing.T) {
		originalTransport := http.DefaultTransport
		t.Cleanup(func() { http.DefaultTransport = originalTransport })
		http.DefaultTransport = oidcRoundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Error("unsupported default transport was used for private trust")
			return nil, errors.New("unexpected issuer request")
		})
		if authenticator, err := New(t.Context(), cfg, resolver); authenticator != nil || err == nil || err.Error() != "OIDC private trust requires an isolated HTTP transport" {
			t.Fatalf("expected private trust to refuse an unsupported transport, got %v", err)
		}
	})
}
