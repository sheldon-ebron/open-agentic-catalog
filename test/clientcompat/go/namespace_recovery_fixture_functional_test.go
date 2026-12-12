//go:build functional

package clientcompat_test

import (
	"bytes"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
)

// The installed Python and TypeScript consumers each get an isolated Catalog.
// Count every request, including a retry that uses a different command key.
func namespaceRecoveryOrigin(t *testing.T, key string) string {
	t.Helper()
	api := newFixture(t).server.Config.Handler
	order := []string{http.MethodPost, http.MethodPatch, http.MethodGet, http.MethodPatch, http.MethodGet}
	target := "/api/v1/namespaces"
	var mu sync.Mutex
	var calls int
	var initialETag, committedETag string
	var command, committed []byte
	server := newUnstartedFetchServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls > len(order) || r.Method != order[calls-1] || r.RequestURI != target {
			t.Errorf("unexpected namespace recovery request at step %d", calls)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Method == http.MethodPatch {
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, responseLimit))
			if err != nil || len(body) == 0 ||
				!slices.Equal(r.Header.Values("Idempotency-Key"), []string{key}) ||
				!slices.Equal(r.Header.Values("If-Match"), []string{initialETag}) {
				t.Error("namespace PATCH lost its command binding")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if calls == 2 {
				command = body
			} else if !bytes.Equal(command, body) {
				t.Error("namespace PATCH replay changed the request bytes")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}

		reply := httptest.NewRecorder()
		api.ServeHTTP(reply, r)
		headers := reply.Result().Header
		etag := headers.Get("ETag")
		replayed := headers.Get("Idempotency-Replayed")
		switch {
		case r.Method == http.MethodPost:
			target, initialETag = headers.Get("Location"), etag
			if reply.Code != http.StatusCreated || target == "" || etag == "" || replayed != "" {
				t.Error("namespace recovery creation control failed")
			}
		case calls == 2:
			if reply.Code != http.StatusOK || reply.Body.Len() == 0 || etag == "" || etag == initialETag || replayed != "" {
				t.Errorf("expected a fresh committed namespace PATCH, got HTTP %d", reply.Code)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			committed, committedETag = reply.Body.Bytes(), etag
			// The handler finished. Lose its reply before sending any headers.
			panic(http.ErrAbortHandler)
		case r.Method == http.MethodPatch:
			if reply.Code != http.StatusOK || replayed != "true" || etag != committedETag || !bytes.Equal(reply.Body.Bytes(), committed) {
				t.Error("namespace replay differs from the original committed response")
			}
		default:
			if reply.Code != http.StatusOK || etag != committedETag || replayed != "" {
				t.Errorf("namespace readback did not retain the committed revision at step %d", calls)
			}
		}
		maps.Copy(w.Header(), headers)
		w.WriteHeader(reply.Code)
		_, _ = w.Write(reply.Body.Bytes())
	}))
	server.Start()
	t.Cleanup(func() {
		server.Close()
		if calls != len(order) || committed == nil {
			t.Errorf("incomplete namespace recovery sequence: %d requests, want %d", calls, len(order))
		}
	})
	return server.URL
}
