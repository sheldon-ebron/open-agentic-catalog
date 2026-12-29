package httpserver

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

const (
	registryListPath    = "/v0.1/servers"
	registryDetailPath  = "/v0.1/servers/{serverName}/versions/{version}"
	registryMaxRawQuery = 16 << 10
	registryMaxCursor   = 4096
)

// The signed continuation has its own purpose and exact host/tenant binding.
// Activation time prevents reuse after rolling back to the same snapshot ID.
type registryCursor struct {
	Snapshot  string    `json:"id"`
	Activated time.Time `json:"at"`
	Search    string    `json:"search"`
	Version   string    `json:"version"`
	Limit     int       `json:"limit"`
	After     string    `json:"after"`
}

func (s *Server) registryCursorMAC(binding DiscoveryHost, raw []byte) []byte {
	mac := hmac.New(sha256.New, s.cursorKey)
	mac.Write([]byte("mcp-registry-v0.1\x00anonymous\x00" + binding.TenantID + "\x00" + binding.Host + "\x00"))
	mac.Write(raw)
	return mac.Sum(nil)
}

func (s *Server) encodeRegistryCursor(binding DiscoveryHost, cursor registryCursor) (string, error) {
	raw, err := json.Marshal(cursor)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(s.registryCursorMAC(binding, raw)), nil
}

func (s *Server) decodeRegistryCursor(binding DiscoveryHost, token string) (registryCursor, bool) {
	var cursor registryCursor
	if len(token) > registryMaxCursor {
		return cursor, false
	}
	encoding := base64.RawURLEncoding.Strict()
	body, tag, ok := strings.Cut(token, ".")
	if !ok {
		return cursor, false
	}
	raw, err := encoding.DecodeString(body)
	if err != nil || encoding.EncodeToString(raw) != body {
		return cursor, false
	}
	signature, err := encoding.DecodeString(tag)
	if err != nil || encoding.EncodeToString(signature) != tag || !hmac.Equal(signature, s.registryCursorMAC(binding, raw)) {
		return cursor, false
	}
	if json.Unmarshal(raw, &cursor) != nil || !identity.ValidTenantID(cursor.Snapshot) || cursor.Activated.IsZero() || !publication.ValidRegistryName(cursor.After) || cursor.Limit < 1 || cursor.Limit > publication.RegistryMaxPageSize {
		return registryCursor{}, false
	}
	return cursor, true
}

func (s *Server) registryListInput(binding DiscoveryHost, raw string) (publication.RegistryRead, bool) {
	input := publication.RegistryRead{Limit: publication.RegistryMaxPageSize}
	if len(raw) > registryMaxRawQuery {
		return input, false
	}
	query, err := url.ParseQuery(raw)
	if err != nil {
		return input, false
	}
	for key, values := range query {
		if len(values) != 1 || values[0] == "" {
			return input, false
		}
		value := values[0]
		switch key {
		case "search":
			if len(value) > 200 {
				return input, false
			}
			for _, b := range []byte(value) {
				if b < 0x20 || b > 0x7e {
					return input, false
				}
			}
			input.Search = strings.ToLower(value)
		case "version":
			if !publication.ValidRegistryVersion(value) {
				return input, false
			}
			if value != "latest" {
				input.Version = value
			}
		case "limit":
			limit, err := strconv.Atoi(value)
			if err != nil || limit < 1 || limit > 100 || strconv.Itoa(limit) != value {
				return input, false
			}
			input.Limit = min(limit, publication.RegistryMaxPageSize)
		case "cursor":
		default:
			return input, false
		}
	}
	if token := query.Get("cursor"); token != "" {
		prior, ok := s.decodeRegistryCursor(binding, token)
		if !ok || query.Has("search") && input.Search != prior.Search || query.Has("version") && input.Version != prior.Version || query.Has("limit") && input.Limit != prior.Limit {
			return input, false
		}
		input.Search, input.Version, input.Limit = prior.Search, prior.Version, prior.Limit
		input.SnapshotID, input.ActivatedAt, input.After = prior.Snapshot, prior.Activated, prior.After
	}
	return input, true
}

func writeRegistryError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	body, err := json.Marshal(map[string]string{"error": message})
	if err != nil {
		status, body = http.StatusServiceUnavailable, []byte(`{"error":"Registry unavailable"}`)
	}
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}

func registryPreflightAllowed(r *http.Request) bool {
	if method := r.Header.Get("Access-Control-Request-Method"); method != "" && method != "GET" && method != "OPTIONS" {
		return false
	}
	for _, line := range r.Header.Values("Access-Control-Request-Headers") {
		for _, header := range strings.Split(line, ",") {
			name := strings.TrimSpace(header)
			if !strings.EqualFold(name, "Authorization") && !strings.EqualFold(name, "Content-Type") {
				return false
			}
		}
	}
	return true
}

func (s *Server) handleRegistryRead(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	binding, err := s.discoveryBinding(r)
	if err != nil || binding.Mode != DiscoveryAnonymous || binding.Registry == nil {
		writeRegistryError(w, http.StatusNotFound, "Server not found")
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
	name, version := r.PathValue("serverName"), r.PathValue("version")
	detail := r.Pattern == registryDetailPath
	if detail && (!publication.ValidRegistryName(name) || !publication.ValidRegistryVersion(version) || r.URL.RawQuery != "" || r.URL.ForceQuery) {
		writeRegistryError(w, http.StatusBadRequest, "Invalid registry request")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodOptions {
		w.Header().Set("Allow", "GET, OPTIONS")
		writeRegistryError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	input := publication.RegistryRead{Limit: 1, Name: name, Version: version}
	if input.Version == "latest" {
		input.Version = ""
	}
	if !detail {
		var ok bool
		input, ok = s.registryListInput(binding, r.URL.RawQuery)
		if !ok {
			writeRegistryError(w, http.StatusBadRequest, "Invalid registry request")
			return
		}
	}
	if r.Method == http.MethodOptions {
		if !registryPreflightAllowed(r) {
			writeRegistryError(w, http.StatusBadRequest, "Invalid registry request")
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	page, err := binding.Registry.ReadRegistry(r.Context(), input)
	if err != nil {
		switch code := catalog.ErrorCodeOf(err); {
		case code == catalog.CodeInvalidArgument:
			writeRegistryError(w, http.StatusBadRequest, "Invalid registry request")
		case code == catalog.CodeNotFound:
			writeRegistryError(w, http.StatusNotFound, "Server not found")
		case code == catalog.CodeConflict:
			writeRegistryError(w, http.StatusConflict, "Registry publication changed")
		default:
			writeRegistryError(w, http.StatusServiceUnavailable, "Registry unavailable")
		}
		return
	}
	var body bytes.Buffer
	if detail {
		if len(page.Members) != 1 {
			writeRegistryError(w, http.StatusNotFound, "Server not found")
			return
		}
		appendRegistryDefinition(&body, page.Members[0].Definition)
	} else {
		metadata := struct {
			Count int    `json:"count"`
			Next  string `json:"nextCursor,omitempty"`
		}{Count: len(page.Members)}
		if page.More {
			metadata.Next, err = s.encodeRegistryCursor(binding, registryCursor{page.SnapshotID, page.ActivatedAt, input.Search, input.Version, input.Limit, page.Members[len(page.Members)-1].Name})
			if err != nil {
				writeRegistryError(w, http.StatusServiceUnavailable, "Registry unavailable")
				return
			}
		}
		encoded, err := json.Marshal(metadata)
		if err != nil {
			writeRegistryError(w, http.StatusServiceUnavailable, "Registry unavailable")
			return
		}
		body.WriteString(`{"servers":[`)
		for i, member := range page.Members {
			if i != 0 {
				body.WriteByte(',')
			}
			appendRegistryDefinition(&body, member.Definition)
		}
		body.WriteString(`],"metadata":`)
		body.Write(encoded)
		body.WriteByte('}')
	}
	if body.Len() > publication.RegistryPageByteLimit {
		writeRegistryError(w, http.StatusServiceUnavailable, "Registry unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body.Bytes())
}

func appendRegistryDefinition(body *bytes.Buffer, definition []byte) {
	body.WriteString(`{"server":`)
	body.Write(definition)
	body.WriteString(`,"_meta":{}}`)
}
