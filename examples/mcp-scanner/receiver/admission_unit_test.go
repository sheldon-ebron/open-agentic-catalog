package main

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func signedWebhook(t *testing.T, raw []byte) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhook", bytes.NewReader(raw))
	r.Header = signature(raw, 1, secret)
	return r
}

func requireReleaseReceipt(t *testing.T, s *memoryStore) {
	t.Helper()
	want := Event{ID: eventID, Source: eventSource + tenant, Action: "listing.release.published", TargetID: release, TransitionDigest: "sha256:" + strings.Repeat("9", 64)}
	if len(s.accepted) != 1 || s.accepted[want.Source+want.ID] != want {
		t.Fatal("expected exactly one receipt with the signed release context")
	}
}

func TestWebhookSignatureWindowAndRotation(t *testing.T) {
	raw := eventBytes("listing.release.published")
	// Sign the exact timestamp sent on the wire, even for refused requests.
	at := func(skew time.Duration) http.Header { return signatureAt(raw, 1, secret, fixed.Add(skew)) }
	noncanonical := signatureForTimestamp(raw, 1, secret, "0"+strconv.FormatInt(fixed.Unix(), 10))
	overlap := signature(raw, 2, strings.Replace(secret, "a", "b", 1))
	overlap.Set("X-Catalog-Previous-Signature", at(0).Get("X-Catalog-Signature"))
	expired := signature(raw, 3, strings.Replace(secret, "a", "c", 1))
	expired.Set("X-Catalog-Previous-Signature", overlap.Get("X-Catalog-Signature"))
	for _, tc := range []struct {
		name   string
		header http.Header
		want   int
	}{
		{"oldest allowed", at(-300 * time.Second), http.StatusNoContent},
		{"stale", at(-301 * time.Second), http.StatusUnauthorized},
		{"latest allowed", at(30 * time.Second), http.StatusNoContent},
		{"future", at(31 * time.Second), http.StatusUnauthorized},
		{"leading zero", noncanonical, http.StatusUnauthorized},
		{"previous key matches", overlap, http.StatusNoContent},
		{"neither key matches", expired, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, s, _, _, _ := fixtureApplication()
			a.signerFile = writePrivate(t, "signer.json", fixtureJSON(signer{Secret: secret, Version: 1}))
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhook", bytes.NewReader(raw))
			r.Header = tc.header
			w := httptest.NewRecorder()
			a.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("got HTTP %d, want %d", w.Code, tc.want)
			}
			if tc.want == http.StatusNoContent {
				requireReleaseReceipt(t, s)
			} else if len(s.accepted) != 0 {
				t.Fatal("refused signature left a receipt")
			}
		})
	}
}

func TestWebhookAdmissionLimitsAndRecovery(t *testing.T) {
	a, s, catalog, collector, scanner := fixtureApplication()
	a.signerFile = writePrivate(t, "signer.json", fixtureJSON(signer{Secret: secret, Version: 1}))
	raw := eventBytes("listing.release.published")
	check := func(r *http.Request, want int) {
		t.Helper()
		occupied := len(a.slots)
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s returned %d, want %d with no-store", r.Method, r.URL.Path, w.Code, want)
		}
		if want == http.StatusMethodNotAllowed && w.Header().Get("Allow") != http.MethodPost {
			t.Fatal("webhook did not advertise POST")
		}
		if len(a.slots) != occupied || want != http.StatusNoContent && len(s.accepted) != 0 {
			t.Fatal("admission leaked capacity or stored a refused request")
		}
	}

	a.slots <- struct{}{}
	check(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil), http.StatusOK)
	blocked := signedWebhook(t, raw)
	body := bytes.NewReader(raw)
	blocked.Body = io.NopCloser(body)
	check(blocked, http.StatusServiceUnavailable)
	if body.Len() != len(raw) {
		t.Fatal("busy receiver consumed a request body")
	}
	<-a.slots

	check(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/webhook", nil), http.StatusMethodNotAllowed)
	check(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/unknown", nil), http.StatusNotFound)
	media := signedWebhook(t, raw)
	media.Header.Set("Content-Type", "application/json")
	check(media, http.StatusUnsupportedMediaType)
	ambiguous := signedWebhook(t, raw)
	ambiguous.Header.Add("X-Catalog-Signature", ambiguous.Header.Get("X-Catalog-Signature"))
	check(ambiguous, http.StatusUnauthorized)
	repeated := signedWebhook(t, raw)
	repeated.Header.Add("X-Catalog-Timestamp", repeated.Header.Get("X-Catalog-Timestamp"))
	check(repeated, http.StatusUnauthorized)
	tampered := signedWebhook(t, append([]byte(" "), raw...))
	tampered.Header = signature(raw, 1, secret)
	check(tampered, http.StatusUnauthorized)

	// A transport error still invalidates an otherwise complete signed event.
	interrupted := signedWebhook(t, raw)
	interrupted.Body = io.NopCloser(io.MultiReader(interrupted.Body, iotest.ErrReader(io.ErrUnexpectedEOF)))
	interrupted.ContentLength = -1
	check(interrupted, http.StatusBadRequest)

	const limit = 256 << 10
	atLimit := append(bytes.Repeat([]byte(" "), limit-len(raw)), raw...)
	check(signedWebhook(t, append(atLimit, ' ')), http.StatusRequestEntityTooLarge)
	// The valid signed prefix must not be accepted if a stream keeps going.
	overflow := signedWebhook(t, atLimit)
	tail := strings.NewReader(strings.Repeat(" ", 1024))
	tailBytes := tail.Len()
	overflow.Body = io.NopCloser(io.MultiReader(overflow.Body, tail))
	overflow.ContentLength = -1
	check(overflow, http.StatusRequestEntityTooLarge)
	if n := tailBytes - tail.Len(); n != 1 {
		t.Fatalf("read %d bytes past the webhook limit, want one to detect overflow", n)
	}
	check(signedWebhook(t, atLimit), http.StatusNoContent)
	requireReleaseReceipt(t, s)
	if catalog.calls != 0 || collector.calls != 0 || scanner.identities != 0 || scanner.scans != 0 {
		t.Fatal("admission performed assessment work")
	}
}

func TestWebhookRefusesInvalidSignerFiles(t *testing.T) {
	a, s, _, _, _ := fixtureApplication()
	raw := eventBytes("webhook.test")
	for name, contents := range map[string]string{
		"duplicate key": `{"secret":"` + secret + `","version":2,"version":1}`,
		"unknown key":   `{"secret":"` + secret + `","version":1,"extra":false}`,
		"zero version":  `{"secret":"` + secret + `","version":0}`,
		"bad alphabet":  `{"secret":"` + secret[:len(secret)-1] + `!","version":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			a.signerFile = writePrivate(t, "signer.json", []byte(contents))
			w := httptest.NewRecorder()
			a.ServeHTTP(w, signedWebhook(t, raw))
			if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "whsec_") || len(s.accepted) != 0 || len(a.slots) != 0 {
				t.Fatal("invalid signer must fail closed without disclosing key material or accepting work")
			}
		})
	}
	a.signerFile = writePrivate(t, "signer.json", fixtureJSON(signer{Secret: secret, Version: 1}))
	w := httptest.NewRecorder()
	a.ServeHTTP(w, signedWebhook(t, raw))
	if w.Code != http.StatusNoContent || len(s.accepted) != 1 {
		t.Fatal("valid signer did not restore admission")
	}
}

func TestWebhookEventFields(t *testing.T) {
	var envelope map[string]any
	if err := json.Unmarshal(eventBytes("webhook.test"), &envelope); err != nil {
		t.Fatal(err)
	}
	data := map[string]any{"action": "webhook.test", "targetType": "webhook_endpoint", "targetId": release}
	envelope["data"] = data
	want := Event{ID: eventID, Source: eventSource + tenant, Action: "webhook.test", TargetID: release}
	if got, err := parseEvent(fixtureJSON(envelope), tenant); err != nil || got != want {
		t.Fatal("endpoint test without a digest should preserve the notification context")
	}
	if got, err := parseEvent(eventBytes("listing.release.revoked"), tenant); err == nil || got != (Event{}) {
		t.Fatal("receiver admitted a revoked release event")
	}
	for name, change := range map[string]func(root, data map[string]any){
		"extra envelope property": func(root, _ map[string]any) { root["extra"] = true },
		"non-string version":      func(root, _ map[string]any) { root["specversion"] = 1 },
		"invalid time":            func(root, _ map[string]any) { root["time"] = "yesterday" },
		"null data":               func(root, _ map[string]any) { root["data"] = nil },
		"extra data property":     func(_, data map[string]any) { data["endpoint"] = "untrusted" },
		"missing action":          func(_, data map[string]any) { delete(data, "action") },
		"missing target kind":     func(_, data map[string]any) { delete(data, "targetType") },
		"wrong target kind":       func(_, data map[string]any) { data["targetType"] = "listing_release" },
		"invalid digest":          func(_, data map[string]any) { data["digest"] = "sha256:abc" },
	} {
		t.Run(name, func(t *testing.T) {
			root, payload := maps.Clone(envelope), maps.Clone(data)
			root["data"] = payload
			change(root, payload)
			if got, err := parseEvent(fixtureJSON(root), tenant); err == nil || got != (Event{}) {
				t.Fatal("invalid event returned notification context")
			}
		})
	}
}

func TestWebhookJSONBoundaries(t *testing.T) {
	nested := func(depth int) []byte {
		return []byte(strings.Repeat("[", depth) + "0" + strings.Repeat("]", depth))
	}
	if err := uniqueJSON(nested(64)); err != nil {
		t.Fatalf("valid nesting refused: %v", err)
	}
	for _, invalid := range [][]byte{nested(65), []byte(`"\u12`), []byte(`"\ud800\u0041"`), []byte(`{"data":[1}`)} {
		if uniqueJSON(invalid) == nil {
			t.Fatalf("invalid JSON admitted: %s", invalid)
		}
	}
}
