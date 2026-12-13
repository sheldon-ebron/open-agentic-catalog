package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

const largeFixtureEntries = 12800
const largeFixtureBarrier = 8

// largeRegistryFixture serves an independently counted inventory and records
// which pages the real worker requested. The barrier survives worker restart.
type largeRegistryFixture struct {
	mu           sync.Mutex
	mode         string
	requests     []int
	dataRequests int
}

func registerLargeRegistry(mux *http.ServeMux) {
	registry := &largeRegistryFixture{mode: "baseline"}
	// Count every peer request, including capability probes and rejected calls.
	// The more specific control routes below only manage and observe the fixture.
	data := http.NewServeMux()
	mux.HandleFunc("/large-registry/", func(w http.ResponseWriter, req *http.Request) {
		registry.mu.Lock()
		registry.dataRequests++
		registry.mu.Unlock()
		data.ServeHTTP(w, req)
	})
	data.HandleFunc("GET /large-registry/manifest.json", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"entries": []map[string]any{{
			"identifier":  "urn:air:functional.example:registry:large",
			"displayName": "Functional large Registry", "type": "application/ai-registry+json",
			"url":                   fixtureOrigin + "/large-registry/",
			"representativeQueries": []string{"Find the large Registry", "Browse the Registry inventory"},
		}}})
	})
	data.HandleFunc("POST /large-registry/search", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"results": []any{}})
	})
	data.HandleFunc("GET /large-registry/agents", registry.list)
	data.HandleFunc("GET /large-registry/unexpected", func(w http.ResponseWriter, _ *http.Request) {
		registry.mu.Lock()
		defer registry.mu.Unlock()
		if len(registry.requests) < 256 {
			registry.requests = append(registry.requests, -1)
		}
		http.Error(w, "unexpected secondary request", http.StatusBadRequest)
	})
	mux.HandleFunc("GET /large-registry/control", func(w http.ResponseWriter, _ *http.Request) {
		registry.mu.Lock()
		defer registry.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"requests": registry.requests, "dataRequests": registry.dataRequests})
	})
	mux.HandleFunc("POST /large-registry/control", func(w http.ResponseWriter, req *http.Request) {
		var input struct {
			Mode string `json:"mode"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, req.Body, 256)).Decode(&input) != nil {
			http.Error(w, "invalid fixture mode", http.StatusBadRequest)
			return
		}
		switch input.Mode {
		case "hold", "revise", "release", "overflow", "duplicate", "expired", "inconsistent",
			"repeat-token", "malformed", "throttle", "retry-beyond-run", "redirect", "context-required", "oversize":
		default:
			http.Error(w, "invalid fixture mode", http.StatusBadRequest)
			return
		}
		registry.mu.Lock()
		defer registry.mu.Unlock()
		registry.mode = input.Mode
		if input.Mode != "release" {
			registry.requests = nil
		}
		writeJSON(w, http.StatusOK, map[string]string{"mode": input.Mode})
	})
}

func largeRegistryEntry(index int) map[string]any {
	segment, name := fmt.Sprintf("large-inventory-%05d", index), fmt.Sprintf("Large Inventory %05d", index)
	if index < 0 {
		segment, name = "large-inventory-baseline", "Previous Inventory Sentinel"
	}
	entry := agentEntry(segment, name)
	delete(entry, "@context") // this profile uses only vendored contexts
	return entry
}

func (r *largeRegistryFixture) list(w http.ResponseWriter, req *http.Request) {
	query := req.URL.Query()
	for name, values := range query {
		if name != "pageSize" && name != "pageToken" || len(values) != 1 {
			http.Error(w, "unsupported List parameter", http.StatusBadRequest)
			return
		}
	}
	if query.Get("pageSize") == "1" && query.Get("pageToken") == "" {
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{largeRegistryEntry(-1)}, "total": 1})
		return
	}
	page := 0
	if token := query.Get("pageToken"); token != "" {
		next, err := strconv.Atoi(strings.TrimPrefix(token, "fixture-page-"))
		if err != nil || next <= 0 || next >= largeFixtureEntries/100 || token != fmt.Sprintf("fixture-page-%d", next) {
			http.Error(w, "unknown fixture continuation", http.StatusBadRequest)
			return
		}
		page = next
	}
	if query.Get("pageSize") != "100" {
		http.Error(w, "invalid fixture page size", http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	mode := r.mode
	if len(r.requests) < 256 {
		r.requests = append(r.requests, page)
	}
	r.mu.Unlock()
	switch mode {
	case "baseline":
		excluded := agentEntry("large-inventory-excluded", "Scope exclusion sentinel")
		delete(excluded, "@context")
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{largeRegistryEntry(-1), excluded}, "total": 2})
		return
	case "redirect":
		http.Redirect(w, req, "/large-registry/unexpected", http.StatusTemporaryRedirect)
		return
	case "context-required":
		entry := largeRegistryEntry(0)
		entry["@context"] = fixtureOrigin + "/large-registry/unexpected"
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{entry}, "total": 1})
		return
	case "oversize":
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{}, "total": 0, "padding": strings.Repeat("x", 512<<10)})
		return
	}
	if (mode == "hold" || mode == "revise") && page >= largeFixtureBarrier {
		retryAfter := "5"
		if mode == "revise" {
			retryAfter = "15"
		}
		w.Header().Set("Retry-After", retryAfter)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"reason": "owned restart barrier"})
		return
	}
	if mode == "expired" && page > 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"reason": "owned expired continuation"})
		return
	}
	if mode == "malformed" && page > 0 {
		writeJSON(w, http.StatusOK, map[string]any{"items": nil})
		return
	}
	if mode == "throttle" || mode == "retry-beyond-run" {
		retryAfter := "2"
		if mode == "retry-beyond-run" {
			retryAfter = "3600"
		}
		w.Header().Set("Retry-After", retryAfter)
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"reason": "owned Registry throttle"})
		return
	}
	items := make([]map[string]any, 0, 100)
	offset := page * 100
	if mode == "duplicate" && page == 1 {
		offset = 0
	}
	for index := offset; index < offset+100; index++ {
		items = append(items, largeRegistryEntry(index))
	}
	total := largeFixtureEntries
	if mode == "overflow" {
		total = largeFixtureEntries + 1
	}
	if mode == "inconsistent" && page > 0 {
		total = largeFixtureEntries - 1
	}
	response := map[string]any{"items": items, "total": total}
	if (page+1)*100 < total {
		next := page + 1
		if mode == "repeat-token" && page == 1 {
			next = page
		}
		response["pageToken"] = fmt.Sprintf("fixture-page-%d", next)
	}
	writeJSON(w, http.StatusOK, response)
}
