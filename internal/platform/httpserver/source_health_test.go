package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
	"github.com/open-agentic-catalog/open-agentic-catalog/test/identityfixture"
)

const healthProjectionID = "00000000-0000-7000-8000-000000000033"

func TestSourceHealthRejectsMethodAndBodyBeforeLookup(t *testing.T) {
	for _, tc := range []struct {
		name, method, allow string
		role                identity.Role
		payload             string
		chunked             bool
		status              int
		code                catalog.ErrorCode
	}{
		{name: "inspector HEAD", method: http.MethodHead, role: identity.RoleSourceAdmin,
			allow: http.MethodGet, status: http.StatusMethodNotAllowed, code: catalog.CodeMethodNotAllowed},
		{name: "reader HEAD", method: http.MethodHead, role: identity.RoleReader,
			status: http.StatusForbidden, code: catalog.CodeForbidden},
		{name: "GET with content length", method: http.MethodGet, role: identity.RoleSourceAdmin,
			payload: "{}", status: http.StatusBadRequest, code: catalog.CodeInvalidArgument},
		{name: "GET with transfer encoding alone", method: http.MethodGet, role: identity.RoleSourceAdmin,
			chunked: true, status: http.StatusBadRequest, code: catalog.CodeInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := federationProjectionStore{getSource: func(context.Context, string, string) (federation.Source, error) {
				t.Fatal("rejected request reached source lookup")
				return federation.Source{}, nil
			}}
			fetch := federationSuccessFetcher{fetch: func(context.Context, fetcher.Request) (fetcher.Result, error) {
				t.Fatal("rejected request started a probe")
				return fetcher.Result{}, nil
			}}
			server := federationSuccessServer(t, store, fetch)
			ctx := identityfixture.WithActor(t.Context(), projectionActor(tc.role))
			request := httptest.NewRequestWithContext(ctx, tc.method, "/api/v1/federation/sources/"+healthProjectionID+"/health", strings.NewReader(tc.payload))
			request.SetPathValue("sourceId", healthProjectionID)
			if tc.chunked {
				request.TransferEncoding = []string{"chunked"}
				if request.ContentLength != 0 {
					t.Fatal("test must isolate the transfer-encoding guard")
				}
			}
			got := httptest.NewRecorder()
			server.handleSourceHealth(got, request)
			requireProjectionProblem(t, got, tc.status, tc.code)
			if got.Header().Get("Allow") != tc.allow || got.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("unexpected refusal headers: %v", got.Header())
			}
		})
	}
}

func TestSourceHealthHidesStoreNotFoundDetail(t *testing.T) {
	store := federationProjectionStore{getSource: func(context.Context, string, string) (federation.Source, error) {
		return federation.Source{}, catalog.E(catalog.CodeNotFound, "read federation source: object was not found")
	}}
	fetch := federationSuccessFetcher{fetch: func(context.Context, fetcher.Request) (fetcher.Result, error) {
		t.Fatal("missing source started a probe")
		return fetcher.Result{}, nil
	}}
	ctx := identityfixture.WithActor(t.Context(), projectionActor(identity.RoleSourceAdmin))
	got := recordSourceHealth(federationSuccessServer(t, store, fetch), ctx)
	var problem Problem
	if err := json.Unmarshal(got.Body.Bytes(), &problem); err != nil {
		t.Fatal(err)
	}
	if got.Code != http.StatusNotFound || problem.Code != catalog.CodeNotFound || problem.Detail != "federation source was not found" {
		t.Fatalf("unexpected source health problem: status=%d body=%s", got.Code, got.Body)
	}
}

func TestSourceHealthCapacityReleasesOnCancellationAndCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{}, 10)
		release := make(chan struct{})
		releaseAll := sync.OnceFunc(func() { close(release) })
		defer releaseAll()
		server, ctx := sourceHealthProjection(t, func(probe context.Context, _ fetcher.Request) (fetcher.Result, error) {
			started <- struct{}{}
			select {
			case <-probe.Done():
				return fetcher.Result{}, probe.Err()
			case <-release:
				return fetcher.Result{Status: 204, FetchedAt: time.Now()}, nil
			}
		})
		first, cancel := context.WithCancel(ctx)
		defer cancel()
		firstDone := make(chan *httptest.ResponseRecorder, 1)
		go func() { firstDone <- recordSourceHealth(server, first) }()
		<-started
		done := make(chan *httptest.ResponseRecorder, 8)
		for range 7 {
			go func() { done <- recordSourceHealth(server, ctx) }()
			<-started
		}
		blocked := recordSourceHealth(server, ctx)
		if blocked.Code != 503 || blocked.Header().Get("Retry-After") != "1" || len(started) != 0 {
			t.Fatalf("saturated response=%d headers=%v additional egress=%d", blocked.Code, blocked.Header(), len(started))
		}
		cancel()
		<-firstDone
		go func() { done <- recordSourceHealth(server, ctx) }()
		<-started
		releaseAll()
		for range 8 {
			if result := <-done; result.Code != http.StatusOK {
				t.Fatalf("admitted response=%d body=%s", result.Code, result.Body)
			}
		}
		if result := recordSourceHealth(server, ctx); result.Code != http.StatusOK || len(started) != 1 {
			t.Fatalf("slot remained busy after completion: status=%d calls=%d", result.Code, len(started))
		}
	})
}

func TestSourceHealthDeadlineAndTransportFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		server, ctx := sourceHealthProjection(t, func(probe context.Context, _ fetcher.Request) (fetcher.Result, error) {
			<-probe.Done()
			return fetcher.Result{}, probe.Err()
		})
		got := recordSourceHealth(server, ctx)
		if got.Code != 200 || time.Since(started) != 2*time.Second {
			t.Fatalf("unexpected probe deadline: elapsed=%v status=%d body=%s", time.Since(started), got.Code, got.Body)
		}
		var result federation.SourceHealth
		if err := json.Unmarshal(got.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.State != "failed" || result.ReasonCode != "timeout" || result.Reachable || result.HTTPStatus != 0 || result.LatencyMS != 2000 || result.SourceStatus != federation.SourceError {
			t.Fatalf("probe deadline outcome = %+v", result)
		}
		parent, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
		defer cancel()
		if got := recordSourceHealth(server, parent); got.Code != 503 {
			t.Fatalf("inbound deadline response=%d body=%s", got.Code, got.Body)
		}
	})
	server, ctx := sourceHealthProjection(t, func(context.Context, fetcher.Request) (fetcher.Result, error) {
		return fetcher.Result{}, fetcher.ErrTransport
	})
	got := recordSourceHealth(server, ctx)
	var result federation.SourceHealth
	if err := json.Unmarshal(got.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if got.Code != 200 || result.State != "failed" || result.ReasonCode != "transport_error" || result.Reachable || result.HTTPStatus != 0 {
		t.Fatalf("transport failure outcome = %+v", result)
	}
}

func sourceHealthProjection(t *testing.T, run func(context.Context, fetcher.Request) (fetcher.Result, error)) (*Server, context.Context) {
	t.Helper()
	actor := projectionActor(identity.RoleSourceAdmin)
	store := federation.NewMemoryStore()
	fetch := federationSuccessFetcher{fetch: run}
	if _, err := store.CreateSource(t.Context(), federation.Source{ID: healthProjectionID, TenantID: actor.TenantID, Endpoint: "https://peer.example/probe", Revision: 7, Status: federation.SourceError, PolicyDigest: fetch.PolicyDigest()}); err != nil {
		t.Fatal(err)
	}
	return federationSuccessServer(t, store, fetch), identityfixture.WithActor(t.Context(), actor)
}

func recordSourceHealth(server *Server, ctx context.Context) *httptest.ResponseRecorder {
	request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/federation/sources/"+healthProjectionID+"/health", nil)
	request.SetPathValue("sourceId", healthProjectionID)
	w := httptest.NewRecorder()
	server.handleSourceHealth(w, request)
	return w
}
