//go:build functional

// Real HTTPS forwarding checks the credential-free request on the wire.
package web

import (
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func publicDiscoveryTLSConfig(t *testing.T, api *httptest.Server) Config {
	t.Helper()
	c := fixtureConfig(t, api.URL)
	c.PublicDiscoveryEnabled = true
	c.APICAFile = filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(c.APICAFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	return c
}

// TestPublicDiscoveryHTTPS proves private CA trust, authority and redirect refusal with real peers.
func TestPublicDiscoveryHTTPS(t *testing.T) {
	t.Parallel()
	var calls, redirects atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { redirects.Add(1); w.WriteHeader(http.StatusOK) }))
	defer target.Close()
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("X-Forwarded-Host") != "" {
			t.Error("private authority reached public API")
		}
		if r.URL.Path != "/.well-known/ard.json" && r.URL.Path != "/ard/v1/agents" {
			t.Error("unexpected public path")
		}
		if r.URL.Path == "/ard/v1/agents" {
			http.Redirect(w, r, target.URL, http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"entries":[]}`))
	}))
	defer api.Close()
	c := publicDiscoveryTLSConfig(t, api)
	s := newFixture(t, c)
	if w := uiRequest(s, "GET", "/_discovery/manifest", ""); w.Code != 200 {
		t.Fatalf("trusted public read=%d %s", w.Code, w.Body.String())
	}
	if w := uiRequest(s, "GET", "/_discovery/agents", ""); w.Code != 502 || !strings.Contains(w.Body.String(), "catalog_redirect_refused") {
		t.Fatal("redirect was not refused")
	}
	if calls.Load() != 2 || redirects.Load() != 0 {
		t.Fatal("unexpected destination contacted")
	}
	c.APICAFile = ""
	untrusted := newFixture(t, c)
	before := calls.Load()
	if w := uiRequest(untrusted, "GET", "/_discovery/manifest", ""); w.Code != 502 || calls.Load() != before {
		t.Fatal("untrusted TLS admitted or reached handler")
	}
}

// TestPublicDiscoveryHTTPSInterruptedSearch rejects a short HTTP body even when its JSON is complete.
func TestPublicDiscoveryHTTPSInterruptedSearch(t *testing.T) {
	t.Parallel()
	const input = `{"text":" orchid 漢 ","pageSize":5,"pageToken":"opaque+/="}`
	const response = `{"results":[],"pageToken":"upstream-continuation"}`
	want := map[string]any{
		"query": map[string]any{"text": " orchid 漢 "}, "federation": "none",
		"pageSize": float64(5), "pageToken": "opaque+/=",
	}
	var calls atomic.Int32
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt := calls.Add(1)
		if r.Method != http.MethodPost || r.RequestURI != "/ard/v1/search" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("unexpected public Search request")
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("browser credentials reached anonymous Search")
		}
		raw, err := io.ReadAll(r.Body)
		var got map[string]any
		if err != nil || json.Unmarshal(raw, &got) != nil || !reflect.DeepEqual(got, want) {
			t.Error("Search changed the query, federation policy or continuation")
		}
		length := len(response)
		if attempt == 2 {
			length++ // Only the framing changes. The peer closes one byte short.
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(length))
		w.Header().Set("Set-Cookie", "upstream=private")
		w.Header().Set("ETag", `"snapshot"`)
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
		}
		if _, err := io.WriteString(w, response); err != nil {
			t.Error(err)
		}
	}))
	defer api.Close()
	c := publicDiscoveryTLSConfig(t, api)
	s := newFixture(t, c)
	cookie := directHostSession(t, s)
	for attempt := int32(1); attempt <= 3; attempt++ {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, c.Origin+"/_discovery/search", strings.NewReader(input))
		r.Header.Set("Origin", c.Origin)
		r.Header.Set("X-Catalog-Request", "1")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer private-sentinel")
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if got := calls.Load(); got != attempt {
			t.Fatalf("attempt %d: got %d upstream calls", attempt, got)
		}
		if len(w.Header().Values("Set-Cookie")) != 0 || w.Header().Get("Cache-Control") != "no-store" || len(s.admission) != 0 {
			t.Fatalf("attempt %d changed the session or cache policy, or retained admission", attempt)
		}
		if attempt == 2 {
			// The fixed transport buffers the body and rejects the short read before JSON validation.
			assertUIProblem(t, w, http.StatusBadGateway, "catalog_unavailable")
			if w.Header().Get("ETag") != "" {
				t.Fatal("interrupted Search exposed the upstream validator")
			}
		} else if w.Code != http.StatusOK || w.Body.String() != response || w.Header().Get("ETag") != `"snapshot"` {
			t.Fatalf("attempt %d: complete Search response changed (status %d)", attempt, w.Code)
		}
	}
}
