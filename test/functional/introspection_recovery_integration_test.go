//go:build integration

package functional_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
)

func (p opaqueProcess) verifyCommandVerification(ctx context.Context, provider *opaqueIssuer, token, canonical, key string, create func(int) settingsExchange) catalog.Resource {
	p.t.Helper()
	before := p.readCommandCounts(ctx, canonical, key)
	if before.resources != 0 || before.receipts != 0 {
		p.t.Fatal("verification fixture already had a resource or command receipt")
	}
	p.cancelReadVerification(ctx, provider, token)
	p.verifyTimedOutCommand(provider, token, create)
	if p.readCommandCounts(ctx, canonical, key) != before {
		p.t.Fatal("verification timeout changed command, audit, or outbox state")
	}

	malformed := func(hiddenID string) {
		p.t.Helper()
		const private = "synthetic-private-provider-response"
		restore := provider.faultResponse(token, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"active":true,"active":false,"providerDetail":"`+private+`"}`)
		})
		defer restore()
		requests := provider.requests.Load()
		failed := create(http.StatusServiceUnavailable)
		p.requireFailure(failed, "DEPENDENCY_UNAVAILABLE", "", false)
		if provider.requests.Load() != requests+1 || failed.headers.Get("Idempotency-Replayed") != "" ||
			bytes.Contains(failed.body, []byte(private)) || bytes.Contains(failed.body, []byte(token)) ||
			hiddenID != "" && bytes.Contains(failed.body, []byte(hiddenID)) {
			p.t.Fatal("provider failure retried verification or disclosed private command or issuer state")
		}
	}
	malformed("")
	if p.readCommandCounts(ctx, canonical, key) != before {
		p.t.Fatal("malformed verification reserved or executed an unadmitted command")
	}

	var created catalog.Resource
	decodeProcessJSON(p.t, create(http.StatusCreated).body, &created)
	if created.ID == "" {
		p.t.Fatal("the same command could not succeed after verifier recovery")
	}
	after := p.readCommandCounts(ctx, canonical, key)
	if after != (opaqueCommandCounts{resources: 1, receipts: 1, audit: before.audit + 1, events: before.events + 1}) {
		p.t.Fatal("the recovered command did not leave exactly one mutation and receipt")
	}
	malformed(created.ID)
	replay := create(http.StatusCreated)
	if replay.headers.Get("Idempotency-Replayed") != "true" || !bytes.Contains(replay.body, []byte(created.ID)) ||
		p.readCommandCounts(ctx, canonical, key) != after {
		p.t.Fatal("issuer recovery did not restore the original receipt without another mutation")
	}
	p.t.Log("issuer cancellation, timeout, malformed response, and exactly-once command recovery qualified")
	return created
}

func (p opaqueProcess) verifyCurrentTokenScopes(ctx context.Context, provider *opaqueIssuer, token, namespacePath, resourceID string, replay func(int) settingsExchange) {
	p.t.Helper()
	const manifest = "/.well-known/ard.json"
	initial := p.exchange(ctx, http.MethodGet, manifest, token, "", "", opaquePrivateHost, http.StatusOK)
	tag := initial.headers.Get("ETag")
	if tag == "" {
		p.t.Fatal("the protected manifest has no conditional validator")
	}
	conditional := map[string]string{"If-None-Match": tag}
	p.exchange(ctx, http.MethodGet, manifest, token, "", "", opaquePrivateHost, http.StatusNotModified, conditional)

	originalScope := provider.setAccessScope(p.t, token, "catalog.read")
	p.read(ctx, namespacePath, token, http.StatusOK)
	denied := replay(http.StatusForbidden)
	requireScopeChallenge(p.t, denied, "catalog.write", "")
	requireScopeReplayRefusal(p.t, denied, resourceID)

	provider.setAccessScope(p.t, token, "")
	// The bearer still authenticates. Its missing scope must fence a protected
	// response, including a conditional response with an unchanged snapshot.
	p.read(ctx, "/api/v1/me", token, http.StatusOK)
	requireScopeChallenge(p.t, p.read(ctx, namespacePath, token, http.StatusForbidden), "catalog.read", "")
	refused := p.exchange(ctx, http.MethodGet, manifest, token, "", "", opaquePrivateHost, http.StatusForbidden, conditional)
	p.requireFailure(refused, "FORBIDDEN", `scope="catalog.read"`, true)
	if refused.headers.Get("ETag") != "" {
		p.t.Fatal("a scope-denied conditional read exposed the retained manifest validator")
	}

	provider.setAccessScope(p.t, token, originalScope)
	p.exchange(ctx, http.MethodGet, manifest, token, "", "", opaquePrivateHost, http.StatusNotModified, conditional)
	recovered := replay(http.StatusCreated)
	if recovered.headers.Get("Idempotency-Replayed") != "true" || !bytes.Contains(recovered.body, []byte(resourceID)) {
		p.t.Fatal("restoring the token's scope did not recover its original command receipt")
	}
}

func holdOpaqueVerification(provider *opaqueIssuer, token string) (<-chan struct{}, <-chan time.Duration, func()) {
	started := make(chan struct{}, 1)
	interrupted := make(chan time.Duration, 1)
	restore := provider.faultResponse(token, func(_ http.ResponseWriter, r *http.Request) {
		start := time.Now()
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		select {
		case interrupted <- time.Since(start):
		default:
		}
	})
	return started, interrupted, restore
}

func (p opaqueProcess) verifyTimedOutCommand(provider *opaqueIssuer, token string, create func(int) settingsExchange) {
	p.t.Helper()
	started, interrupted, restore := holdOpaqueVerification(provider, token)
	defer restore()
	requests := provider.requests.Load()
	failed := create(http.StatusServiceUnavailable)
	p.requireFailure(failed, "DEPENDENCY_UNAVAILABLE", "", false)
	if failed.headers.Get("Idempotency-Replayed") != "" || len(started) != 1 || provider.requests.Load() != requests+1 {
		p.t.Fatal("timed-out verification retried or returned a command receipt")
	}
	select {
	case <-interrupted:
	case <-time.After(2 * time.Second):
		p.t.Fatal("the verifier deadline did not cancel the issuer exchange")
	}
}

func (p opaqueProcess) cancelReadVerification(ctx context.Context, provider *opaqueIssuer, token string) {
	p.t.Helper()
	const cancellationBudget = 2 * time.Second
	started, interrupted, restore := holdOpaqueVerification(provider, token)
	defer restore()
	requestCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	// HTTP/1 detects a client disconnect while verification is pending when
	// there is no unread request body holding up the connection reader.
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, "http://"+p.address+"/api/v1/me", nil)
	if err != nil {
		p.t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	result := make(chan error, 1)
	requests := provider.requests.Load()
	go func() {
		response, err := client.Do(request) // #nosec G704 -- request targets the owned loopback API and refuses redirects.
		if response != nil {
			_ = response.Body.Close()
		}
		result <- err
	}()
	select {
	case <-started:
	case <-requestCtx.Done():
		p.t.Fatal("compiled API did not reach the held verifier request")
	}
	cancel()
	select {
	case elapsed := <-interrupted:
		if elapsed >= cancellationBudget {
			p.t.Fatal("issuer did not observe prompt caller cancellation")
		}
	case <-time.After(cancellationBudget):
		p.t.Fatal("client cancellation did not reach the HTTPS issuer")
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) || provider.requests.Load() != requests+1 {
			p.t.Fatal("cancelled read returned a response or retried verification")
		}
	case <-time.After(3 * time.Second):
		p.t.Fatal("cancelled HTTP read did not finish")
	}
}

type opaqueCommandCounts struct {
	resources, receipts, audit, events int
}

func (p opaqueProcess) readCommandCounts(ctx context.Context, canonical, key string) opaqueCommandCounts {
	p.t.Helper()
	var counts opaqueCommandCounts
	if err := p.owner.QueryRow(ctx, `SELECT
	    (SELECT count(*) FROM resources WHERE tenant_id=$1 AND canonical_identifier=$2),
	    (SELECT count(*) FROM idempotency_keys WHERE tenant_id=$1 AND idempotency_key=$3),
	    (SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND action='resource.created'),
	    (SELECT count(*) FROM outbox_events WHERE tenant_id=$1 AND event_type='com.open.agentic.catalog.resource.created.v1')`,
		p.fixture.tenantID, canonical, key).Scan(&counts.resources, &counts.receipts, &counts.audit, &counts.events); err != nil {
		p.t.Fatal("could not read owned PostgreSQL command counts")
	}
	return counts
}
