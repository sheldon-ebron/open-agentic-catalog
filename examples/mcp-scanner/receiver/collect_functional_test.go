//go:build functional

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestNativeMCPMetadataOnlyCollection(t *testing.T) {
	for _, jsonResponse := range []bool{true, false} {
		t.Run(map[bool]string{true: "JSON", false: "SSE"}[jsonResponse], func(t *testing.T) {
			var invoked atomic.Int32
			server := mcp.NewServer(&mcp.Implementation{Name: "owned-tools", Version: "1.0"}, nil)
			server.AddTool(&mcp.Tool{Name: "sum", Description: "Add two integers.", InputSchema: map[string]any{"type": "object", "properties": map[string]any{}}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				invoked.Add(1)
				return &mcp.CallToolResult{}, nil
			})
			handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{JSONResponse: jsonResponse})
			var mu sync.Mutex
			methods := map[string]int{}
			deletes := 0
			peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer mcp-secret" {
					t.Error("wrong runtime credential")
					http.Error(w, "denied", http.StatusUnauthorized)
					return
				}
				if r.Method == http.MethodPost {
					body, _ := io.ReadAll(r.Body)
					r.Body = io.NopCloser(bytes.NewReader(body))
					var request struct {
						Method string `json:"method"`
					}
					_ = json.Unmarshal(body, &request)
					mu.Lock()
					methods[request.Method]++
					mu.Unlock()
				}
				if r.Method == http.MethodDelete {
					mu.Lock()
					deletes++
					mu.Unlock()
				}
				handler.ServeHTTP(w, r)
			}))
			defer peer.Close()
			ca := writePrivate(t, "mcp-ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: peer.Certificate().Raw}))
			mapping := testMapping
			mapping.Endpoint = peer.URL + "/mcp"
			mapping.CAFile = ca
			mapping.TokenFile = writePrivate(t, "mcp-token", []byte("mcp-secret"))
			catalogToken := writePrivate(t, "catalog-token", []byte("catalog-secret"))
			collector := &mcpCollector{catalogTokenFile: catalogToken, now: func() time.Time { return fixed }}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			result, err := collector.Collect(ctx, mapping)
			if err != nil {
				t.Fatal(err)
			}
			if !result.Complete || result.Pages != 1 || result.Digest != sha(result.Document) {
				t.Fatal("incomplete capture")
			}
			var capture struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			}
			if json.Unmarshal(result.Document, &capture) != nil || len(capture.Tools) != 1 || capture.Tools[0].Name != "sum" {
				t.Fatal("native tool omitted")
			}
			mu.Lock()
			defer mu.Unlock()
			if invoked.Load() != 0 || methods["initialize"] != 1 || methods["notifications/initialized"] != 1 || methods["tools/list"] != 1 || len(methods) != 3 || deletes != 1 {
				t.Fatalf("unexpected protocol operations: %v, deletes=%d", methods, deletes)
			}
		})
	}
}

func TestMCPWireValidationAndPaging(t *testing.T) {
	for _, mode := range []string{"two-pages", "sse-paging", "repeat", "too-many-pages", "duplicate-tool", "duplicate-json", "null-cursor", "bad-tool", "too-many-tools", "large", "redirect", "wrong-credential", "same-credential", "wrong-trust", "no-session-termination", "large-cleanup"} {
		t.Run(mode, func(t *testing.T) {
			var pages, forbidden, sessions, deletes atomic.Int32
			var interrupt atomic.Bool
			sse := mode == "sse-paging"
			sessionID := func() string { return "owned-session-" + strconv.Itoa(int(sessions.Load())) }
			redirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				forbidden.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer redirect.Close()
			peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer runtime-key" {
					http.Error(w, "denied", http.StatusUnauthorized)
					return
				}
				if mode == "redirect" {
					http.Redirect(w, r, redirect.URL, http.StatusTemporaryRedirect)
					return
				}
				if r.Method == http.MethodDelete {
					if sse {
						deletes.Add(1)
						if r.Header.Get("Mcp-Session-Id") != sessionID() {
							t.Error("terminated the wrong SSE session")
						}
					}
					if mode == "no-session-termination" {
						w.WriteHeader(http.StatusMethodNotAllowed)
						return
					}
					if mode == "large-cleanup" {
						_, _ = io.WriteString(w, strings.Repeat("x", 4097))
						return
					}
					w.WriteHeader(http.StatusNoContent)
					return
				}
				var req struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
					Params struct {
						Cursor string `json:"cursor"`
					} `json:"params"`
				}
				body, _ := io.ReadAll(r.Body)
				if json.Unmarshal(body, &req) != nil {
					t.Error("bad SDK request")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if req.Method == "notifications/initialized" {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				var result any
				switch req.Method {
				case "initialize":
					sessions.Add(1)
					w.Header().Set("Mcp-Session-Id", sessionID())
					result = map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "owned", "version": "1"}}
				case "tools/list":
					if sse && r.Header.Get("Mcp-Session-Id") != sessionID() {
						t.Error("tools/list used the wrong SSE session")
					}
					p := int(pages.Add(1))
					name := "tool_" + strconv.Itoa(p)
					if mode == "duplicate-tool" {
						name = "duplicate"
					}
					tool := map[string]any{"name": name, "inputSchema": map[string]any{"type": "object"}, "unknownEvidence": map[string]any{"exactNumber": json.Number("9007199254740993")}}
					if mode == "bad-tool" {
						tool["name"] = "bad name"
					}
					page := map[string]any{"tools": []any{tool}}
					result = page
					if mode == "null-cursor" {
						page["nextCursor"] = nil
					}
					if (mode == "two-pages" || sse || mode == "duplicate-tool") && p == 1 || mode == "repeat" {
						page["nextCursor"] = "second"
					}
					if sse && (p == 1 && req.Params.Cursor != "" || p == 2 && req.Params.Cursor != "second") {
						t.Error("unexpected SSE pagination cursor")
					}
					if mode == "too-many-pages" {
						page["nextCursor"] = "next-" + name
					}
					if mode == "large" {
						tool["description"] = strings.Repeat("x", captureLimit)
					}
					if mode == "too-many-tools" {
						many := []any{}
						for i := 0; i < 129; i++ {
							many = append(many, map[string]any{"name": "tool_" + strconv.Itoa(i), "inputSchema": map[string]any{"type": "object"}})
						}
						page["tools"] = many
					}
				default:
					forbidden.Add(1)
					http.Error(w, "refused", http.StatusBadRequest)
					return
				}
				out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
				if sse && req.Method == "tools/list" {
					writeSSEPage(t, w, out, req.Params.Cursor == "", interrupt.Load())
					return
				}
				if mode == "duplicate-json" && req.Method == "tools/list" {
					out = bytes.Replace(out, []byte(`"tools":`), []byte(`"tools":[],"tools":`), 1)
				}
				_, _ = w.Write(out)
			}))
			defer peer.Close()
			mapping := testMapping
			mapping.Endpoint = peer.URL + "/mcp"
			mapping.TokenFile = writePrivate(t, "runtime-token", []byte("runtime-key"))
			mapping.CAFile = writePrivate(t, "ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: peer.Certificate().Raw}))
			apiToken := writePrivate(t, "api-token", []byte("catalog-key"))
			if mode == "wrong-credential" {
				mapping.TokenFile = writePrivate(t, "wrong-token", []byte("incorrect"))
			}
			if mode == "same-credential" {
				mapping.TokenFile = apiToken
			}
			if mode == "wrong-trust" {
				mapping.CAFile = ""
			}
			col := &mcpCollector{catalogTokenFile: apiToken, now: func() time.Time { return fixed }}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if sse {
				for _, step := range []string{"clean-eof", "short-body", "recovery"} {
					t.Run(step, func(t *testing.T) {
						before := sessions.Load()
						pages.Store(0)
						deletes.Store(0)
						interrupt.Store(step == "short-body")
						out, err := col.Collect(ctx, mapping)
						if ctx.Err() != nil || sessions.Load() != before+1 || deletes.Load() != 1 || forbidden.Load() != 0 {
							t.Fatalf("SSE session: context=%v starts=%d deletes=%d forbidden=%d", ctx.Err(), sessions.Load()-before, deletes.Load(), forbidden.Load())
						}
						if step == "short-body" {
							var cause *failure
							if !errors.As(err, &cause) || cause.code != "mcp_tools_read_failed" || cause.transient {
								t.Fatalf("expected a non-transient tools/list read failure, got %v", err)
							}
							if pages.Load() != 1 || out.Complete || out.Pages != 0 || len(out.Document) != 0 || out.Digest != "" {
								t.Fatalf("interrupted SSE advanced collection: requests=%d captured=%d complete=%t", pages.Load(), out.Pages, out.Complete)
							}
							return
						}
						checkTwoPageCapture(t, out, err, pages.Load())
					})
				}
				return
			}
			out, err := col.Collect(ctx, mapping)
			switch mode {
			case "no-session-termination":
				if err != nil || !out.Complete || out.Pages != 1 {
					t.Fatalf("optional session termination refused: %v", err)
				}
			case "two-pages":
				checkTwoPageCapture(t, out, err, pages.Load())
			case "repeat", "too-many-pages":
				if err != nil || out.Complete || out.Reason == "" || !bytes.Contains(out.Document, []byte("nextCursor")) {
					t.Fatalf("partial traversal not retained: %v", err)
				}
			default:
				if err == nil {
					t.Fatal("invalid runtime response accepted")
				}
			}
			if forbidden.Load() != 0 {
				t.Fatal("forbidden destination or method contacted")
			}
		})
	}
}

func checkTwoPageCapture(t *testing.T, out capture, err error, requests int32) {
	t.Helper()
	if err != nil || requests != 2 || !out.Complete || out.Pages != 2 || out.Reason != "" {
		t.Fatalf("paged collection: error=%v requests=%d captured=%d complete=%t", err, requests, out.Pages, out.Complete)
	}
	var document struct {
		Tools []struct {
			Name     string `json:"name"`
			Evidence struct {
				ExactNumber json.RawMessage `json:"exactNumber"`
			} `json:"unknownEvidence"`
		} `json:"tools"`
		NextCursor json.RawMessage `json:"nextCursor"`
	}
	if json.Unmarshal(out.Document, &document) != nil || len(document.Tools) != 2 || document.NextCursor != nil {
		t.Fatal("expected exactly two captured tools and no continuation")
	}
	sum := sha256.Sum256(out.Document)
	if out.Digest != hex.EncodeToString(sum[:]) {
		t.Fatal("capture digest does not match the collected document")
	}
	for i, name := range []string{"tool_1", "tool_2"} {
		tool := document.Tools[i]
		if tool.Name != name || string(tool.Evidence.ExactNumber) != "9007199254740993" {
			t.Fatalf("page %d lost tool identity or exact numeric metadata", i+1)
		}
	}
}

func writeSSEPage(t *testing.T, w http.ResponseWriter, reply []byte, first, interrupt bool) {
	t.Helper()
	// Page one ends with the data line. Only a clean EOF can replace the blank separator.
	event := "data: " + string(reply) + "\n"
	if !first {
		event += "\n"
	}
	length := len(event)
	if first && interrupt {
		length++
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Content-Length", strconv.Itoa(length))
	if err := http.NewResponseController(w).Flush(); err != nil {
		t.Error(err)
		return
	}
	if _, err := io.WriteString(w, event); err != nil {
		t.Error(err)
	}
}
