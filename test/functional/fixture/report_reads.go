// Private HTTPS front door for the physical-recovery receiver.
package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/examples/webhookreceiver"
)

func registerReportRecovery(mux *http.ServeMux) {
	var snapshots, losses atomic.Uint64
	// Forward only the two SDK reads. Keep the destination fixed across both
	// Catalog timelines and never log the receiver credential.
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "http", Host: "api:8080"})
		},
		Transport: &http.Transport{ResponseHeaderTimeout: 3 * time.Second, IdleConnTimeout: 10 * time.Second},
	}
	for path, counter := range map[string]*atomic.Uint64{
		"/api/v1/publication/snapshots": &snapshots, "/api/v1/webhooks/reconciliation": &losses,
	} {
		mux.HandleFunc("GET "+fixtureHostname+path, func(w http.ResponseWriter, r *http.Request) {
			counter.Add(1)
			proxy.ServeHTTP(w, r)
		})
	}
	mux.HandleFunc("GET /report-read-counts", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]uint64{"snapshots": snapshots.Load(), "losses": losses.Load()})
	})

	registerReportCallback(mux, proxy.Transport)
}

// Record only what the native receiver actually acknowledged. Its durable
// inbox intentionally ignores the body of a duplicate after validating it.
func registerReportCallback(mux *http.ServeMux, transport http.RoundTripper) {
	var mu sync.Mutex
	var accepted struct {
		Count  int    `json:"count"`
		Digest string `json:"digest"`
	}
	receiver := httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "https", Host: "publication-report:9443"})
			r.Out.Header.Del("Authorization")
			r.Out.Header.Del("Cookie")
		},
		Transport: transport,
	}
	mux.HandleFunc("POST report-callback/webhook", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, webhookreceiver.MaxBodyBytes))
		if err != nil {
			http.Error(w, "cannot read bounded webhook body", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		receiver.ServeHTTP(&peerStatusWriter{ResponseWriter: w, count: func(status int) {
			if status == http.StatusNoContent {
				mu.Lock()
				defer mu.Unlock()
				accepted.Count++
				accepted.Digest = fmt.Sprintf("sha256:%x", sha256.Sum256(body))
			}
		}}, r)
	})
	mux.HandleFunc("GET /report-accepted", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		observation := accepted
		mu.Unlock()
		writeJSON(w, http.StatusOK, observation)
	})
}
