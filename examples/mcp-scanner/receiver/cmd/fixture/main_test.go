package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type fixtureRecorder struct {
	*fixture
	forwarded int
}

func TestFixtureReportsUnexpectedToolDispatch(t *testing.T) {
	// The campaign relies on a zero count. Exercise the refusal callback directly
	// to prove it would expose an unexpected dispatch through the private API.
	f := newFixtureRecorder()
	if result, err := f.refuseCall(t.Context(), &mcp.CallToolRequest{}); err == nil || result != nil {
		t.Fatal("fixture callback returned a tool result")
	}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/fixture/state", nil)
	r.Header.Set("Authorization", "Bearer "+f.admin)
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	var state struct {
		Invoked int `json:"invoked"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &state) != nil || state.Invoked != 1 {
		t.Fatal("fixture state did not record the refused call")
	}
}

func newFixtureRecorder() *fixtureRecorder {
	f := &fixtureRecorder{fixture: &fixture{
		methods: map[string]int{}, mode: "benign", token: "runtime-only", admin: "control-only",
		server: mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "0.1.0"}, nil),
	}}
	f.handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.forwarded++
		w.WriteHeader(http.StatusNoContent)
	})
	return f
}

func (f *fixtureRecorder) request(t *testing.T, method, path, body, token string) int {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("fixture response permits caching")
	}
	return w.Code
}

func TestMetadataAdmissionAndPrivateControls(t *testing.T) {
	f := newFixtureRecorder()
	for _, method := range []string{"initialize", "notifications/initialized", "tools/list"} {
		if f.request(t, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","method":"`+method+`"}`, "runtime-only") != http.StatusNoContent {
			t.Fatal("metadata method refused")
		}
	}
	if f.forwarded != 3 {
		t.Fatal("metadata forwarding lost")
	}
	for _, method := range []string{"tools/call", "prompts/list", "resources/read", "sampling/createMessage", "unknown"} {
		if f.request(t, http.MethodPost, "/mcp", `{"method":"`+method+`"}`, "runtime-only") != http.StatusForbidden {
			t.Fatal("forbidden method forwarded")
		}
	}
	if f.forwarded != 3 || f.invoked != 0 {
		t.Fatal("fixture invoked a tool")
	}
	if f.request(t, http.MethodPost, "/mcp", `{"method":"tools/list"}`, "catalog-token") != http.StatusUnauthorized || f.denied != 1 {
		t.Fatal("wrong credential accepted")
	}
	if f.request(t, http.MethodGet, "/fixture/state", "", "runtime-only") != http.StatusUnauthorized {
		t.Fatal("runtime key can read controls")
	}
	for _, body := range []string{`{"mode":"unknown"}`, `{"mode":"finding","extra":true}`, `{"mode":"finding"}{}`, strings.Repeat("x", 1025)} {
		if f.request(t, http.MethodPost, "/fixture/control", body, "control-only") != http.StatusBadRequest {
			t.Fatal("invalid control accepted")
		}
	}
	if f.request(t, http.MethodPost, "/fixture/control", `{"mode":"finding"}`, "control-only") != http.StatusNoContent || f.mode != "finding" {
		t.Fatal("finding control refused")
	}
	if f.request(t, http.MethodGet, "/fixture/state", "", "control-only") != http.StatusOK {
		t.Fatal("private observation refused")
	}
}

func TestFixtureOutageAndRecovery(t *testing.T) {
	f := newFixtureRecorder()
	check := func(method, path, body, token string, want int) {
		t.Helper()
		if got := f.request(t, method, path, body, token); got != want {
			t.Fatalf("%s %s: got %d, want %d", method, path, got, want)
		}
	}
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	check("GET", "/fixture/control", "", f.admin, 405)
	check("POST", "/other", list, f.token, 404)
	check("POST", "/mcp", "{", f.token, 400)
	check("POST", "/mcp", list+strings.Repeat(" ", (64<<10)+1-len(list)), f.token, 400)
	check("POST", "/fixture/control", `{"mode":"unavailable"}`, f.admin, 204)
	check("GET", "/healthz", "", "", 200)
	check("POST", "/mcp", list, f.token, 503)
	if f.forwarded != 0 || f.methods["tools/list"] != 1 {
		t.Fatal("only the valid request during the outage should be counted, and none forwarded")
	}
	check("POST", "/fixture/control", `{"mode":"benign"}`, f.admin, 204)
	check("POST", "/mcp", list+strings.Repeat(" ", (64<<10)-len(list)), f.token, 204)
	check("DELETE", "/mcp", "", f.token, 204)
	if f.forwarded != 2 || f.methods["tools/list"] != 2 || f.methods["DELETE"] != 1 || f.invoked != 0 {
		t.Fatal("expected metadata and session cleanup only after recovery")
	}
}
