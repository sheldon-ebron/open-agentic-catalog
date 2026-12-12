package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

const listRequest = `{"jsonrpc":"2.0","id":7,"method":"tools/list"}`
const emptyListReply = `{"jsonrpc":"2.0","id":7,"result":{"tools":[]}}`

type mcpTransportFunc func(*http.Request) (*http.Response, error)

func (f mcpTransportFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newTestBoundary(t *testing.T) *mcpBoundary {
	t.Helper()
	m := testMapping
	m.TokenFile = writePrivate(t, "runtime", []byte("runtime-key\n"))
	return &mcpBoundary{mapping: m, catalogTokenFile: writePrivate(t, "catalog", []byte("catalog-key"))}
}

// Leave the input unbounded so the receiver itself must stop after the
// single extra byte it may read to detect an oversized message.
func checkedMCPReader(t *testing.T, data string, limit int) *strings.Reader {
	t.Helper()
	r := strings.NewReader(data)
	t.Cleanup(func() {
		if read := len(data) - r.Len(); read > limit+1 {
			t.Errorf("read %d bytes, exceeded %d-byte limit plus one", read, limit)
		}
	})
	return r
}

func boundaryRequest(t *testing.T, method, body string) *http.Request {
	t.Helper()
	var input io.Reader
	if body != "" {
		input = checkedMCPReader(t, body, 64<<10)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, testMapping.Endpoint, input)
	if err != nil {
		t.Fatal(err)
	}
	if req.Body != nil {
		original := &trackedMCPBody{Reader: req.Body}
		req.Body = original
		t.Cleanup(func() {
			if original.closes != 1 {
				t.Errorf("original request body closed %d times, want exactly once", original.closes)
			}
		})
	}
	req.Header.Set("Authorization", "Bearer catalog-key")
	req.Header.Set("Cookie", "session=private")
	req.Header.Set("Mcp-Session-Id", "owned-session")
	return req
}

func TestMCPBoundaryRefusesBeforeTransport(t *testing.T) {
	sameValue := writePrivate(t, "other", []byte("runtime-key"))
	for _, tc := range []struct {
		name, body, code string
		change           func(*mcpBoundary, *http.Request)
	}{
		{"other host", listRequest, "mcp_request_refused", func(_ *mcpBoundary, req *http.Request) {
			req.URL.Host = "other.example.test:9445"
			req.Host = req.URL.Host
		}},
		{"other scheme", listRequest, "mcp_request_refused", func(_ *mcpBoundary, req *http.Request) { req.URL.Scheme = "http" }},
		{"other path", listRequest, "mcp_request_refused", func(_ *mcpBoundary, req *http.Request) { req.URL.Path += "/other" }},
		{"wrong verb", listRequest, "mcp_request_refused", func(_ *mcpBoundary, req *http.Request) { req.Method = http.MethodPut }},
		{"wrong verb without body", "", "mcp_request_refused", func(_ *mcpBoundary, req *http.Request) { req.Method = http.MethodGet }},
		{"missing POST body", "", "mcp_request_refused", nil},
		{"interrupted POST after valid JSON", listRequest, "mcp_request_refused", func(_ *mcpBoundary, req *http.Request) {
			// A parseable prefix must not hide a failed read or transfer body ownership.
			req.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(req.Body, iotest.ErrReader(io.ErrUnexpectedEOF)), req.Body}
		}},
		{"duplicate method", `{"jsonrpc":"2.0","id":7,"method":"tools/list","method":"tools/list"}`, "mcp_request_refused", nil},
		{"non-string method", `{"jsonrpc":"2.0","id":7,"method":3}`, "mcp_request_refused", nil},
		{"oversized request", listRequest + strings.Repeat(" ", 65538-len(listRequest)), "mcp_request_refused", nil},
		{"tool invocation", `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"sum"}}`, "mcp_method_refused", nil},
		{"missing MCP credential", listRequest, "mcp_credential_unavailable", func(b *mcpBoundary, _ *http.Request) { b.mapping.TokenFile += ".missing" }},
		{"missing Catalog credential", listRequest, "mcp_credential_refused", func(b *mcpBoundary, _ *http.Request) { b.catalogTokenFile += ".missing" }},
		{"DELETE missing MCP credential", "cleanup", "mcp_credential_unavailable", func(b *mcpBoundary, req *http.Request) {
			req.Method = http.MethodDelete
			b.mapping.TokenFile += ".missing"
		}},
		{"DELETE missing Catalog credential", "cleanup", "mcp_credential_refused", func(b *mcpBoundary, req *http.Request) {
			req.Method = http.MethodDelete
			b.catalogTokenFile += ".missing"
		}},
		{"same value in separate files", listRequest, "mcp_credential_refused", func(b *mcpBoundary, _ *http.Request) {
			b.catalogTokenFile = sameValue
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBoundary(t)
			b.next = mcpTransportFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("refused request reached the transport")
				return nil, errors.New("unexpected call")
			})
			req := boundaryRequest(t, http.MethodPost, tc.body)
			if tc.change != nil {
				tc.change(b, req)
			}
			resp, err := b.RoundTrip(req)
			if resp != nil {
				_ = resp.Body.Close()
				t.Fatal("unexpected response")
			}
			if err == nil || err.Error() != tc.code {
				t.Fatalf("want %s, got %v", tc.code, err)
			}
		})
	}
}

type mcpReply struct {
	status                int
	media, encoding, wire string
	err, readErr          error
}

type trackedMCPBody struct {
	io.Reader
	closes int
}

func (b *trackedMCPBody) Close() error {
	b.closes++
	return nil
}

// exchangeMCP checks the two sides of the SDK transport boundary in memory.
func exchangeMCP(t *testing.T, b *mcpBoundary, method, body string, reply mcpReply) (string, error) {
	t.Helper()
	req := boundaryRequest(t, method, body)
	limit := 1<<20 - b.bytes
	if method == http.MethodDelete {
		limit = 4096
	}
	source := &trackedMCPBody{Reader: checkedMCPReader(t, reply.wire, limit)}
	if reply.readErr != nil {
		source.Reader = io.MultiReader(source.Reader, iotest.ErrReader(reply.readErr))
	}
	calls := 0
	b.next = mcpTransportFunc(func(out *http.Request) (*http.Response, error) {
		calls++
		if out.Body != nil {
			raw, err := io.ReadAll(out.Body)
			_ = out.Body.Close()
			if err != nil || string(raw) != body {
				t.Fatal("request body changed in transit")
			}
		} else if body != "" {
			t.Fatal("request body missing")
		}
		if out.ContentLength != int64(len(body)) || out.URL.String() != testMapping.Endpoint || out.Method != method {
			t.Fatal("request changed in transit")
		}
		if !slices.Equal(out.Header.Values("Authorization"), []string{"Bearer runtime-key"}) || len(out.Header.Values("Cookie")) != 0 || out.Header.Get("Mcp-Session-Id") != "owned-session" {
			t.Fatal("MCP request must use only its own credential and preserve its session")
		}
		if reply.err != nil {
			return nil, reply.err
		}
		headers := make(http.Header)
		headers.Set("Content-Type", reply.media)
		if reply.encoding != "" {
			headers.Set("Content-Encoding", reply.encoding)
		}
		return &http.Response{StatusCode: reply.status, Header: headers, Body: source, ContentLength: -1}, nil
	})
	resp, err := b.RoundTrip(req)
	if calls != 1 || reply.err == nil && source.closes != 1 {
		t.Fatalf("transport calls %d, response body closes %d", calls, source.closes)
	}
	if req.Header.Get("Authorization") != "Bearer catalog-key" || req.Header.Get("Cookie") != "session=private" {
		t.Fatal("caller headers modified")
	}
	if resp == nil {
		if err == nil {
			t.Fatal("no response or error")
		}
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, readErr := io.ReadAll(resp.Body)
	if err != nil || readErr != nil || resp.StatusCode != reply.status || len(raw) > 0 && resp.ContentLength != int64(len(raw)) {
		t.Fatalf("unexpected SDK response status %d, length %d, errors %v, %v", resp.StatusCode, resp.ContentLength, err, readErr)
	}
	return string(raw), nil
}

func TestMCPBoundaryKeepsExactPagesAndWireBytes(t *testing.T) {
	b := newTestBoundary(t)
	const tool = `{"name":"sum", "inputSchema":{"type":"object"},"extra":9007199254740993}`
	cursor := strings.Repeat("x", 4096)
	first := `{"jsonrpc":"2.0","id":7,"result":{"tools":[` + tool + `],"nextCursor":"` + cursor + `"}}`
	padded := listRequest + strings.Repeat(" ", 65536-len(listRequest))
	raw, err := exchangeMCP(t, b, http.MethodPost, padded, mcpReply{status: http.StatusOK, media: "application/json; charset=utf-8", wire: first})
	if err != nil || raw != first || b.bytes != len(first) {
		t.Fatalf("first page changed or refused: %v", err)
	}

	next := `{"jsonrpc":"2.0","id":"next","method":"tools/list","params":{"cursor":"` + cursor + `"}}`
	event := "data: " + `{"jsonrpc":"2.0","id":"next","result":{"tools":[]}}` + "\n\n"
	raw, err = exchangeMCP(t, b, http.MethodPost, next, mcpReply{status: http.StatusOK, media: "text/event-stream", wire: event})
	if err != nil || raw != event || b.bytes != len(first)+len(event) {
		t.Fatalf("SSE changed or refused: %v", err)
	}
	if !slices.Equal(b.cursors, []string{cursor, ""}) || len(b.pages) != 2 || len(b.pages[0]) != 1 || string(b.pages[0][0]) != tool || len(b.pages[1]) != 0 {
		t.Fatal("tool evidence or pagination changed")
	}
}

func TestMCPBoundaryRefusesInvalidReplies(t *testing.T) {
	const jsonType = "application/json"
	for _, tc := range []struct {
		name, media, encoding, wire, code string
	}{
		{"encoded", jsonType, "gzip", emptyListReply, "mcp_encoding_refused"},
		{"missing media type", "", "", emptyListReply, "mcp_response_refused"},
		{"unexpected media type", "text/plain", "", emptyListReply, "mcp_media_type_refused"},
		{"incomplete SSE", "text/event-stream", "", "data: " + emptyListReply, "invalid_mcp_response"},
		{"duplicate result key", jsonType, "", `{"jsonrpc":"2.0","id":7,"result":{"tools":[],"tools":[]}}`, "invalid_mcp_response"},
		{"wrong version", jsonType, "", `{"jsonrpc":"1.0","id":7,"result":{"tools":[]}}`, "mcp_rpc_failed"},
		{"different id type", jsonType, "", `{"jsonrpc":"2.0","id":"7","result":{"tools":[]}}`, "mcp_rpc_failed"},
		{"RPC error alongside result", jsonType, "", `{"jsonrpc":"2.0","id":7,"result":{"tools":[]},"error":{"code":-32603,"message":"private"}}`, "mcp_rpc_failed"},
		{"missing result", jsonType, "", `{"jsonrpc":"2.0","id":7}`, "mcp_rpc_failed"},
		{"null result", jsonType, "", `{"jsonrpc":"2.0","id":7,"result":null}`, "invalid_mcp_page"},
		{"null tools", jsonType, "", `{"jsonrpc":"2.0","id":7,"result":{"tools":null}}`, "invalid_mcp_page"},
		{"null cursor", jsonType, "", `{"jsonrpc":"2.0","id":7,"result":{"tools":[],"nextCursor":null}}`, "invalid_mcp_cursor"},
		{"numeric cursor", jsonType, "", `{"jsonrpc":"2.0","id":7,"result":{"tools":[],"nextCursor":1}}`, "invalid_mcp_cursor"},
		{"empty cursor", jsonType, "", `{"jsonrpc":"2.0","id":7,"result":{"tools":[],"nextCursor":""}}`, "invalid_mcp_page"},
		{"long cursor", jsonType, "", `{"jsonrpc":"2.0","id":7,"result":{"tools":[],"nextCursor":"` + strings.Repeat("x", 4097) + `"}}`, "invalid_mcp_page"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBoundary(t)
			_, err := exchangeMCP(t, b, http.MethodPost, listRequest, mcpReply{status: http.StatusOK, media: tc.media, encoding: tc.encoding, wire: tc.wire})
			if err == nil || err.Error() != tc.code || len(b.pages) != 0 || len(b.cursors) != 0 {
				t.Fatalf("want %s without retaining a page or cursor, got %v (%d pages, %d cursors)", tc.code, err, len(b.pages), len(b.cursors))
			}
		})
	}
}

func TestMCPBoundaryInterruptedEventDoesNotAdvanceCollection(t *testing.T) {
	b := newTestBoundary(t)
	const first = `{"jsonrpc":"2.0","id":7,"result":{"tools":[],"nextCursor":"next"}}`
	if _, err := exchangeMCP(t, b, http.MethodPost, listRequest, mcpReply{status: http.StatusOK, media: "application/json", wire: first}); err != nil {
		t.Fatal(err)
	}
	wire, err := exchangeMCP(t, b, http.MethodPost, listRequest, mcpReply{
		status: http.StatusOK, media: "text/event-stream", wire: "data: " + emptyListReply + "\n", readErr: io.ErrUnexpectedEOF,
	})
	if err == nil || err.Error() != "invalid_mcp_response" || wire != "" {
		t.Fatalf("interrupted event returned %q, error %v", wire, err)
	}
	if b.bytes != len(first) || len(b.pages) != 1 || !slices.Equal(b.cursors, []string{"next"}) {
		t.Fatalf("interrupted event changed collection: bytes %d, pages %d, cursors %v", b.bytes, len(b.pages), b.cursors)
	}
}

func TestMCPBoundaryFailureClassification(t *testing.T) {
	certErr := &tls.CertificateVerificationError{Err: errors.New("private certificate details")}
	for _, tc := range []struct {
		name      string
		reply     mcpReply
		code      string
		transient bool
	}{
		{"certificate", mcpReply{err: fmt.Errorf("wrapped: %w", certErr)}, "mcp_tls_failed", false},
		{"transport", mcpReply{err: errors.New("private endpoint details")}, "mcp_transport_failed", true},
		{"redirect", mcpReply{status: http.StatusTemporaryRedirect}, "mcp_http_failed", false},
		{"method refused on POST", mcpReply{status: http.StatusMethodNotAllowed}, "mcp_http_failed", false},
		{"rate limit", mcpReply{status: http.StatusTooManyRequests}, "mcp_http_failed", true},
		{"server error", mcpReply{status: http.StatusInternalServerError}, "mcp_http_failed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBoundary(t)
			_, err := exchangeMCP(t, b, http.MethodPost, listRequest, tc.reply)
			if err == nil || err.Error() != tc.code || len(b.pages) != 0 || len(b.cursors) != 0 {
				t.Fatalf("expected %s without a page or cursor, got %v", tc.code, err)
			}
			// The SDK wraps transport failures before the collector classifies them.
			classified := collectionFailure(fmt.Errorf("SDK: %w", err), "mcp_tools_read_failed")
			var cause *failure
			if !errors.As(classified, &cause) || cause.code != tc.code || cause.transient != tc.transient {
				t.Fatalf("unexpected failure after SDK wrapping: %#v", classified)
			}
		})
	}
}

func TestCollectionFailureFallback(t *testing.T) {
	for _, tc := range []struct {
		err       error
		transient bool
	}{{context.Canceled, true}, {context.DeadlineExceeded, true}, {errors.New("private SDK detail"), false}} {
		got := collectionFailure(fmt.Errorf("SDK: %w", tc.err), "mcp_setup_failed")
		var cause *failure
		if !errors.As(got, &cause) || cause.code != "mcp_setup_failed" || cause.transient != tc.transient {
			t.Fatalf("unexpected collection failure for %v: %#v", tc.err, got)
		}
	}
}

func TestMCPBoundarySetupAndCleanupBudget(t *testing.T) {
	b := newTestBoundary(t)
	const initRequest = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"client","version":"1"}}}`
	const initReply = `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25","capabilities":{},"serverInfo":{"name":"server","version":"1"}}}`
	raw, err := exchangeMCP(t, b, http.MethodPost, initRequest, mcpReply{status: http.StatusOK, media: "application/json", wire: initReply})
	if err != nil || raw != initReply || b.bytes != len(initReply) || len(b.pages) != 0 || len(b.cursors) != 0 {
		t.Fatalf("initialization should consume bytes without adding a tools page: %v", err)
	}

	const initialized = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
	const cancelled = `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}`
	for _, tc := range []struct {
		name, method, request     string
		status, length, remaining int
		code                      string
	}{
		{"initialized", http.MethodPost, initialized, http.StatusAccepted, 0, 4096, ""},
		{"cancelled", http.MethodPost, cancelled, http.StatusAccepted, 0, 4096, ""},
		{"termination unsupported", http.MethodDelete, "", http.StatusMethodNotAllowed, 4096, 4096, ""},
		{"delegated cleanup body", http.MethodDelete, "cleanup", http.StatusNoContent, 0, 4096, ""},
		{"oversized cleanup", http.MethodDelete, "", http.StatusOK, 4098, 8192, "mcp_cleanup_failed"},
		{"cleanup exceeds total", http.MethodDelete, "", http.StatusOK, 4096, 4095, "mcp_byte_limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBoundary(t)
			b.bytes = 1<<20 - tc.remaining
			raw, err := exchangeMCP(t, b, tc.method, tc.request, mcpReply{status: tc.status, wire: strings.Repeat("x", tc.length)})
			if raw != "" || len(b.pages) != 0 || len(b.cursors) != 0 {
				t.Fatal("notification or cleanup retained data")
			}
			if tc.code != "" {
				if err == nil || err.Error() != tc.code {
					t.Fatalf("want %s, got %v", tc.code, err)
				}
			} else if err != nil || b.bytes != 1<<20-tc.remaining+tc.length {
				t.Fatalf("unexpected cleanup budget %d, error %v", b.bytes, err)
			}
		})
	}
}

func TestMCPBoundaryRemainingResponseBudget(t *testing.T) {
	for _, tc := range []struct {
		name      string
		remaining int
		code      string
	}{
		{"exact", len(emptyListReply), ""},
		{"one over", len(emptyListReply) - 1, "invalid_mcp_response"},
		{"unread excess", len(emptyListReply) - 2, "invalid_mcp_response"},
		{"exhausted", 0, "mcp_byte_limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBoundary(t)
			b.bytes = 1<<20 - tc.remaining
			raw, err := exchangeMCP(t, b, http.MethodPost, listRequest, mcpReply{status: http.StatusOK, media: "application/json", wire: emptyListReply})
			if tc.code == "" {
				if err != nil || raw != emptyListReply || b.bytes != 1<<20 || len(b.pages) != 1 || !slices.Equal(b.cursors, []string{""}) {
					t.Fatalf("exactly fitting reply was lost: %v", err)
				}
			} else if err == nil || err.Error() != tc.code || len(b.pages) != 0 || len(b.cursors) != 0 {
				t.Fatalf("want %s without retaining a page or cursor, got %v", tc.code, err)
			}
		})
	}
}
