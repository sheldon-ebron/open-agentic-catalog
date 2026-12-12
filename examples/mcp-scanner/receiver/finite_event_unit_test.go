package main

import (
	"encoding/json"
	"strings"
	"testing"
	"testing/iotest"
)

func TestFiniteEventPreservesWireAndJoinsData(t *testing.T) {
	const event = ": heartbeat\r\n\r\nevent: message\r\nid: transport-id\r\n" +
		"data: {\"jsonrpc\":\"2.0\",\"id\":7,\r\n" +
		"data:\"result\":{\"tools\":[]}}\r\n\r\n"
	const payload = "{\"jsonrpc\":\"2.0\",\"id\":7,\n\"result\":{\"tools\":[]}}"
	const stream = event + "data: another event\n\n"

	for _, limit := range []int{len(event), len(stream)} {
		reader := iotest.OneByteReader(strings.NewReader(stream))
		wire, data, err := finiteEvent(reader, limit, json.RawMessage("7"))
		if err != nil || string(wire) != event || string(data) != payload {
			t.Fatalf("limit %d: wire = %q, data = %q, error = %v", limit, wire, data, err)
		}
	}

	// The budget includes comments, framing and the entire final CRLF.
	reader := strings.NewReader(stream)
	wire, data, err := finiteEvent(reader, len(event)-1, json.RawMessage("7"))
	if err == nil || err.Error() != "mcp_byte_limit" || wire != nil || data != nil {
		t.Fatalf("over budget: wire = %q, data = %q, error = %v", wire, data, err)
	}
	if consumed := len(stream) - reader.Len(); consumed > len(event) {
		t.Fatalf("read %d bytes, exceeded budget plus one", consumed)
	}
}

func TestFiniteEventRefusesInvalidOrIncompleteResponse(t *testing.T) {
	const valid = "data: {\"jsonrpc\":\"2.0\",\"id\":\"7\",\"result\":{}}\n\n"
	id := json.RawMessage(`"7"`)
	if _, _, err := finiteEvent(strings.NewReader(valid), len(valid), id); err != nil {
		t.Fatalf("valid string ID: %v", err)
	}
	for _, tc := range []struct {
		name, input, code string
	}{
		{"wrong ID", strings.Replace(valid, `"7"`, `"8"`, 1), "unexpected_mcp_event"},
		{"different ID type", strings.Replace(valid, `"7"`, "7", 1), "unexpected_mcp_event"},
		{"server request", strings.Replace(valid, `"result":{}`, `"method":"ping"`, 1), "unexpected_mcp_event"},
		{"duplicate ID", strings.Replace(valid, `"id":"7"`, `"id":"8","id":"7"`, 1), "invalid_mcp_event"},
		{"malformed JSON", "data: {\n\n", "invalid_mcp_event"},
		{"partial line", "data: {\"id\":", "incomplete_mcp_event"},
		{"heartbeat only", ": heartbeat\n\n", "incomplete_mcp_event"},
		{"empty stream", "", "incomplete_mcp_event"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire, data, err := finiteEvent(strings.NewReader(tc.input), len(tc.input), id)
			if err == nil || err.Error() != tc.code || wire != nil || data != nil {
				t.Fatalf("wire = %q, data = %q, error = %v, want %s and no bytes", wire, data, err, tc.code)
			}
		})
	}
}
