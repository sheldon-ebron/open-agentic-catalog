package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRecoveryCallbackRecordsOnlyBodiesAcknowledgedByReceiver(t *testing.T) {
	const payload = "{ \"id\": \"event\" }\n"
	status := http.StatusNoContent
	forwarded := 0
	mux := http.NewServeMux()
	registerReportCallback(mux, peerRoundTrip(func(r *http.Request) (*http.Response, error) {
		forwarded++
		got, err := io.ReadAll(r.Body)
		if err != nil || r.URL.String() != "https://publication-report:9443/webhook" ||
			r.Header.Get("X-Catalog-Signature") != "fixture-signature" || r.Header.Get("Authorization") != "" {
			t.Fatal("unexpected receiver request", err)
		}
		if status == http.StatusNoContent && string(got) != payload {
			t.Fatalf("forwarded body = %q", got)
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: http.NoBody}, nil
	}))
	post := func(host, body string, want int) {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhook", strings.NewReader(body))
		r.Host = host
		r.Header.Set("X-Catalog-Signature", "fixture-signature")
		r.Header.Set("Authorization", "Bearer unrelated-fixture-token")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("callback status %d, want %d", w.Code, want)
		}
	}
	post("report-callback:8443", payload, http.StatusNoContent)
	status = http.StatusUnauthorized
	post("report-callback:8443", "refused", http.StatusUnauthorized)
	post("federation-fixture:8443", "wrong host", http.StatusNotFound)

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/report-accepted", nil))
	var got struct {
		Count  int    `json:"count"`
		Digest string `json:"digest"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if forwarded != 2 || got.Count != 1 || got.Digest != fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(payload))) {
		t.Fatalf("forwarded %d, last acceptance %+v", forwarded, got)
	}
}
